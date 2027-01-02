package database

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/tokemon/tokemon/internal/usage"
)

const (
	BillingModeSubscription = "subscription"
	BillingModeTrial        = "trial"
	BillingModeAPI          = "api"
	BillingModeFree         = "free"
	BillingModeLocal        = "local"

	WeeklyWindowCalendar = "calendar"
	WeeklyWindowRolling  = "rolling"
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
	ID                 string  `json:"id"`
	Label              string  `json:"label"`
	Provider           string  `json:"provider"`
	Tool               string  `json:"tool,omitempty"`
	MachineID          string  `json:"machine_id,omitempty"`
	AccountLabel       string  `json:"account_label,omitempty"`
	BillingMode        string  `json:"billing_mode"` // "subscription", "api", "free"
	MonthlyUSD         float64 `json:"monthly_usd"`
	FiveHourBudgetUSD  float64 `json:"five_hour_budget_usd,omitempty"`
	WeeklyBudgetUSD    float64 `json:"weekly_budget_usd,omitempty"`
	WeeklyBudgetTokens int64   `json:"weekly_budget_tokens,omitempty"`
	WeeklyWindow       string  `json:"weekly_window,omitempty"`
	MonthlyBudgetUSD   float64 `json:"monthly_budget_usd,omitempty"`
	BillingDay         int     `json:"billing_day"`
	StartDate          string  `json:"start_date"`         // YYYY-MM-DD inclusive
	EndDate            string  `json:"end_date,omitempty"` // YYYY-MM-DD inclusive, or "" if active
	Notes              string  `json:"notes,omitempty"`
	UpdatedAt          string  `json:"updated_at,omitempty"`
}

// SubscriptionROI summarizes window-attributed API-equivalent spend versus
// prorated subscription cost for one date-bounded billing plan.
type SubscriptionROI struct {
	SubscriptionID      string   `json:"subscription_id"`
	Label               string   `json:"label"`
	Provider            string   `json:"provider"`
	Tool                string   `json:"tool,omitempty"`
	MachineID           string   `json:"machine_id,omitempty"`
	AccountLabel        string   `json:"account_label,omitempty"`
	AccountDisplayLabel string   `json:"account_display_label,omitempty"`
	Harnesses           []string `json:"harnesses,omitempty"`
	BillingMode         string   `json:"billing_mode"`
	MonthlyUSD          float64  `json:"monthly_usd"`
	FiveHourBudgetUSD   float64  `json:"five_hour_budget_usd,omitempty"`
	WeeklyBudgetUSD     float64  `json:"weekly_budget_usd,omitempty"`
	WeeklyBudgetTokens  int64    `json:"weekly_budget_tokens,omitempty"`
	WeeklyWindow        string   `json:"weekly_window,omitempty"`
	MonthlyBudgetUSD    float64  `json:"monthly_budget_usd,omitempty"`
	BillingDay          int      `json:"billing_day"`
	StartDate           string   `json:"start_date"`
	EndDate             string   `json:"end_date,omitempty"`
	ActiveNow           bool     `json:"active_now"`
	HasExpiry           bool     `json:"has_expiry,omitempty"`
	DaysRemaining       int      `json:"days_remaining,omitempty"`
	OverlapDays         float64  `json:"overlap_days"`
	ProratedPlanUSD     float64  `json:"prorated_plan_usd"`
	MatchedTokens       int64    `json:"matched_tokens"`
	MatchedEvents       int64    `json:"matched_events"`
	PricedTokens        int64    `json:"priced_tokens"`
	UnpricedTokens      int64    `json:"unpriced_tokens"`
	APICostUSD          float64  `json:"api_cost_usd"`
	HasCost             bool     `json:"has_cost"`
	CacheSavingsUSD     float64  `json:"cache_savings_usd"`
	HasCacheSavings     bool     `json:"has_cache_savings"`
	ValueMultiplier     float64  `json:"value_multiplier"`
	HasMultiplier       bool     `json:"has_multiplier"`
	NetSavingsUSD       float64  `json:"net_savings_usd"`
	CycleStartDate      string   `json:"cycle_start_date,omitempty"`
	CycleEndDate        string   `json:"cycle_end_date,omitempty"`
	CycleAPICostUSD     float64  `json:"cycle_api_cost_usd,omitempty"`
	CycleTokens         int64    `json:"cycle_tokens,omitempty"`
	HasCycleData        bool     `json:"has_cycle_data,omitempty"`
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
	case BillingModeTrial, BillingModeAPI, BillingModeFree, BillingModeLocal:
	default:
		return Subscription{}, fmt.Errorf("invalid billing_mode %q (expected subscription, trial, api, free, or local)", sub.BillingMode)
	}
	if math.IsNaN(sub.MonthlyUSD) || math.IsInf(sub.MonthlyUSD, 0) || sub.MonthlyUSD < 0 || sub.MonthlyUSD > 100_000 {
		return Subscription{}, errors.New("monthly_usd must be a finite non-negative amount")
	}
	if math.IsNaN(sub.FiveHourBudgetUSD) || math.IsInf(sub.FiveHourBudgetUSD, 0) || sub.FiveHourBudgetUSD < 0 || sub.FiveHourBudgetUSD > 1_000_000 {
		return Subscription{}, errors.New("five_hour_budget_usd must be a finite non-negative amount up to 1000000")
	}
	if math.IsNaN(sub.WeeklyBudgetUSD) || math.IsInf(sub.WeeklyBudgetUSD, 0) || sub.WeeklyBudgetUSD < 0 || sub.WeeklyBudgetUSD > 1_000_000 {
		return Subscription{}, errors.New("weekly_budget_usd must be a finite non-negative amount up to 1000000")
	}
	if sub.WeeklyBudgetTokens < 0 || sub.WeeklyBudgetTokens > 1_000_000_000_000 {
		return Subscription{}, errors.New("weekly_budget_tokens must be non-negative and at most 1000000000000")
	}
	sub.WeeklyWindow = strings.ToLower(strings.TrimSpace(sub.WeeklyWindow))
	switch sub.WeeklyWindow {
	case "", WeeklyWindowCalendar:
		sub.WeeklyWindow = WeeklyWindowCalendar
	case WeeklyWindowRolling:
	default:
		return Subscription{}, fmt.Errorf("invalid weekly_window %q (expected calendar or rolling)", sub.WeeklyWindow)
	}
	if math.IsNaN(sub.MonthlyBudgetUSD) || math.IsInf(sub.MonthlyBudgetUSD, 0) || sub.MonthlyBudgetUSD < 0 || sub.MonthlyBudgetUSD > 1_000_000 {
		return Subscription{}, errors.New("monthly_budget_usd must be a finite non-negative amount up to 1000000")
	}
	if sub.BillingMode == BillingModeSubscription && sub.MonthlyUSD <= 0 {
		return Subscription{}, errors.New("flat subscription requires monthly_usd > 0")
	}
	if sub.BillingMode != BillingModeSubscription && sub.BillingMode != BillingModeTrial {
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

const subscriptionSelectCols = `id, label, provider, tool, machine_id, account_label, billing_mode,
monthly_usd, five_hour_budget_usd, weekly_budget_usd, weekly_budget_tokens, weekly_window, monthly_budget_usd, billing_day, start_date, end_date, notes, updated_at`

func scanSubscription(scanner interface{ Scan(...any) error }) (Subscription, error) {
	var item Subscription
	err := scanner.Scan(
		&item.ID, &item.Label, &item.Provider, &item.Tool, &item.MachineID,
		&item.AccountLabel, &item.BillingMode, &item.MonthlyUSD,
		&item.FiveHourBudgetUSD, &item.WeeklyBudgetUSD, &item.WeeklyBudgetTokens,
		&item.WeeklyWindow, &item.MonthlyBudgetUSD, &item.BillingDay,
		&item.StartDate, &item.EndDate, &item.Notes, &item.UpdatedAt,
	)
	if item.WeeklyWindow == "" {
		item.WeeklyWindow = WeeklyWindowCalendar
	}
	return item, err
}

// GetSubscription fetches a single subscription record by ID.
func (s *Store) GetSubscription(ctx context.Context, id string) (Subscription, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return Subscription{}, ErrSubscriptionNotFound
	}
	return scanSubscription(s.readHandle().QueryRowContext(ctx, `SELECT `+subscriptionSelectCols+` FROM subscriptions WHERE id = ?`, id))
}

