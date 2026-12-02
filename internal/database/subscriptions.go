package database

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
)

const (
	BillingModeSubscription = "subscription"
	BillingModeAPI          = "api"
	BillingModeFree         = "free"
)

var (
	ErrSubscriptionNotFound = sql.ErrNoRows
	ErrSavedViewNotFound    = sql.ErrNoRows
)

// Subscription models a date-bounded billing arrangement (flat subscription,
// pay-as-you-go API, or included/free tier) scoped to a provider and optional
// harness, machine, or account label. Multiple entries over time capture plan
// upgrades, downgrades, and cancellations accurately across historical windows.
type Subscription struct {
	ID           string  `json:"id"`
	Label        string  `json:"label"`
	Provider     string  `json:"provider"`
	Tool         string  `json:"tool,omitempty"`
	MachineID    string  `json:"machine_id,omitempty"`
	AccountLabel string  `json:"account_label,omitempty"`
	BillingMode  string  `json:"billing_mode"` // "subscription", "api", "free"
	MonthlyUSD   float64 `json:"monthly_usd"`
	BillingDay   int     `json:"billing_day"`
	StartDate    string  `json:"start_date"`         // YYYY-MM-DD inclusive
	EndDate      string  `json:"end_date,omitempty"` // YYYY-MM-DD inclusive, or "" if active
	Notes        string  `json:"notes,omitempty"`
	UpdatedAt    string  `json:"updated_at,omitempty"`
}

// SubscriptionROI summarizes window-attributed API-equivalent spend versus
// prorated subscription cost for one date-bounded billing plan.
type SubscriptionROI struct {
	SubscriptionID  string   `json:"subscription_id"`
	Label           string   `json:"label"`
	Provider        string   `json:"provider"`
	Tool            string   `json:"tool,omitempty"`
	MachineID       string   `json:"machine_id,omitempty"`
	AccountLabel    string   `json:"account_label,omitempty"`
	Harnesses       []string `json:"harnesses,omitempty"`
	BillingMode     string   `json:"billing_mode"`
	MonthlyUSD      float64  `json:"monthly_usd"`
	BillingDay      int      `json:"billing_day"`
	StartDate       string   `json:"start_date"`
	EndDate         string   `json:"end_date,omitempty"`
	ActiveNow       bool     `json:"active_now"`
	OverlapDays     float64  `json:"overlap_days"`
	ProratedPlanUSD float64  `json:"prorated_plan_usd"`
	MatchedTokens   int64    `json:"matched_tokens"`
	MatchedEvents   int64    `json:"matched_events"`
	PricedTokens    int64    `json:"priced_tokens"`
	UnpricedTokens  int64    `json:"unpriced_tokens"`
	APICostUSD      float64  `json:"api_cost_usd"`
	HasCost         bool     `json:"has_cost"`
	CacheSavingsUSD float64  `json:"cache_savings_usd"`
	HasCacheSavings bool     `json:"has_cache_savings"`
	ValueMultiplier float64  `json:"value_multiplier"`
	HasMultiplier   bool     `json:"has_multiplier"`
	NetSavingsUSD   float64  `json:"net_savings_usd"`
	CycleStartDate  string   `json:"cycle_start_date,omitempty"`
	CycleEndDate    string   `json:"cycle_end_date,omitempty"`
	CycleAPICostUSD float64  `json:"cycle_api_cost_usd,omitempty"`
	CycleTokens     int64    `json:"cycle_tokens,omitempty"`
	HasCycleData    bool     `json:"has_cycle_data,omitempty"`
}

// SavedInsightView stores a user-bookmarked Insights lens (Live Telemetry
// filter preset or a pinned Agent Visualization Report / section).
type SavedInsightView struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	ViewMode  string `json:"view_mode"` // "live" or "reports"
	Period    string `json:"period"`
	Dimension string `json:"dimension"`
	Machine   string `json:"machine,omitempty"`
	Provider  string `json:"provider,omitempty"`
	Model     string `json:"model,omitempty"`
	Tool      string `json:"tool,omitempty"`
	ReportID  string `json:"report_id,omitempty"`
	SectionID string `json:"section_id,omitempty"`
	CreatedAt string `json:"created_at"`
}

// InsightsAISettings holds optional UI-configured OpenAI / OpenAI-compatible
// endpoint overrides persisted in SQLite app_settings.
type InsightsAISettings struct {
	BaseURL    string `json:"base_url"`
	Model      string `json:"model"`
	APIMode    string `json:"api_mode"`
	APIKey     string `json:"-"`
	HasAPIKey  bool   `json:"has_api_key"`
	Configured bool   `json:"configured"`
	UpdatedAt  string `json:"updated_at,omitempty"`
}

