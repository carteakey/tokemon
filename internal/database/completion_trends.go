package database

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
)

// TokenMix captures a token component breakdown (input, output, cache, reasoning, total).
type TokenMix struct {
	InputTokens      int64 `json:"input_tokens"`
	OutputTokens     int64 `json:"output_tokens"`
	CacheReadTokens  int64 `json:"cache_read_tokens"`
	CacheWriteTokens int64 `json:"cache_write_tokens,omitempty"`
	ReasoningTokens  int64 `json:"reasoning_tokens,omitempty"`
	TotalTokens      int64 `json:"total_tokens"`
}

// TokenQuotaEfficiency quantifies token mix per unit of quota (1% / 100% of 5h and weekly),
// plus per-task and per-session quota consumption shares.
type TokenQuotaEfficiency struct {
	Basis                    string    `json:"basis"` // "reported", "hit_calibrated", "configured", "usage_only"
	Per1Pct5h                *TokenMix `json:"per_1pct_5h,omitempty"`
	PerFull5h                *TokenMix `json:"per_full_5h,omitempty"`
	Has5h                    bool      `json:"has_5h,omitempty"`
	Per1PctWeekly            *TokenMix `json:"per_1pct_weekly,omitempty"`
	PerFullWeekly            *TokenMix `json:"per_full_weekly,omitempty"`
	HasWeekly                bool      `json:"has_weekly,omitempty"`
	PerTask                  *TokenMix `json:"per_task,omitempty"`
	Task5hQuotaPct           float64   `json:"task_5h_quota_pct,omitempty"`
	TaskWeeklyQuotaPct       float64   `json:"task_weekly_quota_pct,omitempty"`
	HasTask5hQuotaPct        bool      `json:"has_task_5h_quota_pct,omitempty"`
	HasTaskWeeklyQuotaPct    bool      `json:"has_task_weekly_quota_pct,omitempty"`
	PerSession               *TokenMix `json:"per_session,omitempty"`
	Session5hQuotaPct        float64   `json:"session_5h_quota_pct,omitempty"`
	SessionWeeklyQuotaPct    float64   `json:"session_weekly_quota_pct,omitempty"`
	HasSession5hQuotaPct     bool      `json:"has_session_5h_quota_pct,omitempty"`
	HasSessionWeeklyQuotaPct bool      `json:"has_session_weekly_quota_pct,omitempty"`
	OutputInputRatio         float64   `json:"output_input_ratio,omitempty"`
	CacheReadShare           float64   `json:"cache_read_share,omitempty"`
	WindowTotals             TokenMix  `json:"window_totals"`
}

// WeeklyCyclePoint represents one weekly reset cycle's completion, cap hit, and headroom.
type WeeklyCyclePoint struct {
	CycleKey      string  `json:"cycle_key"`
	StartUnix     int64   `json:"start_unix"`
	ResetUnix     int64   `json:"reset_unix"`
	StartDate     string  `json:"start_date"`
	ResetDate     string  `json:"reset_date"`
	Label         string  `json:"label"`
	IsCurrent     bool    `json:"is_current,omitempty"`
	Basis         string  `json:"basis"` // "reported", "configured", "hit_calibrated"
	CompletedPct  float64 `json:"completed_pct"`
	UnusedPct     float64 `json:"unused_pct"`
	HitCap        bool    `json:"hit_cap,omitempty"`
	HoursToCap    float64 `json:"hours_to_cap,omitempty"`
	HasHoursToCap bool    `json:"has_hours_to_cap,omitempty"`
	UsedTokens    int64   `json:"used_tokens,omitempty"`
	UsedAPIUSD    float64 `json:"used_api_usd,omitempty"`
	HasCost       bool    `json:"has_cost,omitempty"`
	ImpliedCapUSD float64 `json:"implied_cap_usd,omitempty"`
	UnusedCapUSD  float64 `json:"unused_cap_usd,omitempty"`
	HasCapUSD     bool    `json:"has_cap_usd,omitempty"`
	SampleCount   int     `json:"sample_count,omitempty"`
}

// PaceCurvePoint captures one normalized (elapsed %, used %) sample along a weekly cycle.
type PaceCurvePoint struct {
	ElapsedPct float64 `json:"elapsed_pct"`
	UsedPct    float64 `json:"used_pct"`
}

// WeeklyPaceCurve holds a monotonic burn-down trajectory for one weekly reset cycle.
type WeeklyPaceCurve struct {
	Label     string           `json:"label"`
	IsCurrent bool             `json:"is_current,omitempty"`
	Points    []PaceCurvePoint `json:"points"`
}

// FiveHourWindowPoint represents one observed 5-hour quota window's fill and time-to-cap.
type FiveHourWindowPoint struct {
	StartUnix    int64   `json:"start_unix"`
	ResetUnix    int64   `json:"reset_unix"`
	Date         string  `json:"date"`
	Label        string  `json:"label"`
	IsCurrent    bool    `json:"is_current,omitempty"`
	Basis        string  `json:"basis"` // "reported", "hit_calibrated"
	CompletedPct float64 `json:"completed_pct"`
	UnusedPct    float64 `json:"unused_pct"`
	HitCap       bool    `json:"hit_cap,omitempty"`
	MinutesToCap float64 `json:"minutes_to_cap,omitempty"`
	HasTimeToCap bool    `json:"has_time_to_cap,omitempty"`
	UsedTokens   int64   `json:"used_tokens,omitempty"`
	UsedAPIUSD   float64 `json:"used_api_usd,omitempty"`
	HasCost      bool    `json:"has_cost,omitempty"`
}

