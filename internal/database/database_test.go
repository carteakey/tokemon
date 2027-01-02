package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tokemon/tokemon/internal/catalog"
	"github.com/tokemon/tokemon/internal/usage"
)

func TestOpenBacksUpExistingDatabaseBeforeMigration(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "tokemon.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE sentinel (value TEXT); INSERT INTO sentinel VALUES ('preserved')`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	store, err := Open(path, catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	store.Close()
	backups, err := filepath.Glob(filepath.Join(directory, "backups", fmt.Sprintf("tokemon-v0-before-v%d-*.db", databaseSchemaVersion)))
	if err != nil || len(backups) != 1 {
		t.Fatalf("backups = %v, err = %v", backups, err)
	}
	backup, err := sql.Open("sqlite", backups[0])
	if err != nil {
		t.Fatal(err)
	}
	defer backup.Close()
	var value string
	if err := backup.QueryRow(`SELECT value FROM sentinel`).Scan(&value); err != nil || value != "preserved" {
		t.Fatalf("backup value = %q, err = %v", value, err)
	}

	reopened, err := Open(path, catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	reopened.Close()
	backups, _ = filepath.Glob(filepath.Join(directory, "backups", "*.db"))
	if len(backups) != 1 {
		t.Fatalf("ordinary restart created another backup: %v", backups)
	}
}

func TestOpenUsesWALForFileDatabase(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "tokemon.db"), catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	var journalMode string
	if err := store.db.QueryRow("PRAGMA journal_mode").Scan(&journalMode); err != nil {
		t.Fatal(err)
	}
	if !strings.EqualFold(journalMode, "wal") {
		t.Fatalf("journal mode = %q, want wal", journalMode)
	}
}

// LifetimeTokens runs twice per ingest batch and once per evolution recompute;
// without the covering partial index both become full-table scans that grow
// with the usage history.
func TestLifetimeTokensUsesCoveringIndex(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "tokemon.db"), catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	var indexName string
	if err := store.db.QueryRow(`SELECT name FROM sqlite_master WHERE type = 'index' AND name = 'idx_usage_events_total_tokens'`).Scan(&indexName); err != nil {
		t.Fatalf("covering index missing after migration: %v", err)
	}
	rows, err := store.db.Query(`EXPLAIN QUERY PLAN ` + lifetimeTokensQuery)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var id, parent, notUsed int
		var detail string
		if err := rows.Scan(&id, &parent, &notUsed, &detail); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(detail, "USING COVERING INDEX idx_usage_events_total_tokens") {
			t.Fatalf("lifetime tokens query plan = %q, want covering index scan", detail)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
}

// Overview's by-model and by-project GROUP BYs carry the dashboard's most
// expensive aggregates (distinct-thread concats + sums); both must run as
// covering index scans instead of full table scans with temp b-trees.
func TestOverviewGroupQueriesUseCoveringIndexes(t *testing.T) {
	store, err := Open(t.TempDir()+"/tokemon.db", catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	cases := []struct{ name, query, index string }{
		{"by-model", `SELECT COALESCE(NULLIF(canonical_model, ''), raw_model),
COUNT(DISTINCT CASE WHEN NULLIF(session_id, '') IS NOT NULL THEN machine_id || char(31) || provider || char(31) || tool || char(31) || session_id END),
COALESCE(SUM(total_tokens), 0), COALESCE(SUM(cost), 0)
FROM usage_events GROUP BY 1 ORDER BY 3 DESC`, "idx_usage_events_model_sessions"},
		{"by-project", `SELECT project, COALESCE(SUM(total_tokens), 0),
COUNT(DISTINCT CASE WHEN NULLIF(session_id, '') IS NOT NULL THEN machine_id || char(31) || provider || char(31) || tool || char(31) || session_id END),
COUNT(DISTINCT machine_id)
FROM usage_events GROUP BY project ORDER BY 2 DESC`, "idx_usage_events_project_sessions"},
	}
	for _, tc := range cases {
		rows, err := store.db.Query(`EXPLAIN QUERY PLAN ` + tc.query)
		if err != nil {
			t.Fatal(err)
		}
		covered := false
		for rows.Next() {
			var id, parent, notUsed int
			var detail string
			if err := rows.Scan(&id, &parent, &notUsed, &detail); err != nil {
				rows.Close()
				t.Fatal(err)
			}
			if strings.Contains(detail, "USING COVERING INDEX "+tc.index) {
				covered = true
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		if !covered {
			t.Errorf("%s query plan lost its covering index %s", tc.name, tc.index)
		}
	}
}

func TestRecordHeartbeatRoundTripsMachineMetadata(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "tokemon.db"), catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	err = store.RecordHeartbeat(context.Background(), AgentHeartbeat{
		MachineID: "machine", AgentVersion: "0.3.0", OperatingSystem: "darwin", Architecture: "arm64",
		Adapters: []string{"openclaw", "codex", "codex"}, SourceCount: 3, SourceErrorCount: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	machines, err := store.Machines(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(machines) != 1 || machines[0].AgentVersion != "0.3.0" || machines[0].OperatingSystem != "darwin" || machines[0].Architecture != "arm64" || machines[0].SourceCount != 3 || machines[0].SourceErrorCount != 1 {
		t.Fatalf("machines = %+v", machines)
	}
	if got := strings.Join(machines[0].DetectedAdapters, ","); got != "codex,openclaw" {
		t.Fatalf("detected adapters = %q", got)
	}
	heartbeatSeenAt := machines[0].LastSeenAt
	if _, err := store.Ingest(context.Background(), []usage.Event{{
		SchemaVersion: usage.SchemaVersion,
		EventID:       "historical-event",
		Timestamp:     time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		MachineID:     "machine",
		Provider:      "openai",
		Model:         "gpt",
		Tool:          "codex",
		TotalTokens:   usage.Int64(1),
		TokenAccuracy: usage.AccuracyReported,
		Source:        usage.Source{Adapter: "codex", AdapterVersion: "0.6.0"},
	}}); err != nil {
		t.Fatal(err)
	}
	machines, err = store.Machines(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(machines) != 1 || machines[0].LastSeenAt != heartbeatSeenAt {
		t.Fatalf("historical event moved heartbeat last_seen_at: %+v", machines)
	}
}

func TestPeriodSummaryAndOverviewExposeTodayAndWeekContext(t *testing.T) {
	location := time.FixedZone("Test", -4*60*60)
	store, err := OpenWithLocation(filepath.Join(t.TempDir(), "tokemon.db"), catalog.Empty(), location)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	now := time.Date(2026, 8, 10, 13, 0, 0, 0, location)
	events := []usage.Event{
		{SchemaVersion: usage.SchemaVersion, EventID: "today", Timestamp: now.Add(-time.Hour), MachineID: "desk", Provider: "openai", Model: "gpt", Tool: "codex", InputTokens: usage.Int64(3), OutputTokens: usage.Int64(7), TotalTokens: usage.Int64(10), TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "codex", AdapterVersion: "test"}},
		{SchemaVersion: usage.SchemaVersion, EventID: "week-unknown", Timestamp: now.AddDate(0, 0, -2), MachineID: "desk", Provider: "openai", Model: "gpt", Tool: "codex", TokenAccuracy: usage.AccuracyUnknown, Source: usage.Source{Adapter: "codex", AdapterVersion: "test"}},
	}
	if _, err := store.Ingest(context.Background(), events); err != nil {
		t.Fatal(err)
	}
	today, err := store.PeriodSummary(context.Background(), now, now.AddDate(0, 0, 1))
	if err != nil || today.Tokens != 10 || today.Events != 1 || today.InputTokens != 3 || today.OutputTokens != 7 {
		t.Fatalf("today = %+v, err = %v", today, err)
	}
	week, err := store.PeriodSummary(context.Background(), now.AddDate(0, 0, -6), now.AddDate(0, 0, 1))
	if err != nil || week.Tokens != 10 || week.Events != 2 || week.UnknownTokens != 1 {
		t.Fatalf("week = %+v, err = %v", week, err)
	}
	overview, err := store.Overview(context.Background())
	if err != nil || overview.Today.StartDate == "" || overview.Week.StartDate == "" {
		t.Fatalf("overview context = %+v, err = %v", overview, err)
	}
}

func TestSessionsAggregateMetadataAndFilters(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "tokemon.db"), catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	now := time.Date(2026, 8, 10, 13, 0, 0, 0, time.UTC)
	events := []usage.Event{
		{SchemaVersion: usage.SchemaVersion, EventID: "session-a-1", Timestamp: now.Add(-time.Hour), MachineID: "desk", SessionID: "session-a", Project: "/private/repo", Provider: "openai", Model: "gpt", Tool: "codex", InputTokens: usage.Int64(4), OutputTokens: usage.Int64(6), TotalTokens: usage.Int64(10), DurationMS: usage.Int64(1200), Cost: usage.Float64(.25), CostEstimated: true, TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "codex", AdapterVersion: "test"}},
		{SchemaVersion: usage.SchemaVersion, EventID: "session-a-2", Timestamp: now.Add(-30 * time.Minute), MachineID: "desk", SessionID: "session-a", Project: "/private/repo", Provider: "openai", Model: "gpt", Tool: "codex", InputTokens: usage.Int64(2), OutputTokens: usage.Int64(3), TotalTokens: usage.Int64(5), DurationMS: usage.Int64(800), Cost: usage.Float64(.1), CostEstimated: true, TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "codex", AdapterVersion: "test"}},
		{SchemaVersion: usage.SchemaVersion, EventID: "session-b", Timestamp: now.Add(-2 * time.Hour), MachineID: "laptop", SessionID: "session-b", Project: "other", Provider: "anthropic", Model: "claude", Tool: "claude-code", TotalTokens: usage.Int64(9), TokenAccuracy: usage.AccuracyDerived, Source: usage.Source{Adapter: "claude-code", AdapterVersion: "test"}},
	}
	if _, err := store.Ingest(context.Background(), events); err != nil {
		t.Fatal(err)
	}
	result, err := store.Sessions(context.Background(), AnalyticsQuery{Period: "24h", Machine: "desk", Provider: "openai", Model: "gpt", Tool: "codex", Now: now})
	if err != nil || len(result) != 1 {
		t.Fatalf("sessions = %+v, err = %v", result, err)
	}
	item := result[0]
	if item.SessionID != "session-a" || item.Project != "repo" || item.InputTokens == nil || *item.InputTokens != 6 || item.OutputTokens == nil || *item.OutputTokens != 9 || item.TotalTokens == nil || *item.TotalTokens != 15 || item.Cost == nil || *item.Cost != .35 || item.DurationMS == nil || *item.DurationMS != 2000 || item.Accuracy != usage.AccuracyReported {
		t.Fatalf("aggregated session = %+v", item)
	}
	if _, err := store.Sessions(context.Background(), AnalyticsQuery{Period: "24h", Machine: "missing", Now: now}); err != nil {
		t.Fatal(err)
	}
}

func TestMachinesAtClassifiesHealthAndUsage(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "tokemon.db"), catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.RecordHeartbeat(context.Background(), AgentHeartbeat{MachineID: "connected", OperatingSystem: "darwin", SourceCount: 2, Adapters: []string{"codex"}}); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordHeartbeat(context.Background(), AgentHeartbeat{MachineID: "stale", SourceCount: 1}); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordHeartbeat(context.Background(), AgentHeartbeat{MachineID: "offline", SourceErrorCount: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`UPDATE machines SET last_seen_at = CASE id WHEN 'connected' THEN '2026-08-10T12:58:00Z' WHEN 'stale' THEN '2026-08-10T12:40:00Z' ELSE '2026-08-10T10:00:00Z' END`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Ingest(context.Background(), []usage.Event{{SchemaVersion: usage.SchemaVersion, EventID: "machine-usage", Timestamp: time.Date(2026, 8, 10, 12, 30, 0, 0, time.UTC), MachineID: "connected", Provider: "openai", Model: "gpt", Tool: "codex", TotalTokens: usage.Int64(42), TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "codex", AdapterVersion: "test"}}}); err != nil {
		t.Fatal(err)
	}
	machines, err := store.MachinesAt(context.Background(), time.Date(2026, 8, 10, 13, 0, 0, 0, time.UTC))
	if err != nil || len(machines) != 3 {
		t.Fatalf("machines = %+v, err = %v", machines, err)
	}
	byID := make(map[string]MachineInfo, len(machines))
	for _, machine := range machines {
		byID[machine.ID] = machine
	}
	if byID["connected"].Status != MachineStatusConnected || byID["stale"].Status != MachineStatusStale || byID["offline"].Status != MachineStatusOffline {
		t.Fatalf("statuses = %+v", byID)
	}
	if byID["connected"].TodayTokens != 42 || byID["connected"].WeekTokens != 42 || byID["connected"].LifetimeTokens != 42 || byID["offline"].SyncContext != "1 source error" {
		t.Fatalf("usage/sync context = %+v", byID)
	}
}

func TestMachineStatusThresholdBoundaries(t *testing.T) {
	now := time.Date(2026, 8, 10, 13, 0, 0, 0, time.UTC)
	for _, test := range []struct {
		name string
		age  time.Duration
		want string
	}{
		{name: "connected edge", age: 5 * time.Minute, want: MachineStatusConnected},
		{name: "stale start", age: 5*time.Minute + time.Nanosecond, want: MachineStatusStale},
		{name: "stale edge", age: 30 * time.Minute, want: MachineStatusStale},
		{name: "offline start", age: 30*time.Minute + time.Nanosecond, want: MachineStatusOffline},
	} {
		t.Run(test.name, func(t *testing.T) {
			seen := now.Add(-test.age).Format(time.RFC3339Nano)
			if got := machineStatus(seen, now); got != test.want {
				t.Fatalf("machineStatus(%s) = %q, want %q", test.age, got, test.want)
			}
		})
	}
}

func TestSessionsWithSortOrdersWhitelistedColumns(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "tokemon.db"), catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	session := func(id string, tokens *int64, cost *float64, duration *int64) usage.Event {
		return usage.Event{SchemaVersion: usage.SchemaVersion, EventID: "ev-" + id, Timestamp: time.Now().UTC(), MachineID: "machine", SessionID: id, Provider: "provider", Model: "model", Tool: "tool", InputTokens: tokens, OutputTokens: usage.Int64(0), TotalTokens: tokens, Cost: cost, DurationMS: duration, TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "test", AdapterVersion: "1"}}
	}
	events := []usage.Event{
		session("alpha", usage.Int64(100), usage.Float64(1.0), usage.Int64(1000)),
		session("bravo", usage.Int64(300), nil, usage.Int64(3000)),
		session("charlie", usage.Int64(200), usage.Float64(2.0), nil),
	}
	if _, err := store.Ingest(context.Background(), events); err != nil {
		t.Fatal(err)
	}
	byTokens, err := store.SessionsWithSort(context.Background(), AnalyticsQuery{}, "tokens", "asc")
	if err != nil {
		t.Fatal(err)
	}
	if len(byTokens) != 3 || byTokens[0].TotalTokens == nil || *byTokens[0].TotalTokens != 100 || *byTokens[2].TotalTokens != 300 {
		t.Fatalf("tokens asc order = %+v", byTokens)
	}
	byCost, err := store.SessionsWithSort(context.Background(), AnalyticsQuery{}, "cost", "desc")
	if err != nil {
		t.Fatal(err)
	}
	if len(byCost) != 3 || byCost[2].Cost != nil || byCost[0].Cost == nil || *byCost[0].Cost != 2.0 {
		t.Fatalf("cost desc order (unknown last) = %+v", byCost)
	}
	byDuration, err := store.SessionsWithSort(context.Background(), AnalyticsQuery{}, "duration", "asc")
	if err != nil {
		t.Fatal(err)
	}
	if len(byDuration) != 3 || byDuration[2].DurationMS != nil || byDuration[0].DurationMS == nil || *byDuration[0].DurationMS != 1000 {
		t.Fatalf("duration asc order (unknown last) = %+v", byDuration)
	}
	fallback, err := store.SessionsWithSort(context.Background(), AnalyticsQuery{}, "tokens; DROP TABLE usage_events", "asc")
	if err != nil || len(fallback) != 3 {
		t.Fatalf("injection-safe fallback failed: err=%v len=%d", err, len(fallback))
	}
}

func TestCatalogSnapshotDisclosesUncatalogedModels(t *testing.T) {
	price := 1.0
	modelCatalog := catalog.MustNew(map[string]catalog.Model{
		"alpha": {Provider: "provider", DisplayName: "Alpha", Aliases: []string{"alpha", "provider/alpha"}, Tier: "S", Pricing: catalog.Pricing{Currency: "USD", Mode: "standard", VerifiedAt: "2026-07-12", Source: "https://example.com", InputPricePerMillion: &price, OutputPricePerMillion: &price}},
	})
	store, err := Open(filepath.Join(t.TempDir(), "tokemon.db"), modelCatalog)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	events := []usage.Event{
		{SchemaVersion: usage.SchemaVersion, EventID: "catalog-event", Timestamp: time.Now().UTC(), MachineID: "machine", Provider: "provider", Model: "alpha", Tool: "tool", TotalTokens: usage.Int64(1_000_000), TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "test", AdapterVersion: "1"}},
		// raw alias form: must fold into the alpha entry, not list as uncataloged
		{SchemaVersion: usage.SchemaVersion, EventID: "alias-event", Timestamp: time.Now().UTC(), MachineID: "machine", Provider: "provider", Model: "provider/alpha", Tool: "tool", TotalTokens: usage.Int64(200_000), TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "test", AdapterVersion: "1"}},
		// unknown catalog model: disclosed, not dropped
		{SchemaVersion: usage.SchemaVersion, EventID: "mystery-event", Timestamp: time.Now().UTC(), MachineID: "machine", Provider: "provider", Model: "mystery-model", Tool: "tool", TotalTokens: usage.Int64(300_000), TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "test", AdapterVersion: "1"}},
	}
	if _, err := store.Ingest(context.Background(), events); err != nil {
		t.Fatal(err)
	}
	snapshot, err := store.CatalogSnapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.PricedTokens != 1_200_000 || snapshot.ObservedTokens != 1_500_000 {
		t.Fatalf("coverage = priced %d of observed %d, want 1200000 of 1500000", snapshot.PricedTokens, snapshot.ObservedTokens)
	}
	if len(snapshot.Uncataloged) != 1 || snapshot.Uncataloged[0].ID != "mystery-model" || snapshot.Uncataloged[0].Tokens != 300_000 || snapshot.Uncataloged[0].Events != 1 {
		t.Fatalf("uncataloged = %+v", snapshot.Uncataloged)
	}
	var alpha *CatalogEntry
	for i := range snapshot.Models {
		if snapshot.Models[i].ID == "alpha" {
			alpha = &snapshot.Models[i]
		}
	}
	if alpha == nil || alpha.UsageTokens != 1_200_000 || alpha.UsageEvents != 2 {
		t.Fatalf("alias usage did not fold into the catalog model: %+v", alpha)
	}
}

func TestBundledCatalogCoversObservedModels(t *testing.T) {
	// Fixture from the 2026-11-07 audit of the live deployment
	// (SELECT COALESCE(NULLIF(canonical_model,''),raw_model) FROM usage_events
	// GROUP BY 1): every distinct model observed in real usage. Each one must
	// either resolve into the bundled catalog or be explicitly disclosed as
	// uncataloged by the snapshot — never silently dropped or invented into.
	observed := []string{
		"gpt-5.6-luna", "GLM-5.3-Flash", "claude-sonnet-5-5", "claude-opus-5-5",
		"gpt-5.6-sol", "gpt-6-luna", "gpt-6.1-sol", "claude-sonnet-5", "gpt-5.5",
		"gpt-6.1-terra", "glm-5.3-flash", "claude-sonnet-4", "gpt-6-sol",
		"gpt-5.6-terra", "gpt-5.2-codex", "nvidia/nemotron-3.5-super-vl-120b-a12b",
		"codex-auto-review", "deepseek-v4-1-flash-1017", "deepseek-v4-flash-free",
		"gemini-3-flash-a", "gpt-6-astra", "space-bunny-free",
		"muse-spark-1.2-contributor-free", "unknown", "gemini-default",
		"gemini-3.6-flash", "GLM-5.3", "claude-haiku-4.5", "qwen38-flash-next-plat",
		"claude-opus-4.5-plus", "gpt-5-codex", "deepseek-ai/deepseek-v4-pro",
		"gemini-3-flash-medium-a", "gemini-3.7-flash", "claude-haiku-5-5",
		"gpt-5.4-mini", "claude-opus-4-6-thinking", "private/nvidia/nemotron-3.5-super-120b-a12b",
		"gemini-3-flash-b", "mistral-large-latest", "codestral-latest",
		"qwen3.8-flash-next-iq3_xxs-ple_q8", "<synthetic>",
	}
	// The Unknown sentinel, the adapter's default placeholder, and synthetic
	// markers are not real models: they stay disclosed as uncataloged.
	wantUncataloged := map[string]bool{"unknown": true, "gemini-default": true, "<synthetic>": true}

	bundled, err := catalog.Load(filepath.Join("..", "..", "catalog", "models.yaml"))
	if err != nil {
		t.Fatalf("load bundled catalog: %v", err)
	}
	store, err := Open(filepath.Join(t.TempDir(), "tokemon.db"), bundled)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	events := make([]usage.Event, 0, len(observed))
	for index, model := range observed {
		events = append(events, usage.Event{
			SchemaVersion: usage.SchemaVersion, EventID: fmt.Sprintf("catalog-audit-%02d", index),
			Timestamp: time.Now().UTC(), MachineID: "audit-machine", Provider: "audit",
			Model: model, Tool: "codex", InputTokens: usage.Int64(10), OutputTokens: usage.Int64(5),
			TotalTokens: usage.Int64(15), TokenAccuracy: usage.AccuracyReported,
			Source: usage.Source{Adapter: "codex", AdapterVersion: "test"},
		})
	}
	if result, err := store.Ingest(context.Background(), events); err != nil || result.Accepted != len(observed) {
		t.Fatalf("ingest = %+v, err %v", result, err)
	}

	snapshot, err := store.CatalogSnapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	gotUncataloged := make(map[string]bool, len(snapshot.Uncataloged))
	for _, item := range snapshot.Uncataloged {
		gotUncataloged[item.ID] = true
		if !wantUncataloged[item.ID] {
			t.Errorf("observed model %q is not covered by the bundled catalog; add an entry or an alias", item.ID)
		}
	}
	for id := range wantUncataloged {
		if !gotUncataloged[id] {
			t.Errorf("expected %q to stay disclosed as uncataloged, got %+v", id, snapshot.Uncataloged)
		}
	}
	// Every remaining observed model must resolve directly against the
	// bundled catalog (several fold into one entry via aliases).
	for _, model := range observed {
		if wantUncataloged[model] {
			continue
		}
		if _, _, ok := bundled.Resolve(model); !ok {
			t.Errorf("observed model %q does not resolve against the bundled catalog", model)
		}
	}
}

