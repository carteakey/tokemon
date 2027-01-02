package api

import (
	"context"
	"encoding/json"
	"math"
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

	// 1. GET /plans renders Insights Plans tab with fleet KPIs, unified plan cards,
	// pace projection, token-per-quota, completion trend SVGs, and the add-plan editor,
	// while keeping existing query params valid and omitting the moved allowance section.
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/plans?period=90d&provider=openai", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /plans = %d: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{
		`<h1>Insights</h1>`,
		`<span>Plans</span>`,
		`<a class="nav-link active" href="/insights" aria-current="page">Insights</a>`,
		`Avg Weekly Completion`,
		`Weekly Cap Hits`,
		`Median 5h Fill`,
		`Work Value`,
		`data-sub-util-panel`,
		`Plan value`,
		`Codex Pro`,
		`On pace for`,
		`Tokens per quota`,
		`Per 1% of 5h`,
		`Full 5h cap`,
		`Per 1% of Weekly`,
		`Full 7d cap`,
		`Per task`,
		`Per chat`,
		`Weekly cycles`,
		`Pace overlay`,
		`1:1 steady pace`,
		`5h history`,
		`Harness ROI`,
		`How this is calculated`,
		`/api/v1/plans?period=90d&amp;provider=openai`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("GET /plans?period=90d&provider=openai missing %q", want)
		}
	}
	// Confirm /plans without provider filter also renders the untracked Google account with Unknown cap.
	allPlansRec := httptest.NewRecorder()
	handler.ServeHTTP(allPlansRec, httptest.NewRequest(http.MethodGet, "/plans?period=90d", nil))
	if allPlansRec.Code != http.StatusOK {
		t.Fatalf("GET /plans?period=90d = %d", allPlansRec.Code)
	}
	allPlansBody := allPlansRec.Body.String()
	for _, want := range []string{
		`Untracked`,
		`Save plan`,
		`Cap: <span class="unknown-value">Unknown</span>`,
	} {
		if !strings.Contains(allPlansBody, want) {
			t.Errorf("GET /plans?period=90d missing %q", want)
		}
	}
	for _, omitted := range []string{
		`5-hour &amp; weekly limit allowance`,
		`Quota burn`,
		`Cache survival`,
		`AI recap`,
	} {
		if strings.Contains(allPlansBody, omitted) {
			t.Errorf("GET /plans should not render %q", omitted)
		}
	}
	if regexp.MustCompile(`(?i)\bknown\b`).MatchString(allPlansBody) {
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

	// 3. Insights tab separation & declutter check:
	// - Patterns (default): rhythm + Session types, no Efficiency/Value/Reports/Allowance, no AI recap call.
	// - Efficiency: Cache survival, Context bloat, Reasoning cost, Quota burn, no Allowance, no AI recap call.
	// - Reports: on-demand AI recap, Generated reports compact empty line, hidden empty Pinned/Saved panels.
	insRec := httptest.NewRecorder()
	handler.ServeHTTP(insRec, httptest.NewRequest(http.MethodGet, "/insights?period=90d", nil))
	if insRec.Code != http.StatusOK {
		t.Fatalf("GET /insights = %d", insRec.Code)
	}
	insBody := insRec.Body.String()
	for _, moved := range []string{
		`Plan value`,
		`Harness ROI`,
		`5-hour &amp; weekly limit allowance`,
		`Quota burn`,
		`Cache survival`,
		`Context bloat`,
		`Reasoning cost`,
		`AI recap`,
		`data-sub-util-panel`,
		`data-rl-panel`,
		`data-mult-panel`,
	} {
		if strings.Contains(insBody, moved) {
			t.Errorf("GET /insights Patterns tab should not contain %q", moved)
		}
	}
	for _, preserved := range []string{
		`When you work`,
		`data-view-id="ins.weekday"`,
		`Events per session`,
		`Patterns`,
		`Efficiency`,
		`Plans`,
		`Reports`,
		`How this is calculated`,
	} {
		if !strings.Contains(insBody, preserved) {
			t.Errorf("GET /insights Patterns tab missing %q", preserved)
		}
	}
	if calls := recapStub.calls.Load(); calls != 0 {
		t.Fatalf("GET /insights Patterns tab must not invoke AI recap synthesis, got %d calls", calls)
	}

	effRec := httptest.NewRecorder()
	handler.ServeHTTP(effRec, httptest.NewRequest(http.MethodGet, "/insights?tab=efficiency&period=90d", nil))
	if effRec.Code != http.StatusOK {
		t.Fatalf("GET /insights?tab=efficiency = %d", effRec.Code)
	}
	effBody := effRec.Body.String()
	for _, want := range []string{`Cache survival`, `Context bloat`, `Reasoning cost`, `Quota burn`, `In / 1% 5h`, `Out / 1% 5h`} {
		if !strings.Contains(effBody, want) {
			t.Errorf("GET /insights?tab=efficiency missing %q", want)
		}
	}
	if strings.Contains(effBody, `5-hour &amp; weekly limit allowance`) {
		t.Fatal("GET /insights?tab=efficiency must not render 5-hour & weekly limit allowance")
	}
	if calls := recapStub.calls.Load(); calls != 0 {
		t.Fatalf("GET /insights?tab=efficiency must not invoke AI recap synthesis, got %d calls", calls)
	}

	repRec := httptest.NewRecorder()
	handler.ServeHTTP(repRec, httptest.NewRequest(http.MethodGet, "/insights?tab=reports&period=90d", nil))
	if repRec.Code != http.StatusOK {
		t.Fatalf("GET /insights?tab=reports = %d", repRec.Code)
	}
	repBody := repRec.Body.String()
	for _, want := range []string{`AI recap`, `Generated reports`, `No reports published yet`} {
		if !strings.Contains(repBody, want) {
			t.Errorf("GET /insights?tab=reports missing %q", want)
		}
	}
	for _, hiddenEmpty := range []string{`<h2>No visual report published yet</h2>`, `Pinned reports`, `Saved views`} {
		if strings.Contains(repBody, hiddenEmpty) {
			t.Errorf("GET /insights?tab=reports should hide empty panel %q", hiddenEmpty)
		}
	}
	if calls := recapStub.calls.Load(); calls != 0 || !strings.Contains(repBody, "recap=1") {
		t.Fatalf("report library should offer a recap without running it, got %d calls", calls)
	}
	repRec = httptest.NewRecorder()
	handler.ServeHTTP(repRec, httptest.NewRequest(http.MethodGet, "/insights?tab=reports&period=90d&recap=1", nil))
	if !strings.Contains(repRec.Body.String(), "AI recap text.") {
		t.Fatal("missing requested recap")
	}
	if calls := recapStub.calls.Load(); calls != 1 {
		t.Fatalf("expected /insights?tab=reports to invoke AI recap once, got %d", calls)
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
		`id="subscriptions"`, `id="add-plan"`, `No monthly subscriptions tracked`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("empty /plans missing %q", want)
		}
	}
	if strings.Contains(body, `5-hour &amp; weekly limit allowance`) {
		t.Fatal("empty /plans should not render 5-hour & weekly limit allowance")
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

func TestValueTabCompactSummarySortingAndIdleCollapse(t *testing.T) {
	items := []database.SubscriptionUtilization{
		{
			Key:     "sub:idle-1",
			Label:   "Idle Plan",
			Tracked: true,
			Summary: database.SubscriptionUtilSummary{TotalTokens: 0, TotalTasks: 0, TotalSessions: 0},
		},
		{
			Key:     "acct:low",
			Label:   "Low Account",
			Tracked: false,
			Summary: database.SubscriptionUtilSummary{TotalTokens: 100_000, TotalTasks: 2, TotalSessions: 1, TotalAPIUSD: 1.0, HasCost: true},
		},
		{
			Key:     "sub:high",
			Label:   "High Plan",
			Tracked: true,
			Summary: database.SubscriptionUtilSummary{TotalTokens: 5_000_000, TotalTasks: 20, TotalSessions: 4, TotalAPIUSD: 50.0, HasCost: true},
		},
	}
	groups := partitionPlanValue(items)
	if len(groups.Active) != 2 || groups.Active[0].Key != "sub:high" || groups.Active[1].Key != "acct:low" {
		t.Fatalf("unexpected Active ordering: %+v", groups.Active)
	}
	if len(groups.Idle) != 1 || groups.Idle[0].Key != "sub:idle-1" {
		t.Fatalf("unexpected Idle grouping: %+v", groups.Idle)
	}

	// Render the Value tab with an idle subscription + an active account and verify compact table + idle disclosure.
	store, err := database.Open(t.TempDir()+"/tokemon.db", catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	now := time.Now().UTC()
	if _, err := store.UpsertSubscription(ctx, database.Subscription{
		ID:          "sub-idle",
		Label:       "Idle Configured Plan",
		Provider:    "openai",
		BillingMode: database.BillingModeSubscription,
		MonthlyUSD:  20,
		StartDate:   now.Add(-10 * 24 * time.Hour).Format("2006-01-02"),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Ingest(ctx, []usage.Event{{
		SchemaVersion: usage.SchemaVersion,
		EventID:       "val-active-1",
		Timestamp:     now.Add(-1 * time.Hour),
		MachineID:     "m1",
		Provider:      "anthropic",
		Model:         "claude-sonnet-4-5",
		Tool:          "claude-code",
		SessionID:     "s1",
		InputTokens:   usage.Int64(100_000),
		OutputTokens:  usage.Int64(10_000),
		TotalTokens:   usage.Int64(110_000),
		Cost:          usage.Float64(1.2),
		TokenAccuracy: usage.AccuracyReported,
		Source:        usage.Source{Adapter: "claude-code", AdapterVersion: "1"},
	}}); err != nil {
		t.Fatal(err)
	}

	server, err := newTestServer(store, "secret")
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()

	rec := httptest.NewRecorder()
	testHandler(server).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/insights?tab=value&period=30d", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /insights?tab=value = %d: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{
		`class="util-table-head"`,
		`class="util-card util-row"`,
		`data-util-idle-group`,
		`1 idle account (zero activity in window)`,
		`Idle Configured Plan`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("/insights?tab=value missing %q", want)
		}
	}
}

func TestInsightsTabScopingAndCacheIsolation(t *testing.T) {
	store, err := database.Open(t.TempDir()+"/tokemon.db", catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	now := time.Now().UTC()
	if _, err := store.UpsertSubscription(ctx, database.Subscription{
		ID:          "sub-scope-test",
		Label:       "Scoped Plan",
		Provider:    "anthropic",
		BillingMode: database.BillingModeSubscription,
		MonthlyUSD:  20,
		StartDate:   now.Add(-10 * 24 * time.Hour).Format("2006-01-02"),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Ingest(ctx, []usage.Event{{
		SchemaVersion: usage.SchemaVersion,
		EventID:       "scope-ev-1",
		Timestamp:     now.Add(-2 * time.Hour),
		MachineID:     "m1",
		Provider:      "anthropic",
		Model:         "claude-sonnet-4-5",
		Tool:          "claude-code",
		SessionID:     "sess-scope-1",
		InputTokens:   usage.Int64(50_000),
		OutputTokens:  usage.Int64(5_000),
		TotalTokens:   usage.Int64(55_000),
		Cost:          usage.Float64(0.8),
		TokenAccuracy: usage.AccuracyReported,
		Source:        usage.Source{Adapter: "claude-code", AdapterVersion: "1"},
	}}); err != nil {
		t.Fatal(err)
	}

	server, err := newTestServer(store, "secret")
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()

	query := database.AnalyticsQuery{Period: "30d", Dimension: "projects"}
	patternsRes, err := server.cachedInsightsForScope(ctx, query, "patterns")
	if err != nil {
		t.Fatal(err)
	}
	if len(patternsRes.Hourly) == 0 || patternsRes.Forensics == nil || len(patternsRes.Forensics.SessionArchetypes) == 0 {
		t.Fatalf("patterns scope missing expected rhythm/archetypes: %+v", patternsRes)
	}
	if len(patternsRes.Forensics.SubscriptionUtilization) != 0 || len(patternsRes.Forensics.ModelEconomics) != 0 {
		t.Fatalf("patterns scope computed value/efficiency data unnecessarily: %+v", patternsRes.Forensics)
	}

	reportsRes, err := server.cachedInsightsForScope(ctx, query, "reports")
	if err != nil {
		t.Fatal(err)
	}
	if reportsRes.DataQuality.KnownEvents != 1 || reportsRes.Forensics != nil {
		t.Fatalf("reports scope unexpected result: quality=%+v forensics=%+v", reportsRes.DataQuality, reportsRes.Forensics)
	}

	valueRes, err := server.cachedInsightsForScope(ctx, query, "value")
	if err != nil {
		t.Fatal(err)
	}
	if valueRes.Forensics == nil || len(valueRes.Forensics.SubscriptionUtilization) == 0 {
		t.Fatalf("value scope missing SubscriptionUtilization: %+v", valueRes.Forensics)
	}
	if len(valueRes.Forensics.SessionArchetypes) != 0 || len(valueRes.Forensics.ModelEconomics) != 0 {
		t.Fatalf("value scope computed patterns/efficiency data unnecessarily: %+v", valueRes.Forensics)
	}
}

func TestPlanHomeCountsOnlyCurrentMonthlySubscriptions(t *testing.T) {
	store, err := database.Open(t.TempDir()+"/plans.db", catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	server, err := newTestServer(store, "secret")
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	ctx := context.Background()
	today := time.Now().In(store.Location())
	date := func(days int) string { return today.AddDate(0, 0, days).Format(time.DateOnly) }
	for _, sub := range []database.Subscription{
		{Label: "Monthly", MonthlyUSD: 22, StartDate: date(-2)},
		{Label: "Last day", MonthlyUSD: 5.75, StartDate: date(-20), EndDate: date(0)},
		{Label: "Later", MonthlyUSD: 39, StartDate: date(1)},
		{Label: "Ended", MonthlyUSD: 45, StartDate: date(-40), EndDate: date(-2)},
		{Label: "Metered", BillingMode: database.BillingModeAPI, StartDate: date(-2)},
		{Label: "Included", BillingMode: database.BillingModeFree, StartDate: date(-1)},
		{Label: "Trial", BillingMode: database.BillingModeTrial, MonthlyUSD: 3, StartDate: date(-1)},
	} {
		sub.Provider = "openai"
		if _, err := store.UpsertSubscription(ctx, sub); err != nil {
			t.Fatal(err)
		}
	}
	home, err := server.buildPlanHome(ctx, &insightsPageData{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if home.MonthlyUSD != 27.75 || len(home.Paid) != 2 || len(home.History) != 1 || len(home.Metered) != 1 || len(home.Scheduled) != 1 || len(home.Trials) != 1 || len(home.Included) != 1 {
		t.Fatalf("unexpected billing groups: %+v", home)
	}
}

// TestPlansAPICapGroupsJSONShape verifies that GET /api/v1/plans returns the
// grouped cap summaries (cap_groups) on rate_limits with first_observed /
// last_observed dates, per-group 5h/weekly medians, and the blends_groups
// flag on legacy provider summaries when multiple groups share a provider.
func TestPlansAPICapGroupsJSONShape(t *testing.T) {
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
	const acctPlus = "openai-aaaa1111"
	const acctPro = "openai-bbbb2222"

	if _, err := store.UpsertSubscription(ctx, database.Subscription{
		ID: "sub-plus", Label: "ChatGPT Plus", Provider: "openai", AccountLabel: acctPlus,
		BillingMode: database.BillingModeSubscription, MonthlyUSD: 20, BillingDay: 1,
		StartDate: "2026-12-01",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpsertSubscription(ctx, database.Subscription{
		ID: "sub-pro", Label: "ChatGPT Pro", Provider: "openai", AccountLabel: acctPro,
		BillingMode: database.BillingModeSubscription, MonthlyUSD: 200, BillingDay: 1,
		StartDate: "2026-12-01",
	}); err != nil {
		t.Fatal(err)
	}

	// Two accounts on different tiers with very different caps.
	ingestCapGroupWindow := func(id, accountKey string, windowEnd time.Time, tok int64, costUSD float64) {
		anchor := windowEnd.Add(2 * time.Hour).Unix()
		p2, p50 := 2.0, 50.0
		samples := []usage.RateLimitSample{
			{
				SampleID:   usage.DeterministicRateLimitID("m1", "codex-rollout", "openai", accountKey, "codex", windowEnd.Add(-20*time.Minute).Format(time.RFC3339Nano), id+"-a"),
				ObservedAt: windowEnd.Add(-20 * time.Minute),
				MachineID:  "m1", Provider: "openai", AccountKey: accountKey, Tool: "codex", Model: "gpt-5-codex",
				LimitID: "codex", PlanType: "plus",
				PrimaryWindowMinutes: 300, PrimaryUsedPercent: &p2, PrimaryResetsAt: &anchor,
				Source: "codex-rollout",
			},
			{
				SampleID:   usage.DeterministicRateLimitID("m1", "codex-rollout", "openai", accountKey, "codex", windowEnd.Format(time.RFC3339Nano), id+"-b"),
				ObservedAt: windowEnd,
				MachineID:  "m1", Provider: "openai", AccountKey: accountKey, Tool: "codex", Model: "gpt-5-codex",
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
			AccountKey: accountKey, Provider: "openai", Model: "gpt-5-codex", Tool: "codex",
			InputTokens: usage.Int64(tok * 4 / 5), OutputTokens: usage.Int64(tok / 5), TotalTokens: usage.Int64(tok),
			Cost: usage.Float64(costUSD), TokenAccuracy: usage.AccuracyReported,
			Source: usage.Source{Adapter: "codex", AdapterVersion: "0.6.0"},
		}
		if _, err := store.Ingest(ctx, []usage.Event{event}); err != nil {
			t.Fatalf("Ingest(%s): %v", id, err)
		}
	}

	ingestCapGroupWindow("plus", acctPlus, time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC), 5_000_000, 7.5) // implied $15
	ingestCapGroupWindow("pro", acctPro, time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC), 40_000_000, 60.0) // implied $120

	server, err := NewWithConfig(store, Config{
		DashboardToken:   testDashboardToken,
		AllowLoopbackDev: true,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	handler := testHandler(server)

	// --- JSON shape ---
	apiRec := httptest.NewRecorder()
	handler.ServeHTTP(apiRec, httptest.NewRequest(http.MethodGet, "/api/v1/plans?period=90d", nil))
	if apiRec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/plans = %d: %s", apiRec.Code, apiRec.Body.String())
	}

	var raw map[string]json.RawMessage
	if err := json.Unmarshal(apiRec.Body.Bytes(), &raw); err != nil {
		t.Fatalf("unmarshal top-level: %v", err)
	}
	rawRL, ok := raw["rate_limits"]
	if !ok {
		t.Fatal("/api/v1/plans response missing rate_limits")
	}
	var rlMap map[string]json.RawMessage
	if err := json.Unmarshal(rawRL, &rlMap); err != nil {
		t.Fatalf("unmarshal rate_limits: %v", err)
	}
	rawGroups, ok := rlMap["cap_groups"]
	if !ok {
		t.Fatal("rate_limits missing cap_groups key")
	}
	var groups []map[string]any
	if err := json.Unmarshal(rawGroups, &groups); err != nil {
		t.Fatalf("unmarshal cap_groups: %v", err)
	}
	if len(groups) != 2 {
		t.Fatalf("expected 2 cap_groups, got %d: %s", len(groups), string(rawGroups))
	}

	// Verify required JSON field names on each group.
	for _, g := range groups {
		for _, field := range []string{"provider", "dominant_model", "first_observed", "last_observed"} {
			if _, ok := g[field]; !ok {
				t.Errorf("cap_group missing %q field: %v", field, g)
			}
		}
	}

	// Verify the two tiers have distinct medians (isolation invariant).
	medians := make(map[string]float64)
	for _, g := range groups {
		acct, _ := g["account_key"].(string)
		if m, ok := g["median_5h_api_usd"].(float64); ok {
			medians[acct] = m
		}
	}
	if math.Abs(medians[acctPlus]-15.0) > 0.01 {
		t.Errorf("Plus account median_5h_api_usd = %v, want 15", medians[acctPlus])
	}
	if math.Abs(medians[acctPro]-120.0) > 0.01 {
		t.Errorf("Pro account median_5h_api_usd = %v, want 120", medians[acctPro])
	}

	// Verify blends_groups flag on the legacy provider summary.
	rawProviders, ok := rlMap["providers"]
	if !ok {
		t.Fatal("rate_limits missing providers key")
	}
	var providers []map[string]any
	if err := json.Unmarshal(rawProviders, &providers); err != nil {
		t.Fatalf("unmarshal providers: %v", err)
	}
	var foundBlends bool
	for _, p := range providers {
		if p["provider"] == "openai" {
			if b, ok := p["blends_groups"].(bool); ok && b {
				foundBlends = true
			}
		}
	}
	if !foundBlends {
		t.Error("openai provider summary missing blends_groups=true (two cap groups share this provider)")
	}

	// Also verify the typed response unmarshals cleanly (backwards compat).
	var typed PlansAPIResponse
	if err := json.Unmarshal(apiRec.Body.Bytes(), &typed); err != nil {
		t.Fatalf("unmarshal typed PlansAPIResponse: %v", err)
	}
	if typed.RateLimits == nil || len(typed.RateLimits.CapGroups) != 2 {
		t.Fatalf("typed RateLimits.CapGroups = %+v, want 2 groups", typed.RateLimits)
	}

	// --- UI rendering ---
	pageRec := httptest.NewRecorder()
	handler.ServeHTTP(pageRec, httptest.NewRequest(http.MethodGet, "/plans?period=90d", nil))
	if pageRec.Code != http.StatusOK {
		t.Fatalf("GET /plans = %d", pageRec.Code)
	}
	body := pageRec.Body.String()
	for _, want := range []string{
		`Rate limit caps`,
		`data-view-id="ins.cap-groups"`,
		`ChatGPT Plus`,
		`ChatGPT Pro`,
		`2026-12-03`,
		`2026-12-04`,
		`gpt-5-codex`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("GET /plans missing %q in cap groups section", want)
		}
	}
	// The blended-median warning must appear when BlendsGroups is set.
	if !strings.Contains(body, "blend") {
		t.Error("GET /plans missing blended-median warning for multi-group provider")
	}
}