// CompletionTrends summarizes weekly reset-cycle completion, rolling 4-cycle trends,
// pace curves, and 5-hour window exhaustion metrics.
type CompletionTrends struct {
	WeeklyCycles            []WeeklyCyclePoint    `json:"weekly_cycles,omitempty"`
	WeeklyCompletedCycles   int                   `json:"weekly_completed_cycles"`
	WeeklyAvgCompletedPct   float64               `json:"weekly_avg_completed_pct,omitempty"`
	HasWeeklyAvg            bool                  `json:"has_weekly_avg,omitempty"`
	WeeklyRecent4AvgPct     float64               `json:"weekly_recent4_avg_pct,omitempty"`
	WeeklyPrior4AvgPct      float64               `json:"weekly_prior4_avg_pct,omitempty"`
	WeeklyTrendDeltaPts     float64               `json:"weekly_trend_delta_pts,omitempty"`
	HasWeeklyTrend          bool                  `json:"has_weekly_trend,omitempty"`
	WeeklyCapHitCount       int                   `json:"weekly_cap_hit_count,omitempty"`
	WeeklyCapHitRatePct     float64               `json:"weekly_cap_hit_rate_pct,omitempty"`
	WeeklyUnderUtilCount    int                   `json:"weekly_under_util_count,omitempty"`
	WeeklyMedianDaysToCap   float64               `json:"weekly_median_days_to_cap,omitempty"`
	HasWeeklyDaysToCap      bool                  `json:"has_weekly_days_to_cap,omitempty"`
	WeeklyTotalUnusedUSD    float64               `json:"weekly_total_unused_usd,omitempty"`
	HasWeeklyUnusedUSD      bool                  `json:"has_weekly_unused_usd,omitempty"`
	WeeklyPaceCurves        []WeeklyPaceCurve     `json:"weekly_pace_curves,omitempty"`
	FiveHourWindows         []FiveHourWindowPoint `json:"five_hour_windows,omitempty"`
	FiveHourCount           int                   `json:"five_hour_count"`
	FiveHourMedianPct       float64               `json:"five_hour_median_pct,omitempty"`
	HasFiveHourMedian       bool                  `json:"has_five_hour_median,omitempty"`
	FiveHourExhaustedCount  int                   `json:"five_hour_exhausted_count,omitempty"`
	FiveHourExhaustedRate   float64               `json:"five_hour_exhausted_rate_pct,omitempty"`
	FiveHourMedianMinsToCap float64               `json:"five_hour_median_mins_to_cap,omitempty"`
	HasFiveHourMinsToCap    bool                  `json:"has_five_hour_mins_to_cap,omitempty"`
}

type util5hCluster struct {
	acctKey  string
	acctRaw  string
	limitID  string
	anchor   int64
	highPrec bool
	samples  []rateLimitRow
}

type util7dObs struct {
	row     rateLimitRow
	winMins int
	usedPct float64
	resetAt int64
}

type util7dCluster struct {
	acctKey  string
	acctRaw  string
	limitID  string
	anchor   int64
	highPrec bool
	obs      []util7dObs
}

type utilBoundaryHit struct {
	sample rateLimitRow
	reset  int64
}

func isHitOnlyRateLimitRow(r rateLimitRow) bool {
	return r.source == "claude-transcript" || r.source == "antigravity-log" || (r.provider == "anthropic" && r.isHit && r.source != "claude-statusline")
}

func splitUtilizationSamples(samples []rateLimitRow) (cont5h []rateLimitRow, cont7d []util7dObs, hitOnly []rateLimitRow) {
	for _, r := range samples {
		if isHitOnlyRateLimitRow(r) {
			hitOnly = append(hitOnly, r)
			continue
		}
		if r.pWin >= 60 && r.pWin < 10000 && r.pPct.Valid && r.pResets.Valid && r.pResets.Int64 > 0 {
			cont5h = append(cont5h, r)
		}
		if r.pWin >= 10000 && r.pWin <= 10200 && r.pPct.Valid && r.pResets.Valid && r.pResets.Int64 > 0 {
			cont7d = append(cont7d, util7dObs{row: r, winMins: r.pWin, usedPct: r.pPct.Float64, resetAt: r.pResets.Int64})
		} else if r.sWin >= 10000 && r.sWin <= 10200 && r.sPct.Valid && r.sResets.Valid && r.sResets.Int64 > 0 {
			cont7d = append(cont7d, util7dObs{row: r, winMins: r.sWin, usedPct: r.sPct.Float64, resetAt: r.sResets.Int64})
		}
	}
	return cont5h, cont7d, hitOnly
}

func clusterContinuous5hSamples(cont5h []rateLimitRow) []*util5hCluster {
	if len(cont5h) == 0 {
		return nil
	}
	sorted := append([]rateLimitRow(nil), cont5h...)
	sort.Slice(sorted, func(i, j int) bool {
		ai, aj := strings.ToLower(sorted[i].accountKey), strings.ToLower(sorted[j].accountKey)
		if ai != aj {
			return ai < aj
		}
		if sorted[i].limitID != sorted[j].limitID {
			return sorted[i].limitID < sorted[j].limitID
		}
		if sorted[i].pResets.Int64 != sorted[j].pResets.Int64 {
			return sorted[i].pResets.Int64 < sorted[j].pResets.Int64
		}
		return sorted[i].observedAt.Before(sorted[j].observedAt)
	})
	var clusters []*util5hCluster
	for _, r := range sorted {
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
		clusters = append(clusters, &util5hCluster{
			acctKey:  acctL,
			acctRaw:  r.accountKey,
			limitID:  r.limitID,
			anchor:   r.pResets.Int64,
			highPrec: isHighPrecisionRateLimitSource(r.source),
			samples:  []rateLimitRow{r},
		})
	}
	for _, cl := range clusters {
		sort.Slice(cl.samples, func(i, j int) bool { return cl.samples[i].observedAt.Before(cl.samples[j].observedAt) })
	}
	return clusters
}