func TestCatalogSnapshotPricedCoverageDistinguishesUnknownMode(t *testing.T) {
	// The Tokedex coverage line must not claim usage on unknown-mode entries
	// (no published rates) as priced — the regression behind ea5ac1b8, where
	// adding unpriced catalog entries pushed the line to a false 100%.
	price := 2.0
	modelCatalog := catalog.MustNew(map[string]catalog.Model{
		"priced-model":   {Provider: "test", DisplayName: "Priced", Aliases: []string{"priced-model"}, Tier: "S", Pricing: catalog.Pricing{Currency: "USD", Mode: "standard", VerifiedAt: "2026-11-07", Source: "https://example.com", InputPricePerMillion: &price, OutputPricePerMillion: &price}},
		"awaiting-rates": {Provider: "test", DisplayName: "Awaiting Rates", Aliases: []string{"awaiting-rates", "awaiting-alias"}, Pricing: catalog.Pricing{Currency: "USD", Mode: "unknown", VerifiedAt: "2026-11-07"}},
	})
	store, err := Open(filepath.Join(t.TempDir(), "tokemon.db"), modelCatalog)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	events := []usage.Event{
		{SchemaVersion: usage.SchemaVersion, EventID: "cov-priced", Timestamp: time.Now().UTC(), MachineID: "machine", Provider: "test", Model: "priced-model", Tool: "tool", TotalTokens: usage.Int64(1_000_000), TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "test", AdapterVersion: "1"}},
		// Raw alias form of an unknown-mode entry: cataloged, not priced.
		{SchemaVersion: usage.SchemaVersion, EventID: "cov-awaiting", Timestamp: time.Now().UTC(), MachineID: "machine", Provider: "test", Model: "awaiting-alias", Tool: "tool", TotalTokens: usage.Int64(400_000), TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "test", AdapterVersion: "1"}},
		// A real model missing from the catalog.
		{SchemaVersion: usage.SchemaVersion, EventID: "cov-mystery", Timestamp: time.Now().UTC(), MachineID: "machine", Provider: "test", Model: "mystery-model", Tool: "tool", TotalTokens: usage.Int64(200_000), TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "test", AdapterVersion: "1"}},
		// Documented non-model sentinels: disclosed, never counted as models.
		{SchemaVersion: usage.SchemaVersion, EventID: "cov-sentinel", Timestamp: time.Now().UTC(), MachineID: "machine", Provider: "test", Model: "unknown", Tool: "tool", TotalTokens: usage.Int64(100_000), TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "test", AdapterVersion: "1"}},
		{SchemaVersion: usage.SchemaVersion, EventID: "cov-synthetic", Timestamp: time.Now().UTC(), MachineID: "machine", Provider: "test", Model: "<synthetic>", Tool: "tool", TotalTokens: usage.Int64(50_000), TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "test", AdapterVersion: "1"}},
	}
	if _, err := store.Ingest(context.Background(), events); err != nil {
		t.Fatal(err)
	}
	snapshot, err := store.CatalogSnapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.ObservedTokens != 1_750_000 {
		t.Errorf("observed tokens = %d, want 1750000", snapshot.ObservedTokens)
	}
	if snapshot.PricedTokens != 1_000_000 {
		t.Errorf("priced tokens = %d, want 1000000 (standard-mode rates only)", snapshot.PricedTokens)
	}
	if snapshot.CatalogedUnknownTokens != 400_000 {
		t.Errorf("cataloged unknown tokens = %d, want 400000", snapshot.CatalogedUnknownTokens)
	}
	if len(snapshot.Uncataloged) != 3 {
		t.Fatalf("uncataloged = %+v, want mystery-model plus the two sentinels", snapshot.Uncataloged)
	}
	if snapshot.UncatalogedModels != 1 {
		t.Errorf("uncataloged model count = %d, want 1 (sentinels excluded)", snapshot.UncatalogedModels)
	}
}

func TestCatalogSnapshotIncludesTierAliasesAndUsageContext(t *testing.T) {
	price := 1.0
	modelCatalog := catalog.MustNew(map[string]catalog.Model{
		"alpha": {Provider: "provider", DisplayName: "Alpha", Aliases: []string{"alpha", "provider/alpha"}, Tier: "S", Pricing: catalog.Pricing{Currency: "USD", Mode: "standard", VerifiedAt: "2026-07-12", Source: "https://example.com", InputPricePerMillion: &price, OutputPricePerMillion: &price}},
		"beta":  {Provider: "provider", DisplayName: "Beta", Aliases: []string{"beta"}, Tier: "Unranked", Pricing: catalog.Pricing{Currency: "USD", Mode: "standard", VerifiedAt: "2026-07-12", Source: "https://example.com", InputPricePerMillion: &price, OutputPricePerMillion: &price}},
	})
	store, err := Open(filepath.Join(t.TempDir(), "tokemon.db"), modelCatalog)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err := store.Ingest(context.Background(), []usage.Event{{SchemaVersion: usage.SchemaVersion, EventID: "catalog-event", Timestamp: time.Now().UTC(), MachineID: "machine", Provider: "provider", Model: "provider/alpha", CanonicalModel: "alpha", Tool: "tool", TotalTokens: usage.Int64(10), TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "test", AdapterVersion: "1"}}}); err != nil {
		t.Fatal(err)
	}
	snapshot, err := store.CatalogSnapshot(context.Background())
	if err != nil || len(snapshot.Models) != 2 || snapshot.SchemaVersion != catalog.SchemaVersion {
		t.Fatalf("snapshot = %+v, err = %v", snapshot, err)
	}
	if snapshot.Models[0].ID != "alpha" || snapshot.Models[0].Tier != "S" || snapshot.Models[0].UsageTokens != 10 || snapshot.Models[0].Context != "Observed in usage" || len(snapshot.Models[0].Aliases) != 2 {
		t.Fatalf("catalog model = %+v", snapshot.Models[0])
	}
}

func TestReadyAndStaleAgentsUseSQLiteState(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "tokemon.db"), catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Ready(context.Background()); err != nil {
		store.Close()
		t.Fatalf("ready before close: %v", err)
	}
	if err := store.RecordHeartbeat(context.Background(), AgentHeartbeat{MachineID: "machine"}); err != nil {
		store.Close()
		t.Fatal(err)
	}
	stale, err := store.StaleAgents(context.Background(), time.Now().UTC().Add(time.Minute))
	if err != nil || stale != 1 {
		store.Close()
		t.Fatalf("stale agents = %d, err = %v, want 1", stale, err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if err := store.Ready(context.Background()); err == nil {
		t.Fatal("ready after close unexpectedly succeeded")
	}
}

func TestDisplayAliasesRoundTrip(t *testing.T) {
	store, err := Open(t.TempDir()+"/tokemon.db", catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	if err := store.SetDisplayAlias(context.Background(), AliasKindModel, "claude-sonnet-4", "Sonnet 4"); err != nil {
		t.Fatal(err)
	}
	if err := store.SetDisplayAlias(context.Background(), AliasKindMachine, "machine-1", "Desk"); err != nil {
		t.Fatal(err)
	}
	aliases, err := store.DisplayAliases(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(aliases) != 2 || aliases[0].Kind != AliasKindMachine || aliases[1].Alias != "Sonnet 4" {
		t.Fatalf("aliases = %+v", aliases)
	}
	if err := store.SetDisplayAlias(context.Background(), AliasKindMachine, "machine-1", ""); err != nil {
		t.Fatal(err)
	}
	aliases, err = store.DisplayAliases(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(aliases) != 1 || aliases[0].Kind != AliasKindModel {
		t.Fatalf("aliases after clear = %+v", aliases)
	}
}

func TestPruneBackupsKeepsNewestFiles(t *testing.T) {
	directory := t.TempDir()
	for _, name := range []string{"tokemon-1.db", "tokemon-2.db", "tokemon-3.db", "other.db"} {
		if err := os.WriteFile(filepath.Join(directory, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := pruneBackups(directory, "tokemon-", 2); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	want := []string{"other.db", "tokemon-2.db", "tokemon-3.db"}
	if fmt.Sprint(names) != fmt.Sprint(want) {
		t.Fatalf("files = %v, want %v", names, want)
	}
}

func TestIngestIsIdempotentAndDerivesEvolution(t *testing.T) {
	inputPrice, outputPrice := 10.0, 20.0
	modelCatalog := catalog.MustNew(map[string]catalog.Model{
		"test-model": {
			Provider: "test", DisplayName: "Test Model", Aliases: []string{"raw-model"},
			Pricing: catalog.Pricing{Currency: "USD", Mode: "standard", VerifiedAt: "2026-07-12", Source: "https://example.com/pricing", InputPricePerMillion: &inputPrice, OutputPricePerMillion: &outputPrice},
		},
	})
	store, err := Open(t.TempDir()+"/tokemon.db", modelCatalog)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	event := usage.Event{
		SchemaVersion: usage.SchemaVersion,
		EventID:       "event-1",
		Timestamp:     time.Date(2026, 7, 11, 18, 42, 0, 0, time.UTC),
		MachineID:     "machine-1",
		Provider:      "test-provider",
		Model:         "raw-model",
		Tool:          "generic-jsonl",
		InputTokens:   usage.Int64(2),
		OutputTokens:  usage.Int64(8),
		TotalTokens:   usage.Int64(10),
		TokenAccuracy: usage.AccuracyReported,
		Source:        usage.Source{Adapter: "generic-jsonl", AdapterVersion: "test"},
	}
	result, err := store.Ingest(context.Background(), []usage.Event{event})
	if err != nil {
		t.Fatal(err)
	}
	if result.Accepted != 1 || result.CurrentTotal != 10 || !result.Evolved || result.CurrentStage != 1 {
		t.Fatalf("unexpected first ingest: %+v", result)
	}
	result, err = store.Ingest(context.Background(), []usage.Event{event})
	if err != nil {
		t.Fatal(err)
	}
	if result.Duplicates != 1 || result.Accepted != 0 || result.CurrentTotal != 10 {
		t.Fatalf("unexpected duplicate ingest: %+v", result)
	}
	events, err := store.Events(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].CanonicalModel != "test-model" || events[0].Cost == nil {
		t.Fatalf("unexpected round-trip events: %+v", events)
	}
	overview, err := store.Overview(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if overview.EstimatedCost.Amount != 0.00018 || overview.EstimatedCost.PricedTokens != 10 || overview.EstimatedCost.UnpricedTokens != 0 {
		t.Fatalf("unexpected estimated cost summary: %+v", overview.EstimatedCost)
	}
}

func TestDetailedCodexUsageDeduplicatesMatchingRecords(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "tokemon.db"), catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	timestamp := time.Date(2026, 7, 12, 12, 0, 0, 0, time.UTC)
	detailed := func(id, session string) usage.Event {
		return usage.Event{
			SchemaVersion:    usage.SchemaVersion,
			EventID:          id,
			Timestamp:        timestamp,
			MachineID:        "machine",
			SessionID:        session,
			Provider:         "openai",
			Model:            "gpt-5.6",
			Tool:             "codex",
			InputTokens:      usage.Int64(2),
			OutputTokens:     usage.Int64(2),
			CacheReadTokens:  usage.Int64(8),
			CacheWriteTokens: usage.Int64(0),
			ReasoningTokens:  usage.Int64(1),
			TotalTokens:      usage.Int64(12),
			TokenAccuracy:    usage.AccuracyReported,
			Source:           usage.Source{Adapter: "codex", AdapterVersion: "0.4.0"},
		}
	}
	first := detailed("codex-first", "session-1")
	duplicate := detailed("codex-duplicate", "session-1")
	separateSession := detailed("codex-separate-session", "session-2")
	result, err := store.Ingest(context.Background(), []usage.Event{first, duplicate, separateSession})
	if err != nil {
		t.Fatal(err)
	}
	if result.Accepted != 2 || result.Duplicates != 1 || result.CurrentTotal != 24 {
		t.Fatalf("unexpected deduplication result: %+v", result)
	}
	events, err := store.Events(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 2 {
		t.Fatalf("stored events = %d, want 2: %+v", len(events), events)
	}
}

func TestDetailedCodexUsageMergesDedupConflictDuringRefresh(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "tokemon.db"), catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	timestamp := time.Date(2026, 7, 12, 12, 0, 0, 0, time.UTC)
	makeEvent := func(id string, total int64) usage.Event {
		return usage.Event{
			SchemaVersion: usage.SchemaVersion, EventID: id, Timestamp: timestamp,
			MachineID: "machine", SessionID: "session", Provider: "openai", Model: "gpt-5.6", Tool: "codex",
			InputTokens: usage.Int64(total), OutputTokens: usage.Int64(0), CacheReadTokens: usage.Int64(0),
			CacheWriteTokens: usage.Int64(0), ReasoningTokens: usage.Int64(0), TotalTokens: usage.Int64(total),
			TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "codex", AdapterVersion: "0.6.0"},
		}
	}
	if _, err := store.Ingest(context.Background(), []usage.Event{makeEvent("old-event", 10), makeEvent("other-event", 20)}); err != nil {
		t.Fatal(err)
	}
	refreshed := makeEvent("old-event", 20)
	result, err := store.Ingest(context.Background(), []usage.Event{refreshed})
	if err != nil {
		t.Fatal(err)
	}
	if result.Accepted != 0 || result.Duplicates != 1 || result.CurrentTotal != 20 {
		t.Fatalf("unexpected merged refresh: %+v", result)
	}
	events, err := store.Events(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].EventID != "old-event" || events[0].TotalTokens == nil || *events[0].TotalTokens != 20 {
		t.Fatalf("dedup conflict was not merged: %+v", events)
	}
}

func TestOverviewCostPreservesUnpricedUsage(t *testing.T) {
	inputPrice := 10.0
	outputPrice := 0.0
	modelCatalog := catalog.MustNew(map[string]catalog.Model{
		"priced-model": {Provider: "test", DisplayName: "Priced Model", Aliases: []string{"priced"}, Pricing: catalog.Pricing{Currency: "USD", Mode: "standard", VerifiedAt: "2026-07-12", Source: "https://example.com/pricing", InputPricePerMillion: &inputPrice, OutputPricePerMillion: &outputPrice}},
	})
	store, err := Open(t.TempDir()+"/tokemon.db", modelCatalog)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	events := []usage.Event{
		{SchemaVersion: usage.SchemaVersion, EventID: "priced", Timestamp: time.Now().UTC(), MachineID: "machine", Provider: "provider", Model: "priced", Tool: "tool", InputTokens: usage.Int64(1_000_000), TotalTokens: usage.Int64(1_000_000), TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "test", AdapterVersion: "1"}},
		{SchemaVersion: usage.SchemaVersion, EventID: "unpriced", Timestamp: time.Now().UTC(), MachineID: "machine", Provider: "provider", Model: "unknown", Tool: "tool", TotalTokens: usage.Int64(500_000), TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "test", AdapterVersion: "1"}},
	}
	if _, err := store.Ingest(context.Background(), events); err != nil {
		t.Fatal(err)
	}
	overview, err := store.Overview(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if overview.EstimatedCost.Amount != 10 || overview.EstimatedCost.PricedTokens != 1_000_000 || overview.EstimatedCost.UnpricedTokens != 500_000 {
		t.Fatalf("unexpected estimated cost summary: %+v", overview.EstimatedCost)
	}
}

func TestOverviewReportsCacheHitRateAndDistinctThreads(t *testing.T) {
	store, err := Open(t.TempDir()+"/tokemon.db", catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	now := time.Now().UTC()
	events := []usage.Event{
		{SchemaVersion: usage.SchemaVersion, EventID: "one", Timestamp: now, MachineID: "machine", SessionID: "thread-1", Provider: "openai", Model: "model", Tool: "codex", InputTokens: usage.Int64(20), CacheReadTokens: usage.Int64(80), OutputTokens: usage.Int64(5), TotalTokens: usage.Int64(105), TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "codex", AdapterVersion: "test"}},
		{SchemaVersion: usage.SchemaVersion, EventID: "two", Timestamp: now, MachineID: "machine", SessionID: "thread-1", Provider: "openai", Model: "model", Tool: "codex", InputTokens: usage.Int64(30), CacheReadTokens: usage.Int64(70), OutputTokens: usage.Int64(5), TotalTokens: usage.Int64(105), TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "codex", AdapterVersion: "test"}},
		{SchemaVersion: usage.SchemaVersion, EventID: "three", Timestamp: now, MachineID: "machine", SessionID: "thread-2", Provider: "openai", Model: "model", Tool: "codex", TotalTokens: usage.Int64(50), TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "codex", AdapterVersion: "test"}},
	}
	if _, err := store.Ingest(context.Background(), events); err != nil {
		t.Fatal(err)
	}
	overview, err := store.Overview(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if overview.Cache.CachedTokens != 150 || overview.Cache.EligibleTokens != 200 || overview.Cache.HitRate != 0.75 {
		t.Fatalf("unexpected cache summary: %+v", overview.Cache)
	}
	if overview.Threads != 2 {
		t.Fatalf("threads = %d, want 2", overview.Threads)
	}
}

func TestOverviewMergesProjectsAcrossMachines(t *testing.T) {
	store, err := Open(t.TempDir()+"/tokemon.db", catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	events := []usage.Event{
		{SchemaVersion: usage.SchemaVersion, EventID: "project-a", Timestamp: time.Now().UTC(), MachineID: "laptop", SessionID: "session-a", Project: "/Users/alice/repos/Carteakey.dev", Provider: "openai", Model: "model", Tool: "codex", TotalTokens: usage.Int64(100), TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "test", AdapterVersion: "1"}},
		{SchemaVersion: usage.SchemaVersion, EventID: "project-b", Timestamp: time.Now().UTC(), MachineID: "desktop", SessionID: "session-b", Project: "/home/alice/CARTEAKEY.DEV", Provider: "anthropic", Model: "model", Tool: "claude-code", TotalTokens: usage.Int64(50), TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "test", AdapterVersion: "1"}},
	}
	if _, err := store.Ingest(context.Background(), events); err != nil {
		t.Fatal(err)
	}
	overview, err := store.Overview(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(overview.ByProject) != 1 || overview.ByProject[0].Project != "carteakey.dev" || overview.ByProject[0].Tokens != 150 || overview.ByProject[0].Machines != 2 || overview.ByProject[0].Sessions != 2 {
		t.Fatalf("unexpected project summary: %+v", overview.ByProject)
	}
	eventsRoundTrip, err := store.Events(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if eventsRoundTrip[0].Project != "carteakey.dev" {
		t.Fatalf("stored project leaked or was not normalized: %+v", eventsRoundTrip[0])
	}
}

func TestOverviewExposesNewestEvent(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "tokemon.db"), catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	empty, err := store.Overview(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if empty.NewestEvent != nil {
		t.Fatalf("expected no newest event on an empty store, got %+v", empty.NewestEvent)
	}
	stamp := time.Now().UTC().Add(-2 * time.Hour)
	if _, err := store.Ingest(context.Background(), []usage.Event{{SchemaVersion: usage.SchemaVersion, EventID: "freshness-1", Timestamp: stamp, MachineID: "machine", Provider: "provider", Model: "model", Tool: "tool", TotalTokens: usage.Int64(10), TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "test", AdapterVersion: "1"}}}); err != nil {
		t.Fatal(err)
	}
	overview, err := store.Overview(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if overview.NewestEvent == nil || !overview.NewestEvent.Equal(stamp) {
		t.Fatalf("newest event = %+v, want %v", overview.NewestEvent, stamp)
	}
}

func TestOverviewBucketsUnknownProjects(t *testing.T) {
	store, err := Open(t.TempDir()+"/tokemon.db", catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	events := []usage.Event{
		{SchemaVersion: usage.SchemaVersion, EventID: "named-project", Timestamp: time.Now().UTC(), MachineID: "laptop", SessionID: "session-a", Project: "/Users/alice/repos/tokemon", Provider: "anthropic", Model: "model", Tool: "codex", TotalTokens: usage.Int64(500), TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "test", AdapterVersion: "1"}},
		// Claude Code style records: the adapter never reports a project.
		{SchemaVersion: usage.SchemaVersion, EventID: "unknown-1", Timestamp: time.Now().UTC(), MachineID: "laptop", SessionID: "session-b", Provider: "anthropic", Model: "model", Tool: "claude-code", TotalTokens: usage.Int64(200), TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "claude-code", AdapterVersion: "1"}},
		{SchemaVersion: usage.SchemaVersion, EventID: "unknown-2", Timestamp: time.Now().UTC(), MachineID: "desktop", Provider: "anthropic", Model: "model", Tool: "claude-code", TotalTokens: usage.Int64(100), TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "claude-code", AdapterVersion: "1"}},
	}
	if _, err := store.Ingest(context.Background(), events); err != nil {
		t.Fatal(err)
	}
	overview, err := store.Overview(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(overview.ByProject) != 2 {
		t.Fatalf("expected named + unknown project rows, got %+v", overview.ByProject)
	}
	named := overview.ByProject[0]
	if named.Project != "tokemon" || named.Tokens != 500 || named.Sessions != 1 {
		t.Fatalf("unexpected named project row: %+v", named)
	}
	unknown := overview.ByProject[1]
	if unknown.Project != "" || unknown.Tokens != 300 || unknown.Machines != 2 || unknown.Sessions != 1 {
		t.Fatalf("unexpected unknown-project bucket: %+v", unknown)
	}
	if overview.LifetimeTokens != 800 {
		t.Fatalf("lifetime tokens = %d, want 800 (unknown projects must still count toward totals)", overview.LifetimeTokens)
	}
}

func TestOverviewGroupsUsageByTool(t *testing.T) {
	store, err := Open(t.TempDir()+"/tokemon.db", catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	events := []usage.Event{
		{SchemaVersion: usage.SchemaVersion, EventID: "codex-a", Timestamp: time.Now().UTC(), MachineID: "laptop", Provider: "openai", Model: "model", Tool: "codex", TotalTokens: usage.Int64(100), TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "codex", AdapterVersion: "test"}},
		{SchemaVersion: usage.SchemaVersion, EventID: "codex-b", Timestamp: time.Now().UTC(), MachineID: "desktop", Provider: "openai", Model: "model", Tool: "codex", TotalTokens: usage.Int64(50), TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "codex", AdapterVersion: "test"}},
		{SchemaVersion: usage.SchemaVersion, EventID: "claude", Timestamp: time.Now().UTC(), MachineID: "laptop", Provider: "anthropic", Model: "model", Tool: "claude-code", TotalTokens: usage.Int64(75), TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "claude-code", AdapterVersion: "test"}},
	}
	if _, err := store.Ingest(context.Background(), events); err != nil {
		t.Fatal(err)
	}
	overview, err := store.Overview(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(overview.ByTool) != 2 || overview.ByTool[0].Tool != "codex" || overview.ByTool[0].Tokens != 150 || overview.ByTool[1].Tool != "claude-code" || overview.ByTool[1].Tokens != 75 {
		t.Fatalf("unexpected tool summary: %+v", overview.ByTool)
	}
}

func TestOverviewUsesDistinctSessionIdentityCounts(t *testing.T) {
	store, err := Open(t.TempDir()+"/tokemon.db", catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	now := time.Now().UTC()
	events := []usage.Event{
		{SchemaVersion: usage.SchemaVersion, EventID: "session-a-1", Timestamp: now, MachineID: "laptop", SessionID: "same", Project: "/repos/demo", Provider: "openai", Model: "model", Tool: "codex", TotalTokens: usage.Int64(10), TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "test", AdapterVersion: "1"}},
		{SchemaVersion: usage.SchemaVersion, EventID: "session-a-2", Timestamp: now.Add(time.Second), MachineID: "laptop", SessionID: "same", Project: "/repos/demo", Provider: "openai", Model: "model", Tool: "codex", TotalTokens: usage.Int64(20), TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "test", AdapterVersion: "1"}},
		{SchemaVersion: usage.SchemaVersion, EventID: "session-b", Timestamp: now.Add(2 * time.Second), MachineID: "desktop", SessionID: "same", Project: "/repos/demo", Provider: "openai", Model: "model", Tool: "codex", TotalTokens: usage.Int64(30), TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "test", AdapterVersion: "1"}},
	}
	if _, err := store.Ingest(context.Background(), events); err != nil {
		t.Fatal(err)
	}
	overview, err := store.Overview(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(overview.ByModel) != 1 || overview.ByModel[0].Sessions != 2 {
		t.Fatalf("model sessions = %+v, want two machine-scoped sessions", overview.ByModel)
	}
	if len(overview.ByProject) != 1 || overview.ByProject[0].Sessions != 2 {
		t.Fatalf("project sessions = %+v, want two machine-scoped sessions", overview.ByProject)
	}
}

func TestIngestRefreshesAnExistingSnapshot(t *testing.T) {
	store, err := Open(t.TempDir()+"/tokemon.db", catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	event := usage.Event{
		SchemaVersion: usage.SchemaVersion,
		EventID:       "snapshot-1",
		Timestamp:     time.Date(2026, 7, 11, 18, 42, 0, 0, time.UTC),
		MachineID:     "machine-1",
		Provider:      "openai",
		Model:         "gpt-5.5",
		Tool:          "codex",
		TotalTokens:   usage.Int64(10),
		TokenAccuracy: usage.AccuracyReported,
		Source:        usage.Source{Adapter: "codex", AdapterVersion: "test"},
	}
	if _, err := store.Ingest(context.Background(), []usage.Event{event}); err != nil {
		t.Fatal(err)
	}

	event.TotalTokens = usage.Int64(25)
	result, err := store.Ingest(context.Background(), []usage.Event{event})
	if err != nil {
		t.Fatal(err)
	}
	if result.Accepted != 0 || result.Duplicates != 1 || result.CurrentTotal != 25 {
		t.Fatalf("unexpected refreshed snapshot result: %+v", result)
	}
	events, err := store.Events(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].TotalTokens == nil || *events[0].TotalTokens != 25 {
		t.Fatalf("unexpected refreshed event: %+v", events)
	}
}

func TestDetailedCodexUsageSupersedesAggregateSnapshot(t *testing.T) {
	inputPrice, outputPrice, cachePrice, cacheWritePrice := 1.0, 10.0, 0.1, 1.0
	modelCatalog := catalog.MustNew(map[string]catalog.Model{
		"gpt": {Provider: "openai", DisplayName: "GPT", Aliases: []string{"gpt"}, Pricing: catalog.Pricing{Currency: "USD", Mode: "standard", VerifiedAt: "2026-07-12", Source: "https://example.com/pricing", InputPricePerMillion: &inputPrice, OutputPricePerMillion: &outputPrice, CacheReadPricePerMillion: &cachePrice, CacheWritePricePerMillion: &cacheWritePrice}},
	})
	store, err := Open(t.TempDir()+"/tokemon.db", modelCatalog)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	aggregate := usage.Event{SchemaVersion: usage.SchemaVersion, EventID: "aggregate", Timestamp: time.Now().UTC(), MachineID: "machine", SessionID: "session", Provider: "openai", Model: "gpt", Tool: "codex", TotalTokens: usage.Int64(100), TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "codex", AdapterVersion: "0.2.0"}}
	if _, err := store.Ingest(context.Background(), []usage.Event{aggregate}); err != nil {
		t.Fatal(err)
	}
	detailed := usage.Event{SchemaVersion: usage.SchemaVersion, EventID: "detailed", Timestamp: time.Now().UTC(), MachineID: "machine", SessionID: "session", Provider: "openai", Model: "gpt", Tool: "codex", InputTokens: usage.Int64(10), OutputTokens: usage.Int64(10), CacheReadTokens: usage.Int64(80), CacheWriteTokens: usage.Int64(0), TotalTokens: usage.Int64(100), TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "codex", AdapterVersion: "0.3.0"}}
	result, err := store.Ingest(context.Background(), []usage.Event{detailed})
	if err != nil {
		t.Fatal(err)
	}
	if result.CurrentTotal != 100 {
		t.Fatalf("lifetime tokens = %d, want 100", result.CurrentTotal)
	}
	events, err := store.Events(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].EventID != "detailed" || events[0].Cost == nil {
		t.Fatalf("unexpected migrated events: %+v", events)
	}

	result, err = store.Ingest(context.Background(), []usage.Event{aggregate})
	if err != nil {
		t.Fatal(err)
	}
	if result.Accepted != 0 || result.Duplicates != 1 || result.CurrentTotal != 100 {
		t.Fatalf("legacy aggregate was not ignored after detailed backfill: %+v", result)
	}
	events, err = store.Events(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].EventID != "detailed" {
		t.Fatalf("legacy aggregate returned after detailed backfill: %+v", events)
	}
}

func TestTokenCompositionSeparatesCachedAndUnclassifiedTokens(t *testing.T) {
	store, err := Open(t.TempDir()+"/tokemon.db", catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	events := []usage.Event{
		{SchemaVersion: usage.SchemaVersion, EventID: "detailed-components", Timestamp: time.Now().UTC(), MachineID: "machine", Provider: "openai", Model: "model", Tool: "codex", InputTokens: usage.Int64(40), CacheReadTokens: usage.Int64(50), CacheWriteTokens: usage.Int64(10), OutputTokens: usage.Int64(20), TotalTokens: usage.Int64(120), TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "test", AdapterVersion: "1"}},
		{SchemaVersion: usage.SchemaVersion, EventID: "aggregate-only", Timestamp: time.Now().UTC(), MachineID: "machine", Provider: "other", Model: "model", Tool: "other", TotalTokens: usage.Int64(30), TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "test", AdapterVersion: "1"}},
	}
	if _, err := store.Ingest(context.Background(), events); err != nil {
		t.Fatal(err)
	}
	composition, err := store.TokenComposition(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := TokenComposition{InputTokens: 100, UncachedInputTokens: 40, CachedInputTokens: 60, OutputTokens: 20, UnclassifiedTokens: 30}
	if composition != want {
		t.Fatalf("composition = %+v, want %+v", composition, want)
	}
}

func TestActivityBuildsPixelCalendarAndPreservesUnknownTotals(t *testing.T) {
	store, err := Open(t.TempDir()+"/tokemon.db", catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	base := func(id string, timestamp time.Time, total *int64) usage.Event {
		return usage.Event{
			SchemaVersion: usage.SchemaVersion,
			EventID:       id,
			Timestamp:     timestamp,
			MachineID:     "machine-1",
			Provider:      "provider",
			Model:         "model",
			Tool:          "tool",
			TotalTokens:   total,
			TokenAccuracy: usage.AccuracyReported,
			Source:        usage.Source{Adapter: "test", AdapterVersion: "1"},
		}
	}
	events := []usage.Event{
		base("activity-known-1", time.Date(2026, 7, 11, 18, 0, 0, 0, time.UTC), usage.Int64(120)),
		base("activity-unknown", time.Date(2026, 7, 11, 19, 0, 0, 0, time.UTC), nil),
		base("activity-known-2", time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC), usage.Int64(60)),
		base("activity-outside-window", time.Date(2025, 7, 1, 12, 0, 0, 0, time.UTC), usage.Int64(999)),
	}
	if result, err := store.Ingest(context.Background(), events); err != nil || result.Accepted != len(events) {
		t.Fatalf("unexpected ingest result: %+v, error: %v", result, err)
	}

	activity, err := store.Activity(context.Background(), time.Date(2026, 7, 12, 12, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if activity.StartDate != "2025-07-13" || activity.EndDate != "2026-07-12" {
		t.Fatalf("unexpected activity range: %+v", activity)
	}
	if len(activity.Weeks) != 53 || activity.TotalTokens != 180 || activity.ActiveDays != 2 || activity.MaxDailyTokens != 120 {
		t.Fatalf("unexpected activity summary: %+v", activity)
	}

	findDay := func(want string) (ActivityDay, bool) {
		for _, week := range activity.Weeks {
			for _, day := range week.Days {
				if day.Date == want {
					return day, true
				}
			}
		}
		return ActivityDay{}, false
	}
	known, ok := findDay("2026-07-11")
	if !ok || known.Tokens != 120 || known.Events != 2 || known.UnknownTokens != 1 || known.Level != 4 || known.Future {
		t.Fatalf("unexpected known day: %+v", known)
	}
	if len(known.ByModel) != 1 || known.ByModel[0].Name != "model" || known.ByModel[0].Tokens != 120 || known.ByModel[0].UnknownTokens != 1 {
		t.Fatalf("unexpected model breakdown: %+v", known.ByModel)
	}
	if len(known.ByProvider) != 1 || known.ByProvider[0].Name != "provider" || known.ByProvider[0].Tokens != 120 || known.ByProvider[0].UnknownTokens != 1 {
		t.Fatalf("unexpected provider breakdown: %+v", known.ByProvider)
	}
	quiet, ok := findDay("2026-07-09")
	if !ok || quiet.Events != 0 || quiet.Level != 0 || quiet.Future {
		t.Fatalf("unexpected quiet day: %+v", quiet)
	}
	future, ok := findDay("2026-07-13")
	if !ok || !future.Future {
		t.Fatalf("expected future cells after the current day: %+v", future)
	}
}

func TestConfiguredTimezoneControlsCalendarBuckets(t *testing.T) {
	location := time.FixedZone("Toronto", -4*60*60)
	store, err := OpenWithLocation(t.TempDir()+"/tokemon.db", catalog.Empty(), location)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	events := []usage.Event{
		{SchemaVersion: usage.SchemaVersion, EventID: "timezone-before-midnight", Timestamp: time.Date(2026, 7, 18, 2, 30, 0, 0, time.UTC), MachineID: "machine", Provider: "provider", Model: "model", Tool: "codex", TotalTokens: usage.Int64(10), TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "codex", AdapterVersion: "test"}},
		{SchemaVersion: usage.SchemaVersion, EventID: "timezone-after-midnight", Timestamp: time.Date(2026, 7, 18, 5, 0, 0, 0, time.UTC), MachineID: "machine", Provider: "provider", Model: "model", Tool: "codex", TotalTokens: usage.Int64(20), TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "codex", AdapterVersion: "test"}},
	}
	if result, err := store.Ingest(context.Background(), events); err != nil || result.Accepted != len(events) {
		t.Fatalf("unexpected ingest result: %+v, error: %v", result, err)
	}

	daily, err := store.DailyUsage(context.Background(), time.Date(2026, 7, 17, 0, 0, 0, 0, location), time.Date(2026, 7, 19, 0, 0, 0, 0, location))
	if err != nil {
		t.Fatal(err)
	}
	if len(daily) != 2 || daily[0].Date != "2026-07-17" || daily[0].Tokens != 10 || daily[1].Date != "2026-07-18" || daily[1].Tokens != 20 {
		t.Fatalf("daily buckets ignored configured timezone: %+v", daily)
	}

	analytics, err := store.Analytics(context.Background(), AnalyticsQuery{Period: "7d", Dimension: "projects", Now: time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC)})
	if err != nil {
		t.Fatal(err)
	}
	if analytics.Timezone != "Toronto" || analytics.Summary.ActiveDays != 2 {
		t.Fatalf("analytics timezone or active days = %+v", analytics)
	}
	var july17, july18 AnalyticsPoint
	for _, point := range analytics.Points {
		switch point.Date {
		case "2026-07-17":
			july17 = point
		case "2026-07-18":
			july18 = point
		}
	}
	if july17.Tokens != 10 || july18.Tokens != 20 {
		t.Fatalf("analytics buckets ignored configured timezone: Jul17=%+v Jul18=%+v", july17, july18)
	}
}

