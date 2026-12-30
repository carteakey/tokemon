package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/tokemon/tokemon/internal/database"
	insightai "github.com/tokemon/tokemon/internal/insights"
)

type settingsSubscriptionRow struct {
	database.Subscription
	CSRFToken           string
	ModeBadge           string
	ScopeLabel          string
	DateSpan            string
	CostLabel           string
	BudgetLabel         string
	AccountDisplayLabel string
	IsActive            bool
}

type settingsDetectedAccountRow struct {
	database.DetectedAccountSummary

	DefaultLabel string
	DefaultMode  string
	DefaultUSD   float64
	DefaultStart string
	DefaultEnd   string
	// EstimatedStart is populated only from first-used usage history. It is not
	// a confirmed billing date and must remain separate from DefaultStart.
	EstimatedStart string
	IsEnded        bool
}

type settingsAIView struct {
	SourceLabel string
	StatusLabel string
	StatusClass string
	BaseURL     string
	Model       string
	APIMode     string
	HasAPIKey   bool
	UsingUI     bool
	Notice      string
	Error       string
}

func (s *Server) effectiveInsightsAIConfig(ctx context.Context) (insightai.Config, string) {
	envCfg := insightai.Config{
		APIKey:  strings.TrimSpace(s.config.InsightsAPIKey),
		Model:   strings.TrimSpace(s.config.InsightsModel),
		BaseURL: strings.TrimSpace(s.config.InsightsBaseURL),
		APIMode: strings.TrimSpace(s.config.InsightsAPIMode),
	}
	if s.store != nil {
		if ui, err := s.store.GetInsightsAISettings(ctx); err == nil && ui.Configured {
			cfg := insightai.Config{
				BaseURL: ui.BaseURL,
				Model:   ui.Model,
				APIMode: ui.APIMode,
				APIKey:  ui.APIKey,
			}
			if cfg.Enabled() {
				return cfg, "Settings UI (SQLite)"
			}
			return cfg, "Settings UI (disabled)"
		}
	}
	if envCfg.Enabled() {
		return envCfg, "server.env / environment"
	}
	return envCfg, "Disabled"
}

func (s *Server) reloadInsightsAI(ctx context.Context) {
	cfg, _ := s.effectiveInsightsAIConfig(ctx)
	s.aiMu.Lock()
	defer s.aiMu.Unlock()
	if s.customRecapInjected && !s.uiAIOverrideActive(ctx) {
		return
	}
	if cfg.Enabled() {
		s.recapProvider = aggregateAIRecapProvider{synthesizer: insightai.New(cfg)}
	} else {
		s.recapProvider = nil
	}
}

func (s *Server) uiAIOverrideActive(ctx context.Context) bool {
	if s.store == nil {
		return false
	}
	ui, err := s.store.GetInsightsAISettings(ctx)
	return err == nil && ui.Configured
}

func (s *Server) currentRecapProvider() InsightsRecapProvider {
	s.aiMu.RLock()
	defer s.aiMu.RUnlock()
	return s.recapProvider
}

func (s *Server) settingsAIStatus(ctx context.Context, notice, errMsg string) settingsAIView {
	cfg, source := s.effectiveInsightsAIConfig(ctx)
	usingUI := s.uiAIOverrideActive(ctx)
	statusLabel := "Disabled"
	statusClass := "muted"
	if cfg.Enabled() {
		statusLabel = "Ready"
		statusClass = "yaml"
	}
	mode := strings.TrimSpace(cfg.APIMode)
	if mode == "" {
		mode = insightai.APIModeAuto
	}
	return settingsAIView{
		SourceLabel: source,
		StatusLabel: statusLabel,
		StatusClass: statusClass,
		BaseURL:     cfg.BaseURL,
		Model:       cfg.Model,
		APIMode:     mode,
		HasAPIKey:   strings.TrimSpace(cfg.APIKey) != "",
		UsingUI:     usingUI,
		Notice:      notice,
		Error:       errMsg,
	}
}

