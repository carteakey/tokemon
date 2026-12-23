package database

import (
	"context"
	"database/sql"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	utilBurstGapThreshold = 5 * time.Minute
	utilMaxSingleDurMS    = int64(8 * time.Hour / time.Millisecond)
	utilMaxWeeks          = 52
)

// LiveQuotaWindow summarizes the latest known rolling 5-hour or 7-day quota
// state for a single subscription or untracked account.
type LiveQuotaWindow struct {
	WindowMinutes       int     `json:"window_minutes"`
	ObservedAt          string  `json:"observed_at,omitempty"`
	ResetsAt            int64   `json:"resets_at,omitempty"`
	ResetPassed         bool    `json:"reset_passed,omitempty"`
	UsedPct             float64 `json:"used_pct"`
	AvailablePct        float64 `json:"available_pct"`
	HasPct              bool    `json:"has_pct"`
	UsedTokens          int64   `json:"used_tokens,omitempty"`
	UsedAPIUSD          float64 `json:"used_api_usd,omitempty"`
	HasUsedAPIUSD       bool    `json:"has_used_api_usd,omitempty"`
	ImpliedCapUSD       float64 `json:"implied_cap_usd,omitempty"`
	ImpliedAvailableUSD float64 `json:"implied_available_usd,omitempty"`
	HasCapUSD           bool    `json:"has_cap_usd,omitempty"`
	BudgetTokens        int64   `json:"budget_tokens,omitempty"`
	AvailableTokens     int64   `json:"available_tokens,omitempty"`
	Basis               string  `json:"basis"` // "reported", "hit_calibrated", "configured", "unknown"
	ElapsedPct          float64 `json:"elapsed_pct,omitempty"`
	ProjectedEndPct     float64 `json:"projected_end_pct,omitempty"`
	ProjectedHitUnix    int64   `json:"projected_hit_unix,omitempty"`
	PaceDeltaPct        float64 `json:"pace_delta_pct,omitempty"`
	HasPace             bool    `json:"has_pace,omitempty"`
}

// LimitGroupWindows is one provider-reported quota pool (for example
// Antigravity's "Gemini", "Claude and GPT" and "External agents" groups) with
// its own 5-hour and weekly percentages. It is only populated when an account
// reports more than one pool; Live5h/Live7d then show the most-used pool.
type LimitGroupWindows struct {
	LimitID string           `json:"limit_id"`
	Label   string           `json:"label"`
	W5h     *LiveQuotaWindow `json:"live_5h,omitempty"`
	W7d     *LiveQuotaWindow `json:"live_7d,omitempty"`
}

// HourlyUsagePoint captures one local hour in the trailing 24-hour usage series.
type HourlyUsagePoint struct {
	StartUnix int64   `json:"start_unix"`
	HourLabel string  `json:"hour_label"` // e.g. "14:00"
	Tokens    int64   `json:"tokens"`
	APIUSD    float64 `json:"api_usd,omitempty"`
	HasCost   bool    `json:"has_cost,omitempty"`
	Events    int64   `json:"events"`
	Tasks     int64   `json:"tasks"`
}

// SubscriptionWeekRow summarizes one local ISO week (Monday–Sunday) of quota
// utilization, atomic task output, and unit economics for a subscription/account.
type SubscriptionWeekRow struct {
	WeekStart            string  `json:"week_start"` // YYYY-MM-DD (Monday in loc)
	WeekEnd              string  `json:"week_end"`   // YYYY-MM-DD (Sunday in loc)
	WeekLabel            string  `json:"week_label"` // e.g. "Dec 2 – Dec 8"
	IsCurrentWeek        bool    `json:"is_current_week,omitempty"`
	Tokens               int64   `json:"tokens"`
	APIUSD               float64 `json:"api_usd,omitempty"`
	HasCost              bool    `json:"has_cost,omitempty"`
	ProratedPlanUSD      float64 `json:"prorated_plan_usd,omitempty"`
	ValueMultiplier      float64 `json:"value_multiplier,omitempty"`
	HasMultiplier        bool    `json:"has_multiplier,omitempty"`
	QuotaBasis           string  `json:"quota_basis"` // "reported", "hit_calibrated", "configured", "unknown"
	HasWeeklyPct         bool    `json:"has_weekly_pct,omitempty"`
	WeeklyUsedPct        float64 `json:"weekly_used_pct,omitempty"`
	WeeklyAvailablePct   float64 `json:"weekly_available_pct,omitempty"`
	ImpliedWeeklyCapUSD  float64 `json:"implied_weekly_cap_usd,omitempty"`
	ImpliedAvailableUSD  float64 `json:"implied_available_usd,omitempty"`
	HasCapUSD            bool    `json:"has_cap_usd,omitempty"`
	Active5hWindows      int     `json:"active_5h_windows,omitempty"`
	Hits5h               int     `json:"hits_5h,omitempty"`
	HitsWeekly           int     `json:"hits_weekly,omitempty"`
	Sessions             int64   `json:"sessions"`
	Tasks                int64   `json:"tasks"`
	TaskBasis            string  `json:"task_basis"`               // "reported", "burst_est", "session"
	LightTasks           int64   `json:"light_tasks,omitempty"`    // 1–3 agent steps
	StandardTasks        int64   `json:"standard_tasks,omitempty"` // 4–15 agent steps
	HeavyTasks           int64   `json:"heavy_tasks,omitempty"`    // 16+ agent steps
	AgentSteps           int64   `json:"agent_steps"`
	ToolCalls            int64   `json:"tool_calls,omitempty"`
	ActiveAgentMinutes   float64 `json:"active_agent_minutes,omitempty"`
	CostPerTask          float64 `json:"cost_per_task,omitempty"`
	HasCostPerTask       bool    `json:"has_cost_per_task,omitempty"`
	CostPerHeavyTask     float64 `json:"cost_per_heavy_task,omitempty"`
	HasCostPerHeavyTask  bool    `json:"has_cost_per_heavy_task,omitempty"`
	CostPerSession       float64 `json:"cost_per_session,omitempty"`
	HasCostPerSession    bool    `json:"has_cost_per_session,omitempty"`
	TasksPerSession      float64 `json:"tasks_per_session,omitempty"`
	StepsPerTask         float64 `json:"steps_per_task,omitempty"`
	TasksPerFull5h       float64 `json:"tasks_per_full_5h,omitempty"`
	HasTasksPerFull5h    bool    `json:"has_tasks_per_full_5h,omitempty"`
	TasksPerWeeklyCap    float64 `json:"tasks_per_weekly_cap,omitempty"`
	HasTasksPerWeeklyCap bool    `json:"has_tasks_per_weekly_cap,omitempty"`
	CostPerAgentHour     float64 `json:"cost_per_agent_hour,omitempty"`
	HasCostPerAgentHour  bool    `json:"has_cost_per_agent_hour,omitempty"`
}

// SubscriptionUtilSummary rolls up multi-week quota utilization, headroom, and
// task economics across the active query window.
type SubscriptionUtilSummary struct {
	WeeksActive           int     `json:"weeks_active"`
	WeeksWithQuota        int     `json:"weeks_with_quota,omitempty"`
	AvgWeeklyUsedPct      float64 `json:"avg_weekly_used_pct,omitempty"`
	AvgWeeklyAvailablePct float64 `json:"avg_weekly_available_pct,omitempty"`
	HasAvgWeeklyPct       bool    `json:"has_avg_weekly_pct,omitempty"`
	TotalUnusedCapUSD     float64 `json:"total_unused_cap_usd,omitempty"`
	HasTotalUnusedCap     bool    `json:"has_total_unused_cap,omitempty"`
	TotalTokens           int64   `json:"total_tokens"`
	TotalAPIUSD           float64 `json:"total_api_usd,omitempty"`
	HasCost               bool    `json:"has_cost,omitempty"`
	TotalProratedPlanUSD  float64 `json:"total_prorated_plan_usd,omitempty"`
	ValueMultiplier       float64 `json:"value_multiplier,omitempty"`
	HasMultiplier         bool    `json:"has_multiplier,omitempty"`
	TotalSessions         int64   `json:"total_sessions"`
	TotalTasks            int64   `json:"total_tasks"`
	TaskBasis             string  `json:"task_basis"`
	LightTasks            int64   `json:"light_tasks,omitempty"`
	StandardTasks         int64   `json:"standard_tasks,omitempty"`
	HeavyTasks            int64   `json:"heavy_tasks,omitempty"`
	TotalAgentSteps       int64   `json:"total_agent_steps"`
	TotalToolCalls        int64   `json:"total_tool_calls,omitempty"`
	ActiveAgentHours      float64 `json:"active_agent_hours,omitempty"`
	CostPerTask           float64 `json:"cost_per_task,omitempty"`
	HasCostPerTask        bool    `json:"has_cost_per_task,omitempty"`
	CostPerHeavyTask      float64 `json:"cost_per_heavy_task,omitempty"`
	HasCostPerHeavyTask   bool    `json:"has_cost_per_heavy_task,omitempty"`
	CostPerSession        float64 `json:"cost_per_session,omitempty"`
	HasCostPerSession     bool    `json:"has_cost_per_session,omitempty"`
	TasksPerSession       float64 `json:"tasks_per_session,omitempty"`
	StepsPerTask          float64 `json:"steps_per_task,omitempty"`
	TasksPerFull5h        float64 `json:"tasks_per_full_5h,omitempty"`
	HasTasksPerFull5h     bool    `json:"has_tasks_per_full_5h,omitempty"`
	TasksPerWeeklyCap     float64 `json:"tasks_per_weekly_cap,omitempty"`
	HasTasksPerWeeklyCap  bool    `json:"has_tasks_per_weekly_cap,omitempty"`
	CostPerAgentHour      float64 `json:"cost_per_agent_hour,omitempty"`
	HasCostPerAgentHour   bool    `json:"has_cost_per_agent_hour,omitempty"`
	TotalHits5h           int     `json:"total_hits_5h,omitempty"`
	TotalHitsWeekly       int     `json:"total_hits_weekly,omitempty"`
}

// SubscriptionUtilization holds live rolling quota windows, 24h hourly series,
// and weekly task/value forensics for one configured subscription or untracked account.
type SubscriptionUtilization struct {
	Key                 string                  `json:"key"` // "sub:<id>" or "acct:<account_key>"
	SubscriptionID      string                  `json:"subscription_id,omitempty"`
	Label               string                  `json:"label"`
	Provider            string                  `json:"provider"`
	AccountKey          string                  `json:"account_key,omitempty"`
	AccountDisplayLabel string                  `json:"account_display_label,omitempty"`
	PlanName            string                  `json:"plan_name,omitempty"`
	BillingMode         string                  `json:"billing_mode,omitempty"`
	MonthlyUSD          float64                 `json:"monthly_usd,omitempty"`
	FiveHourBudgetUSD   float64                 `json:"five_hour_budget_usd,omitempty"`
	WeeklyBudgetUSD     float64                 `json:"weekly_budget_usd,omitempty"`
	WeeklyBudgetTokens  int64                   `json:"weekly_budget_tokens,omitempty"`
	WeeklyWindow        string                  `json:"weekly_window,omitempty"`
	MonthlyBudgetUSD    float64                 `json:"monthly_budget_usd,omitempty"`
	Tracked             bool                    `json:"tracked"`
	ActiveNow           bool                    `json:"active_now"`
	QuotaBasis          string                  `json:"quota_basis"` // primary basis across live/weeks
	Harnesses           []string                `json:"harnesses,omitempty"`
	Live5h              *LiveQuotaWindow        `json:"live_5h,omitempty"`
	Live7d              *LiveQuotaWindow        `json:"live_7d,omitempty"`
	LiveMonth           *LiveQuotaWindow        `json:"live_month,omitempty"`
	LimitGroups         []LimitGroupWindows     `json:"limit_groups,omitempty"`
	Hourly24h           []HourlyUsagePoint      `json:"hourly_24h,omitempty"`
	Weeks               []SubscriptionWeekRow   `json:"weeks,omitempty"`
	Summary             SubscriptionUtilSummary `json:"summary"`
	Completion          *CompletionTrends       `json:"completion,omitempty"`
	TokenQuota          *TokenQuotaEfficiency   `json:"token_quota,omitempty"`
}

