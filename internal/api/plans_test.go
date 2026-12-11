package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tokemon/tokemon/internal/catalog"
	"github.com/tokemon/tokemon/internal/database"
	"github.com/tokemon/tokemon/internal/usage"
)

type countingRecapProvider struct {
	calls atomic.Int64
	text  string
}

func (c *countingRecapProvider) Generate(context.Context, database.Insights) (string, error) {
	c.calls.Add(1)
	return c.text, nil
}

func TestPlansPageAPITrendsTokenQuotaAndInsightsDeclutter(t *testing.T) {
	cat, err := catalog.Load(filepath.Join("..", "..", "catalog", "models.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	store, err := database.Open(t.TempDir()+"/tokemon.db", cat)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	now := time.Now().UTC().Truncate(time.Minute)
	codexKey := usage.HashAccountID("openai", "plans-codex-acct")
	untrackedGoogleKey := usage.HashAccountID("google", "plans-google-untracked")

	if _, err := store.UpsertSubscription(context.Background(), database.Subscription{
		ID:                 "sub-codex-pro",
		Label:              "Codex Pro",
		Provider:           "openai",
		Tool:               "codex",
		AccountLabel:       codexKey,
		BillingMode:        database.BillingModeSubscription,
		MonthlyUSD:         200,
		WeeklyBudgetUSD:    150,
		WeeklyBudgetTokens: 40_000_000,
		StartDate:          now.AddDate(0, 0, -45).Format("2006-01-02"),
	}); err != nil {
		t.Fatal(err)
	}

	// Build 3 completed weekly reset cycles + 1 active current weekly cycle, plus 5h bursts,
	// so CompletionTrends, WeeklyPaceCurves, FiveHourWindows, and TokenQuotaEfficiency are all populated.
	var events []usage.Event
	var samples []usage.RateLimitSample

	completedPcts := []float64{40, 75, 100}
	for i, finalPct := range completedPcts {
		cycleReset := now.Add(-time.Duration(len(completedPcts)-i) * 7 * 24 * time.Hour)
		cycleStart := cycleReset.Add(-7 * 24 * time.Hour)
		w5Reset := cycleStart.Add(24 * time.Hour).Unix()

		evTime := cycleStart.Add(19 * time.Hour)
		events = append(events, usage.Event{
			SchemaVersion:   usage.SchemaVersion,
			EventID:         "plans-hist-ev-" + string(rune('a'+i)),
			Timestamp:       evTime,
			MachineID:       "m1",
			SessionID:       "sess-hist-" + string(rune('a'+i)),
			AccountKey:      codexKey,
			Provider:        "openai",
			Model:           "gpt-5-codex",
			Tool:            "codex",
			InputTokens:     usage.Int64(2_000_000),
			OutputTokens:    usage.Int64(400_000),
			CacheReadTokens: usage.Int64(6_000_000),
			ReasoningTokens: usage.Int64(80_000),
			TotalTokens:     usage.Int64(8_400_000),
			DurationMS:      usage.Int64(300_000),
			Cost:            usage.Float64(48.0),
			TokenAccuracy:   usage.AccuracyReported,
			Source:          usage.Source{Adapter: "codex", AdapterVersion: "0.6.0"},
			Metadata:        map[string]any{"tokemon_user_turns": 2, "tokemon_tool_calls": 10},
		})

		pStart := 5.0
		pEnd := 96.0
		if i == 0 {
			pEnd = 42.0
		}
		wMid := finalPct * 0.5
		wResetUnix := cycleReset.Unix()
		samples = append(samples,
			usage.RateLimitSample{
				SampleID:               usage.DeterministicRateLimitID("m1", "codex-rollout", "openai", codexKey, "codex", cycleStart.Add(19*time.Hour).Format(time.RFC3339Nano), "s1"),
				ObservedAt:             cycleStart.Add(19 * time.Hour),
				MachineID:              "m1",
				Provider:               "openai",
				AccountKey:             codexKey,
				Tool:                   "codex",
				Model:                  "gpt-5-codex",
				LimitID:                "codex",
				PlanType:               "pro",
				PrimaryWindowMinutes:   300,
				PrimaryUsedPercent:     &pStart,
				PrimaryResetsAt:        &w5Reset,
				SecondaryWindowMinutes: 10080,
				SecondaryUsedPercent:   &wMid,
				SecondaryResetsAt:      &wResetUnix,
				Source:                 "codex-rollout",
			},
			usage.RateLimitSample{
				SampleID:               usage.DeterministicRateLimitID("m1", "codex-rollout", "openai", codexKey, "codex", cycleStart.Add(22*time.Hour).Format(time.RFC3339Nano), "s2"),
				ObservedAt:             cycleStart.Add(22 * time.Hour),
				MachineID:              "m1",
				Provider:               "openai",
				AccountKey:             codexKey,
				Tool:                   "codex",
				Model:                  "gpt-5-codex",
				LimitID:                "codex",
				PlanType:               "pro",
				PrimaryWindowMinutes:   300,
				PrimaryUsedPercent:     &pEnd,
				PrimaryResetsAt:        &w5Reset,
				SecondaryWindowMinutes: 10080,
				SecondaryUsedPercent:   &finalPct,
				SecondaryResetsAt:      &wResetUnix,
				IsHit:                  finalPct >= 99,
				Source:                 "codex-rollout",
			},
		)
	}

	// Current live cycle + untracked Google account (with unknown quota cap).
	cur7dReset := now.Add(4*24*time.Hour + 6*time.Hour).Unix()
	cur5hReset := now.Add(2*time.Hour + 30*time.Minute).Unix()
	cur5hStartPct := 4.0
	cur5hPct := 42.0
	cur7dStartPct := 10.0
	cur7dPct := 62.0

	events = append(events,
		usage.Event{
			SchemaVersion:   usage.SchemaVersion,
			EventID:         "plans-cur-ev-1",
			Timestamp:       now.Add(-90 * time.Minute),
			MachineID:       "m1",
			SessionID:       "sess-cur-codex",
			AccountKey:      codexKey,
			Provider:        "openai",
			Model:           "gpt-5-codex",
			Tool:            "codex",
			InputTokens:     usage.Int64(1_500_000),
			OutputTokens:    usage.Int64(300_000),
			CacheReadTokens: usage.Int64(4_200_000),
			ReasoningTokens: usage.Int64(60_000),
			TotalTokens:     usage.Int64(6_000_000),
			DurationMS:      usage.Int64(240_000),
			Cost:            usage.Float64(36.0),
			TokenAccuracy:   usage.AccuracyReported,
			Source:          usage.Source{Adapter: "codex", AdapterVersion: "0.6.0"},
			Metadata:        map[string]any{"tokemon_user_turns": 3, "tokemon_tool_calls": 18},
		},
		usage.Event{
			SchemaVersion:   usage.SchemaVersion,
			EventID:         "plans-cur-ev-2",
			Timestamp:       now.Add(-40 * time.Minute),
			MachineID:       "m1",
			SessionID:       "sess-cur-google",
			AccountKey:      untrackedGoogleKey,
			Provider:        "google",
			Model:           "gemini-4-neon",
			Tool:            "antigravity",
			InputTokens:     usage.Int64(200_000),
			OutputTokens:    usage.Int64(40_000),
			CacheReadTokens: usage.Int64(500_000),
			TotalTokens:     usage.Int64(740_000),
			DurationMS:      usage.Int64(90_000),
			Cost:            usage.Float64(18.0),
			TokenAccuracy:   usage.AccuracyReported,
			Source:          usage.Source{Adapter: "antigravity", AdapterVersion: "0.3.0"},
			Metadata:        map[string]any{"tokemon_user_turns": 1, "tokemon_tool_calls": 4},
		},
	)
	samples = append(samples,
		usage.RateLimitSample{
			SampleID:               usage.DeterministicRateLimitID("m1", "codex-rollout", "openai", codexKey, "codex", now.Add(-110*time.Minute).Format(time.RFC3339Nano), "cur1"),
			ObservedAt:             now.Add(-110 * time.Minute),
			MachineID:              "m1",
			Provider:               "openai",
			AccountKey:             codexKey,
			Tool:                   "codex",
			Model:                  "gpt-5-codex",
			LimitID:                "codex",
			PlanType:               "pro",
			PrimaryWindowMinutes:   300,
			PrimaryUsedPercent:     &cur5hStartPct,
			PrimaryResetsAt:        &cur5hReset,
			SecondaryWindowMinutes: 10080,
			SecondaryUsedPercent:   &cur7dStartPct,
			SecondaryResetsAt:      &cur7dReset,
			Source:                 "codex-rollout",
		},
		usage.RateLimitSample{
			SampleID:               usage.DeterministicRateLimitID("m1", "codex-rollout", "openai", codexKey, "codex", now.Add(-20*time.Minute).Format(time.RFC3339Nano), "cur2"),
			ObservedAt:             now.Add(-20 * time.Minute),
			MachineID:              "m1",
			Provider:               "openai",
			AccountKey:             codexKey,
			Tool:                   "codex",
			Model:                  "gpt-5-codex",
			LimitID:                "codex",
			PlanType:               "pro",
			PrimaryWindowMinutes:   300,
			PrimaryUsedPercent:     &cur5hPct,
			PrimaryResetsAt:        &cur5hReset,
			SecondaryWindowMinutes: 10080,
			SecondaryUsedPercent:   &cur7dPct,
			SecondaryResetsAt:      &cur7dReset,
			Source:                 "codex-rollout",
		},
	)

	if _, err := store.Ingest(context.Background(), events); err != nil {
		t.Fatal(err)
	}
	if _, err := store.IngestRateLimits(context.Background(), samples); err != nil {
		t.Fatal(err)
	}

	recapStub := &countingRecapProvider{text: "AI recap text."}
	server, err := NewWithConfig(store, Config{
		DashboardToken:   testDashboardToken,
		AllowLoopbackDev: true,
	}, recapStub)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	handler := testHandler(server)

	// 1. GET /plans renders fleet KPIs, unified plan cards, pace projection, token-per-quota,
	// completion trend SVGs, allowance timelines, upgraded model burn table, and untracked quick-save.
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/plans?period=90d", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /plans = %d: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{
		`<h1>Plans &amp; quotas</h1>`,
		`href="/plans"`,
		`Avg Weekly Completion`,
		`Weekly Cap Hits`,
		`Median 5h Fill`,
		`Work Value`,
		`data-sub-util-panel`,
		`Codex Pro`,
		`Untracked`,
		`Save plan`,
		`On pace for`,
		`Token budget per quota unit`,
		`Per 1% of 5h`,
		`Full 5h cap`,
		`Per 1% of Weekly`,
		`Full 7d cap`,
		`Avg per Task vs Quota`,
		`Avg per Chat vs Quota`,
		`Weekly Reset-Cycle Completion`,
		`Weekly Burn-Down Pace Overlay`,
		`1:1 steady pace`,
		`5-Hour Window Completion History`,
		`5-hour &amp; weekly limit allowance`,
		`Model quota burn efficiency`,
		`In / 1% 5h`,
		`Out / 1% 5h`,
		`Harness ROI breakdown`,
		`Cap: <span class="unknown-value">Unknown</span>`,
		`/api/v1/plans`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("GET /plans missing %q", want)
		}
	}
	if regexp.MustCompile(`(?i)\bknown\b`).MatchString(body) {
		t.Fatal("GET /plans violated no-standalone-known invariant")
	}
	if calls := recapStub.calls.Load(); calls != 0 {
		t.Fatalf("GET /plans must NEVER invoke AI recap synthesis, got %d calls", calls)
	}

	// 2. GET /api/v1/plans returns complete JSON and NEVER invokes AI synthesis.
	apiRec := httptest.NewRecorder()
	handler.ServeHTTP(apiRec, httptest.NewRequest(http.MethodGet, "/api/v1/plans?period=90d", nil))
	if apiRec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/plans = %d: %s", apiRec.Code, apiRec.Body.String())
	}
	if calls := recapStub.calls.Load(); calls != 0 {
		t.Fatalf("GET /api/v1/plans must NEVER invoke AI recap synthesis, got %d calls", calls)
	}

	var apiResp PlansAPIResponse
	if err := json.Unmarshal(apiRec.Body.Bytes(), &apiResp); err != nil {
		t.Fatalf("unmarshal /api/v1/plans: %v", err)
	}
	if apiResp.FleetSummary.PlanCount != 2 || apiResp.FleetSummary.TrackedCount != 1 {
		t.Fatalf("unexpected fleet_summary counts: %+v", apiResp.FleetSummary)
	}
	if !apiResp.FleetSummary.HasAvgWeeklyCompletion || apiResp.FleetSummary.WeeklyCompletedCycles != 3 || apiResp.FleetSummary.WeeklyCapHits != 1 {
		t.Fatalf("unexpected weekly fleet summary: %+v", apiResp.FleetSummary)
	}
	if !apiResp.FleetSummary.HasMedian5hCompletion || apiResp.FleetSummary.FiveHourTotalCount == 0 {
		t.Fatalf("unexpected 5h fleet summary: %+v", apiResp.FleetSummary)
	}
	if len(apiResp.SubscriptionUtilization) != 2 {
		t.Fatalf("expected 2 subscription_utilization items, got %d", len(apiResp.SubscriptionUtilization))
	}
	var foundCodex bool
	for _, u := range apiResp.SubscriptionUtilization {
		if u.SubscriptionID == "sub-codex-pro" {
			foundCodex = true
			if u.Completion == nil || len(u.Completion.WeeklyCycles) != 4 || len(u.Completion.WeeklyPaceCurves) == 0 {
				t.Fatalf("expected completion trends & pace curves for Codex Pro, got %+v", u.Completion)
			}
			if u.TokenQuota == nil || !u.TokenQuota.Has5h || !u.TokenQuota.HasWeekly || u.TokenQuota.PerTask == nil || u.TokenQuota.PerSession == nil {
				t.Fatalf("expected full token_quota breakdown for Codex Pro, got %+v", u.TokenQuota)
			}
		}
	}
	if !foundCodex {
		t.Fatal("missing sub-codex-pro in /api/v1/plans response")
	}

	// 3. GET /insights declutter check: no duplicated subscription/rate-limit panels,
	// header links to /plans, behavioral forensics & rhythm preserved.
	insRec := httptest.NewRecorder()
	handler.ServeHTTP(insRec, httptest.NewRequest(http.MethodGet, "/insights?period=90d", nil))
	if insRec.Code != http.StatusOK {
		t.Fatalf("GET /insights = %d", insRec.Code)
	}
	insBody := insRec.Body.String()
	for _, moved := range []string{
		`Subscription utilization &amp; work value`,
		`5-hour &amp; weekly limit allowance`,
		`Model quota burn efficiency`,
		`Subscription value multiplier`,
		`data-sub-util-panel`,
		`data-rl-panel`,
		`data-mult-panel`,
	} {
		if strings.Contains(insBody, moved) {
			t.Errorf("GET /insights should no longer contain moved plan/quota element %q", moved)
		}
	}
	for _, preserved := range []string{
		`href="/plans"`,
		`Plans &amp; quotas`,
		`Prompt cache survival`,
		`Context depth`,
		`Session archetypes`,
		`Model &amp; reasoning economics`,
		`24-hour rhythm`,
		`Weekday distribution`,
		`AI Reports`,
	} {
		if !strings.Contains(insBody, preserved) {
			t.Errorf("GET /insights missing preserved feature %q", preserved)
		}
	}
	// AI recap IS still used on /insights live tab.
	if calls := recapStub.calls.Load(); calls != 1 {
		t.Fatalf("expected /insights to invoke AI recap once, got %d", calls)
	}

	// 4. safeSubscriptionRedirect permits /plans and /plans?... while blocking open redirects.
	if got := safeSubscriptionRedirect("/plans?period=90d", "/settings"); got != "/plans?period=90d" {
		t.Fatalf("safeSubscriptionRedirect(/plans?period=90d) = %q", got)
	}
	if got := safeSubscriptionRedirect("https://evil.example/plans", "/settings"); got != "/settings" {
		t.Fatalf("safeSubscriptionRedirect allowed external URL: %q", got)
	}
}

