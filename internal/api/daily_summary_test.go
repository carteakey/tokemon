package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"html"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tokemon/tokemon/internal/catalog"
	"github.com/tokemon/tokemon/internal/database"
	insightai "github.com/tokemon/tokemon/internal/insights"
	"github.com/tokemon/tokemon/internal/usage"
)

type dailySynthesizerStub struct {
	calls atomic.Int64
	mu    chan struct{}
	delay time.Duration
	err   error
	reply insightai.Output
	last  insightai.Input
}

func (s *dailySynthesizerStub) Synthesize(ctx context.Context, input insightai.Input) (insightai.Output, error) {
	s.calls.Add(1)
	s.last = input
	if s.delay > 0 {
		select {
		case <-time.After(s.delay):
		case <-ctx.Done():
			return insightai.Output{}, ctx.Err()
		}
	}
	if s.err != nil {
		return insightai.Output{}, s.err
	}
	return s.reply, nil
}

func TestDailySummaryAPIAuthAndValidation(t *testing.T) {
	store, err := database.Open(t.TempDir()+"/tokemon.db", catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	server, err := newTestServer(store, "ingest-token")
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()

	anon := httptest.NewRecorder()
	server.Handler().ServeHTTP(anon, httptest.NewRequest(http.MethodGet, "/api/v1/summary/daily", nil))
	if anon.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous /api/v1/summary/daily status = %d, want %d", anon.Code, http.StatusUnauthorized)
	}

	authed := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/summary/daily", nil)
	req.SetBasicAuth("tokemon", testDashboardToken)
	server.Handler().ServeHTTP(authed, req)
	if authed.Code != http.StatusOK {
		t.Fatalf("authed /api/v1/summary/daily status = %d, want %d: %s", authed.Code, http.StatusOK, authed.Body.String())
	}

	invalid := httptest.NewRecorder()
	badReq := httptest.NewRequest(http.MethodGet, "/api/v1/summary/daily?date=not-a-date", nil)
	badReq.SetBasicAuth("tokemon", testDashboardToken)
	server.Handler().ServeHTTP(invalid, badReq)
	if invalid.Code != http.StatusBadRequest {
		t.Fatalf("invalid date status = %d, want %d: %s", invalid.Code, http.StatusBadRequest, invalid.Body.String())
	}
}