type utilUsageEvent struct {
	ts               time.Time
	provider         string
	normProvider     string
	tool             string
	machineID        string
	accountKey       string
	sessionID        string
	tokens           int64
	inputTokens      int64
	outputTokens     int64
	cacheReadTokens  int64
	cacheWriteTokens int64
	reasoningTokens  int64
	cost             float64
	hasCost          bool
	userTurns        int64
	toolCalls        int64
	durationMS       int64
}

type utilBucket struct {
	key                 string
	sub                 *Subscription
	provider            string
	accountKey          string
	accountDisplayLabel string
	planName            string
	tracked             bool
	activeNow           bool
	harnesses           map[string]struct{}
	events              []utilUsageEvent
	windowSamples       []rateLimitRow
	latestSamples       []rateLimitRow
	seenAccounts        map[string]struct{}
}

func (s *Store) computeSubscriptionUtilization(
	ctx context.Context,
	query AnalyticsQuery,
	start, end, nowLocal time.Time,
	loc *time.Location,
	events []utilUsageEvent,
	subs []Subscription,
	detectedList []DetectedAccountSummary,
	acctAliases map[string]string,
	_ *RateLimitForensics,
) []SubscriptionUtilization {
	if loc == nil {
		loc = time.UTC
	}
	if nowLocal.IsZero() {
		nowLocal = time.Now().In(loc)
	} else {
		nowLocal = nowLocal.In(loc)
	}
	todayDate := nowLocal.Format("2006-01-02")

	winSamples, preStartLatest := s.queryUtilizationRateLimits(ctx, query, start, end)
	buckets := buildUtilizationBuckets(query, start, end, todayDate, loc, events, subs, detectedList, acctAliases, winSamples, preStartLatest)
	if len(buckets) == 0 {
		return nil
	}

	out := make([]SubscriptionUtilization, 0, len(buckets))
	for _, b := range buckets {
		sort.Slice(b.events, func(i, j int) bool { return b.events[i].ts.Before(b.events[j].ts) })
		sort.Slice(b.windowSamples, func(i, j int) bool { return b.windowSamples[i].observedAt.Before(b.windowSamples[j].observedAt) })

		cal := s.calibrateUtilizationBucket(ctx, b, query, start, loc)
		live5h, live7d, liveMonth, limitGroups := s.buildLiveQuotaWindows(ctx, b, query, start, nowLocal, loc, cal)
		hourly24h := buildHourly24h(b.events, nowLocal, loc)
		weeks, summary := computeSubscriptionWeeks(b, nowLocal, loc, cal)
		completion, tokenQuota := s.computeCompletionAndTokenQuota(ctx, b, query, start, nowLocal, loc, cal, weeks, summary)

		quotaBasis := resolvePrimaryQuotaBasis(live5h, live7d, liveMonth, weeks)
		label := b.accountDisplayLabel
		billingMode := ""
		monthlyUSD := 0.0
		fiveHourBudgetUSD := 0.0
		weeklyBudgetUSD := 0.0
		weeklyBudgetTokens := int64(0)
		weeklyWindow := ""
		monthlyBudgetUSD := 0.0
		subID := ""
		if b.sub != nil {
			subID = b.sub.ID
			label = b.sub.Label
			billingMode = b.sub.BillingMode
			monthlyUSD = b.sub.MonthlyUSD
			fiveHourBudgetUSD = b.sub.FiveHourBudgetUSD
			weeklyBudgetUSD = b.sub.WeeklyBudgetUSD
			weeklyBudgetTokens = b.sub.WeeklyBudgetTokens
			weeklyWindow = b.sub.WeeklyWindow
			monthlyBudgetUSD = b.sub.MonthlyBudgetUSD
		}
		if label == "" {
			label = resolveAccountDisplayLabel(b.provider, b.accountKey, acctAliases)
		}

		out = append(out, SubscriptionUtilization{
			Key:                 b.key,
			SubscriptionID:      subID,
			Label:               label,
			Provider:            b.provider,
			AccountKey:          b.accountKey,
			AccountDisplayLabel: b.accountDisplayLabel,
			PlanName:            b.planName,
			BillingMode:         billingMode,
			MonthlyUSD:          monthlyUSD,
			FiveHourBudgetUSD:   fiveHourBudgetUSD,
			WeeklyBudgetUSD:     weeklyBudgetUSD,
			WeeklyBudgetTokens:  weeklyBudgetTokens,
			WeeklyWindow:        weeklyWindow,
			MonthlyBudgetUSD:    monthlyBudgetUSD,
			Tracked:             b.tracked,
			ActiveNow:           b.activeNow,
			QuotaBasis:          quotaBasis,
			Harnesses:           sortedStringSet(b.harnesses),
			Live5h:              live5h,
			Live7d:              live7d,
			LiveMonth:           liveMonth,
			LimitGroups:         limitGroups,
			Hourly24h:           hourly24h,
			Weeks:               weeks,
			Summary:             summary,
			Completion:          completion,
			TokenQuota:          tokenQuota,
		})
	}

	sort.Slice(out, func(i, j int) bool {
		ri, rj := utilSortRank(out[i]), utilSortRank(out[j])
		if ri != rj {
			return ri < rj
		}
		if out[i].Summary.TotalAPIUSD != out[j].Summary.TotalAPIUSD {
			return out[i].Summary.TotalAPIUSD > out[j].Summary.TotalAPIUSD
		}
		if out[i].Summary.TotalTokens != out[j].Summary.TotalTokens {
			return out[i].Summary.TotalTokens > out[j].Summary.TotalTokens
		}
		if out[i].Label != out[j].Label {
			return out[i].Label < out[j].Label
		}
		return out[i].Key < out[j].Key
	})

	return out
}

func utilSortRank(u SubscriptionUtilization) int {
	if u.Tracked && u.ActiveNow {
		return 0
	}
	if !u.Tracked {
		return 1
	}
	return 2
}

func (s *Store) queryUtilizationRateLimits(ctx context.Context, query AnalyticsQuery, start, end time.Time) ([]rateLimitRow, []rateLimitRow) {
	baseWhere := []string{"1=1"}
	var baseArgs []any
	if !end.IsZero() {
		baseWhere = append(baseWhere, "observed_at < ?")
		baseArgs = append(baseArgs, end.UTC().Format(time.RFC3339Nano))
	}
	if m := strings.TrimSpace(query.Machine); m != "" {
		baseWhere = append(baseWhere, "machine_id = ?")
		baseArgs = append(baseArgs, m)
	}
	if p := normalizeForensicProvider(query.Provider); p != "" {
		baseWhere = append(baseWhere, "provider = ?")
		baseArgs = append(baseArgs, p)
	}
	if tl := strings.ToLower(strings.TrimSpace(query.Tool)); tl != "" {
		baseWhere = append(baseWhere, "tool = ?")
		baseArgs = append(baseArgs, tl)
	}

	winWhere := append([]string(nil), baseWhere...)
	winArgs := append([]any(nil), baseArgs...)
	if !start.IsZero() {
		winWhere = append(winWhere, "observed_at >= ?")
		winArgs = append(winArgs, start.UTC().Format(time.RFC3339Nano))
	}

	windowSamples := s.scanRateLimitRows(ctx, `SELECT
observed_at, machine_id, provider, account_key, tool, model, limit_id, plan_type,
primary_window_minutes, primary_used_percent, primary_resets_at,
secondary_window_minutes, secondary_used_percent, secondary_resets_at,
is_hit, hit_window, source
FROM rate_limit_samples
WHERE `+strings.Join(winWhere, " AND ")+`
ORDER BY provider ASC, limit_id ASC, observed_at ASC`, winArgs...)

	var preStartLatest []rateLimitRow
	if !start.IsZero() {
		preWhere := append(append([]string(nil), baseWhere...), "observed_at < ?")
		preArgs := append(append([]any(nil), baseArgs...), start.UTC().Format(time.RFC3339Nano))
		preStartLatest = s.scanRateLimitRows(ctx, `SELECT
observed_at, machine_id, provider, account_key, tool, model, limit_id, plan_type,
primary_window_minutes, primary_used_percent, primary_resets_at,
secondary_window_minutes, secondary_used_percent, secondary_resets_at,
is_hit, hit_window, source
FROM (
  SELECT *, ROW_NUMBER() OVER (PARTITION BY provider, account_key, limit_id, source ORDER BY observed_at DESC) AS rn
  FROM rate_limit_samples
  WHERE `+strings.Join(preWhere, " AND ")+`
) WHERE rn = 1`, preArgs...)
	}
	return windowSamples, preStartLatest
}

func (s *Store) scanRateLimitRows(ctx context.Context, sqlQuery string, args ...any) []rateLimitRow {
	rows, err := s.readHandle().QueryContext(ctx, sqlQuery, args...)
	if err != nil {
		return nil
	}
	defer rows.Close()

	var out []rateLimitRow
	for rows.Next() {
		var r rateLimitRow
		var obsRaw string
		var hitInt int
		if err := rows.Scan(
			&obsRaw, &r.machineID, &r.provider, &r.accountKey, &r.tool, &r.model, &r.limitID, &r.planType,
			&r.pWin, &r.pPct, &r.pResets,
			&r.sWin, &r.sPct, &r.sResets,
			&hitInt, &r.hitWindow, &r.source,
		); err != nil {
			return out
		}
		ts, err := timeParse(obsRaw)
		if err != nil {
			continue
		}
		r.observedAt = ts.UTC()
		r.provider = normalizeForensicProvider(r.provider)
		r.accountKey = strings.TrimSpace(r.accountKey)
		r.tool = strings.ToLower(strings.TrimSpace(r.tool))
		r.isHit = hitInt != 0
		out = append(out, r)
	}
	return out
}

func utilAccountKey(normProv, rawAccountKey string) (acctKeyField, mapKey string) {
	trimmed := strings.TrimSpace(rawAccountKey)
	if trimmed == "" {
		return "", normProv
	}
	acctLower := strings.ToLower(trimmed)
	acctKeyField = strings.TrimPrefix(acctLower, "acct:")
	return acctKeyField, normProv + "\x1f" + acctKeyField
}