func TestPlansEmptyState(t *testing.T) {
	store, err := database.Open(t.TempDir()+"/empty-plans.db", catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	server, err := newTestServer(store, "secret")
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()

	rec := httptest.NewRecorder()
	testHandler(server).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/plans", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /plans empty = %d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		`No subscription plans or quota telemetry in this window.`,
		`href="/settings#subscriptions"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("empty /plans missing %q", want)
		}
	}
	if regexp.MustCompile(`(?i)\bknown\b`).MatchString(body) {
		t.Fatal("empty /plans violated no-standalone-known invariant")
	}
}

func TestPlansFormattersAndCompletionSVGRenderers(t *testing.T) {
	if got := formatDurationMinutes(42); got != "42m" {
		t.Fatalf("formatDurationMinutes(42) = %q", got)
	}
	if got := formatDurationMinutes(135); got != "2h 15m" {
		t.Fatalf("formatDurationMinutes(135) = %q", got)
	}
	if got := formatTrendDelta(11.6); got != "+12 pts" {
		t.Fatalf("formatTrendDelta(11.6) = %q", got)
	}
	if got := formatTrendDelta(-4.2); got != "-4 pts" {
		t.Fatalf("formatTrendDelta(-4.2) = %q", got)
	}
	if got := formatTokenMixShort(&database.TokenMix{
		InputTokens:     48_000,
		OutputTokens:    14_000,
		CacheReadTokens: 1_200_000,
		TotalTokens:     1_262_000,
	}); got != "48K in · 14K out · 1.2M cache" {
		t.Fatalf("formatTokenMixShort = %q", got)
	}

	hitTime := time.Date(2026, 12, 11, 18, 0, 0, 0, time.UTC).Unix()
	pace := formatPaceProjection(&database.LiveQuotaWindow{
		WindowMinutes:    10080,
		HasPct:           true,
		HasPace:          true,
		UsedPct:          43,
		ElapsedPct:       34.3,
		PaceDeltaPct:     8.7,
		ProjectedEndPct:  125,
		ProjectedHitUnix: hitTime,
	}, "UTC")
	if !strings.Contains(pace, "Day 2.4 / 7") || !strings.Contains(pace, "+9 pts") || !strings.Contains(pace, "On pace for 100% by Fri 18:00") {
		t.Fatalf("formatPaceProjection = %q", pace)
	}

	sparePace := formatPaceProjection(&database.LiveQuotaWindow{
		WindowMinutes:   10080,
		HasPct:          true,
		HasPace:         true,
		UsedPct:         29,
		ElapsedPct:      50,
		PaceDeltaPct:    -21,
		ProjectedEndPct: 58,
	}, "UTC")
	if !strings.Contains(sparePace, "On pace for 58% · 42% spare") {
		t.Fatalf("spare formatPaceProjection = %q", sparePace)
	}

	trends := &database.CompletionTrends{
		WeeklyCycles: []database.WeeklyCyclePoint{
			{Label: "Nov 10 – Nov 17", ResetDate: "2026-11-17", CompletedPct: 35, UnusedPct: 65},
			{Label: "Nov 17 – Nov 24", ResetDate: "2026-11-24", CompletedPct: 100, UnusedPct: 0, HitCap: true},
			{Label: "Dec 1 – Dec 8", ResetDate: "2026-12-08", CompletedPct: 62, UnusedPct: 38, IsCurrent: true},
		},
		WeeklyPaceCurves: []database.WeeklyPaceCurve{
			{Label: "Nov 17 – Nov 24", Points: []database.PaceCurvePoint{{ElapsedPct: 0, UsedPct: 0}, {ElapsedPct: 80, UsedPct: 100}}},
			{Label: "Dec 1 – Dec 8", IsCurrent: true, Points: []database.PaceCurvePoint{{ElapsedPct: 0, UsedPct: 0}, {ElapsedPct: 40, UsedPct: 62}}},
		},
		FiveHourWindows: []database.FiveHourWindowPoint{
			{Label: "Dec 7 12:00", CompletedPct: 55},
			{Label: "Dec 8 14:00", CompletedPct: 98, HitCap: true, HasTimeToCap: true, MinutesToCap: 90},
		},
		FiveHourMedianPct: 76.5,
		HasFiveHourMedian: true,
	}

	wkSVG := string(renderWeeklyCycleCompletionHTML(trends, "Codex Pro"))
	for _, want := range []string{`role="img"`, `aria-label=`, `<title>`, `class="sr-only"`, `Nov 10 – Nov 17`, `Now`} {
		if !strings.Contains(wkSVG, want) {
			t.Errorf("weekly cycle SVG missing %q", want)
		}
	}
	paceSVG := string(renderWeeklyPaceCurveHTML(trends, "Codex Pro"))
	for _, want := range []string{`role="img"`, `aria-label=`, `<title>`, `class="sr-only"`, `1:1 steady pace`, `Current cycle`} {
		if !strings.Contains(paceSVG, want) {
			t.Errorf("weekly pace SVG missing %q", want)
		}
	}
	fhSVG := string(renderFiveHourCompletionHTML(trends, "Codex Pro"))
	for _, want := range []string{`role="img"`, `aria-label=`, `<title>`, `class="sr-only"`, `Median 76%`, `Dec 8 14:00`} {
		if !strings.Contains(fhSVG, want) {
			t.Errorf("5h completion SVG missing %q", want)
		}
	}
}

func TestPlansPageRendersConfiguredDollarWindowsAndUnknownCost(t *testing.T) {
	cat, err := catalog.Load(filepath.Join("..", "..", "catalog", "models.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	store, err := database.Open(t.TempDir()+"/tokemon.db", cat)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Minute)
	if _, err := store.UpsertSubscription(ctx, database.Subscription{
		ID:                "sub-opencode-go",
		Label:             "OpenCode Go",
		Provider:          "opencode",
		AccountLabel:      "acct-go",
		BillingMode:       database.BillingModeSubscription,
		MonthlyUSD:        10,
		FiveHourBudgetUSD: 3,
		WeeklyBudgetUSD:   7.5,
		WeeklyWindow:      database.WeeklyWindowRolling,
		MonthlyBudgetUSD:  15,
		StartDate:         now.AddDate(0, 0, -5).Format("2006-01-02"),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpsertSubscription(ctx, database.Subscription{
		ID:                "sub-unknown-cost",
		Label:             "Unpriced Plan",
		Provider:          "unknownprov",
		AccountLabel:      "acct-unpriced",
		BillingMode:       database.BillingModeSubscription,
		MonthlyUSD:        20,
		FiveHourBudgetUSD: 4,
		WeeklyBudgetUSD:   10,
		MonthlyBudgetUSD:  20,
		StartDate:         now.AddDate(0, 0, -5).Format("2006-01-02"),
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := store.Ingest(ctx, []usage.Event{
		{
			SchemaVersion: usage.SchemaVersion,
			EventID:       "ev-go-1",
			Timestamp:     now.Add(-30 * time.Minute),
			MachineID:     "m1",
			SessionID:     "s-go-1",
			AccountKey:    "acct-go",
			Provider:      "opencode",
			Model:         "kimi-k3",
			Tool:          "opencode",
			InputTokens:   usage.Int64(1000),
			TotalTokens:   usage.Int64(1000),
			Cost:          usage.Float64(1.5),
			TokenAccuracy: usage.AccuracyReported,
			Source:        usage.Source{Adapter: "opencode", AdapterVersion: "1.0"},
		},
		{
			SchemaVersion: usage.SchemaVersion,
			EventID:       "ev-unpriced-1",
			Timestamp:     now.Add(-30 * time.Minute),
			MachineID:     "m1",
			SessionID:     "s-unp-1",
			AccountKey:    "acct-unpriced",
			Provider:      "unknownprov",
			Model:         "mystery-model",
			Tool:          "opencode",
			InputTokens:   usage.Int64(2500),
			TotalTokens:   usage.Int64(2500),
			Cost:          nil,
			TokenAccuracy: usage.AccuracyReported,
			Source:        usage.Source{Adapter: "opencode", AdapterVersion: "1.0"},
		},
	}); err != nil {
		t.Fatal(err)
	}

	srv, err := NewWithConfig(store, Config{DashboardToken: testDashboardToken, AllowLoopbackDev: true})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	req := httptest.NewRequest(http.MethodGet, "/plans", nil)
	rec := httptest.NewRecorder()
	testHandler(srv).ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /plans = %d: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{
		`Monthly Cycle Window`,
		`Estimated`,
		`Rolling 5h window`,
		`Rolling 7d window`,
		`$1.50 used · $3.00 cap`,
		`$1.50 used · $7.50 cap`,
		`$1.50 used · $15.00 cap`,
		`name="five_hour_budget_usd"`,
		`name="weekly_window"`,
		`name="monthly_budget_usd"`,
		`cost unknown`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("GET /plans missing %q", want)
		}
	}
}