func TestAnalyticsSupportsPeriodsFiltersBreakdownsAndUnknownTotals(t *testing.T) {
	store, err := Open(t.TempDir()+"/tokemon.db", catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	now := time.Date(2026, 7, 13, 12, 0, 0, 0, time.UTC)
	events := []usage.Event{
		{SchemaVersion: usage.SchemaVersion, EventID: "analytics-one", Timestamp: time.Date(2026, 7, 13, 10, 0, 0, 0, time.UTC), MachineID: "machine-one", Project: "project-a", Provider: "openai", Model: "gpt", Tool: "codex", SessionID: "session-one", InputTokens: usage.Int64(60), CacheReadTokens: usage.Int64(20), OutputTokens: usage.Int64(20), TotalTokens: usage.Int64(100), TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "codex", AdapterVersion: "test"}},
		{SchemaVersion: usage.SchemaVersion, EventID: "analytics-two", Timestamp: time.Date(2026, 7, 12, 10, 0, 0, 0, time.UTC), MachineID: "machine-two", Project: "project-b", Provider: "anthropic", Model: "claude", Tool: "claude-code", SessionID: "session-two", TotalTokens: usage.Int64(50), TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "claude-code", AdapterVersion: "test"}},
		{SchemaVersion: usage.SchemaVersion, EventID: "analytics-unknown", Timestamp: time.Date(2026, 7, 13, 11, 0, 0, 0, time.UTC), MachineID: "machine-one", Project: "project-a", Provider: "openai", Model: "gpt", Tool: "codex", TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "codex", AdapterVersion: "test"}},
		{SchemaVersion: usage.SchemaVersion, EventID: "analytics-old", Timestamp: time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC), MachineID: "machine-two", Project: "project-old", Provider: "anthropic", Model: "claude", Tool: "claude-code", TotalTokens: usage.Int64(999), TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "claude-code", AdapterVersion: "test"}},
	}
	if result, err := store.Ingest(context.Background(), events); err != nil || result.Accepted != len(events) {
		t.Fatalf("unexpected ingest result: %+v, error: %v", result, err)
	}

	filtered, err := store.Analytics(context.Background(), AnalyticsQuery{Period: "30d", Dimension: "projects", Machine: "machine-one", Now: now})
	if err != nil {
		t.Fatal(err)
	}
	if filtered.Summary.Tokens != 100 || filtered.Summary.Events != 2 || filtered.Summary.ActiveDays != 1 || filtered.Summary.UnknownEvents != 1 || filtered.Summary.SessionTokens != 100 {
		t.Fatalf("unexpected filtered summary: %+v", filtered.Summary)
	}
	if len(filtered.Points) != 30 {
		t.Fatalf("unexpected filtered points: %+v", filtered.Points)
	}
	filteredDay := filtered.Points[len(filtered.Points)-1]
	if filtered.Points[0].Tokens != 0 || filteredDay.Date != "2026-07-13" || filteredDay.Tokens != 100 || filteredDay.UnknownEvents != 1 || filteredDay.InputTokens != 60 || filteredDay.CachedTokens != 20 || filteredDay.OutputTokens != 20 {
		t.Fatalf("analytics points do not preserve quiet days and the active bucket: %+v", filtered.Points)
	}
	if len(filtered.Breakdown) != 1 || filtered.Breakdown[0].Name != "project-a" || filtered.Breakdown[0].Tokens != 100 || filtered.Breakdown[0].Share != 1 {
		t.Fatalf("unexpected filtered breakdown: %+v", filtered.Breakdown)
	}
	if len(filtered.Sessions) != 1 || filtered.Sessions[0].SessionID != "session-one" {
		t.Fatalf("unexpected filtered sessions: %+v", filtered.Sessions)
	}
	if filtered.Comparison == nil || filtered.Comparison.PreviousTokens != 0 || filtered.Comparison.TokenChangePercent != nil {
		t.Fatalf("unexpected filtered comparison: %+v", filtered.Comparison)
	}

	last24Hours, err := store.Analytics(context.Background(), AnalyticsQuery{Period: "24h", Dimension: "providers", Now: now})
	if err != nil {
		t.Fatal(err)
	}
	if last24Hours.Bucket != "hour" || len(last24Hours.Points) != 25 || last24Hours.Summary.Tokens != 100 {
		t.Fatalf("unexpected rolling 24-hour analytics: %+v", last24Hours)
	}
	if len(last24Hours.Breakdown) != 1 || last24Hours.Breakdown[0].Name != "openai" {
		t.Fatalf("unexpected provider breakdown: %+v", last24Hours.Breakdown)
	}
	if last24Hours.Comparison == nil || last24Hours.Comparison.PreviousTokens != 50 || last24Hours.Comparison.TokenChangePercent == nil || *last24Hours.Comparison.TokenChangePercent != 100 {
		t.Fatalf("unexpected 24-hour comparison: %+v", last24Hours.Comparison)
	}

	allTime, err := store.Analytics(context.Background(), AnalyticsQuery{Period: "all", Dimension: "models", Now: now})
	if err != nil {
		t.Fatal(err)
	}
	if allTime.Bucket != "month" || len(allTime.Points) != 2 || allTime.Summary.Tokens != 1149 {
		t.Fatalf("unexpected all-time analytics: %+v", allTime)
	}
	if len(allTime.Breakdown) != 2 || allTime.Breakdown[0].Name != "claude" || allTime.Breakdown[1].Name != "gpt" {
		t.Fatalf("unexpected model breakdown: %+v", allTime.Breakdown)
	}
	if len(allTime.Facets.Machines) != 2 || len(allTime.Facets.Providers) != 2 || len(allTime.Facets.Models) != 2 || len(allTime.Facets.Tools) != 2 {
		t.Fatalf("unexpected analytics facets: %+v", allTime.Facets)
	}
}

func TestAnalyticsShareTimelineKeepsTopFiveAndGroupsOther(t *testing.T) {
	store, err := Open(t.TempDir()+"/tokemon.db", catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	now := time.Date(2026, 7, 13, 12, 0, 0, 0, time.UTC)
	events := make([]usage.Event, 0, 8)
	for index, tokens := range []int64{60, 50, 40, 30, 20, 10} {
		events = append(events, usage.Event{
			SchemaVersion: usage.SchemaVersion,
			EventID:       fmt.Sprintf("share-%d", index),
			Timestamp:     time.Date(2026, 7, 13, 10, index, 0, 0, time.UTC),
			MachineID:     "machine",
			Provider:      "provider",
			Model:         fmt.Sprintf("model-%d", index),
			Tool:          "codex",
			TotalTokens:   usage.Int64(tokens),
			TokenAccuracy: usage.AccuracyReported,
			Source:        usage.Source{Adapter: "codex", AdapterVersion: "test"},
		})
	}
	events = append(events,
		usage.Event{SchemaVersion: usage.SchemaVersion, EventID: "share-other-previous", Timestamp: time.Date(2026, 7, 12, 10, 0, 0, 0, time.UTC), MachineID: "machine", Provider: "provider", Model: "model-5", Tool: "codex", TotalTokens: usage.Int64(5), TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "codex", AdapterVersion: "test"}},
		usage.Event{SchemaVersion: usage.SchemaVersion, EventID: "share-unknown", Timestamp: time.Date(2026, 7, 13, 11, 0, 0, 0, time.UTC), MachineID: "machine", Provider: "provider", Model: "model-0", Tool: "codex", TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "codex", AdapterVersion: "test"}},
	)
	if result, err := store.Ingest(context.Background(), events); err != nil || result.Accepted != len(events) {
		t.Fatalf("unexpected ingest result: %+v, error: %v", result, err)
	}

	analytics, err := store.Analytics(context.Background(), AnalyticsQuery{Period: "7d", Dimension: "models", Now: now})
	if err != nil {
		t.Fatal(err)
	}
	if len(analytics.ShareSeries) != 6 {
		t.Fatalf("share series = %+v, want five named series and Other", analytics.ShareSeries)
	}
	for index := 0; index < 5; index++ {
		if want := fmt.Sprintf("model-%d", index); analytics.ShareSeries[index].Name != want {
			t.Fatalf("share series %d = %q, want %q: %+v", index, analytics.ShareSeries[index].Name, want, analytics.ShareSeries)
		}
	}
	if other := analytics.ShareSeries[5]; other.Name != "Other" || other.Tokens != 15 {
		t.Fatalf("Other series = %+v, want 15 tokens", other)
	}
	if len(analytics.SharePoints) != 7 {
		t.Fatalf("share points = %d, want seven zero-filled days: %+v", len(analytics.SharePoints), analytics.SharePoints)
	}
	active := analytics.SharePoints[len(analytics.SharePoints)-1]
	if active.Date != "2026-07-13" || active.Tokens != 210 || active.UnknownEvents != 1 || len(active.Values) != 6 || active.Values[5].Tokens != 10 {
		t.Fatalf("unexpected active share point: %+v", active)
	}
	if analytics.SharePoints[0].Tokens != 0 || len(analytics.SharePoints[0].Values) != 6 {
		t.Fatalf("quiet share bucket was not filled with the series shape: %+v", analytics.SharePoints[0])
	}
	// Every bucket's per-series tokens must account for all known tokens, so the
	// stacked bars always total to the bucket total even when a bucket's local
	// ranking differs from the window-wide top five.
	for _, point := range analytics.SharePoints {
		var total int64
		for _, value := range point.Values {
			total += value.Tokens
		}
		if total != point.Tokens {
			t.Fatalf("bucket %s series token sum = %d, want %d: %+v", point.Date, total, point.Tokens, point)
		}
	}
}