func buildUtilizationBuckets(
	query AnalyticsQuery,
	start, end time.Time,
	todayDate string,
	loc *time.Location,
	events []utilUsageEvent,
	subs []Subscription,
	detectedList []DetectedAccountSummary,
	acctAliases map[string]string,
	winSamples []rateLimitRow,
	preStartLatest []rateLimitRow,
) []*utilBucket {
	detByProvKey := make(map[string]DetectedAccountSummary, len(detectedList))
	detByProv := make(map[string][]DetectedAccountSummary)
	for _, det := range detectedList {
		normProv := normalizeForensicProvider(det.Provider)
		_, mk := utilAccountKey(normProv, det.AccountKey)
		detByProvKey[mk] = det
		detByProv[normProv] = append(detByProv[normProv], det)
	}

	winStartDate := ""
	winEndDate := ""
	if !start.IsZero() && !end.IsZero() && end.After(start) {
		winStartDate = start.In(loc).Format("2006-01-02")
		winEndDate = end.Add(-time.Nanosecond).In(loc).Format("2006-01-02")
	}

	subBuckets := make([]*utilBucket, len(subs))
	for i := range subs {
		sub := subs[i]
		normProv := normalizeForensicProvider(sub.Provider)
		if normProv == "" {
			normProv = strings.ToLower(strings.TrimSpace(sub.Provider))
		}
		activeNow := sub.StartDate <= todayDate && (sub.EndDate == "" || todayDate <= sub.EndDate)
		acctDisp := ""
		if sub.AccountLabel != "" {
			acctDisp = resolveAccountDisplayLabel(normProv, sub.AccountLabel, acctAliases)
		}
		b := &utilBucket{
			key:                 "sub:" + sub.ID,
			sub:                 &sub,
			provider:            normProv,
			accountKey:          sub.AccountLabel,
			accountDisplayLabel: acctDisp,
			tracked:             true,
			activeNow:           activeNow,
			harnesses:           make(map[string]struct{}),
			seenAccounts:        make(map[string]struct{}),
		}
		if sub.Tool != "" {
			b.harnesses[strings.ToLower(strings.TrimSpace(sub.Tool))] = struct{}{}
		}
		subBuckets[i] = b
	}

	untracked := make(map[string]*utilBucket)
	ensureUntracked := func(normProv, rawAccountKey string) *utilBucket {
		if normProv == "" {
			normProv = "unknown"
		}
		acctField, mk := utilAccountKey(normProv, rawAccountKey)
		if b, ok := untracked[mk]; ok {
			return b
		}
		keySuffix := acctField
		if keySuffix == "" {
			keySuffix = normProv
		}
		display := resolveAccountDisplayLabel(normProv, rawAccountKey, acctAliases)
		b := &utilBucket{
			key:                 "acct:" + keySuffix,
			provider:            normProv,
			accountKey:          acctField,
			accountDisplayLabel: display,
			tracked:             false,
			activeNow:           false,
			harnesses:           make(map[string]struct{}),
			seenAccounts:        make(map[string]struct{}),
		}
		if det, ok := detByProvKey[mk]; ok && det.PlanName != "" {
			b.planName = det.PlanName
		} else if acctField == "" && len(detByProv[normProv]) == 1 && detByProv[normProv][0].PlanName != "" {
			b.planName = detByProv[normProv][0].PlanName
		}
		untracked[mk] = b
		return b
	}

	for _, ev := range events {
		localDate := ev.ts.In(loc).Format("2006-01-02")
		sIdx := matchSubscriptionWithAliases(subs, localDate, ev.provider, ev.tool, ev.machineID, ev.accountKey, acctAliases)
		var b *utilBucket
		if sIdx >= 0 {
			b = subBuckets[sIdx]
		} else {
			b = ensureUntracked(ev.normProvider, ev.accountKey)
		}
		b.events = append(b.events, ev)
		if ev.tool != "" {
			b.harnesses[ev.tool] = struct{}{}
		}
		if ev.accountKey != "" {
			b.seenAccounts[ev.accountKey] = struct{}{}
		}
	}

	assignSample := func(r rateLimitRow, inWindow bool) {
		obsDate := r.observedAt.In(loc).Format("2006-01-02")
		sIdx := matchSampleSubscription(subs, obsDate, r, acctAliases)
		var b *utilBucket
		if sIdx >= 0 {
			b = subBuckets[sIdx]
		} else {
			b = ensureUntracked(r.provider, r.accountKey)
		}
		if inWindow {
			b.windowSamples = append(b.windowSamples, r)
		}
		b.latestSamples = append(b.latestSamples, r)
		if r.tool != "" {
			b.harnesses[r.tool] = struct{}{}
		}
		if r.accountKey != "" {
			b.seenAccounts[r.accountKey] = struct{}{}
		}
		if b.planName == "" && r.planType != "" {
			b.planName = r.planType
		}
	}

	for _, r := range winSamples {
		assignSample(r, true)
	}
	for _, r := range preStartLatest {
		assignSample(r, false)
	}

	queryProv := normalizeForensicProvider(query.Provider)
	queryTool := strings.ToLower(strings.TrimSpace(query.Tool))
	queryMach := strings.TrimSpace(query.Machine)

	var out []*utilBucket
	for _, b := range subBuckets {
		sub := b.sub
		hasActivity := len(b.events) > 0 || len(b.windowSamples) > 0
		if !hasActivity {
			if queryProv != "" && queryProv != b.provider {
				continue
			}
			if queryTool != "" && sub.Tool != "" && !strings.EqualFold(sub.Tool, queryTool) {
				continue
			}
			if queryMach != "" && sub.MachineID != "" && !strings.EqualFold(sub.MachineID, queryMach) {
				continue
			}
			if !b.activeNow {
				overlap := subscriptionOverlapDays(*sub, winStartDate, winEndDate, todayDate)
				if overlap <= 0 {
					continue
				}
			}
		}
		// Resolve display label & plan name for tracked subscriptions if possible.
		if b.accountKey == "" && len(b.seenAccounts) == 1 {
			for k := range b.seenAccounts {
				b.accountKey = k
				b.accountDisplayLabel = resolveAccountDisplayLabel(b.provider, k, acctAliases)
			}
		}
		if b.planName == "" {
			if b.accountKey != "" {
				_, mk := utilAccountKey(b.provider, b.accountKey)
				if det, ok := detByProvKey[mk]; ok && det.PlanName != "" {
					b.planName = det.PlanName
				}
			} else if len(detByProv[b.provider]) == 1 && detByProv[b.provider][0].PlanName != "" {
				b.planName = detByProv[b.provider][0].PlanName
			}
		}
		out = append(out, b)
	}
	for _, b := range untracked {
		if len(b.events) == 0 && len(b.windowSamples) == 0 && len(b.latestSamples) == 0 {
			continue
		}
		out = append(out, b)
	}
	return out
}

// matchSampleSubscription maps a rate_limit_samples row to a subscription using
// the same specificity rules as usage events, while ensuring an empty-account
// sample is never arbitrarily assigned when multiple account-specific
// subscriptions compete via fallback.
func matchSampleSubscription(subs []Subscription, obsDate string, r rateLimitRow, acctAliases map[string]string) int {
	if r.accountKey != "" {
		return matchSubscriptionWithAliases(subs, obsDate, r.provider, r.tool, r.machineID, r.accountKey, acctAliases)
	}
	idx := matchSubscriptionWithAliases(subs, obsDate, r.provider, r.tool, r.machineID, "", acctAliases)
	if idx < 0 || subs[idx].AccountLabel == "" {
		return idx
	}
	// An account-specific subscription matched only via empty-account fallback.
	// Allow it only when no other account-specific subscription on the same
	// provider is active on obsDate.
	normProv := normalizeForensicProvider(r.provider)
	activeAcctSubs := 0
	for _, sub := range subs {
		if normalizeForensicProvider(sub.Provider) != normProv {
			continue
		}
		if obsDate < sub.StartDate || (sub.EndDate != "" && obsDate > sub.EndDate) {
			continue
		}
		if sub.AccountLabel != "" {
			activeAcctSubs++
		}
	}
	if activeAcctSubs > 1 {
		return -1
	}
	return idx
}

type weekQuotaStats struct {
	reportedClusters map[string][]weeklyClusterSummary
	active5hWindows  int
	hits5h           int
	hitsWeekly       int
}

type weeklyClusterSummary struct {
	wMin float64
	wMax float64
}

type bucketCalibration struct {
	median5hCap    float64
	median7dCap    float64
	weeklyStats    map[string]*weekQuotaStats
	latestHit5h    *rateLimitRow
	latestHit7d    *rateLimitRow
	hasLatestHit5h bool
	hasLatestHit7d bool
}

