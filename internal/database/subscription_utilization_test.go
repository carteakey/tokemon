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

func almostEqualUtil(a, b, tol float64) bool {
	return math.Abs(a-b) <= tol
}

func TestSubscriptionUtilizationContinuousAndAutoReset(t *testing.T) {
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
	// Tuesday 2026-12-08 14:30 UTC
	now := time.Date(2026, 12, 8, 14, 30, 0, 0, time.UTC)

	claudeSub, err := store.UpsertSubscription(ctx, Subscription{
		Label:        "Claude Max",
		Provider:     "anthropic",
		AccountLabel: "anthropic-7683f964",
		BillingMode:  BillingModeSubscription,
		MonthlyUSD:   200,
		BillingDay:   1,
		StartDate:    "2026-11-01",
	})
	if err != nil {
		t.Fatal(err)
	}
	codexSub, err := store.UpsertSubscription(ctx, Subscription{
		Label:        "ChatGPT Pro",
		Provider:     "openai",
		AccountLabel: "openai-a96f03a9",
		BillingMode:  BillingModeSubscription,
		MonthlyUSD:   200,
		BillingDay:   1,
		StartDate:    "2026-11-01",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Claude 5h window: 11:00 -> 16:00 (live at now=14:30), hit at 14:15 with claude-statusline
	// plus duplicate claude-transcript hit for the same reset cluster.
	c5hStart := time.Date(2026, 12, 8, 11, 0, 0, 0, time.UTC)
	c5hReset := c5hStart.Add(5 * time.Hour).Unix()
	c7dReset := time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC).Unix()

	// Codex 5h window: 09:00 -> 14:00 (already passed by now=14:30!), weekly still active until Dec 12.
	o5hStart := time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC)
	o5hReset := o5hStart.Add(5 * time.Hour).Unix()
	o7dReset := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC).Unix()

	events := []usage.Event{
		{
			SchemaVersion: usage.SchemaVersion, EventID: "u-claude-1",
			Timestamp: c5hStart.Add(30 * time.Minute), MachineID: "m1", SessionID: "sc1",
			AccountKey: "anthropic-7683f964", Provider: "anthropic", Model: "claude-sonnet-4-6", Tool: "claude-code",
			InputTokens: usage.Int64(5_000_000), OutputTokens: usage.Int64(500_000), TotalTokens: usage.Int64(5_500_000),
			Cost: usage.Float64(20.0), TokenAccuracy: usage.AccuracyReported,
			Source: usage.Source{Adapter: "claude-code", AdapterVersion: "1.0"},
		},
		{
			SchemaVersion: usage.SchemaVersion, EventID: "u-claude-2",
			Timestamp: c5hStart.Add(3 * time.Hour), MachineID: "m1", SessionID: "sc1",
			AccountKey: "anthropic-7683f964", Provider: "anthropic", Model: "claude-sonnet-4-6", Tool: "claude-code",
			InputTokens: usage.Int64(5_000_000), OutputTokens: usage.Int64(500_000), TotalTokens: usage.Int64(5_500_000),
			Cost: usage.Float64(20.0), TokenAccuracy: usage.AccuracyReported,
			Source: usage.Source{Adapter: "claude-code", AdapterVersion: "1.0"},
		},
		{
			SchemaVersion: usage.SchemaVersion, EventID: "u-codex-1",
			Timestamp: o5hStart.Add(45 * time.Minute), MachineID: "m1", SessionID: "so1",
			AccountKey: "openai-a96f03a9", Provider: "openai", Model: "gpt-5", Tool: "codex",
			InputTokens: usage.Int64(9_000_000), OutputTokens: usage.Int64(1_000_000), TotalTokens: usage.Int64(10_000_000),
			Cost: usage.Float64(30.0), TokenAccuracy: usage.AccuracyReported,
			Source: usage.Source{Adapter: "codex", AdapterVersion: "1.0"},
		},
	}
	if _, err := store.Ingest(ctx, events); err != nil {
		t.Fatal(err)
	}

	cp10, cp100, cs5, cs25 := 10.0, 100.0, 5.0, 25.0
	op0, op60, os40 := 0.0, 60.0, 40.0
	samples := []usage.RateLimitSample{
		{
			SampleID:   usage.DeterministicRateLimitID("m1", "claude-statusline", "anthropic", "anthropic-7683f964", "claude-code", c5hStart.Add(15*time.Minute).Format(time.RFC3339Nano), "1"),
			ObservedAt: c5hStart.Add(15 * time.Minute),
			MachineID:  "m1", Provider: "anthropic", AccountKey: "anthropic-7683f964", Tool: "claude-code",
			LimitID: "claude", PrimaryWindowMinutes: 300, PrimaryUsedPercent: &cp10, PrimaryResetsAt: &c5hReset,
			SecondaryWindowMinutes: 10080, SecondaryUsedPercent: &cs5, SecondaryResetsAt: &c7dReset,
			Source: "claude-statusline",
		},
		{
			// claude-statusline hit sample must stay in continuous path and deduplicate claude-transcript below.
			SampleID:   usage.DeterministicRateLimitID("m1", "claude-statusline", "anthropic", "anthropic-7683f964", "claude-code", c5hStart.Add(3*time.Hour+10*time.Minute).Format(time.RFC3339Nano), "2"),
			ObservedAt: c5hStart.Add(3*time.Hour + 10*time.Minute),
			MachineID:  "m1", Provider: "anthropic", AccountKey: "anthropic-7683f964", Tool: "claude-code",
			LimitID: "claude", PrimaryWindowMinutes: 300, PrimaryUsedPercent: &cp100, PrimaryResetsAt: &c5hReset,
			SecondaryWindowMinutes: 10080, SecondaryUsedPercent: &cs25, SecondaryResetsAt: &c7dReset,
			IsHit: true, HitWindow: "5h", Source: "claude-statusline",
		},
		{
			// Duplicate claude-transcript hit for same reset cluster.
			SampleID:   usage.DeterministicRateLimitID("m1", "claude-transcript", "anthropic", "anthropic-7683f964", "claude-code", c5hStart.Add(3*time.Hour+12*time.Minute).Format(time.RFC3339Nano), "dup"),
			ObservedAt: c5hStart.Add(3*time.Hour + 12*time.Minute),
			MachineID:  "m1", Provider: "anthropic", AccountKey: "anthropic-7683f964", Tool: "claude-code",
			LimitID: "claude", PrimaryWindowMinutes: 300, PrimaryResetsAt: &c5hReset,
			IsHit: true, HitWindow: "5h", Source: "claude-transcript",
		},
		{
			SampleID:   usage.DeterministicRateLimitID("m1", "codex-rollout", "openai", "openai-a96f03a9", "codex", o5hStart.Add(10*time.Minute).Format(time.RFC3339Nano), "1"),
			ObservedAt: o5hStart.Add(10 * time.Minute),
			MachineID:  "m1", Provider: "openai", AccountKey: "openai-a96f03a9", Tool: "codex",
			LimitID: "codex", PlanType: "pro",
			PrimaryWindowMinutes: 300, PrimaryUsedPercent: &op0, PrimaryResetsAt: &o5hReset,
			SecondaryWindowMinutes: 10080, SecondaryUsedPercent: &os40, SecondaryResetsAt: &o7dReset,
			Source: "codex-rollout",
		},
		{
			SampleID:   usage.DeterministicRateLimitID("m1", "codex-rollout", "openai", "openai-a96f03a9", "codex", o5hStart.Add(55*time.Minute).Format(time.RFC3339Nano), "2"),
			ObservedAt: o5hStart.Add(55 * time.Minute),
			MachineID:  "m1", Provider: "openai", AccountKey: "openai-a96f03a9", Tool: "codex",
			LimitID: "codex", PlanType: "pro",
			PrimaryWindowMinutes: 300, PrimaryUsedPercent: &op60, PrimaryResetsAt: &o5hReset,
			SecondaryWindowMinutes: 10080, SecondaryUsedPercent: &os40, SecondaryResetsAt: &o7dReset,
			Source: "codex-rollout",
		},
	}
	if _, err := store.IngestRateLimits(ctx, samples); err != nil {
		t.Fatal(err)
	}

	ins, err := store.Insights(ctx, AnalyticsQuery{Period: "30d", Now: now})
	if err != nil {
		t.Fatal(err)
	}
	if ins.Forensics == nil {
		t.Fatal("expected non-nil Forensics")
	}

	// Verify RateLimitForensics recognized claude-statusline as continuous and deduplicated claude-transcript.
	if ins.Forensics.RateLimits == nil {
		t.Fatal("expected RateLimits")
	}
	var anthSummary *ProviderLimitSummary
	for i := range ins.Forensics.RateLimits.Providers {
		if ins.Forensics.RateLimits.Providers[i].Provider == "anthropic" {
			anthSummary = &ins.Forensics.RateLimits.Providers[i]
		}
	}
	if anthSummary == nil || anthSummary.Hits5h != 1 || anthSummary.Basis != "Continuous 5h & weekly % telemetry" {
		t.Fatalf("unexpected anthropic RateLimit summary: %+v", anthSummary)
	}

	bySub := make(map[string]SubscriptionUtilization)
	for _, u := range ins.Forensics.SubscriptionUtilization {
		bySub[u.SubscriptionID] = u
	}

	claudeUtil, ok := bySub[claudeSub.ID]
	if !ok {
		t.Fatalf("missing claude subscription utilization: %+v", ins.Forensics.SubscriptionUtilization)
	}
	if claudeUtil.QuotaBasis != "reported" || claudeUtil.Live5h == nil || claudeUtil.Live7d == nil {
		t.Fatalf("unexpected claudeUtil: %+v", claudeUtil)
	}
	if claudeUtil.Live5h.Basis != "reported" || claudeUtil.Live5h.ResetPassed || !almostEqualUtil(claudeUtil.Live5h.UsedPct, 100, 0.01) || !almostEqualUtil(claudeUtil.Live5h.AvailablePct, 0, 0.01) {
		t.Fatalf("unexpected claude Live5h: %+v", claudeUtil.Live5h)
	}
	if claudeUtil.Live5h.UsedTokens != 11_000_000 || !almostEqualUtil(claudeUtil.Live5h.UsedAPIUSD, 40.0, 0.01) {
		t.Fatalf("unexpected claude Live5h usage: %+v", claudeUtil.Live5h)
	}
	if !claudeUtil.Live5h.HasCapUSD || !almostEqualUtil(claudeUtil.Live5h.ImpliedCapUSD, 40.0, 0.5) {
		t.Fatalf("unexpected claude Live5h cap: %+v", claudeUtil.Live5h)
	}
	if claudeUtil.Live7d.Basis != "reported" || !almostEqualUtil(claudeUtil.Live7d.UsedPct, 25, 0.01) || !almostEqualUtil(claudeUtil.Live7d.AvailablePct, 75, 0.01) {
		t.Fatalf("unexpected claude Live7d: %+v", claudeUtil.Live7d)
	}
	if len(claudeUtil.Weeks) != 1 || claudeUtil.Weeks[0].Hits5h != 1 || !almostEqualUtil(claudeUtil.Weeks[0].WeeklyUsedPct, 25, 0.01) {
		t.Fatalf("unexpected claude Weeks: %+v", claudeUtil.Weeks)
	}

	codexUtil, ok := bySub[codexSub.ID]
	if !ok {
		t.Fatalf("missing codex subscription utilization")
	}
	// o5hReset is 14:00, now is 14:30 -> auto-reset rollover must report 0% used / 100% available.
	if codexUtil.Live5h == nil || !codexUtil.Live5h.ResetPassed || codexUtil.Live5h.UsedPct != 0 || codexUtil.Live5h.AvailablePct != 100 {
		t.Fatalf("expected codex Live5h reset rollover, got %+v", codexUtil.Live5h)
	}
	if !codexUtil.Live5h.HasCapUSD || !almostEqualUtil(codexUtil.Live5h.ImpliedCapUSD, 50.0, 0.5) || !almostEqualUtil(codexUtil.Live5h.ImpliedAvailableUSD, 50.0, 0.5) {
		t.Fatalf("expected codex Live5h cap $50 and available $50 after reset, got %+v", codexUtil.Live5h)
	}
	if codexUtil.Live7d == nil || codexUtil.Live7d.ResetPassed || !almostEqualUtil(codexUtil.Live7d.UsedPct, 40, 0.01) || !almostEqualUtil(codexUtil.Live7d.AvailablePct, 60, 0.01) {
		t.Fatalf("unexpected codex Live7d: %+v", codexUtil.Live7d)
	}
}