func TestDailySummaryAPIFixtureAndEmptyDay(t *testing.T) {
	loc, err := time.LoadLocation("America/Toronto")
	if err != nil {
		t.Fatal(err)
	}
	store, err := database.OpenWithLocation(t.TempDir()+"/tokemon.db", catalog.Empty(), loc)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	today := time.Now().In(loc)
	todayDate := today.Format("2006-01-02")
	dayStart := time.Date(today.Year(), today.Month(), today.Day(), 0, 0, 0, 0, loc)
	yesterday := dayStart.AddDate(0, 0, -1)

	events := []usage.Event{
		{
			SchemaVersion: usage.SchemaVersion,
			EventID:       "yest-1",
			Timestamp:     yesterday.Add(11 * time.Hour).UTC(),
			MachineID:     "secret-machine",
			Project:       "secret-project",
			Provider:      "anthropic",
			Model:         "claude-sonnet-4-5",
			Tool:          "claude-code",
			SessionID:     "sess-yest",
			TotalTokens:   usage.Int64(500),
			TokenAccuracy: usage.AccuracyReported,
			Source:        usage.Source{Adapter: "claude-code", AdapterVersion: "1"},
		},
		{
			SchemaVersion:   usage.SchemaVersion,
			EventID:         "today-1",
			Timestamp:       dayStart.Add(9*time.Hour + 15*time.Minute).UTC(),
			MachineID:       "secret-machine",
			Project:         "secret-project",
			Provider:        "anthropic",
			Model:           "claude-sonnet-4-5",
			Tool:            "claude-code",
			SessionID:       "secret-session-id",
			InputTokens:     usage.Int64(200),
			OutputTokens:    usage.Int64(100),
			CacheReadTokens: usage.Int64(700),
			TotalTokens:     usage.Int64(1000),
			Cost:            usage.Float64(0.25),
			TokenAccuracy:   usage.AccuracyReported,
			Source:          usage.Source{Adapter: "claude-code", AdapterVersion: "1"},
		},
	}
	if _, err := store.Ingest(context.Background(), events); err != nil {
		t.Fatal(err)
	}

	server, err := newTestServer(store, "")
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()

	// Default date (today in server-local reporting location).
	resp := httptest.NewRecorder()
	testHandler(server).ServeHTTP(resp, httptest.NewRequest(http.MethodGet, "/api/v1/summary/daily", nil))
	if resp.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", resp.Code, resp.Body.String())
	}

	var payload DailySummaryResponse
	if err := json.Unmarshal(resp.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if payload.Digest.Date != todayDate || payload.Digest.Timezone != "America/Toronto" {
		t.Fatalf("unexpected date/tz: %s / %s", payload.Digest.Date, payload.Digest.Timezone)
	}
	if payload.Digest.Tokens != 1000 || payload.Digest.Events != 1 || payload.Digest.Sessions != 1 {
		t.Fatalf("unexpected digest totals: %+v", payload.Digest)
	}
	if payload.NarrativeStatus != InsightsRecapDisabled || payload.Narrative != "" {
		t.Fatalf("unexpected narrative state: status=%q text=%q", payload.NarrativeStatus, payload.Narrative)
	}
	if len(payload.Bullets) < 3 || len(payload.Bullets) > 5 {
		t.Fatalf("expected 3-5 bullets, got %d: %v", len(payload.Bullets), payload.Bullets)
	}
	if len(payload.Digest.Projects) != 1 || payload.Digest.Projects[0].Name != "secret-project" {
		t.Fatalf("expected local breakdown to retain project name, got %+v", payload.Digest.Projects)
	}

	raw := resp.Body.String()
	for _, forbidden := range []string{`"prompt"`, `"response"`, `"title"`, `"source_code"`} {
		if strings.Contains(strings.ToLower(raw), forbidden) {
			t.Fatalf("response JSON leaked forbidden field %s: %s", forbidden, raw)
		}
	}

	// Explicit empty day in the past.
	emptyResp := httptest.NewRecorder()
	testHandler(server).ServeHTTP(emptyResp, httptest.NewRequest(http.MethodGet, "/api/v1/summary/daily?date=2025-01-01", nil))
	if emptyResp.Code != http.StatusOK {
		t.Fatalf("empty day status = %d, want 200", emptyResp.Code)
	}
	var emptyPayload DailySummaryResponse
	if err := json.Unmarshal(emptyResp.Body.Bytes(), &emptyPayload); err != nil {
		t.Fatal(err)
	}
	if emptyPayload.Digest.Events != 0 || emptyPayload.NarrativeStatus != InsightsRecapDisabled || len(emptyPayload.Bullets) == 0 {
		t.Fatalf("unexpected empty day payload: %+v", emptyPayload)
	}
}

func TestAggregateDailyAIInputPrivacy(t *testing.T) {
	pct := 25.0
	summary := database.DailySummary{
		Date:          "2026-12-10",
		Timezone:      "America/Toronto",
		Tokens:        1200,
		InputTokens:   200,
		OutputTokens:  100,
		CacheTokens:   900,
		Events:        5,
		Sessions:      2,
		EstimatedCost: database.CostSummary{Amount: 0.45, PricedTokens: 1200},
		FirstActivity: "2026-12-10T09:15:00-05:00",
		LastActivity:  "2026-12-10T17:45:00-05:00",
		Projects: []database.DailyBreakdown{
			{Name: "secret-project", Tokens: 900, Events: 3, Sessions: 1, Share: 0.75},
			{Name: "other-repo", Tokens: 300, Events: 2, Sessions: 1, Share: 0.25},
		},
		Harnesses: []database.DailyBreakdown{
			{Name: "secret-tool", Tokens: 1200, Events: 5, Sessions: 2, Share: 1.0},
		},
		Models: []database.DailyBreakdown{
			{Name: "secret-model", Tokens: 1200, Events: 5, Sessions: 2, Share: 1.0},
		},
		Machines: []database.DailyBreakdown{
			{Name: "secret-machine", Tokens: 1200, Events: 5, Sessions: 2, Share: 1.0},
		},
		LargestSession: &database.DailyLargestSession{
			SessionID: "secret-session-id",
			Project:   "secret-project",
			Tool:      "secret-tool",
			Model:     "secret-model",
			Machine:   "secret-machine",
			Provider:  "secret-provider",
			Tokens:    900,
			Events:    3,
			Share:     0.75,
		},
		Deltas: database.DailyDeltas{
			PreviousDate:        "2026-12-09",
			PreviousTokens:      960,
			HasPreviousDayData:  true,
			TokenDelta:          240,
			TokenDeltaPct:       &pct,
			SevenDayTotalTokens: 4200,
			SevenDayAvgTokens:   600,
			SevenDayActiveDays:  5,
			HasPrior7DayData:    true,
			SevenDayDeltaTokens: 600,
			SevenDayDeltaPct:    &pct,
		},
		DataQuality: database.InsightDataQuality{
			KnownEvents:   5,
			EventCoverage: 1.0,
			Confidence:    "high",
			Qualifier:     "all event totals are available in this window",
		},
	}

	input := AggregateDailyAIInput(summary)
	if _, err := insightai.ValidateInput(input); err != nil {
		t.Fatalf("AggregateDailyAIInput rejected by ValidateInput: %v", err)
	}
	encoded, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	payload := string(encoded)
	for _, forbidden := range []string{
		"secret-project", "other-repo", "secret-tool", "secret-model",
		"secret-machine", "secret-provider", "secret-session-id",
		`"prompt"`, `"response"`, `"title"`,
	} {
		if strings.Contains(payload, forbidden) {
			t.Fatalf("LLM payload leaked %q: %s", forbidden, payload)
		}
	}
	if !strings.Contains(payload, "top project 75% of 2") {
		t.Fatalf("expected anonymized distribution shape in payload: %s", payload)
	}
}

