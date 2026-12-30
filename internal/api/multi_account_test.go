package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tokemon/tokemon/internal/catalog"
	"github.com/tokemon/tokemon/internal/database"
	"github.com/tokemon/tokemon/internal/usage"
)

func TestHeartbeatDetectedAccountsSettingsWorkflowAndInsightsHybridView(t *testing.T) {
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

	// 1. Privacy rejection: heartbeat containing raw email in detected_accounts must be rejected with 400.
	badHB, _ := json.Marshal(map[string]any{
		"machine_id": "m2",
		"detected_accounts": []map[string]any{{
			"provider":    "anthropic",
			"account_key": "alice@example.com",
		}},
	})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/heartbeat", bytes.NewReader(badHB))
	req.Header.Set("Authorization", "Bearer secret-ingest")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad detected_accounts heartbeat status = %d, want 400: %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "alice@example.com") {
		t.Fatalf("error response echoed sensitive value: %s", rec.Body.String())
	}

	// 2. Valid heartbeat with detected accounts persists cleanly.
	claudeKey := usage.HashAccountID("anthropic", "uuid-m2-claude")
	googleKey := usage.HashAccountEmail("google", "user.personal@example.com")
	goodHB, _ := json.Marshal(map[string]any{
		"machine_id":    "m2",
		"agent_version": "0.6.0-dev",
		"detected_accounts": []usage.DetectedAccount{
			{
				Provider:      "anthropic",
				Tool:          "claude-code",
				AccountKey:    claudeKey,
				PlanName:      "Claude Pro",
				PlanTier:      "pro",
				BillingMode:   "subscription",
				SuggestedUSD:  20,
				ActiveStart:   "2026-02-13",
				RateLimitTier: "default_claude_ai",
				Source:        "claude-auth",
			},
			{
				Provider:   "google",
				Tool:       "antigravity",
				AccountKey: googleKey,
				PlanName:   "Google AI (Consumer)",
				PlanTier:   "consumer",
				Source:     "antigravity-oauth",
			},
		},
	})
	req = httptest.NewRequest(http.MethodPost, "/api/v1/agents/heartbeat", bytes.NewReader(goodHB))
	req.Header.Set("Authorization", "Bearer secret-ingest")
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid heartbeat status = %d, want 200: %s", rec.Code, rec.Body.String())
	}

	// Ingest events for both accounts so Insights shows both.
	now := time.Now().UTC()
	if _, err := store.Ingest(context.Background(), []usage.Event{
		{
			SchemaVersion: usage.SchemaVersion, EventID: "api-ev-claude",
			Timestamp: now.Add(-2 * time.Hour), MachineID: "m2", SessionID: "s1",
			AccountKey: claudeKey, Provider: "anthropic", Model: "claude-sonnet-4-6", Tool: "claude-code",
			InputTokens: usage.Int64(50_000), OutputTokens: usage.Int64(10_000), TotalTokens: usage.Int64(60_000),
			Cost: usage.Float64(45.0), TokenAccuracy: usage.AccuracyReported,
			Source: usage.Source{Adapter: "claude-code", AdapterVersion: "0.2.0"},
		},
		{
			SchemaVersion: usage.SchemaVersion, EventID: "api-ev-google",
			Timestamp: now.Add(-1 * time.Hour), MachineID: "m2", SessionID: "s2",
			AccountKey: googleKey, Provider: "google", Model: "gemini-4-neon", Tool: "antigravity",
			InputTokens: usage.Int64(50_000), OutputTokens: usage.Int64(10_000), TotalTokens: usage.Int64(60_000),
			Cost: usage.Float64(60.0), TokenAccuracy: usage.AccuracyReported,
			Source: usage.Source{Adapter: "antigravity", AdapterVersion: "0.3.0"},
		},
	}); err != nil {
		t.Fatal(err)
	}

	// Account names stay in Settings. Plans owns suggestions and billing.
	getPage := func(path string) string {
		r := httptest.NewRequest(http.MethodGet, path, nil)
		r.SetBasicAuth("tokemon", testDashboardToken)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("GET %s = %d", path, w.Code)
		}
		return w.Body.String()
	}
	settings := getPage("/settings")
	if !strings.Contains(settings, `id="accounts-title"`) || strings.Contains(settings, `id="detected-accounts"`) {
		t.Fatal("expected account aliases only in Settings")
	}
	body := getPage("/insights?tab=value")
	for _, want := range []string{
		`id="detected-accounts"`, `value="` + claudeKey + `"`, `value="` + googleKey + `"`,
		`data-start="2026-02-13"`, `id="sub-new-start"`, `Add plan`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("Plans missing %q", want)
		}
	}

	// 3b. Warm /plans cache BEFORE saving aliases or subscriptions so we
	// verify immediate read-your-own-writes (no stale SWR render after POST).
	warmReq := httptest.NewRequest(http.MethodGet, "/plans?period=30d", nil)
	warmReq.SetBasicAuth("tokemon", testDashboardToken)
	warmRec := httptest.NewRecorder()
	handler.ServeHTTP(warmRec, warmReq)
	if warmRec.Code != http.StatusOK {
		t.Fatalf("warm GET /plans = %d", warmRec.Code)
	}

	// 4. Save an Account alias via POST /settings/aliases.
	csrf := srv.csrfToken()
	aliasForm := url.Values{
		"csrf_token":       {csrf},
		"account_identity": {googleKey},
		"account_alias":    {"Google Ultra (Personal)"},
	}
	req = httptest.NewRequest(http.MethodPost, "/settings/aliases", strings.NewReader(aliasForm.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth("tokemon", testDashboardToken)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("POST /settings/aliases = %d: %s", rec.Code, rec.Body.String())
	}

	// 5. Track Claude plan via POST /settings/subscriptions, redirecting back to /plans?period=30d.
	trackForm := url.Values{
		"csrf_token":    {csrf},
		"action":        {"create"},
		"redirect":      {"/plans?period=30d"},
		"label":         {"Claude Pro"},
		"provider":      {"anthropic"},
		"account_label": {claudeKey},
		"billing_mode":  {"subscription"},
		"monthly_usd":   {"20"},
	}
	req = httptest.NewRequest(http.MethodPost, "/settings/subscriptions", strings.NewReader(trackForm.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth("tokemon", testDashboardToken)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "Enter the date this plan started") {
		t.Fatalf("missing date should require confirmation, got %d", rec.Code)
	}
	trackForm.Set("start_date", "2026-02-13")
	req = httptest.NewRequest(http.MethodPost, "/settings/subscriptions", strings.NewReader(trackForm.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth("tokemon", testDashboardToken)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/plans?period=30d" {
		t.Fatalf("Track plan redirect = %d -> %q", rec.Code, rec.Header().Get("Location"))
	}

	// 6. Verify /plans renders BOTH the saved Claude Pro subscription AND the untracked Google account with alias & Save plan!
	req = httptest.NewRequest(http.MethodGet, "/plans?period=30d", nil)
	req.SetBasicAuth("tokemon", testDashboardToken)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /plans = %d", rec.Code)
	}
	plansBody := rec.Body.String()
	for _, want := range []string{
		"Claude Pro",
		"Untracked",
		"Google Ultra (Personal)",
		"Save plan",
	} {
		if !strings.Contains(plansBody, want) {
			t.Fatalf("/plans missing %q", want)
		}
	}

	// 7. Trigger Change plan via POST /settings/subscriptions?action=change and confirm Plan History renders.
	subs, err := store.ListSubscriptions(context.Background())
	if err != nil || len(subs) != 1 {
		t.Fatalf("expected 1 sub before change, got %+v, err=%v", subs, err)
	}
	changeForm := url.Values{
		"csrf_token":     {csrf},
		"action":         {"change"},
		"id":             {subs[0].ID},
		"effective_date": {time.Now().UTC().Format("2006-01-02")},
		"label":          {"Claude Max 5x"},
		"billing_mode":   {"subscription"},
		"monthly_usd":    {"100"},
	}
	req = httptest.NewRequest(http.MethodPost, "/settings/subscriptions", strings.NewReader(changeForm.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth("tokemon", testDashboardToken)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther || !strings.Contains(rec.Header().Get("Location"), "sub_saved=changed") {
		t.Fatalf("Change plan redirect = %d -> %q", rec.Code, rec.Header().Get("Location"))
	}
	afterPlans := getPage("/plans")
	for _, want := range []string{
		"Claude Max 5x",
		`Past plans <span>1</span>`,
		"Claude Pro",
	} {
		if !strings.Contains(afterPlans, want) {
			t.Fatalf("/plans after plan change missing %q", want)
		}
	}

	// 8. Verify open-redirect protection on safeSubscriptionRedirect.
	if got := safeSubscriptionRedirect("https://evil.example/phish", "/settings"); got != "/settings" {
		t.Fatalf("open redirect leaked: %q", got)
	}
	if got := safeSubscriptionRedirect("//evil.example/phish", "/settings"); got != "/settings" {
		t.Fatalf("protocol-relative redirect leaked: %q", got)
	}
}

func TestSettingsWeeklyBudgetsAndClaudeStatuslineNote(t *testing.T) {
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
	csrf := srv.csrfToken()

	// 1. Negative weekly budgets are rejected with 400.
	badUSD := url.Values{
		"csrf_token":        {csrf},
		"action":            {"create"},
		"label":             {"Bad Plan"},
		"provider":          {"anthropic"},
		"monthly_usd":       {"100"},
		"weekly_budget_usd": {"-10"},
		"start_date":        {"2026-12-01"},
	}
	req := httptest.NewRequest(http.MethodPost, "/settings/subscriptions", strings.NewReader(badUSD.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth("tokemon", testDashboardToken)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "Weekly budget USD must be a non-negative number.") {
		t.Fatalf("negative weekly_budget_usd = %d: %s", rec.Code, rec.Body.String())
	}

	badTok := url.Values{
		"csrf_token":           {csrf},
		"action":               {"create"},
		"label":                {"Bad Tok Plan"},
		"provider":             {"anthropic"},
		"monthly_usd":          {"100"},
		"weekly_budget_tokens": {"-5"},
		"start_date":           {"2026-12-01"},
	}
	req = httptest.NewRequest(http.MethodPost, "/settings/subscriptions", strings.NewReader(badTok.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth("tokemon", testDashboardToken)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "Weekly token budget must be a non-negative whole number.") {
		t.Fatalf("negative weekly_budget_tokens = %d: %s", rec.Code, rec.Body.String())
	}

	// 2. Valid create persists WeeklyBudgetUSD + WeeklyBudgetTokens and renders them + Claude statusline setup note on /plans.
	good := url.Values{
		"csrf_token":           {csrf},
		"action":               {"create"},
		"label":                {"Claude Max 5x"},
		"provider":             {"anthropic"},
		"tool":                 {"claude-code"},
		"billing_mode":         {"subscription"},
		"monthly_usd":          {"100"},
		"weekly_budget_usd":    {"50.00"},
		"weekly_budget_tokens": {"2500000"},
		"start_date":           {"2026-12-01"},
	}
	req = httptest.NewRequest(http.MethodPost, "/settings/subscriptions", strings.NewReader(good.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth("tokemon", testDashboardToken)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("create subscription = %d: %s", rec.Code, rec.Body.String())
	}

	subs, err := store.ListSubscriptions(context.Background())
	if err != nil || len(subs) != 1 {
		t.Fatalf("ListSubscriptions = %+v, err=%v", subs, err)
	}
	if subs[0].WeeklyBudgetUSD != 50 || subs[0].WeeklyBudgetTokens != 2_500_000 || subs[0].WeeklyWindow != database.WeeklyWindowCalendar {
		t.Fatalf("persisted budgets = ($%.2f, %d, %q), want ($50.00, 2500000, calendar)", subs[0].WeeklyBudgetUSD, subs[0].WeeklyBudgetTokens, subs[0].WeeklyWindow)
	}

	// 3. Update & change plan also preserve/update weekly budgets.
	upd := url.Values{
		"csrf_token":           {csrf},
		"action":               {"update"},
		"id":                   {subs[0].ID},
		"label":                {"Claude Max 5x"},
		"provider":             {"anthropic"},
		"tool":                 {"claude-code"},
		"billing_mode":         {"subscription"},
		"monthly_usd":          {"100"},
		"weekly_budget_usd":    {"60.00"},
		"weekly_budget_tokens": {"3000000"},
		"start_date":           {"2026-12-01"},
	}
	req = httptest.NewRequest(http.MethodPost, "/settings/subscriptions", strings.NewReader(upd.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth("tokemon", testDashboardToken)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("update subscription = %d: %s", rec.Code, rec.Body.String())
	}

	getReq := httptest.NewRequest(http.MethodGet, "/plans", nil)
	getReq.SetBasicAuth("tokemon", testDashboardToken)
	getRec := httptest.NewRecorder()
	handler.ServeHTTP(getRec, getReq)
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET /plans = %d", getRec.Code)
	}
	plansBody := getRec.Body.String()
	for _, want := range []string{
		`Budget: $60/wk · 3M tok/wk`,
		`name="weekly_budget_usd"`,
		`name="weekly_budget_tokens"`,
		`Enable continuous 5h &amp; weekly tracking for Claude Code`,
		`tokemon claude-statusline`,
		`~/.claude/settings.json`,
	} {
		if !strings.Contains(plansBody, want) {
			t.Fatalf("/plans missing %q", want)
		}
	}
}

func TestSettingsDollarWindowsValidationAndPlansBudgetsAction(t *testing.T) {
	store, err := database.Open(t.TempDir()+"/tokemon.db", catalog.Empty())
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
	csrf := srv.csrfToken()

	for _, tc := range []struct {
		name string
		vals url.Values
		want string
	}{
		{
			name: "negative 5h budget",
			vals: url.Values{
				"csrf_token": {csrf}, "action": {"create"}, "label": {"Bad 5h"},
				"provider": {"opencode"}, "monthly_usd": {"10"}, "five_hour_budget_usd": {"-1"}, "start_date": {"2026-12-01"},
			},
			want: "Five-hour budget USD must be a non-negative number.",
		},
		{
			name: "negative monthly budget",
			vals: url.Values{
				"csrf_token": {csrf}, "action": {"create"}, "label": {"Bad Monthly"},
				"provider": {"opencode"}, "monthly_usd": {"10"}, "monthly_budget_usd": {"-2"}, "start_date": {"2026-12-01"},
			},
			want: "Monthly budget USD must be a non-negative number.",
		},
		{
			name: "invalid weekly window",
			vals: url.Values{
				"csrf_token": {csrf}, "action": {"create"}, "label": {"Bad Window"},
				"provider": {"opencode"}, "monthly_usd": {"10"}, "weekly_window": {"hourly"}, "start_date": {"2026-12-01"},
			},
			want: "Weekly window must be calendar or rolling.",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/settings/subscriptions", strings.NewReader(tc.vals.Encode()))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			req.SetBasicAuth("tokemon", testDashboardToken)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), tc.want) {
				t.Fatalf("got %d: %s", rec.Code, rec.Body.String())
			}
		})
	}

	createVals := url.Values{
		"csrf_token":           {csrf},
		"action":               {"create"},
		"label":                {"OpenCode Go"},
		"provider":             {"opencode"},
		"billing_mode":         {"subscription"},
		"monthly_usd":          {"10"},
		"five_hour_budget_usd": {"3.00"},
		"weekly_budget_usd":    {"7.50"},
		"weekly_window":        {"rolling"},
		"monthly_budget_usd":   {"15.00"},
		"start_date":           {"2026-12-01"},
	}
	req := httptest.NewRequest(http.MethodPost, "/settings/subscriptions", strings.NewReader(createVals.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth("tokemon", testDashboardToken)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("create = %d: %s", rec.Code, rec.Body.String())
	}
	subs, err := store.ListSubscriptions(context.Background())
	if err != nil || len(subs) != 1 {
		t.Fatalf("ListSubscriptions = %+v, err=%v", subs, err)
	}
	if subs[0].FiveHourBudgetUSD != 3 || subs[0].WeeklyBudgetUSD != 7.5 || subs[0].WeeklyWindow != database.WeeklyWindowRolling || subs[0].MonthlyBudgetUSD != 15 {
		t.Fatalf("persisted = %+v", subs[0])
	}

	// Inline /plans budgets action updates only the budget fields and preserves start_date/monthly_usd.
	budgetVals := url.Values{
		"csrf_token":           {csrf},
		"action":               {"budgets"},
		"id":                   {subs[0].ID},
		"redirect":             {"/plans"},
		"five_hour_budget_usd": {"4.00"},
		"weekly_budget_usd":    {"10.00"},
		"weekly_window":        {"calendar"},
		"monthly_budget_usd":   {"20.00"},
	}
	req = httptest.NewRequest(http.MethodPost, "/settings/subscriptions", strings.NewReader(budgetVals.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth("tokemon", testDashboardToken)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/plans" {
		t.Fatalf("budgets action = %d loc=%q: %s", rec.Code, rec.Header().Get("Location"), rec.Body.String())
	}
	updated, err := store.GetSubscription(context.Background(), subs[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if updated.MonthlyUSD != 10 || updated.StartDate != "2026-12-01" || updated.FiveHourBudgetUSD != 4 || updated.WeeklyBudgetUSD != 10 || updated.WeeklyWindow != database.WeeklyWindowCalendar || updated.MonthlyBudgetUSD != 20 {
		t.Fatalf("updated = %+v", updated)
	}
}