func settingsSubscriptionRows(subs []database.Subscription, todayDate string, accountAliases map[string]string) ([]settingsSubscriptionRow, []settingsSubscriptionRow) {
	var currentRows []settingsSubscriptionRow
	var historyRows []settingsSubscriptionRow
	for _, sub := range subs {
		active := sub.StartDate <= todayDate && (sub.EndDate == "" || todayDate <= sub.EndDate)
		historical := sub.EndDate != "" && sub.EndDate < todayDate
		modeBadge := "Monthly plan"
		costLabel := fmt.Sprintf("$%.2f per month", sub.MonthlyUSD)
		if sub.MonthlyUSD == float64(int64(sub.MonthlyUSD)) {
			costLabel = fmt.Sprintf("$%.0f per month", sub.MonthlyUSD)
		}
		switch sub.BillingMode {
		case database.BillingModeTrial:
			modeBadge = "Trial"
			if sub.MonthlyUSD <= 0 {
				costLabel = "No monthly charge (trial)"
			} else {
				costLabel += " (trial pricing)"
			}
		case database.BillingModeAPI:
			modeBadge = "Pay as you go"
			costLabel = "Usage-based pricing"
		case database.BillingModeFree:
			modeBadge = "Included"
			costLabel = "No monthly charge"
		case database.BillingModeLocal:
			modeBadge = "Local model"
			costLabel = "No monthly charge"
		}
		acctDisplay := sub.AccountLabel
		if sub.AccountLabel != "" && len(accountAliases) > 0 {
			if alias, ok := accountAliases[strings.ToLower(strings.TrimSpace(sub.AccountLabel))]; ok && alias != "" {
				acctDisplay = alias
			}
		}
		parts := []string{sub.Provider}
		if sub.Tool != "" {
			parts = append(parts, harnessName(sub.Tool))
		}
		if sub.MachineID != "" {
			parts = append(parts, sub.MachineID)
		}
		if acctDisplay != "" {
			parts = append(parts, acctDisplay)
		}
		endLabel := "Present"
		if sub.EndDate != "" {
			endLabel = sub.EndDate
		}
		row := settingsSubscriptionRow{
			Subscription:        sub,
			ModeBadge:           modeBadge,
			ScopeLabel:          strings.Join(parts, " · "),
			DateSpan:            sub.StartDate + " → " + endLabel,
			CostLabel:           costLabel,
			BudgetLabel:         formatSubscriptionBudgetLabel(sub),
			AccountDisplayLabel: acctDisplay,
			IsActive:            active,
		}
		if historical {
			historyRows = append(historyRows, row)
		} else {
			currentRows = append(currentRows, row)
		}
	}
	return currentRows, historyRows
}

func formatBudgetDollarPart(amount float64, suffix string) string {
	if amount == float64(int64(amount)) {
		return fmt.Sprintf("$%.0f%s", amount, suffix)
	}
	return fmt.Sprintf("$%.2f%s", amount, suffix)
}

func formatSubscriptionBudgetLabel(sub database.Subscription) string {
	var parts []string
	if sub.FiveHourBudgetUSD > 0 {
		parts = append(parts, formatBudgetDollarPart(sub.FiveHourBudgetUSD, "/5h"))
	}
	if sub.WeeklyBudgetUSD > 0 {
		suffix := "/wk"
		if strings.EqualFold(sub.WeeklyWindow, database.WeeklyWindowRolling) {
			suffix = "/wk rolling"
		}
		parts = append(parts, formatBudgetDollarPart(sub.WeeklyBudgetUSD, suffix))
	}
	if sub.WeeklyBudgetTokens > 0 {
		parts = append(parts, compact(sub.WeeklyBudgetTokens)+" tok/wk")
	}
	if sub.MonthlyBudgetUSD > 0 {
		parts = append(parts, formatBudgetDollarPart(sub.MonthlyBudgetUSD, "/mo"))
	}
	if len(parts) == 0 {
		return ""
	}
	return "Budget: " + strings.Join(parts, " · ")
}