func TestDailySummaryNarrativeCacheAndStatuses(t *testing.T) {
	store, err := database.Open(t.TempDir()+"/tokemon.db", catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	day := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	if _, err := store.Ingest(context.Background(), []usage.Event{
		{
			SchemaVersion: usage.SchemaVersion,
			EventID:       "e1",
			Timestamp:     day,
			MachineID:     "secret-machine",
			Project:       "secret-project",
			Provider:      "anthropic",
			Model:         "secret-model",
			Tool:          "claude-code",
			SessionID:     "sess-1",
			TotalTokens:   usage.Int64(1000),
			TokenAccuracy: usage.AccuracyReported,
			Source:        usage.Source{Adapter: "claude-code", AdapterVersion: "1"},
		},
	}); err != nil {
		t.Fatal(err)
	}

	stub := &dailySynthesizerStub{
		reply: insightai.Output{
			Title:       "Steady day",
			Summary:     "1K tokens processed across 1 event.",
			EvidenceIDs: []string{"daily-volume"},
		},
	}
	server, err := NewWithConfigAndInsightsAI(store, Config{DashboardToken: testDashboardToken, AllowLoopbackDev: true}, stub)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()

	// 1. First API request generates and caches by (date, digestHash).
	resp1 := httptest.NewRecorder()
	testHandler(server).ServeHTTP(resp1, httptest.NewRequest(http.MethodGet, "/api/v1/summary/daily?date=2026-12-10", nil))
	if resp1.Code != http.StatusOK {
		t.Fatalf("status1 = %d: %s", resp1.Code, resp1.Body.String())
	}
	var out1 DailySummaryResponse
	if err := json.Unmarshal(resp1.Body.Bytes(), &out1); err != nil {
		t.Fatal(err)
	}
	if out1.NarrativeStatus != InsightsRecapGenerated || !strings.Contains(out1.Narrative, "Steady day") {
		t.Fatalf("unexpected generated narrative: %+v", out1)
	}
	if stub.calls.Load() != 1 {
		t.Fatalf("synthesizer calls = %d, want 1", stub.calls.Load())
	}
	// Verify names were absent from the actual synthesizer call.
	sentJSON, _ := json.Marshal(stub.last)
	for _, forbidden := range []string{"secret-project", "secret-machine", "secret-model"} {
		if strings.Contains(string(sentJSON), forbidden) {
			t.Fatalf("synthesizer received forbidden name %q: %s", forbidden, sentJSON)
		}
	}

	// 2. Second request for identical digest hits cache without calling synthesizer.
	resp2 := httptest.NewRecorder()
	testHandler(server).ServeHTTP(resp2, httptest.NewRequest(http.MethodGet, "/api/v1/summary/daily?date=2026-12-10", nil))
	if resp2.Code != http.StatusOK || stub.calls.Load() != 1 {
		t.Fatalf("expected cache hit; calls = %d", stub.calls.Load())
	}

	// 3. New ingest alters digest hash -> cache misses and synthesizer runs again.
	if _, err := store.Ingest(context.Background(), []usage.Event{
		{
			SchemaVersion: usage.SchemaVersion,
			EventID:       "e2",
			Timestamp:     day.Add(time.Hour),
			MachineID:     "secret-machine",
			Project:       "secret-project",
			Provider:      "anthropic",
			Model:         "secret-model",
			Tool:          "claude-code",
			SessionID:     "sess-2",
			TotalTokens:   usage.Int64(500),
			TokenAccuracy: usage.AccuracyReported,
			Source:        usage.Source{Adapter: "claude-code", AdapterVersion: "1"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	resp3 := httptest.NewRecorder()
	testHandler(server).ServeHTTP(resp3, httptest.NewRequest(http.MethodGet, "/api/v1/summary/daily?date=2026-12-10", nil))
	if resp3.Code != http.StatusOK || stub.calls.Load() != 2 {
		t.Fatalf("expected cache miss on changed digest; calls = %d", stub.calls.Load())
	}

	// 4. Failing synthesizer returns unavailable status + deterministic bullets.
	failingStub := &dailySynthesizerStub{err: errors.New("upstream error")}
	failingServer, err := NewWithConfigAndInsightsAI(store, Config{DashboardToken: testDashboardToken, AllowLoopbackDev: true}, failingStub)
	if err != nil {
		t.Fatal(err)
	}
	defer failingServer.Close()

	respErr := httptest.NewRecorder()
	testHandler(failingServer).ServeHTTP(respErr, httptest.NewRequest(http.MethodGet, "/api/v1/summary/daily?date=2026-12-10", nil))
	if respErr.Code != http.StatusOK {
		t.Fatalf("failing LLM should fall back to 200 deterministic digest, got %d", respErr.Code)
	}
	var outErr DailySummaryResponse
	if err := json.Unmarshal(respErr.Body.Bytes(), &outErr); err != nil {
		t.Fatal(err)
	}
	if outErr.NarrativeStatus != InsightsRecapUnavailable || outErr.Narrative != "" || len(outErr.Bullets) == 0 {
		t.Fatalf("unexpected fallback payload: %+v", outErr)
	}

	// 5. Page render helper never blocks on a slow/hanging LLM.
	slowStub := &dailySynthesizerStub{
		delay: 2 * time.Second,
		reply: insightai.Output{Title: "Slow", Summary: "Delayed.", EvidenceIDs: []string{"daily-volume"}},
	}
	slowServer, err := NewWithConfigAndInsightsAI(store, Config{DashboardToken: testDashboardToken, AllowLoopbackDev: true}, slowStub)
	if err != nil {
		t.Fatal(err)
	}
	defer slowServer.Close()

	start := time.Now()
	pageCard, err := slowServer.DailySummaryForPage(context.Background(), "2026-12-10")
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("DailySummaryForPage: %v", err)
	}
	if elapsed > 250*time.Millisecond {
		t.Fatalf("DailySummaryForPage blocked on slow LLM for %v", elapsed)
	}
	if len(pageCard.Bullets) == 0 || pageCard.NarrativeStatus != InsightsRecapUnavailable {
		t.Fatalf("expected immediate deterministic fallback on cold cache: %+v", pageCard)
	}
}

func TestDailySummaryTemplateRendering(t *testing.T) {
	store, err := database.Open(t.TempDir()+"/tokemon.db", catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	server, err := newTestServer(store, "")
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()

	pct := 12.5
	var activeBuf bytes.Buffer
	err = server.template.ExecuteTemplate(&activeBuf, "daily-summary", DailySummaryResponse{
		Digest: database.DailySummary{
			Date:     "2026-12-10",
			Timezone: "UTC",
			Tokens:   1500,
			Events:   3,
			Sessions: 1,
			Deltas: database.DailyDeltas{
				TokenDeltaPct: &pct,
			},
			DataQuality: database.InsightDataQuality{KnownEvents: 3},
		},
		Bullets:         []string{"1.5K tokens across 3 events and 1 session."},
		Narrative:       "Steady day — Volume increased modestly.",
		NarrativeStatus: InsightsRecapGenerated,
	})
	if err != nil {
		t.Fatalf("ExecuteTemplate active: %v", err)
	}
	rendered := html.UnescapeString(activeBuf.String())
	for _, want := range []string{"Daily summary", "1.5K", "+12.5%", "Steady day — Volume increased modestly.", "How this is calculated"} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("rendered daily-summary missing %q:\n%s", want, rendered)
		}
	}

	var emptyBuf bytes.Buffer
	err = server.template.ExecuteTemplate(&emptyBuf, "daily-summary", DailySummaryResponse{
		Digest: database.DailySummary{Date: "2026-12-10", Timezone: "UTC"},
	})
	if err != nil {
		t.Fatalf("ExecuteTemplate empty: %v", err)
	}
	if strings.TrimSpace(emptyBuf.String()) != "" {
		t.Fatalf("expected empty day panel to be hidden, got: %s", emptyBuf.String())
	}
}
