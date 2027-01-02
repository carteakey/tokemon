package database

import (
	"context"
	"math"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tokemon/tokemon/internal/catalog"
	"github.com/tokemon/tokemon/internal/usage"
)

func TestRateLimitForensics5hWeeklyAndModelBurn(t *testing.T) {
	cat, err := catalog.Load(filepath.Join("..", "..", "catalog", "models.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	store, err := Open(t.TempDir()+"/tokemon.db", cat)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	now := time.Date(2026, 12, 2, 18, 0, 0, 0, time.UTC)

	// Window 1 (Codex gpt-5): 5h goes 2% -> 100% (Δ98%), weekly goes 57% -> 72% (Δ15%) -> 15.3% of weekly per full 5h.
	// Total tokens = 20M, API cost = $40.00 -> ~5.0%/1M tokens, $40/5h.
	w1Start := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	w1Reset := w1Start.Add(5 * time.Hour).Unix()
	w1WeekReset := w1Start.Add(5 * 24 * time.Hour).Unix()

	// Window 2 (Codex gpt-5-mini): 5h goes 0% -> 50% (Δ50%), weekly goes 72% -> 80% (Δ8%) -> 16.0% of weekly per full 5h.
	// Total tokens = 50M, API cost = $25.00 -> ~1.0%/1M tokens (5x more efficient per token than gpt-5!), implied $50/5h.
	w2Start := time.Date(2026, 11, 22, 10, 0, 0, 0, time.UTC)
	w2Reset := w2Start.Add(5 * time.Hour).Unix()

	// Window 3 (Claude Code 5h hit + weekly hit):
	// 5h hit after $18.00 / 10M tokens of claude-sonnet-4-6; weekly hit after $120.00 across 7d -> 15% of weekly.
	cHit := time.Date(2026, 11, 28, 16, 0, 0, 0, time.UTC)
	cReset5h := time.Date(2026, 11, 28, 18, 0, 0, 0, time.UTC).Unix()
	cWeekHit := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	cWeekReset := time.Date(2026, 12, 1, 4, 0, 0, 0, time.UTC).Unix()

	events := []usage.Event{
		{
			SchemaVersion: usage.SchemaVersion, EventID: "rl-ev-1",
			Timestamp: w1Start.Add(30 * time.Minute), MachineID: "m1", SessionID: "s1",
			AccountKey: "openai-a96f03a9", Provider: "openai", Model: "gpt-5", Tool: "codex",
			InputTokens: usage.Int64(18_000_000), OutputTokens: usage.Int64(2_000_000), TotalTokens: usage.Int64(20_000_000),
			Cost: usage.Float64(40.0), TokenAccuracy: usage.AccuracyReported,
			Source: usage.Source{Adapter: "codex", AdapterVersion: "0.6.0"},
		},
		{
			SchemaVersion: usage.SchemaVersion, EventID: "rl-ev-2",
			Timestamp: w2Start.Add(30 * time.Minute), MachineID: "m1", SessionID: "s2",
			AccountKey: "openai-a96f03a9", Provider: "openai", Model: "gpt-5-mini", Tool: "codex",
			InputTokens: usage.Int64(45_000_000), OutputTokens: usage.Int64(5_000_000), TotalTokens: usage.Int64(50_000_000),
			Cost: usage.Float64(25.0), TokenAccuracy: usage.AccuracyReported,
			Source: usage.Source{Adapter: "codex", AdapterVersion: "0.6.0"},
		},
		{
			SchemaVersion: usage.SchemaVersion, EventID: "rl-ev-claude-5h",
			Timestamp: cHit.Add(-90 * time.Minute), MachineID: "m2", SessionID: "s3",
			AccountKey: "anthropic-5e6f7a8b", Provider: "anthropic", Model: "claude-sonnet-4-6", Tool: "claude-code",
			InputTokens: usage.Int64(9_000_000), OutputTokens: usage.Int64(1_000_000), TotalTokens: usage.Int64(10_000_000),
			Cost: usage.Float64(18.0), TokenAccuracy: usage.AccuracyReported,
			Source: usage.Source{Adapter: "claude-code", AdapterVersion: "0.2.0"},
		},
		{
			SchemaVersion: usage.SchemaVersion, EventID: "rl-ev-claude-week-extra",
			Timestamp: cWeekHit.Add(-2 * 24 * time.Hour), MachineID: "m2", SessionID: "s4",
			AccountKey: "anthropic-5e6f7a8b", Provider: "anthropic", Model: "claude-opus-4-6", Tool: "claude-code",
			InputTokens: usage.Int64(20_000_000), OutputTokens: usage.Int64(2_000_000), TotalTokens: usage.Int64(22_000_000),
			Cost: usage.Float64(102.0), TokenAccuracy: usage.AccuracyReported,
			Source: usage.Source{Adapter: "claude-code", AdapterVersion: "0.2.0"},
		},
	}
	if _, err := store.Ingest(ctx, events); err != nil {
		t.Fatal(err)
	}

	p2, p100, s57, s72 := 2.0, 100.0, 57.0, 72.0
	p0, p50, s80 := 0.0, 50.0, 80.0
	w1ResetJitter := w1Reset + 1 // +1s jitter must merge into the same 5h cluster!
	samples := []usage.RateLimitSample{
		{
			SampleID:   usage.DeterministicRateLimitID("m1", "codex-rollout", "openai", "openai-a96f03a9", "codex", w1Start.Add(5*time.Minute).Format(time.RFC3339Nano), "1"),
			ObservedAt: w1Start.Add(5 * time.Minute),
			MachineID:  "m1", Provider: "openai", AccountKey: "openai-a96f03a9", Tool: "codex", Model: "gpt-5",
			LimitID: "codex", PlanType: "plus",
			PrimaryWindowMinutes: 300, PrimaryUsedPercent: &p2, PrimaryResetsAt: &w1Reset,
			SecondaryWindowMinutes: 10080, SecondaryUsedPercent: &s57, SecondaryResetsAt: &w1WeekReset,
			Source: "codex-rollout",
		},
		{
			SampleID:   usage.DeterministicRateLimitID("m1", "codex-rollout", "openai", "openai-a96f03a9", "codex", w1Start.Add(45*time.Minute).Format(time.RFC3339Nano), "2"),
			ObservedAt: w1Start.Add(45 * time.Minute),
			MachineID:  "m1", Provider: "openai", AccountKey: "openai-a96f03a9", Tool: "codex", Model: "gpt-5",
			LimitID: "codex", PlanType: "plus",
			PrimaryWindowMinutes: 300, PrimaryUsedPercent: &p100, PrimaryResetsAt: &w1ResetJitter,
			SecondaryWindowMinutes: 10080, SecondaryUsedPercent: &s72, SecondaryResetsAt: &w1WeekReset,
			IsHit: true, HitWindow: "5h", Source: "codex-rollout",
		},
		{
			SampleID:   usage.DeterministicRateLimitID("m1", "codex-rollout", "openai", "openai-a96f03a9", "codex", w2Start.Add(5*time.Minute).Format(time.RFC3339Nano), "3"),
			ObservedAt: w2Start.Add(5 * time.Minute),
			MachineID:  "m1", Provider: "openai", AccountKey: "openai-a96f03a9", Tool: "codex", Model: "gpt-5-mini",
			LimitID: "codex", PlanType: "plus",
			PrimaryWindowMinutes: 300, PrimaryUsedPercent: &p0, PrimaryResetsAt: &w2Reset,
			SecondaryWindowMinutes: 10080, SecondaryUsedPercent: &s72, SecondaryResetsAt: &w1WeekReset,
			Source: "codex-rollout",
		},
		{
			SampleID:   usage.DeterministicRateLimitID("m1", "codex-rollout", "openai", "openai-a96f03a9", "codex", w2Start.Add(45*time.Minute).Format(time.RFC3339Nano), "4"),
			ObservedAt: w2Start.Add(45 * time.Minute),
			MachineID:  "m1", Provider: "openai", AccountKey: "openai-a96f03a9", Tool: "codex", Model: "gpt-5-mini",
			LimitID: "codex", PlanType: "plus",
			PrimaryWindowMinutes: 300, PrimaryUsedPercent: &p50, PrimaryResetsAt: &w2Reset,
			SecondaryWindowMinutes: 10080, SecondaryUsedPercent: &s80, SecondaryResetsAt: &w1WeekReset,
			Source: "codex-rollout",
		},
		{
			SampleID:   usage.DeterministicRateLimitID("m2", "claude-transcript", "anthropic", "anthropic-5e6f7a8b", "claude", cHit.Format(time.RFC3339Nano), "5h"),
			ObservedAt: cHit,
			MachineID:  "m2", Provider: "anthropic", AccountKey: "anthropic-5e6f7a8b", Tool: "claude-code",
			LimitID:              "claude",
			PrimaryWindowMinutes: 300, PrimaryUsedPercent: &p100, PrimaryResetsAt: &cReset5h,
			IsHit: true, HitWindow: "5h", Source: "claude-transcript",
		},
		{
			SampleID:   usage.DeterministicRateLimitID("m2", "claude-transcript", "anthropic", "anthropic-5e6f7a8b", "claude", cWeekHit.Format(time.RFC3339Nano), "wk"),
			ObservedAt: cWeekHit,
			MachineID:  "m2", Provider: "anthropic", AccountKey: "anthropic-5e6f7a8b", Tool: "claude-code",
			LimitID:                "claude",
			SecondaryWindowMinutes: 10080, SecondaryUsedPercent: &p100, SecondaryResetsAt: &cWeekReset,
			IsHit: true, HitWindow: "weekly", Source: "claude-transcript",
		},
	}

	res, err := store.IngestRateLimits(ctx, samples)
	if err != nil || res.Accepted != len(samples) || res.Duplicates != 0 {
		t.Fatalf("IngestRateLimits = %+v, err=%v", res, err)
	}
	// Re-ingesting must be 100% idempotent.
	res2, err := store.IngestRateLimits(ctx, samples)
	if err != nil || res2.Accepted != 0 || res2.Duplicates != len(samples) {
		t.Fatalf("duplicate IngestRateLimits = %+v, err=%v", res2, err)
	}

	ins, err := store.Insights(ctx, AnalyticsQuery{Period: "30d", Now: now})
	if err != nil {
		t.Fatal(err)
	}
	rl := ins.Forensics.RateLimits
	if rl == nil {
		t.Fatal("expected RateLimits forensics to be populated")
	}
	if len(rl.Windows) != 3 {
		t.Fatalf("expected 3 5h timeline windows (2 Codex + 1 Claude), got %d: %+v", len(rl.Windows), rl.Windows)
	}
	if len(rl.WeeklyWindows) < 2 {
		t.Fatalf("expected >=2 weekly timeline windows (Codex secondary + Claude weekly), got %d: %+v", len(rl.WeeklyWindows), rl.WeeklyWindows)
	}

	provMap := map[string]ProviderLimitSummary{}
	for _, p := range rl.Providers {
		provMap[p.Provider] = p
	}
	oai := provMap["openai"]
	if oai.ObservedWindows != 2 || oai.Hits5h != 1 || !oai.Has5hAPIUSD || math.Abs(oai.Median5hAPIUSD-45.0) > 0.5 {
		t.Fatalf("unexpected OpenAI summary: %+v", oai)
	}
	if !oai.HasWeeklyShare || oai.WeeklySharePer5hPct < 15.0 || oai.WeeklySharePer5hPct > 16.5 {
		t.Fatalf("unexpected OpenAI weekly share: %+v", oai)
	}
	ant := provMap["anthropic"]
	if ant.Hits5h != 1 || ant.HitsWeekly != 1 || !ant.Has5hAPIUSD || math.Abs(ant.Median5hAPIUSD-18.0) > 0.1 || !ant.HasWeeklyAPIUSD || math.Abs(ant.MedianWeeklyAPIUSD-120.0) > 0.1 {
		t.Fatalf("unexpected Anthropic summary: %+v", ant)
	}
	if !ant.HasWeeklyShare || math.Abs(ant.WeeklySharePer5hPct-15.0) > 0.2 {
		t.Fatalf("unexpected Anthropic weekly share: %+v", ant)
	}

	burnByModel := map[string]ModelQuotaBurnRow{}
	for _, m := range rl.ModelBurn {
		burnByModel[m.Model] = m
	}
	if math.Abs(burnByModel["gpt-5-codex"].PctPerMillionTokens-5.0) > 0.1 {
		t.Fatalf("gpt-5-codex burn = %+v (all=%+v), want ~5.0%%/1M", burnByModel["gpt-5-codex"], rl.ModelBurn)
	}
	if math.Abs(burnByModel["gpt-5-mini"].PctPerMillionTokens-1.0) > 0.1 {
		t.Fatalf("gpt-5-mini burn = %+v, want ~1.0%%/1M", burnByModel["gpt-5-mini"])
	}
	if math.Abs(burnByModel["gpt-5-codex"].RelativeBurn-5.0) > 0.1 || math.Abs(burnByModel["gpt-5-mini"].RelativeBurn-1.0) > 0.1 {
		t.Fatalf("unexpected relative burn multipliers: gpt-5-codex=%.2f mini=%.2f", burnByModel["gpt-5-codex"].RelativeBurn, burnByModel["gpt-5-mini"].RelativeBurn)
	}
	if math.Abs(burnByModel["claude-sonnet-4"].PctPerMillionTokens-10.0) > 0.1 {
		t.Fatalf("claude-sonnet-4 burn = %+v (all=%+v), want ~10.0%%/1M", burnByModel["claude-sonnet-4"], rl.ModelBurn)
	}
}

func TestRateLimitForensicsGoogleAntigravityLogAndLiveCLI(t *testing.T) {
	cat, err := catalog.Load(filepath.Join("..", "..", "catalog", "models.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	store, err := Open(t.TempDir()+"/tokemon.db", cat)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	now := time.Date(2026, 12, 3, 8, 0, 0, 0, time.UTC)
	acct := "google-1a2b3c4d"

	// 1) Historical 5h log hit on Dec 2: 20M tokens, $40 API cost of gemini-4-neon.
	hit5hAt := time.Date(2026, 12, 2, 17, 30, 0, 0, time.UTC)
	hit5hReset := time.Date(2026, 12, 2, 19, 30, 0, 0, time.UTC).Unix()

	// 2) Live continuous `agy usage --json` pair on Dec 3:
	//    t1: 5h 20% -> 70% (+50%), weekly 40% -> 53% (+13%) => 26% of weekly per full 5h (~3.85 bursts/wk).
	liveStart := time.Date(2026, 12, 3, 4, 0, 0, 0, time.UTC)
	liveReset5h := liveStart.Add(5 * time.Hour).Unix()
	liveReset7d := time.Date(2026, 12, 8, 6, 0, 0, 0, time.UTC).Unix()

	events := []usage.Event{
		{
			SchemaVersion: usage.SchemaVersion, EventID: "agy-ev-1",
			Timestamp: hit5hAt.Add(-1 * time.Hour), MachineID: "kpc", SessionID: "agy-s1",
			AccountKey: acct, Provider: "google", Model: "gemini-4-neon", Tool: "antigravity",
			InputTokens: usage.Int64(18_000_000), OutputTokens: usage.Int64(2_000_000), TotalTokens: usage.Int64(20_000_000),
			Cost: usage.Float64(40.0), TokenAccuracy: usage.AccuracyReported,
			Source: usage.Source{Adapter: "antigravity", AdapterVersion: "0.3.0"},
		},
		{
			SchemaVersion: usage.SchemaVersion, EventID: "agy-ev-2",
			Timestamp: liveStart.Add(30 * time.Minute), MachineID: "m1", SessionID: "agy-s2",
			AccountKey: acct, Provider: "google", Model: "gemini-4-hydrogen", Tool: "antigravity",
			InputTokens: usage.Int64(45_000_000), OutputTokens: usage.Int64(5_000_000), TotalTokens: usage.Int64(50_000_000),
			Cost: usage.Float64(25.0), TokenAccuracy: usage.AccuracyReported,
			Source: usage.Source{Adapter: "antigravity", AdapterVersion: "0.3.0"},
		},
	}
	if _, err := store.Ingest(ctx, events); err != nil {
		t.Fatal(err)
	}

	p100 := 100.0
	p20, p70, s40, s53 := 20.0, 70.0, 40.0, 53.0
	samples := []usage.RateLimitSample{
		{
			SampleID:   usage.DeterministicRateLimitID("kpc", "antigravity-log", "google", acct, "gemini", hit5hAt.Format(time.RFC3339Nano), "5h"),
			ObservedAt: hit5hAt,
			MachineID:  "kpc", Provider: "google", AccountKey: acct, Tool: "antigravity", LimitID: "gemini",
			PrimaryWindowMinutes: 300, PrimaryUsedPercent: &p100, PrimaryResetsAt: &hit5hReset,
			IsHit: true, HitWindow: "5h", Source: "antigravity-log",
		},
		{
			SampleID:   usage.DeterministicRateLimitID("m1", "antigravity-cli", "google", acct, "gemini", liveStart.Add(10*time.Minute).Format(time.RFC3339Nano), "1"),
			ObservedAt: liveStart.Add(10 * time.Minute),
			MachineID:  "m1", Provider: "google", AccountKey: acct, Tool: "antigravity", LimitID: "gemini",
			PrimaryWindowMinutes: 300, PrimaryUsedPercent: &p20, PrimaryResetsAt: &liveReset5h,
			SecondaryWindowMinutes: 10080, SecondaryUsedPercent: &s40, SecondaryResetsAt: &liveReset7d,
			Source: "antigravity-cli",
		},
		{
			SampleID:   usage.DeterministicRateLimitID("m1", "antigravity-cli", "google", acct, "gemini", liveStart.Add(50*time.Minute).Format(time.RFC3339Nano), "2"),
			ObservedAt: liveStart.Add(50 * time.Minute),
			MachineID:  "m1", Provider: "google", AccountKey: acct, Tool: "antigravity", LimitID: "gemini",
			PrimaryWindowMinutes: 300, PrimaryUsedPercent: &p70, PrimaryResetsAt: &liveReset5h,
			SecondaryWindowMinutes: 10080, SecondaryUsedPercent: &s53, SecondaryResetsAt: &liveReset7d,
			Source: "antigravity-cli",
		},
	}
	if _, err := store.IngestRateLimits(ctx, samples); err != nil {
		t.Fatal(err)
	}

	ins, err := store.Insights(ctx, AnalyticsQuery{Period: "30d", Now: now})
	if err != nil {
		t.Fatal(err)
	}
	rl := ins.Forensics.RateLimits
	if rl == nil || len(rl.Providers) != 1 || rl.Providers[0].Provider != "google" {
		t.Fatalf("expected google provider summary, got %+v", rl)
	}
	g := rl.Providers[0]
	if g.ObservedWindows != 2 || g.Hits5h != 1 || !g.Has5hAPIUSD || math.Abs(g.Median5hAPIUSD-45.0) > 0.5 {
		t.Fatalf("unexpected google summary: %+v", g)
	}
	if !g.HasWeeklyShare || math.Abs(g.WeeklySharePer5hPct-26.0) > 0.2 {
		t.Fatalf("unexpected google weekly share: %+v", g)
	}
	if len(rl.WeeklyWindows) < 1 {
		t.Fatalf("expected >=1 weekly window for google, got %+v", rl.WeeklyWindows)
	}
	burn := map[string]ModelQuotaBurnRow{}
	for _, m := range rl.ModelBurn {
		burn[m.Model] = m
	}
	if math.Abs(burn["gemini-4-neon"].PctPerMillionTokens-5.0) > 0.1 || math.Abs(burn["gemini-4-hydrogen"].PctPerMillionTokens-1.0) > 0.1 {
		t.Fatalf("unexpected google model burn: %+v", rl.ModelBurn)
	}
	if math.Abs(burn["gemini-4-neon"].RelativeBurn-5.0) > 0.1 {
		t.Fatalf("expected 5x relative burn for neon vs hydrogen, got %.2f", burn["gemini-4-neon"].RelativeBurn)
	}
}

// --- Plan/promotion window matching (tokemon#90) ---

// ingestContinuous5hWindow records a continuous codex-rollout 5h window whose
// last observation (the LimitWindowPoint.Timestamp) is windowEnd: two samples
// (2% then 50%) sharing a reset anchor at windowEnd+2h, plus one usage event of
// tok tokens costing costUSD at windowEnd-1h. At 50% effective the implied
// full-window values are 2x the event values.
func ingestContinuous5hWindow(t *testing.T, store *Store, id, accountKey string, windowEnd time.Time, tok int64, costUSD float64) {
	t.Helper()
	ctx := context.Background()
	anchor := windowEnd.Add(2 * time.Hour).Unix()
	p2, p50 := 2.0, 50.0
	samples := []usage.RateLimitSample{
		{
			SampleID:   usage.DeterministicRateLimitID("m1", "codex-rollout", "openai", accountKey, "codex", windowEnd.Add(-20*time.Minute).Format(time.RFC3339Nano), id+"-a"),
			ObservedAt: windowEnd.Add(-20 * time.Minute),
			MachineID:  "m1", Provider: "openai", AccountKey: accountKey, Tool: "codex", Model: "gpt-5",
			LimitID: "codex", PlanType: "plus",
			PrimaryWindowMinutes: 300, PrimaryUsedPercent: &p2, PrimaryResetsAt: &anchor,
			Source: "codex-rollout",
		},
		{
			SampleID:   usage.DeterministicRateLimitID("m1", "codex-rollout", "openai", accountKey, "codex", windowEnd.Format(time.RFC3339Nano), id+"-b"),
			ObservedAt: windowEnd,
			MachineID:  "m1", Provider: "openai", AccountKey: accountKey, Tool: "codex", Model: "gpt-5",
			LimitID: "codex", PlanType: "plus",
			PrimaryWindowMinutes: 300, PrimaryUsedPercent: &p50, PrimaryResetsAt: &anchor,
			Source: "codex-rollout",
		},
	}
	if _, err := store.IngestRateLimits(ctx, samples); err != nil {
		t.Fatalf("IngestRateLimits(%s): %v", id, err)
	}
	event := usage.Event{
		SchemaVersion: usage.SchemaVersion, EventID: "ev-" + id,
		Timestamp: windowEnd.Add(-1 * time.Hour), MachineID: "m1", SessionID: "sess-" + id,
		AccountKey: accountKey, Provider: "openai", Model: "gpt-5", Tool: "codex",
		InputTokens: usage.Int64(tok * 4 / 5), OutputTokens: usage.Int64(tok / 5), TotalTokens: usage.Int64(tok),
		Cost: usage.Float64(costUSD), TokenAccuracy: usage.AccuracyReported,
		Source: usage.Source{Adapter: "codex", AdapterVersion: "0.6.0"},
	}
	if _, err := store.Ingest(ctx, []usage.Event{event}); err != nil {
		t.Fatalf("Ingest(%s): %v", id, err)
	}
}

// ingestContinuousWeeklyWindow records a continuous codex-rollout weekly
// (10080m secondary) window whose last observation is windowEnd: two samples
// (10% then 40%) sharing a reset anchor at windowEnd+24h, plus one usage event
// at windowEnd-1h. At 40% effective the implied full-week values are 2.5x the
// event values.
func ingestContinuousWeeklyWindow(t *testing.T, store *Store, id, accountKey string, windowEnd time.Time, tok int64, costUSD float64) {
	t.Helper()
	ctx := context.Background()
	anchor := windowEnd.Add(24 * time.Hour).Unix()
	s10, s40 := 10.0, 40.0
	samples := []usage.RateLimitSample{
		{
			SampleID:   usage.DeterministicRateLimitID("m1", "codex-rollout", "openai", accountKey, "codex", windowEnd.Add(-20*time.Minute).Format(time.RFC3339Nano), id+"-a"),
			ObservedAt: windowEnd.Add(-20 * time.Minute),
			MachineID:  "m1", Provider: "openai", AccountKey: accountKey, Tool: "codex", Model: "gpt-5",
			LimitID: "codex", PlanType: "plus",
			SecondaryWindowMinutes: 10080, SecondaryUsedPercent: &s10, SecondaryResetsAt: &anchor,
			Source: "codex-rollout",
		},
		{
			SampleID:   usage.DeterministicRateLimitID("m1", "codex-rollout", "openai", accountKey, "codex", windowEnd.Format(time.RFC3339Nano), id+"-b"),
			ObservedAt: windowEnd,
			MachineID:  "m1", Provider: "openai", AccountKey: accountKey, Tool: "codex", Model: "gpt-5",
			LimitID: "codex", PlanType: "plus",
			SecondaryWindowMinutes: 10080, SecondaryUsedPercent: &s40, SecondaryResetsAt: &anchor,
			Source: "codex-rollout",
		},
	}
	if _, err := store.IngestRateLimits(ctx, samples); err != nil {
		t.Fatalf("IngestRateLimits(%s): %v", id, err)
	}
	event := usage.Event{
		SchemaVersion: usage.SchemaVersion, EventID: "ev-" + id,
		Timestamp: windowEnd.Add(-1 * time.Hour), MachineID: "m1", SessionID: "sess-" + id,
		AccountKey: accountKey, Provider: "openai", Model: "gpt-5", Tool: "codex",
		InputTokens: usage.Int64(tok * 4 / 5), OutputTokens: usage.Int64(tok / 5), TotalTokens: usage.Int64(tok),
		Cost: usage.Float64(costUSD), TokenAccuracy: usage.AccuracyReported,
		Source: usage.Source{Adapter: "codex", AdapterVersion: "0.6.0"},
	}
	if _, err := store.Ingest(ctx, []usage.Event{event}); err != nil {
		t.Fatalf("Ingest(%s): %v", id, err)
	}
}

func windowsByUnix(points []LimitWindowPoint) map[int64]LimitWindowPoint {
	out := make(map[int64]LimitWindowPoint, len(points))
	for _, p := range points {
		out[p.Timestamp.Unix()] = p
	}
	return out
}

func providerSummaryByName(summaries []ProviderLimitSummary, provider string) *ProviderLimitSummary {
	for i := range summaries {
		if summaries[i].Provider == provider {
			return &summaries[i]
		}
	}
	return nil
}

// TestRateLimitForensicsSubscriptionPlanBoundaries5h covers the issue's
// synthetic failing input: a 5h window spanning 2026-12-10T22:00:00-05:00 to
// 2026-12-11T03:00:00-05:00 when the subscription upgrades Plus -> Pro on
// 2026-12-11 (America/New_York). In UTC both endpoints fall on 2026-12-11, but
// locally the window crosses the midnight boundary and MUST be flagged mixed
// and excluded from cap medians.
func TestRateLimitForensicsSubscriptionPlanBoundaries5h(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Skipf("tzdata unavailable: %v", err)
	}
	cat, err := catalog.Load(filepath.Join("..", "..", "catalog", "models.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	store, err := OpenWithLocation(filepath.Join(t.TempDir(), "tokemon.db"), cat, ny)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	const acct = "openai-a96f03a9"

	plusSub, err := store.UpsertSubscription(ctx, Subscription{
		Label: "ChatGPT Plus", Provider: "openai", AccountLabel: acct,
		BillingMode: BillingModeSubscription, MonthlyUSD: 20, BillingDay: 1,
		StartDate: "2026-12-01", EndDate: "2026-12-10",
	})
	if err != nil {
		t.Fatal(err)
	}
	proSub, err := store.UpsertSubscription(ctx, Subscription{
		Label: "ChatGPT Pro", Provider: "openai", AccountLabel: acct,
		BillingMode: BillingModeSubscription, MonthlyUSD: 200, BillingDay: 1,
		StartDate: "2026-12-11",
	})
	if err != nil {
		t.Fatal(err)
	}

	plusEnd := time.Date(2026, 12, 5, 15, 0, 0, 0, time.UTC)  // 2026-12-05 10:00 EST, clean inside Plus
	mixedEnd := time.Date(2026, 12, 11, 8, 0, 0, 0, time.UTC) // 2026-12-11 03:00 EST; window starts 2026-12-10 22:00 EST
	proEnd := time.Date(2026, 12, 12, 15, 0, 0, 0, time.UTC)  // 2026-12-12 10:00 EST, clean inside Pro

	ingestContinuous5hWindow(t, store, "plus", acct, plusEnd, 10_000_000, 20.0)     // implied 20M tok / $40
	ingestContinuous5hWindow(t, store, "mixed", acct, mixedEnd, 100_000_000, 500.0) // implied 200M tok / $1000
	ingestContinuous5hWindow(t, store, "pro", acct, proEnd, 15_000_000, 30.0)       // implied 30M tok / $60

	ins, err := store.Insights(ctx, AnalyticsQuery{Period: "30d", Now: time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)})
	if err != nil {
		t.Fatal(err)
	}
	rl := ins.Forensics.RateLimits
	if rl == nil {
		t.Fatal("expected RateLimits forensics")
	}
	if len(rl.Windows) != 3 {
		t.Fatalf("expected 3 windows, got %d: %+v", len(rl.Windows), rl.Windows)
	}
	byUnix := windowsByUnix(rl.Windows)

	plus := byUnix[plusEnd.Unix()]
	if plus.PlanID != plusSub.ID || plus.PlanName != "ChatGPT Plus" {
		t.Fatalf("plus window plan = %q/%q, want %q/ChatGPT Plus", plus.PlanID, plus.PlanName, plusSub.ID)
	}
	if plus.MixedBoundary || plus.MixedBoundaryReason != "" {
		t.Fatalf("plus window unexpectedly mixed: %+v", plus)
	}
	if plus.PromotionID != "" || plus.PromotionMultiplier != 0 {
		t.Fatalf("plus window unexpectedly promoted: %+v", plus)
	}
	if plus.AccountKey != acct {
		t.Fatalf("plus window account = %q, want %q", plus.AccountKey, acct)
	}

	mixed, ok := byUnix[mixedEnd.Unix()]
	if !ok {
		t.Fatalf("missing boundary-crossing window: %+v", rl.Windows)
	}
	if !mixed.MixedBoundary {
		t.Fatalf("boundary-crossing window not flagged mixed: %+v", mixed)
	}
	if !strings.Contains(mixed.MixedBoundaryReason, "2026-12-11") {
		t.Fatalf("mixed reason %q should name the 2026-12-11 local boundary", mixed.MixedBoundaryReason)
	}
	if mixed.PlanID != "" || mixed.PlanName != "" {
		t.Fatalf("mixed window must not fabricate a single plan: %+v", mixed)
	}
	// Raw observed values stay exactly as measured.
	if mixed.ObservedTokens != 100_000_000 || mixed.ImpliedFull5hTokens != 200_000_000 ||
		mixed.ObservedAPIUSD != 500.0 || mixed.ImpliedFull5hUSD != 1000.0 {
		t.Fatalf("mixed window raw values mutated: %+v", mixed)
	}

	pro := byUnix[proEnd.Unix()]
	if pro.PlanID != proSub.ID || pro.PlanName != "ChatGPT Pro" || pro.MixedBoundary {
		t.Fatalf("pro window = %+v", pro)
	}

	// Cap medians exclude the mixed window: median($40, $60) = $50 and
	// median(20M, 30M) = 25M. Including the mixed $1000/200M would yield $60/30M.
	summary := providerSummaryByName(rl.Providers, "openai")
	if summary == nil {
		t.Fatalf("missing openai summary: %+v", rl.Providers)
	}
	if summary.ObservedWindows != 3 {
		t.Fatalf("ObservedWindows = %d, want 3 (mixed windows still count as observed)", summary.ObservedWindows)
	}
	if !summary.Has5hAPIUSD || math.Abs(summary.Median5hAPIUSD-50.0) > 0.01 {
		t.Fatalf("Median5hAPIUSD = %v (has=%v), want 50 with the mixed $1000 excluded", summary.Median5hAPIUSD, summary.Has5hAPIUSD)
	}
	if summary.Median5hTokens != 25_000_000 {
		t.Fatalf("Median5hTokens = %d, want 25000000 with the mixed 200M excluded", summary.Median5hTokens)
	}
}

// TestRateLimitForensicsSubscriptionPlanBoundariesWeekly verifies weekly
// windows get the same plan-boundary treatment and that mixed weekly windows
// are excluded from MedianWeeklyAPIUSD.
func TestRateLimitForensicsSubscriptionPlanBoundariesWeekly(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Skipf("tzdata unavailable: %v", err)
	}
	cat, err := catalog.Load(filepath.Join("..", "..", "catalog", "models.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	store, err := OpenWithLocation(filepath.Join(t.TempDir(), "tokemon.db"), cat, ny)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	const acct = "openai-a96f03a9"
	if _, err := store.UpsertSubscription(ctx, Subscription{
		Label: "ChatGPT Plus", Provider: "openai", AccountLabel: acct,
		BillingMode: BillingModeSubscription, MonthlyUSD: 20, BillingDay: 1,
		StartDate: "2026-12-01", EndDate: "2026-12-10",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpsertSubscription(ctx, Subscription{
		Label: "ChatGPT Pro", Provider: "openai", AccountLabel: acct,
		BillingMode: BillingModeSubscription, MonthlyUSD: 200, BillingDay: 1,
		StartDate: "2026-12-11",
	}); err != nil {
		t.Fatal(err)
	}

	// Weekly window ending 2026-12-11 03:00 EST spans local dates
	// 2026-12-04..2026-12-11 and crosses the Dec 11 midnight upgrade.
	mixedEnd := time.Date(2026, 12, 11, 8, 0, 0, 0, time.UTC)
	// Weekly window ending 2026-12-18 03:00 EST sits entirely inside Pro.
	proEnd := time.Date(2026, 12, 18, 8, 0, 0, 0, time.UTC)

	ingestContinuousWeeklyWindow(t, store, "wk-mixed", acct, mixedEnd, 40_000_000, 800.0) // implied $2000
	ingestContinuousWeeklyWindow(t, store, "wk-pro", acct, proEnd, 20_000_000, 100.0)     // implied $250

	ins, err := store.Insights(ctx, AnalyticsQuery{Period: "30d", Now: time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)})
	if err != nil {
		t.Fatal(err)
	}
	rl := ins.Forensics.RateLimits
	if rl == nil {
		t.Fatal("expected RateLimits forensics")
	}
	if len(rl.WeeklyWindows) != 2 {
		t.Fatalf("expected 2 weekly windows, got %d: %+v", len(rl.WeeklyWindows), rl.WeeklyWindows)
	}
	byUnix := windowsByUnix(rl.WeeklyWindows)

	mixed := byUnix[mixedEnd.Unix()]
	if !mixed.MixedBoundary || !strings.Contains(mixed.MixedBoundaryReason, "2026-12-11") {
		t.Fatalf("weekly boundary-crossing window = %+v", mixed)
	}
	if mixed.ImpliedFull5hUSD != 2000.0 || mixed.ObservedAPIUSD != 800.0 {
		t.Fatalf("weekly mixed window raw values mutated: %+v", mixed)
	}
	pro := byUnix[proEnd.Unix()]
	if pro.PlanName != "ChatGPT Pro" || pro.MixedBoundary {
		t.Fatalf("weekly pro window = %+v", pro)
	}

	// MedianWeeklyAPIUSD counts only the clean window: $250. Including the mixed
	// $2000 would give median(250, 2000) = 1125.
	summary := providerSummaryByName(rl.Providers, "openai")
	if summary == nil {
		t.Fatalf("missing openai summary: %+v", rl.Providers)
	}
	if !summary.HasWeeklyAPIUSD || math.Abs(summary.MedianWeeklyAPIUSD-250.0) > 0.01 {
		t.Fatalf("MedianWeeklyAPIUSD = %v (has=%v), want 250 with the mixed $2000 excluded", summary.MedianWeeklyAPIUSD, summary.HasWeeklyAPIUSD)
	}
}

// TestRateLimitForensicsPromotionWindows covers promotion interiors, pre/post
// windows, boundary-crossing mixed windows, and the separate promotion-adjusted
// value fields.
func TestRateLimitForensicsPromotionWindows(t *testing.T) {
	cat, err := catalog.Load(filepath.Join("..", "..", "catalog", "models.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	store, err := Open(filepath.Join(t.TempDir(), "tokemon.db"), cat)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	const acct = "openai-a96f03a9"
	if _, err := store.UpsertSubscription(ctx, Subscription{
		Label: "ChatGPT Plus", Provider: "openai", AccountLabel: acct,
		BillingMode: BillingModeSubscription, MonthlyUSD: 20, BillingDay: 1,
		StartDate: "2026-12-01",
	}); err != nil {
		t.Fatal(err)
	}
	promo, err := store.UpsertPromotion(ctx, Promotion{
		Label: "Double Usage Weekend", Provider: "openai",
		Start: "2026-12-05T00:00:00Z", End: "2026-12-07T00:00:00Z",
		UsageMultiplier: 2.0, SourceURL: "https://example.com/promo",
	})
	if err != nil {
		t.Fatal(err)
	}

	preEnd := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)       // strictly before the promo
	crossStartEnd := time.Date(2026, 12, 5, 2, 0, 0, 0, time.UTC) // window [Dec 4 21:00Z, Dec 5 02:00Z] crosses promo start
	insideEnd := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)    // window [07:00Z, 12:00Z] cleanly inside
	crossEndEnd := time.Date(2026, 12, 7, 2, 0, 0, 0, time.UTC)   // window [Dec 6 21:00Z, Dec 7 02:00Z] crosses promo end
	postEnd := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)      // strictly after the promo

	ingestContinuous5hWindow(t, store, "pre", acct, preEnd, 10_000_000, 20.0)                  // implied $40 / 20M
	ingestContinuous5hWindow(t, store, "cross-start", acct, crossStartEnd, 100_000_000, 500.0) // implied $1000 (excluded)
	ingestContinuous5hWindow(t, store, "inside", acct, insideEnd, 10_000_000, 40.0)            // implied $80 / 20M -> adjusted $40 / 10M
	ingestContinuous5hWindow(t, store, "cross-end", acct, crossEndEnd, 50_000_000, 700.0)      // implied $1400 (excluded)
	ingestContinuous5hWindow(t, store, "post", acct, postEnd, 15_000_000, 30.0)                // implied $60 / 30M

	ins, err := store.Insights(ctx, AnalyticsQuery{Period: "30d", Now: time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)})
	if err != nil {
		t.Fatal(err)
	}
	rl := ins.Forensics.RateLimits
	if rl == nil {
		t.Fatal("expected RateLimits forensics")
	}
	if len(rl.Windows) != 5 {
		t.Fatalf("expected 5 windows, got %d: %+v", len(rl.Windows), rl.Windows)
	}
	byUnix := windowsByUnix(rl.Windows)

	pre := byUnix[preEnd.Unix()]
	if pre.PromotionID != "" || pre.PromotionMultiplier != 0 || pre.MixedBoundary {
		t.Fatalf("pre-promo window unexpectedly tagged: %+v", pre)
	}
	if pre.PlanName != "ChatGPT Plus" {
		t.Fatalf("pre-promo window plan = %+v", pre)
	}

	inside := byUnix[insideEnd.Unix()]
	if inside.PromotionID != promo.ID || inside.PromotionLabel != "Double Usage Weekend" || inside.PromotionMultiplier != 2.0 {
		t.Fatalf("interior window promotion = %+v", inside)
	}
	if inside.MixedBoundary {
		t.Fatalf("interior window unexpectedly mixed: %+v", inside)
	}
	if inside.PlanName != "ChatGPT Plus" {
		t.Fatalf("interior window lost its plan match: %+v", inside)
	}
	// Raw values untouched; adjusted values in separate fields (raw / 2.0).
	if inside.ObservedAPIUSD != 40.0 || inside.ImpliedFull5hUSD != 80.0 || inside.ImpliedFull5hTokens != 20_000_000 {
		t.Fatalf("interior window raw values mutated: %+v", inside)
	}
	if !inside.HasAdjustedImpliedFull5hUSD || math.Abs(inside.AdjustedImpliedFull5hUSD-40.0) > 0.001 {
		t.Fatalf("interior window adjusted USD = %v (has=%v), want 40", inside.AdjustedImpliedFull5hUSD, inside.HasAdjustedImpliedFull5hUSD)
	}
	if !inside.HasAdjustedImpliedFull5hTokens || inside.AdjustedImpliedFull5hTokens != 10_000_000 {
		t.Fatalf("interior window adjusted tokens = %d (has=%v), want 10000000", inside.AdjustedImpliedFull5hTokens, inside.HasAdjustedImpliedFull5hTokens)
	}

	for _, end := range []time.Time{crossStartEnd, crossEndEnd} {
		w := byUnix[end.Unix()]
		if !w.MixedBoundary || !strings.Contains(w.MixedBoundaryReason, "promotion") {
			t.Fatalf("promo boundary-crossing window %s = %+v", end, w)
		}
		if w.PromotionID != "" {
			t.Fatalf("boundary-crossing window must not be tagged as cleanly inside: %+v", w)
		}
	}

	post := byUnix[postEnd.Unix()]
	if post.PromotionID != "" || post.MixedBoundary || post.HasAdjustedImpliedFull5hUSD {
		t.Fatalf("post-promo window unexpectedly tagged: %+v", post)
	}

	// Cap medians exclude the two mixed windows but keep the promo-interior
	// window's raw values: median($40, $80, $60) = $60 and median(20M, 20M, 30M)
	// = 20M. Including the mixed $1000/$1400 would shift both.
	summary := providerSummaryByName(rl.Providers, "openai")
	if summary == nil {
		t.Fatalf("missing openai summary: %+v", rl.Providers)
	}
	if !summary.Has5hAPIUSD || math.Abs(summary.Median5hAPIUSD-60.0) > 0.01 {
		t.Fatalf("Median5hAPIUSD = %v (has=%v), want 60", summary.Median5hAPIUSD, summary.Has5hAPIUSD)
	}
	if summary.Median5hTokens != 20_000_000 {
		t.Fatalf("Median5hTokens = %d, want 20000000", summary.Median5hTokens)
	}
}

// TestRateLimitForensicsUnknownPlanPreserved verifies an account with no
// matching subscription row keeps its plan unknown (never fabricated), is not
// flagged mixed, and still counts toward cap medians exactly as before.
func TestRateLimitForensicsUnknownPlanPreserved(t *testing.T) {
	cat, err := catalog.Load(filepath.Join("..", "..", "catalog", "models.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	store, err := Open(filepath.Join(t.TempDir(), "tokemon.db"), cat)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	// A subscription for a different account must not leak onto this one.
	if _, err := store.UpsertSubscription(ctx, Subscription{
		Label: "Other Plan", Provider: "openai", AccountLabel: "openai-other",
		BillingMode: BillingModeSubscription, MonthlyUSD: 20, BillingDay: 1,
		StartDate: "2026-12-01",
	}); err != nil {
		t.Fatal(err)
	}

	const acct = "openai-unknown-acct"
	windowEnd := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	ingestContinuous5hWindow(t, store, "unknown", acct, windowEnd, 10_000_000, 20.0) // implied $40 / 20M

	ins, err := store.Insights(ctx, AnalyticsQuery{Period: "30d", Now: time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)})
	if err != nil {
		t.Fatal(err)
	}
	rl := ins.Forensics.RateLimits
	if rl == nil || len(rl.Windows) != 1 {
		t.Fatalf("expected exactly 1 window, got %+v", rl)
	}
	w := rl.Windows[0]
	if w.PlanID != "" || w.PlanName != "" {
		t.Fatalf("unknown plan fabricated: %+v", w)
	}
	if w.PlanType != "plus" {
		t.Fatalf("raw sample plan_type not preserved: %+v", w)
	}
	if w.AccountKey != acct {
		t.Fatalf("account key = %q, want %q", w.AccountKey, acct)
	}
	if w.MixedBoundary || w.MixedBoundaryReason != "" || w.PromotionID != "" {
		t.Fatalf("unknown window unexpectedly flagged: %+v", w)
	}
	summary := providerSummaryByName(rl.Providers, "openai")
	if summary == nil || !summary.Has5hAPIUSD || math.Abs(summary.Median5hAPIUSD-40.0) > 0.01 || summary.Median5hTokens != 20_000_000 {
		t.Fatalf("unknown window must still count toward medians: %+v", summary)
	}
}

// TestMatchLimitWindowPlanBoundaries unit-tests the matcher directly,
// including exact boundary touches and unparseable stored dates.
func TestMatchLimitWindowPlanBoundaries(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Skipf("tzdata unavailable: %v", err)
	}
	mustTime := func(s string) time.Time {
		t.Helper()
		ts, err := timeParse(s)
		if err != nil {
			t.Fatalf("bad test instant %q: %v", s, err)
		}
		return ts
	}
	subs := []Subscription{
		{ID: "sub-plus", Label: "Plus", Provider: "openai", AccountLabel: "acct-1", StartDate: "2026-12-01", EndDate: "2026-12-10"},
		{ID: "sub-pro", Label: "Pro", Provider: "openai", AccountLabel: "acct-1", StartDate: "2026-12-11"},
	}
	promos := []Promotion{
		{ID: "promo-1", Label: "Double", Provider: "openai", Start: "2026-12-05T00:00:00Z", End: "2026-12-07T00:00:00Z", UsageMultiplier: 2},
	}
	match := func(accountKey string, winStart, winEnd string) windowPlanMatch {
		t.Helper()
		return matchLimitWindowPlan(subs, promos, nil, "openai", accountKey, "codex", "m1", mustTime(winStart), mustTime(winEnd), ny)
	}

	// Clean interior: local 2026-12-03 morning, inside Plus, before the promo.
	m := match("acct-1", "2026-12-03T10:00:00Z", "2026-12-03T15:00:00Z")
	if !m.hasPlan || m.planID != "sub-plus" || m.mixed || m.promo != nil {
		t.Fatalf("clean interior = %+v", m)
	}

	// The issue's synthetic case: UTC endpoints both on 2026-12-11, but the
	// window crosses the local midnight Plus->Pro upgrade.
	m = match("acct-1", "2026-12-11T03:00:00Z", "2026-12-11T08:00:00Z")
	if !m.mixed || m.hasPlan || !strings.Contains(strings.Join(m.reasons, ";"), "2026-12-11") {
		t.Fatalf("midnight-crossing window = %+v", m)
	}

	// Ending exactly at the boundary stays clean on the ending plan.
	m = match("acct-1", "2026-12-10T20:00:00Z", "2026-12-11T05:00:00Z")
	if !m.hasPlan || m.planID != "sub-plus" || m.mixed {
		t.Fatalf("window ending at boundary = %+v", m)
	}
	// Starting exactly at the boundary is clean on the starting plan.
	m = match("acct-1", "2026-12-11T05:00:00Z", "2026-12-11T10:00:00Z")
	if !m.hasPlan || m.planID != "sub-pro" || m.mixed {
		t.Fatalf("window starting at boundary = %+v", m)
	}

	// No overlap with any subscription: unknown, not mixed.
	m = match("acct-1", "2026-11-20T10:00:00Z", "2026-11-20T15:00:00Z")
	if m.hasPlan || m.mixed {
		t.Fatalf("pre-subscription window = %+v", m)
	}
	// Unknown account: unknown, not mixed.
	m = match("acct-unknown", "2026-12-03T10:00:00Z", "2026-12-03T15:00:00Z")
	if m.hasPlan || m.mixed {
		t.Fatalf("unknown account window = %+v", m)
	}

	// Promotion interior, pre, and post windows.
	m = match("acct-1", "2026-12-06T07:00:00Z", "2026-12-06T12:00:00Z")
	if m.promo == nil || m.promo.ID != "promo-1" || m.mixed || !m.hasPlan {
		t.Fatalf("promo interior = %+v", m)
	}
	m = match("acct-1", "2026-12-03T07:00:00Z", "2026-12-03T12:00:00Z")
	if m.promo != nil || m.mixed {
		t.Fatalf("promo pre window = %+v", m)
	}
	m = match("acct-1", "2026-12-09T07:00:00Z", "2026-12-09T12:00:00Z")
	if m.promo != nil || m.mixed {
		t.Fatalf("promo post window = %+v", m)
	}

	// Promotion boundary crossings are mixed; exact touches stay clean.
	m = match("acct-1", "2026-12-04T21:00:00Z", "2026-12-05T02:00:00Z")
	if !m.mixed || m.promo != nil || !strings.Contains(strings.Join(m.reasons, ";"), "promotion") {
		t.Fatalf("promo start crossing = %+v", m)
	}
	m = match("acct-1", "2026-12-06T21:00:00Z", "2026-12-07T02:00:00Z")
	if !m.mixed || m.promo != nil {
		t.Fatalf("promo end crossing = %+v", m)
	}
	m = match("acct-1", "2026-12-06T20:00:00Z", "2026-12-07T00:00:00Z")
	if m.promo == nil || m.mixed {
		t.Fatalf("window ending exactly at promo end = %+v", m)
	}
	m = match("acct-1", "2026-12-05T00:00:00Z", "2026-12-05T05:00:00Z")
	if m.promo == nil || m.mixed {
		t.Fatalf("window starting exactly at promo start = %+v", m)
	}

	// Unparseable stored dates are skipped, never guessed.
	badSubs := []Subscription{
		{ID: "sub-bad", Label: "Bad", Provider: "openai", AccountLabel: "acct-1", StartDate: "not-a-date"},
	}
	m = matchLimitWindowPlan(badSubs, nil, nil, "openai", "acct-1", "", "", mustTime("2026-12-03T10:00:00Z"), mustTime("2026-12-03T15:00:00Z"), ny)
	if m.hasPlan || m.mixed {
		t.Fatalf("unparseable subscription dates = %+v", m)
	}
}

// TestMatchLimitWindowPlanSubIntervalWinners covers review round 1 findings:
// covering records must not shadow effective winner changes inside the window,
// and expired records must not shadow active fallback records.
func TestMatchLimitWindowPlanSubIntervalWinners(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Skipf("tzdata unavailable: %v", err)
	}
	mustTime := func(s string) time.Time {
		t.Helper()
		ts, err := timeParse(s)
		if err != nil {
			t.Fatalf("bad test instant %q: %v", s, err)
		}
		return ts
	}

	// 1. Open-ended older subscription + newer open-ended subscription starting
	// mid-window: the active plan changes Plus -> Pro inside the window even
	// though Plus covers it entirely.
	openEnded := []Subscription{
		{ID: "sub-plus", Label: "Plus", Provider: "openai", AccountLabel: "acct-1", StartDate: "2026-11-01"},
		{ID: "sub-pro", Label: "Pro", Provider: "openai", AccountLabel: "acct-1", StartDate: "2026-12-11"},
	}
	m := matchLimitWindowPlan(openEnded, nil, nil, "openai", "acct-1", "codex", "m1", mustTime("2026-12-11T03:00:00Z"), mustTime("2026-12-11T08:00:00Z"), ny)
	if !m.mixed || m.hasPlan {
		t.Fatalf("open-ended upgrade crossing = %+v, want mixed with no single plan", m)
	}
	joined := strings.Join(m.reasons, "; ")
	if !strings.Contains(joined, "2026-12-11") || !strings.Contains(joined, "Plus") || !strings.Contains(joined, "Pro") {
		t.Fatalf("open-ended upgrade reason = %q", joined)
	}
	// Neighboring valid cases: fully before -> clean Plus; fully after -> clean
	// Pro (latest StartDate wins when both are active).
	m = matchLimitWindowPlan(openEnded, nil, nil, "openai", "acct-1", "codex", "m1", mustTime("2026-12-05T10:00:00Z"), mustTime("2026-12-05T15:00:00Z"), ny)
	if !m.hasPlan || m.planID != "sub-plus" || m.mixed {
		t.Fatalf("open-ended pre-upgrade window = %+v", m)
	}
	m = matchLimitWindowPlan(openEnded, nil, nil, "openai", "acct-1", "codex", "m1", mustTime("2026-12-12T10:00:00Z"), mustTime("2026-12-12T15:00:00Z"), ny)
	if !m.hasPlan || m.planID != "sub-pro" || m.mixed {
		t.Fatalf("open-ended post-upgrade window = %+v", m)
	}

	// 2. Provider-wide covering subscription + account-specific subscription
	// starting mid-window: the winner changes Default -> Pro for acct-1.
	scoped := []Subscription{
		{ID: "sub-default", Label: "Default", Provider: "openai", StartDate: "2026-01-01"},
		{ID: "sub-pro", Label: "Pro", Provider: "openai", AccountLabel: "acct-1", StartDate: "2026-12-11"},
	}
	m = matchLimitWindowPlan(scoped, nil, nil, "openai", "acct-1", "", "", mustTime("2026-12-11T03:00:00Z"), mustTime("2026-12-11T08:00:00Z"), ny)
	if !m.mixed || m.hasPlan {
		t.Fatalf("provider-wide -> account-specific crossing = %+v, want mixed", m)
	}
	// The account-specific subscription does not leak to other accounts.
	m = matchLimitWindowPlan(scoped, nil, nil, "openai", "acct-2", "", "", mustTime("2026-12-11T03:00:00Z"), mustTime("2026-12-11T08:00:00Z"), ny)
	if !m.hasPlan || m.planID != "sub-default" || m.mixed {
		t.Fatalf("other-account window = %+v, want clean Default", m)
	}
	// Neighboring valid case: account-specific winner throughout + lower-priority
	// provider-wide subscription ending mid-window -> stays cleanly matched.
	covering := []Subscription{
		{ID: "sub-pro", Label: "Pro", Provider: "openai", AccountLabel: "acct-1", StartDate: "2026-12-01"},
		{ID: "sub-default", Label: "Default", Provider: "openai", StartDate: "2026-01-01", EndDate: "2026-12-15"},
	}
	m = matchLimitWindowPlan(covering, nil, nil, "openai", "acct-1", "", "", mustTime("2026-12-10T00:00:00Z"), mustTime("2026-12-20T00:00:00Z"), ny)
	if !m.hasPlan || m.planID != "sub-pro" || m.mixed {
		t.Fatalf("lower-priority boundary under covering winner = %+v, want clean Pro", m)
	}

	// 3. Expired non-fallback subscription must not shadow an active
	// account-labeled fallback subscription when the window carries no account.
	fallbackSubs := []Subscription{
		{ID: "sub-ended", Label: "Ended", Provider: "openai", StartDate: "2026-01-01", EndDate: "2026-06-30"},
		{ID: "sub-fallback", Label: "Fallback", Provider: "openai", AccountLabel: "acct-1", StartDate: "2026-12-01"},
	}
	m = matchLimitWindowPlan(fallbackSubs, nil, nil, "openai", "", "codex", "m1", mustTime("2026-12-10T00:00:00Z"), mustTime("2026-12-12T00:00:00Z"), ny)
	if !m.hasPlan || m.planID != "sub-fallback" || m.mixed {
		t.Fatalf("expired exact + active fallback = %+v, want clean Fallback", m)
	}

	// 4. Overlapping promotions: an outer covering promo must not shadow an
	// inner newer promo starting or ending mid-window.
	overlappingPromos := []Promotion{
		{ID: "promo-outer", Label: "Outer", Provider: "openai", Start: "2026-12-01T00:00:00Z", End: "2026-12-31T00:00:00Z", UsageMultiplier: 1.5},
		{ID: "promo-inner", Label: "Inner", Provider: "openai", Start: "2026-12-05T00:00:00Z", End: "2026-12-07T00:00:00Z", UsageMultiplier: 2},
	}
	m = matchLimitWindowPlan(nil, overlappingPromos, nil, "openai", "acct-1", "", "", mustTime("2026-12-04T21:00:00Z"), mustTime("2026-12-05T02:00:00Z"), time.UTC)
	if !m.mixed || m.promo != nil {
		t.Fatalf("inner promo start crossing = %+v, want mixed with no promo tag", m)
	}
	if !strings.Contains(strings.Join(m.reasons, "; "), "promotion") {
		t.Fatalf("inner promo start reason = %q", strings.Join(m.reasons, "; "))
	}
	m = matchLimitWindowPlan(nil, overlappingPromos, nil, "openai", "acct-1", "", "", mustTime("2026-12-06T21:00:00Z"), mustTime("2026-12-07T02:00:00Z"), time.UTC)
	if !m.mixed || m.promo != nil {
		t.Fatalf("inner promo end crossing = %+v, want mixed with no promo tag", m)
	}
	// Cleanly inside the inner promo -> the latest-starting promo wins.
	m = matchLimitWindowPlan(nil, overlappingPromos, nil, "openai", "acct-1", "", "", mustTime("2026-12-06T07:00:00Z"), mustTime("2026-12-06T12:00:00Z"), time.UTC)
	if m.mixed || m.promo == nil || m.promo.ID != "promo-inner" {
		t.Fatalf("inner promo interior = %+v, want clean Inner", m)
	}
	// Inside the outer promo only -> clean Outer.
	m = matchLimitWindowPlan(nil, overlappingPromos, nil, "openai", "acct-1", "", "", mustTime("2026-12-10T07:00:00Z"), mustTime("2026-12-10T12:00:00Z"), time.UTC)
	if m.mixed || m.promo == nil || m.promo.ID != "promo-outer" {
		t.Fatalf("outer promo only = %+v, want clean Outer", m)
	}
	// Spanning the whole inner promo -> two winner changes (Outer -> Inner ->
	// Outer), each reported once in chronological order.
	m = matchLimitWindowPlan(nil, overlappingPromos, nil, "openai", "acct-1", "", "", mustTime("2026-12-04T21:00:00Z"), mustTime("2026-12-08T02:00:00Z"), time.UTC)
	if !m.mixed || m.promo != nil || len(m.reasons) != 1 {
		t.Fatalf("full inner promo span = %+v, want one mixed reason", m)
	}
	if got := strings.Count(m.reasons[0], "→"); got != 2 {
		t.Fatalf("full inner promo span reason = %q, want 2 changes", m.reasons[0])
	}

	// A subscription ending mid-window with nothing after it: winner changes
	// from the plan to unknown.
	endingSubs := []Subscription{
		{ID: "sub-plus", Label: "Plus", Provider: "openai", AccountLabel: "acct-1", StartDate: "2026-12-01", EndDate: "2026-12-10"},
	}
	m = matchLimitWindowPlan(endingSubs, nil, nil, "openai", "acct-1", "", "", mustTime("2026-12-05T00:00:00Z"), mustTime("2026-12-15T00:00:00Z"), ny)
	if !m.mixed || m.hasPlan {
		t.Fatalf("plan ending mid-window = %+v, want mixed with no plan", m)
	}
	if !strings.Contains(strings.Join(m.reasons, "; "), "unknown") {
		t.Fatalf("plan-ending reason = %q, want an explicit unknown transition", strings.Join(m.reasons, "; "))
	}

	// 5. Malformed stored rows (end not after start) are skipped as unknown.
	badPromos := []Promotion{
		{ID: "promo-bad", Label: "Bad", Provider: "openai", Start: "2026-12-05T00:00:00Z", End: "2026-12-05T00:00:00Z", UsageMultiplier: 2},
	}
	m = matchLimitWindowPlan(nil, badPromos, nil, "openai", "acct-1", "", "", mustTime("2026-12-05T01:00:00Z"), mustTime("2026-12-05T02:00:00Z"), time.UTC)
	if m.promo != nil || m.mixed {
		t.Fatalf("zero-length promotion = %+v, want unknown", m)
	}
	badSubs := []Subscription{
		{ID: "sub-bad", Label: "Bad", Provider: "openai", AccountLabel: "acct-1", StartDate: "2026-12-10", EndDate: "2026-12-05"},
	}
	m = matchLimitWindowPlan(badSubs, nil, nil, "openai", "acct-1", "", "", mustTime("2026-12-07T00:00:00Z"), mustTime("2026-12-08T00:00:00Z"), ny)
	if m.hasPlan || m.mixed {
		t.Fatalf("end-before-start subscription = %+v, want unknown", m)
	}
}

// TestRateLimitForensicsOpenEndedPlanUpgrade verifies end-to-end that a window
// crossing an open-ended plan upgrade (older subscription never ended) is
// flagged mixed and excluded from cap medians instead of being silently
// attributed to the older covering plan.
func TestRateLimitForensicsOpenEndedPlanUpgrade(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Skipf("tzdata unavailable: %v", err)
	}
	cat, err := catalog.Load(filepath.Join("..", "..", "catalog", "models.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	store, err := OpenWithLocation(filepath.Join(t.TempDir(), "tokemon.db"), cat, ny)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	const acct = "openai-a96f03a9"
	// Both subscriptions stay open-ended; Pro supersedes Plus from 2026-12-11
	// by latest-StartDate precedence, exactly like matchSubscriptionWithAliases.
	if _, err := store.UpsertSubscription(ctx, Subscription{
		Label: "ChatGPT Plus", Provider: "openai", AccountLabel: acct,
		BillingMode: BillingModeSubscription, MonthlyUSD: 20, BillingDay: 1,
		StartDate: "2026-11-01",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpsertSubscription(ctx, Subscription{
		Label: "ChatGPT Pro", Provider: "openai", AccountLabel: acct,
		BillingMode: BillingModeSubscription, MonthlyUSD: 200, BillingDay: 1,
		StartDate: "2026-12-11",
	}); err != nil {
		t.Fatal(err)
	}

	plusEnd := time.Date(2026, 12, 5, 15, 0, 0, 0, time.UTC)  // clean Plus
	mixedEnd := time.Date(2026, 12, 11, 8, 0, 0, 0, time.UTC) // crosses the Dec 11 local midnight upgrade
	proEnd := time.Date(2026, 12, 12, 15, 0, 0, 0, time.UTC)  // clean Pro

	ingestContinuous5hWindow(t, store, "plus", acct, plusEnd, 10_000_000, 20.0)     // implied $40 / 20M
	ingestContinuous5hWindow(t, store, "mixed", acct, mixedEnd, 100_000_000, 500.0) // implied $1000 / 200M
	ingestContinuous5hWindow(t, store, "pro", acct, proEnd, 15_000_000, 30.0)       // implied $60 / 30M

	ins, err := store.Insights(ctx, AnalyticsQuery{Period: "30d", Now: time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)})
	if err != nil {
		t.Fatal(err)
	}
	rl := ins.Forensics.RateLimits
	if rl == nil || len(rl.Windows) != 3 {
		t.Fatalf("expected 3 windows, got %+v", rl)
	}
	byUnix := windowsByUnix(rl.Windows)

	mixed := byUnix[mixedEnd.Unix()]
	if !mixed.MixedBoundary || mixed.PlanID != "" || mixed.PlanName != "" {
		t.Fatalf("open-ended upgrade crossing = %+v, want mixed with no plan", mixed)
	}
	if !strings.Contains(mixed.MixedBoundaryReason, "2026-12-11") {
		t.Fatalf("crossing reason = %q", mixed.MixedBoundaryReason)
	}
	if plus := byUnix[plusEnd.Unix()]; plus.PlanName != "ChatGPT Plus" || plus.MixedBoundary {
		t.Fatalf("pre-upgrade window = %+v", plus)
	}
	if pro := byUnix[proEnd.Unix()]; pro.PlanName != "ChatGPT Pro" || pro.MixedBoundary {
		t.Fatalf("post-upgrade window = %+v", pro)
	}

	// Cap medians exclude the crossing window: median($40, $60) = $50 and
	// median(20M, 30M) = 25M. Attributing it to the covering Plus plan (the
	// round-1 bug) would include $1000/200M and yield $60/30M.
	summary := providerSummaryByName(rl.Providers, "openai")
	if summary == nil {
		t.Fatalf("missing openai summary: %+v", rl.Providers)
	}
	if !summary.Has5hAPIUSD || math.Abs(summary.Median5hAPIUSD-50.0) > 0.01 {
		t.Fatalf("Median5hAPIUSD = %v (has=%v), want 50 with the crossing $1000 excluded", summary.Median5hAPIUSD, summary.Has5hAPIUSD)
	}
	if summary.Median5hTokens != 25_000_000 {
		t.Fatalf("Median5hTokens = %d, want 25000000 with the crossing 200M excluded", summary.Median5hTokens)
	}
}

// --- Grouped cap summaries (tokemon#91) ---

// ingestContinuous5hWindowModel is like ingestContinuous5hWindow but with a
// configurable model name on the usage event, for dominant-model group tests.
func ingestContinuous5hWindowModel(t *testing.T, store *Store, id, accountKey, model string, windowEnd time.Time, tok int64, costUSD float64) {
	t.Helper()
	ctx := context.Background()
	anchor := windowEnd.Add(2 * time.Hour).Unix()
	p2, p50 := 2.0, 50.0
	samples := []usage.RateLimitSample{
		{
			SampleID:   usage.DeterministicRateLimitID("m1", "codex-rollout", "openai", accountKey, "codex", windowEnd.Add(-20*time.Minute).Format(time.RFC3339Nano), id+"-a"),
			ObservedAt: windowEnd.Add(-20 * time.Minute),
			MachineID:  "m1", Provider: "openai", AccountKey: accountKey, Tool: "codex", Model: model,
			LimitID: "codex", PlanType: "plus",
			PrimaryWindowMinutes: 300, PrimaryUsedPercent: &p2, PrimaryResetsAt: &anchor,
			Source: "codex-rollout",
		},
		{
			SampleID:   usage.DeterministicRateLimitID("m1", "codex-rollout", "openai", accountKey, "codex", windowEnd.Format(time.RFC3339Nano), id+"-b"),
			ObservedAt: windowEnd,
			MachineID:  "m1", Provider: "openai", AccountKey: accountKey, Tool: "codex", Model: model,
			LimitID: "codex", PlanType: "plus",
			PrimaryWindowMinutes: 300, PrimaryUsedPercent: &p50, PrimaryResetsAt: &anchor,
			Source: "codex-rollout",
		},
	}
	if _, err := store.IngestRateLimits(ctx, samples); err != nil {
		t.Fatalf("IngestRateLimits(%s): %v", id, err)
	}
	event := usage.Event{
		SchemaVersion: usage.SchemaVersion, EventID: "ev-" + id,
		Timestamp: windowEnd.Add(-1 * time.Hour), MachineID: "m1", SessionID: "sess-" + id,
		AccountKey: accountKey, Provider: "openai", Model: model, Tool: "codex",
		InputTokens: usage.Int64(tok * 4 / 5), OutputTokens: usage.Int64(tok / 5), TotalTokens: usage.Int64(tok),
		Cost: usage.Float64(costUSD), TokenAccuracy: usage.AccuracyReported,
		Source: usage.Source{Adapter: "codex", AdapterVersion: "0.6.0"},
	}
	if _, err := store.Ingest(ctx, []usage.Event{event}); err != nil {
		t.Fatalf("Ingest(%s): %v", id, err)
	}
}

// ingestContinuous5hWindowTwoModels records a continuous 5h window whose usage
// is split across two models, for testing dominant-model vs mixed-model cap
// grouping. Both events fall inside the reconstructed window span.
func ingestContinuous5hWindowTwoModels(t *testing.T, store *Store, id, accountKey string, windowEnd time.Time, modelA string, tokA int64, costA float64, modelB string, tokB int64, costB float64) {
	t.Helper()
	ctx := context.Background()
	anchor := windowEnd.Add(2 * time.Hour).Unix()
	p2, p50 := 2.0, 50.0
	samples := []usage.RateLimitSample{
		{
			SampleID:   usage.DeterministicRateLimitID("m1", "codex-rollout", "openai", accountKey, "codex", windowEnd.Add(-20*time.Minute).Format(time.RFC3339Nano), id+"-a"),
			ObservedAt: windowEnd.Add(-20 * time.Minute),
			MachineID:  "m1", Provider: "openai", AccountKey: accountKey, Tool: "codex", Model: modelA,
			LimitID: "codex", PlanType: "plus",
			PrimaryWindowMinutes: 300, PrimaryUsedPercent: &p2, PrimaryResetsAt: &anchor,
			Source: "codex-rollout",
		},
		{
			SampleID:   usage.DeterministicRateLimitID("m1", "codex-rollout", "openai", accountKey, "codex", windowEnd.Format(time.RFC3339Nano), id+"-b"),
			ObservedAt: windowEnd,
			MachineID:  "m1", Provider: "openai", AccountKey: accountKey, Tool: "codex", Model: modelA,
			LimitID: "codex", PlanType: "plus",
			PrimaryWindowMinutes: 300, PrimaryUsedPercent: &p50, PrimaryResetsAt: &anchor,
			Source: "codex-rollout",
		},
	}
	if _, err := store.IngestRateLimits(ctx, samples); err != nil {
		t.Fatalf("IngestRateLimits(%s): %v", id, err)
	}
	events := []usage.Event{
		{
			SchemaVersion: usage.SchemaVersion, EventID: "ev-" + id + "-a",
			Timestamp: windowEnd.Add(-1 * time.Hour), MachineID: "m1", SessionID: "sess-" + id + "-a",
			AccountKey: accountKey, Provider: "openai", Model: modelA, Tool: "codex",
			InputTokens: usage.Int64(tokA * 4 / 5), OutputTokens: usage.Int64(tokA / 5), TotalTokens: usage.Int64(tokA),
			Cost: usage.Float64(costA), TokenAccuracy: usage.AccuracyReported,
			Source: usage.Source{Adapter: "codex", AdapterVersion: "0.6.0"},
		},
		{
			SchemaVersion: usage.SchemaVersion, EventID: "ev-" + id + "-b",
			Timestamp: windowEnd.Add(-50 * time.Minute), MachineID: "m1", SessionID: "sess-" + id + "-b",
			AccountKey: accountKey, Provider: "openai", Model: modelB, Tool: "codex",
			InputTokens: usage.Int64(tokB * 4 / 5), OutputTokens: usage.Int64(tokB / 5), TotalTokens: usage.Int64(tokB),
			Cost: usage.Float64(costB), TokenAccuracy: usage.AccuracyReported,
			Source: usage.Source{Adapter: "codex", AdapterVersion: "0.6.0"},
		},
	}
	if _, err := store.Ingest(ctx, events); err != nil {
		t.Fatalf("Ingest(%s): %v", id, err)
	}
}

func capGroupsByModel(groups []LimitCapGroup) map[string]LimitCapGroup {
	out := make(map[string]LimitCapGroup, len(groups))
	for _, g := range groups {
		out[g.DominantModel] = g
	}
	return out
}

// TestRateLimitForensicsCapGroupsIsolateAccounts verifies the attribution &
// isolation invariant: two OpenAI accounts on different tiers (Plus vs Pro)
// with very different 5h windows MUST yield two distinct cap groups, never one
// blended median. The legacy provider summary keeps its blended median but is
// flagged BlendsGroups.
func TestRateLimitForensicsCapGroupsIsolateAccounts(t *testing.T) {
	cat, err := catalog.Load(filepath.Join("..", "..", "catalog", "models.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	store, err := Open(filepath.Join(t.TempDir(), "tokemon.db"), cat)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	const acctPlus = "openai-aaaa1111"
	const acctPro = "openai-bbbb2222"

	if _, err := store.UpsertSubscription(ctx, Subscription{
		Label: "ChatGPT Plus", Provider: "openai", AccountLabel: acctPlus,
		BillingMode: BillingModeSubscription, MonthlyUSD: 20, BillingDay: 1,
		StartDate: "2026-12-01",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpsertSubscription(ctx, Subscription{
		Label: "ChatGPT Pro", Provider: "openai", AccountLabel: acctPro,
		BillingMode: BillingModeSubscription, MonthlyUSD: 200, BillingDay: 1,
		StartDate: "2026-12-01",
	}); err != nil {
		t.Fatal(err)
	}

	// Plus account: two 5h windows implying $15 each (7.5M tok at 50% -> $15 implied).
	plusEnd1 := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	plusEnd2 := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	ingestContinuous5hWindowModel(t, store, "plus-1", acctPlus, "gpt-5-codex", plusEnd1, 5_000_000, 7.5)
	ingestContinuous5hWindowModel(t, store, "plus-2", acctPlus, "gpt-5-codex", plusEnd2, 5_000_000, 7.5)

	// Pro account: two 5h windows implying $120 each (60M tok at 50% -> $120 implied).
	proEnd1 := time.Date(2026, 12, 3, 14, 0, 0, 0, time.UTC)
	proEnd2 := time.Date(2026, 12, 4, 14, 0, 0, 0, time.UTC)
	ingestContinuous5hWindowModel(t, store, "pro-1", acctPro, "gpt-5-codex", proEnd1, 40_000_000, 60.0)
	ingestContinuous5hWindowModel(t, store, "pro-2", acctPro, "gpt-5-codex", proEnd2, 40_000_000, 60.0)

	ins, err := store.Insights(ctx, AnalyticsQuery{Period: "30d", Now: time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)})
	if err != nil {
		t.Fatal(err)
	}
	rl := ins.Forensics.RateLimits
	if rl == nil {
		t.Fatal("expected RateLimits forensics")
	}

	// Exactly two cap groups: one per account, each with its own plan identity.
	if len(rl.CapGroups) != 2 {
		t.Fatalf("expected 2 cap groups (Plus + Pro), got %d: %+v", len(rl.CapGroups), rl.CapGroups)
	}
	var plusGroup, proGroup *LimitCapGroup
	for i := range rl.CapGroups {
		g := &rl.CapGroups[i]
		switch g.AccountKey {
		case acctPlus:
			plusGroup = g
		case acctPro:
			proGroup = g
		}
	}
	if plusGroup == nil || proGroup == nil {
		t.Fatalf("missing per-account cap groups: %+v", rl.CapGroups)
	}

	// Plus group: implied $15 / 10M tokens per window (5M tok / 0.5 = 10M; $7.5 / 0.5 = $15).
	if !plusGroup.Has5hAPIUSD || math.Abs(plusGroup.Median5hAPIUSD-15.0) > 0.01 {
		t.Fatalf("Plus group Median5hAPIUSD = %v (has=%v), want 15", plusGroup.Median5hAPIUSD, plusGroup.Has5hAPIUSD)
	}
	if plusGroup.Median5hTokens != 10_000_000 {
		t.Fatalf("Plus group Median5hTokens = %d, want 10000000", plusGroup.Median5hTokens)
	}
	if plusGroup.PlanName != "ChatGPT Plus" {
		t.Fatalf("Plus group PlanName = %q, want ChatGPT Plus", plusGroup.PlanName)
	}
	if plusGroup.DominantModel != "gpt-5-codex" {
		t.Fatalf("Plus group DominantModel = %q, want gpt-5-codex", plusGroup.DominantModel)
	}
	if plusGroup.Observed5hWindows != 2 {
		t.Fatalf("Plus group Observed5hWindows = %d, want 2", plusGroup.Observed5hWindows)
	}
	if plusGroup.FirstObserved != "2026-12-03" || plusGroup.LastObserved != "2026-12-04" {
		t.Fatalf("Plus group period = %s..%s, want 2026-12-03..2026-12-04", plusGroup.FirstObserved, plusGroup.LastObserved)
	}

	// Pro group: implied $120 / 80M tokens per window. MUST NOT share the Plus median.
	if !proGroup.Has5hAPIUSD || math.Abs(proGroup.Median5hAPIUSD-120.0) > 0.01 {
		t.Fatalf("Pro group Median5hAPIUSD = %v (has=%v), want 120", proGroup.Median5hAPIUSD, proGroup.Has5hAPIUSD)
	}
	if proGroup.Median5hTokens != 80_000_000 {
		t.Fatalf("Pro group Median5hTokens = %d, want 80000000", proGroup.Median5hTokens)
	}
	if proGroup.PlanName != "ChatGPT Pro" {
		t.Fatalf("Pro group PlanName = %q, want ChatGPT Pro", proGroup.PlanName)
	}

	// Legacy provider summary still blends both accounts (median of $15,$15,$120,$120)
	// but MUST be flagged BlendsGroups so the UI never shows it as a single plan's cap.
	summary := providerSummaryByName(rl.Providers, "openai")
	if summary == nil {
		t.Fatalf("missing openai provider summary: %+v", rl.Providers)
	}
	if !summary.BlendsGroups {
		t.Fatal("provider summary blending Plus+Pro accounts must set BlendsGroups")
	}
	if !summary.Has5hAPIUSD {
		t.Fatal("legacy provider summary lost its blended median (backwards compat broken)")
	}
}

// TestRateLimitForensicsCapGroupsDominantVsMixedModel covers the synthetic
// failing input: a 5h window split 52% opus / 48% sonnet has no clear dominant
// model (below the 80% threshold) and MUST land in the "mixed" group rather
// than polluting the pure Opus cap group. A neighboring 90/10 window DOES
// attribute to the dominant model's group.
func TestRateLimitForensicsCapGroupsDominantVsMixedModel(t *testing.T) {
	cat, err := catalog.Load(filepath.Join("..", "..", "catalog", "models.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	store, err := Open(filepath.Join(t.TempDir(), "tokemon.db"), cat)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	const acct = "anthropic-cccc3333"

	// Clear dominant: 90% claude-opus-5-6 / 10% claude-sonnet-5-6 -> Opus group.
	dominantEnd := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	ingestContinuous5hWindowTwoModels(t, store, "dominant", acct, dominantEnd,
		"claude-opus-5-6", 9_000_000, 90.0,
		"claude-sonnet-5-6", 1_000_000, 5.0)

	// No clear dominant: 52% opus / 48% sonnet -> "mixed" group.
	mixedEnd := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	ingestContinuous5hWindowTwoModels(t, store, "mixed", acct, mixedEnd,
		"claude-opus-5-6", 5_200_000, 52.0,
		"claude-sonnet-5-6", 4_800_000, 24.0)

	// Another clear dominant Opus window on a different day, same group as the first.
	dominantEnd2 := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	ingestContinuous5hWindowTwoModels(t, store, "dominant-2", acct, dominantEnd2,
		"claude-opus-5-6", 9_500_000, 95.0,
		"claude-sonnet-5-6", 500_000, 2.5)

	ins, err := store.Insights(ctx, AnalyticsQuery{Period: "30d", Now: time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)})
	if err != nil {
		t.Fatal(err)
	}
	rl := ins.Forensics.RateLimits
	if rl == nil {
		t.Fatal("expected RateLimits forensics")
	}

	if len(rl.CapGroups) != 2 {
		t.Fatalf("expected 2 cap groups (opus + mixed), got %d: %+v", len(rl.CapGroups), rl.CapGroups)
	}
	byModel := capGroupsByModel(rl.CapGroups)

	opus, ok := byModel["claude-opus-5-6"]
	if !ok {
		t.Fatalf("missing claude-opus-5-6 cap group: %+v", rl.CapGroups)
	}
	if opus.Observed5hWindows != 2 {
		t.Fatalf("opus group Observed5hWindows = %d, want 2 (52/48 window must NOT join)", opus.Observed5hWindows)
	}

	mixed, ok := byModel["mixed"]
	if !ok {
		t.Fatalf("missing \"mixed\" cap group: %+v", rl.CapGroups)
	}
	if mixed.Observed5hWindows != 1 {
		t.Fatalf("mixed group Observed5hWindows = %d, want 1", mixed.Observed5hWindows)
	}

	// The provider summary blends two model groups -> BlendsGroups must be set.
	summary := providerSummaryByName(rl.Providers, "openai")
	if summary == nil {
		t.Fatalf("missing provider summary: %+v", rl.Providers)
	}
	if !summary.BlendsGroups {
		t.Fatal("provider summary blending opus + mixed model groups must set BlendsGroups")
	}
}

// TestRateLimitForensicsCapGroupsPeriodSplitting verifies that windows on
// different sides of a plan/promotion transition from #90 land in distinct cap
// groups keyed by plan and promotion, each with their own first/last observed
// dates. Mixed-boundary windows are excluded from all groups.
func TestRateLimitForensicsCapGroupsPeriodSplitting(t *testing.T) {
	cat, err := catalog.Load(filepath.Join("..", "..", "catalog", "models.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	store, err := Open(filepath.Join(t.TempDir(), "tokemon.db"), cat)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	const acct = "openai-a96f03a9"
	if _, err := store.UpsertSubscription(ctx, Subscription{
		Label: "ChatGPT Plus", Provider: "openai", AccountLabel: acct,
		BillingMode: BillingModeSubscription, MonthlyUSD: 20, BillingDay: 1,
		StartDate: "2026-12-01",
	}); err != nil {
		t.Fatal(err)
	}
	promo, err := store.UpsertPromotion(ctx, Promotion{
		Label: "Double Usage Weekend", Provider: "openai",
		Start: "2026-12-05T00:00:00Z", End: "2026-12-07T00:00:00Z",
		UsageMultiplier: 2.0, SourceURL: "https://example.com/promo",
	})
	if err != nil {
		t.Fatal(err)
	}

	preEnd := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)    // before promo, no promotion
	insideEnd := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC) // inside promo
	postEnd := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)   // after promo, no promotion

	ingestContinuous5hWindowModel(t, store, "pre", acct, "gpt-5-codex", preEnd, 10_000_000, 20.0)       // implied $40
	ingestContinuous5hWindowModel(t, store, "inside", acct, "gpt-5-codex", insideEnd, 10_000_000, 40.0) // implied $80 (raw)
	ingestContinuous5hWindowModel(t, store, "post", acct, "gpt-5-codex", postEnd, 15_000_000, 30.0)     // implied $60

	ins, err := store.Insights(ctx, AnalyticsQuery{Period: "30d", Now: time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)})
	if err != nil {
		t.Fatal(err)
	}
	rl := ins.Forensics.RateLimits
	if rl == nil {
		t.Fatal("expected RateLimits forensics")
	}

	// Three cap groups: pre-promo (no promotion), inside-promo (promotion tagged),
	// post-promo (no promotion, different period from pre).
	// Pre and post share the same group key (same plan, account, model, no promo)
	// so they merge into ONE group spanning both periods.
	if len(rl.CapGroups) != 2 {
		t.Fatalf("expected 2 cap groups (no-promo + promo), got %d: %+v", len(rl.CapGroups), rl.CapGroups)
	}

	var noPromoGroup, promoGroup *LimitCapGroup
	for i := range rl.CapGroups {
		g := &rl.CapGroups[i]
		if g.PromotionID == "" {
			noPromoGroup = g
		} else {
			promoGroup = g
		}
	}
	if noPromoGroup == nil || promoGroup == nil {
		t.Fatalf("missing promo/no-promo groups: %+v", rl.CapGroups)
	}

	// No-promo group merges pre ($40) and post ($60): median = $50.
	// Period spans both windows.
	if !noPromoGroup.Has5hAPIUSD || math.Abs(noPromoGroup.Median5hAPIUSD-50.0) > 0.01 {
		t.Fatalf("no-promo group Median5hAPIUSD = %v, want 50 (median of 40, 60)", noPromoGroup.Median5hAPIUSD)
	}
	if noPromoGroup.FirstObserved != "2026-12-03" || noPromoGroup.LastObserved != "2026-12-09" {
		t.Fatalf("no-promo group period = %s..%s, want 2026-12-03..2026-12-09", noPromoGroup.FirstObserved, noPromoGroup.LastObserved)
	}
	if noPromoGroup.Observed5hWindows != 2 {
		t.Fatalf("no-promo group Observed5hWindows = %d, want 2", noPromoGroup.Observed5hWindows)
	}

	// Promo group: only the inside window, raw implied $80, tagged with the promo.
	if promoGroup.PromotionID != promo.ID || promoGroup.PromotionLabel != "Double Usage Weekend" {
		t.Fatalf("promo group promotion = %q/%q, want %q/Double Usage Weekend", promoGroup.PromotionID, promoGroup.PromotionLabel, promo.ID)
	}
	if !promoGroup.Has5hAPIUSD || math.Abs(promoGroup.Median5hAPIUSD-80.0) > 0.01 {
		t.Fatalf("promo group Median5hAPIUSD = %v, want 80 (raw implied)", promoGroup.Median5hAPIUSD)
	}
	if promoGroup.FirstObserved != "2026-12-06" || promoGroup.LastObserved != "2026-12-06" {
		t.Fatalf("promo group period = %s..%s, want 2026-12-06..2026-12-06", promoGroup.FirstObserved, promoGroup.LastObserved)
	}

	// Two distinct groups for one provider -> BlendsGroups set.
	summary := providerSummaryByName(rl.Providers, "openai")
	if summary == nil || !summary.BlendsGroups {
		t.Fatalf("provider summary must set BlendsGroups with 2 cap groups: %+v", summary)
	}
}

// TestRateLimitForensicsCapGroupsSingleGroupMatchesLegacy covers the
// neighboring valid case: a single account on a single tier using one model
// (>80% share) with no promotions produces exactly one grouped cap matching
// its 5h/weekly medians and exact first/last observed bounds. The legacy
// Providers array remains populated and BlendsGroups is false.
func TestRateLimitForensicsCapGroupsSingleGroupMatchesLegacy(t *testing.T) {
	cat, err := catalog.Load(filepath.Join("..", "..", "catalog", "models.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	store, err := Open(filepath.Join(t.TempDir(), "tokemon.db"), cat)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	const acct = "openai-a96f03a9"
	if _, err := store.UpsertSubscription(ctx, Subscription{
		Label: "ChatGPT Plus", Provider: "openai", AccountLabel: acct,
		BillingMode: BillingModeSubscription, MonthlyUSD: 20, BillingDay: 1,
		StartDate: "2026-12-01",
	}); err != nil {
		t.Fatal(err)
	}

	end1 := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	end2 := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	end3 := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	// Three windows: implied $40, $60, $50 -> median $50. Tokens 20M, 30M, 25M -> median 25M.
	ingestContinuous5hWindowModel(t, store, "w1", acct, "gpt-5-codex", end1, 10_000_000, 20.0) // implied $40 / 20M
	ingestContinuous5hWindowModel(t, store, "w2", acct, "gpt-5-codex", end2, 15_000_000, 30.0) // implied $60 / 30M
	ingestContinuous5hWindowModel(t, store, "w3", acct, "gpt-5-codex", end3, 12_500_000, 25.0) // implied $50 / 25M

	ins, err := store.Insights(ctx, AnalyticsQuery{Period: "30d", Now: time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)})
	if err != nil {
		t.Fatal(err)
	}
	rl := ins.Forensics.RateLimits
	if rl == nil {
		t.Fatal("expected RateLimits forensics")
	}

	if len(rl.CapGroups) != 1 {
		t.Fatalf("expected exactly 1 cap group, got %d: %+v", len(rl.CapGroups), rl.CapGroups)
	}
	g := rl.CapGroups[0]
	if g.DominantModel != "gpt-5-codex" || g.AccountKey != acct || g.PlanName != "ChatGPT Plus" {
		t.Fatalf("unexpected single cap group identity: %+v", g)
	}
	if !g.Has5hAPIUSD || math.Abs(g.Median5hAPIUSD-50.0) > 0.01 {
		t.Fatalf("cap group Median5hAPIUSD = %v, want 50", g.Median5hAPIUSD)
	}
	if g.Median5hTokens != 25_000_000 {
		t.Fatalf("cap group Median5hTokens = %d, want 25000000", g.Median5hTokens)
	}
	if g.FirstObserved != "2026-12-03" || g.LastObserved != "2026-12-08" {
		t.Fatalf("cap group period = %s..%s, want 2026-12-03..2026-12-08", g.FirstObserved, g.LastObserved)
	}
	if g.Observed5hWindows != 3 {
		t.Fatalf("cap group Observed5hWindows = %d, want 3", g.Observed5hWindows)
	}

	// Legacy provider summary matches the group median and is NOT flagged blended.
	summary := providerSummaryByName(rl.Providers, "openai")
	if summary == nil {
		t.Fatalf("missing provider summary: %+v", rl.Providers)
	}
	if summary.BlendsGroups {
		t.Fatal("single-group provider must NOT set BlendsGroups")
	}
	if !summary.Has5hAPIUSD || math.Abs(summary.Median5hAPIUSD-50.0) > 0.01 {
		t.Fatalf("legacy Median5hAPIUSD = %v, want 50 (matches group)", summary.Median5hAPIUSD)
	}
	if summary.Median5hTokens != 25_000_000 {
		t.Fatalf("legacy Median5hTokens = %d, want 25000000 (matches group)", summary.Median5hTokens)
	}
}

// TestRateLimitForensicsCapGroupsExcludeMixedBoundary verifies that windows
// flagged MixedBoundary by #90's plan/promotion matching are excluded from all
// cap groups (they contribute no medians, counts, or period bounds), matching
// the legacy provider median behavior.
func TestRateLimitForensicsCapGroupsExcludeMixedBoundary(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Skipf("tzdata unavailable: %v", err)
	}
	cat, err := catalog.Load(filepath.Join("..", "..", "catalog", "models.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	store, err := OpenWithLocation(filepath.Join(t.TempDir(), "tokemon.db"), cat, ny)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	const acct = "openai-a96f03a9"
	if _, err := store.UpsertSubscription(ctx, Subscription{
		Label: "ChatGPT Plus", Provider: "openai", AccountLabel: acct,
		BillingMode: BillingModeSubscription, MonthlyUSD: 20, BillingDay: 1,
		StartDate: "2026-12-01", EndDate: "2026-12-10",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpsertSubscription(ctx, Subscription{
		Label: "ChatGPT Pro", Provider: "openai", AccountLabel: acct,
		BillingMode: BillingModeSubscription, MonthlyUSD: 200, BillingDay: 1,
		StartDate: "2026-12-11",
	}); err != nil {
		t.Fatal(err)
	}

	plusEnd := time.Date(2026, 12, 5, 15, 0, 0, 0, time.UTC)  // clean Plus
	mixedEnd := time.Date(2026, 12, 11, 8, 0, 0, 0, time.UTC) // crosses Dec 11 local midnight upgrade
	proEnd := time.Date(2026, 12, 12, 15, 0, 0, 0, time.UTC)  // clean Pro

	ingestContinuous5hWindowModel(t, store, "plus", acct, "gpt-5-codex", plusEnd, 10_000_000, 20.0)     // implied $40
	ingestContinuous5hWindowModel(t, store, "mixed", acct, "gpt-5-codex", mixedEnd, 100_000_000, 500.0) // implied $1000 (excluded)
	ingestContinuous5hWindowModel(t, store, "pro", acct, "gpt-5-codex", proEnd, 15_000_000, 30.0)       // implied $60

	ins, err := store.Insights(ctx, AnalyticsQuery{Period: "30d", Now: time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)})
	if err != nil {
		t.Fatal(err)
	}
	rl := ins.Forensics.RateLimits
	if rl == nil {
		t.Fatal("expected RateLimits forensics")
	}

	// Two cap groups: Plus period and Pro period. The mixed window is in NEITHER.
	if len(rl.CapGroups) != 2 {
		t.Fatalf("expected 2 cap groups (Plus + Pro), got %d: %+v", len(rl.CapGroups), rl.CapGroups)
	}
	var plusGroup, proGroup *LimitCapGroup
	for i := range rl.CapGroups {
		g := &rl.CapGroups[i]
		switch g.PlanName {
		case "ChatGPT Plus":
			plusGroup = g
		case "ChatGPT Pro":
			proGroup = g
		}
	}
	if plusGroup == nil || proGroup == nil {
		t.Fatalf("missing Plus/Pro cap groups: %+v", rl.CapGroups)
	}

	// Plus group has ONLY the clean Plus window — the mixed $1000 window is excluded.
	if plusGroup.Observed5hWindows != 1 {
		t.Fatalf("Plus group Observed5hWindows = %d, want 1 (mixed window excluded)", plusGroup.Observed5hWindows)
	}
	if !plusGroup.Has5hAPIUSD || math.Abs(plusGroup.Median5hAPIUSD-40.0) > 0.01 {
		t.Fatalf("Plus group Median5hAPIUSD = %v, want 40 (mixed $1000 excluded)", plusGroup.Median5hAPIUSD)
	}

	// Pro group has ONLY the clean Pro window.
	if proGroup.Observed5hWindows != 1 {
		t.Fatalf("Pro group Observed5hWindows = %d, want 1", proGroup.Observed5hWindows)
	}
	if !proGroup.Has5hAPIUSD || math.Abs(proGroup.Median5hAPIUSD-60.0) > 0.01 {
		t.Fatalf("Pro group Median5hAPIUSD = %v, want 60", proGroup.Median5hAPIUSD)
	}

	// No group may carry the mixed window's $1000 implied value.
	for _, g := range rl.CapGroups {
		if g.Has5hAPIUSD && g.Median5hAPIUSD > 100.0 {
			t.Fatalf("cap group %+v absorbed the mixed-boundary $1000 window", g)
		}
	}
}

// TestRateLimitForensicsCapGroupsBlendsAcrossWindowTypes verifies the
// BlendsGroups flag when a provider's cap groups are split across window
// types: Group A (Plus account) has only 5h windows and Group B (Pro account)
// has only weekly windows. The legacy provider summary still covers both
// groups, so BlendsGroups MUST be true even though neither window type alone
// has more than one group.
func TestRateLimitForensicsCapGroupsBlendsAcrossWindowTypes(t *testing.T) {
	cat, err := catalog.Load(filepath.Join("..", "..", "catalog", "models.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	store, err := Open(filepath.Join(t.TempDir(), "tokemon.db"), cat)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	const acctPlus = "openai-aaaa1111"
	const acctPro = "openai-bbbb2222"

	if _, err := store.UpsertSubscription(ctx, Subscription{
		Label: "ChatGPT Plus", Provider: "openai", AccountLabel: acctPlus,
		BillingMode: BillingModeSubscription, MonthlyUSD: 20, BillingDay: 1,
		StartDate: "2026-11-01",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpsertSubscription(ctx, Subscription{
		Label: "ChatGPT Pro", Provider: "openai", AccountLabel: acctPro,
		BillingMode: BillingModeSubscription, MonthlyUSD: 200, BillingDay: 1,
		StartDate: "2026-11-01",
	}); err != nil {
		t.Fatal(err)
	}

	// Plus account: 5h windows only.
	ingestContinuous5hWindowModel(t, store, "plus-5h", acctPlus, "gpt-5-codex",
		time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC), 5_000_000, 7.5) // implied $15

	// Pro account: weekly windows only. Subscriptions start 2026-11-01 so the
	// 7-day weekly window ending 2026-12-05 does not cross a plan boundary.
	ingestContinuousWeeklyWindow(t, store, "pro-wk", acctPro,
		time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC), 40_000_000, 100.0) // implied $250

	ins, err := store.Insights(ctx, AnalyticsQuery{Period: "30d", Now: time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)})
	if err != nil {
		t.Fatal(err)
	}
	rl := ins.Forensics.RateLimits
	if rl == nil {
		t.Fatal("expected RateLimits forensics")
	}

	// Two cap groups: Plus (5h only) and Pro (weekly only).
	if len(rl.CapGroups) != 2 {
		t.Fatalf("expected 2 cap groups, got %d: %+v", len(rl.CapGroups), rl.CapGroups)
	}
	var plusHas5h, proHasWeekly bool
	for _, g := range rl.CapGroups {
		switch g.AccountKey {
		case acctPlus:
			plusHas5h = g.Observed5hWindows > 0 && g.ObservedWeeklyWindows == 0
		case acctPro:
			proHasWeekly = g.ObservedWeeklyWindows > 0 && g.Observed5hWindows == 0
		}
	}
	if !plusHas5h || !proHasWeekly {
		t.Fatalf("expected Plus=5h-only and Pro=weekly-only groups: %+v", rl.CapGroups)
	}

	// BlendsGroups MUST be true: the provider summary covers two distinct
	// groups even though neither window type alone has more than one.
	summary := providerSummaryByName(rl.Providers, "openai")
	if summary == nil {
		t.Fatalf("missing openai provider summary: %+v", rl.Providers)
	}
	if !summary.BlendsGroups {
		t.Fatal("BlendsGroups = false, want true (Plus 5h-only + Pro weekly-only = 2 groups)")
	}
}

// TestComputeCapGroupsUnit unit-tests the grouping function directly with
// synthetic window points, covering edge cases that are expensive to set up
// end-to-end: empty model, exact-threshold share, and weekly-only groups.
func TestComputeCapGroupsUnit(t *testing.T) {
	mkPoint := func(provider, account, planID, planName, model string, share float64, date string, impliedUSD float64, impliedTok int64, mixedBoundary bool) LimitWindowPoint {
		return LimitWindowPoint{
			Provider:            provider,
			AccountKey:          account,
			PlanID:              planID,
			PlanName:            planName,
			PrimaryModel:        model,
			PrimaryModelShare:   share,
			Date:                date,
			ImpliedFull5hUSD:    impliedUSD,
			ImpliedFull5hTokens: impliedTok,
			HasAPIUSD:           impliedUSD > 0,
			MixedBoundary:       mixedBoundary,
		}
	}

	t.Run("empty model goes to mixed", func(t *testing.T) {
		groups := computeCapGroups([]LimitWindowPoint{
			mkPoint("openai", "a1", "sub-1", "Plus", "", 0, "2026-12-03", 40, 20_000_000, false),
		}, nil)
		if len(groups) != 1 || groups[0].DominantModel != "mixed" {
			t.Fatalf("empty model = %+v, want one mixed group", groups)
		}
	})

	t.Run("exact threshold share attributes to model", func(t *testing.T) {
		groups := computeCapGroups([]LimitWindowPoint{
			mkPoint("openai", "a1", "sub-1", "Plus", "gpt-5", capGroupDominantModelShare, "2026-12-03", 40, 20_000_000, false),
		}, nil)
		if len(groups) != 1 || groups[0].DominantModel != "gpt-5" {
			t.Fatalf("exact-threshold share = %+v, want gpt-5 group", groups)
		}
	})

	t.Run("just below threshold goes to mixed", func(t *testing.T) {
		groups := computeCapGroups([]LimitWindowPoint{
			mkPoint("openai", "a1", "sub-1", "Plus", "gpt-5", capGroupDominantModelShare-0.01, "2026-12-03", 40, 20_000_000, false),
		}, nil)
		if len(groups) != 1 || groups[0].DominantModel != "mixed" {
			t.Fatalf("below-threshold share = %+v, want mixed group", groups)
		}
	})

	t.Run("mixed boundary windows excluded", func(t *testing.T) {
		groups := computeCapGroups([]LimitWindowPoint{
			mkPoint("openai", "a1", "sub-1", "Plus", "gpt-5", 0.95, "2026-12-03", 40, 20_000_000, false),
			mkPoint("openai", "a1", "sub-1", "Plus", "gpt-5", 0.95, "2026-12-04", 9999, 999_000_000, true),
		}, nil)
		if len(groups) != 1 {
			t.Fatalf("expected 1 group, got %d: %+v", len(groups), groups)
		}
		if groups[0].Observed5hWindows != 1 || math.Abs(groups[0].Median5hAPIUSD-40.0) > 0.01 {
			t.Fatalf("mixed-boundary window leaked into group: %+v", groups[0])
		}
		if groups[0].LastObserved != "2026-12-03" {
			t.Fatalf("mixed-boundary window leaked into period bounds: %+v", groups[0])
		}
	})

	t.Run("weekly windows form weekly medians on same group", func(t *testing.T) {
		fiveHour := mkPoint("openai", "a1", "sub-1", "Plus", "gpt-5", 0.95, "2026-12-03", 40, 20_000_000, false)
		weekly := mkPoint("openai", "a1", "sub-1", "Plus", "gpt-5", 0.95, "2026-12-05", 200, 100_000_000, false)
		groups := computeCapGroups([]LimitWindowPoint{fiveHour}, []LimitWindowPoint{weekly})
		if len(groups) != 1 {
			t.Fatalf("expected 1 merged group, got %d: %+v", len(groups), groups)
		}
		g := groups[0]
		if g.Observed5hWindows != 1 || g.ObservedWeeklyWindows != 1 {
			t.Fatalf("window counts = %d 5h / %d wk, want 1/1", g.Observed5hWindows, g.ObservedWeeklyWindows)
		}
		if !g.Has5hAPIUSD || math.Abs(g.Median5hAPIUSD-40.0) > 0.01 {
			t.Fatalf("Median5hAPIUSD = %v, want 40", g.Median5hAPIUSD)
		}
		if !g.HasWeeklyAPIUSD || math.Abs(g.MedianWeeklyAPIUSD-200.0) > 0.01 {
			t.Fatalf("MedianWeeklyAPIUSD = %v, want 200", g.MedianWeeklyAPIUSD)
		}
		if g.FirstObserved != "2026-12-03" || g.LastObserved != "2026-12-05" {
			t.Fatalf("period = %s..%s, want 2026-12-03..2026-12-05", g.FirstObserved, g.LastObserved)
		}
	})

	t.Run("same account different plans never share a group", func(t *testing.T) {
		groups := computeCapGroups([]LimitWindowPoint{
			mkPoint("openai", "a1", "sub-plus", "Plus", "gpt-5", 0.95, "2026-12-03", 40, 20_000_000, false),
			mkPoint("openai", "a1", "sub-pro", "Pro", "gpt-5", 0.95, "2026-12-12", 600, 300_000_000, false),
		}, nil)
		if len(groups) != 2 {
			t.Fatalf("expected 2 plan groups, got %d: %+v", len(groups), groups)
		}
	})

	t.Run("unknown plan preserved as empty not fabricated", func(t *testing.T) {
		groups := computeCapGroups([]LimitWindowPoint{
			mkPoint("openai", "a1", "", "", "gpt-5", 0.95, "2026-12-03", 40, 20_000_000, false),
		}, nil)
		if len(groups) != 1 {
			t.Fatalf("expected 1 group, got %d", len(groups))
		}
		if groups[0].PlanID != "" || groups[0].PlanName != "" {
			t.Fatalf("unknown plan fabricated: %+v", groups[0])
		}
	})

	t.Run("empty input yields no groups", func(t *testing.T) {
		if groups := computeCapGroups(nil, nil); len(groups) != 0 {
			t.Fatalf("empty input = %+v, want no groups", groups)
		}
	})

	t.Run("unknown model with full share goes to mixed", func(t *testing.T) {
		// Upstream normalizes empty model strings to "unknown"; a window whose
		// events all lack a model gets PrimaryModel="unknown" at share 1.0 and
		// must land in "mixed", not form an "unknown" cap group.
		groups := computeCapGroups([]LimitWindowPoint{
			mkPoint("openai", "a1", "sub-1", "Plus", "unknown", 1.0, "2026-12-03", 40, 20_000_000, false),
		}, nil)
		if len(groups) != 1 || groups[0].DominantModel != "mixed" {
			t.Fatalf("unknown model = %+v, want one mixed group", groups)
		}
	})

	t.Run("placeholder model goes to mixed", func(t *testing.T) {
		groups := computeCapGroups([]LimitWindowPoint{
			mkPoint("openai", "a1", "sub-1", "Plus", "<unknown>", 1.0, "2026-12-03", 40, 20_000_000, false),
		}, nil)
		if len(groups) != 1 || groups[0].DominantModel != "mixed" {
			t.Fatalf("placeholder model = %+v, want one mixed group", groups)
		}
	})

	t.Run("same PlanID with different PlanType merges into one group", func(t *testing.T) {
		// When a subscription matched (PlanID != ""), the subscription ID is
		// the authoritative plan identity. Telemetry-reported plan_type strings
		// vary across sources and must not split one subscription into groups.
		p1 := mkPoint("openai", "a1", "sub-pro", "Pro", "gpt-5", 0.95, "2026-12-03", 40, 20_000_000, false)
		p1.PlanType = "pro"
		p2 := mkPoint("openai", "a1", "sub-pro", "Pro", "gpt-5", 0.95, "2026-12-04", 60, 30_000_000, false)
		p2.PlanType = "plus" // stale plan_type from a different telemetry source
		groups := computeCapGroups([]LimitWindowPoint{p1, p2}, nil)
		if len(groups) != 1 {
			t.Fatalf("same PlanID with different PlanType = %d groups, want 1: %+v", len(groups), groups)
		}
		if groups[0].Observed5hWindows != 2 {
			t.Fatalf("merged group Observed5hWindows = %d, want 2", groups[0].Observed5hWindows)
		}
		if !groups[0].Has5hAPIUSD || math.Abs(groups[0].Median5hAPIUSD-50.0) > 0.01 {
			t.Fatalf("merged group Median5hAPIUSD = %v, want 50 (median of 40, 60)", groups[0].Median5hAPIUSD)
		}
	})

	t.Run("different PlanType without PlanID stays in separate groups", func(t *testing.T) {
		// Neighboring valid case: when no subscription matched (PlanID == ""),
		// plan_type is the only plan signal and MUST differentiate groups.
		p1 := mkPoint("openai", "a1", "", "", "gpt-5", 0.95, "2026-12-03", 40, 20_000_000, false)
		p1.PlanType = "plus"
		p2 := mkPoint("openai", "a1", "", "", "gpt-5", 0.95, "2026-12-04", 60, 30_000_000, false)
		p2.PlanType = "pro"
		groups := computeCapGroups([]LimitWindowPoint{p1, p2}, nil)
		if len(groups) != 2 {
			t.Fatalf("different PlanType without PlanID = %d groups, want 2: %+v", len(groups), groups)
		}
	})
}
