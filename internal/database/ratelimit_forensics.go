package database

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
)

// RegimeBand marks a date interval where a provider switched quota structure
// (for example, OpenAI Plus running weekly-only 7d quotas with no 5h limit).
type RegimeBand struct {
	Provider   string    `json:"provider"`
	Label      string    `json:"label"`
	Start      time.Time `json:"-"`
	End        time.Time `json:"-"`
	StartUnix  int64     `json:"start_unix"`
	EndUnix    int64     `json:"end_unix"`
	StartLabel string    `json:"start_label"`
	EndLabel   string    `json:"end_label"`
}

// RateLimitForensics summarizes provider-reported rolling quota telemetry
// (Codex continuous 5h/7d percentages and Claude Code 5h/weekly hit boundaries)
// paired with Tokemon's API-equivalent cost and token logs.
type RateLimitForensics struct {
	Providers       []ProviderLimitSummary `json:"providers,omitempty"`
	CapGroups       []LimitCapGroup        `json:"cap_groups,omitempty"`
	Windows         []LimitWindowPoint     `json:"windows,omitempty"`
	WeeklyWindows   []LimitWindowPoint     `json:"weekly_windows,omitempty"`
	WeeklyOnlySpans []RegimeBand           `json:"weekly_only_spans,omitempty"`
	ModelBurn       []ModelQuotaBurnRow    `json:"model_burn,omitempty"`
	TotalHits5h     int                    `json:"total_hits_5h"`
	TotalHits7d     int                    `json:"total_hits_7d"`
	WindowCount     int                    `json:"window_count"`
}

// capGroupDominantModelShare is the minimum share of a window's tokens (or
// cost, for hit-boundary windows) a single model must account for before the
// window's cap is attributed to that model's cap group. Below this share —
// or when the model is empty/unknown — the window lands in the "mixed" group
// rather than polluting a pure-model cap with a tie-break attribution.
const capGroupDominantModelShare = 0.80

// capGroupMixedModel is the DominantModel value used for windows without a
// single model at or above capGroupDominantModelShare.
const capGroupMixedModel = "mixed"

// LimitCapGroup summarizes observed rate-limit cap medians for one distinct
// (provider, plan, account, dominant model, promotion) cohort, so two accounts
// on different tiers of the same provider never share a blended median.
// Windows flagged MixedBoundary (a plan/promotion transition inside the
// window) are excluded entirely, matching the legacy provider medians.
type LimitCapGroup struct {
	Provider              string  `json:"provider"`
	PlanID                string  `json:"plan_id,omitempty"`
	PlanName              string  `json:"plan_name,omitempty"`
	PlanType              string  `json:"plan_type,omitempty"`
	AccountKey            string  `json:"account_key,omitempty"`
	DominantModel         string  `json:"dominant_model"`
	PromotionID           string  `json:"promotion_id,omitempty"`
	PromotionLabel        string  `json:"promotion_label,omitempty"`
	FirstObserved         string  `json:"first_observed,omitempty"`
	LastObserved          string  `json:"last_observed,omitempty"`
	Observed5hWindows     int     `json:"observed_5h_windows,omitempty"`
	ObservedWeeklyWindows int     `json:"observed_weekly_windows,omitempty"`
	Median5hAPIUSD        float64 `json:"median_5h_api_usd,omitempty"`
	Has5hAPIUSD           bool    `json:"has_5h_api_usd,omitempty"`
	Median5hTokens        int64   `json:"median_5h_tokens,omitempty"`
	Has5hTokens           bool    `json:"has_5h_tokens,omitempty"`
	MedianWeeklyAPIUSD    float64 `json:"median_weekly_api_usd,omitempty"`
	HasWeeklyAPIUSD       bool    `json:"has_weekly_api_usd,omitempty"`
	MedianWeeklyTokens    int64   `json:"median_weekly_tokens,omitempty"`
	HasWeeklyTokens       bool    `json:"has_weekly_tokens,omitempty"`
}

// ProviderLimitSummary aggregates rolling 5-hour allowance, 5h-to-weekly burn
// share, and hit counts for one provider.
type ProviderLimitSummary struct {
	Provider              string  `json:"provider"`
	PlanType              string  `json:"plan_type,omitempty"`
	ObservedWindows       int     `json:"observed_windows"`
	ObservedWeeklyWindows int     `json:"observed_weekly_windows,omitempty"`
	Hits5h                int     `json:"hits_5h"`
	HitsWeekly            int     `json:"hits_weekly"`
	Median5hAPIUSD        float64 `json:"median_5h_api_usd,omitempty"`
	Has5hAPIUSD           bool    `json:"has_5h_api_usd,omitempty"`
	Median5hTokens        int64   `json:"median_5h_tokens,omitempty"`
	WeeklySharePer5hPct   float64 `json:"weekly_share_per_5h_pct,omitempty"`
	HasWeeklyShare        bool    `json:"has_weekly_share,omitempty"`
	BurstsPerWeek         float64 `json:"bursts_per_week,omitempty"`
	MedianWeeklyAPIUSD    float64 `json:"median_weekly_api_usd,omitempty"`
	HasWeeklyAPIUSD       bool    `json:"has_weekly_api_usd,omitempty"`
	// BlendsGroups is true when this provider's legacy medians aggregate two
	// or more distinct LimitCapGroup cohorts (e.g. multiple accounts, plans,
	// or dominant models). UIs must not present a blended provider median as
	// a single plan's cap when this flag is set; render CapGroups instead.
	BlendsGroups bool   `json:"blends_groups,omitempty"`
	Basis        string `json:"basis"`
}

// LimitWindowPoint represents one observed 5-hour quota window plotted
// chronologically on the 5-hour API-equivalent allowance timeline.
type LimitWindowPoint struct {
	Timestamp           time.Time `json:"-"`
	Date                string    `json:"date"`
	Label               string    `json:"label"`
	Provider            string    `json:"provider"`
	PlanType            string    `json:"plan_type,omitempty"`
	AccountKey          string    `json:"account_key,omitempty"`
	PlanID              string    `json:"plan_id,omitempty"`
	PlanName            string    `json:"plan_name,omitempty"`
	PromotionID         string    `json:"promotion_id,omitempty"`
	PromotionLabel      string    `json:"promotion_label,omitempty"`
	PromotionMultiplier float64   `json:"promotion_multiplier,omitempty"`
	MixedBoundary       bool      `json:"mixed_boundary,omitempty"`
	MixedBoundaryReason string    `json:"mixed_boundary_reason,omitempty"`
	// AdjustedImpliedFull5hUSD/Tokens normalize the implied full-window values
	// by the matched promotion's usage multiplier (standard-plan equivalent).
	// For weekly points they normalize the implied full-week values. Raw
	// observed and implied fields are never mutated.
	AdjustedImpliedFull5hUSD       float64 `json:"adjusted_implied_full_5h_usd,omitempty"`
	HasAdjustedImpliedFull5hUSD    bool    `json:"has_adjusted_implied_full_5h_usd,omitempty"`
	AdjustedImpliedFull5hTokens    int64   `json:"adjusted_implied_full_5h_tokens,omitempty"`
	HasAdjustedImpliedFull5hTokens bool    `json:"has_adjusted_implied_full_5h_tokens,omitempty"`
	PrimaryModel                   string  `json:"primary_model,omitempty"`
	// PrimaryModelShare is the fraction of the window's tokens (0..1) attributed
	// to PrimaryModel. Cap-group attribution requires >= capGroupDominantModelShare;
	// below that the window joins the "mixed" model group.
	PrimaryModelShare   float64 `json:"primary_model_share,omitempty"`
	DeltaPrimaryPct     float64 `json:"delta_primary_pct"`
	EndPrimaryPct       float64 `json:"end_primary_pct"`
	DeltaWeeklyPct      float64 `json:"delta_weekly_pct,omitempty"`
	WeeklySharePct      float64 `json:"weekly_share_pct,omitempty"`
	HasWeeklyShare      bool    `json:"has_weekly_share,omitempty"`
	ObservedTokens      int64   `json:"observed_tokens"`
	ImpliedFull5hTokens int64   `json:"implied_full_5h_tokens"`
	ObservedAPIUSD      float64 `json:"observed_api_usd"`
	ImpliedFull5hUSD    float64 `json:"implied_full_5h_usd"`
	HasAPIUSD           bool    `json:"has_api_usd"`
	IsFullHit           bool    `json:"is_full_hit"`
}

// ModelQuotaBurnRow quantifies how much of a 5-hour quota window one model
// consumes per 1M tokens and per $1 of API-equivalent spend.
type ModelQuotaBurnRow struct {
	Provider            string  `json:"provider"`
	Model               string  `json:"model"`
	PctPerMillionTokens float64 `json:"pct_per_million_tokens"`
	TokensPerFull5h     int64   `json:"tokens_per_full_5h"`
	InputPerFull5h      int64   `json:"input_per_full_5h,omitempty"`
	OutputPerFull5h     int64   `json:"output_per_full_5h,omitempty"`
	CacheReadPerFull5h  int64   `json:"cache_read_per_full_5h,omitempty"`
	InputPer1Pct5h      int64   `json:"input_per_1pct_5h,omitempty"`
	OutputPer1Pct5h     int64   `json:"output_per_1pct_5h,omitempty"`
	PctPerAPIUSD        float64 `json:"pct_per_api_usd,omitempty"`
	APIUSDPerFull5h     float64 `json:"api_usd_per_full_5h,omitempty"`
	HasAPIUSD           bool    `json:"has_api_usd,omitempty"`
	RelativeBurn        float64 `json:"relative_burn"`
	ObservedDeltaPct    float64 `json:"observed_delta_pct"`
	ObservedTokens      int64   `json:"observed_tokens"`
	WindowCount         int     `json:"window_count"`
	Basis               string  `json:"basis"`
}