func settingsDetectedUntrackedRows(detected []database.DetectedAccountSummary, todayDate string) []settingsDetectedAccountRow {
	var out []settingsDetectedAccountRow
	for _, det := range detected {
		if det.Tracked {
			continue
		}
		defLabel := det.PlanName
		if defLabel == "" {
			defLabel = det.DisplayLabel
		}
		// Empty provider metadata stays empty. In particular, do not turn an
		// unknown account into a guessed flat subscription.
		defMode := strings.ToLower(strings.TrimSpace(det.BillingMode))
		defUSD := det.SuggestedUSD
		defStart := det.ActiveStart
		out = append(out, settingsDetectedAccountRow{
			DetectedAccountSummary: det,
			DefaultLabel:           defLabel,
			DefaultMode:            defMode,
			DefaultUSD:             defUSD,
			DefaultStart:           defStart,
			DefaultEnd:             det.ActiveUntil,
			IsEnded:                det.ActiveUntil != "" && det.ActiveUntil < todayDate,
		})
	}
	return out
}

func subscriptionNoticeMessage(code string) string {
	switch code {
	case "1":
		return "Plan saved."
	case "budgets":
		return "Plan budgets saved."
	case "changed":
		return "Plan change recorded."
	case "ended":
		return "Plan ends today. It moves to past plans tomorrow."
	case "deleted":
		return "Plan removed."
	default:
		return ""
	}
}

func safeSubscriptionRedirect(raw, fallback string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || !strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "//") || strings.ContainsAny(raw, "\r\n") {
		return fallback
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "" || u.Host != "" {
		return fallback
	}
	if u.Path != "/insights" && u.Path != "/plans" && u.Path != "/settings" {
		return fallback
	}
	return u.RequestURI()
}

func defaultSubscriptionRedirect(code string) string {
	return "/insights?tab=value&sub_saved=" + url.QueryEscape(code) + "#subscriptions"
}

func aiNoticeMessage(code string) string {
	switch code {
	case "1":
		return "AI Insights endpoint saved and active immediately."
	case "reset":
		return "AI Insights overrides cleared; using server.env / environment defaults."
	default:
		return ""
	}
}

func machineNoticeMessage(code string) string {
	switch code {
	case "deleted":
		return "Machine removed."
	default:
		return ""
	}
}

func (s *Server) deleteMachine(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	if err := r.ParseForm(); err != nil {
		writeAccessibleError(w, http.StatusBadRequest, "Invalid machine form.")
		return
	}
	if !s.validSettingsOrigin(r) || !s.validCSRFToken(r.Form.Get("csrf_token")) {
		writeAccessibleError(w, http.StatusForbidden, "The settings form could not be verified. Reload the page and try again.")
		return
	}
	machineID := strings.TrimSpace(r.Form.Get("machine_id"))
	if machineID == "" {
		s.renderSettingsError(w, r, http.StatusBadRequest, "Machine ID is required.")
		return
	}
	started := time.Now()
	err := s.store.DeleteMachine(r.Context(), machineID)
	s.metrics.observeDB(started)
	if errors.Is(err, database.ErrMachineHasUsage) {
		s.renderSettingsError(w, r, http.StatusConflict, "Could not remove machine: "+err.Error())
		return
	}
	if errors.Is(err, sql.ErrNoRows) {
		s.renderSettingsError(w, r, http.StatusNotFound, "Machine not found.")
		return
	}
	if err != nil {
		s.renderSettingsError(w, r, http.StatusInternalServerError, "Could not remove machine.")
		return
	}
	s.clearOverviewCache()
	http.Redirect(w, r, "/settings?machine_saved=deleted#machines-title", http.StatusSeeOther)
}

