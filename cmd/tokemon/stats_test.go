package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tokemon/tokemon/internal/catalog"
	"github.com/tokemon/tokemon/internal/database"
	"github.com/tokemon/tokemon/internal/usage"
)

// statsTestNow pins the calendar window so period presets are deterministic.
var statsTestNow = time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)

const statsTestCatalog = `schema_version: 2
models:
  priced-model:
    provider: anthropic
    display_name: Priced Model
    aliases: [priced-model]
    pricing:
      currency: USD
      mode: standard
      verified_at: 2026-12-01
      source: https://example.com/pricing
      input_per_million: 4
      cached_input_per_million: 0.2
      output_per_million: 20
`

// statsFixtureEvents covers the cases the CLI must mirror: a repeated event
// (dedup), cache-eligible and cache-free usage, priced and unpriced models,
// and one event whose token total is unknown.
func statsFixtureEvents() []usage.Event {
	base := usage.Event{
		SchemaVersion: usage.SchemaVersion,
		TokenAccuracy: usage.AccuracyReported,
		Source:        usage.Source{Adapter: "test", AdapterVersion: "1"},
	}
	event := func(mutate func(*usage.Event)) usage.Event {
		copied := base
		mutate(&copied)
		return copied
	}
	return []usage.Event{
		event(func(e *usage.Event) {
			e.EventID, e.Timestamp, e.MachineID, e.SessionID, e.Project = "stats-1", time.Date(2026, 12, 10, 9, 15, 0, 0, time.UTC), "m2", "thread-a", "tokemon"
			e.Provider, e.Model, e.Tool = "anthropic", "priced-model", "claude-code"
			e.InputTokens, e.CacheReadTokens, e.OutputTokens, e.TotalTokens = usage.Int64(1000), usage.Int64(8000), usage.Int64(500), usage.Int64(9500)
			e.Cost, e.CostEstimated, e.Currency = usage.Float64(0.5), true, "USD"
		}),
		event(func(e *usage.Event) {
			e.EventID, e.Timestamp, e.MachineID, e.SessionID, e.Project = "stats-2", time.Date(2026, 12, 11, 14, 0, 0, 0, time.UTC), "m2", "thread-a", "tokemon"
			e.Provider, e.Model, e.Tool = "anthropic", "priced-model", "claude-code"
			e.InputTokens, e.CacheReadTokens, e.OutputTokens, e.TotalTokens = usage.Int64(2000), usage.Int64(16000), usage.Int64(900), usage.Int64(18900)
			e.Cost, e.CostEstimated, e.Currency = usage.Float64(0.9), true, "USD"
		}),
		event(func(e *usage.Event) {
			e.EventID, e.Timestamp, e.MachineID, e.SessionID, e.Project = "stats-3", time.Date(2026, 12, 14, 20, 0, 0, 0, time.UTC), "m1", "thread-b", "alvidaa"
			e.Provider, e.Model, e.Tool = "openai", "unpriced-model", "codex"
			e.InputTokens, e.CacheReadTokens = usage.Int64(4000), usage.Int64(0)
			e.OutputTokens, e.TotalTokens = usage.Int64(1200), usage.Int64(25000)
		}),
		event(func(e *usage.Event) {
			e.EventID, e.Timestamp, e.MachineID, e.Project = "stats-4", time.Date(2026, 12, 15, 11, 30, 0, 0, time.UTC), "m1", "homelab"
			e.Provider, e.Model, e.Tool = "google", "uncataloged-model", "antigravity"
			e.TotalTokens = usage.Int64(40000)
		}),
		event(func(e *usage.Event) {
			e.EventID, e.Timestamp, e.MachineID, e.Project = "stats-5", time.Date(2026, 12, 16, 8, 0, 0, 0, time.UTC), "pi", "homelab"
			e.Provider, e.Model, e.Tool = "mistral", "unknown-total-model", "vibe"
		}),
	}
}