func (s *Store) calibrateUtilizationBucket(
	ctx context.Context,
	b *utilBucket,
	query AnalyticsQuery,
	start time.Time,
	loc *time.Location,
) bucketCalibration {
	cal := bucketCalibration{
		weeklyStats: make(map[string]*weekQuotaStats),
	}
	if len(b.windowSamples) == 0 && len(b.latestSamples) == 0 {
		return cal
	}

	ensureWeekStats := func(weekStart string) *weekQuotaStats {
		ws := cal.weeklyStats[weekStart]
		if ws == nil {
			ws = &weekQuotaStats{
				reportedClusters: make(map[string][]weeklyClusterSummary),
			}
			cal.weeklyStats[weekStart] = ws
		}
		return ws
	}

	querySpan := func(sampleAcct string, from, to time.Time) (int64, float64, bool) {
		if (!start.IsZero() && from.Before(start)) || strings.TrimSpace(query.Model) != "" {
			acct := sampleAcct
			if acct == "" {
				acct = b.accountKey
			}
			res := s.queryUsageSpanSQL(ctx, b.provider, acct, from, to)
			return res.tokens, res.cost, res.hasCost
		}
		return sumBucketEventsSpan(b.events, sampleAcct, from, to)
	}

	var cont5h []rateLimitRow
	var cont7d []struct {
		row     rateLimitRow
		winMins int
		usedPct float64
		resetAt int64
	}
	var hitOnly []rateLimitRow

	for _, r := range b.windowSamples {
		isHitOnly := r.source == "claude-transcript" || r.source == "antigravity-log" || (r.provider == "anthropic" && r.isHit && r.source != "claude-statusline")
		if isHitOnly {
			hitOnly = append(hitOnly, r)
			continue
		}
		if r.pWin >= 60 && r.pWin < 10000 && r.pPct.Valid && r.pResets.Valid && r.pResets.Int64 > 0 {
			cont5h = append(cont5h, r)
		}
		if r.pWin >= 10000 && r.pWin <= 10200 && r.pPct.Valid && r.pResets.Valid && r.pResets.Int64 > 0 {
			cont7d = append(cont7d, struct {
				row     rateLimitRow
				winMins int
				usedPct float64
				resetAt int64
			}{row: r, winMins: r.pWin, usedPct: r.pPct.Float64, resetAt: r.pResets.Int64})
		} else if r.sWin >= 10000 && r.sWin <= 10200 && r.sPct.Valid && r.sResets.Valid && r.sResets.Int64 > 0 {
			cont7d = append(cont7d, struct {
				row     rateLimitRow
				winMins int
				usedPct float64
				resetAt int64
			}{row: r, winMins: r.sWin, usedPct: r.sPct.Float64, resetAt: r.sResets.Int64})
		}
	}

	// Track latest hits across latestSamples too (for live hit fallback when window is short).
	for i := range b.latestSamples {
		r := b.latestSamples[i]
		isHit5h := (r.isHit && r.hitWindow == "5h") || (r.pWin >= 60 && r.pWin < 10000 && r.pPct.Valid && r.pPct.Float64 >= 99.0)
		isHit7d := (r.isHit && r.hitWindow == "weekly") ||
			(r.pWin >= 10000 && r.pWin <= 10200 && r.pPct.Valid && r.pPct.Float64 >= 99.0) ||
			(r.sWin >= 10000 && r.sWin <= 10200 && r.sPct.Valid && r.sPct.Float64 >= 99.0)
		if isHit5h && (!cal.hasLatestHit5h || r.observedAt.After(cal.latestHit5h.observedAt)) {
			cp := r
			cal.latestHit5h = &cp
			cal.hasLatestHit5h = true
		}
		if isHit7d && (!cal.hasLatestHit7d || r.observedAt.After(cal.latestHit7d.observedAt)) {
			cp := r
			cal.latestHit7d = &cp
			cal.hasLatestHit7d = true
		}
	}

	var caps5h, caps7d []float64
	cont5hResets := make(map[string][]int64)
	cont7dResets := make(map[string][]int64)
	weeklyHitClusters := make(map[string][]int64)

	// 1. Continuous 5h clusters (isolated by lowercased accountKey + limitID).
	if len(cont5h) > 0 {
		sort.Slice(cont5h, func(i, j int) bool {
			ai, aj := strings.ToLower(cont5h[i].accountKey), strings.ToLower(cont5h[j].accountKey)
			if ai != aj {
				return ai < aj
			}
			if cont5h[i].limitID != cont5h[j].limitID {
				return cont5h[i].limitID < cont5h[j].limitID
			}
			if cont5h[i].pResets.Int64 != cont5h[j].pResets.Int64 {
				return cont5h[i].pResets.Int64 < cont5h[j].pResets.Int64
			}
			return cont5h[i].observedAt.Before(cont5h[j].observedAt)
		})
		type cl5h struct {
			acctKey  string
			limitID  string
			anchor   int64
			highPrec bool
			samples  []rateLimitRow
		}
		var clusters []*cl5h
		for _, r := range cont5h {
			acctL := strings.ToLower(r.accountKey)
			if len(clusters) > 0 {
				last := clusters[len(clusters)-1]
				if last.acctKey == acctL && last.limitID == r.limitID && absInt64(r.pResets.Int64-last.anchor) <= 120 {
					last.samples = append(last.samples, r)
					if isHighPrecisionRateLimitSource(r.source) {
						last.highPrec = true
					}
					continue
				}
			}
			clusters = append(clusters, &cl5h{
				acctKey:  acctL,
				limitID:  r.limitID,
				anchor:   r.pResets.Int64,
				highPrec: isHighPrecisionRateLimitSource(r.source),
				samples:  []rateLimitRow{r},
			})
		}

		for _, cl := range clusters {
			sort.Slice(cl.samples, func(i, j int) bool { return cl.samples[i].observedAt.Before(cl.samples[j].observedAt) })
			firstObs := cl.samples[0].observedAt
			lastObs := cl.samples[len(cl.samples)-1].observedAt
			wsKey, _ := localISOWeekBounds(lastObs, loc)
			ws := ensureWeekStats(wsKey)

			pMin, pMax := 999.0, -1.0
			hasHit5h := false
			for _, smp := range cl.samples {
				if smp.pPct.Valid {
					if smp.pPct.Float64 < pMin {
						pMin = smp.pPct.Float64
					}
					if smp.pPct.Float64 > pMax {
						pMax = smp.pPct.Float64
					}
					if smp.pPct.Float64 >= 99.0 || (smp.isHit && smp.hitWindow == "5h") {
						hasHit5h = true
					}
				}
				if smp.sPct.Valid && smp.sWin >= 10000 && smp.sResets.Valid && smp.sResets.Int64 > 0 {
					if smp.sPct.Float64 >= 99.0 || (smp.isHit && smp.hitWindow == "weekly") {
						smpWsKey, _ := localISOWeekBounds(smp.observedAt, loc)
						hitKey := smpWsKey + "\x1f" + cl.acctKey
						if !hasResetCluster(weeklyHitClusters, hitKey, smp.sResets.Int64, 600) {
							addUniqueResetCluster(weeklyHitClusters, hitKey, smp.sResets.Int64, 600)
							ensureWeekStats(smpWsKey).hitsWeekly++
						}
					}
				}
			}
			if pMax > 0.05 || hasHit5h {
				ws.active5hWindows++
			}
			if hasHit5h {
				ws.hits5h++
			}
			deltaP := pMax - pMin
			minDeltaP := 10.0
			if cl.highPrec {
				minDeltaP = 5.0
			}
			winStart := time.Unix(cl.anchor, 0).UTC().Add(-time.Duration(cl.samples[0].pWin) * time.Minute)
			var spanFrom time.Time
			var effPct float64
			if pMin <= 10.0 && pMax >= 10.0 {
				spanFrom = winStart.Add(-5 * time.Second)
				effPct = pMax
			} else if deltaP >= minDeltaP {
				spanFrom = firstObs.Add(time.Second)
				effPct = deltaP
			} else if (hasHit5h && pMax >= 99.0) || (cl.highPrec && pMax >= 15.0) {
				spanFrom = winStart.Add(-5 * time.Second)
				effPct = pMax
			}
			if effPct >= minDeltaP {
				tok, cost, hasCost := querySpan(cl.samples[0].accountKey, spanFrom, lastObs.Add(90*time.Second))
				if tok > 0 {
					addUniqueResetCluster(cont5hResets, cl.acctKey, cl.anchor, 300)
					if hasCost && cost > 0 {
						caps5h = append(caps5h, cost/(effPct/100.0))
					}
				}
			}
		}
	}

	// 2. Continuous 7d clusters (isolated by lowercased accountKey + limitID).
	if len(cont7d) > 0 {
		sort.Slice(cont7d, func(i, j int) bool {
			ai, aj := strings.ToLower(cont7d[i].row.accountKey), strings.ToLower(cont7d[j].row.accountKey)
			if ai != aj {
				return ai < aj
			}
			if cont7d[i].row.limitID != cont7d[j].row.limitID {
				return cont7d[i].row.limitID < cont7d[j].row.limitID
			}
			if cont7d[i].resetAt != cont7d[j].resetAt {
				return cont7d[i].resetAt < cont7d[j].resetAt
			}
			return cont7d[i].row.observedAt.Before(cont7d[j].row.observedAt)
		})
		type obs7d struct {
			observedAt time.Time
			usedPct    float64
			winMins    int
			acctRaw    string
		}
		type cl7d struct {
			acctKey  string
			acctRaw  string
			limitID  string
			anchor   int64
			highPrec bool
			obs      []obs7d
		}
		var wClusters []*cl7d
		for _, r := range cont7d {
			acctL := strings.ToLower(r.row.accountKey)
			item := obs7d{observedAt: r.row.observedAt, usedPct: r.usedPct, winMins: r.winMins, acctRaw: r.row.accountKey}
			if len(wClusters) > 0 {
				last := wClusters[len(wClusters)-1]
				if last.acctKey == acctL && last.limitID == r.row.limitID && absInt64(r.resetAt-last.anchor) <= 600 {
					last.obs = append(last.obs, item)
					if isHighPrecisionRateLimitSource(r.row.source) {
						last.highPrec = true
					}
					continue
				}
			}
			wClusters = append(wClusters, &cl7d{
				acctKey:  acctL,
				acctRaw:  r.row.accountKey,
				limitID:  r.row.limitID,
				anchor:   r.resetAt,
				highPrec: isHighPrecisionRateLimitSource(r.row.source),
				obs:      []obs7d{item},
			})
		}

		for _, cl := range wClusters {
			sort.Slice(cl.obs, func(i, j int) bool { return cl.obs[i].observedAt.Before(cl.obs[j].observedAt) })
			firstObs := cl.obs[0].observedAt
			lastObs := cl.obs[len(cl.obs)-1].observedAt
			wMin, wMax := 999.0, -1.0
			perWeek := make(map[string]weeklyClusterSummary)
			for _, o := range cl.obs {
				if o.usedPct < wMin {
					wMin = o.usedPct
				}
				if o.usedPct > wMax {
					wMax = o.usedPct
				}
				wsKey, _ := localISOWeekBounds(o.observedAt, loc)
				cur, ok := perWeek[wsKey]
				if !ok {
					cur = weeklyClusterSummary{wMin: o.usedPct, wMax: o.usedPct}
				} else {
					if o.usedPct < cur.wMin {
						cur.wMin = o.usedPct
					}
					if o.usedPct > cur.wMax {
						cur.wMax = o.usedPct
					}
				}
				perWeek[wsKey] = cur
			}
			// Attribute each observed week's peak % for this cluster, ignoring
			// zero-usage idle clusters when non-zero clusters exist (and never
			// appending duplicate 0% idle placeholders).
			hasHit7d := wMax >= 99.0
			clusterScope := cl.acctKey + "\x1f" + cl.limitID
			for wsKey, summary := range perWeek {
				ws := ensureWeekStats(wsKey)
				existing := ws.reportedClusters[clusterScope]
				if summary.wMax > 0.05 || hasHit7d {
					if len(existing) == 1 && existing[0].wMax <= 0.05 {
						ws.reportedClusters[clusterScope] = []weeklyClusterSummary{summary}
					} else {
						ws.reportedClusters[clusterScope] = append(existing, summary)
					}
				} else if len(existing) == 0 {
					ws.reportedClusters[clusterScope] = []weeklyClusterSummary{summary}
				}
			}
			if wMax >= 99.0 {
				hitWsKey, _ := localISOWeekBounds(lastObs, loc)
				hitKey := hitWsKey + "\x1f" + cl.acctKey
				if !hasResetCluster(weeklyHitClusters, hitKey, cl.anchor, 600) {
					addUniqueResetCluster(weeklyHitClusters, hitKey, cl.anchor, 600)
					ensureWeekStats(hitWsKey).hitsWeekly++
				}
			}
			deltaW := wMax - wMin
			minDeltaW := 15.0
			if cl.highPrec {
				minDeltaW = 5.0
			}
			winStart := time.Unix(cl.anchor, 0).UTC().Add(-time.Duration(cl.obs[0].winMins) * time.Minute)
			var spanFrom time.Time
			var effPct float64
			if wMin <= 10.0 && wMax >= 15.0 {
				spanFrom = winStart.Add(-60 * time.Second)
				effPct = wMax
			} else if deltaW >= minDeltaW {
				spanFrom = firstObs.Add(time.Second)
				effPct = deltaW
			} else if (wMax >= 99.0) || (cl.highPrec && wMax >= 15.0) {
				spanFrom = winStart.Add(-60 * time.Second)
				effPct = wMax
			}
			if effPct >= minDeltaW {
				tok, cost, hasCost := querySpan(cl.acctRaw, spanFrom, lastObs.Add(90*time.Second))
				if tok > 0 {
					addUniqueResetCluster(cont7dResets, cl.acctKey, cl.anchor, 900)
					if hasCost && cost > 0 {
						caps7d = append(caps7d, cost/(effPct/100.0))
					}
				}
			}
		}
	}

	// 3. Hit-only boundaries (e.g. claude-transcript, antigravity-log).
	if len(hitOnly) > 0 {
		type boundaryHit struct {
			sample rateLimitRow
			reset  int64
		}
		var hits5h, hits7d []boundaryHit
		for _, r := range hitOnly {
			acctL := strings.ToLower(r.accountKey)
			if r.hitWindow == "5h" && r.pResets.Valid && r.pResets.Int64 > 0 {
				merged := false
				for i := range hits5h {
					if strings.ToLower(hits5h[i].sample.accountKey) == acctL && absInt64(hits5h[i].reset-r.pResets.Int64) <= 180 {
						if r.observedAt.Before(hits5h[i].sample.observedAt) {
							hits5h[i].sample = r
						}
						merged = true
						break
					}
				}
				if !merged {
					hits5h = append(hits5h, boundaryHit{sample: r, reset: r.pResets.Int64})
				}
			} else if r.hitWindow == "weekly" && r.sResets.Valid && r.sResets.Int64 > 0 {
				merged := false
				for i := range hits7d {
					if strings.ToLower(hits7d[i].sample.accountKey) == acctL && absInt64(hits7d[i].reset-r.sResets.Int64) <= 600 {
						if r.observedAt.Before(hits7d[i].sample.observedAt) {
							hits7d[i].sample = r
						}
						merged = true
						break
					}
				}
				if !merged {
					hits7d = append(hits7d, boundaryHit{sample: r, reset: r.sResets.Int64})
				}
			}
		}

		for _, h := range hits5h {
			acctL := strings.ToLower(h.sample.accountKey)
			if hasResetCluster(cont5hResets, acctL, h.reset, 300) {
				continue
			}
			wsKey, _ := localISOWeekBounds(h.sample.observedAt, loc)
			ws := ensureWeekStats(wsKey)
			ws.hits5h++
			ws.active5hWindows++

			winStart := time.Unix(h.reset, 0).UTC().Add(-5 * time.Hour)
			winEnd := h.sample.observedAt.Add(30 * time.Second)
			if winEnd.Before(winStart) {
				continue
			}
			tok, cost, hasCost := querySpan(h.sample.accountKey, winStart, winEnd)
			if tok > 0 && hasCost && cost > 0 {
				caps5h = append(caps5h, cost)
			}
		}

		for _, h := range hits7d {
			acctL := strings.ToLower(h.sample.accountKey)
			if hasResetCluster(cont7dResets, acctL, h.reset, 900) {
				continue
			}
			wsKey, _ := localISOWeekBounds(h.sample.observedAt, loc)
			hitKey := wsKey + "\x1f" + acctL
			if !hasResetCluster(weeklyHitClusters, hitKey, h.reset, 600) {
				addUniqueResetCluster(weeklyHitClusters, hitKey, h.reset, 600)
				ensureWeekStats(wsKey).hitsWeekly++
			}
			winStart := time.Unix(h.reset, 0).UTC().Add(-7 * 24 * time.Hour)
			winEnd := h.sample.observedAt.Add(30 * time.Second)
			if winEnd.Before(winStart) {
				continue
			}
			tok, cost, hasCost := querySpan(h.sample.accountKey, winStart, winEnd)
			if tok > 0 && hasCost && cost > 0 {
				caps7d = append(caps7d, cost)
			}
		}
	}

	cal.median5hCap = medianFloat64(caps5h)
	cal.median7dCap = medianFloat64(caps7d)
	return cal
}