func TestSubscriptionUtilizationMultiAccountIsolation(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "tokemon.db"), catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	now := time.Date(2026, 12, 8, 16, 0, 0, 0, time.UTC)

	subA, err := store.UpsertSubscription(ctx, Subscription{
		Label:        "Google Pro A",
		Provider:     "google",
		AccountLabel: "google-a5e9dbc3",
		BillingMode:  BillingModeSubscription,
		MonthlyUSD:   20,
		StartDate:    "2026-11-01",
	})
	if err != nil {
		t.Fatal(err)
	}

	wStart := now.Add(-2 * time.Hour)
	resA := now.Add(3 * time.Hour).Unix()
	resB := now.Add(4 * time.Hour).Unix()
	res7dA := now.Add(5 * 24 * time.Hour).Unix()
	res7dB := now.Add(6 * 24 * time.Hour).Unix()

	events := []usage.Event{
		{
			SchemaVersion: usage.SchemaVersion, EventID: "g-a-1",
			Timestamp: wStart.Add(30 * time.Minute), MachineID: "m1", SessionID: "sa1",
			AccountKey: "google-a5e9dbc3", Provider: "google", Model: "gemini-4-neon", Tool: "antigravity",
			TotalTokens: usage.Int64(1_000_000), Cost: usage.Float64(10.0),
			TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "antigravity", AdapterVersion: "0.3.0"},
		},
		{
			SchemaVersion: usage.SchemaVersion, EventID: "g-b-1",
			Timestamp: wStart.Add(75 * time.Minute), MachineID: "m1", SessionID: "sb1",
			AccountKey: "google-a77452a8", Provider: "google", Model: "gemini-4-neon", Tool: "antigravity",
			TotalTokens: usage.Int64(4_000_000), Cost: usage.Float64(50.0),
			TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "antigravity", AdapterVersion: "0.3.0"},
		},
	}
	if _, err := store.Ingest(ctx, events); err != nil {
		t.Fatal(err)
	}

	pa0, pa50, sa20 := 0.0, 50.0, 20.0
	pb0, pb25, sb10 := 0.0, 25.0, 10.0
	samples := []usage.RateLimitSample{
		{
			SampleID:   usage.DeterministicRateLimitID("m1", "antigravity-cli", "google", "google-a5e9dbc3", "gemini", wStart.Add(5*time.Minute).Format(time.RFC3339Nano), "a1"),
			ObservedAt: wStart.Add(5 * time.Minute),
			MachineID:  "m1", Provider: "google", AccountKey: "google-a5e9dbc3", Tool: "antigravity", LimitID: "gemini",
			PrimaryWindowMinutes: 300, PrimaryUsedPercent: &pa0, PrimaryResetsAt: &resA,
			SecondaryWindowMinutes: 10080, SecondaryUsedPercent: &sa20, SecondaryResetsAt: &res7dA,
			Source: "antigravity-cli",
		},
		{
			SampleID:   usage.DeterministicRateLimitID("m1", "antigravity-cli", "google", "google-a5e9dbc3", "gemini", wStart.Add(45*time.Minute).Format(time.RFC3339Nano), "a2"),
			ObservedAt: wStart.Add(45 * time.Minute),
			MachineID:  "m1", Provider: "google", AccountKey: "google-a5e9dbc3", Tool: "antigravity", LimitID: "gemini",
			PrimaryWindowMinutes: 300, PrimaryUsedPercent: &pa50, PrimaryResetsAt: &resA,
			SecondaryWindowMinutes: 10080, SecondaryUsedPercent: &sa20, SecondaryResetsAt: &res7dA,
			Source: "antigravity-cli",
		},
		{
			SampleID:   usage.DeterministicRateLimitID("m1", "antigravity-cli", "google", "google-a77452a8", "gemini", wStart.Add(65*time.Minute).Format(time.RFC3339Nano), "b1"),
			ObservedAt: wStart.Add(65 * time.Minute),
			MachineID:  "m1", Provider: "google", AccountKey: "google-a77452a8", Tool: "antigravity", LimitID: "gemini",
			PrimaryWindowMinutes: 300, PrimaryUsedPercent: &pb0, PrimaryResetsAt: &resB,
			SecondaryWindowMinutes: 10080, SecondaryUsedPercent: &sb10, SecondaryResetsAt: &res7dB,
			Source: "antigravity-cli",
		},
		{
			SampleID:   usage.DeterministicRateLimitID("m1", "antigravity-cli", "google", "google-a77452a8", "gemini", wStart.Add(90*time.Minute).Format(time.RFC3339Nano), "b2"),
			ObservedAt: wStart.Add(90 * time.Minute),
			MachineID:  "m1", Provider: "google", AccountKey: "google-a77452a8", Tool: "antigravity", LimitID: "gemini",
			PrimaryWindowMinutes: 300, PrimaryUsedPercent: &pb25, PrimaryResetsAt: &resB,
			SecondaryWindowMinutes: 10080, SecondaryUsedPercent: &sb10, SecondaryResetsAt: &res7dB,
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
	byKey := make(map[string]SubscriptionUtilization)
	for _, u := range ins.Forensics.SubscriptionUtilization {
		byKey[u.Key] = u
	}
	if len(byKey) != 2 {
		t.Fatalf("expected 2 isolated Google entries, got %d: %+v", len(byKey), ins.Forensics.SubscriptionUtilization)
	}

	uA := byKey["sub:"+subA.ID]
	uB := byKey["acct:google-a77452a8"]
	if !uA.Tracked || uB.Tracked {
		t.Fatalf("expected uA tracked and uB untracked: uA=%+v uB=%+v", uA.Tracked, uB.Tracked)
	}
	// A: $10 at 50% -> $20 implied 5h cap. B: $50 at 25% -> $200 implied 5h cap.
	if !almostEqualUtil(uA.Live5h.UsedPct, 50, 0.01) || !almostEqualUtil(uA.Live5h.ImpliedCapUSD, 20.0, 0.5) {
		t.Fatalf("uA Live5h contaminated: %+v", uA.Live5h)
	}
	if !almostEqualUtil(uB.Live5h.UsedPct, 25, 0.01) || !almostEqualUtil(uB.Live5h.ImpliedCapUSD, 200.0, 0.5) {
		t.Fatalf("uB Live5h contaminated: %+v", uB.Live5h)
	}
	if !almostEqualUtil(uA.Live7d.UsedPct, 20, 0.01) || !almostEqualUtil(uB.Live7d.UsedPct, 10, 0.01) {
		t.Fatalf("Live7d mixed across accounts: uA=%+v uB=%+v", uA.Live7d, uB.Live7d)
	}
}

func TestSubscriptionUtilizationBasisModesAndIdleSubscription(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "tokemon.db"), catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	// Wednesday 2026-12-09 12:00 UTC (current ISO week: Mon 2026-12-07 .. Sun 2026-12-13)
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	nextMonday := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)

	// 1. Hit-calibrated Anthropic subscription (claude-transcript 5h + 7d hit boundaries).
	hitSub, err := store.UpsertSubscription(ctx, Subscription{
		Label:        "Claude Pro Hit",
		Provider:     "anthropic",
		AccountLabel: "acct-hit",
		BillingMode:  BillingModeSubscription,
		MonthlyUSD:   20,
		StartDate:    "2026-11-01",
	})
	if err != nil {
		t.Fatal(err)
	}
	// 2. Configured manual weekly budget subscription (Z.ai).
	zaiSub, err := store.UpsertSubscription(ctx, Subscription{
		Label:              "Z.ai Coding",
		Provider:           "zai",
		BillingMode:        BillingModeSubscription,
		MonthlyUSD:         30,
		WeeklyBudgetUSD:    25.0,
		WeeklyBudgetTokens: 10_000_000,
		StartDate:          "2026-11-01",
	})
	if err != nil {
		t.Fatal(err)
	}
	// 3. Idle active subscription with 0 events in window.
	idleSub, err := store.UpsertSubscription(ctx, Subscription{
		Label:           "Mistral Idle",
		Provider:        "mistral",
		BillingMode:     BillingModeSubscription,
		MonthlyUSD:      15,
		WeeklyBudgetUSD: 20,
		StartDate:       "2026-12-01",
	})
	if err != nil {
		t.Fatal(err)
	}
	// 4. Ended subscription outside activity.
	endedSub, err := store.UpsertSubscription(ctx, Subscription{
		Label:       "Old Ended",
		Provider:    "cohere",
		BillingMode: BillingModeSubscription,
		MonthlyUSD:  10,
		StartDate:   "2026-11-10",
		EndDate:     "2026-11-20",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Historical 5h + 7d hit boundaries from Nov 25 / Nov 28 (inside 30d window).
	hit5hTime := time.Date(2026, 11, 25, 15, 0, 0, 0, time.UTC)
	hit5hReset := hit5hTime.Add(2 * time.Hour).Unix()
	hit7dTime := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	hit7dReset := hit7dTime.Add(24 * time.Hour).Unix()

	events := []usage.Event{
		{
			SchemaVersion: usage.SchemaVersion, EventID: "hit-ev-1",
			Timestamp: hit5hTime.Add(-1 * time.Hour), MachineID: "m1", SessionID: "sh1",
			AccountKey: "acct-hit", Provider: "anthropic", Model: "claude-sonnet-4-6", Tool: "claude-code",
			TotalTokens: usage.Int64(2_000_000), Cost: usage.Float64(15.0),
			TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "claude-code", AdapterVersion: "1.0"},
		},
		{
			SchemaVersion: usage.SchemaVersion, EventID: "hit-ev-2",
			Timestamp: hit7dTime.Add(-2 * 24 * time.Hour), MachineID: "m1", SessionID: "sh2",
			AccountKey: "acct-hit", Provider: "anthropic", Model: "claude-opus-4-6", Tool: "claude-code",
			TotalTokens: usage.Int64(5_000_000), Cost: usage.Float64(60.0),
			TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "claude-code", AdapterVersion: "1.0"},
		},
		{
			SchemaVersion: usage.SchemaVersion, EventID: "hit-ev-cur",
			Timestamp: now.Add(-1 * time.Hour), MachineID: "m1", SessionID: "sh3",
			AccountKey: "acct-hit", Provider: "anthropic", Model: "claude-sonnet-4-6", Tool: "claude-code",
			TotalTokens: usage.Int64(500_000), Cost: usage.Float64(7.5),
			TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "claude-code", AdapterVersion: "1.0"},
		},
		{
			SchemaVersion: usage.SchemaVersion, EventID: "zai-ev-1",
			Timestamp: now.Add(-2 * time.Hour), MachineID: "m1", SessionID: "sz1",
			Provider: "zai", Model: "glm-5", Tool: "opencode",
			TotalTokens: usage.Int64(2_500_000), Cost: usage.Float64(10.0),
			TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "opencode", AdapterVersion: "1.0"},
		},
		{
			// Untracked opencode-go with no telemetry and no budget -> "unknown".
			SchemaVersion: usage.SchemaVersion, EventID: "ogo-ev-1",
			Timestamp: now.Add(-3 * time.Hour), MachineID: "m1", SessionID: "so1",
			Provider: "opencode-go", Model: "glm-5", Tool: "opencode",
			TotalTokens: usage.Int64(800_000), Cost: usage.Float64(4.0),
			TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "opencode", AdapterVersion: "1.0"},
		},
	}
	if _, err := store.Ingest(ctx, events); err != nil {
		t.Fatal(err)
	}
	if _, err := store.IngestRateLimits(ctx, []usage.RateLimitSample{
		{
			SampleID:   usage.DeterministicRateLimitID("m1", "claude-transcript", "anthropic", "acct-hit", "claude-code", hit5hTime.Format(time.RFC3339Nano), "5h"),
			ObservedAt: hit5hTime,
			MachineID:  "m1", Provider: "anthropic", AccountKey: "acct-hit", Tool: "claude-code", LimitID: "claude",
			PrimaryWindowMinutes: 300, PrimaryResetsAt: &hit5hReset,
			IsHit: true, HitWindow: "5h", Source: "claude-transcript",
		},
		{
			SampleID:   usage.DeterministicRateLimitID("m1", "claude-transcript", "anthropic", "acct-hit", "claude-code", hit7dTime.Format(time.RFC3339Nano), "7d"),
			ObservedAt: hit7dTime,
			MachineID:  "m1", Provider: "anthropic", AccountKey: "acct-hit", Tool: "claude-code", LimitID: "claude",
			SecondaryWindowMinutes: 10080, SecondaryResetsAt: &hit7dReset,
			IsHit: true, HitWindow: "weekly", Source: "claude-transcript",
		},
	}); err != nil {
		t.Fatal(err)
	}

	ins, err := store.Insights(ctx, AnalyticsQuery{Period: "30d", Now: now})
	if err != nil {
		t.Fatal(err)
	}

	// Verify SubscriptionROI carries WeeklyBudgetUSD / WeeklyBudgetTokens.
	for _, r := range ins.Forensics.Subscriptions {
		if r.SubscriptionID == zaiSub.ID {
			if r.WeeklyBudgetUSD != 25.0 || r.WeeklyBudgetTokens != 10_000_000 {
				t.Fatalf("SubscriptionROI missing weekly budget fields: %+v", r)
			}
		}
	}

	list := ins.Forensics.SubscriptionUtilization
	byKey := make(map[string]SubscriptionUtilization)
	for _, u := range list {
		byKey[u.Key] = u
	}

	// 1. Hit-calibrated checks.
	hitU := byKey["sub:"+hitSub.ID]
	if hitU.QuotaBasis != "hit_calibrated" || hitU.Live5h == nil || hitU.Live7d == nil {
		t.Fatalf("unexpected hitU: %+v", hitU)
	}
	// Median 5h hit cap = $15, trailing 5h cost = $7.50 -> 50%.
	if hitU.Live5h.Basis != "hit_calibrated" || !hitU.Live5h.HasPct || !almostEqualUtil(hitU.Live5h.UsedPct, 50.0, 0.01) {
		t.Fatalf("unexpected hitU Live5h: %+v", hitU.Live5h)
	}
	// Median 7d hit cap = $15 + $60 = $75, trailing 7d cost = $7.50 -> 10%.
	if hitU.Live7d.Basis != "hit_calibrated" || !hitU.Live7d.HasPct || !almostEqualUtil(hitU.Live7d.UsedPct, 10.0, 0.01) {
		t.Fatalf("unexpected hitU Live7d: %+v", hitU.Live7d)
	}

	// 2. Configured Z.ai checks.
	zaiU := byKey["sub:"+zaiSub.ID]
	if zaiU.QuotaBasis != "configured" || zaiU.Live5h.Basis != "unknown" || zaiU.Live5h.HasPct {
		t.Fatalf("unexpected zaiU Live5h/QuotaBasis: %+v", zaiU)
	}
	if zaiU.Live7d.Basis != "configured" || !zaiU.Live7d.HasPct || zaiU.Live7d.ResetsAt != nextMonday.Unix() {
		t.Fatalf("unexpected zaiU Live7d: %+v", zaiU.Live7d)
	}
	// $10 / $25 = 40% used, 60% available, $15 remaining, 7.5M tokens available.
	if !almostEqualUtil(zaiU.Live7d.UsedPct, 40.0, 0.01) || !almostEqualUtil(zaiU.Live7d.AvailablePct, 60.0, 0.01) ||
		!almostEqualUtil(zaiU.Live7d.ImpliedAvailableUSD, 15.0, 0.01) || zaiU.Live7d.AvailableTokens != 7_500_000 {
		t.Fatalf("unexpected zaiU Live7d numbers: %+v", zaiU.Live7d)
	}

	// 3. Idle active subscription checks.
	idleU, ok := byKey["sub:"+idleSub.ID]
	if !ok || !idleU.ActiveNow || idleU.Live7d == nil || !idleU.Live7d.HasPct || idleU.Live7d.UsedPct != 0 || idleU.Live7d.AvailablePct != 100 {
		t.Fatalf("unexpected idleU: %+v", idleU)
	}

	// 4. Unknown untracked opencode-go checks.
	ogoU, ok := byKey["acct:opencode-go"]
	if !ok || ogoU.Tracked || ogoU.QuotaBasis != "unknown" || ogoU.Live5h.HasPct || ogoU.Live7d.HasPct {
		t.Fatalf("unexpected ogoU: %+v", ogoU)
	}
	if len(ogoU.Weeks) != 1 || ogoU.Weeks[0].HasWeeklyPct || ogoU.Weeks[0].QuotaBasis != "unknown" {
		t.Fatalf("unexpected ogoU weeks: %+v", ogoU.Weeks)
	}

	// 5. Ordering: active tracked (hit, zai, idle) -> untracked (ogo) -> ended (endedSub).
	if _, ok := byKey["sub:"+endedSub.ID]; !ok {
		t.Fatalf("expected ended subscription overlapping 30d window to be present")
	}
	last := list[len(list)-1]
	if last.SubscriptionID != endedSub.ID {
		t.Fatalf("expected ended subscription last, got %+v", last.Key)
	}
	// Untracked opencode-go must come after active tracked and before ended.
	ogoIdx, idleIdx, endedIdx := -1, -1, -1
	for i, u := range list {
		switch u.Key {
		case "acct:opencode-go":
			ogoIdx = i
		case "sub:" + idleSub.ID:
			idleIdx = i
		case "sub:" + endedSub.ID:
			endedIdx = i
		}
	}
	if !(idleIdx < ogoIdx && ogoIdx < endedIdx) {
		t.Fatalf("unexpected ordering: idle=%d ogo=%d ended=%d", idleIdx, ogoIdx, endedIdx)
	}
}