func (s *Server) saveSubscription(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	if err := r.ParseForm(); err != nil {
		writeAccessibleError(w, http.StatusBadRequest, "Invalid subscription form.")
		return
	}
	if !s.validSettingsOrigin(r) || !s.validCSRFToken(r.Form.Get("csrf_token")) {
		writeAccessibleError(w, http.StatusForbidden, "The settings form could not be verified. Reload the page and try again.")
		return
	}

	action := strings.ToLower(strings.TrimSpace(r.Form.Get("action")))
	id := strings.TrimSpace(r.Form.Get("id"))
	redirectOverride := strings.TrimSpace(r.Form.Get("redirect"))
	if redirectOverride == "" {
		redirectOverride = strings.TrimSpace(r.URL.Query().Get("redirect"))
	}
	success := func(code string) {
		s.dropInsightsCache()
		if r.Header.Get("Accept") == "application/json" {
			writeJSON(w, http.StatusOK, map[string]string{"sub_saved": code})
			return
		}
		http.Redirect(w, r, safeSubscriptionRedirect(redirectOverride, defaultSubscriptionRedirect(code)), http.StatusSeeOther)
	}
	if action == "delete" {
		if err := s.store.DeleteSubscription(r.Context(), id); err != nil && !errors.Is(err, database.ErrSubscriptionNotFound) {
			s.renderSettingsError(w, r, http.StatusBadRequest, "Could not delete subscription: "+err.Error())
			return
		}
		success("deleted")
		return
	}

	if action == "end" {
		existing, err := s.store.GetSubscription(r.Context(), id)
		if err != nil {
			s.renderSettingsError(w, r, http.StatusBadRequest, "Could not load this plan.")
			return
		}
		existing.EndDate = time.Now().In(s.store.Location()).Format("2006-01-02")
		if _, err = s.store.UpsertSubscription(r.Context(), existing); err != nil {
			s.renderSettingsError(w, r, http.StatusBadRequest, "Could not end this plan: "+err.Error())
			return
		}
		success("ended")
		return
	}

	monthlyUSD := 0.0
	if raw := strings.TrimSpace(r.Form.Get("monthly_usd")); raw != "" {
		parsed, err := strconv.ParseFloat(raw, 64)
		if err != nil {
			s.renderSettingsError(w, r, http.StatusBadRequest, "Monthly USD must be a valid number.")
			return
		}
		monthlyUSD = parsed
	}
	billingDay := 1
	if raw := strings.TrimSpace(r.Form.Get("billing_day")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil {
			s.renderSettingsError(w, r, http.StatusBadRequest, "Billing day must be a whole number from 1 to 31.")
			return
		}
		billingDay = parsed
	}
	parseNonNegUSD := func(field, errMsg string) (float64, bool) {
		raw := strings.TrimSpace(r.Form.Get(field))
		if raw == "" {
			return 0, true
		}
		parsed, err := strconv.ParseFloat(raw, 64)
		if err != nil || math.IsNaN(parsed) || math.IsInf(parsed, 0) || parsed < 0 {
			s.renderSettingsError(w, r, http.StatusBadRequest, errMsg)
			return 0, false
		}
		return parsed, true
	}
	fiveHourBudgetUSD, ok := parseNonNegUSD("five_hour_budget_usd", "Five-hour budget USD must be a non-negative number.")
	if !ok {
		return
	}
	weeklyBudgetUSD, ok := parseNonNegUSD("weekly_budget_usd", "Weekly budget USD must be a non-negative number.")
	if !ok {
		return
	}
	monthlyBudgetUSD, ok := parseNonNegUSD("monthly_budget_usd", "Monthly budget USD must be a non-negative number.")
	if !ok {
		return
	}
	weeklyWindow := strings.ToLower(strings.TrimSpace(r.Form.Get("weekly_window")))
	switch weeklyWindow {
	case "", database.WeeklyWindowCalendar:
		weeklyWindow = database.WeeklyWindowCalendar
	case database.WeeklyWindowRolling:
	default:
		s.renderSettingsError(w, r, http.StatusBadRequest, "Weekly window must be calendar or rolling.")
		return
	}
	weeklyBudgetTokens := int64(0)
	if raw := strings.TrimSpace(r.Form.Get("weekly_budget_tokens")); raw != "" {
		parsed, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || parsed < 0 {
			s.renderSettingsError(w, r, http.StatusBadRequest, "Weekly token budget must be a non-negative whole number.")
			return
		}
		weeklyBudgetTokens = parsed
	}
	if action == "budgets" {
		existing, err := s.store.GetSubscription(r.Context(), id)
		if errors.Is(err, database.ErrSubscriptionNotFound) {
			s.renderSettingsError(w, r, http.StatusNotFound, "Subscription not found.")
			return
		}
		if err != nil {
			s.renderSettingsError(w, r, http.StatusInternalServerError, "Could not load subscription.")
			return
		}
		existing.FiveHourBudgetUSD = fiveHourBudgetUSD
		existing.WeeklyBudgetUSD = weeklyBudgetUSD
		existing.WeeklyWindow = weeklyWindow
		existing.MonthlyBudgetUSD = monthlyBudgetUSD
		if _, err := s.store.UpsertSubscription(r.Context(), existing); err != nil {
			s.renderSettingsError(w, r, http.StatusBadRequest, "Could not save subscription budgets: "+err.Error())
			return
		}
		success("budgets")
		return
	}
	sub := database.Subscription{
		ID:                 id,
		Label:              r.Form.Get("label"),
		Provider:           r.Form.Get("provider"),
		Tool:               r.Form.Get("tool"),
		MachineID:          r.Form.Get("machine_id"),
		AccountLabel:       r.Form.Get("account_label"),
		BillingMode:        r.Form.Get("billing_mode"),
		MonthlyUSD:         monthlyUSD,
		FiveHourBudgetUSD:  fiveHourBudgetUSD,
		WeeklyBudgetUSD:    weeklyBudgetUSD,
		WeeklyBudgetTokens: weeklyBudgetTokens,
		WeeklyWindow:       weeklyWindow,
		MonthlyBudgetUSD:   monthlyBudgetUSD,
		BillingDay:         billingDay,
		StartDate:          r.Form.Get("start_date"),
		EndDate:            r.Form.Get("end_date"),
		Notes:              r.Form.Get("notes"),
	}
	if action == "change" {
		effectiveDate := strings.TrimSpace(r.Form.Get("effective_date"))
		if effectiveDate == "" {
			s.renderSettingsError(w, r, http.StatusBadRequest, "Choose when the new plan starts.")
			return
		}
		if _, _, err := s.store.ChangeSubscription(r.Context(), id, effectiveDate, sub); err != nil {
			s.renderSettingsError(w, r, http.StatusBadRequest, "Could not change plan: "+err.Error())
			return
		}
		success("changed")
		return
	}
	if strings.TrimSpace(sub.StartDate) == "" {
		s.renderSettingsError(w, r, http.StatusBadRequest, "Enter the date this plan started.")
		return
	}
	if _, err := s.store.UpsertSubscription(r.Context(), sub); err != nil {
		s.renderSettingsError(w, r, http.StatusBadRequest, "Could not save subscription: "+err.Error())
		return
	}
	success("1")
}