func TestAnalyticsShareTimelineBucketOutsideTopFiveRanksIntoOther(t *testing.T) {
	store, err := Open(t.TempDir()+"/tokemon.db", catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	now := time.Date(2026, 7, 13, 12, 0, 0, 0, time.UTC)
	events := make([]usage.Event, 0, 12)
	for index, tokens := range []int64{60, 50, 40, 30, 20, 10} {
		events = append(events, usage.Event{
			SchemaVersion: usage.SchemaVersion,
			EventID:       fmt.Sprintf("rank-%d", index),
			Timestamp:     time.Date(2026, 7, 12, 10, index, 0, 0, time.UTC),
			MachineID:     "machine",
			Provider:      "provider",
			Model:         fmt.Sprintf("model-%d", index),
			Tool:          "codex",
			TotalTokens:   usage.Int64(tokens),
			TokenAccuracy: usage.AccuracyReported,
			Source:        usage.Source{Adapter: "codex", AdapterVersion: "test"},
		})
	}
	// On day 12 the models below the global top five dominate the bucket, so
	// their tokens must still be fully attributed to the Other series.
	for index, tokens := range []int64{1, 2} {
		events = append(events, usage.Event{
			SchemaVersion: usage.SchemaVersion,
			EventID:       fmt.Sprintf("rank-other-%d", index),
			Timestamp:     time.Date(2026, 7, 12, 11, index, 0, 0, time.UTC),
			MachineID:     "machine",
			Provider:      "provider",
			Model:         fmt.Sprintf("model-%d", 5+index),
			Tool:          "codex",
			TotalTokens:   usage.Int64(tokens),
			TokenAccuracy: usage.AccuracyReported,
			Source:        usage.Source{Adapter: "codex", AdapterVersion: "test"},
		})
	}
	for index, tokens := range []int64{5, 4, 3, 1, 0} {
		events = append(events, usage.Event{
			SchemaVersion: usage.SchemaVersion,
			EventID:       fmt.Sprintf("rank-day13-%d", index),
			Timestamp:     time.Date(2026, 7, 13, 9, index, 0, 0, time.UTC),
			MachineID:     "machine",
			Provider:      "provider",
			Model:         fmt.Sprintf("model-%d", index),
			Tool:          "codex",
			TotalTokens:   usage.Int64(tokens),
			TokenAccuracy: usage.AccuracyReported,
			Source:        usage.Source{Adapter: "codex", AdapterVersion: "test"},
		})
	}
	if result, err := store.Ingest(context.Background(), events); err != nil || result.Accepted != len(events) {
		t.Fatalf("unexpected ingest result: %+v, error: %v", result, err)
	}

	analytics, err := store.Analytics(context.Background(), AnalyticsQuery{Period: "7d", Dimension: "models", Now: now})
	if err != nil {
		t.Fatal(err)
	}
	if len(analytics.ShareSeries) != 6 {
		t.Fatalf("share series = %+v, want five named series and Other", analytics.ShareSeries)
	}
	for _, point := range analytics.SharePoints {
		var total int64
		for _, value := range point.Values {
			total += value.Tokens
		}
		if total != point.Tokens {
			t.Fatalf("bucket %s series token sum = %d, want %d: %+v", point.Date, total, point.Tokens, point)
		}
	}
	for _, date := range []string{"2026-07-12", "2026-07-13"} {
		if point := pointForDate(analytics.SharePoints, date); point == nil {
			t.Fatalf("missing share bucket for %s: %+v", date, analytics.SharePoints)
		}
	}
}

func pointForDate(points []AnalyticsSharePoint, date string) *AnalyticsSharePoint {
	for index := range points {
		if points[index].Date == date {
			return &points[index]
		}
	}
	return nil
}

func TestInsightsUsesConfiguredTimezoneFiltersAndStablePrivacySafeCards(t *testing.T) {
	location := time.FixedZone("Toronto", -4*60*60)
	store, err := OpenWithLocation(t.TempDir()+"/tokemon.db", catalog.Empty(), location)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	// 2026-07-18 12:00 UTC is 08:00 in Toronto. The first two records fall
	// into the current 7-day window under that local calendar, while the equal
	// prior window contains the baseline event.
	events := []usage.Event{
		{SchemaVersion: usage.SchemaVersion, EventID: "insight-current-late", Timestamp: time.Date(2026, 7, 18, 2, 30, 0, 0, time.UTC), MachineID: "desk", Project: "alpha", Provider: "openai", Model: "gpt", Tool: "codex", SessionID: "private-session-current", InputTokens: usage.Int64(60), CacheReadTokens: usage.Int64(20), OutputTokens: usage.Int64(20), TotalTokens: usage.Int64(100), TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "test", AdapterVersion: "1"}},
		{SchemaVersion: usage.SchemaVersion, EventID: "insight-current-early", Timestamp: time.Date(2026, 7, 18, 5, 0, 0, 0, time.UTC), MachineID: "desk", Project: "alpha", Provider: "openai", Model: "gpt", Tool: "codex", SessionID: "private-session-current-2", InputTokens: usage.Int64(30), CacheReadTokens: usage.Int64(10), OutputTokens: usage.Int64(10), TotalTokens: usage.Int64(50), TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "test", AdapterVersion: "1"}},
		{SchemaVersion: usage.SchemaVersion, EventID: "insight-prior", Timestamp: time.Date(2026, 7, 11, 5, 0, 0, 0, time.UTC), MachineID: "desk", Project: "alpha", Provider: "openai", Model: "gpt", Tool: "codex", SessionID: "private-session-prior", TotalTokens: usage.Int64(50), TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "test", AdapterVersion: "1"}},
		{SchemaVersion: usage.SchemaVersion, EventID: "insight-filtered", Timestamp: time.Date(2026, 7, 18, 6, 0, 0, 0, time.UTC), MachineID: "other", Project: "beta", Provider: "openai", Model: "gpt", Tool: "codex", TotalTokens: usage.Int64(900), TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "test", AdapterVersion: "1"}},
	}
	if result, err := store.Ingest(context.Background(), events); err != nil || result.Accepted != len(events) {
		t.Fatalf("unexpected ingest result: %+v, error: %v", result, err)
	}

	query := AnalyticsQuery{Period: "7d", Dimension: "projects", Machine: "desk", Now: time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC)}
	result, err := store.Insights(context.Background(), query)
	if err != nil {
		t.Fatal(err)
	}
	if result.Timezone != "Toronto" || result.Period != "7d" || result.Scope.Machine != "desk" {
		t.Fatalf("insights did not preserve timezone/scope: %+v", result)
	}
	if result.DataQuality.KnownTokens != 150 || result.DataQuality.KnownEvents != 2 || result.DataQuality.UnknownEvents != 0 {
		t.Fatalf("unexpected insight quality: %+v", result.DataQuality)
	}
	if result.PeakHour != "22:00" || result.PeakWeekday != "Friday" {
		t.Fatalf("local peak buckets = %s / %s", result.PeakHour, result.PeakWeekday)
	}
	if len(result.Hourly) != 24 || len(result.Weekdays) != 7 {
		t.Fatalf("unexpected distributions: hourly=%d weekdays=%d", len(result.Hourly), len(result.Weekdays))
	}
	if len(result.Cards) == 0 || len(result.Cards) > 5 {
		t.Fatalf("unexpected card count: %d", len(result.Cards))
	}
	seen := make(map[string]bool)
	for _, card := range result.Cards {
		if card.ID == "" || card.Category == "" || card.Title == "" || card.Narrative == "" || card.Evidence == "" || card.Basis == "" {
			t.Fatalf("card lacks evidence-backed fields: %+v", card)
		}
		if seen[card.ID] {
			t.Fatalf("duplicate card id %q", card.ID)
		}
		seen[card.ID] = true
		if card.AnalyticsURL == "" || card.AnalyticsQuery.Machine != "desk" || !card.AnalyticsQuery.Now.IsZero() {
			t.Fatalf("card lacks canonical analytics deep link: %+v", card)
		}
		encoded, err := json.Marshal(card)
		if err != nil {
			t.Fatal(err)
		}
		text := string(encoded)
		for _, forbidden := range []string{"private-session-current", "private-session-prior", "insight-current", "2026-07-18T"} {
			if strings.Contains(text, forbidden) {
				t.Fatalf("privacy leak %q in card JSON: %s", forbidden, text)
			}
		}
	}
	repeat, err := store.Insights(context.Background(), query)
	if err != nil {
		t.Fatal(err)
	}
	for index := range result.Cards {
		if result.Cards[index].ID != repeat.Cards[index].ID {
			t.Fatalf("unstable card ranking: first=%v repeat=%v", result.Cards, repeat.Cards)
		}
	}
}

func TestInsightsHonorsWindowBoundariesAndSuppressesAllTimeGrowth(t *testing.T) {
	store, err := Open(t.TempDir()+"/tokemon.db", catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	now := time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC)
	// For a 7-day query, local UTC boundaries are Jul 12 00:00 inclusive and
	// Jul 19 00:00 exclusive. The exact boundary records make inclusion clear.
	events := []usage.Event{
		{SchemaVersion: usage.SchemaVersion, EventID: "insight-boundary-start", Timestamp: time.Date(2026, 7, 12, 0, 0, 0, 0, time.UTC), MachineID: "machine", Project: "project", Provider: "provider", Model: "model", Tool: "tool", TotalTokens: usage.Int64(10), TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "test", AdapterVersion: "1"}},
		{SchemaVersion: usage.SchemaVersion, EventID: "insight-boundary-end", Timestamp: time.Date(2026, 7, 19, 0, 0, 0, 0, time.UTC), MachineID: "machine", Project: "project", Provider: "provider", Model: "model", Tool: "tool", TotalTokens: usage.Int64(20), TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "test", AdapterVersion: "1"}},
		{SchemaVersion: usage.SchemaVersion, EventID: "insight-prior-window", Timestamp: time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC), MachineID: "machine", Project: "project", Provider: "provider", Model: "model", Tool: "tool", TotalTokens: usage.Int64(5), TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "test", AdapterVersion: "1"}},
	}
	if result, err := store.Ingest(context.Background(), events); err != nil || result.Accepted != len(events) {
		t.Fatalf("unexpected ingest result: %+v, error: %v", result, err)
	}
	for _, period := range []string{"24h", "7d", "30d", "all"} {
		result, err := store.Insights(context.Background(), AnalyticsQuery{Period: period, Dimension: "projects", Now: now})
		if err != nil {
			t.Fatalf("period %s: %v", period, err)
		}
		if result.Period != period {
			t.Fatalf("period %s normalized unexpectedly: %+v", period, result.Scope)
		}
		for _, card := range result.Cards {
			if card.Category == insightCategoryMomentum && period == "all" {
				t.Fatalf("all-time insights reported growth without an equal prior window: %+v", card)
			}
		}
		if period == "7d" && result.DataQuality.KnownTokens != 10 {
			t.Fatalf("7d boundary tokens = %d, want only inclusive start record", result.DataQuality.KnownTokens)
		}
	}
	short, err := store.Insights(context.Background(), AnalyticsQuery{Period: "24h", Dimension: "projects", Now: now})
	if err != nil {
		t.Fatal(err)
	}
	if short.DataQuality.KnownTokens != 0 {
		t.Fatalf("24h boundary unexpectedly included old records: %+v", short.DataQuality)
	}
}

func TestInsightsQualifiesUnknownTotalsAndSuppressesMissingBaseline(t *testing.T) {
	store, err := Open(t.TempDir()+"/tokemon.db", catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	now := time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC)
	events := []usage.Event{
		{SchemaVersion: usage.SchemaVersion, EventID: "insight-known-only", Timestamp: time.Date(2026, 7, 18, 10, 0, 0, 0, time.UTC), MachineID: "machine", Project: "project", Provider: "provider", Model: "model", Tool: "tool", TotalTokens: usage.Int64(120), TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "test", AdapterVersion: "1"}},
		{SchemaVersion: usage.SchemaVersion, EventID: "insight-unknown-only", Timestamp: time.Date(2026, 7, 18, 11, 0, 0, 0, time.UTC), MachineID: "machine", Project: "project", Provider: "provider", Model: "model", Tool: "tool", TokenAccuracy: usage.AccuracyUnknown, Source: usage.Source{Adapter: "test", AdapterVersion: "1"}},
	}
	if result, err := store.Ingest(context.Background(), events); err != nil || result.Accepted != len(events) {
		t.Fatalf("unexpected ingest result: %+v, error: %v", result, err)
	}
	result, err := store.Insights(context.Background(), AnalyticsQuery{Period: "7d", Dimension: "projects", Now: now})
	if err != nil {
		t.Fatal(err)
	}
	if result.DataQuality.KnownTokens != 120 || result.DataQuality.KnownEvents != 1 || result.DataQuality.UnknownEvents != 1 || result.DataQuality.EventCoverage != 0.5 {
		t.Fatalf("unknown totals were not preserved in quality: %+v", result.DataQuality)
	}
	if result.DataQuality.Confidence != "limited" || result.DataQuality.Qualifier == "" || len(result.Qualifiers) == 0 {
		t.Fatalf("missing quality qualifiers: %+v / %v", result.DataQuality, result.Qualifiers)
	}
	for _, card := range result.Cards {
		if card.Category == insightCategoryMomentum {
			t.Fatalf("momentum card should be suppressed without a positive equal prior baseline: %+v", card)
		}
		if len(card.Qualifiers) == 0 {
			t.Fatalf("card should carry a data-quality qualifier: %+v", card)
		}
	}

	// A prior known baseline cannot turn an all-unknown current window into a
	// defensible growth signal; momentum must be suppressed rather than report
	// a misleading -100% change.
	baselineStore, err := Open(t.TempDir()+"/tokemon.db", catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer baselineStore.Close()
	baselineEvents := []usage.Event{
		{SchemaVersion: usage.SchemaVersion, EventID: "insight-unknown-current", Timestamp: time.Date(2026, 7, 18, 11, 0, 0, 0, time.UTC), MachineID: "unknown-machine", Project: "project", Provider: "provider", Model: "model", Tool: "tool", TokenAccuracy: usage.AccuracyUnknown, Source: usage.Source{Adapter: "test", AdapterVersion: "1"}},
		{SchemaVersion: usage.SchemaVersion, EventID: "insight-known-prior", Timestamp: time.Date(2026, 7, 11, 11, 0, 0, 0, time.UTC), MachineID: "unknown-machine", Project: "project", Provider: "provider", Model: "model", Tool: "tool", TotalTokens: usage.Int64(100), TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "test", AdapterVersion: "1"}},
	}
	if ingest, err := baselineStore.Ingest(context.Background(), baselineEvents); err != nil || ingest.Accepted != len(baselineEvents) {
		t.Fatalf("unexpected baseline ingest result: %+v, error: %v", ingest, err)
	}
	unknownCurrent, err := baselineStore.Insights(context.Background(), AnalyticsQuery{Period: "7d", Dimension: "projects", Machine: "unknown-machine", Now: now})
	if err != nil {
		t.Fatal(err)
	}
	if unknownCurrent.DataQuality.KnownEvents != 0 || unknownCurrent.DataQuality.UnknownEvents != 1 {
		t.Fatalf("unexpected unknown-only current quality: %+v", unknownCurrent.DataQuality)
	}
	for _, card := range unknownCurrent.Cards {
		if card.Category == insightCategoryMomentum {
			t.Fatalf("momentum must be suppressed for unknown-only current window despite prior baseline: %+v", card)
		}
	}

	empty, err := store.Insights(context.Background(), AnalyticsQuery{Period: "24h", Dimension: "projects", Now: time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)})
	if err != nil {
		t.Fatal(err)
	}
	if len(empty.Cards) != 0 || empty.DataQuality.Confidence != "unknown" || empty.PeakHour != "" || empty.PeakWeekday != "" {
		t.Fatalf("empty window should suppress conclusions: %+v", empty)
	}
}