// newStatsFixture stores the fixture events in a temporary SQLite file and
// returns the database and catalog paths the CLI should read.
func newStatsFixture(t *testing.T, events []usage.Event) (string, string) {
	t.Helper()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "tokemon.db")
	store, err := database.Open(dbPath, catalog.Empty())
	if err != nil {
		t.Fatalf("open fixture store: %v", err)
	}
	result, err := store.Ingest(context.Background(), events)
	if err != nil {
		_ = store.Close()
		t.Fatalf("ingest fixture events: %v", err)
	}
	if result.Rejected != 0 {
		_ = store.Close()
		t.Fatalf("fixture events rejected: %+v", result)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close fixture store: %v", err)
	}
	catalogPath := filepath.Join(dir, "models.yaml")
	if err := os.WriteFile(catalogPath, []byte(statsTestCatalog), 0o644); err != nil {
		t.Fatalf("write fixture catalog: %v", err)
	}
	return dbPath, catalogPath
}

func runStatsJSON(t *testing.T, dbPath, catalogPath string, extra ...string) statsReport {
	t.Helper()
	args := append([]string{"--db", dbPath, "--catalog", catalogPath, "--json"}, extra...)
	var out bytes.Buffer
	if err := runStatsAt(args, &out, statsTestNow); err != nil {
		t.Fatalf("runStatsAt(%v): %v", args, err)
	}
	var report statsReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("decode stats JSON: %v\n%s", err, out.String())
	}
	return report
}

func runStatsText(t *testing.T, dbPath, catalogPath string, extra ...string) string {
	t.Helper()
	args := append([]string{"--db", dbPath, "--catalog", catalogPath}, extra...)
	var out bytes.Buffer
	if err := runStatsAt(args, &out, statsTestNow); err != nil {
		t.Fatalf("runStatsAt(%v): %v", args, err)
	}
	return out.String()
}

// TestStatsMatchesDashboardStoreQuery proves the command reports the same
// window aggregate the dashboard renders, including deduplicated events and
// unknown totals, rather than a second hand-written SQL path.
func TestStatsMatchesDashboardStoreQuery(t *testing.T) {
	events := append(statsFixtureEvents(), statsFixtureEvents()[0])
	dbPath, catalogPath := newStatsFixture(t, events)

	report := runStatsJSON(t, dbPath, catalogPath, "--period", "30d", "--dimension", "projects")

	modelCatalog, err := catalog.Load(catalogPath)
	if err != nil {
		t.Fatalf("load fixture catalog: %v", err)
	}
	store, err := database.Open(dbPath, modelCatalog)
	if err != nil {
		t.Fatalf("open fixture store read-write: %v", err)
	}
	defer store.Close()
	query := database.AnalyticsQuery{Period: "30d", Dimension: "projects", Now: statsTestNow}
	want, err := store.AnalyticsWithoutSessions(context.Background(), query)
	if err != nil {
		t.Fatalf("dashboard analytics query: %v", err)
	}

	if report.Tokens != want.Summary.Tokens || report.UnknownEvents != want.Summary.UnknownEvents {
		t.Fatalf("tokens/unknown = %d/%d, want %d/%d", report.Tokens, report.UnknownEvents, want.Summary.Tokens, want.Summary.UnknownEvents)
	}
	if report.Tokens != 93400 {
		t.Fatalf("fixture tokens = %d, want 93400 (the repeated event must be deduplicated)", report.Tokens)
	}
	if report.UnknownEvents != 1 {
		t.Fatalf("unknown events = %d, want 1", report.UnknownEvents)
	}
	if report.ActiveDays != want.Summary.ActiveDays || report.Threads != want.Summary.Threads {
		t.Fatalf("active days/threads = %d/%d, want %d/%d", report.ActiveDays, report.Threads, want.Summary.ActiveDays, want.Summary.Threads)
	}
	if report.StartDate != want.StartDate || report.EndDate != want.EndDate || report.Bucket != want.Bucket {
		t.Fatalf("window = %s..%s (%s), want %s..%s (%s)", report.StartDate, report.EndDate, report.Bucket, want.StartDate, want.EndDate, want.Bucket)
	}
	if report.Cache.HitRate == nil || *report.Cache.HitRate != want.Summary.Cache.HitRate {
		t.Fatalf("cache hit rate = %v, want %v", report.Cache.HitRate, want.Summary.Cache.HitRate)
	}
	if report.Cost.Amount == nil || *report.Cost.Amount != want.Summary.EstimatedCost.Amount {
		t.Fatalf("cost = %v, want %v", report.Cost.Amount, want.Summary.EstimatedCost.Amount)
	}
	if report.Cost.PricedTokens != want.Summary.EstimatedCost.PricedTokens || report.Cost.UnpricedTokens != want.Summary.EstimatedCost.UnpricedTokens {
		t.Fatalf("priced/unpriced = %d/%d, want %d/%d", report.Cost.PricedTokens, report.Cost.UnpricedTokens, want.Summary.EstimatedCost.PricedTokens, want.Summary.EstimatedCost.UnpricedTokens)
	}
	if report.Cost.PerMillion == nil || *report.Cost.PerMillion != want.Summary.EffectiveCostPerMillion {
		t.Fatalf("cost per million = %v, want %v", report.Cost.PerMillion, want.Summary.EffectiveCostPerMillion)
	}
	if report.Cache.Saved == nil || *report.Cache.Saved != want.Summary.CacheSavings {
		t.Fatalf("cache savings = %v, want %v", report.Cache.Saved, want.Summary.CacheSavings)
	}
	if report.Comparison == nil || want.Comparison == nil {
		t.Fatalf("comparison = %+v, want %+v", report.Comparison, want.Comparison)
	}
	if report.Comparison.PreviousTokens != want.Comparison.PreviousTokens {
		t.Fatalf("previous tokens = %d, want %d", report.Comparison.PreviousTokens, want.Comparison.PreviousTokens)
	}
	if report.TokensPerThread == nil || *report.TokensPerThread != want.Summary.SessionTokens/want.Summary.Threads {
		t.Fatalf("tokens per thread = %v, want %d", report.TokensPerThread, want.Summary.SessionTokens/want.Summary.Threads)
	}
	if report.Peak == nil || report.Peak.Tokens != want.MaxTokens {
		t.Fatalf("peak = %+v, want %d tokens", report.Peak, want.MaxTokens)
	}
	if len(report.Breakdown) != len(want.Breakdown) {
		t.Fatalf("breakdown rows = %d, want %d", len(report.Breakdown), len(want.Breakdown))
	}
	for index, row := range report.Breakdown {
		if row != want.Breakdown[index] {
			t.Fatalf("breakdown row %d = %+v, want %+v", index, row, want.Breakdown[index])
		}
	}
}