func (s *Server) saveInsightsAI(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	if err := r.ParseForm(); err != nil {
		writeAccessibleError(w, http.StatusBadRequest, "Invalid AI settings form.")
		return
	}
	if !s.validSettingsOrigin(r) || !s.validCSRFToken(r.Form.Get("csrf_token")) {
		writeAccessibleError(w, http.StatusForbidden, "The settings form could not be verified. Reload the page and try again.")
		return
	}

	action := strings.ToLower(strings.TrimSpace(r.Form.Get("action")))
	if action == "reset" {
		if err := s.store.ResetInsightsAISettings(r.Context()); err != nil {
			s.renderSettingsError(w, r, http.StatusInternalServerError, "Could not reset AI settings.")
			return
		}
		s.reloadInsightsAI(r.Context())
		http.Redirect(w, r, "/settings?ai_saved=reset#ai-insights", http.StatusSeeOther)
		return
	}

	baseURL := strings.TrimSpace(r.Form.Get("ai_base_url"))
	model := strings.TrimSpace(r.Form.Get("ai_model"))
	apiMode := strings.TrimSpace(r.Form.Get("ai_api_mode"))
	apiKey := strings.TrimSpace(r.Form.Get("ai_api_key"))
	clearKey := r.Form.Get("ai_clear_key") == "1"

	if baseURL != "" {
		u, err := url.Parse(baseURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			s.renderSettingsError(w, r, http.StatusBadRequest, "AI Base URL must be a valid http:// or https:// URL.")
			return
		}
	}

	if action == "test" {
		effective, _ := s.effectiveInsightsAIConfig(r.Context())
		testCfg := effective
		if baseURL != "" {
			testCfg.BaseURL = baseURL
		}
		if model != "" {
			testCfg.Model = model
		}
		if apiMode != "" {
			testCfg.APIMode = apiMode
		}
		if clearKey {
			testCfg.APIKey = ""
		} else if apiKey != "" {
			testCfg.APIKey = apiKey
		}
		testCfg.Timeout = 20 * time.Second
		if !testCfg.Enabled() {
			s.renderSettingsError(w, r, http.StatusBadRequest, "Configure a custom Base URL or an API key before testing the AI connection.")
			return
		}
		started := time.Now()
		client := insightai.New(testCfg)
		probeInput := insightai.Input{
			PeriodLabel: "Last 7 days",
			Timezone:    "UTC",
			ScopeLabels: []insightai.ScopeLabel{{Label: insightai.ScopeOverall, Count: 1}},
			DataQuality: insightai.DataQuality{Level: "high", Note: "connection probe"},
			Evidence: []insightai.Evidence{
				{ID: "ev-probe", Category: "trend", Observation: "Token activity stayed steady at 100%.", Basis: "100% coverage"},
			},
		}
		_, err := client.Synthesize(r.Context(), probeInput)
		elapsed := time.Since(started).Round(10 * time.Millisecond)
		if err != nil {
			s.renderSettingsError(w, r, http.StatusBadGateway, fmt.Sprintf("AI endpoint probe failed after %s: %s", elapsed, err.Error()))
			return
		}
		modelLabel := testCfg.Model
		if modelLabel == "" {
			modelLabel = "default model"
		}
		http.Redirect(w, r, "/settings?ai_tested="+url.QueryEscape(fmt.Sprintf("Connected to %s in %s.", modelLabel, elapsed))+"#ai-insights", http.StatusSeeOther)
		return
	}

	// Preserve current effective key (from SQLite or server.env) when the
	// password input is left blank and "Clear key" is not checked.
	if apiKey == "" && !clearKey {
		currentCfg, _ := s.effectiveInsightsAIConfig(r.Context())
		apiKey = currentCfg.APIKey
	}
	if _, err := s.store.SaveInsightsAISettings(r.Context(), baseURL, model, apiMode, apiKey, true, clearKey); err != nil {
		s.renderSettingsError(w, r, http.StatusBadRequest, "Could not save AI settings: "+err.Error())
		return
	}
	s.reloadInsightsAI(r.Context())
	http.Redirect(w, r, "/settings?ai_saved=1#ai-insights", http.StatusSeeOther)
}