func TestSubscriptionUtilizationTaskModesAndUnitEconomics(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "tokemon.db"), catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	// Wednesday 2026-12-09 15:00 UTC (current week: Dec 7 - Dec 13, today Dec 9 => 3 overlap days)
	now := time.Date(2026, 12, 9, 15, 0, 0, 0, time.UTC)

	// 1. Reported mode subscription (user_turns > 0).
	repSub, err := store.UpsertSubscription(ctx, Subscription{
		Label:           "Reported Plan",
		Provider:        "anthropic",
		BillingMode:     BillingModeSubscription,
		MonthlyUSD:      30, // $1/day -> 3 days in current week = $3.00 prorated
		WeeklyBudgetUSD: 50,
		StartDate:       "2026-12-07",
	})
	if err != nil {
		t.Fatal(err)
	}
	// 2. Burst-est mode subscription (multi-turn events without user_turns).
	burstSub, err := store.UpsertSubscription(ctx, Subscription{
		Label:           "Burst Plan",
		Provider:        "openai",
		BillingMode:     BillingModeSubscription,
		MonthlyUSD:      60, // $2/day -> 3 days = $6.00 prorated
		WeeklyBudgetUSD: 100,
		StartDate:       "2026-12-07",
	})
	if err != nil {
		t.Fatal(err)
	}
	// 3. Session mode subscription (aggregate 1-row sessions without user_turns).
	sessSub, err := store.UpsertSubscription(ctx, Subscription{
		Label:       "Session Plan",
		Provider:    "zai",
		BillingMode: BillingModeSubscription,
		MonthlyUSD:  30,
		StartDate:   "2026-12-07",
	})
	if err != nil {
		t.Fatal(err)
	}

	var events []usage.Event

	// Reported events:
	// - Session r1: Task 1 (1 user turn, 3 steps -> Light), Task 2 (1 user turn, 16 steps -> Heavy), 120s gaps.
	// - Session r2: Single aggregate ZCode-style row with user_turns=3, tool_calls=48 -> splits into 3 Heavy tasks (16 steps each).
	rBase := now.Add(-3 * time.Hour)
	events = append(events,
		usage.Event{
			SchemaVersion: usage.SchemaVersion, EventID: "rep-1", Timestamp: rBase,
			MachineID: "m1", SessionID: "r1", Provider: "anthropic", Model: "claude-sonnet-4-6", Tool: "claude-code",
			TotalTokens: usage.Int64(1000), Cost: usage.Float64(5.0), TokenAccuracy: usage.AccuracyReported,
			Source:   usage.Source{Adapter: "claude-code", AdapterVersion: "1.0"},
			Metadata: map[string]any{"tokemon_user_turns": 1, "tokemon_tool_calls": 3},
		},
		usage.Event{
			SchemaVersion: usage.SchemaVersion, EventID: "rep-2", Timestamp: rBase.Add(2 * time.Minute),
			MachineID: "m1", SessionID: "r1", Provider: "anthropic", Model: "claude-sonnet-4-6", Tool: "claude-code",
			TotalTokens: usage.Int64(2000), Cost: usage.Float64(10.0), TokenAccuracy: usage.AccuracyReported,
			Source:   usage.Source{Adapter: "claude-code", AdapterVersion: "1.0"},
			Metadata: map[string]any{"tokemon_user_turns": 1, "tokemon_tool_calls": 16},
		},
		usage.Event{
			SchemaVersion: usage.SchemaVersion, EventID: "rep-3", Timestamp: rBase.Add(30 * time.Minute),
			MachineID: "m1", SessionID: "r2", Provider: "anthropic", Model: "claude-sonnet-4-6", Tool: "zcode",
			TotalTokens: usage.Int64(3000), Cost: usage.Float64(10.0), DurationMS: usage.Int64(600_000), // 10 min
			TokenAccuracy: usage.AccuracyReported,
			Source:        usage.Source{Adapter: "zcode", AdapterVersion: "1.0"},
			Metadata:      map[string]any{"tokemon_user_turns": 3, "tokemon_tool_calls": 48},
		},
	)

	// Burst-est events in 1 session b1:
	// - Burst 1: 2 events, 1m apart (Light)
	// - Gap 6m (>= 5m) -> Burst 2: 5 events, 1m apart each (Standard)
	// - Gap 6m (>= 5m) -> Burst 3: 16 events, 30s apart each (Heavy)
	bBase := now.Add(-2 * time.Hour)
	bIdx := 0
	addBurstEv := func(ts time.Time, cost float64) {
		bIdx++
		events = append(events, usage.Event{
			SchemaVersion: usage.SchemaVersion, EventID: "burst-" + string(rune('a'+bIdx)),
			Timestamp: ts, MachineID: "m1", SessionID: "b1", Provider: "openai", Model: "gpt-5", Tool: "codex",
			TotalTokens: usage.Int64(1000), Cost: usage.Float64(cost), TokenAccuracy: usage.AccuracyReported,
			Source: usage.Source{Adapter: "codex", AdapterVersion: "1.0"},
		})
	}
	addBurstEv(bBase, 1.0)
	addBurstEv(bBase.Add(1*time.Minute), 1.0) // +1m active
	b2 := bBase.Add(7 * time.Minute)
	for i := 0; i < 5; i++ {
		addBurstEv(b2.Add(time.Duration(i)*time.Minute), 2.0) // +4m active
	}
	b3 := b2.Add(10 * time.Minute)
	for i := 0; i < 16; i++ {
		addBurstEv(b3.Add(time.Duration(i)*30*time.Second), 0.5) // +7.5m active
	}

	// Session mode events: 3 single-row sessions: 1 short (Light), 1 >= 5m (Standard), 1 >= 30m (Heavy).
	events = append(events,
		usage.Event{
			SchemaVersion: usage.SchemaVersion, EventID: "sess-1", Timestamp: now.Add(-90 * time.Minute),
			MachineID: "m1", SessionID: "zs1", Provider: "zai", Model: "glm-5", Tool: "opencode",
			TotalTokens: usage.Int64(500), Cost: usage.Float64(1.0), DurationMS: usage.Int64(60_000), // 1m -> Light
			TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "opencode", AdapterVersion: "1.0"},
		},
		usage.Event{
			SchemaVersion: usage.SchemaVersion, EventID: "sess-2", Timestamp: now.Add(-60 * time.Minute),
			MachineID: "m1", SessionID: "zs2", Provider: "zai", Model: "glm-5", Tool: "opencode",
			TotalTokens: usage.Int64(1500), Cost: usage.Float64(2.0), DurationMS: usage.Int64(600_000), // 10m -> Standard
			TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "opencode", AdapterVersion: "1.0"},
		},
		usage.Event{
			SchemaVersion: usage.SchemaVersion, EventID: "sess-3", Timestamp: now.Add(-30 * time.Minute),
			MachineID: "m1", SessionID: "zs3", Provider: "zai", Model: "glm-5", Tool: "opencode",
			TotalTokens: usage.Int64(4500), Cost: usage.Float64(6.0), DurationMS: usage.Int64(2_400_000), // 40m -> Heavy
			TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "opencode", AdapterVersion: "1.0"},
		},
	)

	if _, err := store.Ingest(ctx, events); err != nil {
		t.Fatal(err)
	}

	ins, err := store.Insights(ctx, AnalyticsQuery{Period: "30d", Now: now})
	if err != nil {
		t.Fatal(err)
	}

	bySub := make(map[string]SubscriptionUtilization)
	for _, u := range ins.Forensics.SubscriptionUtilization {
		bySub[u.SubscriptionID] = u
	}

	// 1. Verify Reported mode & unit economics:
	// Tasks: 1 Light + 4 Heavy = 5 tasks across 2 sessions, 67 agent steps, 67 tool calls.
	// ActiveAgentMinutes: 2m (r1) + 10m (r2) = 12m = 0.2h.
	// ProratedPlanUSD = $3.00, APIUSD = $25.00 (50% of $50 weekly budget).
	repU := bySub[repSub.ID]
	if len(repU.Weeks) != 1 {
		t.Fatalf("expected 1 week for repU, got %+v", repU.Weeks)
	}
	rw := repU.Weeks[0]
	if rw.TaskBasis != "reported" || rw.Sessions != 2 || rw.Tasks != 5 || rw.LightTasks != 1 || rw.StandardTasks != 0 || rw.HeavyTasks != 4 || rw.AgentSteps != 67 || rw.ToolCalls != 67 {
		t.Fatalf("unexpected reported week metrics: %+v", rw)
	}
	if !almostEqualUtil(rw.ActiveAgentMinutes, 12.0, 0.01) {
		t.Fatalf("ActiveAgentMinutes = %.2f, want 12.0", rw.ActiveAgentMinutes)
	}
	if !almostEqualUtil(rw.ProratedPlanUSD, 3.0, 0.01) || !almostEqualUtil(rw.ValueMultiplier, 25.0/3.0, 0.01) {
		t.Fatalf("unexpected ValueMultiplier: prorated=%.2f mult=%.2f", rw.ProratedPlanUSD, rw.ValueMultiplier)
	}
	if !almostEqualUtil(rw.CostPerTask, 0.6, 0.01) || !almostEqualUtil(rw.CostPerHeavyTask, 0.75, 0.01) || !almostEqualUtil(rw.CostPerSession, 1.5, 0.01) {
		t.Fatalf("unexpected cost per unit: task=%.2f heavy=%.2f sess=%.2f", rw.CostPerTask, rw.CostPerHeavyTask, rw.CostPerSession)
	}
	if !almostEqualUtil(rw.TasksPerWeeklyCap, 10.0, 0.01) || !almostEqualUtil(rw.CostPerAgentHour, 15.0, 0.01) {
		t.Fatalf("unexpected weeklyCap/agentHr: tasksPerCap=%.2f costPerHr=%.2f", rw.TasksPerWeeklyCap, rw.CostPerAgentHour)
	}

	// Verify 24h hourly series: 24 consecutive local buckets ending at 15:00.
	if len(repU.Hourly24h) != 24 || repU.Hourly24h[23].HourLabel != "15:00" || repU.Hourly24h[0].HourLabel != "16:00" {
		t.Fatalf("unexpected Hourly24h buckets: len=%d first=%+v last=%+v", len(repU.Hourly24h), repU.Hourly24h[0], repU.Hourly24h[23])
	}
	var sumHourTokens, sumHourTasks int64
	for _, h := range repU.Hourly24h {
		sumHourTokens += h.Tokens
		sumHourTasks += h.Tasks
	}
	if sumHourTokens != 6000 || sumHourTasks != 5 {
		t.Fatalf("Hourly24h totals tokens=%d tasks=%d, want 6000/5", sumHourTokens, sumHourTasks)
	}

	// 2. Verify Burst-est mode:
	burstU := bySub[burstSub.ID]
	bw := burstU.Weeks[0]
	if bw.TaskBasis != "burst_est" || bw.Sessions != 1 || bw.Tasks != 3 || bw.LightTasks != 1 || bw.StandardTasks != 1 || bw.HeavyTasks != 1 || bw.AgentSteps != 23 {
		t.Fatalf("unexpected burst week metrics: %+v", bw)
	}
	if !almostEqualUtil(bw.ActiveAgentMinutes, 12.5, 0.01) {
		t.Fatalf("burst ActiveAgentMinutes = %.2f, want 12.5", bw.ActiveAgentMinutes)
	}

	// 3. Verify Session mode:
	sessU := bySub[sessSub.ID]
	sw := sessU.Weeks[0]
	if sw.TaskBasis != "session" || sw.Sessions != 3 || sw.Tasks != 3 || sw.LightTasks != 1 || sw.StandardTasks != 1 || sw.HeavyTasks != 1 {
		t.Fatalf("unexpected session week metrics: %+v", sw)
	}
	if !almostEqualUtil(sw.ActiveAgentMinutes, 51.0, 0.01) {
		t.Fatalf("session ActiveAgentMinutes = %.2f, want 51.0", sw.ActiveAgentMinutes)
	}
}