type forensicUsageSlice struct {
	ts               time.Time
	provider         string
	accountKey       string
	model            string
	tokens           int64
	inputTokens      int64
	outputTokens     int64
	cacheReadTokens  int64
	cacheWriteTokens int64
	reasoningTokens  int64
	cost             float64
	hasCost          bool
}

type spanUsageResult struct {
	tokens    int64
	mix       TokenMix
	cost      float64
	hasCost   bool
	modelTok  map[string]int64
	modelCost map[string]float64
	modelMix  map[string]TokenMix
}

type rateLimitRow struct {
	observedAt time.Time
	machineID  string
	provider   string
	accountKey string
	tool       string
	model      string
	limitID    string
	planType   string
	pWin       int
	pPct       sql.NullFloat64
	pResets    sql.NullInt64
	sWin       int
	sPct       sql.NullFloat64
	sResets    sql.NullInt64
	isHit      bool
	hitWindow  string
	source     string
}

// windowPlanMatch is the result of matching one limit window's UTC interval
// against configured subscriptions and dated promotions.
type windowPlanMatch struct {
	planID   string
	planName string
	hasPlan  bool
	promo    *Promotion
	mixed    bool
	reasons  []string
}

// subscriptionInstantBounds converts a subscription's inclusive YYYY-MM-DD
// local reporting dates into a half-open instant interval [start, end) in loc.
// An empty EndDate yields hasEnd=false (open-ended). ok is false when a stored
// date is unparseable; such rows are treated as unknown, never guessed.
func subscriptionInstantBounds(sub Subscription, loc *time.Location) (start, end time.Time, hasEnd, ok bool) {
	if loc == nil {
		loc = time.UTC
	}
	startDate, err := time.Parse("2006-01-02", sub.StartDate)
	if err != nil {
		return time.Time{}, time.Time{}, false, false
	}
	start = time.Date(startDate.Year(), startDate.Month(), startDate.Day(), 0, 0, 0, 0, loc)
	if sub.EndDate == "" {
		return start, time.Time{}, false, true
	}
	endDate, err := time.Parse("2006-01-02", sub.EndDate)
	if err != nil {
		return time.Time{}, time.Time{}, false, false
	}
	// EndDate is inclusive, so the exclusive bound is the next local midnight.
	// time.Date normalizes day overflow and stays correct across DST changes.
	end = time.Date(endDate.Year(), endDate.Month(), endDate.Day()+1, 0, 0, 0, 0, loc)
	if !end.After(start) {
		// Malformed stored row (end date before start date): unknown, never guessed.
		return time.Time{}, time.Time{}, false, false
	}
	return start, end, true, true
}

// winnerChange records one instant where the active winner identity changed
// between two adjacent sub-intervals of a limit window.
type winnerChange struct {
	at                 time.Time
	oldLabel, newLabel string
}

// walkWinnerChanges splits [winStart, winEnd) at pts (candidate boundaries
// strictly inside the window, sorted and deduplicated) and evaluates the
// active winner on each resulting sub-interval. It returns the winner identity
// ("" = none) and label per sub-interval plus every instant where the identity
// changed, in chronological order. winnerAt(a, b) must return the winner on
// sub-interval [a, b); activity is constant inside a sub-interval because
// every candidate boundary lies on its edges.
func walkWinnerChanges(winStart, winEnd time.Time, pts []time.Time, winnerAt func(a, b time.Time) (id, label string)) (ids, labels []string, changes []winnerChange) {
	bounds := make([]time.Time, 0, len(pts)+2)
	bounds = append(bounds, winStart)
	bounds = append(bounds, pts...)
	bounds = append(bounds, winEnd)
	for i := 0; i+1 < len(bounds); i++ {
		id, label := winnerAt(bounds[i], bounds[i+1])
		ids = append(ids, id)
		labels = append(labels, label)
	}
	for i := 1; i < len(ids); i++ {
		if ids[i] != ids[i-1] {
			changes = append(changes, winnerChange{
				at: bounds[i], oldLabel: labels[i-1], newLabel: labels[i],
			})
		}
	}
	return ids, labels, changes
}

// collectBoundaryPoints returns the given instants strictly inside
// (winStart, winEnd), sorted ascending and deduplicated.
func collectBoundaryPoints(winStart, winEnd time.Time, times []time.Time) []time.Time {
	var pts []time.Time
	for _, t := range times {
		if t.After(winStart) && t.Before(winEnd) {
			pts = append(pts, t)
		}
	}
	sort.Slice(pts, func(i, j int) bool { return pts[i].Before(pts[j]) })
	dedup := pts[:0]
	for _, t := range pts {
		if len(dedup) == 0 || !t.Equal(dedup[len(dedup)-1]) {
			dedup = append(dedup, t)
		}
	}
	return dedup
}

// matchLimitWindowPlan matches a window's [winStart, winEnd] UTC interval
// against subscriptions (YYYY-MM-DD dates interpreted in loc) and promotions
// (RFC3339 UTC instants, half-open [start, end)). The window is split into
// sub-intervals at every candidate boundary strictly inside it, and the active
// winner is picked on each sub-interval with the same precedence as
// matchSubscriptionWithAliases (non-fallback over fallback, highest scope
// score, latest StartDate, lowest ID; promotions: latest start, lowest ID).
// Identical winners on every sub-interval mean a clean match (all empty means
// the plan stays unknown); any winner change flags the window mixed and
// reports each change point once, in chronological order. This catches
// effective plan/promotion transitions even when an older open-ended or
// broader record covers the whole window.
func matchLimitWindowPlan(subs []Subscription, promos []Promotion, acctAliases map[string]string, provider, accountKey, tool, machineID string, winStart, winEnd time.Time, loc *time.Location) windowPlanMatch {
	var m windowPlanMatch
	if loc == nil {
		loc = time.UTC
	}
	if !winEnd.After(winStart) {
		return m
	}
	prov := normalizeForensicProvider(provider)
	if prov == "" {
		return m
	}
	tl := strings.ToLower(strings.TrimSpace(tool))
	mach := strings.TrimSpace(machineID)
	acct := strings.ToLower(strings.TrimSpace(accountKey))
	acctAlias := ""
	if acct != "" && len(acctAliases) > 0 {
		acctAlias = strings.TrimSpace(acctAliases[acct])
	}

	// --- Subscriptions ---
	type subCand struct {
		sub      Subscription
		score    int
		fallback bool
		start    time.Time
		end      time.Time
		hasEnd   bool
	}
	var cands []subCand
	var subBounds []time.Time
	for _, sub := range subs {
		score, isFallback, ok := subscriptionScopeScore(sub, prov, tl, mach, acct, acctAlias)
		if !ok {
			continue
		}
		st, en, hasEnd, ok := subscriptionInstantBounds(sub, loc)
		if !ok {
			continue
		}
		// Keep only candidates overlapping [winStart, winEnd) so expired or
		// future records never shadow active ones; the exact/fallback
		// preference is applied per sub-interval, after this filter.
		if !st.Before(winEnd) || (hasEnd && !en.After(winStart)) {
			continue
		}
		cands = append(cands, subCand{sub: sub, score: score, fallback: isFallback, start: st, end: en, hasEnd: hasEnd})
		subBounds = append(subBounds, st)
		if hasEnd {
			subBounds = append(subBounds, en)
		}
	}
	betterSub := func(c, cur *subCand) bool {
		if c.score != cur.score {
			return c.score > cur.score
		}
		if c.sub.StartDate != cur.sub.StartDate {
			return c.sub.StartDate > cur.sub.StartDate
		}
		return c.sub.ID < cur.sub.ID
	}
	// subWinner returns the active subscription on [a, b), mirroring
	// matchSubscriptionWithAliases precedence.
	subWinner := func(a, b time.Time) *subCand {
		var bestExact, bestFallback *subCand
		for i := range cands {
			c := &cands[i]
			if c.start.After(a) || (c.hasEnd && c.end.Before(b)) {
				continue
			}
			if c.fallback {
				if bestFallback == nil || betterSub(c, bestFallback) {
					bestFallback = c
				}
			} else if bestExact == nil || betterSub(c, bestExact) {
				bestExact = c
			}
		}
		if bestExact != nil {
			return bestExact
		}
		return bestFallback
	}
	subIDs, subLabels, subChanges := walkWinnerChanges(winStart, winEnd, collectBoundaryPoints(winStart, winEnd, subBounds), func(a, b time.Time) (string, string) {
		if w := subWinner(a, b); w != nil {
			return w.sub.ID, w.sub.Label
		}
		return "", ""
	})
	if allSameWinner(subIDs) {
		if subIDs[0] != "" {
			m.hasPlan = true
			m.planID = subIDs[0]
			m.planName = subLabels[0]
		}
	} else {
		m.mixed = true
		parts := make([]string, 0, len(subChanges))
		for _, ch := range subChanges {
			parts = append(parts, fmt.Sprintf("%s (%s → %s)", ch.at.In(loc).Format("2006-01-02"), labelOrUnknown(ch.oldLabel), labelOrUnknown(ch.newLabel)))
		}
		m.reasons = append(m.reasons, "crosses subscription plan boundary at "+strings.Join(parts, ", "))
	}

	// --- Promotions ---
	type promoCand struct {
		promo *Promotion
		start time.Time
		end   time.Time
	}
	var pcands []promoCand
	var promoBounds []time.Time
	for i := range promos {
		p := &promos[i]
		if normalizeForensicProvider(p.Provider) != prov {
			continue
		}
		ps, pe, ok := p.bounds()
		if !ok {
			continue
		}
		if !ps.Before(winEnd) || !pe.After(winStart) {
			continue
		}
		pcands = append(pcands, promoCand{promo: p, start: ps, end: pe})
		promoBounds = append(promoBounds, ps, pe)
	}
	promoWinner := func(a, b time.Time) *promoCand {
		var best *promoCand
		for i := range pcands {
			c := &pcands[i]
			if c.start.After(a) || c.end.Before(b) {
				continue
			}
			if best == nil || c.start.After(best.start) || (c.start.Equal(best.start) && c.promo.ID < best.promo.ID) {
				best = c
			}
		}
		return best
	}
	promoIDs, _, promoChanges := walkWinnerChanges(winStart, winEnd, collectBoundaryPoints(winStart, winEnd, promoBounds), func(a, b time.Time) (string, string) {
		if w := promoWinner(a, b); w != nil {
			return w.promo.ID, w.promo.Label
		}
		return "", ""
	})
	if allSameWinner(promoIDs) {
		if promoIDs[0] != "" {
			for i := range pcands {
				if pcands[i].promo.ID == promoIDs[0] {
					m.promo = pcands[i].promo
					break
				}
			}
		}
	} else {
		m.mixed = true
		parts := make([]string, 0, len(promoChanges))
		for _, ch := range promoChanges {
			parts = append(parts, fmt.Sprintf("%s (%s → %s)", ch.at.UTC().Format(time.RFC3339), labelOrUnknown(ch.oldLabel), labelOrUnknown(ch.newLabel)))
		}
		m.reasons = append(m.reasons, "crosses promotion boundary at "+strings.Join(parts, ", "))
	}
	return m
}