// --- JSON API for Subscriptions ---

func (s *Server) subscriptionsListAPI(w http.ResponseWriter, r *http.Request) {
	subs, err := s.store.ListSubscriptions(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not list subscriptions"})
		return
	}
	if subs == nil {
		subs = []database.Subscription{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"subscriptions": subs})
}

func (s *Server) subscriptionUpsertAPI(w http.ResponseWriter, r *http.Request) {
	if !s.requireAPIMutationOrigin(r) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "cross-origin mutation rejected"})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 32*1024)
	var sub database.Subscription
	if err := json.NewDecoder(r.Body).Decode(&sub); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid subscription JSON"})
		return
	}
	saved, err := s.store.UpsertSubscription(r.Context(), sub)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	s.dropInsightsCache()
	writeJSON(w, http.StatusOK, saved)
}

func (s *Server) subscriptionDeleteAPI(w http.ResponseWriter, r *http.Request) {
	if !s.requireAPIMutationOrigin(r) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "cross-origin mutation rejected"})
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	err := s.store.DeleteSubscription(r.Context(), id)
	if errors.Is(err, database.ErrSubscriptionNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "subscription not found"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not delete subscription"})
		return
	}
	s.dropInsightsCache()
	w.WriteHeader(http.StatusNoContent)
}

// --- Report Pinning & Saved Views Handlers ---