func TestSubscriptionUtilizationIdleSlidingResetsNotOvercounted(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "tokemon.db"), catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	sub, err := store.UpsertSubscription(ctx, Subscription{
		Label:        "Google Ultra",
		Provider:     "google",
		AccountLabel: "google-a5e9dbc3",
		BillingMode:  BillingModeSubscription,
		MonthlyUSD:   250,
		StartDate:    "2026-12-01",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Monday 2026-12-07 00:00 UTC through Wednesday 2026-12-09.
	base := time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC)
	now := base.Add(10 * time.Hour)

	var samples []usage.RateLimitSample
	p0, s0 := 0.0, 0.0
	for i := 0; i < 50; i++ {
		obs := base.Add(time.Duration(i) * 5 * time.Minute)
		pReset := obs.Add(5 * time.Hour).Unix()
		sReset := obs.Add(7 * 24 * time.Hour).Unix()
		samples = append(samples, usage.RateLimitSample{
			SampleID:               usage.DeterministicRateLimitID("m1", "antigravity-cli", "google", "google-a5e9dbc3", "gemini", obs.Format(time.RFC3339Nano), "idle"),
			ObservedAt:             obs,
			MachineID:              "m1",
			Provider:               "google",
			AccountKey:             "google-a5e9dbc3",
			Tool:                   "antigravity",
			LimitID:                "gemini",
			PrimaryWindowMinutes:   300,
			PrimaryUsedPercent:     &p0,
			PrimaryResetsAt:        &pReset,
			SecondaryWindowMinutes: 10080,
			SecondaryUsedPercent:   &s0,
			SecondaryResetsAt:      &sReset,
			Source:                 "antigravity-cli",
		})
	}

	// Add 2 real active 5h bursts with non-zero usage.
	p15, p42, s12, s28 := 15.0, 42.0, 12.0, 28.0
	b1Obs := base.Add(6 * time.Hour)
	b1Reset := b1Obs.Add(4 * time.Hour).Unix()
	b2Obs := base.Add(9 * time.Hour)
	b2Reset := b2Obs.Add(9 * time.Hour).Unix()
	wReset := base.Add(6 * 24 * time.Hour).Unix()
	samples = append(samples,
		usage.RateLimitSample{
			SampleID:               usage.DeterministicRateLimitID("m1", "antigravity-cli", "google", "google-a5e9dbc3", "gemini", b1Obs.Format(time.RFC3339Nano), "b1"),
			ObservedAt:             b1Obs,
			MachineID:              "m1",
			Provider:               "google",
			AccountKey:             "google-a5e9dbc3",
			Tool:                   "antigravity",
			LimitID:                "gemini",
			PrimaryWindowMinutes:   300,
			PrimaryUsedPercent:     &p15,
			PrimaryResetsAt:        &b1Reset,
			SecondaryWindowMinutes: 10080,
			SecondaryUsedPercent:   &s12,
			SecondaryResetsAt:      &wReset,
			Source:                 "antigravity-cli",
		},
		usage.RateLimitSample{
			SampleID:               usage.DeterministicRateLimitID("m1", "antigravity-cli", "google", "google-a5e9dbc3", "gemini", b2Obs.Format(time.RFC3339Nano), "b2"),
			ObservedAt:             b2Obs,
			MachineID:              "m1",
			Provider:               "google",
			AccountKey:             "google-a5e9dbc3",
			Tool:                   "antigravity",
			LimitID:                "gemini",
			PrimaryWindowMinutes:   300,
			PrimaryUsedPercent:     &p42,
			PrimaryResetsAt:        &b2Reset,
			SecondaryWindowMinutes: 10080,
			SecondaryUsedPercent:   &s28,
			SecondaryResetsAt:      &wReset,
			Source:                 "antigravity-cli",
		},
	)
	if _, err := store.IngestRateLimits(ctx, samples); err != nil {
		t.Fatal(err)
	}

	ins, err := store.Insights(ctx, AnalyticsQuery{Period: "30d", Now: now})
	if err != nil {
		t.Fatal(err)
	}
	var got *SubscriptionUtilization
	for i := range ins.Forensics.SubscriptionUtilization {
		if ins.Forensics.SubscriptionUtilization[i].SubscriptionID == sub.ID {
			got = &ins.Forensics.SubscriptionUtilization[i]
			break
		}
	}
	if got == nil || len(got.Weeks) != 1 {
		t.Fatalf("unexpected subscription utilization: %+v", ins.Forensics.SubscriptionUtilization)
	}
	if got.Weeks[0].Active5hWindows != 2 {
		t.Fatalf("Active5hWindows = %d, want 2 (50 idle sliding 0%% samples must not be counted)", got.Weeks[0].Active5hWindows)
	}
	if !almostEqualUtil(got.Weeks[0].WeeklyUsedPct, 28.0, 0.01) {
		t.Fatalf("WeeklyUsedPct = %.2f, want 28.0", got.Weeks[0].WeeklyUsedPct)
	}
}