func randomPrefixedID(prefix string) string {
	var buf [6]byte
	_, _ = rand.Read(buf[:])
	return prefix + "-" + hex.EncodeToString(buf[:])
}

func validateDateYMD(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	parsed, err := time.Parse("2006-01-02", raw)
	if err != nil {
		return "", fmt.Errorf("date %q must be YYYY-MM-DD", raw)
	}
	return parsed.Format("2006-01-02"), nil
}

// ValidateSubscription normalizes and validates a date-bounded subscription record.
func ValidateSubscription(sub Subscription) (Subscription, error) {
	sub.ID = strings.TrimSpace(sub.ID)
	sub.Label = strings.TrimSpace(sub.Label)
	sub.Provider = strings.ToLower(strings.TrimSpace(sub.Provider))
	sub.Tool = strings.ToLower(strings.TrimSpace(sub.Tool))
	sub.MachineID = strings.TrimSpace(sub.MachineID)
	sub.AccountLabel = strings.TrimSpace(sub.AccountLabel)
	sub.BillingMode = strings.ToLower(strings.TrimSpace(sub.BillingMode))
	sub.Notes = strings.TrimSpace(sub.Notes)

	if sub.Label == "" {
		return Subscription{}, errors.New("label is required")
	}
	if len([]rune(sub.Label)) > 80 {
		return Subscription{}, errors.New("label must be at most 80 characters")
	}
	if sub.Provider == "" {
		return Subscription{}, errors.New("provider is required")
	}
	if len([]rune(sub.Provider)) > 64 || len([]rune(sub.Tool)) > 64 || len([]rune(sub.MachineID)) > 128 || len([]rune(sub.AccountLabel)) > 80 {
		return Subscription{}, errors.New("subscription scope field exceeds maximum length")
	}
	if strings.ContainsAny(sub.AccountLabel, `@/\`) {
		return Subscription{}, errors.New("account label must be a friendly name or opaque key, not an email or path")
	}
	if len([]rune(sub.Notes)) > 240 {
		return Subscription{}, errors.New("notes must be at most 240 characters")
	}
	switch sub.BillingMode {
	case "", BillingModeSubscription:
		sub.BillingMode = BillingModeSubscription
	case BillingModeAPI, BillingModeFree:
	default:
		return Subscription{}, fmt.Errorf("invalid billing_mode %q (expected subscription, api, or free)", sub.BillingMode)
	}
	if math.IsNaN(sub.MonthlyUSD) || math.IsInf(sub.MonthlyUSD, 0) || sub.MonthlyUSD < 0 || sub.MonthlyUSD > 100_000 {
		return Subscription{}, errors.New("monthly_usd must be a finite non-negative amount")
	}
	if sub.BillingMode == BillingModeSubscription && sub.MonthlyUSD <= 0 {
		return Subscription{}, errors.New("flat subscription requires monthly_usd > 0")
	}
	if sub.BillingMode != BillingModeSubscription {
		sub.MonthlyUSD = 0
	}
	if sub.BillingDay == 0 {
		sub.BillingDay = 1
	}
	if sub.BillingDay < 1 || sub.BillingDay > 31 {
		return Subscription{}, errors.New("billing_day must be between 1 and 31")
	}
	var err error
	sub.StartDate, err = validateDateYMD(sub.StartDate)
	if err != nil || sub.StartDate == "" {
		return Subscription{}, errors.New("start_date is required in YYYY-MM-DD format")
	}
	sub.EndDate, err = validateDateYMD(sub.EndDate)
	if err != nil {
		return Subscription{}, errors.New("end_date must be empty or YYYY-MM-DD")
	}
	if sub.EndDate != "" && sub.EndDate < sub.StartDate {
		return Subscription{}, errors.New("end_date cannot be earlier than start_date")
	}
	if sub.ID == "" {
		sub.ID = randomPrefixedID("sub")
	}
	return sub, nil
}

// ListSubscriptions returns all configured subscriptions ordered with active
// plans first, then newest start_date first.
func (s *Store) ListSubscriptions(ctx context.Context) ([]Subscription, error) {
	rows, err := s.readHandle().QueryContext(ctx, `SELECT
id, label, provider, tool, machine_id, account_label, billing_mode,
monthly_usd, billing_day, start_date, end_date, notes, updated_at
FROM subscriptions
ORDER BY CASE WHEN end_date = '' THEN 0 ELSE 1 END, start_date DESC, provider ASC, id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []Subscription
	for rows.Next() {
		var item Subscription
		if err := rows.Scan(
			&item.ID, &item.Label, &item.Provider, &item.Tool, &item.MachineID,
			&item.AccountLabel, &item.BillingMode, &item.MonthlyUSD, &item.BillingDay,
			&item.StartDate, &item.EndDate, &item.Notes, &item.UpdatedAt,
		); err != nil {
			return nil, err
		}
		list = append(list, item)
	}
	return list, rows.Err()
}

// UpsertSubscription inserts or updates a validated date-bounded subscription.
func (s *Store) UpsertSubscription(ctx context.Context, sub Subscription) (Subscription, error) {
	valid, err := ValidateSubscription(sub)
	if err != nil {
		return Subscription{}, err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	valid.UpdatedAt = now
	_, err = s.db.ExecContext(ctx, `INSERT INTO subscriptions (
id, label, provider, tool, machine_id, account_label, billing_mode,
monthly_usd, billing_day, start_date, end_date, notes, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(id) DO UPDATE SET
label = excluded.label,
provider = excluded.provider,
tool = excluded.tool,
machine_id = excluded.machine_id,
account_label = excluded.account_label,
billing_mode = excluded.billing_mode,
monthly_usd = excluded.monthly_usd,
billing_day = excluded.billing_day,
start_date = excluded.start_date,
end_date = excluded.end_date,
notes = excluded.notes,
updated_at = excluded.updated_at`,
		valid.ID, valid.Label, valid.Provider, valid.Tool, valid.MachineID,
		valid.AccountLabel, valid.BillingMode, valid.MonthlyUSD, valid.BillingDay,
		valid.StartDate, valid.EndDate, valid.Notes, valid.UpdatedAt,
	)
	if err != nil {
		return Subscription{}, fmt.Errorf("save subscription: %w", err)
	}
	return valid, nil
}

// DeleteSubscription deletes a subscription record by ID.
func (s *Store) DeleteSubscription(ctx context.Context, id string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return ErrSubscriptionNotFound
	}
	res, err := s.db.ExecContext(ctx, `DELETE FROM subscriptions WHERE id = ?`, id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrSubscriptionNotFound
	}
	return nil
}

// matchSubscription selects the most specific subscription active on eventDate
// (YYYY-MM-DD) for the given event dimensions. Returns -1 if none matches.
func matchSubscription(subs []Subscription, eventDate, provider, tool, machineID, accountKey string) int {
	if len(subs) == 0 || eventDate == "" {
		return -1
	}
	prov := normalizeForensicProvider(provider)
	if prov == "" {
		return -1
	}
	tl := strings.ToLower(strings.TrimSpace(tool))
	mach := strings.TrimSpace(machineID)
	acct := strings.ToLower(strings.TrimSpace(accountKey))

	bestIdx := -1
	bestScore := -1
	bestStart := ""

	// Track account-labeled subscriptions separately when the event carries no
	// account_key so they serve as a fallback only when no unlabeled matching
	// subscription covers the same provider+date+scope.
	fallbackIdx := -1
	fallbackScore := -1
	fallbackStart := ""

	for i, sub := range subs {
		if normalizeForensicProvider(sub.Provider) != prov {
			continue
		}
		if eventDate < sub.StartDate {
			continue
		}
		if sub.EndDate != "" && eventDate > sub.EndDate {
			continue
		}
		score := 1
		isAccountFallback := false
		if sub.AccountLabel != "" {
			if acct != "" {
				if !strings.EqualFold(sub.AccountLabel, acct) {
					continue
				}
				score += 8
			} else {
				isAccountFallback = true
				score++
			}
		}
		if sub.Tool != "" {
			if tl == "" || !strings.EqualFold(sub.Tool, tl) {
				continue
			}
			score += 4
		}
		if sub.MachineID != "" {
			if mach == "" || !strings.EqualFold(sub.MachineID, mach) {
				continue
			}
			score += 2
		}
		if isAccountFallback {
			if score > fallbackScore || (score == fallbackScore && sub.StartDate > fallbackStart) {
				fallbackIdx = i
				fallbackScore = score
				fallbackStart = sub.StartDate
			}
			continue
		}
		if score > bestScore || (score == bestScore && sub.StartDate > bestStart) {
			bestIdx = i
			bestScore = score
			bestStart = sub.StartDate
		}
	}
	if bestIdx >= 0 {
		return bestIdx
	}
	return fallbackIdx
}

// subscriptionOverlapDays computes how many inclusive calendar days a
// subscription was active inside [winStartDate, winEndDate] (clamped at today).
func subscriptionOverlapDays(sub Subscription, winStartDate, winEndDate, todayDate string) float64 {
	if winStartDate == "" || winEndDate == "" {
		return 0
	}
	effStart := sub.StartDate
	if winStartDate > effStart {
		effStart = winStartDate
	}
	effEnd := winEndDate
	if todayDate != "" && todayDate < effEnd {
		effEnd = todayDate
	}
	if sub.EndDate != "" && sub.EndDate < effEnd {
		effEnd = sub.EndDate
	}
	if effEnd < effStart {
		return 0
	}
	tStart, err1 := time.Parse("2006-01-02", effStart)
	tEnd, err2 := time.Parse("2006-01-02", effEnd)
	if err1 != nil || err2 != nil {
		return 0
	}
	days := tEnd.Sub(tStart).Hours()/24.0 + 1.0
	if days < 0 {
		return 0
	}
	return days
}

// currentBillingCycleDates returns the [start, end] YYYY-MM-DD dates of the
// billing cycle containing today, anchored at billingDay (1..31).
func currentBillingCycleDates(billingDay int, today time.Time) (string, string) {
	if billingDay < 1 {
		billingDay = 1
	}
	if billingDay > 31 {
		billingDay = 31
	}
	y, m, d := today.Date()
	loc := today.Location()
	clampDay := func(year int, month time.Month, day int) time.Time {
		firstNext := time.Date(year, month+1, 1, 0, 0, 0, 0, loc)
		lastDay := firstNext.AddDate(0, 0, -1).Day()
		if day > lastDay {
			day = lastDay
		}
		return time.Date(year, month, day, 0, 0, 0, 0, loc)
	}
	cycleStart := clampDay(y, m, billingDay)
	if d < cycleStart.Day() {
		prevMonth := time.Date(y, m-1, 1, 0, 0, 0, 0, loc)
		cycleStart = clampDay(prevMonth.Year(), prevMonth.Month(), billingDay)
	}
	nextMonth := time.Date(cycleStart.Year(), cycleStart.Month()+1, 1, 0, 0, 0, 0, loc)
	cycleEnd := clampDay(nextMonth.Year(), nextMonth.Month(), billingDay).AddDate(0, 0, -1)
	return cycleStart.Format("2006-01-02"), cycleEnd.Format("2006-01-02")
}

// --- Saved Views ---

func (s *Store) ListSavedInsightViews(ctx context.Context) ([]SavedInsightView, error) {
	rows, err := s.readHandle().QueryContext(ctx, `SELECT
id, name, view_mode, period, dimension, machine, provider, model, tool, report_id, section_id, created_at
FROM insight_saved_views
ORDER BY created_at DESC, id DESC
LIMIT 50`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var views []SavedInsightView
	for rows.Next() {
		var v SavedInsightView
		if err := rows.Scan(&v.ID, &v.Name, &v.ViewMode, &v.Period, &v.Dimension, &v.Machine, &v.Provider, &v.Model, &v.Tool, &v.ReportID, &v.SectionID, &v.CreatedAt); err != nil {
			return nil, err
		}
		views = append(views, v)
	}
	return views, rows.Err()
}

func (s *Store) SaveInsightView(ctx context.Context, view SavedInsightView) (SavedInsightView, error) {
	view.Name = strings.TrimSpace(view.Name)
	if view.Name == "" {
		return SavedInsightView{}, errors.New("view name is required")
	}
	if len([]rune(view.Name)) > 80 {
		return SavedInsightView{}, errors.New("view name exceeds 80 characters")
	}
	view.ViewMode = strings.ToLower(strings.TrimSpace(view.ViewMode))
	if view.ViewMode != "reports" {
		view.ViewMode = "live"
	}
	view.Period = strings.TrimSpace(view.Period)
	if view.Period == "" {
		view.Period = "30d"
	}
	view.Dimension = strings.TrimSpace(view.Dimension)
	if view.Dimension == "" {
		view.Dimension = "projects"
	}
	view.Machine = strings.TrimSpace(view.Machine)
	view.Provider = strings.TrimSpace(view.Provider)
	view.Model = strings.TrimSpace(view.Model)
	view.Tool = strings.TrimSpace(view.Tool)
	view.ReportID = strings.TrimSpace(view.ReportID)
	view.SectionID = strings.TrimSpace(view.SectionID)
	if view.ID == "" {
		view.ID = randomPrefixedID("view")
	}
	view.CreatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	_, err := s.db.ExecContext(ctx, `INSERT INTO insight_saved_views (
id, name, view_mode, period, dimension, machine, provider, model, tool, report_id, section_id, created_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		view.ID, view.Name, view.ViewMode, view.Period, view.Dimension,
		view.Machine, view.Provider, view.Model, view.Tool, view.ReportID, view.SectionID, view.CreatedAt,
	)
	if err != nil {
		return SavedInsightView{}, fmt.Errorf("save insight view: %w", err)
	}
	return view, nil
}

func (s *Store) DeleteSavedInsightView(ctx context.Context, id string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return ErrSavedViewNotFound
	}
	res, err := s.db.ExecContext(ctx, `DELETE FROM insight_saved_views WHERE id = ?`, id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrSavedViewNotFound
	}
	return nil
}

// --- App Settings (Frontend AI Insights Configuration) ---

const (
	appSettingAIBaseURL = "insights_ai_base_url"
	appSettingAIModel   = "insights_ai_model"
	appSettingAIMode    = "insights_ai_api_mode"
	appSettingAIAPIKey  = "insights_ai_api_key"
)

func (s *Store) GetInsightsAISettings(ctx context.Context) (InsightsAISettings, error) {
	rows, err := s.readHandle().QueryContext(ctx, `SELECT key, value, updated_at FROM app_settings
WHERE key IN (?, ?, ?, ?)`, appSettingAIBaseURL, appSettingAIModel, appSettingAIMode, appSettingAIAPIKey)
	if err != nil {
		return InsightsAISettings{}, err
	}
	defer rows.Close()
	var cfg InsightsAISettings
	for rows.Next() {
		var k, v, updated string
		if err := rows.Scan(&k, &v, &updated); err != nil {
			return InsightsAISettings{}, err
		}
		cfg.Configured = true
		if updated > cfg.UpdatedAt {
			cfg.UpdatedAt = updated
		}
		switch k {
		case appSettingAIBaseURL:
			cfg.BaseURL = strings.TrimSpace(v)
		case appSettingAIModel:
			cfg.Model = strings.TrimSpace(v)
		case appSettingAIMode:
			cfg.APIMode = strings.TrimSpace(v)
		case appSettingAIAPIKey:
			cfg.APIKey = strings.TrimSpace(v)
			cfg.HasAPIKey = cfg.APIKey != ""
		}
	}
	return cfg, rows.Err()
}

func (s *Store) SaveInsightsAISettings(ctx context.Context, baseURL, model, apiMode, apiKey string, keepExistingKey, clearKey bool) (InsightsAISettings, error) {
	baseURL = strings.TrimSpace(baseURL)
	model = strings.TrimSpace(model)
	apiMode = strings.ToLower(strings.TrimSpace(apiMode))
	apiKey = strings.TrimSpace(apiKey)

	switch apiMode {
	case "", "auto", "chat_completions", "responses":
	default:
		return InsightsAISettings{}, fmt.Errorf("invalid api_mode %q", apiMode)
	}
	if len(baseURL) > 512 || len(model) > 128 || len(apiKey) > 512 {
		return InsightsAISettings{}, errors.New("AI setting exceeds length limit")
	}

	existing, err := s.GetInsightsAISettings(ctx)
	if err != nil {
		return InsightsAISettings{}, err
	}
	finalKey := apiKey
	if clearKey {
		finalKey = ""
	} else if finalKey == "" && keepExistingKey {
		finalKey = existing.APIKey
	}

	now := time.Now().UTC().Format(time.RFC3339Nano)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return InsightsAISettings{}, err
	}
	defer func() { _ = tx.Rollback() }()

	pairs := map[string]string{
		appSettingAIBaseURL: baseURL,
		appSettingAIModel:   model,
		appSettingAIMode:    apiMode,
		appSettingAIAPIKey:  finalKey,
	}
	for k, v := range pairs {
		if _, err := tx.ExecContext(ctx, `INSERT INTO app_settings (key, value, updated_at) VALUES (?, ?, ?)
ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`, k, v, now); err != nil {
			return InsightsAISettings{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return InsightsAISettings{}, err
	}
	return s.GetInsightsAISettings(ctx)
}

func (s *Store) ResetInsightsAISettings(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM app_settings WHERE key IN (?, ?, ?, ?)`,
		appSettingAIBaseURL, appSettingAIModel, appSettingAIMode, appSettingAIAPIKey)
	return err
}