func clusterContinuous7dSamples(cont7d []util7dObs) []*util7dCluster {
	if len(cont7d) == 0 {
		return nil
	}
	sorted := append([]util7dObs(nil), cont7d...)
	sort.Slice(sorted, func(i, j int) bool {
		ai, aj := strings.ToLower(sorted[i].row.accountKey), strings.ToLower(sorted[j].row.accountKey)
		if ai != aj {
			return ai < aj
		}
		if sorted[i].row.limitID != sorted[j].row.limitID {
			return sorted[i].row.limitID < sorted[j].row.limitID
		}
		if sorted[i].resetAt != sorted[j].resetAt {
			return sorted[i].resetAt < sorted[j].resetAt
		}
		return sorted[i].row.observedAt.Before(sorted[j].row.observedAt)
	})
	var clusters []*util7dCluster
	for _, r := range sorted {
		acctL := strings.ToLower(r.row.accountKey)
		if len(clusters) > 0 {
			last := clusters[len(clusters)-1]
			if last.acctKey == acctL && last.limitID == r.row.limitID && absInt64(r.resetAt-last.anchor) <= 600 {
				last.obs = append(last.obs, r)
				if isHighPrecisionRateLimitSource(r.row.source) {
					last.highPrec = true
				}
				continue
			}
		}
		clusters = append(clusters, &util7dCluster{
			acctKey:  acctL,
			acctRaw:  r.row.accountKey,
			limitID:  r.row.limitID,
			anchor:   r.resetAt,
			highPrec: isHighPrecisionRateLimitSource(r.row.source),
			obs:      []util7dObs{r},
		})
	}
	for _, cl := range clusters {
		sort.Slice(cl.obs, func(i, j int) bool { return cl.obs[i].row.observedAt.Before(cl.obs[j].row.observedAt) })
	}
	return clusters
}

func dedupeBoundaryHitSamples(hitOnly []rateLimitRow) (hits5h, hits7d []utilBoundaryHit) {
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
				hits5h = append(hits5h, utilBoundaryHit{sample: r, reset: r.pResets.Int64})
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
				hits7d = append(hits7d, utilBoundaryHit{sample: r, reset: r.sResets.Int64})
			}
		}
	}
	return hits5h, hits7d
}

func sumBucketEventMixSpan(events []utilUsageEvent, sampleAcct string, from, to time.Time) (TokenMix, float64, bool) {
	if len(events) == 0 {
		return TokenMix{}, 0, false
	}
	idx := sort.Search(len(events), func(i int) bool { return !events[i].ts.Before(from) })
	var mix TokenMix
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
		mix.InputTokens += ev.inputTokens
		mix.OutputTokens += ev.outputTokens
		mix.CacheReadTokens += ev.cacheReadTokens
		mix.CacheWriteTokens += ev.cacheWriteTokens
		mix.ReasoningTokens += ev.reasoningTokens
		mix.TotalTokens += ev.tokens
		if ev.hasCost {
			cost += ev.cost
			hasCost = true
		}
	}
	return mix, cost, hasCost
}

func (s *Store) queryBucketSpanMix(
	ctx context.Context,
	b *utilBucket,
	query AnalyticsQuery,
	start time.Time,
	sampleAcct string,
	from, to time.Time,
) (TokenMix, float64, bool) {
	if (!start.IsZero() && from.Before(start)) || strings.TrimSpace(query.Model) != "" {
		acct := sampleAcct
		if acct == "" {
			acct = b.accountKey
		}
		res := s.queryUsageSpanSQL(ctx, b.provider, acct, from, to)
		return res.mix, res.cost, res.hasCost
	}
	return sumBucketEventMixSpan(b.events, sampleAcct, from, to)
}

func (s *Store) computeCompletionAndTokenQuota(
	ctx context.Context,
	b *utilBucket,
	query AnalyticsQuery,
	start, nowLocal time.Time,
	loc *time.Location,
	cal bucketCalibration,
	weeks []SubscriptionWeekRow,
	summary SubscriptionUtilSummary,
) (*CompletionTrends, *TokenQuotaEfficiency) {
	cont5h, cont7d, hitOnly := splitUtilizationSamples(b.windowSamples)
	clusters5h := clusterContinuous5hSamples(cont5h)
	clusters7d := clusterContinuous7dSamples(cont7d)
	hits5h, hits7d := dedupeBoundaryHitSamples(hitOnly)

	nowUnix := nowLocal.Unix()

	trends := s.buildCompletionTrends(ctx, b, query, start, nowUnix, loc, cal, weeks, clusters5h, clusters7d, hits5h, hits7d)
	tokenQuota := s.buildTokenQuotaEfficiency(ctx, b, query, start, summary, clusters5h, clusters7d, hits5h, hits7d)
	return trends, tokenQuota
}

type continuousWeeklyRecord struct {
	cycle     WeeklyCyclePoint
	cluster   *util7dCluster
	startUnix int64
	winDurSec int64
}

