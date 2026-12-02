package database

import (
	"context"
	"encoding/json"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/tokemon/tokemon/internal/catalog"
	"github.com/tokemon/tokemon/internal/usage"
)

func TestInsightsForensicsCacheSurvivalAndReportCRUD(t *testing.T) {
	ctx := context.Background()
	cat, err := catalog.Load(filepath.Join("..", "..", "catalog", "models.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	store, err := Open(filepath.Join(t.TempDir(), "forensics.db"), cat)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	now := time.Date(2026, 11, 27, 15, 0, 0, 0, time.UTC)
	// Build a Google session showing a fast cached hit (<30s), a cold miss after 6m, and a model switch,
	// plus an Anthropic session with cache_write_tokens on a 20m pause.
	events := []usage.Event{
		// Google session: 6 turns (so >=5 turns qualifies for provider series)
		{
			SchemaVersion: usage.SchemaVersion, EventID: "g-1", Timestamp: now.Add(-30 * time.Minute),
			MachineID: "mac", SessionID: "secret-sess-google", Provider: "google", Model: "gemini-4-neon", Tool: "antigravity",
			InputTokens: usage.Int64(50_000), CacheReadTokens: usage.Int64(0), OutputTokens: usage.Int64(4_000), ReasoningTokens: usage.Int64(2_000), TotalTokens: usage.Int64(54_000),
			TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "antigravity", AdapterVersion: "0.3.0"},
		},
		{
			SchemaVersion: usage.SchemaVersion, EventID: "g-2", Timestamp: now.Add(-29*time.Minute - 45*time.Second),
			MachineID: "mac", SessionID: "secret-sess-google", Provider: "google", Model: "gemini-4-neon", Tool: "antigravity",
			InputTokens: usage.Int64(2_000), CacheReadTokens: usage.Int64(52_000), OutputTokens: usage.Int64(3_000), ReasoningTokens: usage.Int64(1_500), TotalTokens: usage.Int64(57_000),
			TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "antigravity", AdapterVersion: "0.3.0"},
		},
		{
			SchemaVersion: usage.SchemaVersion, EventID: "g-3", Timestamp: now.Add(-29*time.Minute - 30*time.Second),
			MachineID: "mac", SessionID: "secret-sess-google", Provider: "google", Model: "gemini-4-neon", Tool: "antigravity",
			InputTokens: usage.Int64(2_000), CacheReadTokens: usage.Int64(55_000), OutputTokens: usage.Int64(3_000), ReasoningTokens: usage.Int64(1_500), TotalTokens: usage.Int64(60_000),
			TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "antigravity", AdapterVersion: "0.3.0"},
		},
		{
			SchemaVersion: usage.SchemaVersion, EventID: "g-4", Timestamp: now.Add(-29*time.Minute - 15*time.Second),
			MachineID: "mac", SessionID: "secret-sess-google", Provider: "google", Model: "gemini-4-neon", Tool: "antigravity",
			InputTokens: usage.Int64(2_000), CacheReadTokens: usage.Int64(58_000), OutputTokens: usage.Int64(3_000), ReasoningTokens: usage.Int64(1_500), TotalTokens: usage.Int64(63_000),
			TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "antigravity", AdapterVersion: "0.3.0"},
		},
		{
			// 6m gap -> cold eviction (cache_read == 0, input == 65K)
			SchemaVersion: usage.SchemaVersion, EventID: "g-5", Timestamp: now.Add(-23 * time.Minute),
			MachineID: "mac", SessionID: "secret-sess-google", Provider: "google", Model: "gemini-4-neon", Tool: "antigravity",
			InputTokens: usage.Int64(65_000), CacheReadTokens: usage.Int64(0), OutputTokens: usage.Int64(4_000), ReasoningTokens: usage.Int64(2_000), TotalTokens: usage.Int64(69_000),
			TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "antigravity", AdapterVersion: "0.3.0"},
		},
		{
			// Mid-session model switch with cold miss
			SchemaVersion: usage.SchemaVersion, EventID: "g-6", Timestamp: now.Add(-22*time.Minute - 50*time.Second),
			MachineID: "mac", SessionID: "secret-sess-google", Provider: "google", Model: "gemini-4-hydrogen", Tool: "antigravity",
			InputTokens: usage.Int64(70_000), CacheReadTokens: usage.Int64(0), OutputTokens: usage.Int64(2_000), ReasoningTokens: usage.Int64(500), TotalTokens: usage.Int64(72_000),
			TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "antigravity", AdapterVersion: "0.3.0"},
		},
	}
	if _, err := store.Ingest(ctx, events); err != nil {
		t.Fatal(err)
	}

	ins, err := store.Insights(ctx, AnalyticsQuery{Period: "7d", Now: now})
	if err != nil {
		t.Fatal(err)
	}
	if ins.Forensics == nil {
		t.Fatal("expected non-nil Forensics")
	}
	f := ins.Forensics
	if f.CacheSurvival.TotalColdMisses != 2 || f.CacheSurvival.ShortGapColdMisses != 1 {
		t.Fatalf("cold misses = total:%d short:%d, want total:2 short:1", f.CacheSurvival.TotalColdMisses, f.CacheSurvival.ShortGapColdMisses)
	}
	if !f.CacheSurvival.HasPenalty || f.CacheSurvival.ColdMissPenaltyUSD <= 0 {
		t.Fatalf("expected positive cold-miss penalty USD, got %+v", f.CacheSurvival)
	}
	if len(f.CacheSurvival.ByProvider) != 1 || f.CacheSurvival.ByProvider[0].Provider != "google" {
		t.Fatalf("cache survival providers = %+v", f.CacheSurvival.ByProvider)
	}
	if len(f.ContextGrowth) < 2 {
		t.Fatalf("expected >=2 context growth depth buckets (1-5 and 6-15), got %+v", f.ContextGrowth)
	}
	if f.ModelSwitches.TotalSwitches != 1 || f.ModelSwitches.SessionsWithSwitches != 1 {
		t.Fatalf("model switches = %+v, want 1 switch in 1 session", f.ModelSwitches)
	}
	if len(f.ProviderEconomics) == 0 || !f.ProviderEconomics[0].HasCost || !f.ProviderEconomics[0].HasReasoning {
		t.Fatalf("provider economics = %+v", f.ProviderEconomics)
	}

	// Privacy: raw session IDs and standalone \bknown\b must never appear in serialized Insights.
	rawJSON, err := json.Marshal(ins)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawJSON), "secret-sess-google") || strings.Contains(string(rawJSON), "session_id") {
		t.Fatalf("insights JSON leaked session identifier: %s", string(rawJSON))
	}
	if regexp.MustCompile(`(?i)\bknown\b`).Match(rawJSON) {
		t.Fatalf("insights JSON contains standalone known word: %s", string(rawJSON))
	}

	// Build baseline report & test SQLite CRUD.
	spec := BuildBaselineForensicReport(ins)
	saved, err := store.SaveInsightReport(ctx, "tokemon-forensics", "deterministic", spec)
	if err != nil {
		t.Fatalf("SaveInsightReport failed: %v", err)
	}
	list, err := store.ListInsightReports(ctx, 10)
	if err != nil || len(list) != 1 || list[0].ID != saved.ID {
		t.Fatalf("ListInsightReports = %+v, err=%v", list, err)
	}
	loaded, err := store.GetInsightReport(ctx, saved.ID)
	if err != nil || loaded.Title != saved.Title || len(loaded.Spec.Sections) == 0 {
		t.Fatalf("GetInsightReport = %+v, err=%v", loaded, err)
	}
	if err := store.DeleteInsightReport(ctx, saved.ID); err != nil {
		t.Fatalf("DeleteInsightReport failed: %v", err)
	}
	if _, err := store.GetInsightReport(ctx, saved.ID); err != ErrReportNotFound {
		t.Fatalf("GetInsightReport after delete = %v, want ErrReportNotFound", err)
	}
}