// allSameWinner reports whether every sub-interval winner identity is
// identical. ids always has at least one entry (the window itself).
func allSameWinner(ids []string) bool {
	for _, id := range ids[1:] {
		if id != ids[0] {
			return false
		}
	}
	return true
}

// labelOrUnknown renders an empty winner label as "unknown" for boundary
// reasons, so transitions to or from no matching record stay explicit.
func labelOrUnknown(label string) string {
	if label == "" {
		return "unknown"
	}
	return label
}

// applyWindowPlanMatch stamps the matched plan/promotion identity and mixed
// boundary flag onto a window point. Raw observed and implied values are never
// modified; promotion-adjusted values live in separate optional fields.
func applyWindowPlanMatch(point *LimitWindowPoint, m windowPlanMatch) {
	if m.hasPlan {
		point.PlanID = m.planID
		point.PlanName = m.planName
	}
	if m.promo != nil {
		point.PromotionID = m.promo.ID
		point.PromotionLabel = m.promo.Label
		point.PromotionMultiplier = m.promo.UsageMultiplier
		mult := m.promo.UsageMultiplier
		if mult > 0 && mult != 1 {
			if point.HasAPIUSD && point.ImpliedFull5hUSD > 0 {
				point.AdjustedImpliedFull5hUSD = point.ImpliedFull5hUSD / mult
				point.HasAdjustedImpliedFull5hUSD = true
			}
			if point.ImpliedFull5hTokens > 0 {
				point.AdjustedImpliedFull5hTokens = int64(math.Round(float64(point.ImpliedFull5hTokens) / mult))
				point.HasAdjustedImpliedFull5hTokens = true
			}
		}
	}
	if m.mixed {
		point.MixedBoundary = true
		point.MixedBoundaryReason = strings.Join(m.reasons, "; ")
	}
}