func TestSubscriptionUtilizationShowsEveryQuotaPoolAndHeadlinesBindingOne(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "tokemon.db"), catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	sub, err := store.UpsertSubscription(ctx, Subscription{
		Label:        "Google AI Pro",
		Provider:     "google",
		AccountLabel: "google-a5e9dbc3",
		BillingMode:  BillingModeSubscription,
		MonthlyUSD:   20,
		StartDate:    "2026-12-01",
	})
	if err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 12, 9, 18, 0, 0, 0, time.UTC)
	gemObs := now.Add(-10 * time.Minute)
	// The untouched pool is re-emitted later (heartbeat), so it is the most
	// recent sample; it must still not hide the busy Gemini pool.
	idleObs := now.Add(-1 * time.Minute)
	gem5, gem7 := 35.0, 82.0
	gem5Reset, gem7Reset := now.Add(2*time.Hour).Unix(), now.Add(3*24*time.Hour).Unix()
	zero, ext5 := 0.0, 10.0
	sample := func(limitID string, obs time.Time, p *float64, pReset *int64, s *float64, sReset *int64) usage.RateLimitSample {
		return usage.RateLimitSample{
			SampleID:               usage.DeterministicRateLimitID("m1", "antigravity-cli", "google", "google-a5e9dbc3", limitID, obs.Format(time.RFC3339Nano), "x"),
			ObservedAt:             obs,
			MachineID:              "m1",
			Provider:               "google",
			AccountKey:             "google-a5e9dbc3",
			Tool:                   "antigravity",
			LimitID:                limitID,
			PrimaryWindowMinutes:   300,
			PrimaryUsedPercent:     p,
			PrimaryResetsAt:        pReset,
			SecondaryWindowMinutes: 10080,
			SecondaryUsedPercent:   s,
			SecondaryResetsAt:      sReset,
			Source:                 "antigravity-cli",
		}
	}
	samples := []usage.RateLimitSample{
		sample("gemini", gemObs, &gem5, &gem5Reset, &gem7, &gem7Reset),
		sample("antigravity-third-party", idleObs, &zero, nil, &zero, nil),
		sample("antigravity-external-agents", idleObs, &ext5, nil, &zero, nil),
	}
	if _, err := store.IngestRateLimits(ctx, samples); err != nil {
		t.Fatal(err)
	}
	ins, err := store.Insights(ctx, AnalyticsQuery{Period: "30d", Now: now})
	if err != nil {
		t.Fatal(err)
	}
	var got *SubscriptionUtilization
	for i := range ins.Forensics.SubscriptionUtilization {
		if ins.Forensics.SubscriptionUtilization[i].SubscriptionID == sub.ID {
			got = &ins.Forensics.SubscriptionUtilization[i]
		}
	}
	if got == nil {
		t.Fatalf("subscription missing: %+v", ins.Forensics.SubscriptionUtilization)
	}
	if got.Live7d == nil || !almostEqualUtil(got.Live7d.UsedPct, 82, 0.01) {
		t.Fatalf("headline 7d = %+v, want the binding Gemini pool at 82%%", got.Live7d)
	}
	if got.Live5h == nil || !almostEqualUtil(got.Live5h.UsedPct, 35, 0.01) {
		t.Fatalf("headline 5h = %+v, want the binding Gemini pool at 35%%", got.Live5h)
	}
	if len(got.LimitGroups) != 3 {
		t.Fatalf("limit groups = %+v, want 3 pools", got.LimitGroups)
	}
	wantLabels := []string{"Gemini models", "Claude & GPT models", "External agents"}
	for i, g := range got.LimitGroups {
		if g.Label != wantLabels[i] {
			t.Fatalf("group %d label = %q, want %q", i, g.Label, wantLabels[i])
		}
		if g.W5h == nil || g.W7d == nil {
			t.Fatalf("group %q missing windows: %+v", g.Label, g)
		}
		if g.W5h.UsedTokens != 0 || g.W5h.HasUsedAPIUSD {
			t.Fatalf("group %q must not attribute usage to a pool: %+v", g.Label, g.W5h)
		}
	}
	if !almostEqualUtil(got.LimitGroups[2].W5h.UsedPct, 10, 0.01) || got.LimitGroups[2].W5h.ResetsAt != 0 {
		t.Fatalf("external agents 5h = %+v", got.LimitGroups[2].W5h)
	}
	if !almostEqualUtil(got.LimitGroups[1].W7d.AvailablePct, 100, 0.01) {
		t.Fatalf("unused pool weekly = %+v, want 100%% available", got.LimitGroups[1].W7d)
	}
}