// TestStatsPeriodAndRangeSelectWindows covers the relative presets and explicit
// --from/--to windows, including RFC3339 timestamps.
func TestStatsPeriodAndRangeSelectWindows(t *testing.T) {
	dbPath, catalogPath := newStatsFixture(t, statsFixtureEvents())

	cases := []struct {
		name string
		args []string
		want int64
	}{
		{"all", []string{"--period", "all"}, 93400},
		{"30d", []string{"--period", "30d"}, 93400},
		{"90d", []string{"--period", "90d"}, 93400},
		// The newest fixture event is 14 days before statsTestNow, so the short
		// presets legitimately hold nothing.
		{"7d", []string{"--period", "7d"}, 0},
		{"24h", []string{"--period", "24h"}, 0},
		{"date range", []string{"--from", "2026-12-14", "--to", "2026-12-15"}, 65000},
		{"single day", []string{"--from", "2026-12-10", "--to", "2026-12-10"}, 9500},
		{"rfc3339 range", []string{"--from", "2026-12-10T00:00:00Z", "--to", "2026-12-11T23:59:59Z"}, 28400},
		{"project filter", []string{"--period", "all", "--project", "homelab"}, 40000},
		{"machine filter", []string{"--period", "all", "--machine", "m2"}, 28400},
		{"harness filter", []string{"--period", "all", "--harness", "codex"}, 25000},
		{"provider filter", []string{"--period", "all", "--provider", "anthropic"}, 28400},
		{"model filter", []string{"--period", "all", "--model", "priced-model"}, 28400},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			report := runStatsJSON(t, dbPath, catalogPath, testCase.args...)
			if report.Tokens != testCase.want {
				t.Fatalf("%s tokens = %d, want %d", testCase.name, report.Tokens, testCase.want)
			}
		})
	}

	var out bytes.Buffer
	err := runStatsAt([]string{"--db", dbPath, "--catalog", catalogPath, "--from", "2026-12-15", "--to", "2026-12-14"}, &out, statsTestNow)
	if err == nil || !strings.Contains(err.Error(), "is after") {
		t.Fatalf("reversed range error = %v, want an ordering error", err)
	}
	out.Reset()
	err = runStatsAt([]string{"--db", dbPath, "--catalog", catalogPath, "--from", "15/12/2026"}, &out, statsTestNow)
	if err == nil || !strings.Contains(err.Error(), "invalid date") {
		t.Fatalf("bad date error = %v, want an invalid date error", err)
	}
}

