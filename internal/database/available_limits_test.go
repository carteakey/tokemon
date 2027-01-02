package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tokemon/tokemon/internal/catalog"
	"github.com/tokemon/tokemon/internal/usage"
)

func availTestSample(machine, source, provider, accountKey, limitID string, observed time.Time, extra string) usage.RateLimitSample {
	return usage.RateLimitSample{
		SampleID:   usage.DeterministicRateLimitID(machine, source, provider, accountKey, limitID, observed.Format(time.RFC3339Nano), extra),
		ObservedAt: observed,
		MachineID:  machine,
		Provider:   provider,
		AccountKey: accountKey,
		Tool:       "codex",
		LimitID:    limitID,
		Source:     source,
	}
}

func f64p(v float64) *float64 { return &v }
func i64p(v int64) *int64     { return &v }

func findAvailableAccount(t *testing.T, accounts []AvailableLimitAccount, provider, accountKey string) AvailableLimitAccount {
	t.Helper()
	for _, a := range accounts {
		if a.Provider == provider && a.AccountKey == accountKey {
			return a
		}
	}
	t.Fatalf("account %s/%s not found in %+v", provider, accountKey, accounts)
	return AvailableLimitAccount{}
}

func findAvailableWindow(t *testing.T, a AvailableLimitAccount, label string) AvailableLimitWindow {
	t.Helper()
	for _, w := range a.Windows {
		if w.Window == label {
			return w
		}
	}
	t.Fatalf("window %q not found for %+v", label, a)
	return AvailableLimitWindow{}
}

func TestAvailableLimitsMultiMachineMergeWeeklyOnlyHitOnlyAndNil(t *testing.T) {
	ctx := context.Background()
	store, err := OpenWithLocation(filepath.Join(t.TempDir(), "tokemon.db"), catalog.Empty(), time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	now := time.Now().UTC().Truncate(time.Second)
	reset5h := now.Add(2 * time.Hour).Unix()
	reset7d := now.Add(72 * time.Hour).Unix()

	// Same OpenAI account from two machines: newer m2 sample carries only a
	// 5h window, so the weekly window must survive from the older m1 sample.
	s1 := availTestSample("m1", "codex-rollout", "openai", "openai-aaaa1111", "codex", now.Add(-10*time.Minute), "1")
	s1.PrimaryWindowMinutes, s1.PrimaryUsedPercent, s1.PrimaryResetsAt = 300, f64p(10), &reset5h
	s1.SecondaryWindowMinutes, s1.SecondaryUsedPercent, s1.SecondaryResetsAt = 10080, f64p(20), &reset7d
	s1.PlanType = "plus"
	s2 := availTestSample("m2", "codex-rollout", "openai", "openai-aaaa1111", "codex", now.Add(-5*time.Minute), "2")
	s2.PrimaryWindowMinutes, s2.PrimaryUsedPercent, s2.PrimaryResetsAt = 299, f64p(40), &reset5h

	// Weekly-only account: 7d as the primary window, no secondary.
	s3 := availTestSample("m1", "codex-rollout", "openai", "openai-bbbb2222", "codex", now.Add(-5*time.Minute), "3")
	s3.PrimaryWindowMinutes, s3.PrimaryUsedPercent, s3.PrimaryResetsAt = 10080, f64p(30), &reset7d

	// Hit-only Claude sample: no percentages, attributed 5h hit.
	s4 := availTestSample("m1", "claude-transcript", "anthropic", "anthropic-cccc3333", "claude", now.Add(-5*time.Minute), "4")
	s4.Tool = "claude-code"
	s4.PrimaryWindowMinutes, s4.PrimaryResetsAt = 300, &reset5h
	s4.IsHit, s4.HitWindow = true, "5h"

	// Nil weekly percentage (not a hit) must stay unknown, never 0.
	s5 := availTestSample("m1", "antigravity-cli", "google", "google-dddd4444", "gemini", now.Add(-5*time.Minute), "5")
	s5.PrimaryWindowMinutes, s5.PrimaryUsedPercent, s5.PrimaryResetsAt = 300, f64p(15), &reset5h
	s5.SecondaryWindowMinutes, s5.SecondaryResetsAt = 10080, &reset7d

	if _, err := store.IngestRateLimits(ctx, []usage.RateLimitSample{s1, s2, s3, s4, s5}); err != nil {
		t.Fatalf("ingest: %v", err)
	}

	accounts, err := store.AvailableLimits(ctx, now)
	if err != nil {
		t.Fatal(err)
	}

	merged := findAvailableAccount(t, accounts, "openai", "openai-aaaa1111")
	if !merged.HasSample {
		t.Fatalf("merged account must have sample: %+v", merged)
	}
	if len(merged.Machines) != 2 || merged.Machines[0] != "m1" || merged.Machines[1] != "m2" {
		t.Fatalf("merged machines = %v, want [m1 m2]", merged.Machines)
	}
	w5h := findAvailableWindow(t, merged, "5h")
	if w5h.UsedPct == nil || *w5h.UsedPct != 40 || w5h.RemainingPct == nil || *w5h.RemainingPct != 60 {
		t.Fatalf("merged 5h = %+v, want used 40 remaining 60 (latest wins)", w5h)
	}
	w7d := findAvailableWindow(t, merged, "7d")
	if w7d.UsedPct == nil || *w7d.UsedPct != 20 || w7d.RemainingPct == nil || *w7d.RemainingPct != 80 {
		t.Fatalf("merged 7d = %+v, want used 20 remaining 80 (kept from older m1 sample)", w7d)
	}
	if merged.PlanName != "plus" {
		t.Fatalf("merged plan = %q, want sample plan_type fallback %q", merged.PlanName, "plus")
	}

	weekly := findAvailableAccount(t, accounts, "openai", "openai-bbbb2222")
	if len(weekly.Windows) != 1 || weekly.Windows[0].Window != "7d" {
		t.Fatalf("weekly-only windows = %+v, want single 7d", weekly.Windows)
	}
	if weekly.Windows[0].RemainingPct == nil || *weekly.Windows[0].RemainingPct != 70 {
		t.Fatalf("weekly-only remaining = %+v, want 70", weekly.Windows[0])
	}

	hit := findAvailableAccount(t, accounts, "anthropic", "anthropic-cccc3333")
	hw := findAvailableWindow(t, hit, "5h")
	if hw.UsedPct == nil || *hw.UsedPct != 100 || hw.RemainingPct == nil || *hw.RemainingPct != 0 || !hw.IsHit {
		t.Fatalf("hit-only window = %+v, want used 100 remaining 0 is_hit", hw)
	}

	nilAcct := findAvailableAccount(t, accounts, "google", "google-dddd4444")
	nw := findAvailableWindow(t, nilAcct, "7d")
	if nw.UsedPct != nil || nw.RemainingPct != nil {
		t.Fatalf("nil-pct 7d = %+v, want used/remaining null (unknown, never 0)", nw)
	}
	blob, err := json.Marshal(nilAcct)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(blob), `"used_pct":null`) || !strings.Contains(string(blob), `"remaining_pct":null`) {
		t.Fatalf("nil-pct JSON must encode nulls, got %s", blob)
	}
}

