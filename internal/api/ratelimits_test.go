package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/tokemon/tokemon/internal/catalog"
	"github.com/tokemon/tokemon/internal/database"
	"github.com/tokemon/tokemon/internal/usage"
)

func TestRateLimitBatchIngestPrivacyAndInsightsPanels(t *testing.T) {
	cat, err := catalog.Load(filepath.Join("..", "..", "catalog", "models.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	store, err := database.Open(t.TempDir()+"/tokemon.db", cat)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	srv, err := NewWithConfig(store, Config{IngestToken: "secret-ingest", DashboardToken: testDashboardToken})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	handler := srv.Handler()

	// 1. Unauthorized POST returns 401.
	req := httptest.NewRequest(http.MethodPost, "/api/v1/ratelimits/batch", strings.NewReader(`{"samples":[]}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthorized status = %d, want 401", rec.Code)
	}

	// 2. Privacy rejection: raw email or banner text returns 400 without echoing sensitive input.
	p100 := 100.0
	badBody, _ := json.Marshal(map[string]any{
		"samples": []usage.RateLimitSample{{
			SampleID:             "bad-email-sample",
			ObservedAt:           time.Now().UTC(),
			MachineID:            "m1",
			Provider:             "openai",
			AccountKey:           "alice@example.com",
			Tool:                 "codex",
			LimitID:              "codex",
			PrimaryWindowMinutes: 300,
			PrimaryUsedPercent:   &p100,
			Source:               "codex-rollout",
		}},
	})
	req = httptest.NewRequest(http.MethodPost, "/api/v1/ratelimits/batch", bytes.NewReader(badBody))
	req.Header.Set("Authorization", "Bearer secret-ingest")
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("privacy violation status = %d, want 400: %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "alice@example.com") {
		t.Fatalf("error echoed raw email: %s", rec.Body.String())
	}

	// 3. Seed realistic recent usage events (within 30d of time.Now()) and upload rate-limit samples via API.
	now := time.Now().UTC().Truncate(time.Minute)
	w1Start := now.Add(-48 * time.Hour)
	w1Reset := w1Start.Add(5 * time.Hour).Unix()
	w1WeekReset := w1Start.Add(5 * 24 * time.Hour).Unix()

	w2Start := now.Add(-24 * time.Hour)
	w2Reset := w2Start.Add(5 * time.Hour).Unix()

	cHit := now.Add(-10 * time.Hour)
	cReset5h := cHit.Add(2 * time.Hour).Unix()

	events := []usage.Event{
		{
			SchemaVersion: usage.SchemaVersion, EventID: "api-rl-ev-1",
			Timestamp: w1Start.Add(30 * time.Minute), MachineID: "m1", SessionID: "s-api-1",
			AccountKey: "openai-a96f03a9", Provider: "openai", Model: "gpt-5-codex", Tool: "codex",
			InputTokens: usage.Int64(18_000_000), OutputTokens: usage.Int64(2_000_000), TotalTokens: usage.Int64(20_000_000),
			Cost: usage.Float64(42.0), TokenAccuracy: usage.AccuracyReported,
			Source: usage.Source{Adapter: "codex", AdapterVersion: "0.6.0"},
		},
		{
			SchemaVersion: usage.SchemaVersion, EventID: "api-rl-ev-2",
			Timestamp: w2Start.Add(30 * time.Minute), MachineID: "m1", SessionID: "s-api-2",
			AccountKey: "openai-a96f03a9", Provider: "openai", Model: "gpt-5-mini", Tool: "codex",
			InputTokens: usage.Int64(45_000_000), OutputTokens: usage.Int64(5_000_000), TotalTokens: usage.Int64(50_000_000),
			Cost: usage.Float64(24.0), TokenAccuracy: usage.AccuracyReported,
			Source: usage.Source{Adapter: "codex", AdapterVersion: "0.6.0"},
		},
		{
			SchemaVersion: usage.SchemaVersion, EventID: "api-rl-ev-3",
			Timestamp: cHit.Add(-90 * time.Minute), MachineID: "m2", SessionID: "s-api-3",
			AccountKey: "anthropic-7683f964", Provider: "anthropic", Model: "claude-sonnet-4", Tool: "claude-code",
			InputTokens: usage.Int64(9_000_000), OutputTokens: usage.Int64(1_000_000), TotalTokens: usage.Int64(10_000_000),
			Cost: usage.Float64(19.5), TokenAccuracy: usage.AccuracyReported,
			Source: usage.Source{Adapter: "claude-code", AdapterVersion: "0.2.0"},
		},
	}
	if _, err := store.Ingest(context.Background(), events); err != nil {
		t.Fatal(err)
	}

	// Warm /plans cache BEFORE uploading rate limits to verify cache invalidation.
	warmReq := httptest.NewRequest(http.MethodGet, "/plans?period=30d", nil)
	warmReq.Header.Set("Authorization", "Bearer "+testDashboardToken)
	warmRec := httptest.NewRecorder()
	handler.ServeHTTP(warmRec, warmReq)
	if warmRec.Code != http.StatusOK {
		t.Fatalf("warm /plans status = %d", warmRec.Code)
	}

	p2, s50, s65 := 2.0, 50.0, 65.0
	p0, p50, s73 := 0.0, 50.0, 73.0
	batchPayload, _ := json.Marshal(map[string]any{
		"samples": []usage.RateLimitSample{
			{
				SampleID:   usage.DeterministicRateLimitID("m1", "codex-rollout", "openai", "openai-a96f03a9", "codex", w1Start.Add(5*time.Minute).Format(time.RFC3339Nano), "1"),
				ObservedAt: w1Start.Add(5 * time.Minute),
				MachineID:  "m1", Provider: "openai", AccountKey: "openai-a96f03a9", Tool: "codex", Model: "gpt-5-codex",
				LimitID: "codex", PlanType: "plus",
				PrimaryWindowMinutes: 300, PrimaryUsedPercent: &p2, PrimaryResetsAt: &w1Reset,
				SecondaryWindowMinutes: 10080, SecondaryUsedPercent: &s50, SecondaryResetsAt: &w1WeekReset,
				Source: "codex-rollout",
			},
			{
				SampleID:   usage.DeterministicRateLimitID("m1", "codex-rollout", "openai", "openai-a96f03a9", "codex", w1Start.Add(45*time.Minute).Format(time.RFC3339Nano), "2"),
				ObservedAt: w1Start.Add(45 * time.Minute),
				MachineID:  "m1", Provider: "openai", AccountKey: "openai-a96f03a9", Tool: "codex", Model: "gpt-5-codex",
				LimitID: "codex", PlanType: "plus",
				PrimaryWindowMinutes: 300, PrimaryUsedPercent: &p100, PrimaryResetsAt: &w1Reset,
				SecondaryWindowMinutes: 10080, SecondaryUsedPercent: &s65, SecondaryResetsAt: &w1WeekReset,
				IsHit: true, HitWindow: "5h", Source: "codex-rollout",
			},
			{
				SampleID:   usage.DeterministicRateLimitID("m1", "codex-rollout", "openai", "openai-a96f03a9", "codex", w2Start.Add(5*time.Minute).Format(time.RFC3339Nano), "3"),
				ObservedAt: w2Start.Add(5 * time.Minute),
				MachineID:  "m1", Provider: "openai", AccountKey: "openai-a96f03a9", Tool: "codex", Model: "gpt-5-mini",
				LimitID: "codex", PlanType: "plus",
				PrimaryWindowMinutes: 300, PrimaryUsedPercent: &p0, PrimaryResetsAt: &w2Reset,
				SecondaryWindowMinutes: 10080, SecondaryUsedPercent: &s65, SecondaryResetsAt: &w1WeekReset,
				Source: "codex-rollout",
			},
			{
				SampleID:   usage.DeterministicRateLimitID("m1", "codex-rollout", "openai", "openai-a96f03a9", "codex", w2Start.Add(45*time.Minute).Format(time.RFC3339Nano), "4"),
				ObservedAt: w2Start.Add(45 * time.Minute),
				MachineID:  "m1", Provider: "openai", AccountKey: "openai-a96f03a9", Tool: "codex", Model: "gpt-5-mini",
				LimitID: "codex", PlanType: "plus",
				PrimaryWindowMinutes: 300, PrimaryUsedPercent: &p50, PrimaryResetsAt: &w2Reset,
				SecondaryWindowMinutes: 10080, SecondaryUsedPercent: &s73, SecondaryResetsAt: &w1WeekReset,
				Source: "codex-rollout",
			},
			{
				SampleID:   usage.DeterministicRateLimitID("m2", "claude-transcript", "anthropic", "anthropic-7683f964", "claude", cHit.Format(time.RFC3339Nano), "5h"),
				ObservedAt: cHit,
				MachineID:  "m2", Provider: "anthropic", AccountKey: "anthropic-7683f964", Tool: "claude-code",
				LimitID:              "claude",
				PrimaryWindowMinutes: 300, PrimaryUsedPercent: &p100, PrimaryResetsAt: &cReset5h,
				IsHit: true, HitWindow: "5h", Source: "claude-transcript",
			},
		},
	})

	req = httptest.NewRequest(http.MethodPost, "/api/v1/ratelimits/batch", bytes.NewReader(batchPayload))
	req.Header.Set("Authorization", "Bearer secret-ingest")
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid batch status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	var res database.RateLimitIngestResult
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if res.Accepted != 5 || res.Duplicates != 0 {
		t.Fatalf("unexpected ingest result: %+v", res)
	}

	// Re-post same batch must be idempotent.
	req = httptest.NewRequest(http.MethodPost, "/api/v1/ratelimits/batch", bytes.NewReader(batchPayload))
	req.Header.Set("Authorization", "Bearer secret-ingest")
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("duplicate batch status = %d, want 200", rec.Code)
	}
	res = database.RateLimitIngestResult{}
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if res.Accepted != 0 || res.Duplicates != 5 {
		t.Fatalf("duplicate ingest result = %+v, want accepted=0 duplicates=5", res)
	}

	// 4. Verify GET /insights?tab=efficiency&period=30d renders Quota burn cleanly,
	// while 5-hour & weekly limit allowance is absent from Insights/Plans (moved to Overview).
	req = httptest.NewRequest(http.MethodGet, "/insights?tab=efficiency&period=30d", nil)
	req.Header.Set("Authorization", "Bearer "+testDashboardToken)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /insights?tab=efficiency status = %d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		"Quota burn",
		"In / 1% 5h",
		"Out / 1% 5h",
		"5.0×",
		"1.0×",
		"GPT-5 Codex",
		"claude-sonnet-4",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("GET /insights?tab=efficiency missing %q", want)
		}
	}
	for _, removed := range []string{"5-hour &amp; weekly limit allowance", `data-rl-timeline="1"`} {
		if strings.Contains(body, removed) {
			t.Errorf("GET /insights?tab=efficiency should not render %q", removed)
		}
	}
	if regexp.MustCompile(`(?i)\bknown\b`).MatchString(body) {
		t.Fatalf("GET /insights?tab=efficiency must not contain standalone word 'known'")
	}

	plansReq := httptest.NewRequest(http.MethodGet, "/plans?period=30d", nil)
	plansReq.Header.Set("Authorization", "Bearer "+testDashboardToken)
	plansRec := httptest.NewRecorder()
	handler.ServeHTTP(plansRec, plansReq)
	if plansRec.Code != http.StatusOK {
		t.Fatalf("GET /plans status = %d", plansRec.Code)
	}
	for _, removed := range []string{"5-hour &amp; weekly limit allowance", `data-rl-timeline="1"`} {
		if strings.Contains(plansRec.Body.String(), removed) {
			t.Errorf("GET /plans should not render %q", removed)
		}
	}

	// 5. Verify /api/v1/plans and /api/v1/insights/brief expose rate_limits forensics JSON.
	for _, path := range []string{"/api/v1/plans?period=30d", "/api/v1/insights/brief?period=30d"} {
		req = httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer "+testDashboardToken)
		rec = httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status = %d", path, rec.Code)
		}
		if !strings.Contains(rec.Body.String(), `"rate_limits"`) || !strings.Contains(rec.Body.String(), `"model_burn"`) {
			t.Fatalf("%s missing rate_limits payload: %s", path, rec.Body.String())
		}
	}
}

func TestRenderRateLimitTimelineFallbackWhenUnpriced(t *testing.T) {
	now := time.Date(2026, 12, 2, 18, 0, 0, 0, time.UTC)
	html := string(renderRateLimitTimelineHTML(&database.RateLimitForensics{
		Providers: []database.ProviderLimitSummary{{
			Provider:        "openai",
			ObservedWindows: 1,
			Median5hTokens:  25_000_000,
			Has5hAPIUSD:     false,
		}},
		Windows: []database.LimitWindowPoint{{
			Timestamp:           now,
			Date:                "2026-12-02",
			Label:               "Dec 2 · 18:00",
			Provider:            "openai",
			PrimaryModel:        "unpriced-experimental",
			DeltaPrimaryPct:     50,
			ObservedTokens:      12_500_000,
			ImpliedFull5hTokens: 25_000_000,
			HasAPIUSD:           false,
		}},
	}))
	if !strings.Contains(html, "Implied 5-hour token allowance over time") {
		t.Fatalf("expected token fallback title when unpriced, got: %s", html)
	}
	if strings.Contains(html, "$0.00") {
		t.Fatalf("unpriced timeline must not invent $0.00: %s", html)
	}
	if regexp.MustCompile(`(?i)\bknown\b`).MatchString(html) {
		t.Fatalf("timeline HTML must not contain standalone word 'known'")
	}
}

func TestRenderHourlySparklineAndWeeklyUtilizationChart(t *testing.T) {
	now := time.Date(2026, 12, 8, 17, 0, 0, 0, time.UTC)
	points := make([]database.HourlyUsagePoint, 24)
	for i := range points {
		points[i] = database.HourlyUsagePoint{
			StartUnix: now.Add(-time.Duration(23-i) * time.Hour).Unix(),
			HourLabel: now.Add(-time.Duration(23-i) * time.Hour).Format("15:04"),
			Tokens:    int64((i + 1) * 1000),
			APIUSD:    float64(i+1) * 0.1,
			HasCost:   true,
			Events:    1,
			Tasks:     int64(i%3 + 1),
		}
	}
	spark := string(renderHourlySparklineHTML(points))
	for _, want := range []string{`role="img"`, `aria-label=`, `<title>`, `24h hourly activity`, `class="sr-only"`} {
		if !strings.Contains(spark, want) {
			t.Fatalf("hourly sparkline missing %q: %s", want, spark)
		}
	}
	if renderHourlySparklineHTML(nil) != "" {
		t.Fatal("expected empty sparkline for nil points")
	}

	// Weekly utilization chart returns empty when no subscription has HasWeeklyPct.
	noPct := []database.SubscriptionUtilization{{
		Label: "Untracked",
		Weeks: []database.SubscriptionWeekRow{{WeekStart: "2026-12-01", WeekLabel: "Dec 1 – Dec 7", HasWeeklyPct: false}},
	}}
	if got := renderWeeklyUtilizationChartHTML(noPct); got != "" {
		t.Fatalf("expected empty weekly chart without HasWeeklyPct, got: %s", got)
	}

	withPct := []database.SubscriptionUtilization{{
		Label: "Claude Max",
		Weeks: []database.SubscriptionWeekRow{
			{WeekStart: "2026-12-08", WeekLabel: "Dec 8 – Dec 14", HasWeeklyPct: true, WeeklyUsedPct: 64.0},
			{WeekStart: "2026-12-01", WeekLabel: "Dec 1 – Dec 7", HasWeeklyPct: true, WeeklyUsedPct: 48.0},
		},
	}}
	wkChart := string(renderWeeklyUtilizationChartHTML(withPct))
	for _, want := range []string{`role="img"`, `aria-label=`, `<title>`, `100% ceiling`, `Claude Max`, `Dec 1 – Dec 7`, `Dec 8 – Dec 14`, `class="sr-only"`} {
		if !strings.Contains(wkChart, want) {
			t.Fatalf("weekly utilization chart missing %q: %s", want, wkChart)
		}
	}
}
