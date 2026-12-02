package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/tokemon/tokemon/internal/catalog"
	"github.com/tokemon/tokemon/internal/database"
	insightai "github.com/tokemon/tokemon/internal/insights"
	"github.com/tokemon/tokemon/internal/usage"
)

func TestInsightsReportsAPIAndForensicRendering(t *testing.T) {
	cat, err := catalog.Load(filepath.Join("..", "..", "catalog", "models.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	store, err := database.Open(t.TempDir()+"/tokemon.db", cat)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	now := time.Now().UTC().Truncate(time.Second)
	var seed []usage.Event
	for i := 0; i < 6; i++ {
		cacheRead := int64(45_000)
		inTok := int64(2_000)
		if i == 0 || i == 4 {
			cacheRead = 0
			inTok = 50_000
		}
		gap := time.Duration(i*20) * time.Second
		if i >= 4 {
			gap += 6 * time.Minute
		}
		seed = append(seed, usage.Event{
			SchemaVersion:   usage.SchemaVersion,
			EventID:         "ins-rep-" + string(rune('a'+i)),
			Timestamp:       now.Add(-20*time.Minute + gap),
			MachineID:       "mac",
			SessionID:       "private-report-sess",
			Provider:        "google",
			Model:           "gemini-4-neon",
			Tool:            "antigravity",
			InputTokens:     usage.Int64(inTok),
			CacheReadTokens: usage.Int64(cacheRead),
			OutputTokens:    usage.Int64(4_000),
			ReasoningTokens: usage.Int64(2_000),
			TotalTokens:     usage.Int64(inTok + cacheRead + 4_000),
			TokenAccuracy:   usage.AccuracyReported,
			Source:          usage.Source{Adapter: "antigravity", AdapterVersion: "0.3.0"},
		})
	}
	if _, err := store.Ingest(context.Background(), seed); err != nil {
		t.Fatal(err)
	}

	server, err := newTestServer(store, "secret")
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()

	// 1. GET /api/v1/insights/brief returns metadata-only brief + author prompt.
	briefRec := httptest.NewRecorder()
	testHandler(server).ServeHTTP(briefRec, httptest.NewRequest(http.MethodGet, "/api/v1/insights/brief?period=30d", nil))
	if briefRec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/insights/brief = %d: %s", briefRec.Code, briefRec.Body.String())
	}
	if strings.Contains(briefRec.Body.String(), "private-report-sess") || !strings.Contains(briefRec.Body.String(), "cache_survival") {
		t.Fatalf("unexpected brief payload: %s", briefRec.Body.String())
	}

	// 2. POST /api/v1/insights/reports publishes a validated agent-authored report.
	v1, v2 := 96.2, 61.5
	publishBody, err := json.Marshal(map[string]any{
		"generator": "claude-code",
		"model":     "claude-opus-5-5",
		"spec": insightai.ReportSpec{
			SchemaVersion:    insightai.ReportSchemaVersion,
			Title:            "Agent Cache Eviction Study",
			Subtitle:         "30d window · Google vs Anthropic",
			Period:           "30d",
			Headline:         "Cache hit drops 34.7pp past 5 minutes",
			ExecutiveSummary: "Consecutive turns under 1 minute retain high cache hits while longer pauses trigger cold re-reads.",
			Metrics: []insightai.ReportMetric{
				{Label: "Cache Cliff", Value: "-34.7pp", Detail: "<30s vs 5–15m", Tone: "warm"},
			},
			Sections: []insightai.ReportSection{
				{
					ID:        "eviction-curve",
					Kicker:    "PROMPT CACHING",
					Title:     "Eviction cliff by idle gap",
					Narrative: "Measured across follow-up turns.",
					Callout:   &insightai.ReportCallout{Label: "SIGNAL", Text: "5m gap triggers re-reads.", Tone: "warm"},
					Chart: &insightai.ReportChart{
						Type:   "line",
						Title:  "Survival curve",
						Unit:   "%",
						Labels: []string{"<30s", "5–15m"},
						Series: []insightai.ReportSeries{{Name: "google", Tone: "sage", Values: []*float64{&v1, &v2}}},
					},
					DrillURL: "/analytics?period=30d&provider=google",
				},
			},
			Recommendations: []insightai.ReportRecommendation{
				{Title: "Batch follow-ups inside 2 minutes", Impact: "Avoid cold re-reads", Category: "Caching", Detail: "Keep turns close together."},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	postReq := httptest.NewRequest(http.MethodPost, "/api/v1/insights/reports", bytes.NewReader(publishBody))
	postReq.Header.Set("Content-Type", "application/json")
	postRec := httptest.NewRecorder()
	testHandler(server).ServeHTTP(postRec, postReq)
	if postRec.Code != http.StatusCreated {
		t.Fatalf("POST /api/v1/insights/reports = %d: %s", postRec.Code, postRec.Body.String())
	}
	var saved database.InsightReport
	if err := json.Unmarshal(postRec.Body.Bytes(), &saved); err != nil {
		t.Fatal(err)
	}
	if saved.ID == "" || saved.Generator != "claude-code" {
		t.Fatalf("unexpected saved report: %+v", saved)
	}

	// 3. Reject invalid report attempting to leak a local path.
	badReq := httptest.NewRequest(http.MethodPost, "/api/v1/insights/reports", strings.NewReader(`{"schema_version":"1","title":"Leak","headline":"Bad","executive_summary":"Read /Users/alice/secret","sections":[{"id":"s1","title":"T","narrative":"N"}]}`))
	badRec := httptest.NewRecorder()
	testHandler(server).ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("path-leaking report status = %d, want 400", badRec.Code)
	}

	// 4. GET /insights (default Live Telemetry tab) renders compact Latest Report
	// highlight + Live Forensic Lab WITHOUT repeating full report charts.
	pageRec := httptest.NewRecorder()
	testHandler(server).ServeHTTP(pageRec, httptest.NewRequest(http.MethodGet, "/insights?period=30d", nil))
	if pageRec.Code != http.StatusOK {
		t.Fatalf("GET /insights = %d: %s", pageRec.Code, pageRec.Body.String())
	}
	body := pageRec.Body.String()
	for _, want := range []string{
		"Agent Cache Eviction Study",
		"Cache hit drops 34.7pp past 5 minutes",
		"Prompt cache survival",
		"Subscription value multiplier",
		"Context depth",
		"Model &amp; reasoning economics",
		"Session archetypes",
		"viz-svg",
		"Open in AI Reports",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("/insights live tab missing %q", want)
		}
	}
	if strings.Contains(body, "private-report-sess") || strings.Contains(body, "session_id") {
		t.Fatal("/insights leaked session metadata")
	}
	if regexp.MustCompile(`(?i)\bknown\b`).MatchString(body) {
		t.Fatal("/insights violated no-standalone-known invariant")
	}

	// 4b. GET /insights?view=reports renders the dedicated Agent Report Studio
	// (including recommendations, SVG chart, and pin button) without repeating Live Lab.
	repRec := httptest.NewRecorder()
	testHandler(server).ServeHTTP(repRec, httptest.NewRequest(http.MethodGet, "/insights?view=reports&period=30d", nil))
	if repRec.Code != http.StatusOK {
		t.Fatalf("GET /insights?view=reports = %d: %s", repRec.Code, repRec.Body.String())
	}
	repBody := repRec.Body.String()
	for _, want := range []string{
		"Agent Cache Eviction Study",
		"Batch follow-ups inside 2 minutes",
		"Pin report",
		"viz-svg",
	} {
		if !strings.Contains(repBody, want) {
			t.Errorf("/insights?view=reports missing %q", want)
		}
	}
	if strings.Contains(repBody, "Live telemetry forensics") {
		t.Fatal("/insights?view=reports should not duplicate Live Forensic Lab charts")
	}
	if regexp.MustCompile(`(?i)\bknown\b`).MatchString(repBody) {
		t.Fatal("/insights?view=reports violated no-standalone-known invariant")
	}

	// 4c. Pin report & save a custom view, then verify both appear on ?view=saved.
	pinForm := url.Values{"csrf_token": {server.csrfToken()}, "period": {"30d"}, "pinned": {"1"}}
	pinReq := httptest.NewRequest(http.MethodPost, "/insights/reports/"+saved.ID+"/pin", strings.NewReader(pinForm.Encode()))
	pinReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	pinReq.Header.Set("Origin", "http://example.com")
	pinReq.Host = "example.com"
	pinRec := httptest.NewRecorder()
	testHandler(server).ServeHTTP(pinRec, pinReq)
	if pinRec.Code != http.StatusSeeOther {
		t.Fatalf("POST pin status = %d, want 303", pinRec.Code)
	}

	saveViewForm := url.Values{"csrf_token": {server.csrfToken()}, "name": {"Google 30d Cache"}, "view_mode": {"live"}, "period": {"30d"}, "provider": {"google"}}
	svReq := httptest.NewRequest(http.MethodPost, "/insights/views", strings.NewReader(saveViewForm.Encode()))
	svReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	svReq.Header.Set("Origin", "http://example.com")
	svReq.Host = "example.com"
	svRec := httptest.NewRecorder()
	testHandler(server).ServeHTTP(svRec, svReq)
	if svRec.Code != http.StatusSeeOther {
		t.Fatalf("POST save view status = %d, want 303", svRec.Code)
	}

	savedTabRec := httptest.NewRecorder()
	testHandler(server).ServeHTTP(savedTabRec, httptest.NewRequest(http.MethodGet, "/insights?view=saved&period=30d", nil))
	if savedTabRec.Code != http.StatusOK {
		t.Fatalf("GET /insights?view=saved = %d", savedTabRec.Code)
	}
	if !strings.Contains(savedTabRec.Body.String(), "Agent Cache Eviction Study") || !strings.Contains(savedTabRec.Body.String(), "Google 30d Cache") {
		t.Fatalf("/insights?view=saved missing pinned report or saved view")
	}
	if regexp.MustCompile(`(?i)\bknown\b`).MatchString(savedTabRec.Body.String()) {
		t.Fatal("/insights?view=saved violated no-standalone-known invariant")
	}

	// 4d. Settings Subscriptions + Frontend AI settings (live hot-swap + secret masked).
	subForm := url.Values{
		"csrf_token":   {server.csrfToken()},
		"action":       {"create"},
		"label":        {"Google AI Pro"},
		"provider":     {"google"},
		"tool":         {"antigravity"},
		"billing_mode": {"subscription"},
		"monthly_usd":  {"20"},
		"start_date":   {now.AddDate(0, 0, -15).Format("2006-01-02")},
	}
	subReq := httptest.NewRequest(http.MethodPost, "/settings/subscriptions", strings.NewReader(subForm.Encode()))
	subReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	subReq.Header.Set("Origin", "http://example.com")
	subReq.Host = "example.com"
	subRec := httptest.NewRecorder()
	testHandler(server).ServeHTTP(subRec, subReq)
	if subRec.Code != http.StatusSeeOther {
		t.Fatalf("POST /settings/subscriptions = %d: %s", subRec.Code, subRec.Body.String())
	}

	aiForm := url.Values{
		"csrf_token":  {server.csrfToken()},
		"action":      {"save"},
		"ai_base_url": {"http://yeti-cachy.llama-alnair.ts.net:8080/v1"},
		"ai_model":    {"inkling-2-mini"},
		"ai_api_mode": {"chat_completions"},
		"ai_api_key":  {"super-secret-ui-key"},
	}
	aiReq := httptest.NewRequest(http.MethodPost, "/settings/ai", strings.NewReader(aiForm.Encode()))
	aiReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	aiReq.Header.Set("Origin", "http://example.com")
	aiReq.Host = "example.com"
	aiRec := httptest.NewRecorder()
	testHandler(server).ServeHTTP(aiRec, aiReq)
	if aiRec.Code != http.StatusSeeOther {
		t.Fatalf("POST /settings/ai = %d: %s", aiRec.Code, aiRec.Body.String())
	}
	settingsRec := httptest.NewRecorder()
	testHandler(server).ServeHTTP(settingsRec, httptest.NewRequest(http.MethodGet, "/settings", nil))
	if settingsRec.Code != http.StatusOK {
		t.Fatalf("GET /settings = %d", settingsRec.Code)
	}
	settingsBody := settingsRec.Body.String()
	if !strings.Contains(settingsBody, "Google AI Pro") || !strings.Contains(settingsBody, "inkling-2-mini") {
		t.Fatal("/settings missing saved subscription or AI model")
	}
	if strings.Contains(settingsBody, "super-secret-ui-key") {
		t.Fatal("/settings leaked AI API key in rendered HTML")
	}

	// 5. POST /insights/reports/generate requires valid CSRF and creates a baseline snapshot.
	noCSRF := httptest.NewRequest(http.MethodPost, "/insights/reports/generate", strings.NewReader("period=30d"))
	noCSRF.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	noCSRFRec := httptest.NewRecorder()
	testHandler(server).ServeHTTP(noCSRFRec, noCSRF)
	if noCSRFRec.Code != http.StatusForbidden {
		t.Fatalf("generate without CSRF = %d, want 403", noCSRFRec.Code)
	}

	form := url.Values{"csrf_token": {server.csrfToken()}, "period": {"30d"}}
	genReq := httptest.NewRequest(http.MethodPost, "/insights/reports/generate", strings.NewReader(form.Encode()))
	genReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	genReq.Header.Set("Origin", "http://example.com")
	genReq.Host = "example.com"
	genRec := httptest.NewRecorder()
	testHandler(server).ServeHTTP(genRec, genReq)
	if genRec.Code != http.StatusSeeOther || !strings.Contains(genRec.Header().Get("Location"), "report=rep-") {
		t.Fatalf("POST /insights/reports/generate = %d loc=%q", genRec.Code, genRec.Header().Get("Location"))
	}

	// 6. DELETE /api/v1/insights/reports/{id} removes the report.
	delRec := httptest.NewRecorder()
	testHandler(server).ServeHTTP(delRec, httptest.NewRequest(http.MethodDelete, "/api/v1/insights/reports/"+saved.ID, nil))
	if delRec.Code != http.StatusNoContent {
		t.Fatalf("DELETE /api/v1/insights/reports/%s = %d, want 204", saved.ID, delRec.Code)
	}
}