func TestAvailableLimitsStaleResetDueAndDataConfidence(t *testing.T) {
	ctx := context.Background()
	store, err := OpenWithLocation(filepath.Join(t.TempDir(), "tokemon.db"), catalog.Empty(), time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	now := time.Now().UTC().Truncate(time.Second)
	futureReset := now.Add(2 * time.Hour).Unix()
	pastReset := now.Add(-time.Hour).Unix()

	stale := availTestSample("m1", "codex-rollout", "openai", "openai-stale001", "codex", now.Add(-31*time.Minute), "1")
	stale.PrimaryWindowMinutes, stale.PrimaryUsedPercent, stale.PrimaryResetsAt = 300, f64p(10), &futureReset

	fresh := availTestSample("m1", "codex-rollout", "openai", "openai-fresh001", "codex", now.Add(-29*time.Minute), "2")
	fresh.PrimaryWindowMinutes, fresh.PrimaryUsedPercent, fresh.PrimaryResetsAt = 300, f64p(10), &futureReset
	fresh.DataConfidence = usage.DataConfidenceEstimated

	resetDue := availTestSample("m1", "codex-rollout", "openai", "openai-reset001", "codex", now.Add(-5*time.Minute), "3")
	resetDue.PrimaryWindowMinutes, resetDue.PrimaryUsedPercent, resetDue.PrimaryResetsAt = 300, f64p(55), &pastReset

	if _, err := store.IngestRateLimits(ctx, []usage.RateLimitSample{stale, fresh, resetDue}); err != nil {
		t.Fatalf("ingest: %v", err)
	}

	accounts, err := store.AvailableLimits(ctx, now)
	if err != nil {
		t.Fatal(err)
	}

	sw := findAvailableWindow(t, findAvailableAccount(t, accounts, "openai", "openai-stale001"), "5h")
	if !sw.Stale {
		t.Fatalf("31m-old sample must be stale: %+v", sw)
	}
	if sw.DataConfidence != "exact" {
		t.Fatalf("default data_confidence = %q, want exact", sw.DataConfidence)
	}

	fw := findAvailableWindow(t, findAvailableAccount(t, accounts, "openai", "openai-fresh001"), "5h")
	if fw.Stale {
		t.Fatalf("29m-old sample must not be stale: %+v", fw)
	}
	if fw.DataConfidence != "estimated" {
		t.Fatalf("data_confidence = %q, want estimated", fw.DataConfidence)
	}

	rw := findAvailableWindow(t, findAvailableAccount(t, accounts, "openai", "openai-reset001"), "5h")
	if !rw.ResetDue {
		t.Fatalf("past resets_at must be reset_due: %+v", rw)
	}
	if rw.UsedPct != nil || rw.RemainingPct != nil {
		t.Fatalf("reset-due window must report unknown percentages, never a fake 0%%: %+v", rw)
	}
	if rw.ResetsAt == nil || *rw.ResetsAt != pastReset {
		t.Fatalf("reset-due resets_at = %v, want %d", rw.ResetsAt, pastReset)
	}
}

func TestAvailableLimitsDetectedLeftJoinAndAliases(t *testing.T) {
	ctx := context.Background()
	store, err := OpenWithLocation(filepath.Join(t.TempDir(), "tokemon.db"), catalog.Empty(), time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	now := time.Now().UTC().Truncate(time.Second)
	reset := now.Add(2 * time.Hour).Unix()

	sampled := availTestSample("m1", "codex-rollout", "openai", "openai-eeee5555", "codex", now.Add(-5*time.Minute), "1")
	sampled.PrimaryWindowMinutes, sampled.PrimaryUsedPercent, sampled.PrimaryResetsAt = 300, f64p(25), &reset
	if _, err := store.IngestRateLimits(ctx, []usage.RateLimitSample{sampled}); err != nil {
		t.Fatal(err)
	}
	if err := store.SetDisplayAlias(ctx, AliasKindAccount, "openai-eeee5555", "Work Codex"); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertDetectedAccounts(ctx, "m1", []usage.DetectedAccount{
		{Provider: "openai", Tool: "codex", AccountKey: "openai-eeee5555", PlanName: "ChatGPT Pro"},
	}); err != nil {
		t.Fatal(err)
	}
	// Detected-only account (e.g. a provider with no sample source yet): it
	// must surface as a hint entry, not disappear.
	if err := store.UpsertDetectedAccounts(ctx, "m2", []usage.DetectedAccount{
		{Provider: "github", Tool: "copilot", AccountKey: "github-ffff6666", PlanName: "GitHub Copilot"},
	}); err != nil {
		t.Fatal(err)
	}

	accounts, err := store.AvailableLimits(ctx, now)
	if err != nil {
		t.Fatal(err)
	}

	withSample := findAvailableAccount(t, accounts, "openai", "openai-eeee5555")
	if !withSample.HasSample || withSample.PlanName != "ChatGPT Pro" || withSample.DisplayLabel != "Work Codex" {
		t.Fatalf("sampled+detected account = %+v, want has_sample, detected plan, user alias", withSample)
	}

	hint := findAvailableAccount(t, accounts, "github", "github-ffff6666")
	if hint.HasSample {
		t.Fatalf("detected-only account must have has_sample=false: %+v", hint)
	}
	if len(hint.Windows) != 0 || hint.PlanName != "GitHub Copilot" || len(hint.Machines) != 1 || hint.Machines[0] != "m2" {
		t.Fatalf("hint entry = %+v, want no windows, plan and machine carried", hint)
	}
	blob, err := json.Marshal(hint)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(blob), `"windows":[]`) {
		t.Fatalf("hint windows must encode as [], got %s", blob)
	}
}

func TestAvailableLimitsEmptyAccountKeyGroupsByMachine(t *testing.T) {
	ctx := context.Background()
	store, err := OpenWithLocation(filepath.Join(t.TempDir(), "tokemon.db"), catalog.Empty(), time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	now := time.Now().UTC().Truncate(time.Second)
	reset := now.Add(2 * time.Hour).Unix()
	mk := func(machine, extra string, pct float64) usage.RateLimitSample {
		s := availTestSample(machine, "codex-rollout", "openai", "", "codex", now.Add(-5*time.Minute), extra)
		s.PrimaryWindowMinutes, s.PrimaryUsedPercent, s.PrimaryResetsAt = 300, f64p(pct), &reset
		return s
	}
	if _, err := store.IngestRateLimits(ctx, []usage.RateLimitSample{mk("m1", "1", 10), mk("m2", "2", 80)}); err != nil {
		t.Fatal(err)
	}

	accounts, err := store.AvailableLimits(ctx, now)
	if err != nil {
		t.Fatal(err)
	}
	var emptyKey []AvailableLimitAccount
	for _, a := range accounts {
		if a.Provider == "openai" && a.AccountKey == "" {
			emptyKey = append(emptyKey, a)
		}
	}
	if len(emptyKey) != 2 {
		t.Fatalf("empty account_key must group per machine, got %+v", emptyKey)
	}
	for _, a := range emptyKey {
		if len(a.Machines) != 1 || a.DisplayLabel == "" || !strings.Contains(a.DisplayLabel, a.Machines[0]) {
			t.Fatalf("per-machine empty-key account = %+v, want single machine reflected in label", a)
		}
	}
}

func TestAvailableLimitsWindowClassificationAndLimitGroups(t *testing.T) {
	ctx := context.Background()
	store, err := OpenWithLocation(filepath.Join(t.TempDir(), "tokemon.db"), catalog.Empty(), time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	now := time.Now().UTC().Truncate(time.Second)
	reset := now.Add(2 * time.Hour).Unix()

	short := availTestSample("m1", "some-rollout", "openai", "openai-gggg7777", "short-window", now.Add(-5*time.Minute), "1")
	short.PrimaryWindowMinutes, short.PrimaryUsedPercent, short.PrimaryResetsAt = 30, f64p(5), &reset
	monthly := availTestSample("m1", "some-rollout", "openai", "openai-gggg7777", "monthly", now.Add(-5*time.Minute), "2")
	monthly.PrimaryWindowMinutes, monthly.PrimaryUsedPercent, monthly.PrimaryResetsAt = 43200, f64p(15), &reset
	// Same 30m length under a different limit_id is a distinct named extra.
	other := availTestSample("m1", "some-rollout", "openai", "openai-gggg7777", "other-short", now.Add(-5*time.Minute), "3")
	other.PrimaryWindowMinutes, other.PrimaryUsedPercent, other.PrimaryResetsAt = 30, f64p(9), &reset

	if _, err := store.IngestRateLimits(ctx, []usage.RateLimitSample{short, monthly, other}); err != nil {
		t.Fatal(err)
	}
	accounts, err := store.AvailableLimits(ctx, now)
	if err != nil {
		t.Fatal(err)
	}
	acct := findAvailableAccount(t, accounts, "openai", "openai-gggg7777")
	if len(acct.Windows) != 3 {
		t.Fatalf("windows = %+v, want 3 (30m x2 limit groups + 30d)", acct.Windows)
	}
	if w := findAvailableWindow(t, acct, "30m"); w.LimitID == "" {
		t.Fatalf("labelled-minutes window missing limit_id: %+v", w)
	}
	if w := findAvailableWindow(t, acct, "30d"); w.WindowMinutes != 43200 {
		t.Fatalf("monthly window = %+v, want 30d/43200", w)
	}
}

func TestAvailableLimitsDataConfidenceMigrationFromV11(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "tokemon.db")

	// A v11 database: rate_limit_samples without data_confidence, one row.
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	v11Schema := `CREATE TABLE rate_limit_samples (
  sample_id TEXT PRIMARY KEY, observed_at TEXT NOT NULL, machine_id TEXT NOT NULL,
  provider TEXT NOT NULL, account_key TEXT NOT NULL DEFAULT '', tool TEXT NOT NULL,
  model TEXT NOT NULL DEFAULT '', limit_id TEXT NOT NULL DEFAULT '', plan_type TEXT NOT NULL DEFAULT '',
  primary_window_minutes INTEGER NOT NULL DEFAULT 0, primary_used_percent REAL,
  primary_resets_at INTEGER, secondary_window_minutes INTEGER NOT NULL DEFAULT 0,
  secondary_used_percent REAL, secondary_resets_at INTEGER,
  is_hit INTEGER NOT NULL DEFAULT 0, hit_window TEXT NOT NULL DEFAULT '', source TEXT NOT NULL DEFAULT ''
);`
	obs := time.Now().UTC().Add(-time.Minute).Format(time.RFC3339Nano)
	if _, err := raw.Exec(v11Schema + `INSERT INTO rate_limit_samples
(sample_id, observed_at, machine_id, provider, account_key, tool, limit_id, primary_window_minutes, primary_used_percent, source)
VALUES ('sha256:legacy', '` + obs + `', 'm1', 'openai', 'openai-legacy1', 'codex', 'codex', 300, 42.0, 'codex-rollout');
PRAGMA user_version = 11;`); err != nil {
		raw.Close()
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}

	store, err := Open(path, catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ver, err := schemaVersion(ctx, store.db)
	if err != nil || ver != databaseSchemaVersion {
		t.Fatalf("migrated schemaVersion = %d err=%v, want %d", ver, err, databaseSchemaVersion)
	}
	var confidence string
	var pct float64
	if err := store.db.QueryRowContext(ctx,
		`SELECT data_confidence, primary_used_percent FROM rate_limit_samples WHERE sample_id = 'sha256:legacy'`,
	).Scan(&confidence, &pct); err != nil {
		t.Fatalf("legacy row after migration: %v", err)
	}
	if confidence != "exact" || pct != 42.0 {
		t.Fatalf("legacy row = confidence %q pct %v, want exact/42 (preserved + backfilled)", confidence, pct)
	}

	// Invalid confidence is rejected at ingest before it can be stored.
	bad := availTestSample("m1", "codex-rollout", "openai", "openai-legacy1", "codex", time.Now().UTC(), "bad")
	bad.PrimaryWindowMinutes, bad.PrimaryUsedPercent = 300, f64p(1)
	bad.DataConfidence = "guessed"
	if _, err := store.IngestRateLimits(ctx, []usage.RateLimitSample{bad}); err == nil {
		t.Fatal("invalid data_confidence must be rejected at ingest")
	}
}

// Regression (review round 1, fix 1): a weekly-only hit sample carries its
// 7d window in the primary columns with HitWindow="weekly". The hit must
// attach to that classified side — not synthesize a duplicate reset-less 7d
// candidate from the empty secondary side that clobbers resets_at and, once
// reset-due, overwrites null percentages with a stuck 100/0.
func TestAvailableLimitsWeeklyOnlyPrimaryHit(t *testing.T) {
	ctx := context.Background()
	store, err := OpenWithLocation(filepath.Join(t.TempDir(), "tokemon.db"), catalog.Empty(), time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	now := time.Now().UTC().Truncate(time.Second)
	futureReset := now.Add(72 * time.Hour).Unix()
	pastReset := now.Add(-time.Hour).Unix()

	mk := func(accountKey string, observed time.Time, reset int64, extra string) usage.RateLimitSample {
		s := availTestSample("m1", "codex-rollout", "openai", accountKey, "codex", observed, extra)
		// Weekly-only shape from classifyCodexHitWindow: 7d in primary,
		// empty secondary, hit attributed to "weekly".
		s.PrimaryWindowMinutes, s.PrimaryUsedPercent, s.PrimaryResetsAt = 10080, f64p(100), i64p(reset)
		s.IsHit, s.HitWindow = true, "weekly"
		return s
	}
	if _, err := store.IngestRateLimits(ctx, []usage.RateLimitSample{
		mk("openai-weekhit1", now.Add(-5*time.Minute), futureReset, "1"),
		mk("openai-weekhit2", now.Add(-5*time.Minute), pastReset, "2"),
	}); err != nil {
		t.Fatal(err)
	}

	accounts, err := store.AvailableLimits(ctx, now)
	if err != nil {
		t.Fatal(err)
	}

	live := findAvailableAccount(t, accounts, "openai", "openai-weekhit1")
	if len(live.Windows) != 1 {
		t.Fatalf("weekly-only hit windows = %+v, want exactly one 7d (no synthesized duplicate)", live.Windows)
	}
	w := live.Windows[0]
	if w.Window != "7d" || w.WindowMinutes != 10080 || !w.IsHit {
		t.Fatalf("weekly-only hit window = %+v, want 7d/10080 attributed hit", w)
	}
	if w.ResetsAt == nil || *w.ResetsAt != futureReset {
		t.Fatalf("weekly-only hit resets_at = %v, want %d preserved", w.ResetsAt, futureReset)
	}
	if w.ResetDue || w.UsedPct == nil || *w.UsedPct != 100 || w.RemainingPct == nil || *w.RemainingPct != 0 {
		t.Fatalf("weekly-only hit window = %+v, want used 100 remaining 0, not reset-due", w)
	}

	due := findAvailableAccount(t, accounts, "openai", "openai-weekhit2")
	if len(due.Windows) != 1 {
		t.Fatalf("reset-due weekly hit windows = %+v, want exactly one 7d", due.Windows)
	}
	dw := due.Windows[0]
	if !dw.ResetDue || dw.UsedPct != nil || dw.RemainingPct != nil {
		t.Fatalf("reset-due weekly hit = %+v, want reset_due with null percentages", dw)
	}
	if dw.ResetsAt == nil || *dw.ResetsAt != pastReset || !dw.IsHit {
		t.Fatalf("reset-due weekly hit resets_at/is_hit = %+v, want %d/true", dw, pastReset)
	}
}

// Hit attribution follows the classified window, not the column position: a
// "5h" hit whose 5h window rides in the secondary columns claims the hit
// there, with its resets_at preserved.
func TestAvailableLimitsHitAttributionFollowsClassifiedWindow(t *testing.T) {
	ctx := context.Background()
	store, err := OpenWithLocation(filepath.Join(t.TempDir(), "tokemon.db"), catalog.Empty(), time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	now := time.Now().UTC().Truncate(time.Second)
	reset := now.Add(2 * time.Hour).Unix()
	s := availTestSample("m1", "codex-rollout", "openai", "openai-sechit1", "codex", now.Add(-5*time.Minute), "1")
	s.SecondaryWindowMinutes, s.SecondaryUsedPercent, s.SecondaryResetsAt = 300, f64p(100), i64p(reset)
	s.IsHit, s.HitWindow = true, "5h"
	if _, err := store.IngestRateLimits(ctx, []usage.RateLimitSample{s}); err != nil {
		t.Fatal(err)
	}

	accounts, err := store.AvailableLimits(ctx, now)
	if err != nil {
		t.Fatal(err)
	}
	acct := findAvailableAccount(t, accounts, "openai", "openai-sechit1")
	if len(acct.Windows) != 1 {
		t.Fatalf("windows = %+v, want exactly one 5h", acct.Windows)
	}
	w := acct.Windows[0]
	if w.Window != "5h" || !w.IsHit || w.ResetsAt == nil || *w.ResetsAt != reset {
		t.Fatalf("secondary-position 5h hit = %+v, want attributed hit with resets_at preserved", w)
	}
}

// Regression (review round 1, fix 2): valid adapters emit hit_window="unknown"
// rows with zero-length windows. Such unclassifiable rows must not create
// ghost accounts with empty machines; a detected account for the same key
// still surfaces as a clean hint entry.
func TestAvailableLimitsUnknownHitRowCreatesNoGhostAccount(t *testing.T) {
	ctx := context.Background()
	store, err := OpenWithLocation(filepath.Join(t.TempDir(), "tokemon.db"), catalog.Empty(), time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	now := time.Now().UTC().Truncate(time.Second)

	ghost := availTestSample("m1", "claude-transcript", "anthropic", "anthropic-ghost1", "claude", now.Add(-5*time.Minute), "1")
	ghost.Tool = "claude-code"
	ghost.IsHit, ghost.HitWindow = true, "unknown" // both window lengths 0, no percentages

	emptyKeyGhost := availTestSample("m9", "antigravity-log", "google", "", "gemini", now.Add(-5*time.Minute), "2")
	emptyKeyGhost.IsHit, emptyKeyGhost.HitWindow = true, "unknown"

	if _, err := store.IngestRateLimits(ctx, []usage.RateLimitSample{ghost, emptyKeyGhost}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertDetectedAccounts(ctx, "m9", []usage.DetectedAccount{
		{Provider: "anthropic", Tool: "claude-code", AccountKey: "anthropic-ghost1", PlanName: "Claude Pro"},
	}); err != nil {
		t.Fatal(err)
	}

	accounts, err := store.AvailableLimits(ctx, now)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range accounts {
		if a.Provider == "google" {
			t.Fatalf("unclassifiable empty-key unknown-hit row created ghost account: %+v", a)
		}
		if len(a.Windows) == 0 && len(a.Machines) == 0 {
			t.Fatalf("ghost account with no windows and no machines: %+v", a)
		}
	}
	hint := findAvailableAccount(t, accounts, "anthropic", "anthropic-ghost1")
	if hint.HasSample || len(hint.Windows) != 0 || len(hint.Machines) != 1 || hint.Machines[0] != "m9" || hint.PlanName != "Claude Pro" {
		t.Fatalf("detected hint for unknown-hit account = %+v, want has_sample=false with detected machine/plan", hint)
	}
	if len(accounts) != 1 {
		t.Fatalf("accounts = %+v, want only the detected hint entry", accounts)
	}
}

func TestAvailableLimitsEmptyStore(t *testing.T) {
	ctx := context.Background()
	store, err := OpenWithLocation(filepath.Join(t.TempDir(), "tokemon.db"), catalog.Empty(), time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	accounts, err := store.AvailableLimits(ctx, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if accounts == nil || len(accounts) != 0 {
		t.Fatalf("empty store accounts = %+v, want non-nil empty", accounts)
	}
}

func TestAvailableLimitsCreditAllowance(t *testing.T) {
	store := openCompletionTestStore(t)
	now := time.Now().UTC().Truncate(time.Second)
	used, limit, reset := 38.0, 30.0, now.Add(8*24*time.Hour).Unix()
	sample := usage.RateLimitSample{
		SampleID:   usage.DeterministicRateLimitID("m1", "mistral-billing", "mistral", "mistral-9c0d1e2f", "vibe", now.Format(time.RFC3339), "1"),
		ObservedAt: now, MachineID: "m1", Provider: "mistral", AccountKey: "mistral-9c0d1e2f", Tool: "vibe", LimitID: "vibe",
		PrimaryWindowMinutes: 43200, PrimaryUsedPercent: &used, PrimaryResetsAt: &reset, LimitAmount: &limit, Currency: "USD", Source: "mistral-billing",
	}
	if _, err := store.IngestRateLimits(context.Background(), []usage.RateLimitSample{sample}); err != nil {
		t.Fatal(err)
	}
	accounts, err := store.AvailableLimits(context.Background(), now)
	if err != nil || len(accounts) != 1 || len(accounts[0].Windows) != 1 {
		t.Fatalf("accounts = %+v err = %v", accounts, err)
	}
	w := accounts[0].Windows[0]
	if w.Window != "30d" || w.LimitAmount == nil || *w.LimitAmount != 30 || w.RemainingAmount == nil || *w.RemainingAmount < 18.59 || *w.RemainingAmount > 18.61 || w.Currency != "USD" {
		t.Fatalf("credit window = %+v", w)
	}
	// Past its reset the allowance is known but the balance is not.
	accounts, _ = store.AvailableLimits(context.Background(), now.Add(9*24*time.Hour))
	if w := accounts[0].Windows[0]; w.RemainingAmount != nil || w.LimitAmount == nil {
		t.Fatalf("reset credit window = %+v, want unknown balance", w)
	}
	sample.Currency = ""
	if sample.Validate() == nil {
		t.Fatal("amount without a currency passed validation")
	}
}

func TestAvailableLimitsFreeCodexOverridesStalePlusDetection(t *testing.T) {
	store := openCompletionTestStore(t)
	now := time.Now().UTC().Truncate(time.Second)
	used30d := 60.0
	reset30d := now.Add(11 * 24 * time.Hour).Unix()
	past5h := now.Add(-20 * 24 * time.Hour).Unix()
	usedOld5h := 10.0

	if _, err := store.IngestRateLimits(context.Background(), []usage.RateLimitSample{
		{
			SampleID:             usage.DeterministicRateLimitID("m1", "codex-rollout", "openai", "openai-a96f03a9", "codex", now.Add(-21*24*time.Hour).Format(time.RFC3339), "1"),
			ObservedAt:           now.Add(-21 * 24 * time.Hour),
			MachineID:            "m1",
			Provider:             "openai",
			AccountKey:           "openai-a96f03a9",
			Tool:                 "codex",
			LimitID:              "codex",
			PlanType:             "plus",
			PrimaryWindowMinutes: 300,
			PrimaryUsedPercent:   &usedOld5h,
			PrimaryResetsAt:      &past5h,
			Source:               "codex-rollout",
		},
		{
			SampleID:             usage.DeterministicRateLimitID("m1", "codex-rollout", "openai", "openai-a96f03a9", "codex", now.Add(-15*24*time.Hour).Format(time.RFC3339), "2"),
			ObservedAt:           now.Add(-15 * 24 * time.Hour),
			MachineID:            "m1",
			Provider:             "openai",
			AccountKey:           "openai-a96f03a9",
			Tool:                 "codex",
			LimitID:              "codex",
			PlanType:             "free",
			PrimaryWindowMinutes: 43200,
			PrimaryUsedPercent:   &used30d,
			PrimaryResetsAt:      &reset30d,
			Source:               "codex-rollout",
		},
	}); err != nil {
		t.Fatal(err)
	}
	// Simulate another machine (e.g. fx505) still reporting a stale Plus auth cache.
	if err := store.UpsertDetectedAccounts(context.Background(), "fx505", []usage.DetectedAccount{
		{Provider: "openai", Tool: "codex", AccountKey: "openai-a96f03a9", PlanName: "ChatGPT Plus", PlanTier: "plus", BillingMode: "subscription"},
	}); err != nil {
		t.Fatal(err)
	}

	accounts, err := store.AvailableLimits(context.Background(), now)
	if err != nil {
		t.Fatal(err)
	}
	if len(accounts) != 1 {
		t.Fatalf("accounts = %d, want 1", len(accounts))
	}
	if accounts[0].PlanName != "ChatGPT Free" {
		t.Fatalf("PlanName = %q, want %q", accounts[0].PlanName, "ChatGPT Free")
	}
}

func TestCodexRolloutCrossAccountDedupAndMigration(t *testing.T) {
	ctx := context.Background()
	store := openCompletionTestStore(t)
	now := time.Now().UTC().Truncate(time.Second)
	obsAt := now.Add(-16 * 24 * time.Hour)
	used30d := 60.0
	reset30d := now.Add(10 * 24 * time.Hour).Unix()

	orig := usage.RateLimitSample{
		SampleID:             usage.DeterministicRateLimitID("m1", "codex-rollout", "openai", "openai-a96f03a9", "codex", obsAt.Format(time.RFC3339Nano), "dup"),
		ObservedAt:           obsAt,
		MachineID:            "m1",
		Provider:             "openai",
		AccountKey:           "openai-a96f03a9",
		Tool:                 "codex",
		LimitID:              "codex",
		PlanType:             "free",
		PrimaryWindowMinutes: 43200,
		PrimaryUsedPercent:   &used30d,
		PrimaryResetsAt:      &reset30d,
		Source:               "codex-rollout",
	}
	res1, err := store.IngestRateLimits(ctx, []usage.RateLimitSample{orig})
	if err != nil {
		t.Fatal(err)
	}
	if res1.Accepted != 1 || res1.Duplicates != 0 {
		t.Fatalf("first ingest = %+v, want Accepted=1 Duplicates=0", res1)
	}

	// Re-uploading the exact same rollout observation under a different
	// account_key (e.g. after switching ~/.codex/auth.json and restarting)
	// must be ignored by the partial unique index.
	reattributed := orig
	reattributed.AccountKey = "openai-cda42fcc"
	reattributed.SampleID = usage.DeterministicRateLimitID("m1", "codex-rollout", "openai", reattributed.AccountKey, "codex", obsAt.Format(time.RFC3339Nano), "dup")
	res2, err := store.IngestRateLimits(ctx, []usage.RateLimitSample{reattributed})
	if err != nil {
		t.Fatal(err)
	}
	if res2.Accepted != 0 || res2.Duplicates != 1 {
		t.Fatalf("duplicate ingest = %+v, want Accepted=0 Duplicates=1", res2)
	}

	accounts, err := store.AvailableLimits(ctx, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(accounts) != 1 || accounts[0].AccountKey != "openai-a96f03a9" {
		t.Fatalf("AvailableLimits = %+v, want only openai-a96f03a9", accounts)
	}

	// Also verify upgrading a v13 DB that already contains a cross-account
	// duplicate cleans up the later phantom copy while keeping the earliest.
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "legacy-v13.db")
	legacyStore, err := Open(dbPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := legacyStore.db.ExecContext(ctx, `DROP INDEX IF EXISTS idx_rate_limit_samples_codex_rollout_dedup`); err != nil {
		t.Fatal(err)
	}
	if _, err := legacyStore.db.ExecContext(ctx, `PRAGMA user_version = 13`); err != nil {
		t.Fatal(err)
	}
	if _, err := legacyStore.IngestRateLimits(ctx, []usage.RateLimitSample{orig, reattributed}); err != nil {
		t.Fatal(err)
	}
	if count, err := legacyStore.RateLimitSampleCount(ctx); err != nil || count != 2 {
		t.Fatalf("pre-migration count = %d (err=%v), want 2", count, err)
	}
	if err := legacyStore.Close(); err != nil {
		t.Fatal(err)
	}

	migrated, err := Open(dbPath, nil)
	if err != nil {
		t.Fatalf("reopen/migrate v13->v14: %v", err)
	}
	defer migrated.Close()
	if count, err := migrated.RateLimitSampleCount(ctx); err != nil || count != 1 {
		t.Fatalf("post-migration count = %d (err=%v), want 1", count, err)
	}
	migratedAccounts, err := migrated.AvailableLimits(ctx, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(migratedAccounts) != 1 || migratedAccounts[0].AccountKey != "openai-a96f03a9" {
		t.Fatalf("post-migration AvailableLimits = %+v, want only openai-a96f03a9", migratedAccounts)
	}
}

func hasAvailableAccount(accounts []AvailableLimitAccount, provider, accountKey string) bool {
	for _, a := range accounts {
		if a.Provider == provider && a.AccountKey == accountKey {
			return true
		}
	}
	return false
}

// TestAvailableLimitsBareProviderHintFolding covers the ghost provider-only
// hint row from issue #98: provider-keyed sources (OpenCode's auth.json) report
// account_key == provider ("openai"), which surfaced in AvailableLimits as a
// bare "No live data" row next to the keyed accounts for the same provider.
func TestAvailableLimitsBareProviderHintFolding(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	reset := now.Add(2 * time.Hour).Unix()

	// bareOpenCodeRow mirrors the live #98 payload: OpenCode reports an OpenAI
	// OAuth login keyed by the provider name alone.
	bareOpenCodeRow := usage.DetectedAccount{
		Provider: "openai", Tool: "opencode", AccountKey: "openai",
		PlanName: "Openai", Source: "opencode-auth",
	}
	keyedRow := usage.DetectedAccount{
		Provider: "openai", Tool: "codex", AccountKey: "openai-652982ec",
		PlanName: "ChatGPT Pro", PlanTier: "pro", BillingMode: "subscription",
		SuggestedUSD: 200, Source: "codex-auth",
	}

	newStore := func(t *testing.T) *Store {
		t.Helper()
		store, err := OpenWithLocation(filepath.Join(t.TempDir(), "tokemon.db"), catalog.Empty(), time.UTC)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { store.Close() })
		return store
	}
	seedDetected := func(t *testing.T, store *Store, machine string, rows ...usage.DetectedAccount) {
		t.Helper()
		if err := store.UpsertDetectedAccounts(ctx, machine, rows); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("folded when the keyed sibling is sampled", func(t *testing.T) {
		store := newStore(t)
		seedDetected(t, store, "Kartikeys-MacBook-Air-2", bareOpenCodeRow, keyedRow)
		sample := availTestSample("Kartikeys-MacBook-Air-2", "codex-rollout", "openai", "openai-652982ec", "codex", now.Add(-5*time.Minute), "1")
		sample.PrimaryWindowMinutes, sample.PrimaryUsedPercent, sample.PrimaryResetsAt = 300, f64p(40), &reset
		if _, err := store.IngestRateLimits(ctx, []usage.RateLimitSample{sample}); err != nil {
			t.Fatal(err)
		}

		accounts, err := store.AvailableLimits(ctx, now)
		if err != nil {
			t.Fatal(err)
		}
		if hasAvailableAccount(accounts, "openai", "openai") {
			t.Fatalf("bare provider-only row must be folded, got %+v", accounts)
		}
		keyed := findAvailableAccount(t, accounts, "openai", "openai-652982ec")
		if !keyed.HasSample || keyed.PlanName != "ChatGPT Pro" {
			t.Fatalf("keyed account must keep its sample and plan: %+v", keyed)
		}
	})

	t.Run("folded when the keyed sibling is only a detected hint", func(t *testing.T) {
		store := newStore(t)
		sibling := keyedRow
		sibling.AccountKey = "openai-1111aaaa"
		seedDetected(t, store, "m1", bareOpenCodeRow, sibling)

		accounts, err := store.AvailableLimits(ctx, now)
		if err != nil {
			t.Fatal(err)
		}
		if hasAvailableAccount(accounts, "openai", "openai") {
			t.Fatalf("bare row must be folded next to a keyed hint, got %+v", accounts)
		}
		hint := findAvailableAccount(t, accounts, "openai", "openai-1111aaaa")
		if hint.HasSample || len(hint.Windows) != 0 {
			t.Fatalf("keyed hint must stay a hint: %+v", hint)
		}
	})

	t.Run("standalone bare row is preserved", func(t *testing.T) {
		store := newStore(t)
		seedDetected(t, store, "m1", bareOpenCodeRow)

		accounts, err := store.AvailableLimits(ctx, now)
		if err != nil {
			t.Fatal(err)
		}
		kept := findAvailableAccount(t, accounts, "openai", "openai")
		if kept.HasSample || kept.PlanName != "Openai" || len(kept.Machines) != 1 || kept.Machines[0] != "m1" {
			t.Fatalf("standalone bare row must survive intact: %+v", kept)
		}
	})

	t.Run("kept when another machine reports the bare row alone", func(t *testing.T) {
		store := newStore(t)
		seedDetected(t, store, "m1", bareOpenCodeRow, keyedRow)
		seedDetected(t, store, "m2", bareOpenCodeRow)

		accounts, err := store.AvailableLimits(ctx, now)
		if err != nil {
			t.Fatal(err)
		}
		kept := findAvailableAccount(t, accounts, "openai", "openai")
		if len(kept.Machines) != 2 || kept.Machines[0] != "m1" || kept.Machines[1] != "m2" {
			t.Fatalf("bare row must survive while a machine lacks a keyed account: %+v", kept)
		}
	})

	t.Run("bare row with live samples is kept", func(t *testing.T) {
		store := newStore(t)
		seedDetected(t, store, "m1", bareOpenCodeRow, keyedRow)
		sample := availTestSample("m1", "codex-rollout", "openai", "openai", "codex", now.Add(-3*time.Minute), "bare")
		sample.PrimaryWindowMinutes, sample.PrimaryUsedPercent, sample.PrimaryResetsAt = 300, f64p(60), &reset
		if _, err := store.IngestRateLimits(ctx, []usage.RateLimitSample{sample}); err != nil {
			t.Fatal(err)
		}

		accounts, err := store.AvailableLimits(ctx, now)
		if err != nil {
			t.Fatal(err)
		}
		kept := findAvailableAccount(t, accounts, "openai", "openai")
		if !kept.HasSample {
			t.Fatalf("a sampled bare row must never be dropped silently: %+v", kept)
		}
		window := findAvailableWindow(t, kept, "5h")
		if window.UsedPct == nil || *window.UsedPct != 60 {
			t.Fatalf("sampled bare window = %+v, want used_pct 60", window)
		}
	})

	t.Run("other providers are untouched", func(t *testing.T) {
		store := newStore(t)
		zaiRow := usage.DetectedAccount{Provider: "zai", Tool: "zcode", AccountKey: "zai", PlanName: "GLM Coding Plan", Source: "zcode-setting"}
		seedDetected(t, store, "m1", bareOpenCodeRow, keyedRow, zaiRow)

		accounts, err := store.AvailableLimits(ctx, now)
		if err != nil {
			t.Fatal(err)
		}
		kept := findAvailableAccount(t, accounts, "zai", "zai")
		if kept.HasSample || kept.PlanName != "GLM Coding Plan" {
			t.Fatalf("provider-scoped bare row must survive: %+v", kept)
		}
	})
}

// codexMonthlyWindowSamples seeds one Codex sample carrying a single primary
// window of the given length, observed the given distance in the past.
func codexMonthlyWindowSamples(store *Store, t *testing.T, now time.Time, machine, accountKey, limitID, planType string, windowMinutes int, used float64, resetAt int64, ago time.Duration, salt string) {
	t.Helper()
	observed := now.Add(-ago)
	sample := availTestSample(machine, "codex-rollout", "openai", accountKey, limitID, observed, salt)
	sample.PlanType = planType
	sample.PrimaryWindowMinutes, sample.PrimaryUsedPercent, sample.PrimaryResetsAt = windowMinutes, f64p(used), &resetAt
	if _, err := store.IngestRateLimits(context.Background(), []usage.RateLimitSample{sample}); err != nil {
		t.Fatalf("ingest %s/%dm: %v", salt, windowMinutes, err)
	}
}

func TestAvailableLimitsDropsSupersededCodexMonthlyWindow(t *testing.T) {
	store := openCompletionTestStore(t)
	now := time.Now().UTC().Truncate(time.Second)
	reset7d := now.Add(72 * time.Hour).Unix()
	reset30d := now.Add(11 * 24 * time.Hour).Unix()

	// The live #99 shape: a paid account keeps the 30d window a Free-era
	// rollout wrote on 2026-12-10 next to the fresh 7d hit.
	codexMonthlyWindowSamples(store, t, now, "m1", "openai-cda42fcc", "codex", "free", 43200, 60, reset30d, 13*24*time.Hour, "stale-30d")
	codexMonthlyWindowSamples(store, t, now, "m1", "openai-cda42fcc", "codex", "plus", 10080, 45, reset7d, 3*time.Minute, "fresh-7d")

	accounts, err := store.AvailableLimits(context.Background(), now)
	if err != nil {
		t.Fatal(err)
	}
	account := findAvailableAccount(t, accounts, "openai", "openai-cda42fcc")
	if len(account.Windows) != 1 || account.Windows[0].Window != "7d" {
		t.Fatalf("windows = %+v, want only the newer 7d", account.Windows)
	}
	if account.Windows[0].UsedPct == nil || *account.Windows[0].UsedPct != 45 {
		t.Fatalf("7d window = %+v, want used_pct 45", account.Windows[0])
	}
	// The machine that last reported the account must stay reported even
	// though the sample backing it was suppressed.
	if len(account.Machines) != 1 || account.Machines[0] != "m1" {
		t.Fatalf("machines = %v, want [m1]", account.Machines)
	}

	blob, err := json.Marshal(account)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(blob), `"window":"30d"`) {
		t.Fatalf("suppressed 30d window still serialized: %s", blob)
	}
}

func TestAvailableLimitsKeepsSupersededCodexMonthlyWindowWhenNewer(t *testing.T) {
	store := openCompletionTestStore(t)
	now := time.Now().UTC().Truncate(time.Second)
	past5h := now.Add(-20 * 24 * time.Hour).Unix()
	past7d := now.Add(-18 * 24 * time.Hour).Unix()
	reset30d := now.Add(11 * 24 * time.Hour).Unix()

	// Paid-era short windows, then a downgrade back to Free whose 30d sample
	// is the newest observation: it is the account's current shape.
	codexMonthlyWindowSamples(store, t, now, "m1", "openai-downgrade1", "codex", "plus", 300, 10, past5h, 21*24*time.Hour, "old-5h")
	codexMonthlyWindowSamples(store, t, now, "m1", "openai-downgrade1", "codex", "plus", 10080, 70, past7d, 18*24*time.Hour, "old-7d")
	codexMonthlyWindowSamples(store, t, now, "m1", "openai-downgrade1", "codex", "free", 43200, 60, reset30d, 15*24*time.Hour, "new-30d")

	accounts, err := store.AvailableLimits(context.Background(), now)
	if err != nil {
		t.Fatal(err)
	}
	account := findAvailableAccount(t, accounts, "openai", "openai-downgrade1")
	monthly := findAvailableWindow(t, account, "30d")
	if monthly.UsedPct == nil || *monthly.UsedPct != 60 {
		t.Fatalf("newer 30d window = %+v, want used_pct 60 preserved", monthly)
	}
	if account.PlanName != "ChatGPT Free" {
		t.Fatalf("plan = %q, want ChatGPT Free", account.PlanName)
	}
}

func TestAvailableLimitsKeepsSoleCodexMonthlyWindow(t *testing.T) {
	store := openCompletionTestStore(t)
	now := time.Now().UTC().Truncate(time.Second)
	reset30d := now.Add(11 * 24 * time.Hour).Unix()

	// A Free account reports nothing but its 30d window; there is no newer
	// short window to supersede it.
	codexMonthlyWindowSamples(store, t, now, "m1", "openai-free0001", "codex", "free", 43200, 60, reset30d, 2*time.Minute, "free-30d")

	accounts, err := store.AvailableLimits(context.Background(), now)
	if err != nil {
		t.Fatal(err)
	}
	account := findAvailableAccount(t, accounts, "openai", "openai-free0001")
	if len(account.Windows) != 1 {
		t.Fatalf("windows = %+v, want the single 30d kept", account.Windows)
	}
	monthly := findAvailableWindow(t, account, "30d")
	if monthly.UsedPct == nil || *monthly.UsedPct != 60 || monthly.RemainingPct == nil || *monthly.RemainingPct != 40 {
		t.Fatalf("free 30d window = %+v, want used 60 remaining 40", monthly)
	}
	if account.PlanName != "ChatGPT Free" {
		t.Fatalf("plan = %q, want ChatGPT Free", account.PlanName)
	}
}

func TestAvailableLimitsKeepsMonthlyWindowOutsideCodexScope(t *testing.T) {
	store := openCompletionTestStore(t)
	now := time.Now().UTC().Truncate(time.Second)
	reset7d := now.Add(72 * time.Hour).Unix()
	reset30d := now.Add(8 * 24 * time.Hour).Unix()

	// Another provider's monthly allowance, with a newer short window under
	// the same limit_id, keeps its 30d: only openai is in scope.
	vibe30d := availTestSample("m1", "mistral-billing", "mistral", "mistral-9c0d1e2f", "vibe", now.Add(-30*24*time.Hour), "vibe-30d")
	vibe30d.PrimaryWindowMinutes, vibe30d.PrimaryUsedPercent, vibe30d.PrimaryResetsAt = 43200, f64p(38), &reset30d
	vibe7d := availTestSample("m1", "mistral-billing", "mistral", "mistral-9c0d1e2f", "vibe", now.Add(-2*time.Minute), "vibe-7d")
	vibe7d.PrimaryWindowMinutes, vibe7d.PrimaryUsedPercent, vibe7d.PrimaryResetsAt = 10080, f64p(12), &reset7d
	// An OpenAI 30d window under a limit_id with no short sibling survives,
	// proving the drop is scoped per limit_id rather than per account.
	other30d := availTestSample("m1", "some-rollout", "openai", "openai-scope0001", "beta-budget", now.Add(-30*24*time.Hour), "beta-30d")
	other30d.PrimaryWindowMinutes, other30d.PrimaryUsedPercent, other30d.PrimaryResetsAt = 43200, f64p(20), &reset30d
	main7d := availTestSample("m1", "codex-rollout", "openai", "openai-scope0001", "codex", now.Add(-2*time.Minute), "main-7d")
	main7d.PrimaryWindowMinutes, main7d.PrimaryUsedPercent, main7d.PrimaryResetsAt = 10080, f64p(50), &reset7d

	if _, err := store.IngestRateLimits(context.Background(), []usage.RateLimitSample{vibe30d, vibe7d, other30d, main7d}); err != nil {
		t.Fatalf("ingest: %v", err)
	}

	accounts, err := store.AvailableLimits(context.Background(), now)
	if err != nil {
		t.Fatal(err)
	}
	mistral := findAvailableAccount(t, accounts, "mistral", "mistral-9c0d1e2f")
	if len(mistral.Windows) != 2 {
		t.Fatalf("mistral windows = %+v, want 30d and 7d kept", mistral.Windows)
	}
	if monthly := findAvailableWindow(t, mistral, "30d"); monthly.UsedPct == nil || *monthly.UsedPct != 38 {
		t.Fatalf("mistral 30d = %+v, want used_pct 38 kept", monthly)
	}

	openai := findAvailableAccount(t, accounts, "openai", "openai-scope0001")
	if len(openai.Windows) != 2 {
		t.Fatalf("openai windows = %+v, want beta 30d and codex 7d kept", openai.Windows)
	}
	scoped := findAvailableWindow(t, openai, "30d")
	if scoped.LimitID != "beta-budget" {
		t.Fatalf("kept 30d = %+v, want the beta-budget window", scoped)
	}
}
