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

	// 4. GET /insights (default Patterns tab) renders When you work,
	// Events per session, and tabs without duplicating Efficiency/Value/Reports.
	pageRec := httptest.NewRecorder()
	testHandler(server).ServeHTTP(pageRec, httptest.NewRequest(http.MethodGet, "/insights?period=30d", nil))
	if pageRec.Code != http.StatusOK {
		t.Fatalf("GET /insights = %d: %s", pageRec.Code, pageRec.Body.String())
	}
	body := pageRec.Body.String()
	for _, want := range []string{
		`<span>Patterns</span>`,
		`<span>Efficiency</span>`,
		`<span>Plans</span>`,
		`<span>Reports</span>`,
		`When you work`,
		`data-view-id="ins.weekday"`,
		`Events per session`,
		`How this is calculated`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("/insights patterns tab missing %q", want)
		}
	}
	for _, moved := range []string{
		"Cache survival",
		"Context bloat",
		"Reasoning cost",
		"Plan value",
		"Harness ROI",
		"5-hour &amp; weekly limit allowance",
		"Quota burn",
		"Agent Cache Eviction Study",
	} {
		if strings.Contains(body, moved) {
			t.Errorf("/insights patterns tab should not contain %q", moved)
		}
	}
	if strings.Contains(body, "private-report-sess") || strings.Contains(body, "session_id") {
		t.Fatal("/insights leaked session metadata")
	}
	if regexp.MustCompile(`(?i)\bknown\b`).MatchString(body) {
		t.Fatal("/insights violated no-standalone-known invariant")
	}

	// 4a. GET /insights?tab=efficiency renders Cache survival, Context bloat, and Reasoning cost.
	effRec := httptest.NewRecorder()
	testHandler(server).ServeHTTP(effRec, httptest.NewRequest(http.MethodGet, "/insights?tab=efficiency&period=30d", nil))
	if effRec.Code != http.StatusOK {
		t.Fatalf("GET /insights?tab=efficiency = %d: %s", effRec.Code, effRec.Body.String())
	}
	effBody := effRec.Body.String()
	for _, want := range []string{
		"Cache survival",
		"Context bloat",
		"Reasoning cost",
		"viz-svg",
		"How this is calculated",
	} {
		if !strings.Contains(effBody, want) {
			t.Errorf("/insights?tab=efficiency missing %q", want)
		}
	}
	if regexp.MustCompile(`(?i)\bknown\b`).MatchString(effBody) {
		t.Fatal("/insights?tab=efficiency violated no-standalone-known invariant")
	}

	// 4b. GET /insights?tab=reports (and legacy ?view=reports) lists reports and opens details on selection
	// without duplicating Patterns/Efficiency/Value panels.
	for _, repPath := range []string{"/insights?tab=reports&period=30d", "/insights?view=reports&period=30d"} {
		repRec := httptest.NewRecorder()
		testHandler(server).ServeHTTP(repRec, httptest.NewRequest(http.MethodGet, repPath, nil))
		if repRec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d: %s", repPath, repRec.Code, repRec.Body.String())
		}
		repBody := repRec.Body.String()
		if !strings.Contains(repBody, "Generated reports") || !strings.Contains(repBody, "Agent Cache Eviction Study") ||
			!strings.Contains(repBody, "report="+saved.ID) || strings.Contains(repBody, "Batch follow-ups inside 2 minutes") || strings.Contains(repBody, "No reports published yet") {
			t.Fatalf("%s should list the saved report without opening it", repPath)
		}
		repRec = httptest.NewRecorder()
		testHandler(server).ServeHTTP(repRec, httptest.NewRequest(http.MethodGet, repPath+"&report="+saved.ID, nil))
		repBody = repRec.Body.String()
		for _, want := range []string{
			"All reports",
			"Agent Cache Eviction Study",
			"Batch follow-ups inside 2 minutes",
			"Pin report",
			"viz-svg",
		} {
			if !strings.Contains(repBody, want) {
				t.Errorf("%s missing %q", repPath, want)
			}
		}
		if strings.Contains(repBody, "Cache survival") || strings.Contains(repBody, "When you work") {
			t.Fatalf("%s should not duplicate Patterns/Efficiency panels", repPath)
		}
		if regexp.MustCompile(`(?i)\bknown\b`).MatchString(repBody) {
			t.Fatalf("%s violated no-standalone-known invariant", repPath)
		}
	}

	// 4c. Pin report & save a custom view, then verify both appear on ?tab=reports and legacy ?view=saved.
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

	saveViewForm := url.Values{"csrf_token": {server.csrfToken()}, "name": {"Google 30d Cache"}, "view_mode": {"efficiency"}, "period": {"30d"}, "provider": {"google"}}
	svReq := httptest.NewRequest(http.MethodPost, "/insights/views", strings.NewReader(saveViewForm.Encode()))
	svReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	svReq.Header.Set("Origin", "http://example.com")
	svReq.Host = "example.com"
	svRec := httptest.NewRecorder()
	testHandler(server).ServeHTTP(svRec, svReq)
	if svRec.Code != http.StatusSeeOther {
		t.Fatalf("POST save view status = %d, want 303", svRec.Code)
	}

	savedViews, err := store.ListSavedInsightViews(context.Background())
	if err != nil || len(savedViews) != 1 {
		t.Fatalf("saved views = %+v err = %v", savedViews, err)
	}
	if href := savedViewHref(savedViews[0]); resolveInsightsTab(httptest.NewRequest(http.MethodGet, href, nil)) != "efficiency" || !strings.Contains(href, "provider=google") {
		t.Fatalf("saved Efficiency view reopens at %q", href)
	}
	if legacy := savedViewHref(database.SavedInsightView{ViewMode: "live", Period: "7d"}); resolveInsightsTab(httptest.NewRequest(http.MethodGet, legacy, nil)) != "patterns" {
		t.Fatalf("legacy live view reopens at %q", legacy)
	}
	saveViewForm.Set("name", strings.Repeat("x", 81))
	overlongReq := httptest.NewRequest(http.MethodPost, "/insights/views", strings.NewReader(saveViewForm.Encode()))
	overlongReq.Header = svReq.Header
	overlongReq.Host = "example.com"
	overlongRec := httptest.NewRecorder()
	testHandler(server).ServeHTTP(overlongRec, overlongReq)
	if overlongRec.Code != http.StatusBadRequest {
		t.Fatalf("overlong view name status = %d, want 400", overlongRec.Code)
	}
	for _, savedPath := range []string{"/insights?tab=reports&period=30d", "/insights?view=saved&period=30d"} {
		savedTabRec := httptest.NewRecorder()
		testHandler(server).ServeHTTP(savedTabRec, httptest.NewRequest(http.MethodGet, savedPath, nil))
		if savedTabRec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d", savedPath, savedTabRec.Code)
		}
		savedBody := savedTabRec.Body.String()
		if !strings.Contains(savedBody, "Pinned reports") || !strings.Contains(savedBody, "Saved views") ||
			strings.Count(savedBody, "Agent Cache Eviction Study") != 1 || !strings.Contains(savedBody, "Google 30d Cache") {
			t.Fatalf("%s missing pinned report or saved view", savedPath)
		}
		if regexp.MustCompile(`(?i)\bknown\b`).MatchString(savedBody) {
			t.Fatalf("%s violated no-standalone-known invariant", savedPath)
		}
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
		"ai_base_url": {"http://gpu-box.example.ts.net:8080/v1"},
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
	if !strings.Contains(settingsBody, "inkling-2-mini") {
		t.Fatal("/settings missing saved AI model")
	}
	planRec := httptest.NewRecorder()
	testHandler(server).ServeHTTP(planRec, httptest.NewRequest(http.MethodGet, "/insights?tab=plans", nil))
	if planRec.Code != http.StatusOK || !strings.Contains(planRec.Body.String(), "Google AI Pro") {
		t.Fatal("Plans missing saved subscription")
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

func TestInsightsVisualUpgradeAnimationsSelectiveCacheAndAccountMultiplier(t *testing.T) {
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
	addSession := func(prefix, provider, model, tool string, cost float64) {
		offsets := []time.Duration{
			-25 * time.Minute,
			-24*time.Minute - 45*time.Second,
			-24*time.Minute - 10*time.Second,
			-22*time.Minute - 30*time.Second,
			-16 * time.Minute,
		}
		for i, off := range offsets {
			cr := int64(40_000)
			inTok := int64(2_000)
			if i == 0 {
				cr = 0
				inTok = 42_000
			}
			seed = append(seed, usage.Event{
				SchemaVersion:   usage.SchemaVersion,
				EventID:         prefix + "-" + string(rune('a'+i)),
				Timestamp:       now.Add(off),
				MachineID:       "mac",
				SessionID:       "sess-" + prefix,
				Provider:        provider,
				Model:           model,
				Tool:            tool,
				InputTokens:     usage.Int64(inTok),
				CacheReadTokens: usage.Int64(cr),
				OutputTokens:    usage.Int64(3_000),
				TotalTokens:     usage.Int64(inTok + cr + 3_000),
				Cost:            usage.Float64(cost),
				TokenAccuracy:   usage.AccuracyReported,
				Source:          usage.Source{Adapter: tool, AdapterVersion: "1.0"},
			})
		}
	}
	addSession("ant-cc", "anthropic", "claude-sonnet-4-6", "claude-code", 18.0)
	addSession("ant-ag", "anthropic", "claude-opus-4-6", "antigravity", 12.0)
	addSession("zai", "account:zai-start-plan", "glm-5", "opencode", 4.0)

	if _, err := store.Ingest(context.Background(), seed); err != nil {
		t.Fatal(err)
	}

	// Also save a report containing both line & scatter charts plus evidence/methodology.
	v1, v2 := 94.0, 62.5
	savedReport, err := store.SaveInsightReport(context.Background(), "claude-code", "claude-opus-5-5", insightai.ReportSpec{
		SchemaVersion:    insightai.ReportSchemaVersion,
		Title:            "Compact Telemetry Report",
		Period:           "30d",
		Headline:         "Anthropic holds 94% cache hit under 2m",
		ExecutiveSummary: "Fast turns stay cached; long pauses force re-reads.",
		Methodology:      "Metadata-only telemetry basis.",
		Sections: []insightai.ReportSection{
			{
				ID:        "sec-line",
				Kicker:    "CACHING",
				Title:     "Survival curve",
				Narrative: "Cache holds through 2m before decaying.",
				Evidence:  "Measured on 5 follow-up turns.",
				Chart: &insightai.ReportChart{
					Type:   "line",
					Title:  "Cache hit %",
					Unit:   "%",
					Labels: []string{"<30s", "5–15m"},
					Series: []insightai.ReportSeries{{Name: "Anthropic", Tone: "sage", Values: []*float64{&v1, &v2}}},
				},
			},
			{
				ID:        "sec-scatter",
				Kicker:    "MODELS",
				Title:     "Cost vs turns",
				Narrative: "Higher depth clusters raise session spend.",
				Chart: &insightai.ReportChart{
					Type:   "scatter",
					Title:  "Depth vs cost",
					XLabel: "Turns",
					YLabel: "USD",
					Points: []insightai.ReportScatterPoint{{Label: "claude-sonnet", X: 12, Y: 18, Size: 50, Tone: "warm"}},
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	server, err := newTestServer(store, "secret")
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()

	// 1. Efficiency tab checks (Cache survival, Context bloat, Reasoning cost)
	effRec := httptest.NewRecorder()
	testHandler(server).ServeHTTP(effRec, httptest.NewRequest(http.MethodGet, "/insights?tab=efficiency&period=30d", nil))
	if effRec.Code != http.StatusOK {
		t.Fatalf("GET /insights?tab=efficiency = %d", effRec.Code)
	}
	effBody := effRec.Body.String()
	for _, want := range []string{
		`data-storage-key="tokemon-cache-series-v1"`,
		`data-series-key="zai" data-default-hidden="true" aria-pressed="false"`,
		`class="viz-series is-hidden"`,
		`class="viz-line-path" pathLength="100"`,
		`class="viz-area"`,
		`class="viz-end-label"`,
		`class="viz-crosshair"`,
		`class="viz-hover-col"`,
		`data-viz-readout`,
		`data-viz-reset`,
		`provider-icon`,
		`Cost (Est.)`,
		`@media (prefers-reduced-motion: no-preference)`,
		`viz-draw-line`,
		`viz-rise-y`,
		`viz-grow-x`,
		`viz-pop-dot`,
	} {
		if !strings.Contains(effBody, want) {
			t.Errorf("/insights?tab=efficiency missing %q", want)
		}
	}
	for _, unwanted := range []string{
		`class="heading-copy"`,
		`Measures how well each lab preserves`,
		`Tracks how prompt weight scales`,
	} {
		if strings.Contains(effBody, unwanted) {
			t.Errorf("/insights?tab=efficiency should not contain %q", unwanted)
		}
	}
	if idx := strings.Index(effBody, `class="forensics-grid"`); idx >= 0 {
		if strings.Contains(effBody[idx:], "account:zai-start-plan") {
			t.Errorf("/insights forensics section leaked raw provider account:zai-start-plan")
		}
	}
	if regexp.MustCompile(`(?i)\bknown\b`).MatchString(effBody) {
		t.Fatal("/insights?tab=efficiency violated no-standalone-known invariant")
	}

	// Verify /plans alias and /insights?tab=value render account & harness utilization / multiplier controls.
	for _, valPath := range []string{"/plans?period=30d", "/insights?tab=value&period=30d"} {
		plansRec := httptest.NewRecorder()
		testHandler(server).ServeHTTP(plansRec, httptest.NewRequest(http.MethodGet, valPath, nil))
		if plansRec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d", valPath, plansRec.Code)
		}
		plansBody := plansRec.Body.String()
		for _, want := range []string{
			`data-sub-util-panel`,
			`data-mult-estimator="harness"`,
			`Anthropic Account`,
			`Claude Code`,
			`Antigravity`,
			`provider-icon`,
			`Plan value`,
			`Harness ROI`,
		} {
			if !strings.Contains(plansBody, want) {
				t.Errorf("%s missing %q", valPath, want)
			}
		}
	}

	// 2. Reports tab checks
	repRec := httptest.NewRecorder()
	testHandler(server).ServeHTTP(repRec, httptest.NewRequest(http.MethodGet, "/insights?tab=reports&period=30d&report="+savedReport.ID, nil))
	if repRec.Code != http.StatusOK {
		t.Fatalf("GET /insights?tab=reports = %d", repRec.Code)
	}
	repBody := repRec.Body.String()
	for _, want := range []string{
		`class="report-evidence-toggle"`,
		`<summary>Basis</summary>`,
		`<summary>Methodology</summary>`,
		`class="viz-scatter-dot"`,
		`class="viz-scatter-label"`,
		`claude-sonnet`,
		`class="viz-line-path" pathLength="100"`,
	} {
		if !strings.Contains(repBody, want) {
			t.Errorf("/insights?tab=reports missing %q", want)
		}
	}
	if regexp.MustCompile(`(?i)\bknown\b`).MatchString(repBody) {
		t.Fatal("/insights?tab=reports violated no-standalone-known invariant")
	}
}

func TestSubscriptionUtilizationAndWorkValueRendering(t *testing.T) {
	cat, err := catalog.Load(filepath.Join("..", "..", "catalog", "models.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	store, err := database.Open(t.TempDir()+"/tokemon.db", cat)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	claudeKey := usage.HashAccountID("anthropic", "util-claude-uuid")
	unknownKey := usage.HashAccountID("google", "util-google-uuid")
	now := time.Now().UTC().Truncate(time.Minute)

	// Configure a tracked Claude subscription with weekly budgets and an active Google plan without quota cap.
	if _, err := store.UpsertSubscription(context.Background(), database.Subscription{
		ID:                 "sub-claude-max",
		Label:              "Claude Max 20x",
		Provider:           "anthropic",
		Tool:               "claude-code",
		AccountLabel:       claudeKey,
		BillingMode:        database.BillingModeSubscription,
		MonthlyUSD:         200,
		WeeklyBudgetUSD:    150,
		WeeklyBudgetTokens: 20_000_000,
		StartDate:          now.AddDate(0, 0, -14).Format("2006-01-02"),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpsertSubscription(context.Background(), database.Subscription{
		ID:           "sub-google-uncapped",
		Label:        "Google AI Pro",
		Provider:     "google",
		Tool:         "antigravity",
		AccountLabel: unknownKey,
		BillingMode:  database.BillingModeSubscription,
		MonthlyUSD:   20,
		StartDate:    now.AddDate(0, 0, -14).Format("2006-01-02"),
	}); err != nil {
		t.Fatal(err)
	}

	// Ingest events with structural task counters across multiple sessions.
	events := []usage.Event{
		{
			SchemaVersion: usage.SchemaVersion,
			EventID:       "util-ev-claude-1",
			Timestamp:     now.Add(-90 * time.Minute),
			MachineID:     "m1",
			SessionID:     "sess-claude-a",
			AccountKey:    claudeKey,
			Provider:      "anthropic",
			Model:         "claude-opus-4-6",
			Tool:          "claude-code",
			InputTokens:   usage.Int64(900_000),
			OutputTokens:  usage.Int64(100_000),
			TotalTokens:   usage.Int64(1_000_000),
			DurationMS:    usage.Int64(180_000),
			Cost:          usage.Float64(48.0),
			TokenAccuracy: usage.AccuracyReported,
			Source:        usage.Source{Adapter: "claude-code", AdapterVersion: "0.2.0"},
			Metadata:      map[string]any{"tokemon_user_turns": 2, "tokemon_tool_calls": 6},
		},
		{
			SchemaVersion: usage.SchemaVersion,
			EventID:       "util-ev-claude-2",
			Timestamp:     now.Add(-30 * time.Minute),
			MachineID:     "m1",
			SessionID:     "sess-claude-b",
			AccountKey:    claudeKey,
			Provider:      "anthropic",
			Model:         "claude-opus-4-6",
			Tool:          "claude-code",
			InputTokens:   usage.Int64(1_800_000),
			OutputTokens:  usage.Int64(200_000),
			TotalTokens:   usage.Int64(2_000_000),
			DurationMS:    usage.Int64(360_000),
			Cost:          usage.Float64(72.0),
			TokenAccuracy: usage.AccuracyReported,
			Source:        usage.Source{Adapter: "claude-code", AdapterVersion: "0.2.0"},
			Metadata:      map[string]any{"tokemon_user_turns": 1, "tokemon_tool_calls": 20},
		},
		{
			SchemaVersion: usage.SchemaVersion,
			EventID:       "util-ev-google-1",
			Timestamp:     now.Add(-45 * time.Minute),
			MachineID:     "m1",
			SessionID:     "sess-google-a",
			AccountKey:    unknownKey,
			Provider:      "google",
			Model:         "gemini-4-neon",
			Tool:          "antigravity",
			InputTokens:   usage.Int64(300_000),
			OutputTokens:  usage.Int64(50_000),
			TotalTokens:   usage.Int64(350_000),
			DurationMS:    usage.Int64(120_000),
			Cost:          usage.Float64(12.0),
			TokenAccuracy: usage.AccuracyReported,
			Source:        usage.Source{Adapter: "antigravity", AdapterVersion: "0.3.0"},
			Metadata:      map[string]any{"tokemon_user_turns": 1, "tokemon_tool_calls": 3},
		},
	}
	if _, err := store.Ingest(context.Background(), events); err != nil {
		t.Fatal(err)
	}

	// Ingest continuous claude-statusline samples for 5h + 7d live & weekly telemetry.
	p5 := 24.0
	p7 := 38.0
	r5 := now.Add(2*time.Hour + 14*time.Minute).Unix()
	r7 := now.Add(4 * 24 * time.Hour).Unix()
	s1 := usage.RateLimitSample{
		SampleID:               usage.DeterministicRateLimitID("m1", "claude-statusline", "anthropic", claudeKey, "claude", now.Add(-15*time.Minute).Format(time.RFC3339Nano), "s1"),
		ObservedAt:             now.Add(-15 * time.Minute),
		MachineID:              "m1",
		Provider:               "anthropic",
		AccountKey:             claudeKey,
		Tool:                   "claude-code",
		Model:                  "claude-opus-4-6",
		LimitID:                "claude",
		PrimaryWindowMinutes:   300,
		PrimaryUsedPercent:     &p5,
		PrimaryResetsAt:        &r5,
		SecondaryWindowMinutes: 10080,
		SecondaryUsedPercent:   &p7,
		SecondaryResetsAt:      &r7,
		Source:                 "claude-statusline",
	}
	if _, err := store.IngestRateLimits(context.Background(), []usage.RateLimitSample{s1}); err != nil {
		t.Fatal(err)
	}

	server, err := newTestServer(store, "secret")
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()

	// 1. HTML /plans renders Plan value panel cleanly inside Insights Value tab.
	rec := httptest.NewRecorder()
	testHandler(server).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/plans?period=30d", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /plans = %d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		`id="sub-util-title"`,
		`Plan value`,
		`data-util-item-toggle="sub:sub-claude-max"`,
		`data-util-card="sub:sub-claude-max"`,
		`Claude Max 20x`,
		`24% used · 76% avail`,
		`38% used · 62% avail`,
		`Resets in `,
		`util-spark-svg`,
		`24h hourly activity`,
		`Weekly quota utilization across subscriptions`,
		`Weekly ledger`,
		`tabindex="0" role="region" aria-label="Weekly utilization and task ledger for Claude Max 20x"`,
		`/ task`,
		`/ chat`,
		`Google AI Pro`,
		`Cap: <span class="unknown-value">Unknown</span>`,
		`How this is calculated`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("/plans missing %q", want)
		}
	}
	if regexp.MustCompile(`(?i)\bknown\b`).MatchString(body) {
		t.Fatal("/plans violated no-standalone-known invariant")
	}

	// 2. JSON /api/v1/plans and /api/v1/insights expose subscription_utilization.
	for _, apiPath := range []string{"/api/v1/plans?period=30d", "/api/v1/insights?period=30d"} {
		apiRec := httptest.NewRecorder()
		testHandler(server).ServeHTTP(apiRec, httptest.NewRequest(http.MethodGet, apiPath, nil))
		if apiRec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d", apiPath, apiRec.Code)
		}
		if !strings.Contains(apiRec.Body.String(), `"subscription_utilization"`) {
			t.Fatalf("%s missing subscription_utilization: %s", apiPath, apiRec.Body.String())
		}
	}
}