func TestConfiguredDollarQuotaWindows(t *testing.T) {
	now := time.Date(2026, 12, 9, 14, 0, 0, 0, time.UTC) // Wednesday Dec 9; Monday was Dec 7

	makeEvent := func(id string, ts time.Time, tokens int64, cost *float64) usage.Event {
		return usage.Event{
			SchemaVersion: usage.SchemaVersion,
			EventID:       id,
			Timestamp:     ts,
			MachineID:     "m1",
			SessionID:     "sess-" + id,
			AccountKey:    "acct-go",
			Provider:      "opencode",
			Model:         "kimi-k3",
			Tool:          "opencode",
			InputTokens:   usage.Int64(tokens),
			TotalTokens:   usage.Int64(tokens),
			Cost:          cost,
			TokenAccuracy: usage.AccuracyReported,
			Source:        usage.Source{Adapter: "opencode", AdapterVersion: "1.0"},
		}
	}

	t.Run("rolling-5h-weekly-and-monthly-windows-table", func(t *testing.T) {
		cases := []struct {
			name            string
			now             time.Time
			billingDay      int
			weeklyWindow    string
			fiveHourCap     float64
			weeklyCap       float64
			monthlyCap      float64
			events          []usage.Event
			want5hPct       float64
			want5hBasis     string
			want7dPct       float64
			want7dResetZero bool
			wantMonthPct    float64
			wantMonthResets int64
		}{
			{
				name:            "zero-events-all-configured",
				now:             now,
				billingDay:      1,
				weeklyWindow:    WeeklyWindowRolling,
				fiveHourCap:     3,
				weeklyCap:       7.5,
				monthlyCap:      15,
				events:          nil,
				want5hPct:       0,
				want5hBasis:     "configured",
				want7dPct:       0,
				want7dResetZero: true,
				wantMonthPct:    0,
				wantMonthResets: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC).Unix(),
			},
			{
				name:         "rolling-7d-vs-calendar-and-exact-5h-cap",
				now:          now,
				billingDay:   5,
				weeklyWindow: WeeklyWindowRolling,
				fiveHourCap:  3,
				weeklyCap:    10,
				monthlyCap:   20,
				events: []usage.Event{
					// Inside 5h (1h ago) -> $3.00 (exact 5h cap)
					makeEvent("e1", now.Add(-1*time.Hour), 1000, usage.Float64(3.0)),
					// Outside 5h (6h ago), inside calendar week (Dec 7+) -> $2.00
					makeEvent("e2", now.Add(-6*time.Hour), 1000, usage.Float64(2.0)),
					// Before Monday Dec 7 (Saturday Dec 5) -> still inside rolling 7d AND billing day 5 cycle -> $5.00
					makeEvent("e3", time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC), 1000, usage.Float64(5.0)),
					// Before billing day 5 (Dec 4) and outside 7d (Dec 2) -> excluded from all three -> $4.00
					makeEvent("e4", time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC), 1000, usage.Float64(4.0)),
				},
				want5hPct:       100,
				want5hBasis:     "configured",
				want7dPct:       100,
				want7dResetZero: true,
				wantMonthPct:    50, // $10 / $20
				wantMonthResets: time.Date(2027, 1, 5, 0, 0, 0, 0, time.UTC).Unix(),
			},
			{
				name:         "calendar-7d-excludes-before-monday",
				now:          now,
				billingDay:   5,
				weeklyWindow: WeeklyWindowCalendar,
				fiveHourCap:  6,
				weeklyCap:    10,
				monthlyCap:   10,
				events: []usage.Event{
					makeEvent("e1", now.Add(-2*time.Hour), 1000, usage.Float64(3.0)),
					// Saturday Dec 5 is before Monday Dec 7, inside billing cycle starting Dec 5
					makeEvent("e2", time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC), 1000, usage.Float64(7.0)),
				},
				want5hPct:       50,
				want5hBasis:     "configured",
				want7dPct:       30, // only Monday+ $3/$10
				want7dResetZero: false,
				wantMonthPct:    100, // exact monthly cap boundary ($10/$10)
				wantMonthResets: time.Date(2027, 1, 5, 0, 0, 0, 0, time.UTC).Unix(),
			},
			{
				name:            "monthly-billing-day-31-clamps-in-feb",
				now:             time.Date(2026, 2, 15, 12, 0, 0, 0, time.UTC),
				billingDay:      31,
				weeklyWindow:    WeeklyWindowCalendar,
				fiveHourCap:     5,
				weeklyCap:       10,
				monthlyCap:      20,
				events:          []usage.Event{makeEvent("feb1", time.Date(2026, 2, 1, 10, 0, 0, 0, time.UTC), 500, usage.Float64(5.0))},
				want5hPct:       0,
				want5hBasis:     "configured",
				want7dPct:       0,
				want7dResetZero: false,
				wantMonthPct:    25, // Jan 31 -> Feb 28 cycle includes Feb 1
				wantMonthResets: time.Date(2026, 2, 28, 0, 0, 0, 0, time.UTC).Unix(),
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				store, err := Open(filepath.Join(t.TempDir(), "tokemon.db"), catalog.Empty())
				if err != nil {
					t.Fatal(err)
				}
				defer store.Close()
				ctx := context.Background()

				sub, err := store.UpsertSubscription(ctx, Subscription{
					Label:             "OpenCode Go",
					Provider:          "opencode",
					AccountLabel:      "acct-go",
					BillingMode:       BillingModeSubscription,
					MonthlyUSD:        10,
					FiveHourBudgetUSD: tc.fiveHourCap,
					WeeklyBudgetUSD:   tc.weeklyCap,
					WeeklyWindow:      tc.weeklyWindow,
					MonthlyBudgetUSD:  tc.monthlyCap,
					BillingDay:        tc.billingDay,
					StartDate:         "2026-01-01",
				})
				if err != nil {
					t.Fatal(err)
				}
				if len(tc.events) > 0 {
					if _, err := store.Ingest(ctx, tc.events); err != nil {
						t.Fatal(err)
					}
				}
				ins, err := store.Insights(ctx, AnalyticsQuery{Period: "30d", Now: tc.now})
				if err != nil {
					t.Fatal(err)
				}
				var got *SubscriptionUtilization
				for i := range ins.Forensics.SubscriptionUtilization {
					if ins.Forensics.SubscriptionUtilization[i].SubscriptionID == sub.ID {
						got = &ins.Forensics.SubscriptionUtilization[i]
					}
				}
				if got == nil {
					t.Fatalf("subscription utilization missing: %+v", ins.Forensics.SubscriptionUtilization)
				}
				if got.Live5h == nil || !got.Live5h.HasPct || got.Live5h.Basis != tc.want5hBasis || !almostEqualUtil(got.Live5h.UsedPct, tc.want5hPct, 0.01) {
					t.Fatalf("Live5h = %+v, want pct=%.2f basis=%s", got.Live5h, tc.want5hPct, tc.want5hBasis)
				}
				if got.Live7d == nil || !got.Live7d.HasPct || !almostEqualUtil(got.Live7d.UsedPct, tc.want7dPct, 0.01) || (got.Live7d.ResetsAt == 0) != tc.want7dResetZero {
					t.Fatalf("Live7d = %+v, want pct=%.2f resetZero=%v", got.Live7d, tc.want7dPct, tc.want7dResetZero)
				}
				if got.LiveMonth == nil || !got.LiveMonth.HasPct || got.LiveMonth.Basis != "configured" || !almostEqualUtil(got.LiveMonth.UsedPct, tc.wantMonthPct, 0.01) || got.LiveMonth.ResetsAt != tc.wantMonthResets {
					t.Fatalf("LiveMonth = %+v, want pct=%.2f resets=%d", got.LiveMonth, tc.wantMonthPct, tc.wantMonthResets)
				}
			})
		}
	})

	t.Run("unknown-cost-stays-unknown", func(t *testing.T) {
		store, err := Open(filepath.Join(t.TempDir(), "tokemon.db"), catalog.Empty())
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		ctx := context.Background()

		sub, err := store.UpsertSubscription(ctx, Subscription{
			Label:             "OpenCode Go",
			Provider:          "opencode",
			AccountLabel:      "acct-go",
			BillingMode:       BillingModeSubscription,
			MonthlyUSD:        10,
			FiveHourBudgetUSD: 3,
			WeeklyBudgetUSD:   7.5,
			WeeklyWindow:      WeeklyWindowRolling,
			MonthlyBudgetUSD:  15,
			StartDate:         "2026-12-01",
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.Ingest(ctx, []usage.Event{makeEvent("unpriced", now.Add(-30*time.Minute), 12000, nil)}); err != nil {
			t.Fatal(err)
		}
		ins, err := store.Insights(ctx, AnalyticsQuery{Period: "30d", Now: now})
		if err != nil {
			t.Fatal(err)
		}
		var got *SubscriptionUtilization
		for i := range ins.Forensics.SubscriptionUtilization {
			if ins.Forensics.SubscriptionUtilization[i].SubscriptionID == sub.ID {
				got = &ins.Forensics.SubscriptionUtilization[i]
			}
		}
		if got == nil {
			t.Fatal("missing subscription")
		}
		for label, win := range map[string]*LiveQuotaWindow{"5h": got.Live5h, "7d": got.Live7d, "month": got.LiveMonth} {
			if win == nil || win.HasPct || win.HasCapUSD || win.HasUsedAPIUSD || win.UsedTokens != 12000 || win.Basis != "unknown" {
				t.Fatalf("%s window must stay unknown on unpriced tokens, got %+v", label, win)
			}
		}
	})

	t.Run("reported-sample-overrides-configured-windows", func(t *testing.T) {
		store, err := Open(filepath.Join(t.TempDir(), "tokemon.db"), catalog.Empty())
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		ctx := context.Background()

		sub, err := store.UpsertSubscription(ctx, Subscription{
			Label:             "Claude Max",
			Provider:          "anthropic",
			AccountLabel:      "acct-go",
			BillingMode:       BillingModeSubscription,
			MonthlyUSD:        100,
			FiveHourBudgetUSD: 20,
			WeeklyBudgetUSD:   100,
			MonthlyBudgetUSD:  250,
			StartDate:         "2026-12-01",
		})
		if err != nil {
			t.Fatal(err)
		}
		pPct, sPct := 42.0, 61.0
		pRes, sRes := now.Add(2*time.Hour).Unix(), now.Add(4*24*time.Hour).Unix()
		if _, err := store.IngestRateLimits(ctx, []usage.RateLimitSample{{
			SampleID:               usage.DeterministicRateLimitID("m1", "claude-statusline", "anthropic", "acct-go", "claude", now.Format(time.RFC3339Nano), "s"),
			ObservedAt:             now.Add(-5 * time.Minute),
			MachineID:              "m1",
			Provider:               "anthropic",
			AccountKey:             "acct-go",
			Tool:                   "claude-code",
			LimitID:                "claude",
			PrimaryWindowMinutes:   300,
			PrimaryUsedPercent:     &pPct,
			PrimaryResetsAt:        &pRes,
			SecondaryWindowMinutes: 10080,
			SecondaryUsedPercent:   &sPct,
			SecondaryResetsAt:      &sRes,
			Source:                 "claude-statusline",
		}}); err != nil {
			t.Fatal(err)
		}
		ins, err := store.Insights(ctx, AnalyticsQuery{Period: "30d", Now: now})
		if err != nil {
			t.Fatal(err)
		}
		var got *SubscriptionUtilization
		for i := range ins.Forensics.SubscriptionUtilization {
			if ins.Forensics.SubscriptionUtilization[i].SubscriptionID == sub.ID {
				got = &ins.Forensics.SubscriptionUtilization[i]
			}
		}
		if got == nil {
			t.Fatal("missing subscription")
		}
		if got.Live5h == nil || got.Live5h.Basis != "reported" || !almostEqualUtil(got.Live5h.UsedPct, 42, 0.01) {
			t.Fatalf("Live5h = %+v, want reported 42%%", got.Live5h)
		}
		if got.Live7d == nil || got.Live7d.Basis != "reported" || !almostEqualUtil(got.Live7d.UsedPct, 61, 0.01) {
			t.Fatalf("Live7d = %+v, want reported 61%%", got.Live7d)
		}
		if got.LiveMonth == nil || got.LiveMonth.Basis != "configured" {
			t.Fatalf("LiveMonth = %+v, want configured", got.LiveMonth)
		}
	})
}