func (s *Store) buildLiveQuotaWindows(
	ctx context.Context,
	b *utilBucket,
	query AnalyticsQuery,
	start, nowLocal time.Time,
	loc *time.Location,
	cal bucketCalibration,
) (*LiveQuotaWindow, *LiveQuotaWindow, *LiveQuotaWindow, []LimitGroupWindows) {
	nowUTC := nowLocal.UTC()
	nowUnix := nowLocal.Unix()

	sumWindowUsage := func(sampleAcct string, from, to time.Time) (int64, float64, bool) {
		if (!start.IsZero() && from.Before(start)) || strings.TrimSpace(query.Model) != "" {
			acct := sampleAcct
			if acct == "" {
				acct = b.accountKey
			}
			res := s.queryUsageSpanSQL(ctx, b.provider, acct, from, to)
			return res.tokens, res.cost, res.hasCost
		}
		return sumBucketEventsSpan(b.events, sampleAcct, from, to)
	}

	// Pick latest continuous 5h and 7d sample across limitIDs (preferring active
	// non-expired windows with highest used_pct on tie/multi-limitID).
	type cand struct {
		row       rateLimitRow
		winMins   int
		usedPct   float64
		resetsAt  int64
		resetPass bool
	}
	best5hByLimit := make(map[string]cand)
	best7dByLimit := make(map[string]cand)

	for _, r := range b.latestSamples {
		isHitOnly := r.source == "claude-transcript" || r.source == "antigravity-log" || (r.provider == "anthropic" && r.isHit && r.source != "claude-statusline")
		if isHitOnly {
			continue
		}
		if r.pWin >= 60 && r.pWin < 10000 && r.pPct.Valid {
			var resAt int64
			if r.pResets.Valid && r.pResets.Int64 > 0 {
				resAt = r.pResets.Int64
			}
			c := cand{
				row: r, winMins: r.pWin, usedPct: clampUtilPct(r.pPct.Float64),
				resetsAt: resAt, resetPass: resAt > 0 && nowUnix >= resAt,
			}
			key := strings.ToLower(r.accountKey) + "\x1f" + r.limitID
			prev, ok := best5hByLimit[key]
			if !ok || r.observedAt.After(prev.row.observedAt) || (r.observedAt.Equal(prev.row.observedAt) && c.usedPct > prev.usedPct) {
				best5hByLimit[key] = c
			}
		}
		if r.pWin >= 10000 && r.pWin <= 10200 && r.pPct.Valid {
			var resAt int64
			if r.pResets.Valid && r.pResets.Int64 > 0 {
				resAt = r.pResets.Int64
			}
			c := cand{
				row: r, winMins: r.pWin, usedPct: clampUtilPct(r.pPct.Float64),
				resetsAt: resAt, resetPass: resAt > 0 && nowUnix >= resAt,
			}
			key := strings.ToLower(r.accountKey) + "\x1f" + r.limitID
			prev, ok := best7dByLimit[key]
			if !ok || r.observedAt.After(prev.row.observedAt) || (r.observedAt.Equal(prev.row.observedAt) && c.usedPct > prev.usedPct) {
				best7dByLimit[key] = c
			}
		} else if r.sWin >= 10000 && r.sWin <= 10200 && r.sPct.Valid {
			var resAt int64
			if r.sResets.Valid && r.sResets.Int64 > 0 {
				resAt = r.sResets.Int64
			}
			c := cand{
				row: r, winMins: r.sWin, usedPct: clampUtilPct(r.sPct.Float64),
				resetsAt: resAt, resetPass: resAt > 0 && nowUnix >= resAt,
			}
			key := strings.ToLower(r.accountKey) + "\x1f" + r.limitID
			prev, ok := best7dByLimit[key]
			if !ok || r.observedAt.After(prev.row.observedAt) || (r.observedAt.Equal(prev.row.observedAt) && c.usedPct > prev.usedPct) {
				best7dByLimit[key] = c
			}
		}
	}

	pickBestCand := func(m map[string]cand) (cand, bool) {
		var best cand
		found := false
		for _, c := range m {
			if !found {
				best = c
				found = true
				continue
			}
			if c.resetPass != best.resetPass {
				if !c.resetPass {
					best = c
				}
				continue
			}
			sameAccount := strings.EqualFold(c.row.accountKey, best.row.accountKey) && c.row.limitID != best.row.limitID
			if !c.resetPass && c.usedPct != best.usedPct && (sameAccount || math.Abs(c.row.observedAt.Sub(best.row.observedAt).Seconds()) <= 120) {
				if c.usedPct > best.usedPct {
					best = c
				}
				continue
			}
			if c.row.observedAt.After(best.row.observedAt) {
				best = c
			}
		}
		return best, found
	}

	buildContinuousLive := func(c cand, medianCap float64) *LiveQuotaWindow {
		winDur := time.Duration(c.winMins) * time.Minute
		usedPct := c.usedPct
		availPct := clampUtilPct(100.0 - usedPct)
		winFrom := nowUTC.Add(-winDur)
		if c.resetPass {
			usedPct = 0
			availPct = 100
		} else if c.resetsAt > 0 {
			winFrom = time.Unix(c.resetsAt, 0).UTC().Add(-winDur)
		}
		tok, cost, hasCost := sumWindowUsage(c.row.accountKey, winFrom, nowUTC)
		win := &LiveQuotaWindow{
			WindowMinutes: c.winMins,
			ObservedAt:    c.row.observedAt.UTC().Format(time.RFC3339),
			ResetsAt:      c.resetsAt,
			ResetPassed:   c.resetPass,
			UsedPct:       usedPct,
			AvailablePct:  availPct,
			HasPct:        true,
			UsedTokens:    tok,
			UsedAPIUSD:    cost,
			HasUsedAPIUSD: hasCost,
			Basis:         "reported",
		}
		if medianCap > 0 {
			win.ImpliedCapUSD = medianCap
			win.ImpliedAvailableUSD = math.Max(0, medianCap*availPct/100.0)
			win.HasCapUSD = true
		}
		return win
	}

	buildConfiguredUSDWindow := func(winMins int, resetsAt int64, capUSD float64, tok int64, cost float64, hasCost bool) *LiveQuotaWindow {
		win := &LiveQuotaWindow{
			WindowMinutes: winMins,
			ResetsAt:      resetsAt,
			UsedTokens:    tok,
			UsedAPIUSD:    cost,
			HasUsedAPIUSD: hasCost,
			Basis:         "configured",
		}
		if hasCost || tok == 0 {
			usedPct := clampUtilPct(cost / capUSD * 100.0)
			win.UsedPct = usedPct
			win.AvailablePct = math.Max(0, 100.0-usedPct)
			win.HasPct = true
			win.ImpliedCapUSD = capUSD
			win.ImpliedAvailableUSD = math.Max(0, capUSD-cost)
			win.HasCapUSD = true
		} else {
			win.Basis = "unknown"
		}
		return win
	}

	// Build Live5h.
	var live5h *LiveQuotaWindow
	if c5, ok := pickBestCand(best5hByLimit); ok {
		live5h = buildContinuousLive(c5, cal.median5hCap)
	} else if b.sub != nil && b.sub.FiveHourBudgetUSD > 0 {
		winFrom := nowUTC.Add(-5 * time.Hour)
		tok, cost, hasCost := sumWindowUsage("", winFrom, nowUTC)
		live5h = buildConfiguredUSDWindow(300, 0, b.sub.FiveHourBudgetUSD, tok, cost, hasCost)
	} else {
		winFrom := nowUTC.Add(-5 * time.Hour)
		tok, cost, hasCost := sumWindowUsage("", winFrom, nowUTC)
		live5h = &LiveQuotaWindow{
			WindowMinutes: 300,
			UsedTokens:    tok,
			UsedAPIUSD:    cost,
			HasUsedAPIUSD: hasCost,
			Basis:         "unknown",
		}
		activeHit := false
		if cal.hasLatestHit5h && cal.latestHit5h.pResets.Valid && cal.latestHit5h.pResets.Int64 > nowUnix {
			activeHit = true
			live5h.ObservedAt = cal.latestHit5h.observedAt.UTC().Format(time.RFC3339)
			live5h.ResetsAt = cal.latestHit5h.pResets.Int64
			live5h.UsedPct = 100
			live5h.AvailablePct = 0
			live5h.HasPct = true
			live5h.Basis = "hit_calibrated"
			if cal.median5hCap > 0 {
				live5h.ImpliedCapUSD = cal.median5hCap
				live5h.ImpliedAvailableUSD = 0
				live5h.HasCapUSD = true
			}
		}
		if !activeHit && cal.median5hCap > 0 && (hasCost || tok == 0) {
			usedPct := clampUtilPct(cost / cal.median5hCap * 100.0)
			live5h.UsedPct = usedPct
			live5h.AvailablePct = math.Max(0, 100.0-usedPct)
			live5h.HasPct = true
			live5h.ImpliedCapUSD = cal.median5hCap
			live5h.ImpliedAvailableUSD = math.Max(0, cal.median5hCap-cost)
			live5h.HasCapUSD = true
			live5h.Basis = "hit_calibrated"
		}
	}

	// Build Live7d.
	var live7d *LiveQuotaWindow
	if c7, ok := pickBestCand(best7dByLimit); ok {
		live7d = buildContinuousLive(c7, cal.median7dCap)
	} else if b.sub != nil && (b.sub.WeeklyBudgetUSD > 0 || b.sub.WeeklyBudgetTokens > 0) {
		var winFrom time.Time
		var resetsAt int64
		if strings.EqualFold(b.sub.WeeklyWindow, WeeklyWindowRolling) {
			winFrom = nowUTC.Add(-7 * 24 * time.Hour)
		} else {
			_, weekMon := localISOWeekBounds(nowLocal, loc)
			winFrom = weekMon.UTC()
			resetsAt = weekMon.AddDate(0, 0, 7).Unix()
		}
		tok, cost, hasCost := sumWindowUsage("", winFrom, nowUTC)
		live7d = &LiveQuotaWindow{
			WindowMinutes: 10080,
			ResetsAt:      resetsAt,
			UsedTokens:    tok,
			UsedAPIUSD:    cost,
			HasUsedAPIUSD: hasCost,
			Basis:         "configured",
		}
		if b.sub.WeeklyBudgetUSD > 0 && (hasCost || tok == 0) {
			usedPct := clampUtilPct(cost / b.sub.WeeklyBudgetUSD * 100.0)
			live7d.UsedPct = usedPct
			live7d.AvailablePct = math.Max(0, 100.0-usedPct)
			live7d.HasPct = true
			live7d.ImpliedCapUSD = b.sub.WeeklyBudgetUSD
			live7d.ImpliedAvailableUSD = math.Max(0, b.sub.WeeklyBudgetUSD-cost)
			live7d.HasCapUSD = true
		} else if b.sub.WeeklyBudgetTokens > 0 {
			usedPct := clampUtilPct(float64(tok) / float64(b.sub.WeeklyBudgetTokens) * 100.0)
			live7d.UsedPct = usedPct
			live7d.AvailablePct = math.Max(0, 100.0-usedPct)
			live7d.HasPct = true
		} else {
			live7d.Basis = "unknown"
		}
		if b.sub.WeeklyBudgetTokens > 0 {
			live7d.BudgetTokens = b.sub.WeeklyBudgetTokens
			live7d.AvailableTokens = maxInt64(0, b.sub.WeeklyBudgetTokens-tok)
		}
	} else {
		_, weekMon := localISOWeekBounds(nowLocal, loc)
		trailing7dFrom := nowUTC.Add(-7 * 24 * time.Hour)
		tokWeek, costWeek, hasCostWeek := sumWindowUsage("", weekMon.UTC(), nowUTC)
		live7d = &LiveQuotaWindow{
			WindowMinutes: 10080,
			UsedTokens:    tokWeek,
			UsedAPIUSD:    costWeek,
			HasUsedAPIUSD: hasCostWeek,
			Basis:         "unknown",
		}
		activeHit := false
		if cal.hasLatestHit7d && cal.latestHit7d.sResets.Valid && cal.latestHit7d.sResets.Int64 > nowUnix {
			activeHit = true
			live7d.ObservedAt = cal.latestHit7d.observedAt.UTC().Format(time.RFC3339)
			live7d.ResetsAt = cal.latestHit7d.sResets.Int64
			live7d.UsedPct = 100
			live7d.AvailablePct = 0
			live7d.HasPct = true
			live7d.Basis = "hit_calibrated"
			if cal.median7dCap > 0 {
				live7d.ImpliedCapUSD = cal.median7dCap
				live7d.ImpliedAvailableUSD = 0
				live7d.HasCapUSD = true
			}
		}
		if !activeHit && cal.median7dCap > 0 {
			tok7d, cost7d, hasCost7d := sumWindowUsage("", trailing7dFrom, nowUTC)
			if hasCost7d || tok7d == 0 {
				usedPct := clampUtilPct(cost7d / cal.median7dCap * 100.0)
				live7d.UsedTokens = tok7d
				live7d.UsedAPIUSD = cost7d
				live7d.HasUsedAPIUSD = hasCost7d
				live7d.UsedPct = usedPct
				live7d.AvailablePct = math.Max(0, 100.0-usedPct)
				live7d.HasPct = true
				live7d.ImpliedCapUSD = cal.median7dCap
				live7d.ImpliedAvailableUSD = math.Max(0, cal.median7dCap-cost7d)
				live7d.HasCapUSD = true
				live7d.Basis = "hit_calibrated"
			}
		}
	}

	// Build LiveMonth when a monthly dollar cap is configured.
	var liveMonth *LiveQuotaWindow
	if b.sub != nil && b.sub.MonthlyBudgetUSD > 0 {
		cycleStart, nextCycleStart := currentBillingCycleBounds(b.sub.BillingDay, nowLocal)
		tok, cost, hasCost := sumWindowUsage("", cycleStart.UTC(), nowUTC)
		winMins := int(nextCycleStart.Sub(cycleStart).Minutes())
		if winMins <= 0 {
			winMins = 30 * 24 * 60
		}
		liveMonth = buildConfiguredUSDWindow(winMins, nextCycleStart.Unix(), b.sub.MonthlyBudgetUSD, tok, cost, hasCost)
	}

	populateLiveWindowPace(live5h, nowUnix)
	populateLiveWindowPace(live7d, nowUnix)
	populateLiveWindowPace(liveMonth, nowUnix)

	return live5h, live7d, liveMonth, buildLimitGroups(best5hByLimit, best7dByLimit, func(c cand) *LiveQuotaWindow {
		return groupWindow(c.row, c.winMins, c.usedPct, c.resetsAt, c.resetPass, nowUnix)
	})
}

