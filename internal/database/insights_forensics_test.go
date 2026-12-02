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

func TestInsightsForensicsAccountEconomicsZaiDefaultHiddenAndEightProviders(t *testing.T) {
	ctx := context.Background()
	cat, err := catalog.Load(filepath.Join("..", "..", "catalog", "models.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	store, err := Open(filepath.Join(t.TempDir(), "forensics-acct.db"), cat)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	// Verify provider normalization rules.
	normCases := map[string]string{
		"account:zai-start-plan": "zai",
		"z.ai":                   "zai",
		"zhipu":                  "zai",
		"openai-codex":           "openai",
		"opencode-go":            "opencode-go",
		"anthropic":              "anthropic",
	}
	for raw, want := range normCases {
		if got := normalizeForensicProvider(raw); got != want {
			t.Fatalf("normalizeForensicProvider(%q) = %q, want %q", raw, got, want)
		}
	}

	now := time.Date(2026, 11, 27, 15, 0, 0, 0, time.UTC)
	var events []usage.Event
	addMultiBucketSession := func(prefix, provider, model, tool, acct string, cost float64) {
		gaps := []time.Duration{
			-40 * time.Minute,
			-39*time.Minute - 45*time.Second, // <30s
			-39*time.Minute - 10*time.Second, // 30-60s
			-37*time.Minute - 40*time.Second, // 1-2m
			-31 * time.Minute,                // 5-15m
		}
		for i, offset := range gaps {
			cr := int64(30_000)
			inTok := int64(2_000)
			if i == 0 {
				cr = 0
				inTok = 32_000
			}
			events = append(events, usage.Event{
				SchemaVersion:   usage.SchemaVersion,
				EventID:         prefix + "-" + string(rune('a'+i)),
				Timestamp:       now.Add(offset),
				MachineID:       "mac",
				SessionID:       "sess-" + prefix,
				AccountKey:      acct,
				Provider:        provider,
				Model:           model,
				Tool:            tool,
				InputTokens:     usage.Int64(inTok),
				CacheReadTokens: usage.Int64(cr),
				OutputTokens:    usage.Int64(2_000),
				TotalTokens:     usage.Int64(inTok + cr + 2_000),
				Cost:            usage.Float64(cost),
				TokenAccuracy:   usage.AccuracyReported,
				Source:          usage.Source{Adapter: tool, AdapterVersion: "1.0"},
			})
		}
	}

	// 5 full multi-bucket providers + Z.ai (account:zai-start-plan -> zai, DefaultHidden=true)
	// + sparse provider with <=2 gap buckets (DefaultHidden=true) = 7 providers total (> old cap of 4).
	addMultiBucketSession("ant-cc", "anthropic", "claude-sonnet-4-6", "claude-code", "", 20.0)
	addMultiBucketSession("ant-ag", "anthropic", "claude-opus-4-6", "antigravity", "", 15.0)
	addMultiBucketSession("oai", "openai-codex", "gpt-5", "codex", "", 18.0)
	addMultiBucketSession("goog", "google", "gemini-4-neon", "antigravity", "", 10.0)
	addMultiBucketSession("ocgo", "opencode-go", "glm-5", "opencode", "", 6.0)
	addMultiBucketSession("ds", "deepseek", "deepseek-r1", "opencode", "", 4.0)
	addMultiBucketSession("zai", "account:zai-start-plan", "glm-5", "opencode", "", 3.0)

	// Sparse provider (only 2 gap buckets: First turn + <30s across 5 turns).
	for i := 0; i < 5; i++ {
		events = append(events, usage.Event{
			SchemaVersion:   usage.SchemaVersion,
			EventID:         "sparse-" + string(rune('a'+i)),
			Timestamp:       now.Add(-20*time.Minute + time.Duration(i*10)*time.Second),
			MachineID:       "mac",
			SessionID:       "sess-sparse",
			Provider:        "mistral",
			Model:           "codestral-latest",
			Tool:            "opencode",
			InputTokens:     usage.Int64(5_000),
			CacheReadTokens: usage.Int64(10_000),
			OutputTokens:    usage.Int64(1_000),
			TotalTokens:     usage.Int64(16_000),
			Cost:            usage.Float64(1.0),
			TokenAccuracy:   usage.AccuracyReported,
			Source:          usage.Source{Adapter: "opencode", AdapterVersion: "1.0"},
		})
	}

	if _, err := store.Ingest(ctx, events); err != nil {
		t.Fatal(err)
	}

	ins, err := store.Insights(ctx, AnalyticsQuery{Period: "30d", Now: now})
	if err != nil {
		t.Fatal(err)
	}
	f := ins.Forensics
	if f == nil {
		t.Fatal("expected non-nil Forensics")
	}

	// Verify up to 8 providers kept (we seeded 7).
	if len(f.CacheSurvival.ByProvider) != 7 {
		t.Fatalf("CacheSurvival.ByProvider count = %d, want 7 (no 4-provider truncation)", len(f.CacheSurvival.ByProvider))
	}
	seriesByProv := make(map[string]CacheSurvivalSeries)
	for _, s := range f.CacheSurvival.ByProvider {
		seriesByProv[s.Provider] = s
	}
	if zaiSeries, ok := seriesByProv["zai"]; !ok || !zaiSeries.DefaultHidden {
		t.Fatalf("expected normalized zai series with DefaultHidden=true, got %+v", seriesByProv["zai"])
	}
	if _, rawFound := seriesByProv["account:zai-start-plan"]; rawFound {
		t.Fatalf("raw account:zai-start-plan leaked into CacheSurvival.ByProvider")
	}
	if mistralSeries, ok := seriesByProv["mistral"]; !ok || !mistralSeries.DefaultHidden {
		t.Fatalf("expected <=2-bucket mistral series to have DefaultHidden=true, got %+v", seriesByProv["mistral"])
	}
	if seriesByProv["anthropic"].DefaultHidden || seriesByProv["openai"].DefaultHidden {
		t.Fatalf("expected multi-bucket anthropic/openai series visible by default")
	}

	// Verify AccountEconomics rolls up claude-code + antigravity under anthropic and excludes zai by default.
	acctByKey := make(map[string]AccountEconomicRow)
	for _, row := range f.AccountEconomics {
		acctByKey[row.AccountKey] = row
	}
	antAcct, ok := acctByKey["anthropic"]
	if !ok {
		t.Fatalf("missing anthropic AccountEconomicRow: %+v", f.AccountEconomics)
	}
	if antAcct.Label != "Anthropic Account" || len(antAcct.Harnesses) != 2 || antAcct.Harnesses[0] != "antigravity" || antAcct.Harnesses[1] != "claude-code" {
		t.Fatalf("unexpected anthropic account rollup: %+v", antAcct)
	}
	if antAcct.APICostUSD != 175.0 { // 5*20 + 5*15
		t.Fatalf("anthropic APICostUSD = %.2f, want 175.00", antAcct.APICostUSD)
	}
	if zaiAcct, ok := acctByKey["zai"]; !ok || !zaiAcct.DefaultExcluded || zaiAcct.Label != "Z.ai Plan" {
		t.Fatalf("unexpected zai AccountEconomicRow: %+v", zaiAcct)
	}
	if _, ok := acctByKey["opencode-go"]; !ok {
		t.Fatalf("expected distinct opencode-go AccountEconomicRow: %+v", f.AccountEconomics)
	}

	// Verify HarnessEconomics splits anthropic into claude-code and antigravity separately.
	harnessKeys := make(map[string]HarnessEconomicRow)
	for _, row := range f.HarnessEconomics {
		harnessKeys[row.Key] = row
	}
	if _, ok := harnessKeys["anthropic:claude-code"]; !ok {
		t.Fatalf("missing anthropic:claude-code HarnessEconomicRow")
	}
	if _, ok := harnessKeys["anthropic:antigravity"]; !ok {
		t.Fatalf("missing anthropic:antigravity HarnessEconomicRow")
	}

	// Verify BuildBaselineForensicReport excludes DefaultHidden providers (zai, mistral) and keeps copy concise.
	spec := BuildBaselineForensicReport(ins)
	for _, sec := range spec.Sections {
		if len([]rune(sec.Narrative)) > 150 {
			t.Errorf("baseline section %q narrative too long (%d chars): %q", sec.ID, len([]rune(sec.Narrative)), sec.Narrative)
		}
		if sec.ID == "cache-survival" && sec.Chart != nil {
			for _, s := range sec.Chart.Series {
				if strings.EqualFold(s.Name, "Z.ai") || strings.EqualFold(s.Name, "zai") || strings.EqualFold(s.Name, "Mistral") {
					t.Errorf("baseline cache-survival chart should exclude DefaultHidden provider %q", s.Name)
				}
			}
		}
	}
	if len([]rune(spec.ExecutiveSummary)) > 220 {
		t.Errorf("baseline ExecutiveSummary too long (%d chars): %q", len([]rune(spec.ExecutiveSummary)), spec.ExecutiveSummary)
	}
}

func TestInsightsForensicsSplitsMultipleGoogleAccountsWithMachines(t *testing.T) {
	ctx := context.Background()
	cat, err := catalog.Load(filepath.Join("..", "..", "catalog", "models.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	store, err := Open(filepath.Join(t.TempDir(), "google-accounts.db"), cat)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	now := time.Date(2026, 12, 2, 18, 0, 0, 0, time.UTC)
	events := []usage.Event{
		{
			SchemaVersion: usage.SchemaVersion,
			EventID:       "g-acct-1-m1",
			Timestamp:     now.Add(-2 * time.Hour),
			MachineID:     "m1",
			SessionID:     "s1",
			AccountKey:    "google-a5e9dbc3",
			Provider:      "google",
			Model:         "gemini-4-carbon",
			Tool:          "antigravity",
			InputTokens:   usage.Int64(1_000_000),
			OutputTokens:  usage.Int64(200_000),
			TotalTokens:   usage.Int64(1_200_000),
			Cost:          usage.Float64(8.0),
			TokenAccuracy: usage.AccuracyReported,
			Source:        usage.Source{Adapter: "antigravity", AdapterVersion: "0.3.0"},
		},
		{
			SchemaVersion: usage.SchemaVersion,
			EventID:       "g-acct-1-kpc",
			Timestamp:     now.Add(-90 * time.Minute),
			MachineID:     "kpc",
			SessionID:     "s2",
			AccountKey:    "google-a5e9dbc3",
			Provider:      "google",
			Model:         "gemini-4-carbon",
			Tool:          "antigravity",
			InputTokens:   usage.Int64(1_000_000),
			OutputTokens:  usage.Int64(200_000),
			TotalTokens:   usage.Int64(1_200_000),
			Cost:          usage.Float64(12.0),
			TokenAccuracy: usage.AccuracyReported,
			Source:        usage.Source{Adapter: "antigravity", AdapterVersion: "0.3.0"},
		},
		{
			SchemaVersion: usage.SchemaVersion,
			EventID:       "g-acct-2-m2",
			Timestamp:     now.Add(-60 * time.Minute),
			MachineID:     "m2",
			SessionID:     "s3",
			AccountKey:    "google-a77452a8",
			Provider:      "google",
			Model:         "gemini-4-neon",
			Tool:          "antigravity",
			InputTokens:   usage.Int64(1_000_000),
			OutputTokens:  usage.Int64(200_000),
			TotalTokens:   usage.Int64(1_200_000),
			Cost:          usage.Float64(6.0),
			TokenAccuracy: usage.AccuracyReported,
			Source:        usage.Source{Adapter: "antigravity", AdapterVersion: "0.3.0"},
		},
	}
	if _, err := store.Ingest(ctx, events); err != nil {
		t.Fatalf("Ingest: %v", err)
	}

	ins, err := store.Insights(ctx, AnalyticsQuery{Period: "30d", Now: now})
	if err != nil {
		t.Fatalf("Insights: %v", err)
	}
	if ins.Forensics == nil || len(ins.Forensics.AccountEconomics) != 2 {
		t.Fatalf("expected 2 split Google AccountEconomics rows, got %+v", ins.Forensics)
	}
	first := ins.Forensics.AccountEconomics[0]
	second := ins.Forensics.AccountEconomics[1]
	if first.AccountKey != "google-a5e9dbc3" || first.Label != "Google · a5e9dbc3" || first.APICostUSD != 20.0 {
		t.Fatalf("unexpected primary Google account row: %+v", first)
	}
	if len(first.Machines) != 2 || first.Machines[0] != "kpc" || first.Machines[1] != "m1" {
		t.Fatalf("unexpected primary Google account machines: %+v", first.Machines)
	}
	if second.AccountKey != "google-a77452a8" || second.Label != "Google · a77452a8" || second.APICostUSD != 6.0 {
		t.Fatalf("unexpected secondary Google account row: %+v", second)
	}
	if len(second.Machines) != 1 || second.Machines[0] != "m2" {
		t.Fatalf("unexpected secondary Google account machines: %+v", second.Machines)
	}
}