func (s *Store) buildCompletionTrends(
	ctx context.Context,
	b *utilBucket,
	query AnalyticsQuery,
	start time.Time,
	nowUnix int64,
	loc *time.Location,
	cal bucketCalibration,
	weeks []SubscriptionWeekRow,
	clusters5h []*util5hCluster,
	clusters7d []*util7dCluster,
	hits5h []utilBoundaryHit,
	hits7d []utilBoundaryHit,
) *CompletionTrends {
	var trends CompletionTrends

	// --- A. Weekly reset-cycle completion & pace curves ---
	if len(clusters7d) > 0 {
		records := s.buildContinuousWeeklyCycles(ctx, b, query, start, nowUnix, loc, cal, clusters7d)
		for _, rec := range records {
			trends.WeeklyCycles = append(trends.WeeklyCycles, rec.cycle)
		}
		trends.WeeklyPaceCurves = buildWeeklyPaceCurves(records)
	} else {
		for i := len(weeks) - 1; i >= 0; i-- {
			w := weeks[i]
			if !w.HasWeeklyPct {
				continue
			}
			mon, err := time.ParseInLocation("2006-01-02", w.WeekStart, loc)
			if err != nil {
				continue
			}
			nextMon := mon.AddDate(0, 0, 7)
			completedPct := clampUtilPct(w.WeeklyUsedPct)
			trends.WeeklyCycles = append(trends.WeeklyCycles, WeeklyCyclePoint{
				CycleKey:      w.WeekStart,
				StartUnix:     mon.Unix(),
				ResetUnix:     nextMon.Unix(),
				StartDate:     w.WeekStart,
				ResetDate:     w.WeekEnd,
				Label:         w.WeekLabel,
				IsCurrent:     w.IsCurrentWeek,
				Basis:         w.QuotaBasis,
				CompletedPct:  completedPct,
				UnusedPct:     math.Max(0, 100.0-completedPct),
				HitCap:        completedPct >= 99.0 || w.HitsWeekly > 0,
				UsedTokens:    w.Tokens,
				UsedAPIUSD:    w.APIUSD,
				HasCost:       w.HasCost,
				ImpliedCapUSD: w.ImpliedWeeklyCapUSD,
				UnusedCapUSD:  w.ImpliedAvailableUSD,
				HasCapUSD:     w.HasCapUSD,
			})
		}
	}
	populateWeeklyRollups(&trends)

	// --- B. 5-Hour window completion ---
	trends.FiveHourWindows = s.buildFiveHourWindows(ctx, b, query, start, nowUnix, loc, clusters5h, hits5h)
	populateFiveHourRollups(&trends)

	if len(trends.WeeklyCycles) == 0 && len(trends.FiveHourWindows) == 0 {
		return nil
	}
	return &trends
}

func (s *Store) buildContinuousWeeklyCycles(
	ctx context.Context,
	b *utilBucket,
	query AnalyticsQuery,
	start time.Time,
	nowUnix int64,
	loc *time.Location,
	cal bucketCalibration,
	clusters7d []*util7dCluster,
) []continuousWeeklyRecord {
	type clusterSummary struct {
		cl       *util7dCluster
		wMax     float64
		hasHit7d bool
	}
	summaries := make([]clusterSummary, 0, len(clusters7d))
	hasNonZero := false
	for _, cl := range clusters7d {
		wMax := -1.0
		hasHit7d := false
		for _, o := range cl.obs {
			if o.usedPct > wMax {
				wMax = o.usedPct
			}
			if o.usedPct >= 99.0 || (o.row.isHit && o.row.hitWindow == "weekly") {
				hasHit7d = true
			}
		}
		if wMax > 0.05 || hasHit7d {
			hasNonZero = true
		}
		summaries = append(summaries, clusterSummary{cl: cl, wMax: wMax, hasHit7d: hasHit7d})
	}

	records := make([]continuousWeeklyRecord, 0, len(summaries))
	for _, item := range summaries {
		if hasNonZero && item.wMax <= 0.05 && !item.hasHit7d {
			continue
		}
		cl := item.cl
		winMins := cl.obs[0].winMins
		winDurSec := int64(winMins) * 60
		startUnix := cl.anchor - winDurSec
		resetUnix := cl.anchor
		startTime := time.Unix(startUnix, 0).UTC()
		resetTime := time.Unix(resetUnix, 0).UTC()
		startLoc := startTime.In(loc)
		resetLoc := resetTime.In(loc)

		completedPct := clampUtilPct(item.wMax)
		unusedPct := math.Max(0, 100.0-completedPct)
		hitCap := item.wMax >= 99.0 || item.hasHit7d

		cycleKey := fmt.Sprintf("7d:%d", resetUnix)
		if cl.limitID != "" {
			cycleKey = fmt.Sprintf("%s:%d", cl.limitID, resetUnix)
		}
		if cl.acctKey != "" {
			cycleKey = cl.acctKey + ":" + cycleKey
		}

		pt := WeeklyCyclePoint{
			CycleKey:     cycleKey,
			StartUnix:    startUnix,
			ResetUnix:    resetUnix,
			StartDate:    startLoc.Format("2006-01-02"),
			ResetDate:    resetLoc.Format("2006-01-02"),
			Label:        startLoc.Format("Jan 2") + " – " + resetLoc.Format("Jan 2"),
			IsCurrent:    nowUnix < resetUnix,
			Basis:        "reported",
			CompletedPct: completedPct,
			UnusedPct:    unusedPct,
			HitCap:       hitCap,
			SampleCount:  len(cl.obs),
		}

		if hitCap {
			for _, o := range cl.obs {
				if o.usedPct >= 99.0 || (o.row.isHit && o.row.hitWindow == "weekly") {
					hrs := float64(o.row.observedAt.Unix()-startUnix) / 3600.0
					maxHrs := float64(winMins) / 60.0
					if hrs < 0.1 {
						hrs = 0.1
					} else if hrs > maxHrs {
						hrs = maxHrs
					}
					pt.HoursToCap = hrs
					pt.HasHoursToCap = true
					break
				}
			}
		}

		lastObs := cl.obs[len(cl.obs)-1].row.observedAt
		spanTo := resetTime
		if lastObs.After(spanTo) {
			spanTo = lastObs.Add(90 * time.Second)
		}
		mix, cost, hasCost := s.queryBucketSpanMix(ctx, b, query, start, cl.acctRaw, startTime.Add(-60*time.Second), spanTo)
		pt.UsedTokens = mix.TotalTokens
		pt.UsedAPIUSD = cost
		pt.HasCost = hasCost

		var impliedCap float64
		if completedPct >= 5 && hasCost && cost > 0 {
			impliedCap = cost / (completedPct / 100.0)
		} else if cal.median7dCap > 0 {
			impliedCap = cal.median7dCap
		}
		if impliedCap > 0 {
			pt.ImpliedCapUSD = impliedCap
			pt.UnusedCapUSD = math.Max(0, impliedCap*unusedPct/100.0)
			pt.HasCapUSD = true
		}

		records = append(records, continuousWeeklyRecord{
			cycle:     pt,
			cluster:   cl,
			startUnix: startUnix,
			winDurSec: winDurSec,
		})
	}

	sort.Slice(records, func(i, j int) bool {
		if records[i].cycle.StartUnix != records[j].cycle.StartUnix {
			return records[i].cycle.StartUnix < records[j].cycle.StartUnix
		}
		if records[i].cycle.ResetUnix != records[j].cycle.ResetUnix {
			return records[i].cycle.ResetUnix < records[j].cycle.ResetUnix
		}
		return records[i].cycle.CycleKey < records[j].cycle.CycleKey
	})
	return records
}