// buildLimitGroups returns per-pool windows when one account reports several
// quota pools. Token and dollar totals are deliberately omitted: usage events
// carry no pool ID, so attributing them to one pool would be invented data.
func buildLimitGroups[C any](by5h, by7d map[string]C, build func(C) *LiveQuotaWindow) []LimitGroupWindows {
	groups := make(map[string]*LimitGroupWindows)
	order := []string{}
	get := func(key string) *LimitGroupWindows {
		if g, ok := groups[key]; ok {
			return g
		}
		limitID := key
		if i := strings.LastIndex(key, "\x1f"); i >= 0 {
			limitID = key[i+1:]
		}
		g := &LimitGroupWindows{LimitID: limitID, Label: LimitPoolLabel(limitID)}
		groups[key] = g
		order = append(order, key)
		return g
	}
	for key, c := range by5h {
		get(key).W5h = build(c)
	}
	for key, c := range by7d {
		get(key).W7d = build(c)
	}
	if len(groups) < 2 {
		return nil
	}
	sort.Strings(order)
	out := make([]LimitGroupWindows, 0, len(order))
	for _, key := range order {
		out = append(out, *groups[key])
	}
	sort.SliceStable(out, func(i, j int) bool { return limitGroupRank(out[i].LimitID) < limitGroupRank(out[j].LimitID) })
	return out
}

// Windows lists the pool's known windows, 5-hour first, for templates.
func (g LimitGroupWindows) Windows() []*LiveQuotaWindow {
	out := make([]*LiveQuotaWindow, 0, 2)
	if g.W5h != nil {
		out = append(out, g.W5h)
	}
	if g.W7d != nil {
		out = append(out, g.W7d)
	}
	return out
}

func groupWindow(row rateLimitRow, winMins int, usedPct float64, resetsAt int64, resetPass bool, nowUnix int64) *LiveQuotaWindow {
	if resetPass {
		usedPct = 0
	}
	win := &LiveQuotaWindow{
		WindowMinutes: winMins,
		ObservedAt:    row.observedAt.UTC().Format(time.RFC3339),
		ResetsAt:      resetsAt,
		ResetPassed:   resetPass,
		UsedPct:       usedPct,
		AvailablePct:  clampUtilPct(100.0 - usedPct),
		HasPct:        true,
		Basis:         "reported",
	}
	populateLiveWindowPace(win, nowUnix)
	return win
}

// LimitPoolLabel names a provider quota pool for display.
func LimitPoolLabel(limitID string) string {
	switch limitID {
	case "", "gemini":
		return "Gemini models"
	case "antigravity-third-party":
		return "Claude & GPT models"
	case "antigravity-external-agents":
		return "External agents"
	case "vibe":
		return "Vibe Code"
	case "mistral-api":
		return "Included API"
	}
	words := strings.FieldsFunc(limitID, func(r rune) bool { return r == '-' || r == '_' })
	for i, w := range words {
		if w != "" {
			words[i] = strings.ToUpper(w[:1]) + w[1:]
		}
	}
	return strings.Join(words, " ")
}

func limitGroupRank(limitID string) int {
	switch limitID {
	case "", "gemini":
		return 0
	case "antigravity-third-party":
		return 1
	case "antigravity-external-agents":
		return 2
	}
	return 3
}

func populateLiveWindowPace(win *LiveQuotaWindow, nowUnix int64) {
	if win == nil || !win.HasPct || win.ResetPassed || win.ResetsAt <= 0 || win.WindowMinutes <= 0 {
		return
	}
	winDurSec := float64(win.WindowMinutes) * 60.0
	winStartSec := float64(win.ResetsAt) - winDurSec
	elapsedSec := float64(nowUnix) - winStartSec
	if elapsedSec <= 0 || elapsedSec >= winDurSec {
		return
	}
	win.ElapsedPct = clampUtilPct((elapsedSec / winDurSec) * 100.0)
	win.PaceDeltaPct = win.UsedPct - win.ElapsedPct
	win.HasPace = true
	if win.ElapsedPct >= 3.0 && win.UsedPct > 0 {
		win.ProjectedEndPct = math.Min(999.0, win.UsedPct/(win.ElapsedPct/100.0))
		if win.ProjectedEndPct >= 100.0 {
			if win.UsedPct >= 99.0 {
				win.ProjectedHitUnix = nowUnix
			} else {
				secsToFull := (100.0 / win.UsedPct) * elapsedSec
				hitUnix := int64(winStartSec + secsToFull)
				if hitUnix < nowUnix {
					hitUnix = nowUnix
				}
				if hitUnix > win.ResetsAt {
					hitUnix = win.ResetsAt
				}
				win.ProjectedHitUnix = hitUnix
			}
		}
	}
}

func sumBucketEventsSpan(events []utilUsageEvent, sampleAcct string, from, to time.Time) (int64, float64, bool) {
	if len(events) == 0 {
		return 0, 0, false
	}
	idx := sort.Search(len(events), func(i int) bool { return !events[i].ts.Before(from) })
	var tokens int64
	var cost float64
	hasCost := false
	for i := idx; i < len(events); i++ {
		ev := events[i]
		if ev.ts.After(to) {
			break
		}
		if sampleAcct != "" && ev.accountKey != "" && !strings.EqualFold(ev.accountKey, sampleAcct) {
			continue
		}
		tokens += ev.tokens
		if ev.hasCost {
			cost += ev.cost
			hasCost = true
		}
	}
	return tokens, cost, hasCost
}