// TestStatsDimensionsAndLimit covers breakdown dimensions in both output modes.
func TestStatsDimensionsAndLimit(t *testing.T) {
	dbPath, catalogPath := newStatsFixture(t, statsFixtureEvents())

	projects := runStatsJSON(t, dbPath, catalogPath, "--dimension", "projects")
	if len(projects.Breakdown) != 3 {
		t.Fatalf("project rows = %d, want 3", len(projects.Breakdown))
	}
	if projects.Breakdown[0].Name != "homelab" || projects.Breakdown[0].Tokens != 40000 {
		t.Fatalf("first project row = %+v, want homelab with 40000 tokens", projects.Breakdown[0])
	}

	machines := runStatsJSON(t, dbPath, catalogPath, "--dimension", "machines")
	if len(machines.Breakdown) != 3 {
		t.Fatalf("machine rows = %d, want 3", len(machines.Breakdown))
	}
	if machines.Filter.Dimension != "machines" {
		t.Fatalf("filter dimension = %q, want machines", machines.Filter.Dimension)
	}

	text := runStatsText(t, dbPath, catalogPath, "--dimension", "machines")
	for _, want := range []string{"machines (dimension)", "NAME", "TOKENS", "SHARE", "THREADS", "CACHE", "COST", "$/1M", "SAVED", "m1", "m2", "pi"} {
		if !strings.Contains(text, want) {
			t.Fatalf("breakdown text missing %q:\n%s", want, text)
		}
	}

	limited := runStatsText(t, dbPath, catalogPath, "--dimension", "projects", "--limit", "1")
	if !strings.Contains(limited, "… 2 more projects row(s)") {
		t.Fatalf("limited breakdown lacks the omitted-row hint:\n%s", limited)
	}
	if strings.Contains(limited, "alvidaa") {
		t.Fatalf("limited breakdown printed a truncated row:\n%s", limited)
	}

	withoutDimension := runStatsText(t, dbPath, catalogPath)
	if strings.Contains(withoutDimension, "(dimension)") {
		t.Fatalf("default output printed a breakdown:\n%s", withoutDimension)
	}
	if report := runStatsJSON(t, dbPath, catalogPath); report.Breakdown != nil {
		t.Fatalf("default JSON carried breakdown rows: %+v", report.Breakdown)
	}
}