// ListSubscriptions returns all configured subscriptions ordered with active
// plans first, then newest start_date first.
func (s *Store) ListSubscriptions(ctx context.Context) ([]Subscription, error) {
	rows, err := s.readHandle().QueryContext(ctx, `SELECT
`+subscriptionSelectCols+`
FROM subscriptions
ORDER BY CASE WHEN end_date = '' THEN 0 ELSE 1 END, start_date DESC, provider ASC, id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []Subscription
	for rows.Next() {
		item, err := scanSubscription(rows)
		if err != nil {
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
`+subscriptionSelectCols+`
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(id) DO UPDATE SET
label = excluded.label,
provider = excluded.provider,
tool = excluded.tool,
machine_id = excluded.machine_id,
account_label = excluded.account_label,
billing_mode = excluded.billing_mode,
monthly_usd = excluded.monthly_usd,
five_hour_budget_usd = excluded.five_hour_budget_usd,
weekly_budget_usd = excluded.weekly_budget_usd,
weekly_budget_tokens = excluded.weekly_budget_tokens,
weekly_window = excluded.weekly_window,
monthly_budget_usd = excluded.monthly_budget_usd,
billing_day = excluded.billing_day,
start_date = excluded.start_date,
end_date = excluded.end_date,
notes = excluded.notes,
updated_at = excluded.updated_at`,
		valid.ID, valid.Label, valid.Provider, valid.Tool, valid.MachineID,
		valid.AccountLabel, valid.BillingMode, valid.MonthlyUSD,
		valid.FiveHourBudgetUSD, valid.WeeklyBudgetUSD, valid.WeeklyBudgetTokens,
		valid.WeeklyWindow, valid.MonthlyBudgetUSD, valid.BillingDay,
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

// ChangeSubscription atomically transitions an existing subscription to a new
// plan starting on effectiveDate (YYYY-MM-DD): oldID is closed on
// effectiveDate - 1 day (clamped to >= old.StartDate) and next is inserted
// with a fresh ID, inheriting scope fields (provider, tool, machine_id,
// account_label, billing_day) unless overridden. Historical ROI windows stay
// accurate across both periods with zero history loss.
func (s *Store) ChangeSubscription(ctx context.Context, oldID, effectiveDate string, next Subscription) (Subscription, Subscription, error) {
	oldID = strings.TrimSpace(oldID)
	if oldID == "" {
		return Subscription{}, Subscription{}, ErrSubscriptionNotFound
	}
	effDate, err := validateDateYMD(effectiveDate)
	if err != nil || effDate == "" {
		return Subscription{}, Subscription{}, errors.New("effective_date is required in YYYY-MM-DD format")
	}
	effTime, err := time.Parse("2006-01-02", effDate)
	if err != nil {
		return Subscription{}, Subscription{}, errors.New("effective_date is required in YYYY-MM-DD format")
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Subscription{}, Subscription{}, err
	}
	defer func() { _ = tx.Rollback() }()

	prev, err := scanSubscription(tx.QueryRowContext(ctx, `SELECT `+subscriptionSelectCols+` FROM subscriptions WHERE id = ?`, oldID))
	if errors.Is(err, sql.ErrNoRows) {
		return Subscription{}, Subscription{}, ErrSubscriptionNotFound
	}
	if err != nil {
		return Subscription{}, Subscription{}, err
	}

	closeDate := effTime.AddDate(0, 0, -1).Format("2006-01-02")
	if closeDate < prev.StartDate {
		closeDate = prev.StartDate
	}

	next.ID = ""
	if strings.TrimSpace(next.Provider) == "" {
		next.Provider = prev.Provider
	}
	if strings.TrimSpace(next.Tool) == "" {
		next.Tool = prev.Tool
	}
	if strings.TrimSpace(next.MachineID) == "" {
		next.MachineID = prev.MachineID
	}
	if strings.TrimSpace(next.AccountLabel) == "" {
		next.AccountLabel = prev.AccountLabel
	}
	if strings.TrimSpace(next.WeeklyWindow) == "" {
		next.WeeklyWindow = prev.WeeklyWindow
	}
	if next.BillingDay == 0 {
		next.BillingDay = prev.BillingDay
	}
	next.StartDate = effDate

	validNext, err := ValidateSubscription(next)
	if err != nil {
		return Subscription{}, Subscription{}, err
	}

	now := time.Now().UTC().Format(time.RFC3339Nano)
	prev.EndDate = closeDate
	prev.UpdatedAt = now
	validNext.UpdatedAt = now

	if _, err := tx.ExecContext(ctx, `UPDATE subscriptions SET end_date = ?, updated_at = ? WHERE id = ?`,
		prev.EndDate, prev.UpdatedAt, prev.ID); err != nil {
		return Subscription{}, Subscription{}, fmt.Errorf("close previous subscription: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO subscriptions (
`+subscriptionSelectCols+`
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		validNext.ID, validNext.Label, validNext.Provider, validNext.Tool, validNext.MachineID,
		validNext.AccountLabel, validNext.BillingMode, validNext.MonthlyUSD,
		validNext.FiveHourBudgetUSD, validNext.WeeklyBudgetUSD, validNext.WeeklyBudgetTokens,
		validNext.WeeklyWindow, validNext.MonthlyBudgetUSD, validNext.BillingDay,
		validNext.StartDate, validNext.EndDate, validNext.Notes, validNext.UpdatedAt,
	); err != nil {
		return Subscription{}, Subscription{}, fmt.Errorf("create replacement subscription: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return Subscription{}, Subscription{}, err
	}
	return prev, validNext, nil
}

// DetectedAccountSummary is the fleet-merged view of a locally detected
// harness account grouped by (provider, account_key).
type DetectedAccountSummary struct {
	Provider      string   `json:"provider"`
	AccountKey    string   `json:"account_key"`
	DisplayLabel  string   `json:"display_label"`
	Machines      []string `json:"machines,omitempty"`
	Tools         []string `json:"tools,omitempty"`
	PlanName      string   `json:"plan_name,omitempty"`
	PlanTier      string   `json:"plan_tier,omitempty"`
	BillingMode   string   `json:"billing_mode,omitempty"`
	SuggestedUSD  float64  `json:"suggested_usd,omitempty"`
	ActiveStart   string   `json:"active_start,omitempty"`
	ActiveUntil   string   `json:"active_until,omitempty"`
	RateLimitTier string   `json:"rate_limit_tier,omitempty"`
	Source        string   `json:"source,omitempty"`
	FirstSeenAt   string   `json:"first_seen_at,omitempty"`
	LastSeenAt    string   `json:"last_seen_at,omitempty"`
	Tracked       bool     `json:"tracked"`
}

// ObservedAccount combines account keys observed across usage_events and
// detected_accounts for Settings account-alias management.
type ObservedAccount struct {
	AccountKey    string   `json:"account_key"`
	Provider      string   `json:"provider"`
	Machines      []string `json:"machines,omitempty"`
	PlanName      string   `json:"plan_name,omitempty"`
	Tokens        int64    `json:"tokens"`
	Events        int64    `json:"events"`
	UnknownEvents int64    `json:"unknown_events,omitempty"`
	LastUsedAt    string   `json:"last_used_at,omitempty"`
	FirstUsedAt   string   `json:"first_used_at,omitempty"`
}

// UpsertDetectedAccounts validates and persists locally detected accounts
// reported in an agent heartbeat for machineID.
func (s *Store) UpsertDetectedAccounts(ctx context.Context, machineID string, detected []usage.DetectedAccount) error {
	machineID = strings.TrimSpace(machineID)
	if machineID == "" {
		return errors.New("machine ID is required")
	}
	if len(detected) == 0 {
		return nil
	}
	if len(detected) > usage.MaxDetectedAccounts {
		return fmt.Errorf("too many detected accounts (max %d)", usage.MaxDetectedAccounts)
	}
	for i, acct := range detected {
		if err := acct.Validate(); err != nil {
			return fmt.Errorf("detected account %d: %w", i+1, err)
		}
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	for _, acct := range detected {
		prov := usage.NormalizeAccountProvider(acct.Provider)
		if prov == "" {
			prov = strings.ToLower(strings.TrimSpace(acct.Provider))
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO detected_accounts (
machine_id, provider, account_key, tool, plan_name, plan_tier, billing_mode,
suggested_usd, active_start, active_until, rate_limit_tier, source, first_seen_at, last_seen_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(machine_id, provider, account_key) DO UPDATE SET
tool = CASE WHEN excluded.tool <> '' THEN excluded.tool ELSE detected_accounts.tool END,
plan_name = CASE WHEN excluded.plan_name <> '' THEN excluded.plan_name ELSE detected_accounts.plan_name END,
plan_tier = CASE WHEN excluded.plan_tier <> '' THEN excluded.plan_tier ELSE detected_accounts.plan_tier END,
billing_mode = CASE WHEN excluded.billing_mode <> '' THEN excluded.billing_mode ELSE detected_accounts.billing_mode END,
suggested_usd = CASE WHEN excluded.suggested_usd > 0 THEN excluded.suggested_usd ELSE detected_accounts.suggested_usd END,
active_start = CASE WHEN excluded.active_start <> '' THEN excluded.active_start ELSE detected_accounts.active_start END,
active_until = CASE WHEN excluded.active_until <> '' THEN excluded.active_until ELSE detected_accounts.active_until END,
rate_limit_tier = CASE WHEN excluded.rate_limit_tier <> '' THEN excluded.rate_limit_tier ELSE detected_accounts.rate_limit_tier END,
source = CASE WHEN excluded.source <> '' THEN excluded.source ELSE detected_accounts.source END,
last_seen_at = excluded.last_seen_at`,
			machineID, prov, strings.TrimSpace(acct.AccountKey), strings.ToLower(strings.TrimSpace(acct.Tool)),
			strings.TrimSpace(acct.PlanName), strings.TrimSpace(acct.PlanTier), strings.ToLower(strings.TrimSpace(acct.BillingMode)),
			acct.SuggestedUSD, strings.TrimSpace(acct.ActiveStart), strings.TrimSpace(acct.ActiveUntil),
			strings.TrimSpace(acct.RateLimitTier), strings.TrimSpace(acct.Source), now, now,
		); err != nil {
			return fmt.Errorf("upsert detected account: %w", err)
		}
	}
	return tx.Commit()
}

// ListDetectedAccounts returns fleet-merged detected harness accounts grouped
// by (provider, account_key), annotated with display aliases and whether an
// active subscription currently covers each account.
func (s *Store) ListDetectedAccounts(ctx context.Context) ([]DetectedAccountSummary, error) {
	// Load lookups before opening rows: querying while holding a result set
	// takes a second pool connection and deadlocks under concurrent renders.
	aliases, _ := s.DisplayAliases(ctx)
	acctAliases := accountAliasLookup(aliases)
	subs, _ := s.ListSubscriptions(ctx)
	samplePlanTypes := s.detectedPlanTypesByAccount(ctx)
	rows, err := s.readHandle().QueryContext(ctx, `SELECT
machine_id, provider, account_key, tool, plan_name, plan_tier, billing_mode,
suggested_usd, active_start, active_until, rate_limit_tier, source, first_seen_at, last_seen_at
FROM detected_accounts
ORDER BY last_seen_at DESC, provider ASC, account_key ASC, machine_id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	now := time.Now()
	todayDate := now.In(s.reportingLocation()).Format("2006-01-02")

	type merged struct {
		summary  DetectedAccountSummary
		machines map[string]struct{}
		tools    map[string]struct{}
		rows     []detectedPlanRow
	}
	byKey := make(map[string]*merged)
	for rows.Next() {
		var machineID, provider, accountKey, tool, planName, planTier, billingMode string
		var activeStart, activeUntil, rateLimitTier, source, firstSeen, lastSeen string
		var suggestedUSD float64
		if err := rows.Scan(
			&machineID, &provider, &accountKey, &tool, &planName, &planTier, &billingMode,
			&suggestedUSD, &activeStart, &activeUntil, &rateLimitTier, &source, &firstSeen, &lastSeen,
		); err != nil {
			return nil, err
		}
		normProv := normalizeForensicProvider(provider)
		if normProv == "" {
			normProv = strings.ToLower(strings.TrimSpace(provider))
		}
		trimmedKey := strings.TrimSpace(accountKey)
		mapKey := detectedAccountGroupKey(provider, accountKey)
		m := byKey[mapKey]
		if m == nil {
			m = &merged{
				summary: DetectedAccountSummary{
					Provider:    normProv,
					AccountKey:  trimmedKey,
					FirstSeenAt: firstSeen,
					LastSeenAt:  lastSeen,
				},
				machines: make(map[string]struct{}),
				tools:    make(map[string]struct{}),
			}
			byKey[mapKey] = m
		}
		if machineID != "" {
			m.machines[machineID] = struct{}{}
		}
		if tool != "" {
			m.tools[tool] = struct{}{}
		}
		// Plan-scoped fields are resolved over the whole group after every
		// machine has been read: rows are ordered by last_seen_at DESC, so
		// newest-first order is the tie-breaker, not the answer.
		m.rows = append(m.rows, detectedPlanRow{
			planName:      planName,
			planTier:      planTier,
			billingMode:   billingMode,
			suggestedUSD:  suggestedUSD,
			activeStart:   activeStart,
			activeUntil:   activeUntil,
			rateLimitTier: rateLimitTier,
			lastSeenAt:    lastSeen,
		})
		if m.summary.Source == "" && source != "" {
			m.summary.Source = source
		}
		if firstSeen != "" && (m.summary.FirstSeenAt == "" || firstSeen < m.summary.FirstSeenAt) {
			m.summary.FirstSeenAt = firstSeen
		}
		if lastSeen != "" && lastSeen > m.summary.LastSeenAt {
			m.summary.LastSeenAt = lastSeen
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	out := make([]DetectedAccountSummary, 0, len(byKey))
	for mapKey, m := range byKey {
		resolveDetectedAccountPlan(&m.summary, m.rows, samplePlanTypes[mapKey], now)
		m.summary.Machines = sortedStringSet(m.machines)
		m.summary.Tools = sortedStringSet(m.tools)
		m.summary.DisplayLabel = resolveAccountDisplayLabel(m.summary.Provider, m.summary.AccountKey, acctAliases)
		toolHint := ""
		if len(m.summary.Tools) == 1 {
			toolHint = m.summary.Tools[0]
		}
		machHint := ""
		if len(m.summary.Machines) == 1 {
			machHint = m.summary.Machines[0]
		}
		m.summary.Tracked = matchSubscriptionWithAliases(subs, todayDate, m.summary.Provider, toolHint, machHint, m.summary.AccountKey, acctAliases) >= 0
		out = append(out, m.summary)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Provider != out[j].Provider {
			return out[i].Provider < out[j].Provider
		}
		return out[i].AccountKey < out[j].AccountKey
	})
	return out, nil
}

// detectedPlanConsensusWindow bounds how old a machine's detected plan may be
// and still count as a fleet-consensus vote, so a machine whose cached auth
// token was never refreshed cannot outvote the machines reporting today.
// Accounts whose every machine is older than the window fall back to counting
// all of them, so an idle account never loses its plan.
const detectedPlanConsensusWindow = 30 * 24 * time.Hour

// detectedPlanRow is the plan-scoped half of one machine's detected-account
// row, as reported in that machine's latest heartbeat.
type detectedPlanRow struct {
	planName      string
	planTier      string
	billingMode   string
	suggestedUSD  float64
	activeStart   string
	activeUntil   string
	rateLimitTier string
	lastSeenAt    string
}

// detectedPlanVote is the set of machines whose rows agree on one plan.
type detectedPlanVote struct {
	tokens []string
	rows   []detectedPlanRow
}

// detectedAccountGroupKey is the (provider, account_key) identity shared by
// detected_accounts and rate_limit_samples: providers are normalized the same
// way every fleet-wide account view normalizes them, and account keys compare
// case-insensitively.
func detectedAccountGroupKey(provider, accountKey string) string {
	normProv := normalizeForensicProvider(provider)
	if normProv == "" {
		normProv = strings.ToLower(strings.TrimSpace(provider))
	}
	return normProv + "\x00" + strings.ToLower(strings.TrimSpace(accountKey))
}

// detectedPlanTypesByAccount returns the newest non-empty
// rate_limit_samples plan_type per (provider, account_key). A rate-limit
// sample is reported by the provider itself, so it outranks any machine's
// cached auth token for the same account. The lookup is best-effort — plan
// consensus falls back to machine votes when it fails — and every row is read
// before the caller opens its own result set, so one pool connection is never
// asked to serve a nested query.
func (s *Store) detectedPlanTypesByAccount(ctx context.Context) map[string]string {
	rows, err := s.readHandle().QueryContext(ctx, `SELECT provider, account_key, plan_type
FROM rate_limit_samples
WHERE plan_type <> ''
ORDER BY observed_at ASC, sample_id ASC`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	out := make(map[string]string)
	for rows.Next() {
		var provider, accountKey, planType string
		if err := rows.Scan(&provider, &accountKey, &planType); err != nil {
			return out
		}
		planType = strings.TrimSpace(planType)
		if planType == "" {
			continue
		}
		out[detectedAccountGroupKey(provider, accountKey)] = planType
	}
	return out
}

// resolveDetectedAccountPlan fills the plan-scoped fields of a fleet-merged
// account from the machine vote that matches the authoritative rate-limit
// plan_type, else from the vote the most machines agree on. Reported rows
// arrive newest-first, which breaks ties and backfills fields a machine left
// unknown within the winning plan.
func resolveDetectedAccountPlan(summary *DetectedAccountSummary, rows []detectedPlanRow, planType string, now time.Time) {
	votes := detectedPlanVotes(rows, now.Add(-detectedPlanConsensusWindow))
	if len(votes) == 0 {
		votes = detectedPlanVotes(rows, time.Time{})
	}
	if len(votes) == 0 {
		// No machine reported a plan at all: the plan stays unknown rather
		// than guessed, but plan-scoped metadata the fleet did report is kept.
		applyDetectedPlanFields(summary, rows)
		return
	}
	winner := majorityDetectedPlanVote(votes)
	if matched := detectedPlanVoteForType(votes, planType); matched != nil {
		winner = matched
	}
	applyDetectedPlanFields(summary, winner.rows)
}

// detectedPlanVotes groups rows into plans, skipping rows last seen before
// cutoff and rows that report no plan. Agreement is transitive only through
// the vote a row joins, so rows are walked in their newest-first order.
func detectedPlanVotes(rows []detectedPlanRow, cutoff time.Time) []*detectedPlanVote {
	var votes []*detectedPlanVote
	for _, row := range rows {
		if row.lastSeenAt != "" && !cutoff.IsZero() {
			seen, err := timeParse(row.lastSeenAt)
			if err == nil && seen.Before(cutoff) {
				continue
			}
		}
		candidates := row.planTokens()
		if len(candidates) == 0 {
			continue
		}
		var target *detectedPlanVote
		for _, vote := range votes {
			if vote.agreesWithAny(candidates) {
				target = vote
				break
			}
		}
		if target == nil {
			target = &detectedPlanVote{}
			votes = append(votes, target)
		}
		target.tokens = append(target.tokens, candidates...)
		target.rows = append(target.rows, row)
	}
	return votes
}

// majorityDetectedPlanVote returns the vote backed by the most machines. Votes
// are built newest-first, so a count tie keeps the most recently seen plan.
func majorityDetectedPlanVote(votes []*detectedPlanVote) *detectedPlanVote {
	best := votes[0]
	for _, vote := range votes[1:] {
		if len(vote.rows) > len(best.rows) {
			best = vote
		}
	}
	return best
}

// detectedPlanVoteForType returns the newest vote whose plan agrees with an
// authoritative rate-limit plan_type, or nil when no machine reports it.
func detectedPlanVoteForType(votes []*detectedPlanVote, planType string) *detectedPlanVote {
	token := normalizePlanToken(planType)
	if token == "" {
		return nil
	}
	for _, vote := range votes {
		if vote.agreesWith(token) {
			return vote
		}
	}
	return nil
}

func (v *detectedPlanVote) agreesWith(token string) bool {
	for _, have := range v.tokens {
		if planTokensAgree(have, token) {
			return true
		}
	}
	return false
}

func (v *detectedPlanVote) agreesWithAny(tokens []string) bool {
	for _, token := range tokens {
		if v.agreesWith(token) {
			return true
		}
	}
	return false
}

// planTokens returns the normalized plans this row reports. The plan name is
// the display form and the tier the machine's own enum; both are kept so a
// name-only report still votes with a tier-only one.
func (r detectedPlanRow) planTokens() []string {
	var out []string
	for _, raw := range []string{r.planName, r.planTier} {
		if token := normalizePlanToken(raw); token != "" && !slices.Contains(out, token) {
			out = append(out, token)
		}
	}
	return out
}

// applyDetectedPlanFields copies the first known value of every plan-scoped
// field from the given newest-first rows. Rows sharing a plan describe the same
// billing state, so filling one machine's gaps from another cannot mix plans.
func applyDetectedPlanFields(summary *DetectedAccountSummary, rows []detectedPlanRow) {
	summary.PlanName, summary.PlanTier = "", ""
	summary.BillingMode, summary.SuggestedUSD = "", 0
	summary.ActiveStart, summary.ActiveUntil, summary.RateLimitTier = "", "", ""
	for _, row := range rows {
		if summary.PlanName == "" {
			summary.PlanName = row.planName
		}
		if summary.PlanTier == "" {
			summary.PlanTier = row.planTier
		}
		if summary.BillingMode == "" {
			summary.BillingMode = row.billingMode
		}
		if summary.SuggestedUSD == 0 {
			summary.SuggestedUSD = row.suggestedUSD
		}
		if summary.ActiveStart == "" {
			summary.ActiveStart = row.activeStart
		}
		if summary.ActiveUntil == "" {
			summary.ActiveUntil = row.activeUntil
		}
		if summary.RateLimitTier == "" {
			summary.RateLimitTier = row.rateLimitTier
		}
	}
}

// normalizePlanToken lowercases a plan label and collapses every run of
// non-alphanumeric characters into a single space, so a plan name, a plan tier
// and a provider plan_type ("ChatGPT Plus", "plus", "max_5x") compare on the
// same words.
func normalizePlanToken(value string) string {
	var b strings.Builder
	pendingSpace := false
	for _, r := range strings.ToLower(strings.TrimSpace(value)) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			if pendingSpace && b.Len() > 0 {
				b.WriteByte(' ')
			}
			pendingSpace = false
			b.WriteRune(r)
		default:
			pendingSpace = true
		}
	}
	return b.String()
}

// planTokensAgree reports whether two normalized plan tokens describe the same
// plan. Machines name one plan at different specificity — "Claude Max 5x" as a
// name on one, "max_5x" as a tier on another — so one token appearing as a
// whole-word run inside the other counts as the same plan.
func planTokensAgree(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if a == b {
		return true
	}
	aWords, bWords := strings.Fields(a), strings.Fields(b)
	return containsWordRun(aWords, bWords) || containsWordRun(bWords, aWords)
}

func containsWordRun(haystack, needle []string) bool {
	if len(needle) == 0 || len(needle) > len(haystack) {
		return false
	}
	for start := 0; start+len(needle) <= len(haystack); start++ {
		matched := true
		for offset := range needle {
			if haystack[start+offset] != needle[offset] {
				matched = false
				break
			}
		}
		if matched {
			return true
		}
	}
	return false
}

const sourceActivityCacheTTL = 5 * time.Minute

type observedUsageKey struct {
	accountKey string
	provider   string
	machineID  string
}

type observedUsageAgg struct {
	tokens        int64
	events        int64
	unknownEvents int64
	lastUsedAt    string
	firstUsedAt   string
}

type observedUsageDelta struct {
	accountKey string
	provider   string
	machineID  string
	tokens     *int64
	timestamp  string
}

type recentDimDelta struct {
	model     string
	machineID string
	timestamp time.Time
}

// RecentActiveDimensions holds the distinct models and machines that recorded
// usage at or after the requested cutoff timestamp.
type RecentActiveDimensions struct {
	Models   map[string]struct{}
	Machines map[string]struct{}
}

func cloneStringSet(src map[string]struct{}) map[string]struct{} {
	if len(src) == 0 {
		return make(map[string]struct{})
	}
	dst := make(map[string]struct{}, len(src))
	for k := range src {
		dst[k] = struct{}{}
	}
	return dst
}

func cloneObservedUsageMap(src map[observedUsageKey]observedUsageAgg) map[observedUsageKey]observedUsageAgg {
	dst := make(map[observedUsageKey]observedUsageAgg, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

func newerTimestamp(a, b string) string {
	if a == "" {
		return b
	}
	if b == "" {
		return a
	}
	ta, errA := time.Parse(time.RFC3339Nano, a)
	tb, errB := time.Parse(time.RFC3339Nano, b)
	if errA == nil && errB == nil {
		if tb.After(ta) {
			return b
		}
		return a
	}
	if b > a {
		return b
	}
	return a
}

func olderTimestamp(a, b string) string {
	if a == "" {
		return b
	}
	if b == "" {
		return a
	}
	ta, errA := time.Parse(time.RFC3339Nano, a)
	tb, errB := time.Parse(time.RFC3339Nano, b)
	if errA == nil && errB == nil {
		if tb.Before(ta) {
			return b
		}
		return a
	}
	if b < a {
		return b
	}
	return a
}

func (s *Store) currentObservedGeneration() uint64 {
	s.observedMu.RLock()
	gen := s.observedGeneration
	s.observedMu.RUnlock()
	return gen
}

func (s *Store) invalidateObservedCache() {
	s.observedMu.Lock()
	s.observedCache = nil
	s.observedFromWarmup = false
	s.observedGeneration++
	s.observedMu.Unlock()
}

func (s *Store) mergeObservedCache(expectedGen uint64, deltas []observedUsageDelta) {
	if len(deltas) == 0 {
		return
	}
	s.observedMu.Lock()
	defer s.observedMu.Unlock()
	if s.observedGeneration != expectedGen {
		if s.observedCache != nil {
			s.observedCache = nil
			s.observedFromWarmup = false
			s.observedGeneration++
		}
		return
	}
	if s.observedCache == nil {
		return
	}
	if s.observedFromWarmup || time.Since(s.observedFetched) >= sourceActivityCacheTTL {
		s.observedCache = nil
		s.observedFromWarmup = false
		return
	}
	for _, d := range deltas {
		key := observedUsageKey{accountKey: d.accountKey, provider: d.provider, machineID: d.machineID}
		agg := s.observedCache[key]
		agg.events++
		if d.tokens != nil {
			agg.tokens += *d.tokens
		} else {
			agg.unknownEvents++
		}
		agg.lastUsedAt = newerTimestamp(agg.lastUsedAt, d.timestamp)
		agg.firstUsedAt = olderTimestamp(agg.firstUsedAt, d.timestamp)
		s.observedCache[key] = agg
	}
}

func (s *Store) observedUsageAccounts(ctx context.Context) (map[observedUsageKey]observedUsageAgg, error) {
	s.observedMu.RLock()
	if s.observedCache != nil && time.Since(s.observedFetched) < sourceActivityCacheTTL {
		cloned := cloneObservedUsageMap(s.observedCache)
		s.observedMu.RUnlock()
		return cloned, nil
	}
	s.observedMu.RUnlock()

	s.observedMu.Lock()
	defer s.observedMu.Unlock()
	if s.observedCache != nil && time.Since(s.observedFetched) < sourceActivityCacheTTL {
		if !IsWarmupContext(ctx) {
			s.observedFromWarmup = false
		}
		return cloneObservedUsageMap(s.observedCache), nil
	}
	gen := s.observedGeneration
	rows, err := s.readHandle().QueryContext(ctx, `SELECT
account_key, provider, machine_id,
COALESCE(SUM(total_tokens), 0),
COUNT(*),
SUM(CASE WHEN total_tokens IS NULL THEN 1 ELSE 0 END),
COALESCE(MIN(timestamp), ''),
COALESCE(MAX(timestamp), '')
FROM usage_events
WHERE account_key <> ''
GROUP BY account_key, provider, machine_id`)
	if err != nil {
		return nil, err
	}
	aggMap := make(map[observedUsageKey]observedUsageAgg)
	for rows.Next() {
		var key, provider, machineID, firstUsedAt, lastUsedAt string
		var tokens, events, unknown int64
		if err := rows.Scan(&key, &provider, &machineID, &tokens, &events, &unknown, &firstUsedAt, &lastUsedAt); err != nil {
			rows.Close()
			return nil, err
		}
		k := observedUsageKey{accountKey: key, provider: provider, machineID: machineID}
		existing := aggMap[k]
		existing.tokens += tokens
		existing.events += events
		existing.unknownEvents += unknown
		existing.lastUsedAt = newerTimestamp(existing.lastUsedAt, lastUsedAt)
		existing.firstUsedAt = olderTimestamp(existing.firstUsedAt, firstUsedAt)
		aggMap[k] = existing
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	_ = rows.Close()
	if s.observedGeneration == gen {
		s.observedCache = cloneObservedUsageMap(aggMap)
		s.observedFetched = time.Now()
		s.observedFromWarmup = IsWarmupContext(ctx)
	}
	return aggMap, nil
}

func (s *Store) currentRecentGeneration() uint64 {
	s.recentMu.RLock()
	gen := s.recentGeneration
	s.recentMu.RUnlock()
	return gen
}

func (s *Store) invalidateRecentCache() {
	s.recentMu.Lock()
	s.recentCache = nil
	s.recentFromWarmup = false
	s.recentGeneration++
	s.recentMu.Unlock()
}

func (s *Store) mergeRecentCache(expectedGen uint64, deltas []recentDimDelta) {
	if len(deltas) == 0 {
		return
	}
	s.recentMu.Lock()
	defer s.recentMu.Unlock()
	if s.recentGeneration != expectedGen {
		if s.recentCache != nil {
			s.recentCache = nil
			s.recentFromWarmup = false
			s.recentGeneration++
		}
		return
	}
	if s.recentCache == nil {
		return
	}
	if s.recentFromWarmup || time.Since(s.recentFetched) >= sourceActivityCacheTTL {
		s.recentCache = nil
		s.recentFromWarmup = false
		return
	}
	for _, d := range deltas {
		if d.timestamp.Before(s.recentSince) {
			continue
		}
		if d.model != "" {
			s.recentCache.Models[d.model] = struct{}{}
		}
		if d.machineID != "" {
			s.recentCache.Machines[d.machineID] = struct{}{}
		}
	}
}

// RecentActiveDimensions returns the models and machines that recorded at least
// one usage event at or after since.
func (s *Store) RecentActiveDimensions(ctx context.Context, since time.Time) (RecentActiveDimensions, error) {
	since = since.UTC()
	s.recentMu.RLock()
	if s.recentCache != nil && s.recentSince.Equal(since) && time.Since(s.recentFetched) < sourceActivityCacheTTL {
		out := RecentActiveDimensions{
			Models:   cloneStringSet(s.recentCache.Models),
			Machines: cloneStringSet(s.recentCache.Machines),
		}
		s.recentMu.RUnlock()
		return out, nil
	}
	s.recentMu.RUnlock()

	s.recentMu.Lock()
	defer s.recentMu.Unlock()
	if s.recentCache != nil && s.recentSince.Equal(since) && time.Since(s.recentFetched) < sourceActivityCacheTTL {
		if !IsWarmupContext(ctx) {
			s.recentFromWarmup = false
		}
		return RecentActiveDimensions{
			Models:   cloneStringSet(s.recentCache.Models),
			Machines: cloneStringSet(s.recentCache.Machines),
		}, nil
	}
	gen := s.recentGeneration
	paddedStart := since.Add(-24 * time.Hour).UTC().Format("2006-01-02T15:04:05")
	startNoZ := since.UTC().Format("2006-01-02T15:04:05")
	startEpoch := float64(since.UnixNano()) / 1e9
	rows, err := s.readHandle().QueryContext(ctx, `SELECT DISTINCT
COALESCE(NULLIF(canonical_model, ''), raw_model),
machine_id
FROM usage_events
WHERE timestamp >= ?
  AND ((substr(timestamp, -1) = 'Z' AND timestamp >= ?) OR (substr(timestamp, -1) != 'Z' AND unixepoch(timestamp, 'subsec') >= ?))`,
		paddedStart, startNoZ, startEpoch)
	if err != nil {
		return RecentActiveDimensions{}, err
	}
	res := RecentActiveDimensions{
		Models:   make(map[string]struct{}),
		Machines: make(map[string]struct{}),
	}
	for rows.Next() {
		var model, machineID string
		if err := rows.Scan(&model, &machineID); err != nil {
			rows.Close()
			return RecentActiveDimensions{}, err
		}
		if model != "" {
			res.Models[model] = struct{}{}
		}
		if machineID != "" {
			res.Machines[machineID] = struct{}{}
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return RecentActiveDimensions{}, err
	}
	_ = rows.Close()
	if s.recentGeneration == gen {
		s.recentCache = &RecentActiveDimensions{
			Models:   cloneStringSet(res.Models),
			Machines: cloneStringSet(res.Machines),
		}
		s.recentSince = since
		s.recentFetched = time.Now()
		s.recentFromWarmup = IsWarmupContext(ctx)
	}
	return res, nil
}

// ObservedAccounts returns all distinct non-empty account keys seen in
// usage_events and detected_accounts together with their machines and totals.
func (s *Store) ObservedAccounts(ctx context.Context) ([]ObservedAccount, error) {
	type accum struct {
		item     ObservedAccount
		machines map[string]struct{}
	}
	byKey := make(map[string]*accum)
	ensure := func(key, provider string) *accum {
		trimmed := strings.TrimSpace(key)
		normKey := strings.ToLower(trimmed)
		a := byKey[normKey]
		if a == nil {
			a = &accum{
				item:     ObservedAccount{AccountKey: trimmed, Provider: normalizeForensicProvider(provider)},
				machines: make(map[string]struct{}),
			}
			byKey[normKey] = a
		} else if a.item.Provider == "" && provider != "" {
			a.item.Provider = normalizeForensicProvider(provider)
		}
		return a
	}

	usageAggs, err := s.observedUsageAccounts(ctx)
	if err != nil {
		return nil, err
	}
	for k, agg := range usageAggs {
		a := ensure(k.accountKey, k.provider)
		if k.machineID != "" {
			a.machines[k.machineID] = struct{}{}
		}
		a.item.Tokens += agg.tokens
		a.item.Events += agg.events
		a.item.UnknownEvents += agg.unknownEvents
		a.item.LastUsedAt = newerTimestamp(a.item.LastUsedAt, agg.lastUsedAt)
		a.item.FirstUsedAt = olderTimestamp(a.item.FirstUsedAt, agg.firstUsedAt)
	}

	detRows, err := s.readHandle().QueryContext(ctx, `SELECT
account_key, provider, machine_id, plan_name
FROM detected_accounts
WHERE account_key <> ''
ORDER BY last_seen_at DESC`)
	if err != nil {
		return nil, err
	}
	defer detRows.Close()
	for detRows.Next() {
		var key, provider, machineID, planName string
		if err := detRows.Scan(&key, &provider, &machineID, &planName); err != nil {
			return nil, err
		}
		a := ensure(key, provider)
		if machineID != "" {
			a.machines[machineID] = struct{}{}
		}
		if a.item.PlanName == "" && planName != "" {
			a.item.PlanName = planName
		}
	}
	if err := detRows.Err(); err != nil {
		return nil, err
	}

	out := make([]ObservedAccount, 0, len(byKey))
	for _, a := range byKey {
		a.item.Machines = sortedStringSet(a.machines)
		out = append(out, a.item)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Tokens != out[j].Tokens {
			return out[i].Tokens > out[j].Tokens
		}
		if out[i].Events != out[j].Events {
			return out[i].Events > out[j].Events
		}
		return out[i].AccountKey < out[j].AccountKey
	})
	return out, nil
}

func accountAliasLookup(aliases []DisplayAlias) map[string]string {
	out := make(map[string]string)
	for _, item := range aliases {
		if item.Kind == AliasKindAccount && strings.TrimSpace(item.Alias) != "" {
			out[strings.ToLower(strings.TrimSpace(item.Identity))] = strings.TrimSpace(item.Alias)
		}
	}
	return out
}

func resolveAccountDisplayLabel(normProvider, accountKey string, acctAliases map[string]string) string {
	trimmed := strings.TrimSpace(accountKey)
	if trimmed != "" && len(acctAliases) > 0 {
		if alias, ok := acctAliases[strings.ToLower(trimmed)]; ok && alias != "" {
			return alias
		}
	}
	return accountDisplayLabel(normProvider, trimmed)
}

func subscriptionDaysRemaining(endDate, todayDate string) (int, bool) {
	if endDate == "" || todayDate == "" || endDate < todayDate {
		return 0, false
	}
	tEnd, err1 := time.Parse("2006-01-02", endDate)
	tToday, err2 := time.Parse("2006-01-02", todayDate)
	if err1 != nil || err2 != nil {
		return 0, false
	}
	days := int(math.Round(tEnd.Sub(tToday).Hours() / 24.0))
	if days < 0 {
		return 0, false
	}
	return days, true
}

// matchSubscription selects the most specific subscription active on eventDate
// (YYYY-MM-DD) for the given event dimensions. Returns -1 if none matches.
func matchSubscription(subs []Subscription, eventDate, provider, tool, machineID, accountKey string) int {
	return matchSubscriptionWithAliases(subs, eventDate, provider, tool, machineID, accountKey, nil)
}

// subscriptionScopeScore scores how specifically a subscription's scope
// (provider, account label, tool, machine) matches the given event dimensions,
// ignoring dates. ok is false when the subscription cannot match the event at
// all. Account-labeled subscriptions score as fallbacks when the event carries
// no account key. prov must already be normalized; tl/mach/acct/acctAlias are
// compared case-insensitively.
func subscriptionScopeScore(sub Subscription, prov, tl, mach, acct, acctAlias string) (score int, isAccountFallback, ok bool) {
	if normalizeForensicProvider(sub.Provider) != prov {
		return 0, false, false
	}
	score = 1
	if sub.AccountLabel != "" {
		if acct != "" {
			matchedExact := strings.EqualFold(sub.AccountLabel, acct)
			matchedAlias := acctAlias != "" && strings.EqualFold(sub.AccountLabel, acctAlias)
			if !matchedExact && !matchedAlias {
				return 0, false, false
			}
			score += 8
		} else {
			isAccountFallback = true
			score++
		}
	}
	if sub.Tool != "" {
		if tl == "" || !strings.EqualFold(sub.Tool, tl) {
			return 0, false, false
		}
		score += 4
	}
	if sub.MachineID != "" {
		if mach == "" || !strings.EqualFold(sub.MachineID, mach) {
			return 0, false, false
		}
		score += 2
	}
	return score, isAccountFallback, true
}

// matchSubscriptionWithAliases matches subscriptions where account_label may
// reference either the exact opaque account_key or its configured display alias
// (case-insensitive).
func matchSubscriptionWithAliases(subs []Subscription, eventDate, provider, tool, machineID, accountKey string, acctAliases map[string]string) int {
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
	acctAlias := ""
	if acct != "" && len(acctAliases) > 0 {
		acctAlias = strings.TrimSpace(acctAliases[acct])
	}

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
		if eventDate < sub.StartDate {
			continue
		}
		if sub.EndDate != "" && eventDate > sub.EndDate {
			continue
		}
		score, isAccountFallback, ok := subscriptionScopeScore(sub, prov, tl, mach, acct, acctAlias)
		if !ok {
			continue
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

// currentBillingCycleBounds returns [cycleStart, nextCycleStart) anchored at
// billingDay (1..31) in today's location.
func currentBillingCycleBounds(billingDay int, today time.Time) (time.Time, time.Time) {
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
	nextCycleStart := clampDay(nextMonth.Year(), nextMonth.Month(), billingDay)
	return cycleStart, nextCycleStart
}

// currentBillingCycleDates returns the [start, end] YYYY-MM-DD dates of the
// billing cycle containing today, anchored at billingDay (1..31).
func currentBillingCycleDates(billingDay int, today time.Time) (string, string) {
	cycleStart, nextCycleStart := currentBillingCycleBounds(billingDay, today)
	return cycleStart.Format("2006-01-02"), nextCycleStart.AddDate(0, 0, -1).Format("2006-01-02")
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
	switch view.ViewMode {
	case "patterns", "efficiency", "value", "reports":
	default:
		view.ViewMode = "live" // legacy name for the Patterns tab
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

func (s *Store) invalidateAISettingsCache() {
	s.aiSettingsMu.Lock()
	s.aiSettingsCache = InsightsAISettings{}
	s.aiSettingsCached = false
	s.aiSettingsMu.Unlock()
}

func (s *Store) GetInsightsAISettings(ctx context.Context) (InsightsAISettings, error) {
	s.aiSettingsMu.Lock()
	defer s.aiSettingsMu.Unlock()
	if s.aiSettingsCached {
		return s.aiSettingsCache, nil
	}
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
	if err := rows.Err(); err != nil {
		return InsightsAISettings{}, err
	}
	s.aiSettingsCache = cfg
	s.aiSettingsCached = true
	return cfg, nil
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
	s.invalidateAISettingsCache()
	return s.GetInsightsAISettings(ctx)
}

func (s *Store) ResetInsightsAISettings(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM app_settings WHERE key IN (?, ?, ?, ?)`,
		appSettingAIBaseURL, appSettingAIModel, appSettingAIMode, appSettingAIAPIKey)
	if err == nil {
		s.invalidateAISettingsCache()
	}
	return err
}