func buildWeeklyPaceCurves(records []continuousWeeklyRecord) []WeeklyPaceCurve {
	if len(records) == 0 {
		return nil
	}
	var completed, current []continuousWeeklyRecord
	for _, r := range records {
		if r.cycle.IsCurrent {
			current = append(current, r)
		} else {
			completed = append(completed, r)
		}
	}
	if len(completed) > 4 {
		completed = completed[len(completed)-4:]
	}
	selected := append(completed, current...)
	curves := make([]WeeklyPaceCurve, 0, len(selected))
	for _, rec := range selected {
		pts := make([]PaceCurvePoint, 0, len(rec.cluster.obs)+1)
		maxUsed := 0.0
		for _, o := range rec.cluster.obs {
			elapsed := 0.0
			if rec.winDurSec > 0 {
				elapsed = clampUtilPct((float64(o.row.observedAt.Unix()-rec.startUnix) / float64(rec.winDurSec)) * 100.0)
			}
			used := clampUtilPct(o.usedPct)
			if used < maxUsed {
				used = maxUsed
			} else {
				maxUsed = used
			}
			pts = append(pts, PaceCurvePoint{ElapsedPct: elapsed, UsedPct: used})
		}
		if len(pts) == 0 || pts[0].ElapsedPct > 0 || pts[0].UsedPct > 0 {
			pts = append([]PaceCurvePoint{{ElapsedPct: 0, UsedPct: 0}}, pts...)
		}
		if len(pts) > 24 {
			sampled := make([]PaceCurvePoint, 0, 24)
			sampled = append(sampled, pts[0])
			step := float64(len(pts)-1) / 23.0
			for i := 1; i < 23; i++ {
				idx := int(math.Round(float64(i) * step))
				if idx <= 0 {
					idx = 1
				}
				if idx >= len(pts)-1 {
					idx = len(pts) - 2
				}
				sampled = append(sampled, pts[idx])
			}
			sampled = append(sampled, pts[len(pts)-1])
			pts = sampled
		}
		curves = append(curves, WeeklyPaceCurve{
			Label:     rec.cycle.Label,
			IsCurrent: rec.cycle.IsCurrent,
			Points:    pts,
		})
	}
	return curves
}

func populateWeeklyRollups(trends *CompletionTrends) {
	if len(trends.WeeklyCycles) == 0 {
		return
	}
	var completed []WeeklyCyclePoint
	for _, c := range trends.WeeklyCycles {
		if !c.IsCurrent {
			completed = append(completed, c)
		}
	}
	if len(completed) > 26 {
		completed = completed[len(completed)-26:]
	}
	n := len(completed)
	trends.WeeklyCompletedCycles = n
	if n == 0 {
		return
	}

	var sumPct, unusedUSD float64
	var capHits, underUtil int
	var hasUnusedUSD bool
	var daysToCap []float64
	for _, c := range completed {
		sumPct += c.CompletedPct
		if c.HitCap {
			capHits++
		}
		if c.CompletedPct < 50.0 {
			underUtil++
		}
		if c.HasHoursToCap {
			daysToCap = append(daysToCap, c.HoursToCap/24.0)
		}
		if c.HasCapUSD {
			unusedUSD += c.UnusedCapUSD
			hasUnusedUSD = true
		}
	}

	trends.WeeklyAvgCompletedPct = sumPct / float64(n)
	trends.HasWeeklyAvg = true
	trends.WeeklyCapHitCount = capHits
	trends.WeeklyCapHitRatePct = (float64(capHits) / float64(n)) * 100.0
	trends.WeeklyUnderUtilCount = underUtil
	if len(daysToCap) > 0 {
		trends.WeeklyMedianDaysToCap = medianFloat64(daysToCap)
		trends.HasWeeklyDaysToCap = true
	}
	if hasUnusedUSD {
		trends.WeeklyTotalUnusedUSD = unusedUSD
		trends.HasWeeklyUnusedUSD = true
	}
	if n >= 2 {
		k := n / 2
		if k > 4 {
			k = 4
		}
		trends.WeeklyRecent4AvgPct = avgCycleCompletedPct(completed[n-k : n])
		trends.WeeklyPrior4AvgPct = avgCycleCompletedPct(completed[n-2*k : n-k])
		trends.WeeklyTrendDeltaPts = trends.WeeklyRecent4AvgPct - trends.WeeklyPrior4AvgPct
		trends.HasWeeklyTrend = true
	}
}

func avgCycleCompletedPct(cycles []WeeklyCyclePoint) float64 {
	if len(cycles) == 0 {
		return 0
	}
	sum := 0.0
	for _, c := range cycles {
		sum += c.CompletedPct
	}
	return sum / float64(len(cycles))
}