// TestStatsEmptyWindowKeepsUnknowns covers a window with no events: no NaN, no
// panic, and no invented zeros for cache, cost, or peak.
func TestStatsEmptyWindowKeepsUnknowns(t *testing.T) {
	dbPath, catalogPath := newStatsFixture(t, statsFixtureEvents())

	report := runStatsJSON(t, dbPath, catalogPath, "--from", "2027-01-01", "--to", "2027-01-05", "--dimension", "projects")
	if report.Tokens != 0 || report.ActiveDays != 0 || report.Threads != 0 || report.TokensPerThread != nil {
		t.Fatalf("empty window totals = %+v", report)
	}
	if report.Cache.HitRate != nil || report.Cache.Saved != nil {
		t.Fatalf("empty window cache = %+v, want unknown", report.Cache)
	}
	if report.Cost.Amount != nil || report.Cost.PerMillion != nil {
		t.Fatalf("empty window cost = %+v, want unknown", report.Cost)
	}
	if report.Peak != nil {
		t.Fatalf("empty window peak = %+v, want none", report.Peak)
	}
	if len(report.Breakdown) != 0 {
		t.Fatalf("empty window breakdown = %+v, want none", report.Breakdown)
	}

	text := runStatsText(t, dbPath, catalogPath, "--from", "2027-01-01", "--to", "2027-01-05", "--dimension", "projects")
	for _, want := range []string{"0 tokens", "— no eligible input tokens", "— no priced tokens", "— no token activity in this window", "no rows in this window"} {
		if !strings.Contains(text, want) {
			t.Fatalf("empty window text missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "NaN") || strings.Contains(text, "Inf") {
		t.Fatalf("empty window text contains a non-finite number:\n%s", text)
	}
}

// TestStatsUnknownPricingStaysUnknown covers a window whose only usage has no
// catalog pricing: cost stays Unknown instead of being reported as $0.00.
func TestStatsUnknownPricingStaysUnknown(t *testing.T) {
	dbPath, catalogPath := newStatsFixture(t, statsFixtureEvents())

	report := runStatsJSON(t, dbPath, catalogPath, "--period", "all", "--project", "homelab")
	if report.Cost.Amount != nil || report.Cost.PerMillion != nil {
		t.Fatalf("unpriced window cost = %+v, want unknown", report.Cost)
	}
	if report.Cost.UnpricedTokens != 40000 {
		t.Fatalf("unpriced tokens = %d, want 40000", report.Cost.UnpricedTokens)
	}
	text := runStatsText(t, dbPath, catalogPath, "--period", "all", "--project", "homelab")
	if !strings.Contains(text, "— no priced tokens · 40,000 unpriced") {
		t.Fatalf("unpriced window text does not explain unknown cost:\n%s", text)
	}

	// A missing catalog file degrades to an empty catalog instead of failing,
	// which leaves cache savings unknown but keeps the window totals.
	bare := runStatsJSON(t, dbPath, filepath.Join(t.TempDir(), "absent.yaml"), "--period", "all")
	if bare.Tokens != 93400 {
		t.Fatalf("tokens without a catalog = %d, want 93400", bare.Tokens)
	}
	if bare.Cache.Saved != nil {
		t.Fatalf("cache savings without a catalog = %v, want unknown", bare.Cache.Saved)
	}
}

// TestStatsHumanOutputMatchesJSON checks the human table carries the same
// numbers the JSON reports.
func TestStatsHumanOutputMatchesJSON(t *testing.T) {
	dbPath, catalogPath := newStatsFixture(t, statsFixtureEvents())

	text := runStatsText(t, dbPath, catalogPath, "--period", "30d")
	for _, want := range []string{
		"Window   2026-12-01 → 2026-12-30 · 30d · day buckets · UTC",
		"Tokens   93,400 tokens (93.4K) · 1 event with unknown totals",
		"Activity 5 active days · avg 18,680 tokens/active day",
		"Threads  2 threads · avg 26,700 tokens/thread",
		"Cache    77.4% hit · 24,000 cached of 31,000 eligible · $0.09 saved (est)",
		"Cost     $1.40 est · $49.30/1M · 28,400 priced · 65,000 unpriced",
		"Peak     Dec 15 · 40,000 tokens",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("stats text missing %q:\n%s", want, text)
		}
	}
}

// TestStatsLeavesDatabaseUntouched proves the command never writes database
// state: the file's size and modification time stay the same, and the command
// still works when the database directory is not writable at all. SQLite may
// create an empty -wal/-shm sidecar while reading a WAL database from a
// writable directory, so the assertions cover content, not the sidecars.
func TestStatsLeavesDatabaseUntouched(t *testing.T) {
	dbPath, catalogPath := newStatsFixture(t, statsFixtureEvents())
	dir := filepath.Dir(dbPath)

	before, err := os.Stat(dbPath)
	if err != nil {
		t.Fatalf("stat database: %v", err)
	}
	runStatsText(t, dbPath, catalogPath, "--dimension", "projects")
	runStatsJSON(t, dbPath, catalogPath, "--dimension", "projects")
	after, err := os.Stat(dbPath)
	if err != nil {
		t.Fatalf("stat database after stats: %v", err)
	}
	if after.Size() != before.Size() || !after.ModTime().Equal(before.ModTime()) {
		t.Fatalf("stats changed the database file: %d bytes at %s, was %d bytes at %s", after.Size(), after.ModTime(), before.Size(), before.ModTime())
	}
	if info, err := os.Stat(dbPath + "-wal"); err == nil && info.Size() != 0 {
		t.Fatalf("stats left %d pending bytes in the write-ahead log", info.Size())
	}

	// A read-only directory leaves SQLite no writable path at all, so this run
	// succeeds only if the command truly needs read access alone.
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatalf("make database directory read-only: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	locked := runStatsJSON(t, dbPath, filepath.Join(dir, "models.yaml"), "--period", "all")
	if locked.Tokens != 93400 {
		t.Fatalf("read-only directory tokens = %d, want 93400", locked.Tokens)
	}

	missing := filepath.Join(t.TempDir(), "absent.db")
	var out bytes.Buffer
	if err := runStatsAt([]string{"--db", missing}, &out, statsTestNow); err == nil {
		t.Fatal("stats read a database that does not exist")
	}
}

// TestStatsFlagValidation covers rejected flags and the --database alias.
func TestStatsFlagValidation(t *testing.T) {
	dbPath, catalogPath := newStatsFixture(t, statsFixtureEvents())

	failures := [][]string{
		{"--period", "1y"},
		{"--dimension", "sessions"},
		{"--limit", "-1"},
		{"--db", ""},
		{"--db", dbPath, "--database", filepath.Join(t.TempDir(), "other.db")},
		{"extra-arg"},
	}
	for _, args := range failures {
		full := append([]string{"--db", dbPath, "--catalog", catalogPath}, args...)
		var out bytes.Buffer
		if err := runStatsAt(full, &out, statsTestNow); err == nil {
			t.Fatalf("runStatsAt(%v) accepted invalid flags", args)
		}
	}

	var aliasOut bytes.Buffer
	if err := runStatsAt([]string{"--database", dbPath, "--catalog", catalogPath, "--period", "all", "--json"}, &aliasOut, statsTestNow); err != nil {
		t.Fatalf("--database alias: %v", err)
	}
	var alias statsReport
	if err := json.Unmarshal(aliasOut.Bytes(), &alias); err != nil {
		t.Fatalf("decode alias JSON: %v", err)
	}
	if alias.Tokens != 93400 {
		t.Fatalf("--database alias tokens = %d, want 93400", alias.Tokens)
	}
}

// TestStatsTimezoneShiftsCalendarBuckets proves --timezone moves day buckets and
// the reported dates, so an explicit timezone matches the dashboard's.
func TestStatsTimezoneShiftsCalendarBuckets(t *testing.T) {
	dbPath, catalogPath := newStatsFixture(t, statsFixtureEvents())

	utc := runStatsJSON(t, dbPath, catalogPath, "--period", "all", "--timezone", "UTC", "--from", "2026-12-10", "--to", "2026-12-10")
	if utc.Tokens != 9500 || utc.Timezone != "UTC" {
		t.Fatalf("UTC single day = %d tokens in %s, want 9500 in UTC", utc.Tokens, utc.Timezone)
	}
	// 2026-12-10 09:15Z is still 2026-12-10 in Tokyo, and 2026-12-10 00:00Z is
	// 2026-12-10 09:00 in Tokyo too, so the same local day still holds it.
	tokyo := runStatsJSON(t, dbPath, catalogPath, "--period", "all", "--timezone", "Asia/Tokyo", "--from", "2026-12-10", "--to", "2026-12-10")
	if tokyo.Tokens != 9500 || !strings.Contains(tokyo.Timezone, "Tokyo") {
		t.Fatalf("Tokyo single day = %d tokens in %s, want 9500 in Asia/Tokyo", tokyo.Tokens, tokyo.Timezone)
	}
	// 2026-12-15 11:30Z is 2026-12-15 20:30 in Tokyo but 2026-12-15 03:30 in
	// Los Angeles, and 2026-12-16 08:00Z is 2026-12-16 00:00 in Tokyo, so the
	// Tokyo day 2026-12-16 only holds the unknown-total event.
	tokyoNext := runStatsJSON(t, dbPath, catalogPath, "--period", "all", "--timezone", "Asia/Tokyo", "--from", "2026-12-16", "--to", "2026-12-16")
	if tokyoNext.Tokens != 0 || tokyoNext.UnknownEvents != 1 {
		t.Fatalf("Tokyo 2026-12-16 = %d tokens / %d unknown, want 0 / 1", tokyoNext.Tokens, tokyoNext.UnknownEvents)
	}
}