func (s *Store) computeRateLimitForensics(
	ctx context.Context,
	query AnalyticsQuery,
	start, end time.Time,
	loc *time.Location,
	usageByProvider map[string][]forensicUsageSlice,
) *RateLimitForensics {
	where := []string{"1=1"}
	var args []any
	if !start.IsZero() {
		where = append(where, "observed_at >= ?")
		args = append(args, start.UTC().Format(time.RFC3339Nano))
	}
	if !end.IsZero() {
		where = append(where, "observed_at < ?")
		args = append(args, end.UTC().Format(time.RFC3339Nano))
	}
	if m := strings.TrimSpace(query.Machine); m != "" {
		where = append(where, "machine_id = ?")
		args = append(args, m)
	}
	if p := normalizeForensicProvider(query.Provider); p != "" {
		where = append(where, "provider = ?")
		args = append(args, p)
	}
	if tl := strings.ToLower(strings.TrimSpace(query.Tool)); tl != "" {
		where = append(where, "tool = ?")
		args = append(args, tl)
	}

	rows, err := s.readHandle().QueryContext(ctx, `SELECT
observed_at, machine_id, provider, account_key, tool, model, limit_id, plan_type,
primary_window_minutes, primary_used_percent, primary_resets_at,
secondary_window_minutes, secondary_used_percent, secondary_resets_at,
is_hit, hit_window, source
FROM rate_limit_samples
WHERE `+strings.Join(where, " AND ")+`
ORDER BY provider ASC, limit_id ASC, observed_at ASC`, args...)
	if err != nil {
		return nil
	}
	defer rows.Close()

	var samples []rateLimitRow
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
			return nil
		}
		ts, err := timeParse(obsRaw)
		if err != nil {
			continue
		}
		r.observedAt = ts.UTC()
		r.provider = normalizeForensicProvider(r.provider)
		r.isHit = hitInt != 0
		samples = append(samples, r)
	}
	if len(samples) == 0 || rows.Err() != nil {
		return nil
	}

	// Plan/promotion context for window boundary matching. Load failures leave
	// the lists empty so windows keep unknown plans instead of failing.
	subs, _ := s.ListSubscriptions(ctx)
	promos, _ := s.ListPromotions(ctx)
	var acctAliases map[string]string
	if aliases, err := s.DisplayAliases(ctx); err == nil {
		acctAliases = accountAliasLookup(aliases)
	}

	// Ensure per-provider usage slices are sorted chronologically for O(log N) range queries.
	for _, list := range usageByProvider {
		sort.Slice(list, func(i, j int) bool { return list[i].ts.Before(list[j].ts) })
	}

	querySpanUsage := func(provider, accountKey string, from, to time.Time) spanUsageResult {
		if (!start.IsZero() && from.Before(start)) || strings.TrimSpace(query.Model) != "" {
			return s.queryUsageSpanSQL(ctx, provider, accountKey, from, to)
		}
		list := usageByProvider[provider]
		if len(list) == 0 {
			return spanUsageResult{}
		}
		idx := sort.Search(len(list), func(i int) bool { return !list[i].ts.Before(from) })
		res := spanUsageResult{
			modelTok:  make(map[string]int64),
			modelCost: make(map[string]float64),
			modelMix:  make(map[string]TokenMix),
		}
		for i := idx; i < len(list); i++ {
			ev := list[i]
			if ev.ts.After(to) {
				break
			}
			if accountKey != "" && ev.accountKey != "" && !strings.EqualFold(ev.accountKey, accountKey) {
				continue
			}
			res.tokens += ev.tokens
			res.mix.InputTokens += ev.inputTokens
			res.mix.OutputTokens += ev.outputTokens
			res.mix.CacheReadTokens += ev.cacheReadTokens
			res.mix.CacheWriteTokens += ev.cacheWriteTokens
			res.mix.ReasoningTokens += ev.reasoningTokens
			res.mix.TotalTokens += ev.tokens
			if ev.model != "" {
				res.modelTok[ev.model] += ev.tokens
				mm := res.modelMix[ev.model]
				mm.InputTokens += ev.inputTokens
				mm.OutputTokens += ev.outputTokens
				mm.CacheReadTokens += ev.cacheReadTokens
				mm.CacheWriteTokens += ev.cacheWriteTokens
				mm.ReasoningTokens += ev.reasoningTokens
				mm.TotalTokens += ev.tokens
				res.modelMix[ev.model] = mm
			}
			if ev.hasCost {
				res.cost += ev.cost
				res.hasCost = true
				if ev.model != "" {
					res.modelCost[ev.model] += ev.cost
				}
			}
		}
		return res
	}

	type modelBurnAccum struct {
		provider     string
		model        string
		deltaPct     float64
		tokens       int64
		inputTok     int64
		outputTok    int64
		cacheReadTok int64
		costUSD      float64
		hasCost      bool
		windows      int
		basis        string
	}
	modelBurns := make(map[string]*modelBurnAccum)
	addModelBurn := func(provider, model string, deltaPct float64, tokens int64, mix TokenMix, cost float64, hasCost bool, basis string) {
		if model == "" || model == "unknown" || strings.HasPrefix(model, "<") || deltaPct <= 0 || tokens <= 0 {
			return
		}
		key := provider + "\x1f" + model
		mb := modelBurns[key]
		if mb == nil {
			mb = &modelBurnAccum{provider: provider, model: model, basis: basis}
			modelBurns[key] = mb
		}
		mb.deltaPct += deltaPct
		mb.tokens += tokens
		mb.inputTok += mix.InputTokens
		mb.outputTok += mix.OutputTokens
		mb.cacheReadTok += mix.CacheReadTokens
		if hasCost && cost > 0 {
			mb.costUSD += cost
			mb.hasCost = true
		}
		mb.windows++
	}

	type provSummaryAccum struct {
		provider              string
		planType              string
		observedWindows       int
		observedWeeklyWindows int
		hits5h                int
		hitsWeekly            int
		api5hVals             []float64
		tok5hVals             []int64
		weeklyShares          []float64
		weeklyAPIVals         []float64
		acctAPI5h             map[string][]float64
		acctAPI7d             map[string][]float64
		basis                 string
	}
	provSummaries := make(map[string]*provSummaryAccum)
	ensureProv := func(prov, basis string) *provSummaryAccum {
		ps := provSummaries[prov]
		if ps == nil {
			ps = &provSummaryAccum{
				provider:  prov,
				basis:     basis,
				acctAPI5h: make(map[string][]float64),
				acctAPI7d: make(map[string][]float64),
			}
			provSummaries[prov] = ps
		}
		return ps
	}

	var windows []LimitWindowPoint
	var weeklyWindows []LimitWindowPoint
	var weeklyOnlySpans []RegimeBand

	// --- A. Continuous rolling telemetry (Codex / OpenAI & Antigravity CLI / Google) ---
	type codexCluster struct {
		provider        string
		accountKey      string
		limitID         string
		planType        string
		anchor          int64
		isHighPrecision bool
		samples         []rateLimitRow
	}
	type codexWeeklyObs struct {
		observedAt      time.Time
		provider        string
		accountKey      string
		machineID       string
		tool            string
		limitID         string
		planType        string
		winMins         int
		usedPct         float64
		resetAt         int64
		isWeeklyOnly    bool
		isHighPrecision bool
	}
	var codexSamples []rateLimitRow
	var codexWeeklySamples []codexWeeklyObs
	var hitOnlySamples []rateLimitRow
	for _, r := range samples {
		if r.source == "claude-transcript" || r.source == "antigravity-log" || (r.provider == "anthropic" && r.isHit && r.source != "claude-statusline") {
			hitOnlySamples = append(hitOnlySamples, r)
			continue
		}
		isHighPrec := isHighPrecisionRateLimitSource(r.source)
		if r.pWin >= 60 && r.pWin < 10000 && r.pPct.Valid && r.pResets.Valid && r.pResets.Int64 > 0 {
			codexSamples = append(codexSamples, r)
		}
		// Collect weekly (~7d = 10000..10200 min) observations from BOTH weekly-only
		// primary windows (e.g. Jul 12 – Aug 17 Plus weekly-only regime) and secondary
		// weekly windows alongside 5h windows.
		if r.pWin >= 10000 && r.pWin <= 10200 && r.pPct.Valid && r.pResets.Valid && r.pResets.Int64 > 0 {
			codexWeeklySamples = append(codexWeeklySamples, codexWeeklyObs{
				observedAt:      r.observedAt,
				provider:        r.provider,
				accountKey:      r.accountKey,
				machineID:       r.machineID,
				tool:            r.tool,
				limitID:         r.limitID,
				planType:        r.planType,
				winMins:         r.pWin,
				usedPct:         r.pPct.Float64,
				resetAt:         r.pResets.Int64,
				isWeeklyOnly:    r.sWin == 0,
				isHighPrecision: isHighPrec,
			})
		} else if r.sWin >= 10000 && r.sWin <= 10200 && r.sPct.Valid && r.sResets.Valid && r.sResets.Int64 > 0 {
			codexWeeklySamples = append(codexWeeklySamples, codexWeeklyObs{
				observedAt:      r.observedAt,
				provider:        r.provider,
				accountKey:      r.accountKey,
				machineID:       r.machineID,
				tool:            r.tool,
				limitID:         r.limitID,
				planType:        r.planType,
				winMins:         r.sWin,
				usedPct:         r.sPct.Float64,
				resetAt:         r.sResets.Int64,
				isWeeklyOnly:    false,
				isHighPrecision: isHighPrec,
			})
		}
	}

	// Track distinct weekly hits & continuous reset clusters across providers so
	// hit-only log records never double-count windows already observed continuously.
	weeklyHitClusters := make(map[string][]int64)
	continuous5hResets := make(map[string][]int64)
	continuous7dResets := make(map[string][]int64)

	if len(codexSamples) > 0 {
		// Group by (provider, accountKey, limitID) and cluster primary_resets_at within 120s.
		sort.Slice(codexSamples, func(i, j int) bool {
			if codexSamples[i].provider != codexSamples[j].provider {
				return codexSamples[i].provider < codexSamples[j].provider
			}
			if codexSamples[i].accountKey != codexSamples[j].accountKey {
				return codexSamples[i].accountKey < codexSamples[j].accountKey
			}
			if codexSamples[i].limitID != codexSamples[j].limitID {
				return codexSamples[i].limitID < codexSamples[j].limitID
			}
			if codexSamples[i].pResets.Int64 != codexSamples[j].pResets.Int64 {
				return codexSamples[i].pResets.Int64 < codexSamples[j].pResets.Int64
			}
			return codexSamples[i].observedAt.Before(codexSamples[j].observedAt)
		})

		var clusters []*codexCluster
		for _, r := range codexSamples {
			if len(clusters) > 0 {
				last := clusters[len(clusters)-1]
				if last.provider == r.provider && last.accountKey == r.accountKey && last.limitID == r.limitID && absInt64(r.pResets.Int64-last.anchor) <= 120 {
					last.samples = append(last.samples, r)
					if last.planType == "" && r.planType != "" {
						last.planType = r.planType
					}
					if isHighPrecisionRateLimitSource(r.source) {
						last.isHighPrecision = true
					}
					continue
				}
			}
			clusters = append(clusters, &codexCluster{
				provider:        r.provider,
				accountKey:      r.accountKey,
				limitID:         r.limitID,
				planType:        r.planType,
				anchor:          r.pResets.Int64,
				isHighPrecision: isHighPrecisionRateLimitSource(r.source),
				samples:         []rateLimitRow{r},
			})
		}

		for _, cl := range clusters {
			sort.Slice(cl.samples, func(i, j int) bool { return cl.samples[i].observedAt.Before(cl.samples[j].observedAt) })
			ps := ensureProv(cl.provider, "Continuous 5h & weekly % telemetry")
			if cl.planType != "" {
				ps.planType = cl.planType
			}

			firstObs := cl.samples[0].observedAt
			lastObs := cl.samples[len(cl.samples)-1].observedAt
			pMin, pMax := 999.0, -1.0
			sMin, sMax := 999.0, -1.0
			var sAnchor int64
			sameWeekly := true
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
					if sAnchor == 0 {
						sAnchor = smp.sResets.Int64
					} else if absInt64(smp.sResets.Int64-sAnchor) > 180 {
						sameWeekly = false
					}
					if smp.sPct.Float64 < sMin {
						sMin = smp.sPct.Float64
					}
					if smp.sPct.Float64 > sMax {
						sMax = smp.sPct.Float64
					}
					if smp.sPct.Float64 >= 99.0 || (smp.isHit && smp.hitWindow == "weekly") {
						addUniqueResetCluster(weeklyHitClusters, cl.provider, smp.sResets.Int64, 600)
					}
				}
			}

			if hasHit5h {
				ps.hits5h++
			}
			deltaP := pMax - pMin
			deltaS := 0.0
			if sameWeekly && sAnchor > 0 && sMax >= sMin {
				deltaS = sMax - sMin
			}

			// Determine the matching usage span and effective % consumed in that span.
			winStart := time.Unix(cl.anchor, 0).UTC().Add(-time.Duration(cl.samples[0].pWin) * time.Minute)
			var spanFrom time.Time
			var effectivePct float64
			minDeltaP := 10.0
			if cl.isHighPrecision {
				minDeltaP = 5.0
			}
			if pMin <= 10.0 && pMax >= 10.0 {
				// Window started cleanly near 0%: all events from window start through lastObs explain pMax%.
				spanFrom = winStart.Add(-5 * time.Second)
				effectivePct = pMax
			} else if deltaP >= minDeltaP {
				// Partial mid-window observation: events after firstObs explain deltaP%.
				spanFrom = firstObs.Add(time.Second)
				effectivePct = deltaP
			} else if (hasHit5h && pMax >= 99.0) || (cl.isHighPrecision && pMax >= 15.0) {
				// Single-point hit boundary or initial mid-window high-precision CLI snapshot:
				// reconstruct the full observed span from window start through lastObs.
				spanFrom = winStart.Add(-5 * time.Second)
				effectivePct = pMax
			}
			spanTo := lastObs.Add(90 * time.Second)

			if effectivePct >= minDeltaP {
				spanRes := querySpanUsage(cl.provider, cl.accountKey, spanFrom, spanTo)
				winTok, winCost, hasCost, modelTok, modelCost := spanRes.tokens, spanRes.cost, spanRes.hasCost, spanRes.modelTok, spanRes.modelCost
				primaryModel, topTokShare := dominantModel(modelTok, winTok)

				var weeklyShare float64
				hasWeeklyShare := false
				minShareDelta := 15.0
				if cl.isHighPrecision {
					minShareDelta = 5.0
				}
				if deltaP >= minShareDelta && sameWeekly && deltaS > 0 {
					weeklyShare = (deltaS / deltaP) * 100.0
					if weeklyShare > 0 && weeklyShare <= 100.0 {
						hasWeeklyShare = true
						ps.weeklyShares = append(ps.weeklyShares, weeklyShare)
					}
				}

				if winTok > 0 {
					addUniqueResetCluster(continuous5hResets, cl.provider+"\x1f"+cl.accountKey, cl.anchor, 300)
					ps.observedWindows++
					wm := matchLimitWindowPlan(subs, promos, acctAliases, cl.provider, cl.accountKey, cl.samples[0].tool, cl.samples[0].machineID, lastObs.Add(-5*time.Hour), lastObs, loc)
					impliedTok := int64(math.Round(float64(winTok) / (effectivePct / 100.0)))
					if !wm.mixed {
						ps.tok5hVals = append(ps.tok5hVals, impliedTok)
					}

					impliedUSD := 0.0
					if hasCost && winCost > 0 {
						impliedUSD = winCost / (effectivePct / 100.0)
						if !wm.mixed {
							ps.api5hVals = append(ps.api5hVals, impliedUSD)
						}
						ps.acctAPI5h[cl.accountKey] = append(ps.acctAPI5h[cl.accountKey], impliedUSD)
					}
					// Only add to the timeline when we have >=15% signal (or >=5% high-precision or full hit).
					if effectivePct >= 15.0 || (cl.isHighPrecision && effectivePct >= 5.0) || hasHit5h {
						obsLocal := lastObs.In(loc)
						point := LimitWindowPoint{
							Timestamp:           lastObs,
							Date:                obsLocal.Format("2006-01-02"),
							Label:               obsLocal.Format("Jan 2 · 15:04"),
							Provider:            cl.provider,
							PlanType:            cl.planType,
							AccountKey:          cl.accountKey,
							PrimaryModel:        primaryModel,
							PrimaryModelShare:   topTokShare,
							DeltaPrimaryPct:     effectivePct,
							EndPrimaryPct:       pMax,
							DeltaWeeklyPct:      deltaS,
							WeeklySharePct:      weeklyShare,
							HasWeeklyShare:      hasWeeklyShare,
							ObservedTokens:      winTok,
							ImpliedFull5hTokens: impliedTok,
							ObservedAPIUSD:      winCost,
							ImpliedFull5hUSD:    impliedUSD,
							HasAPIUSD:           hasCost && winCost > 0,
							IsFullHit:           hasHit5h,
						}
						applyWindowPlanMatch(&point, wm)
						windows = append(windows, point)
					}

					// Pure single-model 5h window attribution (>=85% of tokens from one model).
					if primaryModel != "" && topTokShare >= 0.85 {
						mCost := modelCost[primaryModel]
						addModelBurn(cl.provider, primaryModel, effectivePct*topTokShare, modelTok[primaryModel], spanRes.modelMix[primaryModel], mCost, mCost > 0, "Single-model 5h windows")
					} else if cl.isHighPrecision {
						// High-precision CLI polls don't carry a model field; infer pure single-model
						// intervals directly from usage_events between consecutive snapshots.
						for i := 1; i < len(cl.samples); i++ {
							prev, cur := cl.samples[i-1], cl.samples[i]
							if !prev.pPct.Valid || !cur.pPct.Valid {
								continue
							}
							segDP := cur.pPct.Float64 - prev.pPct.Float64
							if segDP >= 2.0 {
								sRes := querySpanUsage(cl.provider, cl.accountKey, prev.observedAt.Add(time.Second), cur.observedAt.Add(30*time.Second))
								dom, share := dominantModel(sRes.modelTok, sRes.tokens)
								if dom != "" && share >= 0.85 {
									mc := sRes.modelCost[dom]
									addModelBurn(cl.provider, dom, segDP*share, sRes.modelTok[dom], sRes.modelMix[dom], mc, sRes.hasCost && mc > 0, "Single-model intervals")
								}
							}
						}
					} else {
						// For mixed-model windows, look at contiguous single-model sample segments.
						segStart := 0
						for i := 1; i < len(cl.samples); i++ {
							sameModel := cl.samples[i].model != "" && cl.samples[i].model == cl.samples[segStart].model
							isLast := i == len(cl.samples)-1
							if !sameModel || isLast {
								endIdx := i - 1
								if sameModel && isLast {
									endIdx = i
								}
								if endIdx > segStart && cl.samples[segStart].model != "" && cl.samples[segStart].pPct.Valid && cl.samples[endIdx].pPct.Valid {
									segDP := cl.samples[endIdx].pPct.Float64 - cl.samples[segStart].pPct.Float64
									if segDP >= 3.0 {
										sRes := querySpanUsage(cl.provider, cl.accountKey, cl.samples[segStart].observedAt.Add(time.Second), cl.samples[endIdx].observedAt.Add(30*time.Second))
										dom, share := dominantModel(sRes.modelTok, sRes.tokens)
										if dom != "" && share >= 0.85 {
											mc := sRes.modelCost[dom]
											addModelBurn(cl.provider, dom, segDP*share, sRes.modelTok[dom], sRes.modelMix[dom], mc, sRes.hasCost && mc > 0, "Single-model segments")
										}
									}
								}
								segStart = i
							}
						}
					}
				}
			}
		}
	}

	// --- A2. Continuous 7-day weekly rolling windows (both 5h+7d secondary & weekly-only primary) ---
	if len(codexWeeklySamples) > 0 {
		sort.Slice(codexWeeklySamples, func(i, j int) bool {
			if codexWeeklySamples[i].provider != codexWeeklySamples[j].provider {
				return codexWeeklySamples[i].provider < codexWeeklySamples[j].provider
			}
			if codexWeeklySamples[i].accountKey != codexWeeklySamples[j].accountKey {
				return codexWeeklySamples[i].accountKey < codexWeeklySamples[j].accountKey
			}
			if codexWeeklySamples[i].limitID != codexWeeklySamples[j].limitID {
				return codexWeeklySamples[i].limitID < codexWeeklySamples[j].limitID
			}
			if codexWeeklySamples[i].resetAt != codexWeeklySamples[j].resetAt {
				return codexWeeklySamples[i].resetAt < codexWeeklySamples[j].resetAt
			}
			return codexWeeklySamples[i].observedAt.Before(codexWeeklySamples[j].observedAt)
		})

		type weeklyCluster struct {
			provider        string
			accountKey      string
			limitID         string
			planType        string
			anchor          int64
			isWeeklyOnly    bool
			isHighPrecision bool
			obs             []codexWeeklyObs
		}
		var wClusters []*weeklyCluster
		for _, r := range codexWeeklySamples {
			if len(wClusters) > 0 {
				last := wClusters[len(wClusters)-1]
				if last.provider == r.provider && last.accountKey == r.accountKey && last.limitID == r.limitID && absInt64(r.resetAt-last.anchor) <= 600 {
					last.obs = append(last.obs, r)
					if last.planType == "" && r.planType != "" {
						last.planType = r.planType
					}
					if r.isWeeklyOnly {
						last.isWeeklyOnly = true
					}
					if r.isHighPrecision {
						last.isHighPrecision = true
					}
					continue
				}
			}
			wClusters = append(wClusters, &weeklyCluster{
				provider:        r.provider,
				accountKey:      r.accountKey,
				limitID:         r.limitID,
				planType:        r.planType,
				anchor:          r.resetAt,
				isWeeklyOnly:    r.isWeeklyOnly,
				isHighPrecision: r.isHighPrecision,
				obs:             []codexWeeklyObs{r},
			})
		}

		type woSpan struct {
			provider string
			start    time.Time
			end      time.Time
		}
		var rawWeeklyOnlySpans []woSpan

		for _, cl := range wClusters {
			sort.Slice(cl.obs, func(i, j int) bool { return cl.obs[i].observedAt.Before(cl.obs[j].observedAt) })
			ps := ensureProv(cl.provider, "Continuous 5h & weekly % telemetry")
			if cl.planType != "" && ps.planType == "" {
				ps.planType = cl.planType
			}
			firstObs := cl.obs[0].observedAt
			lastObs := cl.obs[len(cl.obs)-1].observedAt
			if cl.isWeeklyOnly {
				rawWeeklyOnlySpans = append(rawWeeklyOnlySpans, woSpan{provider: cl.provider, start: firstObs, end: lastObs})
			}

			wMin, wMax := 999.0, -1.0
			hasHit7d := false
			for _, o := range cl.obs {
				if o.usedPct < wMin {
					wMin = o.usedPct
				}
				if o.usedPct > wMax {
					wMax = o.usedPct
				}
				if o.usedPct >= 99.0 {
					hasHit7d = true
				}
			}
			if hasHit7d {
				addUniqueResetCluster(weeklyHitClusters, cl.provider, cl.anchor, 600)
			}

			deltaW := wMax - wMin
			winStart := time.Unix(cl.anchor, 0).UTC().Add(-time.Duration(cl.obs[0].winMins) * time.Minute)
			var spanFrom time.Time
			var effectivePct float64
			minDeltaW := 15.0
			if cl.isHighPrecision {
				minDeltaW = 5.0
			}
			if wMin <= 10.0 && wMax >= 15.0 {
				spanFrom = winStart.Add(-60 * time.Second)
				effectivePct = wMax
			} else if deltaW >= minDeltaW {
				spanFrom = firstObs.Add(time.Second)
				effectivePct = deltaW
			} else if (hasHit7d && wMax >= 99.0) || (cl.isHighPrecision && wMax >= 15.0) {
				spanFrom = winStart.Add(-60 * time.Second)
				effectivePct = wMax
			}
			if effectivePct < minDeltaW {
				continue
			}

			spanRes := querySpanUsage(cl.provider, cl.accountKey, spanFrom, lastObs.Add(90*time.Second))
			winTok, winCost, hasCost, modelTok := spanRes.tokens, spanRes.cost, spanRes.hasCost, spanRes.modelTok
			if winTok <= 0 {
				continue
			}
			addUniqueResetCluster(continuous7dResets, cl.provider+"\x1f"+cl.accountKey, cl.anchor, 900)
			ps.observedWeeklyWindows++
			wm := matchLimitWindowPlan(subs, promos, acctAliases, cl.provider, cl.accountKey, cl.obs[0].tool, cl.obs[0].machineID, lastObs.Add(-7*24*time.Hour), lastObs, loc)
			primaryModel, primaryModelShare := dominantModel(modelTok, winTok)
			impliedTok := int64(math.Round(float64(winTok) / (effectivePct / 100.0)))
			impliedUSD := 0.0
			if hasCost && winCost > 0 {
				impliedUSD = winCost / (effectivePct / 100.0)
				if !wm.mixed {
					ps.weeklyAPIVals = append(ps.weeklyAPIVals, impliedUSD)
				}
				ps.acctAPI7d[cl.accountKey] = append(ps.acctAPI7d[cl.accountKey], impliedUSD)
			}
			obsLocal := lastObs.In(loc)
			point := LimitWindowPoint{
				Timestamp:           lastObs,
				Date:                obsLocal.Format("2006-01-02"),
				Label:               obsLocal.Format("Jan 2 · 15:04"),
				Provider:            cl.provider,
				PlanType:            cl.planType,
				AccountKey:          cl.accountKey,
				PrimaryModel:        primaryModel,
				PrimaryModelShare:   primaryModelShare,
				DeltaPrimaryPct:     effectivePct,
				EndPrimaryPct:       wMax,
				ObservedTokens:      winTok,
				ImpliedFull5hTokens: impliedTok,
				ObservedAPIUSD:      winCost,
				ImpliedFull5hUSD:    impliedUSD,
				HasAPIUSD:           hasCost && winCost > 0,
				IsFullHit:           hasHit7d,
			}
			applyWindowPlanMatch(&point, wm)
			weeklyWindows = append(weeklyWindows, point)
		}

		// Merge contiguous weekly-only spans (>= 2 days total, within 10d gap) into RegimeBands.
		sort.Slice(rawWeeklyOnlySpans, func(i, j int) bool {
			if rawWeeklyOnlySpans[i].provider != rawWeeklyOnlySpans[j].provider {
				return rawWeeklyOnlySpans[i].provider < rawWeeklyOnlySpans[j].provider
			}
			return rawWeeklyOnlySpans[i].start.Before(rawWeeklyOnlySpans[j].start)
		})
		for _, sp := range rawWeeklyOnlySpans {
			if len(weeklyOnlySpans) > 0 {
				last := &weeklyOnlySpans[len(weeklyOnlySpans)-1]
				if last.Provider == sp.provider && sp.start.Sub(last.End) <= 10*24*time.Hour {
					if sp.end.After(last.End) {
						last.End = sp.end
					}
					continue
				}
			}
			weeklyOnlySpans = append(weeklyOnlySpans, RegimeBand{
				Provider: sp.provider,
				Label:    "Weekly-only quota (no 5h limit)",
				Start:    sp.start,
				End:      sp.end,
			})
		}
		filteredBands := weeklyOnlySpans[:0]
		for _, b := range weeklyOnlySpans {
			if b.End.Sub(b.Start) >= 2*24*time.Hour {
				b.StartUnix = b.Start.Unix()
				b.EndUnix = b.End.Unix()
				b.StartLabel = b.Start.In(loc).Format("Jan 2")
				b.EndLabel = b.End.In(loc).Format("Jan 2")
				filteredBands = append(filteredBands, b)
			}
		}
		weeklyOnlySpans = filteredBands
	}

	for prov, resets := range weeklyHitClusters {
		if ps := provSummaries[prov]; ps != nil {
			ps.hitsWeekly += len(resets)
		}
	}

	// --- B. Hit-boundary reconstruction (Claude Code / Anthropic & Antigravity CLI logs / Google) ---
	if len(hitOnlySamples) > 0 {
		// Deduplicate clustered 5h and weekly hits across machines for the same provider+account+reset.
		type boundaryHit struct {
			sample rateLimitRow
			reset  int64
		}
		var hits5h []boundaryHit
		var hits7d []boundaryHit
		for _, r := range hitOnlySamples {
			if r.hitWindow == "5h" && r.pResets.Valid && r.pResets.Int64 > 0 {
				merged := false
				for i := range hits5h {
					if hits5h[i].sample.provider == r.provider && hits5h[i].sample.accountKey == r.accountKey && absInt64(hits5h[i].reset-r.pResets.Int64) <= 180 {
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
					if hits7d[i].sample.provider == r.provider && hits7d[i].sample.accountKey == r.accountKey && absInt64(hits7d[i].reset-r.sResets.Int64) <= 600 {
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
			prov := h.sample.provider
			if hasResetCluster(continuous5hResets, prov+"\x1f"+h.sample.accountKey, h.reset, 300) {
				continue
			}
			ps := ensureProv(prov, "Reconstructed from limit-hit boundaries")
			if h.sample.planType != "" && ps.planType == "" {
				ps.planType = h.sample.planType
			}
			ps.hits5h++
			winStart := time.Unix(h.reset, 0).UTC().Add(-5 * time.Hour)
			winEnd := h.sample.observedAt.Add(30 * time.Second)
			if winEnd.Before(winStart) {
				continue
			}
			spanRes := querySpanUsage(prov, h.sample.accountKey, winStart, winEnd)
			winTok, winCost, hasCost, modelTok, modelCost := spanRes.tokens, spanRes.cost, spanRes.hasCost, spanRes.modelTok, spanRes.modelCost
			if winTok <= 0 {
				continue
			}
			ps.observedWindows++
			wm := matchLimitWindowPlan(subs, promos, acctAliases, prov, h.sample.accountKey, h.sample.tool, h.sample.machineID, h.sample.observedAt.Add(-5*time.Hour), h.sample.observedAt, loc)
			if !wm.mixed {
				ps.tok5hVals = append(ps.tok5hVals, winTok)
			}
			if hasCost && winCost > 0 {
				if !wm.mixed {
					ps.api5hVals = append(ps.api5hVals, winCost)
				}
				ps.acctAPI5h[h.sample.accountKey] = append(ps.acctAPI5h[h.sample.accountKey], winCost)
			}
			domModel, domTokShare := dominantModel(modelTok, winTok)
			if hasCost && winCost > 0 {
				if cm, cs := dominantModelFloat(modelCost, winCost); cm != "" && cs >= 0.80 {
					domModel = cm
					domTokShare = cs
				}
			}
			obsLocal := h.sample.observedAt.In(loc)
			point := LimitWindowPoint{
				Timestamp:           h.sample.observedAt,
				Date:                obsLocal.Format("2006-01-02"),
				Label:               obsLocal.Format("Jan 2 · 15:04"),
				Provider:            prov,
				PlanType:            h.sample.planType,
				AccountKey:          h.sample.accountKey,
				PrimaryModel:        domModel,
				PrimaryModelShare:   domTokShare,
				DeltaPrimaryPct:     100.0,
				EndPrimaryPct:       100.0,
				ObservedTokens:      winTok,
				ImpliedFull5hTokens: winTok,
				ObservedAPIUSD:      winCost,
				ImpliedFull5hUSD:    winCost,
				HasAPIUSD:           hasCost && winCost > 0,
				IsFullHit:           true,
			}
			applyWindowPlanMatch(&point, wm)
			windows = append(windows, point)
			if domModel != "" && domTokShare >= 0.80 && modelTok[domModel] > 0 {
				mc := modelCost[domModel]
				addModelBurn(prov, domModel, 100.0*domTokShare, modelTok[domModel], spanRes.modelMix[domModel], mc, hasCost && mc > 0, "Dominant-model 5h hits")
			}
		}

		for _, h := range hits7d {
			prov := h.sample.provider
			if hasResetCluster(continuous7dResets, prov+"\x1f"+h.sample.accountKey, h.reset, 900) {
				continue
			}
			ps := ensureProv(prov, "Reconstructed from limit-hit boundaries")
			if h.sample.planType != "" && ps.planType == "" {
				ps.planType = h.sample.planType
			}
			ps.hitsWeekly++
			winStart := time.Unix(h.reset, 0).UTC().Add(-7 * 24 * time.Hour)
			winEnd := h.sample.observedAt.Add(30 * time.Second)
			if winEnd.Before(winStart) {
				continue
			}
			spanRes := querySpanUsage(prov, h.sample.accountKey, winStart, winEnd)
			winTok, winCost, hasCost, modelTok, modelCost := spanRes.tokens, spanRes.cost, spanRes.hasCost, spanRes.modelTok, spanRes.modelCost
			if winTok <= 0 {
				continue
			}
			ps.observedWeeklyWindows++
			wm := matchLimitWindowPlan(subs, promos, acctAliases, prov, h.sample.accountKey, h.sample.tool, h.sample.machineID, h.sample.observedAt.Add(-7*24*time.Hour), h.sample.observedAt, loc)
			if hasCost && winCost > 0 {
				if !wm.mixed {
					ps.weeklyAPIVals = append(ps.weeklyAPIVals, winCost)
				}
				ps.acctAPI7d[h.sample.accountKey] = append(ps.acctAPI7d[h.sample.accountKey], winCost)
			}
			domModel, domTokShare := dominantModel(modelTok, winTok)
			if hasCost && winCost > 0 {
				if cm, cs := dominantModelFloat(modelCost, winCost); cm != "" && cs >= 0.80 {
					domModel = cm
					domTokShare = cs
				}
			}
			obsLocal := h.sample.observedAt.In(loc)
			point := LimitWindowPoint{
				Timestamp:           h.sample.observedAt,
				Date:                obsLocal.Format("2006-01-02"),
				Label:               obsLocal.Format("Jan 2 · 15:04"),
				Provider:            prov,
				PlanType:            h.sample.planType,
				AccountKey:          h.sample.accountKey,
				PrimaryModel:        domModel,
				PrimaryModelShare:   domTokShare,
				DeltaPrimaryPct:     100.0,
				EndPrimaryPct:       100.0,
				ObservedTokens:      winTok,
				ImpliedFull5hTokens: winTok,
				ObservedAPIUSD:      winCost,
				ImpliedFull5hUSD:    winCost,
				HasAPIUSD:           hasCost && winCost > 0,
				IsFullHit:           true,
			}
			applyWindowPlanMatch(&point, wm)
			weeklyWindows = append(weeklyWindows, point)
		}
	}

	if len(provSummaries) == 0 {
		return nil
	}

	// Finalize ProviderLimitSummary list.
	providers := make([]ProviderLimitSummary, 0, len(provSummaries))
	totalHits5h := 0
	totalHits7d := 0
	for _, ps := range provSummaries {
		totalHits5h += ps.hits5h
		totalHits7d += ps.hitsWeekly
		summary := ProviderLimitSummary{
			Provider:              ps.provider,
			PlanType:              ps.planType,
			ObservedWindows:       ps.observedWindows,
			ObservedWeeklyWindows: ps.observedWeeklyWindows,
			Hits5h:                ps.hits5h,
			HitsWeekly:            ps.hitsWeekly,
			Basis:                 ps.basis,
		}
		if len(ps.api5hVals) > 0 {
			summary.Median5hAPIUSD = medianFloat64(ps.api5hVals)
			summary.Has5hAPIUSD = true
		}
		if len(ps.tok5hVals) > 0 {
			summary.Median5hTokens = medianInt64(ps.tok5hVals)
		}
		if len(ps.weeklyAPIVals) > 0 {
			summary.MedianWeeklyAPIUSD = medianFloat64(ps.weeklyAPIVals)
			summary.HasWeeklyAPIUSD = true
		}
		if len(ps.weeklyShares) > 0 {
			summary.WeeklySharePer5hPct = medianFloat64(ps.weeklyShares)
			summary.HasWeeklyShare = true
			if summary.WeeklySharePer5hPct > 0 {
				summary.BurstsPerWeek = 100.0 / summary.WeeklySharePer5hPct
			}
		} else {
			// Compute 5h / 7d ratio per account first so multi-tier accounts under
			// the same provider (e.g. AI Pro vs AI Ultra) never cross-divide.
			var perAcctRatios []float64
			for acct, vals5h := range ps.acctAPI5h {
				vals7d := ps.acctAPI7d[acct]
				if len(vals5h) == 0 || len(vals7d) == 0 {
					continue
				}
				m5 := medianFloat64(vals5h)
				m7 := medianFloat64(vals7d)
				if m5 > 0 && m7 > 0 {
					r := (m5 / m7) * 100.0
					if r > 0 && r <= 100.0 {
						perAcctRatios = append(perAcctRatios, r)
					}
				}
			}
			if len(perAcctRatios) > 0 {
				ratio := medianFloat64(perAcctRatios)
				summary.WeeklySharePer5hPct = ratio
				summary.HasWeeklyShare = true
				summary.BurstsPerWeek = 100.0 / ratio
			} else if summary.Has5hAPIUSD && summary.HasWeeklyAPIUSD && summary.MedianWeeklyAPIUSD > 0 {
				ratio := (summary.Median5hAPIUSD / summary.MedianWeeklyAPIUSD) * 100.0
				if ratio > 0 && ratio <= 100.0 {
					summary.WeeklySharePer5hPct = ratio
					summary.HasWeeklyShare = true
					summary.BurstsPerWeek = 100.0 / ratio
				}
			}
		}
		providers = append(providers, summary)
	}
	sort.Slice(providers, func(i, j int) bool {
		if providers[i].ObservedWindows != providers[j].ObservedWindows {
			return providers[i].ObservedWindows > providers[j].ObservedWindows
		}
		return providers[i].Provider < providers[j].Provider
	})

	sort.Slice(windows, func(i, j int) bool {
		if !windows[i].Timestamp.Equal(windows[j].Timestamp) {
			return windows[i].Timestamp.Before(windows[j].Timestamp)
		}
		return windows[i].Provider < windows[j].Provider
	})
	sort.Slice(weeklyWindows, func(i, j int) bool {
		if !weeklyWindows[i].Timestamp.Equal(weeklyWindows[j].Timestamp) {
			return weeklyWindows[i].Timestamp.Before(weeklyWindows[j].Timestamp)
		}
		return weeklyWindows[i].Provider < weeklyWindows[j].Provider
	})

	// Finalize ModelQuotaBurnRow list and compute relative burn per provider.
	modelFilter := strings.ToLower(strings.TrimSpace(query.Model))
	minPctPerMByProv := make(map[string]float64)
	rawModels := make([]ModelQuotaBurnRow, 0, len(modelBurns))
	for _, mb := range modelBurns {
		if mb.deltaPct < 3.0 || mb.tokens <= 0 {
			continue
		}
		if modelFilter != "" && !strings.EqualFold(mb.model, modelFilter) {
			continue
		}
		pctPerM := mb.deltaPct / (float64(mb.tokens) / 1_000_000.0)
		tokFull := int64(math.Round(float64(mb.tokens) / (mb.deltaPct / 100.0)))
		row := ModelQuotaBurnRow{
			Provider:            mb.provider,
			Model:               mb.model,
			PctPerMillionTokens: pctPerM,
			TokensPerFull5h:     tokFull,
			ObservedDeltaPct:    mb.deltaPct,
			ObservedTokens:      mb.tokens,
			WindowCount:         mb.windows,
			Basis:               mb.basis,
		}
		if mb.inputTok > 0 {
			row.InputPerFull5h = int64(math.Round(float64(mb.inputTok) / (mb.deltaPct / 100.0)))
			row.InputPer1Pct5h = int64(math.Round(float64(mb.inputTok) / mb.deltaPct))
		}
		if mb.outputTok > 0 {
			row.OutputPerFull5h = int64(math.Round(float64(mb.outputTok) / (mb.deltaPct / 100.0)))
			row.OutputPer1Pct5h = int64(math.Round(float64(mb.outputTok) / mb.deltaPct))
		}
		if mb.cacheReadTok > 0 {
			row.CacheReadPerFull5h = int64(math.Round(float64(mb.cacheReadTok) / (mb.deltaPct / 100.0)))
		}
		if mb.hasCost && mb.costUSD > 0 {
			row.PctPerAPIUSD = mb.deltaPct / mb.costUSD
			row.APIUSDPerFull5h = mb.costUSD / (mb.deltaPct / 100.0)
			row.HasAPIUSD = true
		}
		if curMin, ok := minPctPerMByProv[mb.provider]; !ok || pctPerM < curMin {
			minPctPerMByProv[mb.provider] = pctPerM
		}
		rawModels = append(rawModels, row)
	}
	for i := range rawModels {
		base := minPctPerMByProv[rawModels[i].Provider]
		if base > 0 {
			rawModels[i].RelativeBurn = rawModels[i].PctPerMillionTokens / base
		} else {
			rawModels[i].RelativeBurn = 1.0
		}
	}
	sort.Slice(rawModels, func(i, j int) bool {
		if rawModels[i].Provider != rawModels[j].Provider {
			return rawModels[i].Provider < rawModels[j].Provider
		}
		if rawModels[i].PctPerMillionTokens != rawModels[j].PctPerMillionTokens {
			return rawModels[i].PctPerMillionTokens > rawModels[j].PctPerMillionTokens
		}
		return rawModels[i].Model < rawModels[j].Model
	})
	if len(rawModels) > 12 {
		rawModels = rawModels[:12]
	}

	capGroups := computeCapGroups(windows, weeklyWindows)

	// Flag provider summaries whose legacy medians blend multiple cap groups,
	// so the UI never presents a blended provider median as a single plan's cap.
	// Each LimitCapGroup has a unique cohort key, so counting rows per provider
	// is sufficient — this catches groups split across 5h-only and weekly-only
	// windows as well as groups sharing the same window type.
	for i := range providers {
		groupCount := 0
		for _, g := range capGroups {
			if g.Provider == providers[i].Provider {
				groupCount++
			}
		}
		providers[i].BlendsGroups = groupCount > 1
	}

	if len(windows) == 0 && len(weeklyWindows) == 0 && len(rawModels) == 0 && totalHits5h == 0 && totalHits7d == 0 {
		return nil
	}
	return &RateLimitForensics{
		Providers:       providers,
		CapGroups:       capGroups,
		Windows:         windows,
		WeeklyWindows:   weeklyWindows,
		WeeklyOnlySpans: weeklyOnlySpans,
		ModelBurn:       rawModels,
		TotalHits5h:     totalHits5h,
		TotalHits7d:     totalHits7d,
		WindowCount:     len(windows),
	}
}

// capGroupKey identifies one (provider, plan, account, dominant model,
// promotion) cohort for cap-median grouping.
type capGroupKey struct {
	provider      string
	planID        string
	planType      string
	accountKey    string
	dominantModel string
	promotionID   string
}

// capGroupAccum accumulates raw cap observations for one cohort before
// medians are finalized.
type capGroupAccum struct {
	key         capGroupKey
	planName    string
	planType    string // display only: first non-empty PlanType seen; not part of the key when PlanID is set
	promoLabel  string
	firstObs    string
	lastObs     string
	fiveHourUSD []float64
	fiveHourTok []int64
	weeklyUSD   []float64
	weeklyTok   []int64
	n5h         int
	nWeekly     int
}

// capGroupModelForWindow returns the dominant-model group key for one window
// point: the primary model when its share clears capGroupDominantModelShare,
// otherwise the "mixed" bucket. Empty, "unknown", and placeholder (e.g.
// "<unknown>") models always land in "mixed" — usage events without a model
// are normalized to "unknown" upstream, which must not form its own cap group.
func capGroupModelForWindow(p LimitWindowPoint) string {
	model := strings.ToLower(strings.TrimSpace(p.PrimaryModel))
	if model == "" || model == "unknown" || strings.HasPrefix(model, "<") || p.PrimaryModelShare < capGroupDominantModelShare {
		return capGroupMixedModel
	}
	return p.PrimaryModel
}

// computeCapGroups groups non-mixed-boundary window points by
// (provider, plan, account, dominant model, promotion) and computes per-group
// 5h/weekly cap medians with first/last observed dates. Mixed-boundary windows
// (plan or promotion transition inside the window) are excluded, matching the
// legacy ProviderLimitSummary medians.
func computeCapGroups(windows, weeklyWindows []LimitWindowPoint) []LimitCapGroup {
	accums := make(map[capGroupKey]*capGroupAccum)
	get := func(p LimitWindowPoint) *capGroupAccum {
		key := capGroupKey{
			provider:      p.Provider,
			planID:        p.PlanID,
			accountKey:    p.AccountKey,
			dominantModel: capGroupModelForWindow(p),
			promotionID:   p.PromotionID,
		}
		// PlanType only differentiates groups when no subscription matched
		// (PlanID == ""); otherwise the subscription ID is the authoritative
		// plan identity and telemetry-reported plan_type strings (which vary
		// across sources) must not split one subscription into multiple groups.
		if p.PlanID == "" {
			key.planType = strings.ToLower(strings.TrimSpace(p.PlanType))
		}
		a := accums[key]
		if a == nil {
			a = &capGroupAccum{key: key, planName: p.PlanName, planType: p.PlanType, promoLabel: p.PromotionLabel}
			accums[key] = a
		}
		if a.planType == "" && p.PlanType != "" {
			a.planType = p.PlanType
		}
		if a.firstObs == "" || (p.Date != "" && p.Date < a.firstObs) {
			a.firstObs = p.Date
		}
		if p.Date != "" && p.Date > a.lastObs {
			a.lastObs = p.Date
		}
		return a
	}

	for _, p := range windows {
		if p.MixedBoundary {
			continue
		}
		a := get(p)
		a.n5h++
		if p.HasAPIUSD && p.ImpliedFull5hUSD > 0 {
			a.fiveHourUSD = append(a.fiveHourUSD, p.ImpliedFull5hUSD)
		}
		if p.ImpliedFull5hTokens > 0 {
			a.fiveHourTok = append(a.fiveHourTok, p.ImpliedFull5hTokens)
		}
	}
	for _, p := range weeklyWindows {
		if p.MixedBoundary {
			continue
		}
		a := get(p)
		a.nWeekly++
		if p.HasAPIUSD && p.ImpliedFull5hUSD > 0 {
			a.weeklyUSD = append(a.weeklyUSD, p.ImpliedFull5hUSD)
		}
		if p.ImpliedFull5hTokens > 0 {
			a.weeklyTok = append(a.weeklyTok, p.ImpliedFull5hTokens)
		}
	}

	groups := make([]LimitCapGroup, 0, len(accums))
	for _, a := range accums {
		g := LimitCapGroup{
			Provider:              a.key.provider,
			PlanID:                a.key.planID,
			PlanName:              a.planName,
			PlanType:              a.planType,
			AccountKey:            a.key.accountKey,
			DominantModel:         a.key.dominantModel,
			PromotionID:           a.key.promotionID,
			PromotionLabel:        a.promoLabel,
			FirstObserved:         a.firstObs,
			LastObserved:          a.lastObs,
			Observed5hWindows:     a.n5h,
			ObservedWeeklyWindows: a.nWeekly,
		}
		if len(a.fiveHourUSD) > 0 {
			g.Median5hAPIUSD = medianFloat64(a.fiveHourUSD)
			g.Has5hAPIUSD = true
		}
		if len(a.fiveHourTok) > 0 {
			g.Median5hTokens = medianInt64(a.fiveHourTok)
			g.Has5hTokens = true
		}
		if len(a.weeklyUSD) > 0 {
			g.MedianWeeklyAPIUSD = medianFloat64(a.weeklyUSD)
			g.HasWeeklyAPIUSD = true
		}
		if len(a.weeklyTok) > 0 {
			g.MedianWeeklyTokens = medianInt64(a.weeklyTok)
			g.HasWeeklyTokens = true
		}
		groups = append(groups, g)
	}
	sort.Slice(groups, func(i, j int) bool {
		if groups[i].Provider != groups[j].Provider {
			return groups[i].Provider < groups[j].Provider
		}
		if groups[i].AccountKey != groups[j].AccountKey {
			return groups[i].AccountKey < groups[j].AccountKey
		}
		if groups[i].PlanID != groups[j].PlanID {
			return groups[i].PlanID < groups[j].PlanID
		}
		if groups[i].PlanType != groups[j].PlanType {
			return groups[i].PlanType < groups[j].PlanType
		}
		if groups[i].DominantModel != groups[j].DominantModel {
			return groups[i].DominantModel < groups[j].DominantModel
		}
		return groups[i].PromotionID < groups[j].PromotionID
	})
	return groups
}

func (s *Store) queryUsageSpanSQL(ctx context.Context, provider, accountKey string, from, to time.Time) spanUsageResult {
	var provClause string
	var args []any
	if provider == "openai" {
		provClause = "provider IN ('openai', 'openai-codex')"
	} else if provider == "google" {
		provClause = "provider IN ('google', 'google-antigravity')"
	} else {
		provClause = "provider = ?"
		args = append(args, provider)
	}
	args = append(args, from.UTC().Format("2006-01-02T15:04:05"), to.UTC().Format("2006-01-02T15:04:05.999999999Z"))
	query := `SELECT COALESCE(NULLIF(canonical_model, ''), raw_model), COALESCE(account_key, ''),
COALESCE(input_tokens, 0), COALESCE(output_tokens, 0), COALESCE(cache_read_tokens, 0),
COALESCE(cache_write_tokens, 0), COALESCE(reasoning_tokens, 0), COALESCE(total_tokens, 0), cost
FROM usage_events
WHERE ` + provClause + ` AND timestamp >= ? AND timestamp <= ?`
	rows, err := s.readHandle().QueryContext(ctx, query, args...)
	if err != nil {
		return spanUsageResult{}
	}
	defer rows.Close()
	res := spanUsageResult{
		modelTok:  make(map[string]int64),
		modelCost: make(map[string]float64),
		modelMix:  make(map[string]TokenMix),
	}
	for rows.Next() {
		var model, acct string
		var inTok, outTok, crTok, cwTok, reasonTok, tok int64
		var c sql.NullFloat64
		if err := rows.Scan(&model, &acct, &inTok, &outTok, &crTok, &cwTok, &reasonTok, &tok, &c); err != nil {
			continue
		}
		if accountKey != "" && acct != "" && !strings.EqualFold(acct, accountKey) {
			continue
		}
		res.tokens += tok
		res.mix.InputTokens += inTok
		res.mix.OutputTokens += outTok
		res.mix.CacheReadTokens += crTok
		res.mix.CacheWriteTokens += cwTok
		res.mix.ReasoningTokens += reasonTok
		res.mix.TotalTokens += tok
		if model != "" {
			res.modelTok[model] += tok
			mm := res.modelMix[model]
			mm.InputTokens += inTok
			mm.OutputTokens += outTok
			mm.CacheReadTokens += crTok
			mm.CacheWriteTokens += cwTok
			mm.ReasoningTokens += reasonTok
			mm.TotalTokens += tok
			res.modelMix[model] = mm
		}
		if c.Valid {
			res.cost += c.Float64
			res.hasCost = true
			if model != "" {
				res.modelCost[model] += c.Float64
			}
		}
	}
	return res
}

func dominantModel(modelTok map[string]int64, total int64) (string, float64) {
	if total <= 0 || len(modelTok) == 0 {
		return "", 0
	}
	bestModel := ""
	var bestTok int64
	for m, tok := range modelTok {
		if tok > bestTok || (tok == bestTok && m < bestModel) {
			bestModel = m
			bestTok = tok
		}
	}
	return bestModel, float64(bestTok) / float64(total)
}

func dominantModelFloat(modelCost map[string]float64, total float64) (string, float64) {
	if total <= 0 || len(modelCost) == 0 {
		return "", 0
	}
	bestModel := ""
	bestVal := 0.0
	for m, v := range modelCost {
		if v > bestVal || (v == bestVal && m < bestModel) {
			bestModel = m
			bestVal = v
		}
	}
	return bestModel, bestVal / total
}

func addUniqueResetCluster(m map[string][]int64, provider string, resetSec, tol int64) {
	for _, existing := range m[provider] {
		if absInt64(existing-resetSec) <= tol {
			return
		}
	}
	m[provider] = append(m[provider], resetSec)
}

func hasResetCluster(m map[string][]int64, key string, resetSec, tol int64) bool {
	for _, existing := range m[key] {
		if absInt64(existing-resetSec) <= tol {
			return true
		}
	}
	return false
}

func medianFloat64(vals []float64) float64 {
	if len(vals) == 0 {
		return 0
	}
	cp := append([]float64(nil), vals...)
	sort.Float64s(cp)
	mid := len(cp) / 2
	if len(cp)%2 == 1 {
		return cp[mid]
	}
	return (cp[mid-1] + cp[mid]) / 2.0
}

func medianInt64(vals []int64) int64 {
	if len(vals) == 0 {
		return 0
	}
	cp := append([]int64(nil), vals...)
	sort.Slice(cp, func(i, j int) bool { return cp[i] < cp[j] })
	mid := len(cp) / 2
	if len(cp)%2 == 1 {
		return cp[mid]
	}
	return (cp[mid-1] + cp[mid]) / 2
}

func isHighPrecisionRateLimitSource(source string) bool {
	return source == "antigravity-cli" || source == "claude-statusline"
}

func absInt64(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}