func buildHourly24h(events []utilUsageEvent, nowLocal time.Time, loc *time.Location) []HourlyUsagePoint {
	nowLoc := nowLocal.In(loc)
	currentHour := time.Date(nowLoc.Year(), nowLoc.Month(), nowLoc.Day(), nowLoc.Hour(), 0, 0, 0, loc)
	points := make([]HourlyUsagePoint, 24)
	indexByHourKey := make(map[string]int, 24)
	for i := 0; i < 24; i++ {
		hStart := currentHour.Add(time.Duration(i-23) * time.Hour)
		points[i] = HourlyUsagePoint{
			StartUnix: hStart.Unix(),
			HourLabel: hStart.Format("15:04"),
		}
		indexByHourKey[hStart.Format("2006-01-02T15")] = i
	}

	windowStart := currentHour.Add(-23 * time.Hour)
	windowEnd := currentHour.Add(time.Hour)
	lastSessionTS := make(map[string]time.Time)

	for _, ev := range events {
		evLoc := ev.ts.In(loc)
		if evLoc.Before(windowStart) || !evLoc.Before(windowEnd) {
			continue
		}
		idx, ok := indexByHourKey[evLoc.Format("2006-01-02T15")]
		if !ok {
			continue
		}
		pt := &points[idx]
		pt.Tokens += ev.tokens
		if ev.hasCost {
			pt.APIUSD += ev.cost
			pt.HasCost = true
		}
		pt.Events++
		if ev.userTurns > 0 {
			pt.Tasks += ev.userTurns
		} else if ev.sessionID == "" {
			pt.Tasks++
		} else {
			sKey := ev.machineID + "\x1f" + ev.tool + "\x1f" + ev.sessionID
			prev, seen := lastSessionTS[sKey]
			if !seen || ev.ts.Sub(prev) >= utilBurstGapThreshold {
				pt.Tasks++
			}
			lastSessionTS[sKey] = ev.ts
		}
	}
	return points
}

type weekTaskMetrics struct {
	sessions           int64
	tasks              int64
	taskBasis          string
	lightTasks         int64
	standardTasks      int64
	heavyTasks         int64
	agentSteps         int64
	toolCalls          int64
	activeAgentMinutes float64
}

func computeWeekTaskMetrics(events []utilUsageEvent) weekTaskMetrics {
	if len(events) == 0 {
		return weekTaskMetrics{taskBasis: "session"}
	}

	var sumUserTurns int64
	sessionEvents := make(map[string][]utilUsageEvent)
	var sessionOrder []string
	emptySeq := 0
	for _, ev := range events {
		sumUserTurns += ev.userTurns
		var sKey string
		if ev.sessionID != "" {
			sKey = ev.machineID + "\x1f" + ev.tool + "\x1f" + ev.sessionID
		} else {
			emptySeq++
			sKey = "\x00empty\x1f" + strconv.Itoa(emptySeq)
		}
		if _, ok := sessionEvents[sKey]; !ok {
			sessionOrder = append(sessionOrder, sKey)
		}
		sessionEvents[sKey] = append(sessionEvents[sKey], ev)
	}

	hasMultiTurn := false
	for _, list := range sessionEvents {
		sort.Slice(list, func(i, j int) bool { return list[i].ts.Before(list[j].ts) })
		if len(list) >= 2 {
			hasMultiTurn = true
		}
	}

	basis := "session"
	if sumUserTurns > 0 {
		basis = "reported"
	} else if hasMultiTurn {
		basis = "burst_est"
	}

	res := weekTaskMetrics{
		sessions:  int64(len(sessionOrder)),
		taskBasis: basis,
	}

	bucketTask := func(steps int64, durMS int64, allowDurationTier bool) {
		res.tasks++
		if allowDurationTier && steps <= 1 && durMS >= int64(5*time.Minute/time.Millisecond) {
			if durMS >= int64(30*time.Minute/time.Millisecond) {
				res.heavyTasks++
			} else {
				res.standardTasks++
			}
			return
		}
		switch {
		case steps >= 16:
			res.heavyTasks++
		case steps >= 4:
			res.standardTasks++
		default:
			res.lightTasks++
		}
	}

	addActiveMinutes := func(list []utilUsageEvent) {
		if len(list) == 1 {
			if list[0].durationMS > 0 {
				dur := minInt64(list[0].durationMS, utilMaxSingleDurMS)
				res.activeAgentMinutes += float64(dur) / 60000.0
			}
			return
		}
		burstLen := 1
		burstDurMS := list[0].durationMS
		flushBurst := func() {
			if burstLen == 1 {
				if burstDurMS > 0 {
					dur := minInt64(burstDurMS, utilMaxSingleDurMS)
					res.activeAgentMinutes += float64(dur) / 60000.0
				} else {
					res.activeAgentMinutes += 0.25
				}
			}
		}
		for i := 1; i < len(list); i++ {
			gap := list[i].ts.Sub(list[i-1].ts)
			if gap < 0 {
				gap = 0
			}
			if gap < utilBurstGapThreshold {
				res.activeAgentMinutes += gap.Minutes()
				burstLen++
				burstDurMS += list[i].durationMS
			} else {
				flushBurst()
				burstLen = 1
				burstDurMS = list[i].durationMS
			}
		}
		flushBurst()
	}

	for _, sKey := range sessionOrder {
		list := sessionEvents[sKey]
		addActiveMinutes(list)
		for _, ev := range list {
			res.toolCalls += ev.toolCalls
		}

		switch basis {
		case "reported":
			var sessTurns int64
			for _, ev := range list {
				sessTurns += ev.userTurns
			}
			if sessTurns == 0 {
				// Fallback inside a reported week for a session without user_turns.
				if len(list) == 1 {
					steps := maxInt64(1, list[0].toolCalls)
					res.agentSteps += steps
					bucketTask(steps, list[0].durationMS, list[0].toolCalls == 0)
				} else {
					burstSteps := int64(1)
					res.agentSteps++
					for i := 1; i < len(list); i++ {
						if list[i].ts.Sub(list[i-1].ts) >= utilBurstGapThreshold {
							bucketTask(burstSteps, 0, false)
							burstSteps = 1
						} else {
							burstSteps++
						}
						res.agentSteps++
					}
					bucketTask(burstSteps, 0, false)
				}
				continue
			}

			curActive := false
			var curSteps int64
			flushCur := func() {
				if curActive {
					bucketTask(curSteps, 0, false)
					curActive = false
					curSteps = 0
				}
			}
			for _, ev := range list {
				evSteps := ev.toolCalls
				if evSteps < 1 {
					evSteps = 1
				}
				if ev.userTurns > 1 {
					flushCur()
					if evSteps < ev.userTurns {
						evSteps = ev.userTurns
					}
					res.agentSteps += evSteps
					base := evSteps / ev.userTurns
					rem := evSteps % ev.userTurns
					for tIdx := int64(0); tIdx < ev.userTurns; tIdx++ {
						s := base
						if tIdx < rem {
							s++
						}
						bucketTask(s, 0, false)
					}
				} else if ev.userTurns == 1 {
					flushCur()
					res.agentSteps += evSteps
					curActive = true
					curSteps = evSteps
				} else {
					res.agentSteps += evSteps
					if !curActive {
						curActive = true
						curSteps = evSteps
					} else {
						curSteps += evSteps
					}
				}
			}
			flushCur()

		case "burst_est":
			burstSteps := int64(1)
			res.agentSteps++
			for i := 1; i < len(list); i++ {
				if list[i].ts.Sub(list[i-1].ts) >= utilBurstGapThreshold {
					bucketTask(burstSteps, 0, false)
					burstSteps = 1
				} else {
					burstSteps++
				}
				res.agentSteps++
			}
			bucketTask(burstSteps, 0, false)

		default: // "session"
			ev := list[0]
			steps := maxInt64(1, ev.toolCalls)
			res.agentSteps += steps
			bucketTask(steps, ev.durationMS, ev.toolCalls == 0)
		}
	}

	return res
}