func (s *Server) insightsReportPinPage(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 16*1024)
	if err := r.ParseForm(); err != nil {
		writeAccessibleError(w, http.StatusBadRequest, "Invalid pin request.")
		return
	}
	if !s.validSettingsOrigin(r) || !s.validCSRFToken(r.Form.Get("csrf_token")) {
		writeAccessibleError(w, http.StatusForbidden, "The form could not be verified. Reload the page and try again.")
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	pinned := r.Form.Get("pinned") == "1" || strings.EqualFold(r.Form.Get("pinned"), "true")
	note := strings.TrimSpace(r.Form.Get("note"))
	_ = s.store.SetInsightReportPinned(r.Context(), id, pinned, note)

	period := strings.TrimSpace(r.Form.Get("period"))
	if period == "" {
		period = "30d"
	}
	returnView := strings.TrimSpace(r.Form.Get("return_view"))
	if returnView == "saved" {
		http.Redirect(w, r, "/insights?view=saved&period="+url.QueryEscape(period), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/insights?view=reports&period="+url.QueryEscape(period)+"&report="+url.QueryEscape(id), http.StatusSeeOther)
}

func (s *Server) insightsSaveViewPage(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 16*1024)
	if err := r.ParseForm(); err != nil {
		writeAccessibleError(w, http.StatusBadRequest, "Invalid save view request.")
		return
	}
	if !s.validSettingsOrigin(r) || !s.validCSRFToken(r.Form.Get("csrf_token")) {
		writeAccessibleError(w, http.StatusForbidden, "The form could not be verified. Reload the page and try again.")
		return
	}
	view := database.SavedInsightView{
		Name:      strings.TrimSpace(r.Form.Get("name")),
		ViewMode:  strings.TrimSpace(r.Form.Get("view_mode")),
		Period:    strings.TrimSpace(r.Form.Get("period")),
		Dimension: strings.TrimSpace(r.Form.Get("dimension")),
		Machine:   strings.TrimSpace(r.Form.Get("machine")),
		Provider:  strings.TrimSpace(r.Form.Get("provider")),
		Model:     strings.TrimSpace(r.Form.Get("model")),
		Tool:      strings.TrimSpace(r.Form.Get("tool")),
		ReportID:  strings.TrimSpace(r.Form.Get("report_id")),
		SectionID: strings.TrimSpace(r.Form.Get("section_id")),
	}
	if view.Name == "" {
		view.Name = defaultSavedViewName(view)
	}
	if _, err := s.store.SaveInsightView(r.Context(), view); err != nil {
		writeAccessibleError(w, http.StatusBadRequest, "The view was not saved. Use a name of 80 characters or fewer and try again.")
		return
	}
	http.Redirect(w, r, "/insights?view=saved&period="+url.QueryEscape(view.Period), http.StatusSeeOther)
}

func (s *Server) insightsDeleteViewPage(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 16*1024)
	if err := r.ParseForm(); err != nil {
		writeAccessibleError(w, http.StatusBadRequest, "Invalid delete view request.")
		return
	}
	if !s.validSettingsOrigin(r) || !s.validCSRFToken(r.Form.Get("csrf_token")) {
		writeAccessibleError(w, http.StatusForbidden, "The form could not be verified. Reload the page and try again.")
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	_ = s.store.DeleteSavedInsightView(r.Context(), id)
	period := strings.TrimSpace(r.Form.Get("period"))
	if period == "" {
		period = "30d"
	}
	http.Redirect(w, r, "/insights?view=saved&period="+url.QueryEscape(period), http.StatusSeeOther)
}

func defaultSavedViewName(v database.SavedInsightView) string {
	var parts []string
	if v.Period != "" {
		parts = append(parts, strings.ToUpper(v.Period))
	}
	if v.Provider != "" {
		parts = append(parts, v.Provider)
	}
	if v.Model != "" {
		parts = append(parts, v.Model)
	}
	if v.Tool != "" {
		parts = append(parts, v.Tool)
	}
	if v.Machine != "" {
		parts = append(parts, v.Machine)
	}
	if len(parts) == 0 {
		if v.ViewMode == "reports" {
			return "Saved Report Lens"
		}
		return "Saved Telemetry Lens"
	}
	return strings.Join(parts, " · ")
}

func savedViewHref(v database.SavedInsightView) string {
	params := url.Values{}
	if v.ViewMode != "" && v.ViewMode != "live" {
		params.Set("tab", v.ViewMode)
	}
	if v.Period != "" {
		params.Set("period", v.Period)
	}
	if v.Dimension != "" && v.Dimension != "projects" {
		params.Set("dimension", v.Dimension)
	}
	if v.Machine != "" {
		params.Set("machine", v.Machine)
	}
	if v.Provider != "" {
		params.Set("provider", v.Provider)
	}
	if v.Model != "" {
		params.Set("model", v.Model)
	}
	if v.Tool != "" {
		params.Set("tool", v.Tool)
	}
	if v.ReportID != "" {
		params.Set("report", v.ReportID)
	}
	href := "/insights?" + params.Encode()
	if v.SectionID != "" {
		href += "#rep-" + url.PathEscape(v.SectionID)
	}
	return href
}