func TestDetailedCodexEventWithoutTotalKeepsAggregate(t *testing.T) {
	store, err := Open(t.TempDir()+"/tokemon.db", catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	aggregate := usage.Event{
		SchemaVersion: usage.SchemaVersion, EventID: "agg-1", Timestamp: time.Now().UTC(),
		MachineID: "m1", SessionID: "s1", Provider: "openai", Model: "gpt-5", Tool: "codex",
		TotalTokens: usage.Int64(1000), TokenAccuracy: usage.AccuracyReported,
		Source: usage.Source{Adapter: "codex", AdapterVersion: "1"},
	}
	if _, err := store.Ingest(context.Background(), []usage.Event{aggregate}); err != nil {
		t.Fatal(err)
	}
	before, err := store.Overview(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if before.Today.Tokens != 1000 || before.LifetimeTokens != 1000 {
		t.Fatalf("aggregate not counted: today=%d lifetime=%d", before.Today.Tokens, before.LifetimeTokens)
	}

	// What the agent uploads after SanitizeOutbound dropped a contradictory
	// provider total: components preserved, TotalTokens nil, accuracy unknown.
	sanitized := usage.Event{
		SchemaVersion: usage.SchemaVersion, EventID: "det-1", Timestamp: time.Now().UTC(),
		MachineID: "m1", SessionID: "s1", Provider: "openai", Model: "gpt-5", Tool: "codex",
		InputTokens: usage.Int64(600), OutputTokens: usage.Int64(500),
		CacheReadTokens: usage.Int64(0), CacheWriteTokens: usage.Int64(0), ReasoningTokens: usage.Int64(0),
		TotalTokens: nil, TokenAccuracy: usage.AccuracyUnknown,
		Source: usage.Source{Adapter: "codex", AdapterVersion: "1"},
	}
	if _, err := store.Ingest(context.Background(), []usage.Event{sanitized}); err != nil {
		t.Fatal(err)
	}
	after, err := store.Overview(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if after.Today.Tokens != 1000 || after.LifetimeTokens != 1000 {
		t.Fatalf("aggregate was dropped for a nil-total detailed event: today=%d lifetime=%d", after.Today.Tokens, after.LifetimeTokens)
	}

	// A later corrected event carrying a consistent total replaces the aggregate
	// without double-counting.
	corrected := usage.Event{
		SchemaVersion: usage.SchemaVersion, EventID: "det-2", Timestamp: time.Now().UTC(),
		MachineID: "m1", SessionID: "s1", Provider: "openai", Model: "gpt-5", Tool: "codex",
		InputTokens: usage.Int64(600), OutputTokens: usage.Int64(500),
		CacheReadTokens: usage.Int64(0), CacheWriteTokens: usage.Int64(0), ReasoningTokens: usage.Int64(0),
		TotalTokens: usage.Int64(1100), TokenAccuracy: usage.AccuracyReported,
		Source: usage.Source{Adapter: "codex", AdapterVersion: "1"},
	}
	if _, err := store.Ingest(context.Background(), []usage.Event{corrected}); err != nil {
		t.Fatal(err)
	}
	final, err := store.Overview(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if final.Today.Tokens != 1100 || final.LifetimeTokens != 1100 {
		t.Fatalf("corrected event did not cleanly replace the aggregate: today=%d lifetime=%d", final.Today.Tokens, final.LifetimeTokens)
	}
	stored, err := store.Events(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	nonNullTotals := 0
	for _, event := range stored {
		if event.SessionID == "s1" && event.TotalTokens != nil {
			nonNullTotals++
		}
	}
	if nonNullTotals != 1 {
		t.Fatalf("expected exactly one counted row for the session, got %d", nonNullTotals)
	}
}

// The UTC fast path must bucket by the stored string's date prefix with no
// semantic drift: events on either side of a UTC-day boundary land on their
// own days, legacy timestamps with explicit offsets still parse correctly,
// and malformed values keep the previous error behavior.
func TestDailyUsageUTCPathBucketsAndFallsBack(t *testing.T) {
	store, err := Open(t.TempDir()+"/tokemon.db", catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	events := []usage.Event{
		{SchemaVersion: usage.SchemaVersion, EventID: "utc-before", Timestamp: time.Date(2026, 11, 4, 23, 59, 59, 0, time.UTC), MachineID: "machine", Provider: "provider", Model: "model", Tool: "codex", TotalTokens: usage.Int64(10), TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "codex", AdapterVersion: "test"}},
		{SchemaVersion: usage.SchemaVersion, EventID: "utc-after", Timestamp: time.Date(2026, 11, 5, 0, 0, 1, 0, time.UTC), MachineID: "machine", Provider: "provider", Model: "model", Tool: "codex", TotalTokens: usage.Int64(20), TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "codex", AdapterVersion: "test"}},
	}
	if result, err := store.Ingest(context.Background(), events); err != nil || result.Accepted != 2 {
		t.Fatalf("ingest = %+v, err %v", result, err)
	}
	daily, err := store.DailyUsage(context.Background(), time.Date(2026, 11, 4, 0, 0, 0, 0, time.UTC), time.Date(2026, 11, 6, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if len(daily) != 2 || daily[0].Date != "2026-11-04" || daily[0].Tokens != 10 || daily[1].Date != "2026-11-05" || daily[1].Tokens != 20 {
		t.Fatalf("utc daily buckets = %+v", daily)
	}

	// A legacy row written with an explicit offset must not take the string
	// prefix fast path: its UTC date differs from the prefix.
	if _, err := store.db.Exec(`UPDATE usage_events SET timestamp = '2026-11-05T01:30:00+02:00' WHERE event_id = 'utc-after'`); err != nil {
		t.Fatal(err)
	}
	daily, err = store.DailyUsage(context.Background(), time.Date(2026, 11, 4, 0, 0, 0, 0, time.UTC), time.Date(2026, 11, 6, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if len(daily) != 1 || daily[0].Date != "2026-11-04" || daily[0].Tokens != 30 {
		t.Fatalf("legacy offset row bucketed wrong: %+v", daily)
	}

	// Malformed in-range timestamps keep the previous error behavior (the
	// fast-path guard must not silently bucket an invalid time of day).
	if _, err := store.db.Exec(`UPDATE usage_events SET timestamp = '2026-11-05T99:99:99Z' WHERE event_id = 'utc-after'`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DailyUsage(context.Background(), time.Date(2026, 11, 4, 0, 0, 0, 0, time.UTC), time.Date(2026, 11, 6, 0, 0, 0, 0, time.UTC)); err == nil {
		t.Fatal("malformed timestamp did not error")
	}

	// The calendar guard routes impossible dates to the parser (which errors)
	// and accepts only real dates, including leap days.
	cases := []struct {
		timestamp string
		want      string
		wantErr   bool
	}{
		{"2026-11-05T10:00:00Z", "2026-11-05", false},
		{"2026-13-01T10:00:00Z", "", true},
		{"2026-00-10T10:00:00Z", "", true},
		{"2026-02-30T10:00:00Z", "", true},
		{"2025-02-29T10:00:00Z", "", true},
		{"2024-02-29T10:00:00Z", "2024-02-29", false},
		{"2000-02-29T10:00:00Z", "2000-02-29", false},
		{"1900-02-29T10:00:00Z", "", true},
	}
	for _, tc := range cases {
		got, err := store.localDayBucket(tc.timestamp)
		if tc.wantErr {
			if err == nil {
				t.Errorf("localDayBucket(%q) = %q, want an error", tc.timestamp, got)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("localDayBucket(%q) = %q, err %v, want %q", tc.timestamp, got, err, tc.want)
		}
	}
}

func BenchmarkDailyUsage(b *testing.B) {
	store, err := Open(b.TempDir()+"/tokemon.db", catalog.Empty())
	if err != nil {
		b.Fatal(err)
	}
	defer store.Close()
	base := time.Date(2025, 11, 5, 0, 0, 0, 0, time.UTC)
	var batch []usage.Event
	for day := 0; day < 365; day++ {
		for hour := 0; hour < 24; hour++ {
			batch = append(batch, usage.Event{SchemaVersion: usage.SchemaVersion, EventID: fmt.Sprintf("bench-%d-%d", day, hour), Timestamp: base.AddDate(0, 0, day).Add(time.Duration(hour) * time.Hour), MachineID: "machine", Provider: "provider", Model: "model", Tool: "codex", TotalTokens: usage.Int64(100), TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "codex", AdapterVersion: "test"}})
		}
	}
	if _, err := store.Ingest(context.Background(), batch); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for index := 0; index < b.N; index++ {
		if _, err := store.DailyUsage(context.Background(), base.AddDate(0, 0, 1), base.AddDate(1, 0, 1)); err != nil {
			b.Fatal(err)
		}
	}
}

// DST transitions move local midnight across UTC time, so a constant-offset
// bucketing mislabels events near the transition. Segments from ZoneBounds
// must keep both events on their true local date: with America/New_York
// falling back at 2026-11-01T06:00Z, the events below are 00:30 EDT on Nov 1
// and 23:30 EST on Nov 1 — the same local day, reachable only with each
// segment's own offset.
func TestDailyUsageDSTTransitionSegments(t *testing.T) {
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Skipf("tzdata unavailable: %v", err)
	}
	store, err := OpenWithLocation(t.TempDir()+"/tokemon.db", catalog.Empty(), loc)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	events := []usage.Event{
		{SchemaVersion: usage.SchemaVersion, EventID: "dst-edt", Timestamp: time.Date(2026, 11, 1, 4, 30, 0, 0, time.UTC), MachineID: "machine", Provider: "provider", Model: "model", Tool: "codex", TotalTokens: usage.Int64(3), TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "codex", AdapterVersion: "test"}},
		{SchemaVersion: usage.SchemaVersion, EventID: "dst-est", Timestamp: time.Date(2026, 11, 2, 4, 30, 0, 0, time.UTC), MachineID: "machine", Provider: "provider", Model: "model", Tool: "codex", TotalTokens: usage.Int64(7), TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "codex", AdapterVersion: "test"}},
		{SchemaVersion: usage.SchemaVersion, EventID: "dst-next-day", Timestamp: time.Date(2026, 11, 2, 5, 0, 0, 0, time.UTC), MachineID: "machine", Provider: "provider", Model: "model", Tool: "codex", TotalTokens: usage.Int64(1), TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "codex", AdapterVersion: "test"}},
	}
	if result, err := store.Ingest(context.Background(), events); err != nil || result.Accepted != 3 {
		t.Fatalf("ingest = %+v, err %v", result, err)
	}
	daily, err := store.DailyUsage(context.Background(), time.Date(2026, 10, 31, 0, 0, 0, 0, loc), time.Date(2026, 11, 3, 0, 0, 0, 0, loc))
	if err != nil {
		t.Fatal(err)
	}
	if len(daily) != 2 {
		t.Fatalf("daily = %+v, want 2 local days", daily)
	}
	if daily[0].Date != "2026-11-01" || daily[0].Tokens != 10 || daily[1].Date != "2026-11-02" || daily[1].Tokens != 1 {
		t.Fatalf("dst daily buckets = %+v, want 10 tokens on 11-01 and 1 on 11-02", daily)
	}
}

func TestStoreLocationContract(t *testing.T) {
	var nilStore *Store
	if got := nilStore.Location(); got != time.UTC {
		t.Fatalf("(*Store)(nil).Location() = %v, want UTC", got)
	}
	if got := (&Store{}).Location(); got != time.UTC {
		t.Fatalf("(&Store{}).Location() = %v, want UTC", got)
	}

	defaultStore, err := Open(filepath.Join(t.TempDir(), "default.db"), catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer defaultStore.Close()
	if got := defaultStore.Location(); got != time.UTC {
		t.Fatalf("Open().Location() = %v, want UTC", got)
	}

	custom := time.FixedZone("UTC-4", -4*60*60)
	customStore, err := OpenWithLocation(filepath.Join(t.TempDir(), "custom.db"), catalog.Empty(), custom)
	if err != nil {
		t.Fatal(err)
	}
	defer customStore.Close()
	if got := customStore.Location(); got != custom {
		t.Fatalf("OpenWithLocation().Location() = %v, want %v", got, custom)
	}
}

func TestOverviewPopulatesCompositionAndEmptyZeroes(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "tokemon.db"), catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	emptyOverview, err := store.Overview(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if emptyOverview.Composition != (TokenComposition{}) {
		t.Fatalf("empty overview.Composition = %+v, want zero value", emptyOverview.Composition)
	}

	events := []usage.Event{
		{
			SchemaVersion: usage.SchemaVersion, EventID: "ov-detailed", Timestamp: time.Now().UTC(),
			MachineID: "machine", Provider: "openai", Model: "model", Tool: "codex",
			InputTokens: usage.Int64(40), CacheReadTokens: usage.Int64(50), CacheWriteTokens: usage.Int64(10),
			OutputTokens: usage.Int64(20), TotalTokens: usage.Int64(120),
			TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "codex", AdapterVersion: "1"},
		},
		{
			SchemaVersion: usage.SchemaVersion, EventID: "ov-aggregate", Timestamp: time.Now().UTC(),
			MachineID: "machine", Provider: "other", Model: "model", Tool: "other",
			TotalTokens:   usage.Int64(30),
			TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "other", AdapterVersion: "1"},
		},
	}
	if _, err := store.Ingest(context.Background(), events); err != nil {
		t.Fatal(err)
	}

	overview, err := store.Overview(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := TokenComposition{
		InputTokens:         100,
		UncachedInputTokens: 40,
		CachedInputTokens:   60,
		OutputTokens:        20,
		UnclassifiedTokens:  30,
	}
	if overview.Composition != want {
		t.Fatalf("overview.Composition = %+v, want %+v", overview.Composition, want)
	}
	direct, err := store.TokenComposition(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if overview.Composition != direct {
		t.Fatalf("overview.Composition = %+v != TokenComposition = %+v", overview.Composition, direct)
	}
}

func TestMigrateDeduplicatesCodexUsageWhenBelowSchemaVersion(t *testing.T) {
	for _, fromVersion := range []int{0, 3, 4} {
		t.Run(fmt.Sprintf("from-v%d", fromVersion), func(t *testing.T) {
			directory := t.TempDir()
			path := filepath.Join(directory, "tokemon.db")
			store, err := Open(path, catalog.Empty())
			if err != nil {
				t.Fatal(err)
			}
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}

			raw, err := sql.Open("sqlite", path)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := raw.Exec(`DROP INDEX idx_usage_events_codex_usage`); err != nil {
				raw.Close()
				t.Fatal(err)
			}
			ts := "2026-11-20T12:00:00Z"
			for _, id := range []string{"codex-dup-1", "codex-dup-2"} {
				if _, err := raw.Exec(`
INSERT INTO usage_events (
  event_id, timestamp, machine_id, project, provider, raw_model, canonical_model,
  tool, input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, reasoning_tokens, total_tokens,
  cost, cost_estimated, currency, session_id, duration_ms, token_accuracy, adapter, adapter_version
) VALUES (?, ?, 'box', 'proj', 'openai', 'gpt-5', 'gpt-5', 'codex', 10, 5, 2, 0, 1, 18, 0.01, 0, 'USD', 'sess-1', 100, 'reported', 'codex', '1')`,
					id, ts); err != nil {
					raw.Close()
					t.Fatal(err)
				}
			}
			if _, err := raw.Exec(`
INSERT INTO usage_events (
  event_id, timestamp, machine_id, project, provider, raw_model, canonical_model,
  tool, input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, reasoning_tokens, total_tokens,
  cost, cost_estimated, currency, session_id, duration_ms, token_accuracy, adapter, adapter_version
) VALUES ('other-1', ?, 'box', 'proj', 'anthropic', 'claude-sonnet-4', 'claude-sonnet-4', 'claude-code', 20, 10, 0, 0, 0, 30, 0.02, 0, 'USD', 'sess-2', 200, 'reported', 'claude-code', '1')`,
				ts); err != nil {
				raw.Close()
				t.Fatal(err)
			}
			if _, err := raw.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, fromVersion)); err != nil {
				raw.Close()
				t.Fatal(err)
			}
			if err := raw.Close(); err != nil {
				t.Fatal(err)
			}

			reopened, err := Open(path, catalog.Empty())
			if err != nil {
				t.Fatalf("Open from v%d failed: %v", fromVersion, err)
			}
			defer reopened.Close()

			gotVersion, err := schemaVersion(context.Background(), reopened.db)
			if err != nil || gotVersion != databaseSchemaVersion {
				t.Fatalf("schemaVersion = %d (err=%v), want %d", gotVersion, err, databaseSchemaVersion)
			}
			var indexCount int
			if err := reopened.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = 'idx_usage_events_codex_usage'`).Scan(&indexCount); err != nil || indexCount != 1 {
				t.Fatalf("idx_usage_events_codex_usage count = %d, err = %v", indexCount, err)
			}
			events, err := reopened.Events(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if len(events) != 2 {
				t.Fatalf("len(Events) = %d, want 2: %+v", len(events), events)
			}
			if events[0].EventID != "codex-dup-1" || events[1].EventID != "other-1" {
				t.Fatalf("Events = %+v, want [codex-dup-1, other-1]", events)
			}
			backups, err := filepath.Glob(filepath.Join(directory, "backups", fmt.Sprintf("tokemon-v%d-before-v%d-*.db", fromVersion, databaseSchemaVersion)))
			if err != nil || len(backups) != 1 {
				t.Fatalf("backups = %v, err = %v", backups, err)
			}
		})
	}
}

func TestMigrateSkipsCodexDeduplicationAtCurrentSchemaVersion(t *testing.T) {
	t.Run("steady-state-reopen", func(t *testing.T) {
		directory := t.TempDir()
		path := filepath.Join(directory, "tokemon.db")
		store, err := Open(path, catalog.Empty())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.Ingest(context.Background(), []usage.Event{
			{
				SchemaVersion: usage.SchemaVersion, EventID: "codex-1", Timestamp: time.Now().UTC(),
				MachineID: "box", SessionID: "s1", Provider: "openai", Model: "gpt-5", Tool: "codex",
				InputTokens: usage.Int64(10), OutputTokens: usage.Int64(5), CacheReadTokens: usage.Int64(0),
				CacheWriteTokens: usage.Int64(0), ReasoningTokens: usage.Int64(0), TotalTokens: usage.Int64(15),
				TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "codex", AdapterVersion: "1"},
			},
			{
				SchemaVersion: usage.SchemaVersion, EventID: "agg-1", Timestamp: time.Now().UTC(),
				MachineID: "box", SessionID: "s2", Provider: "other", Model: "m1", Tool: "other",
				TotalTokens:   usage.Int64(25),
				TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "other", AdapterVersion: "1"},
			},
		}); err != nil {
			t.Fatal(err)
		}
		if err := store.Close(); err != nil {
			t.Fatal(err)
		}

		reopened, err := Open(path, catalog.Empty())
		if err != nil {
			t.Fatal(err)
		}
		defer reopened.Close()
		events, err := reopened.Events(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if len(events) != 2 {
			t.Fatalf("len(Events) = %d, want 2", len(events))
		}
		backups, err := filepath.Glob(filepath.Join(directory, "backups", "*.db"))
		if err != nil || len(backups) != 0 {
			t.Fatalf("unexpected backups on steady-state reopen: %v, err=%v", backups, err)
		}
	})

	t.Run("skips-delete-when-at-current-version", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "tokemon.db")
		store, err := Open(path, catalog.Empty())
		if err != nil {
			t.Fatal(err)
		}
		if err := store.Close(); err != nil {
			t.Fatal(err)
		}

		raw, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := raw.Exec(`DROP INDEX idx_usage_events_codex_usage`); err != nil {
			raw.Close()
			t.Fatal(err)
		}
		ts := "2026-11-20T12:00:00Z"
		for _, id := range []string{"codex-dup-1", "codex-dup-2"} {
			if _, err := raw.Exec(`
INSERT INTO usage_events (
  event_id, timestamp, machine_id, project, provider, raw_model, canonical_model,
  tool, input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, reasoning_tokens, total_tokens,
  cost, cost_estimated, currency, session_id, duration_ms, token_accuracy, adapter, adapter_version
) VALUES (?, ?, 'box', 'proj', 'openai', 'gpt-5', 'gpt-5', 'codex', 10, 5, 2, 0, 1, 18, 0.01, 0, 'USD', 'sess-1', 100, 'reported', 'codex', '1')`,
				id, ts); err != nil {
				raw.Close()
				t.Fatal(err)
			}
		}
		if err := raw.Close(); err != nil {
			t.Fatal(err)
		}

		// Because PRAGMA user_version is already databaseSchemaVersion, migrate()
		// must skip the Codex dedup DELETE and fail on CREATE UNIQUE INDEX.
		_, err = Open(path, catalog.Empty())
		if err == nil || !strings.Contains(err.Error(), "create Codex usage deduplication index") {
			t.Fatalf("Open at current schema version err = %v, want create Codex usage deduplication index error", err)
		}

		check, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		defer check.Close()
		var count int
		if err := check.QueryRow(`SELECT COUNT(*) FROM usage_events`).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 2 {
			t.Fatalf("usage_events count = %d, want 2 (dedup DELETE must be skipped)", count)
		}
	})
}

func TestOpenConfiguresReadWriteSplitAndPragmas(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tokemon.db")
	store, err := Open(path, catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}

	if store.readDB == nil || store.readDB == store.db {
		store.Close()
		t.Fatalf("file-backed store must use separate readDB pool")
	}
	if got := store.db.Stats().MaxOpenConnections; got != 1 {
		store.Close()
		t.Fatalf("writer MaxOpenConnections = %d, want 1", got)
	}
	if got := store.readDB.Stats().MaxOpenConnections; got != 4 {
		store.Close()
		t.Fatalf("reader MaxOpenConnections = %d, want 4", got)
	}

	if _, err := store.readDB.Exec(`INSERT INTO machines (id, name, first_seen_at, last_seen_at) VALUES ('ro', 'ro', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`); err == nil {
		store.Close()
		t.Fatal("expected write on readDB to fail")
	}

	// Hold all 4 readDB connections simultaneously to verify PRAGMAs apply to every pooled conn.
	ctx := context.Background()
	conns := make([]*sql.Conn, 4)
	for i := range conns {
		conn, err := store.readDB.Conn(ctx)
		if err != nil {
			store.Close()
			t.Fatalf("readDB.Conn[%d]: %v", i, err)
		}
		conns[i] = conn
	}
	for i, conn := range conns {
		var busyTimeout, syncMode, cacheSize, tempStore int
		var mmapSize int64
		if err := conn.QueryRowContext(ctx, `PRAGMA busy_timeout`).Scan(&busyTimeout); err != nil || busyTimeout != 5000 {
			t.Errorf("conn[%d] busy_timeout = %d, err=%v", i, busyTimeout, err)
		}
		if err := conn.QueryRowContext(ctx, `PRAGMA synchronous`).Scan(&syncMode); err != nil || syncMode != 1 {
			t.Errorf("conn[%d] synchronous = %d, err=%v (want 1/NORMAL)", i, syncMode, err)
		}
		if err := conn.QueryRowContext(ctx, `PRAGMA cache_size`).Scan(&cacheSize); err != nil || cacheSize != -64000 {
			t.Errorf("conn[%d] cache_size = %d, err=%v", i, cacheSize, err)
		}
		if err := conn.QueryRowContext(ctx, `PRAGMA temp_store`).Scan(&tempStore); err != nil || tempStore != 2 {
			t.Errorf("conn[%d] temp_store = %d, err=%v (want 2/MEMORY)", i, tempStore, err)
		}
		if err := conn.QueryRowContext(ctx, `PRAGMA mmap_size`).Scan(&mmapSize); err != nil || mmapSize < 0 {
			t.Errorf("conn[%d] mmap_size = %d, err=%v", i, mmapSize, err)
		}
		_ = conn.Close()
	}

	if _, err := store.Ingest(ctx, []usage.Event{{
		SchemaVersion: usage.SchemaVersion,
		EventID:       "wal-cleanup-ev",
		Timestamp:     time.Now().UTC(),
		MachineID:     "box",
		Provider:      "openai",
		Model:         "gpt-5",
		Tool:          "codex",
		TotalTokens:   usage.Int64(10),
		TokenAccuracy: usage.AccuracyReported,
		Source:        usage.Source{Adapter: "codex", AdapterVersion: "1"},
	}}); err != nil {
		store.Close()
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path + "-wal"); !os.IsNotExist(err) {
		t.Fatalf("expected -wal sidecar to be cleaned up on Close, stat err = %v", err)
	}

	memStore, err := Open(":memory:", catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	if memStore.readDB != memStore.db {
		memStore.Close()
		t.Fatal(":memory: store must alias readDB to db")
	}
	if _, err := memStore.Ingest(ctx, []usage.Event{{
		SchemaVersion: usage.SchemaVersion,
		EventID:       "mem-ev",
		Timestamp:     time.Now().UTC(),
		MachineID:     "box",
		Provider:      "openai",
		Model:         "gpt-5",
		Tool:          "codex",
		TotalTokens:   usage.Int64(25),
		TokenAccuracy: usage.AccuracyReported,
		Source:        usage.Source{Adapter: "codex", AdapterVersion: "1"},
	}}); err != nil {
		memStore.Close()
		t.Fatal(err)
	}
	if got, err := memStore.LifetimeTokens(ctx); err != nil || got != 25 {
		memStore.Close()
		t.Fatalf("memStore LifetimeTokens = %d, err=%v", got, err)
	}
	if err := memStore.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestReadYourOwnWritesAndConcurrentIngestReads(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "tokemon.db"), catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	if _, err := store.Ingest(ctx, []usage.Event{{
		SchemaVersion: usage.SchemaVersion,
		EventID:       "ryow-1",
		Timestamp:     time.Now().UTC(),
		MachineID:     "box",
		Provider:      "openai",
		Model:         "gpt-5",
		Tool:          "codex",
		SessionID:     "sess-ryow",
		TotalTokens:   usage.Int64(77),
		TokenAccuracy: usage.AccuracyReported,
		Source:        usage.Source{Adapter: "codex", AdapterVersion: "1"},
	}}); err != nil {
		t.Fatal(err)
	}
	if total, err := store.LifetimeTokens(ctx); err != nil || total != 77 {
		t.Fatalf("immediate read-your-own-write LifetimeTokens = %d, err=%v", total, err)
	}
	sessions, err := store.Sessions(ctx, AnalyticsQuery{Period: "30d"})
	if err != nil || len(sessions) != 1 || sessions[0].SessionID != "sess-ryow" {
		t.Fatalf("immediate read-your-own-write Sessions = %+v, err=%v", sessions, err)
	}

	var wg sync.WaitGroup
	for w := 0; w < 2; w++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < 10; i++ {
				if _, err := store.Ingest(ctx, []usage.Event{{
					SchemaVersion: usage.SchemaVersion,
					EventID:       fmt.Sprintf("conc-%d-%d", worker, i),
					Timestamp:     time.Now().UTC(),
					MachineID:     fmt.Sprintf("box-%d", worker),
					Provider:      "openai",
					Model:         "gpt-5",
					Tool:          "codex",
					SessionID:     fmt.Sprintf("sess-%d-%d", worker, i),
					TotalTokens:   usage.Int64(10),
					TokenAccuracy: usage.AccuracyReported,
					Source:        usage.Source{Adapter: "codex", AdapterVersion: "1"},
				}}); err != nil {
					t.Errorf("concurrent ingest: %v", err)
					return
				}
			}
		}(w)
	}
	for r := 0; r < 6; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 15; i++ {
				if err := store.Ready(ctx); err != nil {
					t.Errorf("Ready: %v", err)
					return
				}
				if _, err := store.LifetimeTokens(ctx); err != nil {
					t.Errorf("LifetimeTokens: %v", err)
					return
				}
				if _, err := store.Overview(ctx); err != nil {
					t.Errorf("Overview: %v", err)
					return
				}
				if _, err := store.Sessions(ctx, AnalyticsQuery{Period: "30d"}); err != nil {
					t.Errorf("Sessions: %v", err)
					return
				}
				if _, err := store.MachinesAt(ctx, time.Now()); err != nil {
					t.Errorf("MachinesAt: %v", err)
					return
				}
				if _, err := store.DisplayAliases(ctx); err != nil {
					t.Errorf("DisplayAliases: %v", err)
					return
				}
			}
		}()
	}
	wg.Wait()
}

func TestSessionsCompositeIndexExists(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "tokemon.db"), catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	var name string
	if err := store.readHandle().QueryRow(`SELECT name FROM sqlite_master WHERE type = 'index' AND name = 'idx_usage_events_sessions_timestamp'`).Scan(&name); err != nil {
		t.Fatalf("composite sessions index missing after migration: %v", err)
	}
}

func TestAnalyticsSinglePassEdgeCases(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	store, err := OpenWithLocation(filepath.Join(t.TempDir(), "tokemon.db"), catalog.Empty(), ny)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	// 2026-03-08 06:30 UTC = 01:30 EST (before spring-forward)
	// 2026-03-08 07:30 UTC = 03:30 EDT (after spring-forward)
	// 2026-03-09 03:30 UTC = 2026-03-08 23:30 EDT
	// 2026-03-09 04:30 UTC = 2026-03-09 00:30 EDT
	events := []usage.Event{
		{
			SchemaVersion: usage.SchemaVersion, EventID: "sp-unknown-cost",
			Timestamp: time.Date(2026, 3, 8, 6, 30, 0, 0, time.UTC),
			MachineID: "m1", Project: "", Provider: "openai", Model: "gpt-5", Tool: "codex",
			SessionID: "s1", InputTokens: usage.Int64(10), CacheReadTokens: usage.Int64(5),
			Cost: usage.Float64(0.25), TokenAccuracy: usage.AccuracyReported,
			Source: usage.Source{Adapter: "codex", AdapterVersion: "1"},
		},
		{
			SchemaVersion: usage.SchemaVersion, EventID: "sp-cache-write",
			Timestamp: time.Date(2026, 3, 8, 7, 30, 0, 0, time.UTC),
			MachineID: "m1", Project: "proj-b", Provider: "openai", Model: "gpt-5", Tool: "codex",
			SessionID: "s1", InputTokens: usage.Int64(20), CacheReadTokens: usage.Int64(10), CacheWriteTokens: usage.Int64(5),
			OutputTokens: usage.Int64(15), TotalTokens: usage.Int64(50),
			TokenAccuracy: usage.AccuracyReported,
			Source:        usage.Source{Adapter: "codex", AdapterVersion: "1"},
		},
		{
			SchemaVersion: usage.SchemaVersion, EventID: "sp-tie-a",
			Timestamp: time.Date(2026, 3, 9, 3, 30, 0, 0, time.UTC),
			MachineID: "m1", Project: "proj-a", Provider: "openai", Model: "gpt-5", Tool: "codex",
			SessionID: "s2", TotalTokens: usage.Int64(50),
			TokenAccuracy: usage.AccuracyReported,
			Source:        usage.Source{Adapter: "codex", AdapterVersion: "1"},
		},
		{
			SchemaVersion: usage.SchemaVersion, EventID: "sp-next-day",
			Timestamp: time.Date(2026, 3, 9, 4, 30, 0, 0, time.UTC),
			MachineID: "m1", Project: "proj-c", Provider: "openai", Model: "gpt-5", Tool: "codex",
			TotalTokens:   usage.Int64(30),
			TokenAccuracy: usage.AccuracyReported,
			Source:        usage.Source{Adapter: "codex", AdapterVersion: "1"},
		},
	}
	if _, err := store.Ingest(context.Background(), events); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 3, 9, 12, 0, 0, 0, ny)
	res, err := store.Analytics(context.Background(), AnalyticsQuery{Period: "7d", Dimension: "projects", Now: now})
	if err != nil {
		t.Fatal(err)
	}
	if res.Summary.Events != 4 || res.Summary.UnknownEvents != 1 || res.Summary.Tokens != 130 {
		t.Fatalf("summary = %+v", res.Summary)
	}
	if res.Summary.EstimatedCost.Amount != 0.25 || res.Summary.EstimatedCost.PricedTokens != 0 || res.Summary.EstimatedCost.UnpricedTokens != 130 {
		t.Fatalf("cost summary = %+v", res.Summary.EstimatedCost)
	}
	// Summary.Cache counts cache_read_tokens only (5 + 10 = 15), eligible = (10+5) + (20+10) = 45.
	if res.Summary.Cache.CachedTokens != 15 || res.Summary.Cache.EligibleTokens != 45 {
		t.Fatalf("cache summary = %+v, want cached=15 eligible=45", res.Summary.Cache)
	}
	if res.Summary.Threads != 2 || res.Summary.SessionTokens != 100 || res.Summary.ActiveDays != 2 {
		t.Fatalf("threads/sessions/days = %+v", res.Summary)
	}

	// Points.CachedTokens includes BOTH cache_read_tokens and cache_write_tokens (5 + 10 + 5 = 20 on 2026-03-08).
	var mar8 AnalyticsPoint
	for _, pt := range res.Points {
		if pt.Date == "2026-03-08" {
			mar8 = pt
		}
	}
	if mar8.Tokens != 100 || mar8.UnknownEvents != 1 || mar8.CachedTokens != 20 {
		t.Fatalf("mar8 point = %+v, want tokens=100 unknown=1 cached=20", mar8)
	}

	// Breakdown tie-breaking (Tokens DESC, Name ASC) and Unknown bucket.
	if len(res.Breakdown) != 4 {
		t.Fatalf("breakdown len = %d, want 4: %+v", len(res.Breakdown), res.Breakdown)
	}
	if res.Breakdown[0].Name != "proj-a" || res.Breakdown[0].Tokens != 50 ||
		res.Breakdown[1].Name != "proj-b" || res.Breakdown[1].Tokens != 50 ||
		res.Breakdown[2].Name != "proj-c" || res.Breakdown[2].Tokens != 30 ||
		res.Breakdown[3].Name != "Unknown" || res.Breakdown[3].Tokens != 0 || res.Breakdown[3].Events != 1 {
		t.Fatalf("unexpected breakdown order/buckets: %+v", res.Breakdown)
	}

	// 24h DST hourly buckets: 2026-03-08 06:30 UTC (01:30 EST) and 07:30 UTC (03:30 EDT) are consecutive hours.
	hourly, err := store.Analytics(context.Background(), AnalyticsQuery{Period: "24h", Dimension: "projects", Now: time.Date(2026, 3, 8, 12, 0, 0, 0, ny)})
	if err != nil {
		t.Fatal(err)
	}
	if len(hourly.Points) != 25 {
		t.Fatalf("24h DST points len = %d, want 25", len(hourly.Points))
	}
}

func TestOverviewByMachineReusesMachinesAndBreaksTies(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "tokemon.db"), catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	if err := store.RecordHeartbeat(ctx, AgentHeartbeat{MachineID: "hb-only"}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Ingest(ctx, []usage.Event{
		{SchemaVersion: usage.SchemaVersion, EventID: "ov-b", Timestamp: time.Now().UTC(), MachineID: "m-b", Provider: "openai", Model: "gpt-5", Tool: "codex", TotalTokens: usage.Int64(50), TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "codex", AdapterVersion: "1"}},
		{SchemaVersion: usage.SchemaVersion, EventID: "ov-a", Timestamp: time.Now().UTC(), MachineID: "m-a", Provider: "openai", Model: "gpt-5", Tool: "codex", TotalTokens: usage.Int64(50), TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "codex", AdapterVersion: "1"}},
	}); err != nil {
		t.Fatal(err)
	}
	// Insert an orphaned usage_events row with no machines entry.
	if _, err := store.db.ExecContext(ctx, `INSERT INTO usage_events (event_id, timestamp, machine_id, project, provider, raw_model, canonical_model, tool, total_tokens, token_accuracy, adapter, adapter_version) VALUES ('ov-orphan', ?, 'm-orphan', '', 'openai', 'gpt-5', 'gpt-5', 'codex', 100, 'reported', 'codex', '1')`, time.Now().UTC().Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}

	overview, err := store.Overview(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(overview.ByMachine) != 3 {
		t.Fatalf("ByMachine = %+v, want 3 (orphan + 2 ingested, excluding heartbeat-only)", overview.ByMachine)
	}
	if overview.ByMachine[0].Machine != "m-orphan" || overview.ByMachine[0].Tokens != 100 ||
		overview.ByMachine[1].Machine != "m-a" || overview.ByMachine[1].Tokens != 50 ||
		overview.ByMachine[2].Machine != "m-b" || overview.ByMachine[2].Tokens != 50 {
		t.Fatalf("ByMachine order/tie-break = %+v", overview.ByMachine)
	}
}

func TestSessionsWithLimitBoundsResults(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "tokemon.db"), catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	events := make([]usage.Event, 0, 12)
	base := time.Now().UTC().Add(-time.Hour)
	for i := 0; i < 12; i++ {
		events = append(events, usage.Event{
			SchemaVersion: usage.SchemaVersion,
			EventID:       fmt.Sprintf("lim-%d", i),
			Timestamp:     base.Add(time.Duration(i) * time.Minute),
			MachineID:     "box",
			SessionID:     fmt.Sprintf("sess-%02d", i),
			Provider:      "openai",
			Model:         "gpt-5",
			Tool:          "codex",
			TotalTokens:   usage.Int64(int64(10 + i)),
			TokenAccuracy: usage.AccuracyReported,
			Source:        usage.Source{Adapter: "codex", AdapterVersion: "1"},
		})
	}
	if _, err := store.Ingest(ctx, events); err != nil {
		t.Fatal(err)
	}

	got8, err := store.SessionsWithLimit(ctx, AnalyticsQuery{Period: "30d"}, "when", "desc", 8)
	if err != nil || len(got8) != 8 || got8[0].SessionID != "sess-11" {
		t.Fatalf("limit 8 = len %d, first %+v, err=%v", len(got8), got8[0], err)
	}
	got2, err := store.SessionsWithLimit(ctx, AnalyticsQuery{Period: "30d"}, "tokens", "asc", 2)
	if err != nil || len(got2) != 2 || got2[0].SessionID != "sess-00" {
		t.Fatalf("limit 2 = len %d, err=%v", len(got2), err)
	}
	gotDefault, err := store.SessionsWithLimit(ctx, AnalyticsQuery{Period: "30d"}, "when", "desc", 0)
	if err != nil || len(gotDefault) != 12 {
		t.Fatalf("limit 0 default = len %d, err=%v", len(gotDefault), err)
	}
}

func TestAnalytics24hFallBackDSTAndFractionalOffsetBuckets(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	store, err := OpenWithLocation(filepath.Join(t.TempDir(), "tokemon.db"), catalog.Empty(), ny)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	// Fall-back DST on 2026-11-01 in America/New_York:
	//   2026-11-01T05:15:00Z = 01:15 EDT (-04:00) -> bucket 2026-11-01T05:00:00Z
	//   2026-11-01T06:15:00Z = 01:15 EST (-05:00) -> bucket 2026-11-01T06:00:00Z
	//   2026-11-01T06:45:00Z = 01:45 EST (-05:00) -> bucket 2026-11-01T06:00:00Z (inside [06:30Z, +24h))
	events := []usage.Event{
		{
			SchemaVersion: usage.SchemaVersion, EventID: "dst-fb-edt",
			Timestamp: time.Date(2026, 11, 1, 5, 15, 0, 0, time.UTC),
			MachineID: "m1", Project: "proj-edt", Provider: "openai", Model: "gpt-5", Tool: "codex",
			InputTokens: usage.Int64(100), CacheReadTokens: usage.Int64(50), OutputTokens: usage.Int64(100), TotalTokens: usage.Int64(250),
			TokenAccuracy: usage.AccuracyReported,
			Source:        usage.Source{Adapter: "codex", AdapterVersion: "1"},
		},
		{
			SchemaVersion: usage.SchemaVersion, EventID: "dst-fb-est",
			Timestamp: time.Date(2026, 11, 1, 6, 15, 0, 0, time.UTC),
			MachineID: "m1", Project: "proj-est", Provider: "openai", Model: "gpt-5", Tool: "codex",
			InputTokens: usage.Int64(200), CacheReadTokens: usage.Int64(100), OutputTokens: usage.Int64(100), TotalTokens: usage.Int64(400),
			TokenAccuracy: usage.AccuracyReported,
			Source:        usage.Source{Adapter: "codex", AdapterVersion: "1"},
		},
		{
			SchemaVersion: usage.SchemaVersion, EventID: "dst-fb-est-after",
			Timestamp: time.Date(2026, 11, 1, 6, 45, 0, 0, time.UTC),
			MachineID: "m1", Project: "proj-est-late", Provider: "openai", Model: "gpt-5", Tool: "codex",
			InputTokens: usage.Int64(75), CacheReadTokens: usage.Int64(25), OutputTokens: usage.Int64(50), TotalTokens: usage.Int64(150),
			TokenAccuracy: usage.AccuracyReported,
			Source:        usage.Source{Adapter: "codex", AdapterVersion: "1"},
		},
	}
	if _, err := store.Ingest(context.Background(), events); err != nil {
		t.Fatal(err)
	}

	res, err := store.Analytics(context.Background(), AnalyticsQuery{
		Period:    "24h",
		Dimension: "projects",
		Now:       time.Date(2026, 11, 1, 23, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Points) != 25 {
		t.Fatalf("fall-back DST 24h points len = %d, want 25", len(res.Points))
	}
	byDate := make(map[string]AnalyticsPoint, len(res.Points))
	for _, pt := range res.Points {
		byDate[pt.Date] = pt
	}
	if got := byDate["2026-11-01T05:00:00Z"]; got.Tokens != 250 || got.Events != 1 || got.InputTokens != 100 || got.CachedTokens != 50 || got.OutputTokens != 100 {
		t.Fatalf("01:00 EDT bucket (05:00Z) = %+v, want tokens=250 events=1", got)
	}
	if got := byDate["2026-11-01T06:00:00Z"]; got.Tokens != 550 || got.Events != 2 || got.InputTokens != 275 || got.CachedTokens != 125 || got.OutputTokens != 150 {
		t.Fatalf("01:00 EST bucket (06:00Z) = %+v, want tokens=550 events=2", got)
	}
	shareByDate := make(map[string]AnalyticsSharePoint, len(res.SharePoints))
	for _, sp := range res.SharePoints {
		shareByDate[sp.Date] = sp
	}
	if sp := shareByDate["2026-11-01T05:00:00Z"]; sp.Tokens != 250 {
		t.Fatalf("05:00Z share point tokens = %d, want 250", sp.Tokens)
	}
	if sp := shareByDate["2026-11-01T06:00:00Z"]; sp.Tokens != 550 {
		t.Fatalf("06:00Z share point tokens = %d, want 550", sp.Tokens)
	}

	// Window starting inside the second 01:xx hour (01:30 EST = 06:30Z):
	// must emit 25 buckets from 2026-11-01T06:00:00Z through 2026-11-02T06:00:00Z.
	shifted, err := store.Analytics(context.Background(), AnalyticsQuery{
		Period:    "24h",
		Dimension: "projects",
		Now:       time.Date(2026, 11, 2, 6, 30, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(shifted.Points) != 25 {
		t.Fatalf("fall-back 01:30 EST 24h points len = %d, want 25", len(shifted.Points))
	}
	if shifted.Points[0].Date != "2026-11-01T06:00:00Z" || shifted.Points[len(shifted.Points)-1].Date != "2026-11-02T06:00:00Z" {
		t.Fatalf("fall-back 01:30 EST 24h bounds = [%s .. %s], want [2026-11-01T06:00:00Z .. 2026-11-02T06:00:00Z]", shifted.Points[0].Date, shifted.Points[len(shifted.Points)-1].Date)
	}
	if shifted.Points[0].Tokens != 150 || shifted.Points[0].Events != 1 {
		t.Fatalf("first bucket 2026-11-01T06:00:00Z = %+v, want tokens=150 events=1", shifted.Points[0])
	}
	if len(shifted.SharePoints) != 25 || shifted.SharePoints[0].Date != "2026-11-01T06:00:00Z" {
		t.Fatalf("shifted SharePoints = len %d first %s, want len 25 starting 2026-11-01T06:00:00Z", len(shifted.SharePoints), shifted.SharePoints[0].Date)
	}

	// Fractional-hour offset (Asia/Kolkata +05:30):
	// 2026-11-01T01:15:00Z = 06:45 IST -> local hour 06:00 IST = 2026-11-01T00:30:00Z.
	ist, err := time.LoadLocation("Asia/Kolkata")
	if err != nil {
		t.Fatal(err)
	}
	istStore, err := OpenWithLocation(filepath.Join(t.TempDir(), "tokemon-ist.db"), catalog.Empty(), ist)
	if err != nil {
		t.Fatal(err)
	}
	defer istStore.Close()
	if _, err := istStore.Ingest(context.Background(), []usage.Event{
		{
			SchemaVersion: usage.SchemaVersion, EventID: "ist-half-hour",
			Timestamp: time.Date(2026, 11, 1, 1, 15, 0, 0, time.UTC),
			MachineID: "m1", Project: "proj-ist", Provider: "openai", Model: "gpt-5", Tool: "codex",
			TotalTokens: usage.Int64(321), TokenAccuracy: usage.AccuracyReported,
			Source: usage.Source{Adapter: "codex", AdapterVersion: "1"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	istRes, err := istStore.Analytics(context.Background(), AnalyticsQuery{
		Period:    "24h",
		Dimension: "projects",
		Now:       time.Date(2026, 11, 1, 12, 15, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(istRes.Points) != 25 {
		t.Fatalf("IST 24h points len = %d, want 25", len(istRes.Points))
	}
	var foundIST bool
	for _, pt := range istRes.Points {
		if pt.Date == "2026-11-01T00:30:00Z" {
			foundIST = true
			if pt.Tokens != 321 || pt.Events != 1 || pt.Label != "Nov 1 06:00" {
				t.Fatalf("IST bucket = %+v, want tokens=321 events=1 label='Nov 1 06:00'", pt)
			}
		}
	}
	if !foundIST {
		t.Fatalf("IST half-hour bucket 2026-11-01T00:30:00Z missing from %+v", istRes.Points)
	}
}

func TestOverviewModelAndMachineEventAndUnknownCounts(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "counts.db"), catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	now := time.Now().UTC()
	if _, err := store.Ingest(context.Background(), []usage.Event{
		{
			SchemaVersion: usage.SchemaVersion,
			EventID:       "cnt-1",
			Timestamp:     now.Add(-2 * time.Minute),
			MachineID:     "mac-known",
			Provider:      "anthropic",
			Model:         "claude-sonnet-4",
			Tool:          "claude-code",
			TotalTokens:   usage.Int64(500),
			TokenAccuracy: usage.AccuracyReported,
			Source:        usage.Source{Adapter: "claude-code", AdapterVersion: "1"},
		},
		{
			SchemaVersion: usage.SchemaVersion,
			EventID:       "cnt-2",
			Timestamp:     now.Add(-time.Minute),
			MachineID:     "mac-known",
			Provider:      "anthropic",
			Model:         "claude-sonnet-4",
			Tool:          "claude-code",
			TokenAccuracy: usage.AccuracyUnknown,
			Source:        usage.Source{Adapter: "claude-code", AdapterVersion: "1"},
		},
		{
			SchemaVersion: usage.SchemaVersion,
			EventID:       "cnt-3",
			Timestamp:     now.Add(-30 * time.Second),
			MachineID:     "mac-unknown-only",
			Provider:      "openai",
			Model:         "gpt-unknown-only",
			Tool:          "codex",
			TokenAccuracy: usage.AccuracyUnknown,
			Source:        usage.Source{Adapter: "codex", AdapterVersion: "1"},
		},
	}); err != nil {
		t.Fatal(err)
	}

	overview, err := store.Overview(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	models := map[string]ModelTotal{}
	for _, m := range overview.ByModel {
		models[m.Model] = m
	}
	if got := models["claude-sonnet-4"]; got.Tokens != 500 || got.Events != 2 || got.UnknownEvents != 1 {
		t.Fatalf("claude-sonnet-4 = %+v, want tokens=500 events=2 unknown=1", got)
	}
	if got := models["gpt-unknown-only"]; got.Tokens != 0 || got.Events != 1 || got.UnknownEvents != 1 {
		t.Fatalf("gpt-unknown-only = %+v, want tokens=0 events=1 unknown=1", got)
	}
	machines := map[string]MachineTotal{}
	for _, m := range overview.ByMachine {
		machines[m.Machine] = m
	}
	if got := machines["mac-known"]; got.Tokens != 500 || got.Events != 2 || got.UnknownEvents != 1 {
		t.Fatalf("mac-known = %+v, want tokens=500 events=2 unknown=1", got)
	}
	if got := machines["mac-unknown-only"]; got.Tokens != 0 || got.Events != 1 || got.UnknownEvents != 1 {
		t.Fatalf("mac-unknown-only = %+v, want tokens=0 events=1 unknown=1", got)
	}
}

func TestDisplayAliasesReturnsClonedSlice(t *testing.T) {
	store, err := Open(t.TempDir()+"/tokemon.db", catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	if err := store.SetDisplayAlias(ctx, AliasKindModel, "gpt-5", "GPT Five"); err != nil {
		t.Fatal(err)
	}
	if err := store.SetDisplayAlias(ctx, AliasKindMachine, "mac-1", "Main Mac"); err != nil {
		t.Fatal(err)
	}

	first, err := store.DisplayAliases(ctx)
	if err != nil || len(first) != 2 {
		t.Fatalf("DisplayAliases = %+v, err=%v", first, err)
	}
	first[0].Alias = "MUTATED"
	first[1].Identity = "MUTATED"

	second, err := store.DisplayAliases(ctx)
	if err != nil || len(second) != 2 {
		t.Fatalf("second DisplayAliases = %+v, err=%v", second, err)
	}
	for _, a := range second {
		if a.Alias == "MUTATED" || a.Identity == "MUTATED" {
			t.Fatalf("caller mutation corrupted cached DisplayAliases: %+v", second)
		}
	}
}

func TestPeriodSummaryMachinesAndActivitySubsecondMidnightBoundaries(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	ist := time.FixedZone("IST", 5*3600+30*60)

	for _, tc := range []struct {
		name string
		loc  *time.Location
	}{
		{name: "UTC", loc: time.UTC},
		{name: "America/New_York", loc: ny},
		{name: "Asia/Kolkata", loc: ist},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, err := OpenWithLocation(t.TempDir()+"/tokemon.db", catalog.Empty(), tc.loc)
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			ctx := context.Background()

			// 2026-11-24 is a Tuesday, so weekStart is Sunday 2026-11-22.
			day := time.Date(2026, 11, 24, 0, 0, 0, 0, tc.loc)
			tomorrow := day.AddDate(0, 0, 1)
			weekStart := day.AddDate(0, 0, -int(day.Weekday()))

			events := []usage.Event{
				{
					SchemaVersion: usage.SchemaVersion, EventID: "today-subsec",
					Timestamp: day.Add(500 * time.Millisecond),
					MachineID: "m-sub", Provider: "openai", Model: "gpt-5", Tool: "codex",
					TotalTokens: usage.Int64(1000), TokenAccuracy: usage.AccuracyReported,
					Source: usage.Source{Adapter: "codex", AdapterVersion: "1"},
				},
				{
					SchemaVersion: usage.SchemaVersion, EventID: "today-end-minus-1ms",
					Timestamp: tomorrow.Add(-time.Millisecond),
					MachineID: "m-sub", Provider: "openai", Model: "gpt-5", Tool: "codex",
					TotalTokens: usage.Int64(200), TokenAccuracy: usage.AccuracyReported,
					Source: usage.Source{Adapter: "codex", AdapterVersion: "1"},
				},
				{
					SchemaVersion: usage.SchemaVersion, EventID: "tomorrow-subsec",
					Timestamp: tomorrow.Add(500 * time.Millisecond),
					MachineID: "m-sub", Provider: "openai", Model: "gpt-5", Tool: "codex",
					TotalTokens: usage.Int64(2500), TokenAccuracy: usage.AccuracyReported,
					Source: usage.Source{Adapter: "codex", AdapterVersion: "1"},
				},
				{
					SchemaVersion: usage.SchemaVersion, EventID: "week-start-subsec",
					Timestamp: weekStart.Add(500 * time.Millisecond),
					MachineID: "m-sub", Provider: "openai", Model: "gpt-5", Tool: "codex",
					TotalTokens: usage.Int64(700), TokenAccuracy: usage.AccuracyReported,
					Source: usage.Source{Adapter: "codex", AdapterVersion: "1"},
				},
				{
					SchemaVersion: usage.SchemaVersion, EventID: "before-week-subsec",
					Timestamp: weekStart.Add(-500 * time.Millisecond),
					MachineID: "m-sub", Provider: "openai", Model: "gpt-5", Tool: "codex",
					TotalTokens: usage.Int64(900), TokenAccuracy: usage.AccuracyReported,
					Source: usage.Source{Adapter: "codex", AdapterVersion: "1"},
				},
				{
					SchemaVersion: usage.SchemaVersion, EventID: "today-non-z-offset",
					Timestamp: day.Add(250 * time.Millisecond),
					MachineID: "m-sub", Provider: "openai", Model: "gpt-5", Tool: "codex",
					TotalTokens: usage.Int64(300), TokenAccuracy: usage.AccuracyReported,
					Source: usage.Source{Adapter: "codex", AdapterVersion: "1"},
				},
			}
			if _, err := store.Ingest(ctx, events); err != nil {
				t.Fatal(err)
			}
			// Rewrite today-non-z-offset to a non-Z RFC3339 offset representation of the exact same instant.
			nonZ := day.Add(250 * time.Millisecond).In(time.FixedZone("OFF", 2*3600)).Format(time.RFC3339Nano)
			if _, err := store.db.ExecContext(ctx, `UPDATE usage_events SET timestamp = ? WHERE event_id = 'today-non-z-offset'`, nonZ); err != nil {
				t.Fatal(err)
			}

			wantToday := int64(1000 + 200 + 300) // 1500
			wantWeek := wantToday + 700          // 2200
			wantLifetime := wantWeek + 2500 + 900

			todaySummary, err := store.PeriodSummary(ctx, day, tomorrow)
			if err != nil {
				t.Fatal(err)
			}
			if todaySummary.Tokens != wantToday || todaySummary.Events != 3 {
				t.Fatalf("PeriodSummary(today) = %+v, want tokens=%d events=3", todaySummary, wantToday)
			}

			weekSummary, err := store.PeriodSummary(ctx, weekStart, tomorrow)
			if err != nil {
				t.Fatal(err)
			}
			if weekSummary.Tokens != wantWeek || weekSummary.Events != 4 {
				t.Fatalf("PeriodSummary(week) = %+v, want tokens=%d events=4", weekSummary, wantWeek)
			}

			machines, err := store.MachinesAt(ctx, day.Add(12*time.Hour))
			if err != nil {
				t.Fatal(err)
			}
			if len(machines) != 1 || machines[0].TodayTokens != wantToday || machines[0].WeekTokens != wantWeek || machines[0].LifetimeTokens != wantLifetime {
				t.Fatalf("MachinesAt = %+v, want today=%d week=%d lifetime=%d", machines, wantToday, wantWeek, wantLifetime)
			}

			daily, err := store.DailyUsage(ctx, weekStart, tomorrow)
			if err != nil {
				t.Fatal(err)
			}
			byDay := make(map[string]int64, len(daily))
			for _, d := range daily {
				byDay[d.Date] = d.Tokens
			}
			if byDay[day.Format("2006-01-02")] != wantToday || byDay[weekStart.Format("2006-01-02")] != 700 || len(byDay) != 2 {
				t.Fatalf("DailyUsage = %+v, want %s=%d %s=700", daily, day.Format("2006-01-02"), wantToday, weekStart.Format("2006-01-02"))
			}

			// Also verify Activity's 53-week start boundary at subsecond precision:
			// currentWeekStart.AddDate(0, 0, -7*(activityWeeks-1)) + 500ms must be included,
			// while -500ms before that boundary must be excluded, and tomorrow + 500ms excluded.
			activityStart := weekStart.AddDate(0, 0, -7*(activityWeeks-1))
			if _, err := store.Ingest(ctx, []usage.Event{
				{
					SchemaVersion: usage.SchemaVersion, EventID: "activity-start-subsec",
					Timestamp: activityStart.Add(500 * time.Millisecond),
					MachineID: "m-act", Provider: "openai", Model: "gpt-5", Tool: "codex",
					TotalTokens: usage.Int64(4321), TokenAccuracy: usage.AccuracyReported,
					Source: usage.Source{Adapter: "codex", AdapterVersion: "1"},
				},
				{
					SchemaVersion: usage.SchemaVersion, EventID: "activity-before-start-subsec",
					Timestamp: activityStart.Add(-500 * time.Millisecond),
					MachineID: "m-act", Provider: "openai", Model: "gpt-5", Tool: "codex",
					TotalTokens: usage.Int64(8888), TokenAccuracy: usage.AccuracyReported,
					Source: usage.Source{Adapter: "codex", AdapterVersion: "1"},
				},
			}); err != nil {
				t.Fatal(err)
			}

			activity, err := store.Activity(ctx, day.Add(12*time.Hour))
			if err != nil {
				t.Fatal(err)
			}
			// Activity covers activityStart through the end of the current week:
			// includes activityStart+500ms (4321), before-week (900), weekStart (700), day (1500), and tomorrow (2500),
			// while excluding activityStart-500ms (8888).
			wantActivityTotal := wantWeek + 900 + 2500 + 4321
			if activity.TotalTokens != wantActivityTotal || activity.ActiveDays != 5 {
				t.Fatalf("Activity = %+v, want total=%d active_days=5 (start=%s)", activity, wantActivityTotal, activity.StartDate)
			}

			// Must agree with Analytics for `today` and `week`.
			analyticsToday, err := store.Analytics(ctx, AnalyticsQuery{
				From:      day.Format("2006-01-02"),
				To:        day.Format("2006-01-02"),
				Dimension: "models",
			})
			if err != nil {
				t.Fatal(err)
			}
			if analyticsToday.Summary.Tokens != todaySummary.Tokens {
				t.Fatalf("Analytics(today) tokens=%d != PeriodSummary(today) tokens=%d", analyticsToday.Summary.Tokens, todaySummary.Tokens)
			}
		})
	}
}

func TestPurgeBeforeSubsecondMidnightAndNonZOffsets(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "purge.db"), catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	for _, invalid := range []string{"", "2026-11-4", "2026-11-24T00:00:00Z", "2026-11-24 ", "not-a-date"} {
		if deleted, err := store.PurgeBefore(ctx, invalid); err == nil || deleted != 0 {
			t.Fatalf("PurgeBefore(%q) = (%d, %v), want error", invalid, deleted, err)
		}
	}

	seed := []usage.Event{
		{
			SchemaVersion: usage.SchemaVersion,
			EventID:       "before-midnight",
			Timestamp:     time.Date(2026, 11, 23, 23, 59, 59, 999_000_000, time.UTC),
			MachineID:     "m-purge", Provider: "openai", Model: "gpt-5", Tool: "codex",
			TotalTokens: usage.Int64(100), TokenAccuracy: usage.AccuracyReported,
			Source: usage.Source{Adapter: "codex", AdapterVersion: "1"},
		},
		{
			SchemaVersion: usage.SchemaVersion,
			EventID:       "on-day-subsec",
			Timestamp:     time.Date(2026, 11, 24, 0, 0, 0, 500_000_000, time.UTC),
			MachineID:     "m-purge", Provider: "openai", Model: "gpt-5", Tool: "codex",
			TotalTokens: usage.Int64(200), TokenAccuracy: usage.AccuracyReported,
			Source: usage.Source{Adapter: "codex", AdapterVersion: "1"},
		},
		{
			SchemaVersion: usage.SchemaVersion,
			EventID:       "on-day-exact",
			Timestamp:     time.Date(2026, 11, 24, 0, 0, 0, 0, time.UTC),
			MachineID:     "m-purge", Provider: "openai", Model: "gpt-5", Tool: "codex",
			TotalTokens: usage.Int64(300), TokenAccuracy: usage.AccuracyReported,
			Source: usage.Source{Adapter: "codex", AdapterVersion: "1"},
		},
		{
			SchemaVersion: usage.SchemaVersion,
			EventID:       "nonz-before",
			Timestamp:     time.Date(2026, 11, 23, 22, 30, 0, 0, time.UTC),
			MachineID:     "m-purge", Provider: "openai", Model: "gpt-5", Tool: "codex",
			TotalTokens: usage.Int64(400), TokenAccuracy: usage.AccuracyReported,
			Source: usage.Source{Adapter: "codex", AdapterVersion: "1"},
		},
		{
			SchemaVersion: usage.SchemaVersion,
			EventID:       "nonz-after",
			Timestamp:     time.Date(2026, 11, 24, 1, 30, 0, 0, time.UTC),
			MachineID:     "m-purge", Provider: "openai", Model: "gpt-5", Tool: "codex",
			TotalTokens: usage.Int64(500), TokenAccuracy: usage.AccuracyReported,
			Source: usage.Source{Adapter: "codex", AdapterVersion: "1"},
		},
		{
			SchemaVersion: usage.SchemaVersion,
			EventID:       "nonz-exact",
			Timestamp:     time.Date(2026, 11, 24, 0, 0, 0, 0, time.UTC),
			MachineID:     "m-purge", Provider: "openai", Model: "gpt-5", Tool: "codex",
			TotalTokens: usage.Int64(600), TokenAccuracy: usage.AccuracyReported,
			Source: usage.Source{Adapter: "codex", AdapterVersion: "1"},
		},
		{
			SchemaVersion: usage.SchemaVersion,
			EventID:       "nonz-subsec-before",
			Timestamp:     time.Date(2026, 11, 23, 23, 59, 59, 999_000_000, time.UTC),
			MachineID:     "m-purge", Provider: "openai", Model: "gpt-5", Tool: "codex",
			TotalTokens: usage.Int64(700), TokenAccuracy: usage.AccuracyReported,
			Source: usage.Source{Adapter: "codex", AdapterVersion: "1"},
		},
		{
			SchemaVersion: usage.SchemaVersion,
			EventID:       "nonz-subsec-after",
			Timestamp:     time.Date(2026, 11, 24, 0, 0, 0, 1_000_000, time.UTC),
			MachineID:     "m-purge", Provider: "openai", Model: "gpt-5", Tool: "codex",
			TotalTokens: usage.Int64(800), TokenAccuracy: usage.AccuracyReported,
			Source: usage.Source{Adapter: "codex", AdapterVersion: "1"},
		},
	}
	if _, err := store.Ingest(ctx, seed); err != nil {
		t.Fatal(err)
	}

	// Rewrite legacy non-Z offset rows directly in SQLite.
	nonZRows := map[string]string{
		"nonz-before":        "2026-11-24T00:30:00+02:00",
		"nonz-after":         "2026-11-23T23:30:00-02:00",
		"nonz-exact":         "2026-11-24T02:00:00+02:00",
		"nonz-subsec-before": "2026-11-24T01:59:59.999+02:00",
		"nonz-subsec-after":  "2026-11-24T02:00:00.001+02:00",
	}
	for id, rawTS := range nonZRows {
		if _, err := store.db.ExecContext(ctx, `UPDATE usage_events SET timestamp = ? WHERE event_id = ?`, rawTS, id); err != nil {
			t.Fatalf("update %s: %v", id, err)
		}
	}

	deleted, err := store.PurgeBefore(ctx, "2026-11-24")
	if err != nil {
		t.Fatal(err)
	}
	if deleted != 3 {
		t.Fatalf("PurgeBefore('2026-11-24') deleted = %d, want 3 (before-midnight, nonz-before, nonz-subsec-before)", deleted)
	}

	rows, err := store.readHandle().QueryContext(ctx, `SELECT event_id FROM usage_events ORDER BY event_id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var remaining []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		remaining = append(remaining, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}

	wantRemaining := []string{"nonz-after", "nonz-exact", "nonz-subsec-after", "on-day-exact", "on-day-subsec"}
	if strings.Join(remaining, ",") != strings.Join(wantRemaining, ",") {
		t.Fatalf("remaining event IDs = %v, want %v", remaining, wantRemaining)
	}
}

func TestIngestAntigravityBackfillRefreshesAndReplacesLegacyUUID(t *testing.T) {
	ctx := context.Background()
	store, err := Open(filepath.Join(t.TempDir(), "tokemon.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	tsModern := time.Date(2026, 11, 24, 14, 0, 0, 123456000, time.UTC)
	tsLegacy := time.Date(2026, 6, 16, 3, 32, 45, 497045000, time.UTC)
	modernID := usage.DeterministicID("mac", "antigravity", "id-modern", 0, tsModern.Format(time.RFC3339Nano), "sha256:modern")
	legacyOldID := usage.DeterministicID("mac", "antigravity", "id-legacy", 0, tsLegacy.Format(time.RFC3339Nano), "13ba20ec-b4b2-4c9a-9631-f3db17b86315")
	legacyNewID := usage.DeterministicID("mac", "antigravity", "id-legacy", 0, tsLegacy.Format(time.RFC3339Nano), "sha256:legacy")

	// Seed pre-0.3.0 events: one sha256 session (missing cache_read_tokens)
	// and one legacy raw-UUID session (missing cache_read_tokens + ceiling output).
	if _, err := store.Ingest(ctx, []usage.Event{
		{
			SchemaVersion: usage.SchemaVersion,
			EventID:       modernID,
			Timestamp:     tsModern,
			MachineID:     "mac",
			SessionID:     "sha256:modern",
			Provider:      "google",
			Model:         "gemini-4-hydrogen-tiered-high",
			Tool:          "antigravity",
			InputTokens:   usage.Int64(3487),
			OutputTokens:  usage.Int64(332),
			TotalTokens:   usage.Int64(3819),
			Currency:      "USD",
			TokenAccuracy: usage.AccuracyReported,
			Source:        usage.Source{Adapter: "antigravity", AdapterVersion: "0.2.0"},
		},
		{
			SchemaVersion: usage.SchemaVersion,
			EventID:       legacyOldID,
			Timestamp:     tsLegacy,
			MachineID:     "mac",
			SessionID:     "13ba20ec-b4b2-4c9a-9631-f3db17b86315",
			Provider:      "google",
			Model:         "gemini-3-flash-agent",
			Tool:          "antigravity",
			InputTokens:   usage.Int64(9405),
			OutputTokens:  usage.Int64(1132),
			TotalTokens:   usage.Int64(10537),
			Currency:      "USD",
			TokenAccuracy: usage.AccuracyReported,
			Source:        usage.Source{Adapter: "antigravity", AdapterVersion: "0.2.0"},
		},
	}); err != nil {
		t.Fatal(err)
	}

	// Re-ingest v0.3.0 events with cache_read_tokens and reasoning_tokens.
	res, err := store.Ingest(ctx, []usage.Event{
		{
			SchemaVersion:   usage.SchemaVersion,
			EventID:         modernID,
			Timestamp:       tsModern,
			MachineID:       "mac",
			SessionID:       "sha256:modern",
			Provider:        "google",
			Model:           "gemini-4-hydrogen-tiered-high",
			Tool:            "antigravity",
			InputTokens:     usage.Int64(3487),
			OutputTokens:    usage.Int64(332),
			CacheReadTokens: usage.Int64(346516),
			ReasoningTokens: usage.Int64(289),
			TotalTokens:     usage.Int64(350335),
			Currency:        "USD",
			TokenAccuracy:   usage.AccuracyReported,
			Source:          usage.Source{Adapter: "antigravity", AdapterVersion: "0.3.0"},
		},
		{
			SchemaVersion:   usage.SchemaVersion,
			EventID:         legacyNewID,
			Timestamp:       tsLegacy,
			MachineID:       "mac",
			SessionID:       "sha256:legacy",
			Provider:        "google",
			Model:           "gemini-3-flash-agent",
			Tool:            "antigravity",
			InputTokens:     usage.Int64(9405),
			OutputTokens:    usage.Int64(605),
			CacheReadTokens: usage.Int64(4048),
			ReasoningTokens: usage.Int64(503),
			TotalTokens:     usage.Int64(14058),
			Currency:        "USD",
			TokenAccuracy:   usage.AccuracyReported,
			Source:          usage.Source{Adapter: "antigravity", AdapterVersion: "0.3.0"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Accepted != 1 || res.Duplicates != 1 {
		t.Fatalf("backfill ingest result = %+v, want Accepted=1 Duplicates=1", res)
	}

	var count int
	if err := store.readHandle().QueryRowContext(ctx, `SELECT COUNT(*) FROM usage_events`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 2 {
		t.Fatalf("usage_events count = %d, want 2 (no double-counting)", count)
	}
	wantTotal := int64(350335 + 14058)
	if res.CurrentTotal != wantTotal {
		t.Fatalf("CurrentTotal = %d, want %d", res.CurrentTotal, wantTotal)
	}
	overview, err := store.Overview(ctx)
	if err != nil {
		t.Fatal(err)
	}
	wantCached := int64(346516 + 4048)
	if overview.Cache.CachedTokens != wantCached {
		t.Fatalf("Cache.CachedTokens = %d, want %d", overview.Cache.CachedTokens, wantCached)
	}
}

func TestCodexResidualTopUpKeepsThreadTotalsWhole(t *testing.T) {
	store, err := Open(t.TempDir()+"/tokemon.db", catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()

	aggregate := usage.Event{
		SchemaVersion: usage.SchemaVersion, EventID: "thread-snapshot", Timestamp: time.Now().UTC(),
		MachineID: "m1", SessionID: "thread-1", Provider: "openai", Model: "gpt-5", Tool: "codex",
		TotalTokens: usage.Int64(1000), TokenAccuracy: usage.AccuracyReported,
		Source: usage.Source{Adapter: "codex", AdapterVersion: "0.7.0"},
	}
	detailed := func(id string, total int64) usage.Event {
		return usage.Event{
			SchemaVersion: usage.SchemaVersion, EventID: id, Timestamp: time.Now().UTC(),
			MachineID: "m1", SessionID: "thread-1", Provider: "openai", Model: "gpt-5", Tool: "codex",
			InputTokens: usage.Int64(total / 2), OutputTokens: usage.Int64(total / 4),
			CacheReadTokens: usage.Int64(total / 8), CacheWriteTokens: usage.Int64(total / 8),
			ReasoningTokens: usage.Int64(0), TotalTokens: usage.Int64(total),
			TokenAccuracy: usage.AccuracyReported,
			Source:        usage.Source{Adapter: "codex", AdapterVersion: "0.7.0"},
		}
	}
	rowTotals := func() (aggregateTotal int64, rows int) {
		events, err := store.Events(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, event := range events {
			rows++
			if event.EventID == "thread-snapshot" && event.TotalTokens != nil {
				aggregateTotal = *event.TotalTokens
			}
		}
		return aggregateTotal, rows
	}

	if _, err := store.Ingest(ctx, []usage.Event{aggregate}); err != nil {
		t.Fatal(err)
	}
	if total, rows := rowTotals(); total != 1000 || rows != 1 {
		t.Fatalf("aggregate-only = total %d rows %d, want 1000/1", total, rows)
	}

	if result, err := store.Ingest(ctx, []usage.Event{detailed("det-1", 600)}); err != nil || result.CurrentTotal != 1000 {
		t.Fatalf("first detailed ingest = %+v, err %v", result, err)
	}
	if total, rows := rowTotals(); total != 400 || rows != 2 {
		t.Fatalf("after 600 detailed = aggregate %d rows %d, want 400/2", total, rows)
	}

	if result, err := store.Ingest(ctx, []usage.Event{aggregate}); err != nil || result.CurrentTotal != 1000 {
		t.Fatalf("snapshot refresh = %+v, err %v", result, err)
	}
	if total, rows := rowTotals(); total != 400 || rows != 2 {
		t.Fatalf("snapshot refresh double-counted = aggregate %d rows %d", total, rows)
	}

	if result, err := store.Ingest(ctx, []usage.Event{detailed("det-2", 300)}); err != nil || result.CurrentTotal != 1000 {
		t.Fatalf("second detailed ingest = %+v, err %v", result, err)
	}
	if total, rows := rowTotals(); total != 100 || rows != 3 {
		t.Fatalf("after 900 detailed = aggregate %d rows %d, want 100/3", total, rows)
	}

	if result, err := store.Ingest(ctx, []usage.Event{detailed("det-3", 100)}); err != nil || result.CurrentTotal != 1000 {
		t.Fatalf("third detailed ingest = %+v, err %v", result, err)
	}
	if total, rows := rowTotals(); total != 0 || rows != 3 {
		t.Fatalf("fully covered thread = aggregate %d rows %d, want 0/3", total, rows)
	}

	var sourceTotal int64
	if err := store.readHandle().QueryRowContext(ctx, `SELECT source_total FROM codex_thread_totals WHERE machine_id='m1' AND session_id='thread-1'`).Scan(&sourceTotal); err != nil || sourceTotal != 1000 {
		t.Fatalf("thread total = %d, err %v, want 1000", sourceTotal, err)
	}
}

func TestSchemaV10FreshAndMigrateFromV9(t *testing.T) {
	t.Run("fresh-db", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "tokemon.db")
		store, err := Open(path, catalog.Empty())
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()

		ctx := context.Background()
		ver, err := schemaVersion(ctx, store.db)
		if err != nil || ver != databaseSchemaVersion {
			t.Fatalf("schemaVersion = %d (err=%v), want %d", ver, err, databaseSchemaVersion)
		}
		for _, tc := range []struct {
			table string
			col   string
		}{
			{"usage_events", "user_turns"},
			{"usage_events", "tool_calls"},
			{"subscriptions", "weekly_budget_usd"},
			{"subscriptions", "weekly_budget_tokens"},
		} {
			ok, err := hasColumn(ctx, store.db, tc.table, tc.col)
			if err != nil || !ok {
				t.Fatalf("hasColumn(%s, %s) = %v, err=%v", tc.table, tc.col, ok, err)
			}
		}
		if _, err := store.db.ExecContext(ctx, `INSERT INTO subscriptions (id, label, provider, start_date, updated_at, weekly_budget_usd) VALUES ('neg-usd', 'Bad', 'zai', '2026-12-01', '2026-12-01T00:00:00Z', -1)`); err == nil {
			t.Fatal("expected CHECK constraint failure for negative weekly_budget_usd")
		}
		if _, err := store.db.ExecContext(ctx, `INSERT INTO subscriptions (id, label, provider, start_date, updated_at, weekly_budget_tokens) VALUES ('neg-tok', 'Bad', 'zai', '2026-12-01', '2026-12-01T00:00:00Z', -1)`); err == nil {
			t.Fatal("expected CHECK constraint failure for negative weekly_budget_tokens")
		}
		if _, err := store.db.ExecContext(ctx, `INSERT INTO subscriptions (id, label, provider, start_date, updated_at, five_hour_budget_usd) VALUES ('neg-5h', 'Bad', 'zai', '2026-12-01', '2026-12-01T00:00:00Z', -1)`); err == nil {
			t.Fatal("expected CHECK constraint failure for negative five_hour_budget_usd")
		}
		if _, err := store.db.ExecContext(ctx, `INSERT INTO subscriptions (id, label, provider, start_date, updated_at, monthly_budget_usd) VALUES ('neg-mo', 'Bad', 'zai', '2026-12-01', '2026-12-01T00:00:00Z', -1)`); err == nil {
			t.Fatal("expected CHECK constraint failure for negative monthly_budget_usd")
		}
		if _, err := store.db.ExecContext(ctx, `INSERT INTO subscriptions (id, label, provider, start_date, updated_at, weekly_window) VALUES ('bad-win', 'Bad', 'zai', '2026-12-01', '2026-12-01T00:00:00Z', 'biweekly')`); err == nil {
			t.Fatal("expected CHECK constraint failure for invalid weekly_window")
		}
	})

	t.Run("migrate-from-v9", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "tokemon.db")
		raw, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		_, err = raw.Exec(`
CREATE TABLE machines (
  id TEXT PRIMARY KEY,
  name TEXT NOT NULL,
  operating_system TEXT NOT NULL DEFAULT '',
  architecture TEXT NOT NULL DEFAULT '',
  agent_version TEXT NOT NULL DEFAULT '',
  detected_adapters TEXT NOT NULL DEFAULT '',
  source_count INTEGER NOT NULL DEFAULT 0,
  source_error_count INTEGER NOT NULL DEFAULT 0,
  first_seen_at TEXT NOT NULL,
  last_seen_at TEXT NOT NULL
);
CREATE TABLE usage_events (
  event_id TEXT PRIMARY KEY,
  timestamp TEXT NOT NULL,
  machine_id TEXT NOT NULL,
  project TEXT NOT NULL DEFAULT '',
  account_key TEXT NOT NULL DEFAULT '',
  provider TEXT NOT NULL,
  raw_model TEXT NOT NULL,
  canonical_model TEXT NOT NULL DEFAULT '',
  tool TEXT NOT NULL,
  input_tokens INTEGER,
  output_tokens INTEGER,
  cache_read_tokens INTEGER,
  cache_write_tokens INTEGER,
  reasoning_tokens INTEGER,
  total_tokens INTEGER,
  cost REAL,
  cost_estimated INTEGER NOT NULL DEFAULT 0,
  currency TEXT NOT NULL DEFAULT 'USD',
  session_id TEXT,
  duration_ms INTEGER,
  token_accuracy TEXT NOT NULL,
  adapter TEXT NOT NULL,
  adapter_version TEXT NOT NULL
);
CREATE TABLE subscriptions (
  id TEXT PRIMARY KEY,
  label TEXT NOT NULL,
  provider TEXT NOT NULL COLLATE NOCASE,
  tool TEXT NOT NULL DEFAULT '' COLLATE NOCASE,
  machine_id TEXT NOT NULL DEFAULT '',
  account_label TEXT NOT NULL DEFAULT '',
  billing_mode TEXT NOT NULL DEFAULT 'subscription' CHECK (billing_mode IN ('subscription', 'trial', 'api', 'free', 'local')),
  monthly_usd REAL NOT NULL DEFAULT 0 CHECK (monthly_usd >= 0),
  billing_day INTEGER NOT NULL DEFAULT 1 CHECK (billing_day >= 1 AND billing_day <= 31),
  start_date TEXT NOT NULL,
  end_date TEXT NOT NULL DEFAULT '',
  notes TEXT NOT NULL DEFAULT '',
  updated_at TEXT NOT NULL
);
INSERT INTO usage_events (
  event_id, timestamp, machine_id, project, provider, raw_model, canonical_model,
  tool, total_tokens, currency, token_accuracy, adapter, adapter_version
) VALUES (
  'v9-ev-1', '2026-11-20T12:00:00Z', 'mac', 'proj', 'zai', 'glm-5', 'glm-5',
  'opencode', 500, 'USD', 'reported', 'opencode', '1.0'
);
INSERT INTO subscriptions (
  id, label, provider, billing_mode, monthly_usd, billing_day, start_date, updated_at
) VALUES (
  'v9-sub-1', 'Z.ai Pro', 'zai', 'subscription', 30, 1, '2026-11-01', '2026-11-20T12:00:00Z'
);
PRAGMA user_version = 9;
`)
		if err != nil {
			raw.Close()
			t.Fatal(err)
		}
		if err := raw.Close(); err != nil {
			t.Fatal(err)
		}

		store, err := Open(path, catalog.Empty())
		if err != nil {
			t.Fatalf("Open v9 DB failed: %v", err)
		}
		defer store.Close()

		ctx := context.Background()
		ver, err := schemaVersion(ctx, store.db)
		if err != nil || ver != databaseSchemaVersion {
			t.Fatalf("schemaVersion = %d (err=%v), want %d", ver, err, databaseSchemaVersion)
		}
		for _, tc := range []struct {
			table string
			col   string
		}{
			{"usage_events", "user_turns"},
			{"usage_events", "tool_calls"},
			{"subscriptions", "weekly_budget_usd"},
			{"subscriptions", "weekly_budget_tokens"},
		} {
			ok, err := hasColumn(ctx, store.db, tc.table, tc.col)
			if err != nil || !ok {
				t.Fatalf("hasColumn(%s, %s) = %v, err=%v", tc.table, tc.col, ok, err)
			}
		}

		events, err := store.Events(ctx)
		if err != nil || len(events) != 1 {
			t.Fatalf("Events = %+v, err=%v", events, err)
		}
		if events[0].EventID != "v9-ev-1" || events[0].Metadata != nil {
			t.Fatalf("unexpected migrated v9 event: %+v", events[0])
		}
		subs, err := store.ListSubscriptions(ctx)
		if err != nil || len(subs) != 1 {
			t.Fatalf("ListSubscriptions = %+v, err=%v", subs, err)
		}
		if subs[0].ID != "v9-sub-1" || subs[0].WeeklyBudgetUSD != 0 || subs[0].WeeklyBudgetTokens != 0 {
			t.Fatalf("unexpected migrated v9 sub: %+v", subs[0])
		}
	})

	t.Run("migrate-from-v8-runs-v9-then-v10", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "tokemon.db")
		raw, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		_, err = raw.Exec(`
CREATE TABLE subscriptions (
  id TEXT PRIMARY KEY,
  label TEXT NOT NULL,
  provider TEXT NOT NULL COLLATE NOCASE,
  tool TEXT NOT NULL DEFAULT '' COLLATE NOCASE,
  machine_id TEXT NOT NULL DEFAULT '',
  account_label TEXT NOT NULL DEFAULT '',
  billing_mode TEXT NOT NULL DEFAULT 'subscription' CHECK (billing_mode IN ('subscription', 'api', 'free')),
  monthly_usd REAL NOT NULL DEFAULT 0 CHECK (monthly_usd >= 0),
  billing_day INTEGER NOT NULL DEFAULT 1 CHECK (billing_day >= 1 AND billing_day <= 31),
  start_date TEXT NOT NULL,
  end_date TEXT NOT NULL DEFAULT '',
  notes TEXT NOT NULL DEFAULT '',
  updated_at TEXT NOT NULL
);
INSERT INTO subscriptions (id, label, provider, billing_mode, monthly_usd, billing_day, start_date, updated_at)
VALUES ('v8-sub-1', 'Claude Pro', 'anthropic', 'subscription', 20, 1, '2026-10-01', '2026-10-01T00:00:00Z');
PRAGMA user_version = 8;
`)
		if err != nil {
			raw.Close()
			t.Fatal(err)
		}
		if err := raw.Close(); err != nil {
			t.Fatal(err)
		}

		store, err := Open(path, catalog.Empty())
		if err != nil {
			t.Fatalf("Open v8 DB failed: %v", err)
		}
		defer store.Close()

		ctx := context.Background()
		for _, col := range []string{"weekly_budget_usd", "weekly_budget_tokens"} {
			ok, err := hasColumn(ctx, store.db, "subscriptions", col)
			if err != nil || !ok {
				t.Fatalf("hasColumn(subscriptions, %s) = %v, err=%v", col, ok, err)
			}
		}
		subs, err := store.ListSubscriptions(ctx)
		if err != nil || len(subs) != 1 || subs[0].ID != "v8-sub-1" {
			t.Fatalf("ListSubscriptions = %+v, err=%v", subs, err)
		}
	})

	t.Run("migrate-from-v10-pre-dollar-windows", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "tokemon.db")
		raw, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		_, err = raw.Exec(`
CREATE TABLE subscriptions (
  id TEXT PRIMARY KEY,
  label TEXT NOT NULL,
  provider TEXT NOT NULL COLLATE NOCASE,
  tool TEXT NOT NULL DEFAULT '' COLLATE NOCASE,
  machine_id TEXT NOT NULL DEFAULT '',
  account_label TEXT NOT NULL DEFAULT '',
  billing_mode TEXT NOT NULL DEFAULT 'subscription' CHECK (billing_mode IN ('subscription', 'trial', 'api', 'free', 'local')),
  monthly_usd REAL NOT NULL DEFAULT 0 CHECK (monthly_usd >= 0),
  weekly_budget_usd REAL NOT NULL DEFAULT 0 CHECK (weekly_budget_usd >= 0),
  weekly_budget_tokens INTEGER NOT NULL DEFAULT 0 CHECK (weekly_budget_tokens >= 0),
  billing_day INTEGER NOT NULL DEFAULT 1 CHECK (billing_day >= 1 AND billing_day <= 31),
  start_date TEXT NOT NULL,
  end_date TEXT NOT NULL DEFAULT '',
  notes TEXT NOT NULL DEFAULT '',
  updated_at TEXT NOT NULL
);
INSERT INTO subscriptions (
  id, label, provider, billing_mode, monthly_usd, weekly_budget_usd, weekly_budget_tokens, billing_day, start_date, updated_at
) VALUES (
  'v10-old-sub', 'OpenCode Go', 'opencode', 'subscription', 10, 5, 0, 15, '2026-12-01', '2026-12-01T00:00:00Z'
);
`)
		if err != nil {
			raw.Close()
			t.Fatal(err)
		}
		if err := raw.Close(); err != nil {
			t.Fatal(err)
		}

		store, err := Open(path, catalog.Empty())
		if err != nil {
			t.Fatalf("Open pre-dollar-window DB failed: %v", err)
		}
		defer store.Close()

		ctx := context.Background()
		for _, col := range []string{"five_hour_budget_usd", "weekly_window", "monthly_budget_usd"} {
			ok, err := hasColumn(ctx, store.db, "subscriptions", col)
			if err != nil || !ok {
				t.Fatalf("hasColumn(subscriptions, %s) = %v, err=%v", col, ok, err)
			}
		}
		subs, err := store.ListSubscriptions(ctx)
		if err != nil || len(subs) != 1 {
			t.Fatalf("ListSubscriptions = %+v, err=%v", subs, err)
		}
		if subs[0].ID != "v10-old-sub" || subs[0].WeeklyBudgetUSD != 5 || subs[0].FiveHourBudgetUSD != 0 || subs[0].MonthlyBudgetUSD != 0 || subs[0].WeeklyWindow != WeeklyWindowCalendar {
			t.Fatalf("unexpected migrated row: %+v", subs[0])
		}
		subs[0].FiveHourBudgetUSD = 3
		subs[0].WeeklyWindow = WeeklyWindowRolling
		subs[0].MonthlyBudgetUSD = 15
		if _, err := store.UpsertSubscription(ctx, subs[0]); err != nil {
			t.Fatalf("update migrated sub: %v", err)
		}
		got, err := store.GetSubscription(ctx, "v10-old-sub")
		if err != nil {
			t.Fatal(err)
		}
		if got.FiveHourBudgetUSD != 3 || got.WeeklyWindow != WeeklyWindowRolling || got.MonthlyBudgetUSD != 15 {
			t.Fatalf("persisted migrated sub = %+v", got)
		}
	})
}

func TestIngestAndExportTaskCounters(t *testing.T) {
	t.Run("extractMetadataInt", func(t *testing.T) {
		cases := []struct {
			name string
			meta map[string]any
			want int64
		}{
			{name: "nil-map", meta: nil, want: 0},
			{name: "missing", meta: map[string]any{"other": 5}, want: 0},
			{name: "int", meta: map[string]any{"k": 7}, want: 7},
			{name: "int64", meta: map[string]any{"k": int64(42)}, want: 42},
			{name: "int-clamp", meta: map[string]any{"k": 250000}, want: 100000},
			{name: "int-negative", meta: map[string]any{"k": -3}, want: 0},
			{name: "float64-whole", meta: map[string]any{"k": float64(19)}, want: 19},
			{name: "float64-frac", meta: map[string]any{"k": 19.5}, want: 0},
			{name: "float64-nan", meta: map[string]any{"k": math.NaN()}, want: 0},
			{name: "float64-inf", meta: map[string]any{"k": math.Inf(1)}, want: 0},
			{name: "float64-huge", meta: map[string]any{"k": 1e20}, want: 100000},
			{name: "json-number", meta: map[string]any{"k": json.Number("88")}, want: 88},
			{name: "json-number-clamp", meta: map[string]any{"k": json.Number("999999")}, want: 100000},
			{name: "json-number-frac", meta: map[string]any{"k": json.Number("3.5")}, want: 0},
			{name: "json-number-bad", meta: map[string]any{"k": json.Number("abc")}, want: 0},
			{name: "string", meta: map[string]any{"k": "12"}, want: 0},
		}
		for _, tc := range cases {
			if got := extractMetadataInt(tc.meta, "k", 100000); got != tc.want {
				t.Errorf("%s: got %d, want %d", tc.name, got, tc.want)
			}
		}
	})

	store, err := Open(filepath.Join(t.TempDir(), "tokemon.db"), catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()

	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	events := []usage.Event{
		{
			SchemaVersion: usage.SchemaVersion,
			EventID:       "ev-both",
			Timestamp:     t0,
			MachineID:     "m1",
			Provider:      "anthropic",
			Model:         "claude-sonnet-4-6",
			Tool:          "claude-code",
			TotalTokens:   usage.Int64(100),
			TokenAccuracy: usage.AccuracyReported,
			Source:        usage.Source{Adapter: "claude-code", AdapterVersion: "1.0"},
			Metadata: map[string]any{
				"tokemon_user_turns": 4,
				"tokemon_tool_calls": float64(15),
			},
		},
		{
			SchemaVersion: usage.SchemaVersion,
			EventID:       "ev-turns-only",
			Timestamp:     t0.Add(time.Minute),
			MachineID:     "m1",
			Provider:      "anthropic",
			Model:         "claude-sonnet-4-6",
			Tool:          "claude-code",
			TotalTokens:   usage.Int64(50),
			TokenAccuracy: usage.AccuracyReported,
			Source:        usage.Source{Adapter: "claude-code", AdapterVersion: "1.0"},
			Metadata: map[string]any{
				"tokemon_user_turns": int64(2),
				"tokemon_tool_calls": 0,
			},
		},
		{
			SchemaVersion: usage.SchemaVersion,
			EventID:       "ev-zero",
			Timestamp:     t0.Add(2 * time.Minute),
			MachineID:     "m1",
			Provider:      "anthropic",
			Model:         "claude-sonnet-4-6",
			Tool:          "claude-code",
			TotalTokens:   usage.Int64(25),
			TokenAccuracy: usage.AccuracyReported,
			Source:        usage.Source{Adapter: "claude-code", AdapterVersion: "1.0"},
		},
	}
	res, err := store.Ingest(ctx, events)
	if err != nil || res.Accepted != 3 {
		t.Fatalf("Ingest = %+v, err=%v", res, err)
	}

	exported, err := store.Events(ctx)
	if err != nil || len(exported) != 3 {
		t.Fatalf("Events = %+v, err=%v", exported, err)
	}
	if exported[0].Metadata["tokemon_user_turns"] != int64(4) || exported[0].Metadata["tokemon_tool_calls"] != int64(15) {
		t.Fatalf("ev-both Metadata = %#v", exported[0].Metadata)
	}
	if len(exported[1].Metadata) != 1 || exported[1].Metadata["tokemon_user_turns"] != int64(2) {
		t.Fatalf("ev-turns-only Metadata = %#v", exported[1].Metadata)
	}
	if exported[2].Metadata != nil {
		t.Fatalf("ev-zero Metadata = %#v, want nil", exported[2].Metadata)
	}

	// Re-ingesting ev-both with 0 / lower counts must preserve MAX(existing, incoming).
	res, err = store.Ingest(ctx, []usage.Event{
		{
			SchemaVersion: usage.SchemaVersion,
			EventID:       "ev-both",
			Timestamp:     t0,
			MachineID:     "m1",
			Provider:      "anthropic",
			Model:         "claude-sonnet-4-6",
			Tool:          "claude-code",
			TotalTokens:   usage.Int64(120),
			TokenAccuracy: usage.AccuracyReported,
			Source:        usage.Source{Adapter: "claude-code", AdapterVersion: "1.0"},
			Metadata: map[string]any{
				"tokemon_user_turns": 1,
				"tokemon_tool_calls": 20,
			},
		},
	})
	if err != nil || res.Duplicates != 1 {
		t.Fatalf("refresh Ingest = %+v, err=%v", res, err)
	}
	exported, err = store.Events(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if exported[0].Metadata["tokemon_user_turns"] != int64(4) || exported[0].Metadata["tokemon_tool_calls"] != int64(20) {
		t.Fatalf("after refresh ev-both Metadata = %#v, want turns=4 calls=20", exported[0].Metadata)
	}
}

// TestMigratePromotionsV15ToV16 verifies the v15 -> v16 schema bump that adds
// the promotions table: safe on existing v15 databases, idempotent on reopen,
// and readable through OpenReadOnly on the migrated schema.
func TestMigratePromotionsV15ToV16(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "tokemon.db")
	ctx := context.Background()

	store, err := Open(path, catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpsertPromotion(ctx, Promotion{
		Label: "Transient", Provider: "openai",
		Start: "2026-12-01T00:00:00Z", End: "2026-12-02T00:00:00Z",
		UsageMultiplier: 2,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	// Rewind to a simulated v15 database: no promotions table, user_version 15.
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`DROP TABLE promotions`); err != nil {
		raw.Close()
		t.Fatal(err)
	}
	if _, err := raw.Exec(`PRAGMA user_version = 15`); err != nil {
		raw.Close()
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}

	// The upgrade recreates the table and bumps the version.
	upgraded, err := Open(path, catalog.Empty())
	if err != nil {
		t.Fatalf("Open from v15 failed: %v", err)
	}
	ver, err := schemaVersion(ctx, upgraded.db)
	if err != nil || ver != databaseSchemaVersion {
		t.Fatalf("schemaVersion = %d (err=%v), want %d", ver, err, databaseSchemaVersion)
	}
	if list, err := upgraded.ListPromotions(ctx); err != nil || len(list) != 0 {
		t.Fatalf("ListPromotions after upgrade = %+v, err=%v; want empty without error", list, err)
	}
	saved, err := upgraded.UpsertPromotion(ctx, Promotion{
		Label: "Kept", Provider: "openai",
		Start: "2026-12-05T00:00:00Z", End: "2026-12-07T00:00:00Z",
		UsageMultiplier: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := upgraded.Close(); err != nil {
		t.Fatal(err)
	}

	backups, err := filepath.Glob(filepath.Join(directory, "backups", fmt.Sprintf("tokemon-v15-before-v%d-*.db", databaseSchemaVersion)))
	if err != nil || len(backups) != 1 {
		t.Fatalf("backups = %v, err = %v", backups, err)
	}

	// Re-opening at the current version is idempotent and preserves data.
	reopened, err := Open(path, catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	list, err := reopened.ListPromotions(ctx)
	if err != nil || len(list) != 1 || list[0].ID != saved.ID {
		t.Fatalf("ListPromotions after reopen = %+v, err=%v", list, err)
	}
	if err := reopened.Close(); err != nil {
		t.Fatal(err)
	}

	// Read-only readers work against the already-migrated schema.
	ro, err := OpenReadOnly(path, catalog.Empty(), time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	roList, err := ro.ListPromotions(ctx)
	if err != nil || len(roList) != 1 || roList[0].Label != "Kept" {
		t.Fatalf("read-only ListPromotions = %+v, err=%v", roList, err)
	}
}