func computeSubscriptionWeeks(
	b *utilBucket,
	nowLocal time.Time,
	loc *time.Location,
	cal bucketCalibration,
) ([]SubscriptionWeekRow, SubscriptionUtilSummary) {
	todayDate := nowLocal.In(loc).Format("2006-01-02")
	curWeekStart, curWeekMon := localISOWeekBounds(nowLocal, loc)

	type weekAccum struct {
		weekStart string
		weekEnd   string
		weekLabel string
		events    []utilUsageEvent
		tokens    int64
		apiUSD    float64
		hasCost   bool
	}
	byWeek := make(map[string]*weekAccum)
	ensureWeek := func(t time.Time) *weekAccum {
		ws, mon := localISOWeekBounds(t, loc)
		w := byWeek[ws]
		if w == nil {
			sun := mon.AddDate(0, 0, 6)
			w = &weekAccum{
				weekStart: ws,
				weekEnd:   sun.Format("2006-01-02"),
				weekLabel: mon.Format("Jan 2") + " – " + sun.Format("Jan 2"),
			}
			byWeek[ws] = w
		}
		return w
	}

	for _, ev := range b.events {
		w := ensureWeek(ev.ts)
		w.events = append(w.events, ev)
		w.tokens += ev.tokens
		if ev.hasCost {
			w.apiUSD += ev.cost
			w.hasCost = true
		}
	}
	for _, r := range b.windowSamples {
		ensureWeek(r.observedAt)
	}
	if b.activeNow {
		ensureWeek(curWeekMon)
	}

	isPaidPlan := b.sub != nil && (b.sub.BillingMode == BillingModeSubscription || (b.sub.BillingMode == BillingModeTrial && b.sub.MonthlyUSD > 0))
	isAPIMode := b.sub != nil && b.sub.BillingMode == BillingModeAPI

	weekKeys := make([]string, 0, len(byWeek))
	for k := range byWeek {
		weekKeys = append(weekKeys, k)
	}
	sort.Sort(sort.Reverse(sort.StringSlice(weekKeys)))
	if len(weekKeys) > utilMaxWeeks {
		weekKeys = weekKeys[:utilMaxWeeks]
	}

	rows := make([]SubscriptionWeekRow, 0, len(weekKeys))
	var (
		sumQuotaWeeks     int
		sumWeeklyUsedPct  float64
		sumWeeklyAvailPct float64
		sumUnusedCapUSD   float64
		hasUnusedCap      bool
		sumTokens         int64
		sumAPIUSD         float64
		hasCost           bool
		sumProratedUSD    float64
		sumSessions       int64
		sumTasks          int64
		sumLight          int64
		sumStandard       int64
		sumHeavy          int64
		sumSteps          int64
		sumToolCalls      int64
		sumMinutes        float64
		sumHits5h         int
		sumHitsWeekly     int
		hasReportedTask   bool
		hasBurstTask      bool
		qualCapTasks      int64
		qualCapPct        float64
	)

	for _, wsKey := range weekKeys {
		wa := byWeek[wsKey]
		tm := computeWeekTaskMetrics(wa.events)

		var prorated float64
		if isPaidPlan && b.sub.MonthlyUSD > 0 {
			overlap := subscriptionOverlapDays(*b.sub, wa.weekStart, wa.weekEnd, todayDate)
			if overlap > 0 {
				prorated = overlap * (b.sub.MonthlyUSD / 30.0)
			}
		}

		row := SubscriptionWeekRow{
			WeekStart:          wa.weekStart,
			WeekEnd:            wa.weekEnd,
			WeekLabel:          wa.weekLabel,
			IsCurrentWeek:      wa.weekStart == curWeekStart,
			Tokens:             wa.tokens,
			APIUSD:             wa.apiUSD,
			HasCost:            wa.hasCost,
			ProratedPlanUSD:    prorated,
			QuotaBasis:         "unknown",
			Sessions:           tm.sessions,
			Tasks:              tm.tasks,
			TaskBasis:          tm.taskBasis,
			LightTasks:         tm.lightTasks,
			StandardTasks:      tm.standardTasks,
			HeavyTasks:         tm.heavyTasks,
			AgentSteps:         tm.agentSteps,
			ToolCalls:          tm.toolCalls,
			ActiveAgentMinutes: tm.activeAgentMinutes,
		}

		if isPaidPlan && prorated > 0 && wa.hasCost {
			row.ValueMultiplier = wa.apiUSD / prorated
			row.HasMultiplier = true
		} else if isAPIMode && wa.hasCost {
			row.ValueMultiplier = 1.0
			row.HasMultiplier = true
		}

		wStats := cal.weeklyStats[wa.weekStart]
		if wStats != nil {
			row.Active5hWindows = wStats.active5hWindows
			row.Hits5h = wStats.hits5h
			row.HitsWeekly = wStats.hitsWeekly
		}

		// Weekly quota % resolution: reported -> configured -> hit_calibrated -> unknown.
		if wStats != nil && len(wStats.reportedClusters) > 0 {
			// When a 7d reset occurs mid-week so multiple clusters overlap the
			// same calendar week, report the peak cluster's observed used_percent
			// (capped at 100%) so weekly utilization stays bounded in [0, 100].
			peakPct := 0.0
			for _, cls := range wStats.reportedClusters {
				for _, c := range cls {
					if c.wMax > peakPct {
						peakPct = c.wMax
					}
				}
			}
			usedPct := clampUtilPct(peakPct)
			availPct := math.Max(0, 100.0-usedPct)
			row.QuotaBasis = "reported"
			row.HasWeeklyPct = true
			row.WeeklyUsedPct = usedPct
			row.WeeklyAvailablePct = availPct

			var impliedCap float64
			if usedPct >= 5 && wa.hasCost && wa.apiUSD > 0 {
				impliedCap = wa.apiUSD / (usedPct / 100.0)
			} else if cal.median7dCap > 0 {
				impliedCap = cal.median7dCap
			}
			if impliedCap > 0 {
				row.ImpliedWeeklyCapUSD = impliedCap
				row.ImpliedAvailableUSD = math.Max(0, impliedCap*availPct/100.0)
				row.HasCapUSD = true
			}
		} else if b.sub != nil && ((b.sub.WeeklyBudgetUSD > 0 && (wa.hasCost || wa.tokens == 0)) || b.sub.WeeklyBudgetTokens > 0) {
			row.QuotaBasis = "configured"
			row.HasWeeklyPct = true
			if b.sub.WeeklyBudgetUSD > 0 && (wa.hasCost || wa.tokens == 0) {
				usedPct := math.Max(0, wa.apiUSD/b.sub.WeeklyBudgetUSD*100.0)
				availPct := math.Max(0, 100.0-usedPct)
				row.WeeklyUsedPct = usedPct
				row.WeeklyAvailablePct = availPct
				row.ImpliedWeeklyCapUSD = b.sub.WeeklyBudgetUSD
				row.ImpliedAvailableUSD = math.Max(0, b.sub.WeeklyBudgetUSD-wa.apiUSD)
				row.HasCapUSD = true
			} else {
				usedPct := math.Max(0, float64(wa.tokens)/float64(b.sub.WeeklyBudgetTokens)*100.0)
				row.WeeklyUsedPct = usedPct
				row.WeeklyAvailablePct = math.Max(0, 100.0-usedPct)
			}
		} else if row.HitsWeekly > 0 {
			row.QuotaBasis = "hit_calibrated"
			row.HasWeeklyPct = true
			row.WeeklyUsedPct = 100
			row.WeeklyAvailablePct = 0
			if cal.median7dCap > 0 {
				row.ImpliedWeeklyCapUSD = cal.median7dCap
				row.ImpliedAvailableUSD = 0
				row.HasCapUSD = true
			}
		} else if cal.median7dCap > 0 && (wa.hasCost || wa.tokens == 0) {
			usedPct := clampUtilPct(wa.apiUSD / cal.median7dCap * 100.0)
			row.QuotaBasis = "hit_calibrated"
			row.HasWeeklyPct = true
			row.WeeklyUsedPct = usedPct
			row.WeeklyAvailablePct = math.Max(0, 100.0-usedPct)
			row.ImpliedWeeklyCapUSD = cal.median7dCap
			row.ImpliedAvailableUSD = math.Max(0, cal.median7dCap-wa.apiUSD)
			row.HasCapUSD = true
		}

		// Unit economics for the week.
		if row.Sessions > 0 {
			row.TasksPerSession = float64(row.Tasks) / float64(row.Sessions)
		}
		if row.Tasks > 0 {
			row.StepsPerTask = float64(row.AgentSteps) / float64(row.Tasks)
		}
		if prorated > 0 && row.Tasks > 0 {
			row.CostPerTask = prorated / float64(row.Tasks)
			row.HasCostPerTask = true
		}
		if prorated > 0 && row.HeavyTasks > 0 {
			row.CostPerHeavyTask = prorated / float64(row.HeavyTasks)
			row.HasCostPerHeavyTask = true
		}
		if prorated > 0 && row.Sessions > 0 {
			row.CostPerSession = prorated / float64(row.Sessions)
			row.HasCostPerSession = true
		}
		if wa.hasCost && wa.apiUSD > 0 && row.Tasks > 0 && cal.median5hCap > 0 {
			row.TasksPerFull5h = cal.median5hCap / (wa.apiUSD / float64(row.Tasks))
			row.HasTasksPerFull5h = true
		}
		if row.HasWeeklyPct && row.WeeklyUsedPct >= 5 && row.Tasks > 0 {
			row.TasksPerWeeklyCap = float64(row.Tasks) / (row.WeeklyUsedPct / 100.0)
			row.HasTasksPerWeeklyCap = true
			qualCapTasks += row.Tasks
			qualCapPct += row.WeeklyUsedPct
		}
		if prorated > 0 && row.ActiveAgentMinutes >= 1.0 {
			row.CostPerAgentHour = prorated / (row.ActiveAgentMinutes / 60.0)
			row.HasCostPerAgentHour = true
		}

		if row.HasWeeklyPct {
			sumQuotaWeeks++
			sumWeeklyUsedPct += row.WeeklyUsedPct
			sumWeeklyAvailPct += row.WeeklyAvailablePct
		}
		if row.HasCapUSD {
			sumUnusedCapUSD += row.ImpliedAvailableUSD
			hasUnusedCap = true
		}
		sumTokens += row.Tokens
		if row.HasCost {
			sumAPIUSD += row.APIUSD
			hasCost = true
		}
		sumProratedUSD += row.ProratedPlanUSD
		sumSessions += row.Sessions
		sumTasks += row.Tasks
		sumLight += row.LightTasks
		sumStandard += row.StandardTasks
		sumHeavy += row.HeavyTasks
		sumSteps += row.AgentSteps
		sumToolCalls += row.ToolCalls
		sumMinutes += row.ActiveAgentMinutes
		sumHits5h += row.Hits5h
		sumHitsWeekly += row.HitsWeekly
		if row.TaskBasis == "reported" {
			hasReportedTask = true
		} else if row.TaskBasis == "burst_est" {
			hasBurstTask = true
		}

		rows = append(rows, row)
	}

	summaryTaskBasis := "session"
	if hasReportedTask {
		summaryTaskBasis = "reported"
	} else if hasBurstTask {
		summaryTaskBasis = "burst_est"
	}

	summary := SubscriptionUtilSummary{
		WeeksActive:          len(rows),
		WeeksWithQuota:       sumQuotaWeeks,
		TotalUnusedCapUSD:    sumUnusedCapUSD,
		HasTotalUnusedCap:    hasUnusedCap,
		TotalTokens:          sumTokens,
		TotalAPIUSD:          sumAPIUSD,
		HasCost:              hasCost,
		TotalProratedPlanUSD: sumProratedUSD,
		TotalSessions:        sumSessions,
		TotalTasks:           sumTasks,
		TaskBasis:            summaryTaskBasis,
		LightTasks:           sumLight,
		StandardTasks:        sumStandard,
		HeavyTasks:           sumHeavy,
		TotalAgentSteps:      sumSteps,
		TotalToolCalls:       sumToolCalls,
		ActiveAgentHours:     sumMinutes / 60.0,
		TotalHits5h:          sumHits5h,
		TotalHitsWeekly:      sumHitsWeekly,
	}
	if sumQuotaWeeks > 0 {
		summary.AvgWeeklyUsedPct = sumWeeklyUsedPct / float64(sumQuotaWeeks)
		summary.AvgWeeklyAvailablePct = sumWeeklyAvailPct / float64(sumQuotaWeeks)
		summary.HasAvgWeeklyPct = true
	}
	if isPaidPlan && sumProratedUSD > 0 && hasCost {
		summary.ValueMultiplier = sumAPIUSD / sumProratedUSD
		summary.HasMultiplier = true
	} else if isAPIMode && hasCost {
		summary.ValueMultiplier = 1.0
		summary.HasMultiplier = true
	}
	if sumSessions > 0 {
		summary.TasksPerSession = float64(sumTasks) / float64(sumSessions)
	}
	if sumTasks > 0 {
		summary.StepsPerTask = float64(sumSteps) / float64(sumTasks)
	}
	if sumProratedUSD > 0 && sumTasks > 0 {
		summary.CostPerTask = sumProratedUSD / float64(sumTasks)
		summary.HasCostPerTask = true
	}
	if sumProratedUSD > 0 && sumHeavy > 0 {
		summary.CostPerHeavyTask = sumProratedUSD / float64(sumHeavy)
		summary.HasCostPerHeavyTask = true
	}
	if sumProratedUSD > 0 && sumSessions > 0 {
		summary.CostPerSession = sumProratedUSD / float64(sumSessions)
		summary.HasCostPerSession = true
	}
	if hasCost && sumAPIUSD > 0 && sumTasks > 0 && cal.median5hCap > 0 {
		summary.TasksPerFull5h = cal.median5hCap / (sumAPIUSD / float64(sumTasks))
		summary.HasTasksPerFull5h = true
	}
	if qualCapTasks > 0 && qualCapPct >= 5 {
		summary.TasksPerWeeklyCap = float64(qualCapTasks) / (qualCapPct / 100.0)
		summary.HasTasksPerWeeklyCap = true
	}
	if sumProratedUSD > 0 && sumMinutes >= 1.0 {
		summary.CostPerAgentHour = sumProratedUSD / (sumMinutes / 60.0)
		summary.HasCostPerAgentHour = true
	}

	return rows, summary
}

func resolvePrimaryQuotaBasis(live5h, live7d, liveMonth *LiveQuotaWindow, weeks []SubscriptionWeekRow) string {
	hasBasis := func(target string) bool {
		if live5h != nil && live5h.Basis == target {
			return true
		}
		if live7d != nil && live7d.Basis == target {
			return true
		}
		if liveMonth != nil && liveMonth.Basis == target {
			return true
		}
		for _, w := range weeks {
			if w.QuotaBasis == target {
				return true
			}
		}
		return false
	}
	for _, b := range []string{"reported", "configured", "hit_calibrated"} {
		if hasBasis(b) {
			return b
		}
	}
	return "unknown"
}

func localISOWeekBounds(t time.Time, loc *time.Location) (string, time.Time) {
	lt := t.In(loc)
	daysFromMonday := (int(lt.Weekday()) + 6) % 7
	mon := time.Date(lt.Year(), lt.Month(), lt.Day()-daysFromMonday, 0, 0, 0, 0, loc)
	return mon.Format("2006-01-02"), mon
}

func clampUtilPct(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 {
		return 0
	}
	if v >= 100 {
		return 100
	}
	return v
}

func minInt64(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}

// Keep unused sql import check satisfied if refactored.
var _ = sql.ErrNoRows