func (s *Store) buildFiveHourWindows(
	ctx context.Context,
	b *utilBucket,
	query AnalyticsQuery,
	start time.Time,
	nowUnix int64,
	loc *time.Location,
	clusters5h []*util5hCluster,
	hits5h []utilBoundaryHit,
) []FiveHourWindowPoint {
	var windows []FiveHourWindowPoint
	cont5hResets := make(map[string][]int64)

	for _, cl := range clusters5h {
		pMax := -1.0
		hasHit5h := false
		for _, smp := range cl.samples {
			if smp.pPct.Valid {
				if smp.pPct.Float64 > pMax {
					pMax = smp.pPct.Float64
				}
				if smp.pPct.Float64 >= 99.0 {
					hasHit5h = true
				}
			}
			if smp.isHit && smp.hitWindow == "5h" {
				hasHit5h = true
			}
		}
		if pMax <= 0.05 && !hasHit5h {
			continue
		}
		addUniqueResetCluster(cont5hResets, cl.acctKey, cl.anchor, 300)

		winMins := cl.samples[0].pWin
		startTime := time.Unix(cl.anchor, 0).UTC().Add(-time.Duration(winMins) * time.Minute)
		resetTime := time.Unix(cl.anchor, 0).UTC()
		startLoc := startTime.In(loc)
		lastObs := cl.samples[len(cl.samples)-1].observedAt
		spanTo := resetTime
		if lastObs.After(spanTo) {
			spanTo = lastObs.Add(90 * time.Second)
		}
		mix, cost, hasCost := s.queryBucketSpanMix(ctx, b, query, start, cl.acctRaw, startTime.Add(-5*time.Second), spanTo)

		completedPct := clampUtilPct(pMax)
		hitCap := hasHit5h || completedPct >= 99.0
		pt := FiveHourWindowPoint{
			StartUnix:    startTime.Unix(),
			ResetUnix:    cl.anchor,
			Date:         startLoc.Format("2006-01-02"),
			Label:        startLoc.Format("Jan 2 · 15:04"),
			IsCurrent:    nowUnix < cl.anchor,
			Basis:        "reported",
			CompletedPct: completedPct,
			UnusedPct:    math.Max(0, 100.0-completedPct),
			HitCap:       hitCap,
			UsedTokens:   mix.TotalTokens,
			UsedAPIUSD:   cost,
			HasCost:      hasCost,
		}
		if hitCap {
			for _, smp := range cl.samples {
				if (smp.pPct.Valid && smp.pPct.Float64 >= 99.0) || (smp.isHit && smp.hitWindow == "5h") {
					mins := smp.observedAt.Sub(startTime).Minutes()
					if mins < 1.0 {
						mins = 1.0
					} else if mins > float64(winMins) {
						mins = float64(winMins)
					}
					pt.MinutesToCap = mins
					pt.HasTimeToCap = true
					break
				}
			}
		}
		windows = append(windows, pt)
	}

	for _, h := range hits5h {
		acctL := strings.ToLower(h.sample.accountKey)
		if hasResetCluster(cont5hResets, acctL, h.reset, 300) {
			continue
		}
		startTime := time.Unix(h.reset, 0).UTC().Add(-5 * time.Hour)
		winEnd := h.sample.observedAt.Add(30 * time.Second)
		if winEnd.Before(startTime) {
			continue
		}
		mix, cost, hasCost := s.queryBucketSpanMix(ctx, b, query, start, h.sample.accountKey, startTime, winEnd)
		startLoc := startTime.In(loc)
		mins := h.sample.observedAt.Sub(startTime).Minutes()
		if mins < 1.0 {
			mins = 1.0
		} else if mins > 300.0 {
			mins = 300.0
		}
		windows = append(windows, FiveHourWindowPoint{
			StartUnix:    startTime.Unix(),
			ResetUnix:    h.reset,
			Date:         startLoc.Format("2006-01-02"),
			Label:        startLoc.Format("Jan 2 · 15:04"),
			IsCurrent:    nowUnix < h.reset,
			Basis:        "hit_calibrated",
			CompletedPct: 100.0,
			UnusedPct:    0.0,
			HitCap:       true,
			MinutesToCap: mins,
			HasTimeToCap: true,
			UsedTokens:   mix.TotalTokens,
			UsedAPIUSD:   cost,
			HasCost:      hasCost,
		})
	}

	sort.Slice(windows, func(i, j int) bool {
		if windows[i].StartUnix != windows[j].StartUnix {
			return windows[i].StartUnix < windows[j].StartUnix
		}
		return windows[i].ResetUnix < windows[j].ResetUnix
	})
	if len(windows) > 48 {
		windows = windows[len(windows)-48:]
	}
	return windows
}

func populateFiveHourRollups(trends *CompletionTrends) {
	n := len(trends.FiveHourWindows)
	trends.FiveHourCount = n
	if n == 0 {
		return
	}
	pcts := make([]float64, 0, n)
	var minsToCap []float64
	exhausted := 0
	for _, w := range trends.FiveHourWindows {
		pcts = append(pcts, w.CompletedPct)
		if w.CompletedPct >= 95.0 {
			exhausted++
		}
		if w.HasTimeToCap {
			minsToCap = append(minsToCap, w.MinutesToCap)
		}
	}
	trends.FiveHourMedianPct = medianFloat64(pcts)
	trends.HasFiveHourMedian = true
	trends.FiveHourExhaustedCount = exhausted
	trends.FiveHourExhaustedRate = (float64(exhausted) / float64(n)) * 100.0
	if len(minsToCap) > 0 {
		trends.FiveHourMedianMinsToCap = medianFloat64(minsToCap)
		trends.HasFiveHourMinsToCap = true
	}
}

