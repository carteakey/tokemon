package database

import (
	"context"
	"math"
	"path/filepath"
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
			AccountKey: "anthropic-7683f964", Provider: "anthropic", Model: "claude-sonnet-4-6", Tool: "claude-code",
			InputTokens: usage.Int64(9_000_000), OutputTokens: usage.Int64(1_000_000), TotalTokens: usage.Int64(10_000_000),
			Cost: usage.Float64(18.0), TokenAccuracy: usage.AccuracyReported,
			Source: usage.Source{Adapter: "claude-code", AdapterVersion: "0.2.0"},
		},
		{
			SchemaVersion: usage.SchemaVersion, EventID: "rl-ev-claude-week-extra",
			Timestamp: cWeekHit.Add(-2 * 24 * time.Hour), MachineID: "m2", SessionID: "s4",
			AccountKey: "anthropic-7683f964", Provider: "anthropic", Model: "claude-opus-4-6", Tool: "claude-code",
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
			SampleID:               usage.DeterministicRateLimitID("m1", "codex-rollout", "openai", "openai-a96f03a9", "codex", w1Start.Add(5*time.Minute).Format(time.RFC3339Nano), "1"),
			ObservedAt:             w1Start.Add(5 * time.Minute),
			MachineID:              "m1", Provider: "openai", AccountKey: "openai-a96f03a9", Tool: "codex", Model: "gpt-5",
			LimitID:                "codex", PlanType: "plus",
			PrimaryWindowMinutes:   300, PrimaryUsedPercent: &p2, PrimaryResetsAt: &w1Reset,
			SecondaryWindowMinutes: 10080, SecondaryUsedPercent: &s57, SecondaryResetsAt: &w1WeekReset,
			Source:                 "codex-rollout",
		},
		{
			SampleID:               usage.DeterministicRateLimitID("m1", "codex-rollout", "openai", "openai-a96f03a9", "codex", w1Start.Add(45*time.Minute).Format(time.RFC3339Nano), "2"),
			ObservedAt:             w1Start.Add(45 * time.Minute),
			MachineID:              "m1", Provider: "openai", AccountKey: "openai-a96f03a9", Tool: "codex", Model: "gpt-5",
			LimitID:                "codex", PlanType: "plus",
			PrimaryWindowMinutes:   300, PrimaryUsedPercent: &p100, PrimaryResetsAt: &w1ResetJitter,
			SecondaryWindowMinutes: 10080, SecondaryUsedPercent: &s72, SecondaryResetsAt: &w1WeekReset,
			IsHit:                  true, HitWindow: "5h", Source: "codex-rollout",
		},
		{
			SampleID:               usage.DeterministicRateLimitID("m1", "codex-rollout", "openai", "openai-a96f03a9", "codex", w2Start.Add(5*time.Minute).Format(time.RFC3339Nano), "3"),
			ObservedAt:             w2Start.Add(5 * time.Minute),
			MachineID:              "m1", Provider: "openai", AccountKey: "openai-a96f03a9", Tool: "codex", Model: "gpt-5-mini",
			LimitID:                "codex", PlanType: "plus",
			PrimaryWindowMinutes:   300, PrimaryUsedPercent: &p0, PrimaryResetsAt: &w2Reset,
			SecondaryWindowMinutes: 10080, SecondaryUsedPercent: &s72, SecondaryResetsAt: &w1WeekReset,
			Source:                 "codex-rollout",
		},
		{
			SampleID:               usage.DeterministicRateLimitID("m1", "codex-rollout", "openai", "openai-a96f03a9", "codex", w2Start.Add(45*time.Minute).Format(time.RFC3339Nano), "4"),
			ObservedAt:             w2Start.Add(45 * time.Minute),
			MachineID:              "m1", Provider: "openai", AccountKey: "openai-a96f03a9", Tool: "codex", Model: "gpt-5-mini",
			LimitID:                "codex", PlanType: "plus",
			PrimaryWindowMinutes:   300, PrimaryUsedPercent: &p50, PrimaryResetsAt: &w2Reset,
			SecondaryWindowMinutes: 10080, SecondaryUsedPercent: &s80, SecondaryResetsAt: &w1WeekReset,
			Source:                 "codex-rollout",
		},
		{
			SampleID:             usage.DeterministicRateLimitID("m2", "claude-transcript", "anthropic", "anthropic-7683f964", "claude", cHit.Format(time.RFC3339Nano), "5h"),
			ObservedAt:           cHit,
			MachineID:            "m2", Provider: "anthropic", AccountKey: "anthropic-7683f964", Tool: "claude-code",
			LimitID:              "claude",
			PrimaryWindowMinutes: 300, PrimaryUsedPercent: &p100, PrimaryResetsAt: &cReset5h,
			IsHit:                true, HitWindow: "5h", Source: "claude-transcript",
		},
		{
			SampleID:               usage.DeterministicRateLimitID("m2", "claude-transcript", "anthropic", "anthropic-7683f964", "claude", cWeekHit.Format(time.RFC3339Nano), "wk"),
			ObservedAt:             cWeekHit,
			MachineID:              "m2", Provider: "anthropic", AccountKey: "anthropic-7683f964", Tool: "claude-code",
			LimitID:                "claude",
			SecondaryWindowMinutes: 10080, SecondaryUsedPercent: &p100, SecondaryResetsAt: &cWeekReset,
			IsHit:                  true, HitWindow: "weekly", Source: "claude-transcript",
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
	acct := "google-a5e9dbc3"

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
			SampleID:             usage.DeterministicRateLimitID("kpc", "antigravity-log", "google", acct, "gemini", hit5hAt.Format(time.RFC3339Nano), "5h"),
			ObservedAt:           hit5hAt,
			MachineID:            "kpc", Provider: "google", AccountKey: acct, Tool: "antigravity", LimitID: "gemini",
			PrimaryWindowMinutes: 300, PrimaryUsedPercent: &p100, PrimaryResetsAt: &hit5hReset,
			IsHit:                true, HitWindow: "5h", Source: "antigravity-log",
		},
		{
			SampleID:               usage.DeterministicRateLimitID("m1", "antigravity-cli", "google", acct, "gemini", liveStart.Add(10*time.Minute).Format(time.RFC3339Nano), "1"),
			ObservedAt:             liveStart.Add(10 * time.Minute),
			MachineID:              "m1", Provider: "google", AccountKey: acct, Tool: "antigravity", LimitID: "gemini",
			PrimaryWindowMinutes:   300, PrimaryUsedPercent: &p20, PrimaryResetsAt: &liveReset5h,
			SecondaryWindowMinutes: 10080, SecondaryUsedPercent: &s40, SecondaryResetsAt: &liveReset7d,
			Source:                 "antigravity-cli",
		},
		{
			SampleID:               usage.DeterministicRateLimitID("m1", "antigravity-cli", "google", acct, "gemini", liveStart.Add(50*time.Minute).Format(time.RFC3339Nano), "2"),
			ObservedAt:             liveStart.Add(50 * time.Minute),
			MachineID:              "m1", Provider: "google", AccountKey: acct, Tool: "antigravity", LimitID: "gemini",
			PrimaryWindowMinutes:   300, PrimaryUsedPercent: &p70, PrimaryResetsAt: &liveReset5h,
			SecondaryWindowMinutes: 10080, SecondaryUsedPercent: &s53, SecondaryResetsAt: &liveReset7d,
			Source:                 "antigravity-cli",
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
