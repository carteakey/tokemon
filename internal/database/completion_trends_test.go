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

func openCompletionTestStore(t *testing.T) *Store {
	t.Helper()
	cat, err := catalog.Load(filepath.Join("..", "..", "catalog", "models.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	store, err := Open(filepath.Join(t.TempDir(), "tokemon.db"), cat)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func TestCompletionTrendsWeeklyNonMondayPaceCurvesAndRollups(t *testing.T) {
	store := openCompletionTestStore(t)
	ctx := context.Background()

	// Thursday 2026-12-03 12:00 UTC -> non-Monday weekly reset anchors (Wednesday 15:00 UTC).
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)

	sub, err := store.UpsertSubscription(ctx, Subscription{
		Label:        "Codex Pro",
		Provider:     "openai",
		AccountLabel: "openai-weekly",
		BillingMode:  BillingModeSubscription,
		MonthlyUSD:   200,
		BillingDay:   1,
		StartDate:    "2026-10-01",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Build 6 completed Wednesday-to-Wednesday cycles + 1 active current cycle + 1 idle 0% cluster.
	// Completed pcts (oldest -> newest): 20, 40, 60, 100 (hit at 48h), 80, 100 (hit at 96h)
	// Prior 3 (k = min(4, 6/2) = 3): (20 + 40 + 60) / 3 = 40.0
	// Recent 3: (100 + 80 + 100) / 3 = 93.3333...
	// Trend delta: +53.3333...
	// Under-utilized (<50%): 2 (cycles 20% and 40%)
	// Cap-hit count: 2 (cycles 4 and 6) -> rate 33.3333%
	// Median days to cap: median(2.0 days, 4.0 days) = 3.0 days
	// Current cycle (in progress): 35% used at 21h elapsed (12.5% elapsed) -> MUST be excluded from rollups!
	cycleAnchor0 := time.Date(2026, 10, 28, 15, 0, 0, 0, time.UTC) // Wed
	completedPcts := []float64{20, 40, 60, 100, 80, 100}
	hitHours := map[int]float64{3: 48, 5: 96}

	var events []usage.Event
	var samples []usage.RateLimitSample

	// Idle 0% sliding-reset cluster that MUST be ignored because non-zero clusters exist.
	idleAnchor := cycleAnchor0.Add(-14 * 24 * time.Hour)
	zero := 0.0
	idleRes := idleAnchor.Unix()
	samples = append(samples, usage.RateLimitSample{
		SampleID:   usage.DeterministicRateLimitID("m1", "codex-rollout", "openai", "openai-weekly", "codex", idleAnchor.Add(-24*time.Hour).Format(time.RFC3339Nano), "idle"),
		ObservedAt: idleAnchor.Add(-24 * time.Hour),
		MachineID:  "m1", Provider: "openai", AccountKey: "openai-weekly", Tool: "codex",
		LimitID: "codex", PlanType: "pro",
		SecondaryWindowMinutes: 10080, SecondaryUsedPercent: &zero, SecondaryResetsAt: &idleRes,
		Source: "codex-rollout",
	})

	for i, pct := range completedPcts {
		resetTime := cycleAnchor0.Add(time.Duration(i) * 7 * 24 * time.Hour)
		startTime := resetTime.Add(-7 * 24 * time.Hour)
		resUnix := resetTime.Unix()

		// Cost proportional to pct ($1.00 per 1% => $100 implied weekly cap each)
		events = append(events, usage.Event{
			SchemaVersion: usage.SchemaVersion,
			EventID:       "wk-ev-" + string(rune('a'+i)),
			Timestamp:     startTime.Add(12 * time.Hour),
			MachineID:     "m1",
			SessionID:     "wk-sess-" + string(rune('a'+i)),
			AccountKey:    "openai-weekly",
			Provider:      "openai",
			Model:         "gpt-5",
			Tool:          "codex",
			InputTokens:   usage.Int64(int64(pct) * 100_000),
			OutputTokens:  usage.Int64(int64(pct) * 10_000),
			TotalTokens:   usage.Int64(int64(pct) * 110_000),
			Cost:          usage.Float64(pct),
			TokenAccuracy: usage.AccuracyReported,
			Source:        usage.Source{Adapter: "codex", AdapterVersion: "1.0"},
		})

		if i == 5 {
			// Emit 30 samples in cycle 5 to test monotonicity and <=24 downsampling on PaceCurves.
			for sIdx := 0; sIdx < 30; sIdx++ {
				obsAt := startTime.Add(time.Duration(sIdx+1) * 3 * time.Hour)
				val := float64(sIdx+1) * (100.0 / 30.0)
				if sIdx == 10 {
					val = 10.0 // slight non-monotonic dip in raw telemetry must be smoothed by running max
				}
				if obsAt.After(startTime.Add(96 * time.Hour)) {
					val = 100.0
				}
				if sIdx == 29 {
					obsAt = startTime.Add(96 * time.Hour)
					val = 100.0
				}
				vCopy := val
				samples = append(samples, usage.RateLimitSample{
					SampleID:   usage.DeterministicRateLimitID("m1", "codex-rollout", "openai", "openai-weekly", "codex", obsAt.Format(time.RFC3339Nano), string(rune('0'+sIdx))),
					ObservedAt: obsAt,
					MachineID:  "m1", Provider: "openai", AccountKey: "openai-weekly", Tool: "codex",
					LimitID: "codex", PlanType: "pro",
					SecondaryWindowMinutes: 10080, SecondaryUsedPercent: &vCopy, SecondaryResetsAt: &resUnix,
					Source: "codex-rollout",
				})
			}
			continue
		}

		firstVal := 5.0
		midAt := startTime.Add(24 * time.Hour)
		endAt := startTime.Add(120 * time.Hour)
		if h, ok := hitHours[i]; ok {
			endAt = startTime.Add(time.Duration(h) * time.Hour)
		}
		endVal := pct
		samples = append(samples,
			usage.RateLimitSample{
				SampleID:   usage.DeterministicRateLimitID("m1", "codex-rollout", "openai", "openai-weekly", "codex", midAt.Format(time.RFC3339Nano), "s1"),
				ObservedAt: midAt,
				MachineID:  "m1", Provider: "openai", AccountKey: "openai-weekly", Tool: "codex",
				LimitID: "codex", PlanType: "pro",
				SecondaryWindowMinutes: 10080, SecondaryUsedPercent: &firstVal, SecondaryResetsAt: &resUnix,
				Source: "codex-rollout",
			},
			usage.RateLimitSample{
				SampleID:   usage.DeterministicRateLimitID("m1", "codex-rollout", "openai", "openai-weekly", "codex", endAt.Format(time.RFC3339Nano), "s2"),
				ObservedAt: endAt,
				MachineID:  "m1", Provider: "openai", AccountKey: "openai-weekly", Tool: "codex",
				LimitID: "codex", PlanType: "pro",
				SecondaryWindowMinutes: 10080, SecondaryUsedPercent: &endVal, SecondaryResetsAt: &resUnix,
				Source: "codex-rollout",
			},
		)
	}

	// Current active cycle: started Wed Dec 2 15:00 UTC, resets Wed Dec 9 15:00 UTC.
	// At now = Thu Dec 3 12:00 UTC, elapsed = 21h / 168h = 12.5%, used = 35%.
	curReset := time.Date(2026, 12, 9, 15, 0, 0, 0, time.UTC)
	curStart := curReset.Add(-7 * 24 * time.Hour)
	curResUnix := curReset.Unix()
	curPct := 35.0
	events = append(events, usage.Event{
		SchemaVersion: usage.SchemaVersion,
		EventID:       "wk-ev-cur",
		Timestamp:     curStart.Add(6 * time.Hour),
		MachineID:     "m1",
		SessionID:     "wk-sess-cur",
		AccountKey:    "openai-weekly",
		Provider:      "openai",
		Model:         "gpt-5",
		Tool:          "codex",
		InputTokens:   usage.Int64(3_500_000),
		OutputTokens:  usage.Int64(350_000),
		TotalTokens:   usage.Int64(3_850_000),
		Cost:          usage.Float64(35.0),
		TokenAccuracy: usage.AccuracyReported,
		Source:        usage.Source{Adapter: "codex", AdapterVersion: "1.0"},
	})
	samples = append(samples, usage.RateLimitSample{
		SampleID:   usage.DeterministicRateLimitID("m1", "codex-rollout", "openai", "openai-weekly", "codex", now.Add(-15*time.Minute).Format(time.RFC3339Nano), "cur"),
		ObservedAt: now.Add(-15 * time.Minute),
		MachineID:  "m1", Provider: "openai", AccountKey: "openai-weekly", Tool: "codex",
		LimitID: "codex", PlanType: "pro",
		SecondaryWindowMinutes: 10080, SecondaryUsedPercent: &curPct, SecondaryResetsAt: &curResUnix,
		Source: "codex-rollout",
	})

	if _, err := store.Ingest(ctx, events); err != nil {
		t.Fatal(err)
	}
	if _, err := store.IngestRateLimits(ctx, samples); err != nil {
		t.Fatal(err)
	}

	ins, err := store.Insights(ctx, AnalyticsQuery{Period: "90d", Now: now})
	if err != nil {
		t.Fatal(err)
	}
	if ins.Forensics == nil {
		t.Fatal("expected non-nil Forensics")
	}

	var u *SubscriptionUtilization
	for i := range ins.Forensics.SubscriptionUtilization {
		if ins.Forensics.SubscriptionUtilization[i].SubscriptionID == sub.ID {
			u = &ins.Forensics.SubscriptionUtilization[i]
			break
		}
	}
	if u == nil || u.Completion == nil {
		t.Fatalf("expected SubscriptionUtilization with Completion for %s, got %+v", sub.ID, ins.Forensics.SubscriptionUtilization)
	}

	c := u.Completion
	if len(c.WeeklyCycles) != 7 {
		t.Fatalf("expected 7 weekly cycles (6 completed + 1 current, idle 0%% filtered), got %d", len(c.WeeklyCycles))
	}
	if c.WeeklyCycles[0].StartDate != "2026-10-21" || c.WeeklyCycles[0].ResetDate != "2026-10-28" {
		t.Fatalf("expected non-Monday Wed->Wed bounds on first cycle, got %s -> %s", c.WeeklyCycles[0].StartDate, c.WeeklyCycles[0].ResetDate)
	}
	if c.WeeklyCycles[6].IsCurrent != true || c.WeeklyCycles[5].IsCurrent != false {
		t.Fatalf("expected only last cycle IsCurrent=true, got [5]=%v [6]=%v", c.WeeklyCycles[5].IsCurrent, c.WeeklyCycles[6].IsCurrent)
	}
	if c.WeeklyCompletedCycles != 6 {
		t.Fatalf("WeeklyCompletedCycles = %d, want 6 (current excluded)", c.WeeklyCompletedCycles)
	}
	if !c.HasWeeklyAvg || !almostEqualUtil(c.WeeklyAvgCompletedPct, 400.0/6.0, 0.01) {
		t.Fatalf("WeeklyAvgCompletedPct = %v (has=%v), want 66.67", c.WeeklyAvgCompletedPct, c.HasWeeklyAvg)
	}
	if !c.HasWeeklyTrend || !almostEqualUtil(c.WeeklyPrior4AvgPct, 40.0, 0.01) || !almostEqualUtil(c.WeeklyRecent4AvgPct, 280.0/3.0, 0.01) || !almostEqualUtil(c.WeeklyTrendDeltaPts, (280.0/3.0)-40.0, 0.01) {
		t.Fatalf("unexpected weekly trend: prior=%v recent=%v delta=%v has=%v", c.WeeklyPrior4AvgPct, c.WeeklyRecent4AvgPct, c.WeeklyTrendDeltaPts, c.HasWeeklyTrend)
	}
	if c.WeeklyCapHitCount != 2 || !almostEqualUtil(c.WeeklyCapHitRatePct, 200.0/6.0, 0.01) {
		t.Fatalf("WeeklyCapHitCount=%d rate=%v, want 2 / 33.33%%", c.WeeklyCapHitCount, c.WeeklyCapHitRatePct)
	}
	if c.WeeklyUnderUtilCount != 2 {
		t.Fatalf("WeeklyUnderUtilCount = %d, want 2", c.WeeklyUnderUtilCount)
	}
	if !c.HasWeeklyDaysToCap || !almostEqualUtil(c.WeeklyMedianDaysToCap, 3.0, 0.01) {
		t.Fatalf("WeeklyMedianDaysToCap = %v (has=%v), want 3.0", c.WeeklyMedianDaysToCap, c.HasWeeklyDaysToCap)
	}
	// Unused headroom across completed cycles: (80+60+40+0+20+0) = $200 (current cycle's $65 excluded!)
	if !c.HasWeeklyUnusedUSD || !almostEqualUtil(c.WeeklyTotalUnusedUSD, 200.0, 0.01) {
		t.Fatalf("WeeklyTotalUnusedUSD = %v (has=%v), want 200.0", c.WeeklyTotalUnusedUSD, c.HasWeeklyUnusedUSD)
	}

	// Pace curves: up to 4 most recent completed + active current = 5 curves.
	if len(c.WeeklyPaceCurves) != 5 {
		t.Fatalf("len(WeeklyPaceCurves) = %d, want 5", len(c.WeeklyPaceCurves))
	}
	if !c.WeeklyPaceCurves[4].IsCurrent || c.WeeklyPaceCurves[3].IsCurrent {
		t.Fatalf("expected last pace curve to be current and prior 4 completed")
	}
	curve5 := c.WeeklyPaceCurves[3] // cycle index 5 (30 raw samples)
	if len(curve5.Points) > 24 {
		t.Fatalf("expected pace curve downsampled <= 24 points, got %d", len(curve5.Points))
	}
	if curve5.Points[0].ElapsedPct != 0 || curve5.Points[0].UsedPct != 0 {
		t.Fatalf("expected pace curve to start at (0,0), got %+v", curve5.Points[0])
	}
	for i := 1; i < len(curve5.Points); i++ {
		if curve5.Points[i].UsedPct < curve5.Points[i-1].UsedPct {
			t.Fatalf("pace curve not monotonically non-decreasing at %d: %v < %v", i, curve5.Points[i].UsedPct, curve5.Points[i-1].UsedPct)
		}
		if curve5.Points[i].ElapsedPct < curve5.Points[i-1].ElapsedPct {
			t.Fatalf("pace curve elapsed decreased at %d", i)
		}
	}

	// Live7d pace on active current cycle: 21h / 168h = 12.5% elapsed, 35% used -> projected 280%, delta +22.5%.
	if u.Live7d == nil || !u.Live7d.HasPace {
		t.Fatalf("expected Live7d pace, got %+v", u.Live7d)
	}
	if !almostEqualUtil(u.Live7d.ElapsedPct, 12.5, 0.05) || !almostEqualUtil(u.Live7d.PaceDeltaPct, 22.5, 0.05) || !almostEqualUtil(u.Live7d.ProjectedEndPct, 280.0, 0.1) {
		t.Fatalf("unexpected Live7d pace: %+v", u.Live7d)
	}
	// Hit unix: curStart + (100/35)*21h = curStart + 60h
	expectedHit := curStart.Add(60 * time.Hour).Unix()
	if math.Abs(float64(u.Live7d.ProjectedHitUnix-expectedHit)) > 2 {
		t.Fatalf("Live7d.ProjectedHitUnix = %d, want %d", u.Live7d.ProjectedHitUnix, expectedHit)
	}
}

func TestLiveWindowPaceAndResetPassedClearsPace(t *testing.T) {
	store := openCompletionTestStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 3, 15, 0, 0, 0, time.UTC)

	// Window 1 (active, below 100% projected): started 14:00, resets 19:00 -> 1h/5h = 20% elapsed, 10% used -> projected 50%, hit=0.
	// Window 2 (active, >=99% used): started 12:30, resets 17:30 -> 50% elapsed, 99.5% used -> hit = now.Unix().
	// Window 3 (expired): started 08:00, resets 13:00 -> ResetPassed=true -> HasPace=false.
	w1Res := time.Date(2026, 12, 3, 19, 0, 0, 0, time.UTC).Unix()
	w2Res := time.Date(2026, 12, 3, 17, 30, 0, 0, time.UTC).Unix()
	w3Res := time.Date(2026, 12, 3, 13, 0, 0, 0, time.UTC).Unix()
	p10, p995, p40 := 10.0, 99.5, 40.0

	if _, err := store.IngestRateLimits(ctx, []usage.RateLimitSample{
		{
			SampleID:   usage.DeterministicRateLimitID("m1", "codex-rollout", "openai", "acct-pace-1", "codex", now.Add(-5*time.Minute).Format(time.RFC3339Nano), "1"),
			ObservedAt: now.Add(-5 * time.Minute),
			MachineID:  "m1", Provider: "openai", AccountKey: "acct-pace-1", Tool: "codex", LimitID: "codex",
			PrimaryWindowMinutes: 300, PrimaryUsedPercent: &p10, PrimaryResetsAt: &w1Res,
			Source: "codex-rollout",
		},
		{
			SampleID:   usage.DeterministicRateLimitID("m1", "codex-rollout", "openai", "acct-pace-2", "codex", now.Add(-5*time.Minute).Format(time.RFC3339Nano), "2"),
			ObservedAt: now.Add(-5 * time.Minute),
			MachineID:  "m1", Provider: "openai", AccountKey: "acct-pace-2", Tool: "codex", LimitID: "codex",
			PrimaryWindowMinutes: 300, PrimaryUsedPercent: &p995, PrimaryResetsAt: &w2Res,
			Source: "codex-rollout",
		},
		{
			SampleID:   usage.DeterministicRateLimitID("m1", "codex-rollout", "openai", "acct-pace-expired", "codex", time.Date(2026, 12, 3, 12, 30, 0, 0, time.UTC).Format(time.RFC3339Nano), "3"),
			ObservedAt: time.Date(2026, 12, 3, 12, 30, 0, 0, time.UTC),
			MachineID:  "m1", Provider: "openai", AccountKey: "acct-pace-expired", Tool: "codex", LimitID: "codex",
			PrimaryWindowMinutes: 300, PrimaryUsedPercent: &p40, PrimaryResetsAt: &w3Res,
			Source: "codex-rollout",
		},
	}); err != nil {
		t.Fatal(err)
	}

	ins, err := store.Insights(ctx, AnalyticsQuery{Period: "7d", Now: now})
	if err != nil {
		t.Fatal(err)
	}
	byAcct := map[string]SubscriptionUtilization{}
	for _, u := range ins.Forensics.SubscriptionUtilization {
		byAcct[u.AccountKey] = u
	}

	u1 := byAcct["acct-pace-1"]
	if u1.Live5h == nil || !u1.Live5h.HasPace {
		t.Fatalf("expected active pace on acct-pace-1, got %+v", u1.Live5h)
	}
	if !almostEqualUtil(u1.Live5h.ElapsedPct, 20.0, 0.05) || !almostEqualUtil(u1.Live5h.PaceDeltaPct, -10.0, 0.05) || !almostEqualUtil(u1.Live5h.ProjectedEndPct, 50.0, 0.1) || u1.Live5h.ProjectedHitUnix != 0 {
		t.Fatalf("unexpected acct-pace-1 Live5h pace: %+v", u1.Live5h)
	}

	u2 := byAcct["acct-pace-2"]
	if u2.Live5h == nil || !u2.Live5h.HasPace || u2.Live5h.ProjectedHitUnix != now.Unix() {
		t.Fatalf("expected ProjectedHitUnix == now.Unix() (%d) when UsedPct>=99, got %+v", now.Unix(), u2.Live5h)
	}

	u3 := byAcct["acct-pace-expired"]
	if u3.Live5h == nil || !u3.Live5h.ResetPassed || u3.Live5h.HasPace || u3.Live5h.ElapsedPct != 0 || u3.Live5h.ProjectedEndPct != 0 || u3.Live5h.ProjectedHitUnix != 0 || u3.Live5h.PaceDeltaPct != 0 {
		t.Fatalf("expected ResetPassed=true to clear all pace fields, got %+v", u3.Live5h)
	}
}

func TestFiveHourCompletionAndZeroPollution(t *testing.T) {
	store := openCompletionTestStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 3, 20, 0, 0, 0, time.UTC)

	_, err := store.UpsertSubscription(ctx, Subscription{
		Label:        "Claude Max",
		Provider:     "anthropic",
		AccountLabel: "acct-claude-5h",
		BillingMode:  BillingModeSubscription,
		MonthlyUSD:   200,
		BillingDay:   1,
		StartDate:    "2026-12-01",
	})
	if err != nil {
		t.Fatal(err)
	}

	// 4 real 5h windows + 2 idle 0% clusters + 1 duplicate hit-only boundary:
	// W1: continuous 30% (not exhausted)
	// W2: continuous 96% (exhausted >=95%, not hit)
	// W3: continuous 100% hit at 120m (exhausted, hit) + duplicate transcript hit
	// W4: hit-only transcript boundary at 180m (exhausted, hit)
	// Expected sorted CompletedPct: [30, 96, 100, 100] -> median = 98.0, exhausted = 3/4 = 75.0%, medianMinsToCap = median(120, 180) = 150.0
	w1Start := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	w2Start := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	w3Start := time.Date(2026, 12, 3, 1, 0, 0, 0, time.UTC)
	w4Start := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	idle1Start := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	idle2Start := time.Date(2026, 11, 30, 18, 0, 0, 0, time.UTC)

	w1Res := w1Start.Add(5 * time.Hour).Unix()
	w2Res := w2Start.Add(5 * time.Hour).Unix()
	w3Res := w3Start.Add(5 * time.Hour).Unix()
	w4Res := w4Start.Add(5 * time.Hour).Unix()
	i1Res := idle1Start.Add(5 * time.Hour).Unix()
	i2Res := idle2Start.Add(5 * time.Hour).Unix()

	p0, p02, p30, p96, p100 := 0.0, 0.02, 30.0, 96.0, 100.0
	samples := []usage.RateLimitSample{
		{
			SampleID: "i1", ObservedAt: idle1Start.Add(30 * time.Minute),
			MachineID: "m1", Provider: "anthropic", AccountKey: "acct-claude-5h", Tool: "claude-code", LimitID: "claude",
			PrimaryWindowMinutes: 300, PrimaryUsedPercent: &p0, PrimaryResetsAt: &i1Res, Source: "claude-statusline",
		},
		{
			SampleID: "i2", ObservedAt: idle2Start.Add(30 * time.Minute),
			MachineID: "m1", Provider: "anthropic", AccountKey: "acct-claude-5h", Tool: "claude-code", LimitID: "claude",
			PrimaryWindowMinutes: 300, PrimaryUsedPercent: &p02, PrimaryResetsAt: &i2Res, Source: "claude-statusline",
		},
		{
			SampleID: "w1", ObservedAt: w1Start.Add(60 * time.Minute),
			MachineID: "m1", Provider: "anthropic", AccountKey: "acct-claude-5h", Tool: "claude-code", LimitID: "claude",
			PrimaryWindowMinutes: 300, PrimaryUsedPercent: &p30, PrimaryResetsAt: &w1Res, Source: "claude-statusline",
		},
		{
			SampleID: "w2", ObservedAt: w2Start.Add(200 * time.Minute),
			MachineID: "m1", Provider: "anthropic", AccountKey: "acct-claude-5h", Tool: "claude-code", LimitID: "claude",
			PrimaryWindowMinutes: 300, PrimaryUsedPercent: &p96, PrimaryResetsAt: &w2Res, Source: "claude-statusline",
		},
		{
			SampleID: "w3", ObservedAt: w3Start.Add(120 * time.Minute),
			MachineID: "m1", Provider: "anthropic", AccountKey: "acct-claude-5h", Tool: "claude-code", LimitID: "claude",
			PrimaryWindowMinutes: 300, PrimaryUsedPercent: &p100, PrimaryResetsAt: &w3Res, IsHit: true, HitWindow: "5h", Source: "claude-statusline",
		},
		{
			SampleID: "w3-dup", ObservedAt: w3Start.Add(121 * time.Minute),
			MachineID: "m1", Provider: "anthropic", AccountKey: "acct-claude-5h", Tool: "claude-code", LimitID: "claude",
			PrimaryWindowMinutes: 300, PrimaryResetsAt: &w3Res, IsHit: true, HitWindow: "5h", Source: "claude-transcript",
		},
		{
			SampleID: "w4", ObservedAt: w4Start.Add(180 * time.Minute),
			MachineID: "m1", Provider: "anthropic", AccountKey: "acct-claude-5h", Tool: "claude-code", LimitID: "claude",
			PrimaryWindowMinutes: 300, PrimaryResetsAt: &w4Res, IsHit: true, HitWindow: "5h", Source: "claude-transcript",
		},
	}
	if _, err := store.IngestRateLimits(ctx, samples); err != nil {
		t.Fatal(err)
	}

	ins, err := store.Insights(ctx, AnalyticsQuery{Period: "7d", Now: now})
	if err != nil {
		t.Fatal(err)
	}
	var c *CompletionTrends
	for _, u := range ins.Forensics.SubscriptionUtilization {
		if u.AccountKey == "acct-claude-5h" && u.Completion != nil {
			c = u.Completion
			break
		}
	}
	if c == nil {
		t.Fatalf("expected CompletionTrends for acct-claude-5h")
	}
	if c.FiveHourCount != 4 || len(c.FiveHourWindows) != 4 {
		t.Fatalf("FiveHourCount=%d len=%d, want 4 (idle 0%% and duplicate hit excluded)", c.FiveHourCount, len(c.FiveHourWindows))
	}
	if !c.HasFiveHourMedian || !almostEqualUtil(c.FiveHourMedianPct, 98.0, 0.01) {
		t.Fatalf("FiveHourMedianPct = %v (has=%v), want 98.0", c.FiveHourMedianPct, c.HasFiveHourMedian)
	}
	if c.FiveHourExhaustedCount != 3 || !almostEqualUtil(c.FiveHourExhaustedRate, 75.0, 0.01) {
		t.Fatalf("FiveHourExhaustedCount=%d rate=%v, want 3 / 75.0%%", c.FiveHourExhaustedCount, c.FiveHourExhaustedRate)
	}
	if !c.HasFiveHourMinsToCap || !almostEqualUtil(c.FiveHourMedianMinsToCap, 150.0, 0.01) {
		t.Fatalf("FiveHourMedianMinsToCap = %v (has=%v), want 150.0", c.FiveHourMedianMinsToCap, c.HasFiveHourMinsToCap)
	}
}

func TestTokenQuotaEfficiencyAndModelBurnComponents(t *testing.T) {
	store := openCompletionTestStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 3, 18, 0, 0, 0, time.UTC)

	// Sub 1: continuous 5h (50% used) + continuous 7d (25% used) + 2 sessions, 4 user turns (tasks).
	_, err := store.UpsertSubscription(ctx, Subscription{
		Label:        "Codex Plus",
		Provider:     "openai",
		AccountLabel: "acct-tq-cont",
		BillingMode:  BillingModeSubscription,
		MonthlyUSD:   20,
		BillingDay:   1,
		StartDate:    "2026-12-01",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Sub 2: configured weekly token budget fallback (no continuous 7d telemetry).
	_, err = store.UpsertSubscription(ctx, Subscription{
		Label:              "Configured Weekly",
		Provider:           "anthropic",
		AccountLabel:       "acct-tq-cfg",
		BillingMode:        BillingModeSubscription,
		MonthlyUSD:         100,
		WeeklyBudgetTokens: 20_000_000,
		BillingDay:         1,
		StartDate:          "2026-12-01",
	})
	if err != nil {
		t.Fatal(err)
	}

	w5Start := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	w5Res := w5Start.Add(5 * time.Hour).Unix()
	w7Res := time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC).Unix()

	// Total tokens for acct-tq-cont = 10,000,000 across 2 sessions, 4 tasks:
	// Input = 2,000,000, Output = 1,000,000, CacheRead = 6,000,000, CacheWrite = 500,000, Reasoning = 500,000.
	// 5h effectivePct = 50% -> Per1Pct5h = totals / 50 (Input=40k, Out=20k, CR=120k, Tot=200k), PerFull5h = totals * 2 (Tot=20M).
	// 7d effectivePct = 25% -> Per1PctWeekly = totals / 25 (Tot=400k), PerFullWeekly = totals * 4 (Tot=40M).
	// PerTask = totals / 4 (Tot=2.5M) -> Task5hQuotaPct = 2.5M / 20M * 100 = 12.5%, TaskWeeklyQuotaPct = 2.5M / 40M * 100 = 6.25%.
	// PerSession = totals / 2 (Tot=5M) -> Session5hQuotaPct = 25%, SessionWeeklyQuotaPct = 12.5%.
	// OutputInputRatio = 1M / 2M = 0.5; CacheReadShare = 6M / (2M + 6M + 0.5M) = 6/8.5.
	events := []usage.Event{
		{
			SchemaVersion: usage.SchemaVersion, EventID: "tq-1",
			Timestamp: w5Start.Add(20 * time.Minute), MachineID: "m1", SessionID: "s1",
			AccountKey: "acct-tq-cont", Provider: "openai", Model: "gpt-5", Tool: "codex",
			InputTokens: usage.Int64(1_000_000), OutputTokens: usage.Int64(500_000),
			CacheReadTokens: usage.Int64(3_000_000), CacheWriteTokens: usage.Int64(250_000),
			ReasoningTokens: usage.Int64(250_000), TotalTokens: usage.Int64(5_000_000),
			Cost:          usage.Float64(15.0),
			Metadata:      map[string]any{"tokemon_user_turns": 2},
			TokenAccuracy: usage.AccuracyReported,
			Source:        usage.Source{Adapter: "codex", AdapterVersion: "1.0"},
		},
		{
			SchemaVersion: usage.SchemaVersion, EventID: "tq-2",
			Timestamp: w5Start.Add(40 * time.Minute), MachineID: "m1", SessionID: "s2",
			AccountKey: "acct-tq-cont", Provider: "openai", Model: "gpt-5", Tool: "codex",
			InputTokens: usage.Int64(1_000_000), OutputTokens: usage.Int64(500_000),
			CacheReadTokens: usage.Int64(3_000_000), CacheWriteTokens: usage.Int64(250_000),
			ReasoningTokens: usage.Int64(250_000), TotalTokens: usage.Int64(5_000_000),
			Cost:          usage.Float64(15.0),
			Metadata:      map[string]any{"tokemon_user_turns": 2},
			TokenAccuracy: usage.AccuracyReported,
			Source:        usage.Source{Adapter: "codex", AdapterVersion: "1.0"},
		},
		{
			SchemaVersion: usage.SchemaVersion, EventID: "tq-cfg-1",
			Timestamp: now.Add(-2 * time.Hour), MachineID: "m1", SessionID: "scfg",
			AccountKey: "acct-tq-cfg", Provider: "anthropic", Model: "claude-sonnet-4-6", Tool: "claude-code",
			InputTokens: usage.Int64(2_000_000), OutputTokens: usage.Int64(500_000),
			CacheReadTokens: usage.Int64(7_500_000), TotalTokens: usage.Int64(10_000_000),
			Cost:          usage.Float64(20.0),
			Metadata:      map[string]any{"tokemon_user_turns": 5},
			TokenAccuracy: usage.AccuracyReported,
			Source:        usage.Source{Adapter: "claude-code", AdapterVersion: "1.0"},
		},
	}
	if _, err := store.Ingest(ctx, events); err != nil {
		t.Fatal(err)
	}

	p0, p50, s0, s25 := 0.0, 50.0, 0.0, 25.0
	if _, err := store.IngestRateLimits(ctx, []usage.RateLimitSample{
		{
			SampleID: "tq-s1", ObservedAt: w5Start.Add(5 * time.Minute),
			MachineID: "m1", Provider: "openai", AccountKey: "acct-tq-cont", Tool: "codex", Model: "gpt-5", LimitID: "codex",
			PrimaryWindowMinutes: 300, PrimaryUsedPercent: &p0, PrimaryResetsAt: &w5Res,
			SecondaryWindowMinutes: 10080, SecondaryUsedPercent: &s0, SecondaryResetsAt: &w7Res,
			Source: "codex-rollout",
		},
		{
			SampleID: "tq-s2", ObservedAt: w5Start.Add(50 * time.Minute),
			MachineID: "m1", Provider: "openai", AccountKey: "acct-tq-cont", Tool: "codex", Model: "gpt-5", LimitID: "codex",
			PrimaryWindowMinutes: 300, PrimaryUsedPercent: &p50, PrimaryResetsAt: &w5Res,
			SecondaryWindowMinutes: 10080, SecondaryUsedPercent: &s25, SecondaryResetsAt: &w7Res,
			Source: "codex-rollout",
		},
	}); err != nil {
		t.Fatal(err)
	}

	ins, err := store.Insights(ctx, AnalyticsQuery{Period: "7d", Now: now})
	if err != nil {
		t.Fatal(err)
	}

	byAcct := map[string]SubscriptionUtilization{}
	for _, u := range ins.Forensics.SubscriptionUtilization {
		byAcct[u.AccountKey] = u
	}

	tq := byAcct["acct-tq-cont"].TokenQuota
	if tq == nil || tq.Basis != "reported" || !tq.Has5h || !tq.HasWeekly {
		t.Fatalf("expected reported TokenQuota with 5h and weekly, got %+v", tq)
	}
	if tq.Per1Pct5h.InputTokens != 40_000 || tq.Per1Pct5h.OutputTokens != 20_000 || tq.Per1Pct5h.CacheReadTokens != 120_000 || tq.Per1Pct5h.TotalTokens != 200_000 {
		t.Fatalf("unexpected Per1Pct5h: %+v", tq.Per1Pct5h)
	}
	if tq.PerFull5h.InputTokens != 4_000_000 || tq.PerFull5h.OutputTokens != 2_000_000 || tq.PerFull5h.TotalTokens != 20_000_000 {
		t.Fatalf("unexpected PerFull5h: %+v", tq.PerFull5h)
	}
	if tq.Per1PctWeekly.TotalTokens != 400_000 || tq.PerFullWeekly.TotalTokens != 40_000_000 {
		t.Fatalf("unexpected weekly efficiency: 1pct=%+v full=%+v", tq.Per1PctWeekly, tq.PerFullWeekly)
	}
	if tq.PerTask == nil || tq.PerTask.TotalTokens != 2_500_000 || !tq.HasTask5hQuotaPct || !almostEqualUtil(tq.Task5hQuotaPct, 12.5, 0.01) || !tq.HasTaskWeeklyQuotaPct || !almostEqualUtil(tq.TaskWeeklyQuotaPct, 6.25, 0.01) {
		t.Fatalf("unexpected PerTask: %+v (5h=%v weekly=%v)", tq.PerTask, tq.Task5hQuotaPct, tq.TaskWeeklyQuotaPct)
	}
	if tq.PerSession == nil || tq.PerSession.TotalTokens != 5_000_000 || !tq.HasSession5hQuotaPct || !almostEqualUtil(tq.Session5hQuotaPct, 25.0, 0.01) || !tq.HasSessionWeeklyQuotaPct || !almostEqualUtil(tq.SessionWeeklyQuotaPct, 12.5, 0.01) {
		t.Fatalf("unexpected PerSession: %+v (5h=%v weekly=%v)", tq.PerSession, tq.Session5hQuotaPct, tq.SessionWeeklyQuotaPct)
	}
	if !almostEqualUtil(tq.OutputInputRatio, 0.5, 0.001) || !almostEqualUtil(tq.CacheReadShare, 6_000_000.0/8_500_000.0, 0.001) {
		t.Fatalf("unexpected ratios: out/in=%v cacheShare=%v", tq.OutputInputRatio, tq.CacheReadShare)
	}

	// Configured weekly budget fallback: 10M observed scaled to 20M WeeklyBudgetTokens (2x).
	uCfg := byAcct["acct-tq-cfg"]
	tqCfg := uCfg.TokenQuota
	if tqCfg == nil || tqCfg.Basis != "configured" || !tqCfg.HasWeekly || tqCfg.Has5h {
		t.Fatalf("expected configured weekly TokenQuota, got %+v", tqCfg)
	}
	if tqCfg.PerFullWeekly.TotalTokens != 20_000_000 || tqCfg.PerFullWeekly.InputTokens != 4_000_000 || tqCfg.PerFullWeekly.OutputTokens != 1_000_000 || tqCfg.Per1PctWeekly.TotalTokens != 200_000 {
		t.Fatalf("unexpected configured PerFullWeekly/Per1PctWeekly: full=%+v 1pct=%+v", tqCfg.PerFullWeekly, tqCfg.Per1PctWeekly)
	}
	// Configured fallback weekly cycle must also populate Completion.WeeklyCycles chronologically.
	if uCfg.Completion == nil || len(uCfg.Completion.WeeklyCycles) != 1 || uCfg.Completion.WeeklyCycles[0].Basis != "configured" || !almostEqualUtil(uCfg.Completion.WeeklyCycles[0].CompletedPct, 50.0, 0.01) {
		t.Fatalf("expected configured fallback WeeklyCycle at 50%%, got %+v", uCfg.Completion)
	}

	// Verify ModelQuotaBurnRow component breakdowns in RateLimitForensics.
	if ins.Forensics.RateLimits == nil || len(ins.Forensics.RateLimits.ModelBurn) == 0 {
		t.Fatalf("expected ModelBurn rows in RateLimitForensics")
	}
	var gpt5Burn *ModelQuotaBurnRow
	for i := range ins.Forensics.RateLimits.ModelBurn {
		if ins.Forensics.RateLimits.ModelBurn[i].Model == "gpt-5-codex" || ins.Forensics.RateLimits.ModelBurn[i].Model == "gpt-5" {
			gpt5Burn = &ins.Forensics.RateLimits.ModelBurn[i]
			break
		}
	}
	if gpt5Burn == nil {
		t.Fatalf("expected gpt-5 ModelQuotaBurnRow, got %+v", ins.Forensics.RateLimits.ModelBurn)
	}
	if gpt5Burn.InputPerFull5h != 4_000_000 || gpt5Burn.OutputPerFull5h != 2_000_000 || gpt5Burn.CacheReadPerFull5h != 12_000_000 || gpt5Burn.InputPer1Pct5h != 40_000 || gpt5Burn.OutputPer1Pct5h != 20_000 {
		t.Fatalf("unexpected ModelQuotaBurnRow component breakdown: %+v", gpt5Burn)
	}
}