func (s *Store) buildTokenQuotaEfficiency(
	ctx context.Context,
	b *utilBucket,
	query AnalyticsQuery,
	start time.Time,
	summary SubscriptionUtilSummary,
	clusters5h []*util5hCluster,
	clusters7d []*util7dCluster,
	hits5h []utilBoundaryHit,
	hits7d []utilBoundaryHit,
) *TokenQuotaEfficiency {
	var windowTotals TokenMix
	for _, ev := range b.events {
		windowTotals.InputTokens += ev.inputTokens
		windowTotals.OutputTokens += ev.outputTokens
		windowTotals.CacheReadTokens += ev.cacheReadTokens
		windowTotals.CacheWriteTokens += ev.cacheWriteTokens
		windowTotals.ReasoningTokens += ev.reasoningTokens
		windowTotals.TotalTokens += ev.tokens
	}
	if windowTotals.TotalTokens <= 0 {
		return nil
	}

	tq := &TokenQuotaEfficiency{
		Basis:        "usage_only",
		WindowTotals: windowTotals,
	}
	if windowTotals.InputTokens > 0 {
		tq.OutputInputRatio = float64(windowTotals.OutputTokens) / float64(windowTotals.InputTokens)
	}
	promptTotal := windowTotals.InputTokens + windowTotals.CacheReadTokens + windowTotals.CacheWriteTokens
	if promptTotal > 0 {
		tq.CacheReadShare = float64(windowTotals.CacheReadTokens) / float64(promptTotal)
	}

	usedReported := false
	usedHitCalibrated := false
	usedConfigured := false

	// 1. 5-hour quota token efficiency
	var sumEff5h float64
	var sumMix5h TokenMix
	cont5hResets := make(map[string][]int64)
	for _, cl := range clusters5h {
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
				if smp.pPct.Float64 >= 99.0 {
					hasHit5h = true
				}
			}
			if smp.isHit && smp.hitWindow == "5h" {
				hasHit5h = true
			}
		}
		firstObs := cl.samples[0].observedAt
		lastObs := cl.samples[len(cl.samples)-1].observedAt
		winStart := time.Unix(cl.anchor, 0).UTC().Add(-time.Duration(cl.samples[0].pWin) * time.Minute)
		deltaP := pMax - pMin
		var spanFrom time.Time
		var effPct float64
		if (pMin <= 10.0 && pMax >= 10.0) || (pMin <= 2.0 && pMax >= 5.0) {
			spanFrom = winStart.Add(-5 * time.Second)
			effPct = pMax
		} else if deltaP >= 5.0 {
			spanFrom = firstObs.Add(time.Second)
			effPct = deltaP
		} else if hasHit5h {
			spanFrom = winStart.Add(-5 * time.Second)
			effPct = 100.0
		}
		if effPct < 5.0 {
			continue
		}
		mix, _, _ := s.queryBucketSpanMix(ctx, b, query, start, cl.acctRaw, spanFrom, lastObs.Add(90*time.Second))
		if mix.TotalTokens <= 0 {
			continue
		}
		addUniqueResetCluster(cont5hResets, cl.acctKey, cl.anchor, 300)
		sumEff5h += effPct
		addTokenMix(&sumMix5h, mix)
		usedReported = true
	}
	for _, h := range hits5h {
		acctL := strings.ToLower(h.sample.accountKey)
		if hasResetCluster(cont5hResets, acctL, h.reset, 300) {
			continue
		}
		winStart := time.Unix(h.reset, 0).UTC().Add(-5 * time.Hour)
		winEnd := h.sample.observedAt.Add(30 * time.Second)
		if winEnd.Before(winStart) {
			continue
		}
		mix, _, _ := s.queryBucketSpanMix(ctx, b, query, start, h.sample.accountKey, winStart, winEnd)
		if mix.TotalTokens <= 0 {
			continue
		}
		sumEff5h += 100.0
		addTokenMix(&sumMix5h, mix)
		usedHitCalibrated = true
	}
	if sumEff5h >= 5.0 && sumMix5h.TotalTokens > 0 {
		tq.Per1Pct5h = divideTokenMix(sumMix5h, sumEff5h)
		tq.PerFull5h = divideTokenMix(sumMix5h, sumEff5h/100.0)
		tq.Has5h = true
	}

	// 2. Weekly quota token efficiency (Method 1: observed continuous 7d / weekly hits)
	var sumEff7d float64
	var sumMix7d TokenMix
	cont7dResets := make(map[string][]int64)
	for _, cl := range clusters7d {
		wMin, wMax := 999.0, -1.0
		hasHit7d := false
		for _, o := range cl.obs {
			if o.usedPct < wMin {
				wMin = o.usedPct
			}
			if o.usedPct > wMax {
				wMax = o.usedPct
			}
			if o.usedPct >= 99.0 || (o.row.isHit && o.row.hitWindow == "weekly") {
				hasHit7d = true
			}
		}
		firstObs := cl.obs[0].row.observedAt
		lastObs := cl.obs[len(cl.obs)-1].row.observedAt
		winStart := time.Unix(cl.anchor, 0).UTC().Add(-time.Duration(cl.obs[0].winMins) * time.Minute)
		deltaW := wMax - wMin
		var spanFrom time.Time
		var effPct float64
		if (wMin <= 10.0 && wMax >= 15.0) || (wMin <= 2.0 && wMax >= 5.0) {
			spanFrom = winStart.Add(-60 * time.Second)
			effPct = wMax
		} else if deltaW >= 5.0 {
			spanFrom = firstObs.Add(time.Second)
			effPct = deltaW
		} else if hasHit7d {
			spanFrom = winStart.Add(-60 * time.Second)
			effPct = 100.0
		}
		if effPct < 5.0 {
			continue
		}
		mix, _, _ := s.queryBucketSpanMix(ctx, b, query, start, cl.acctRaw, spanFrom, lastObs.Add(90*time.Second))
		if mix.TotalTokens <= 0 {
			continue
		}
		addUniqueResetCluster(cont7dResets, cl.acctKey, cl.anchor, 900)
		sumEff7d += effPct
		addTokenMix(&sumMix7d, mix)
		usedReported = true
	}
	for _, h := range hits7d {
		acctL := strings.ToLower(h.sample.accountKey)
		if hasResetCluster(cont7dResets, acctL, h.reset, 900) {
			continue
		}
		winStart := time.Unix(h.reset, 0).UTC().Add(-7 * 24 * time.Hour)
		winEnd := h.sample.observedAt.Add(30 * time.Second)
		if winEnd.Before(winStart) {
			continue
		}
		mix, _, _ := s.queryBucketSpanMix(ctx, b, query, start, h.sample.accountKey, winStart, winEnd)
		if mix.TotalTokens <= 0 {
			continue
		}
		sumEff7d += 100.0
		addTokenMix(&sumMix7d, mix)
		usedHitCalibrated = true
	}
	if sumEff7d >= 5.0 && sumMix7d.TotalTokens > 0 {
		tq.Per1PctWeekly = divideTokenMix(sumMix7d, sumEff7d)
		tq.PerFullWeekly = divideTokenMix(sumMix7d, sumEff7d/100.0)
		tq.HasWeekly = true
	} else if b.sub != nil {
		// Method 2: configured weekly budget fallback.
		if b.sub.WeeklyBudgetTokens > 0 {
			scale := float64(b.sub.WeeklyBudgetTokens) / float64(windowTotals.TotalTokens)
			full := scaleTokenMix(windowTotals, scale)
			full.TotalTokens = b.sub.WeeklyBudgetTokens
			tq.PerFullWeekly = full
			tq.Per1PctWeekly = divideTokenMix(*full, 100.0)
			tq.HasWeekly = true
			usedConfigured = true
		} else if b.sub.WeeklyBudgetUSD > 0 && summary.HasCost && summary.TotalAPIUSD > 0 {
			scale := b.sub.WeeklyBudgetUSD / summary.TotalAPIUSD
			full := scaleTokenMix(windowTotals, scale)
			tq.PerFullWeekly = full
			tq.Per1PctWeekly = divideTokenMix(*full, 100.0)
			tq.HasWeekly = true
			usedConfigured = true
		}
	}

	if usedReported {
		tq.Basis = "reported"
	} else if usedHitCalibrated {
		tq.Basis = "hit_calibrated"
	} else if usedConfigured {
		tq.Basis = "configured"
	}

	// 3. Per Task & Per Chat (Session) vs Quota
	if summary.TotalTasks > 0 {
		perTask := divideTokenMix(windowTotals, float64(summary.TotalTasks))
		tq.PerTask = perTask
		if tq.Has5h && tq.PerFull5h != nil && tq.PerFull5h.TotalTokens > 0 {
			tq.Task5hQuotaPct = float64(perTask.TotalTokens) / float64(tq.PerFull5h.TotalTokens) * 100.0
			tq.HasTask5hQuotaPct = true
		}
		if tq.HasWeekly && tq.PerFullWeekly != nil && tq.PerFullWeekly.TotalTokens > 0 {
			tq.TaskWeeklyQuotaPct = float64(perTask.TotalTokens) / float64(tq.PerFullWeekly.TotalTokens) * 100.0
			tq.HasTaskWeeklyQuotaPct = true
		}
	}
	if summary.TotalSessions > 0 {
		perSess := divideTokenMix(windowTotals, float64(summary.TotalSessions))
		tq.PerSession = perSess
		if tq.Has5h && tq.PerFull5h != nil && tq.PerFull5h.TotalTokens > 0 {
			tq.Session5hQuotaPct = float64(perSess.TotalTokens) / float64(tq.PerFull5h.TotalTokens) * 100.0
			tq.HasSession5hQuotaPct = true
		}
		if tq.HasWeekly && tq.PerFullWeekly != nil && tq.PerFullWeekly.TotalTokens > 0 {
			tq.SessionWeeklyQuotaPct = float64(perSess.TotalTokens) / float64(tq.PerFullWeekly.TotalTokens) * 100.0
			tq.HasSessionWeeklyQuotaPct = true
		}
	}

	return tq
}

func addTokenMix(dst *TokenMix, add TokenMix) {
	dst.InputTokens += add.InputTokens
	dst.OutputTokens += add.OutputTokens
	dst.CacheReadTokens += add.CacheReadTokens
	dst.CacheWriteTokens += add.CacheWriteTokens
	dst.ReasoningTokens += add.ReasoningTokens
	dst.TotalTokens += add.TotalTokens
}

func scaleTokenMix(m TokenMix, factor float64) *TokenMix {
	return &TokenMix{
		InputTokens:      int64(math.Round(float64(m.InputTokens) * factor)),
		OutputTokens:     int64(math.Round(float64(m.OutputTokens) * factor)),
		CacheReadTokens:  int64(math.Round(float64(m.CacheReadTokens) * factor)),
		CacheWriteTokens: int64(math.Round(float64(m.CacheWriteTokens) * factor)),
		ReasoningTokens:  int64(math.Round(float64(m.ReasoningTokens) * factor)),
		TotalTokens:      int64(math.Round(float64(m.TotalTokens) * factor)),
	}
}

func divideTokenMix(m TokenMix, denom float64) *TokenMix {
	if denom <= 0 {
		return &TokenMix{}
	}
	return scaleTokenMix(m, 1.0/denom)
}
