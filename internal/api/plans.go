package api

import (
	"context"
	"fmt"
	"html/template"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/tokemon/tokemon/internal/database"
)

// PlansFleetSummary rolls up weekly/5-hour quota completion, burn trends,
// atomic task throughput, and blended API multiplier across all plans.
type PlansFleetSummary struct {
	PlanCount              int     `json:"plan_count"`
	TrackedCount           int     `json:"tracked_count"`
	AvgWeeklyCompletionPct float64 `json:"avg_weekly_completion_pct,omitempty"`
	HasAvgWeeklyCompletion bool    `json:"has_avg_weekly_completion"`
	AvgWeeklyTrendDeltaPts float64 `json:"avg_weekly_trend_delta_pts,omitempty"`
	HasWeeklyTrend         bool    `json:"has_weekly_trend"`
	WeeklyCapHits          int     `json:"weekly_cap_hits"`
	WeeklyCompletedCycles  int     `json:"weekly_completed_cycles"`
	WeeklyUnderUtilCount   int     `json:"weekly_under_util_count"`
	Median5hCompletionPct  float64 `json:"median_5h_completion_pct,omitempty"`
	HasMedian5hCompletion  bool    `json:"has_median_5h_completion"`
	FiveHourExhaustedCount int     `json:"five_hour_exhausted_count"`
	FiveHourTotalCount     int     `json:"five_hour_total_count"`
	TotalTasks             int64   `json:"total_tasks"`
	TotalSessions          int64   `json:"total_sessions"`
	TotalAPIUSD            float64 `json:"total_api_usd,omitempty"`
	TotalPlanUSD           float64 `json:"total_plan_usd,omitempty"`
	BlendedMultiplier      float64 `json:"blended_multiplier,omitempty"`
	HasBlendedMultiplier   bool    `json:"has_blended_multiplier"`
}

// PlansAPIResponse is the fast JSON payload served at GET /api/v1/plans.
type PlansAPIResponse struct {
	Filter                  database.AnalyticsQuery            `json:"filter"`
	Timezone                string                             `json:"timezone"`
	FleetSummary            PlansFleetSummary                  `json:"fleet_summary"`
	SubscriptionUtilization []database.SubscriptionUtilization `json:"subscription_utilization,omitempty"`
	Subscriptions           []database.SubscriptionROI         `json:"subscriptions,omitempty"`
	AccountEconomics        []database.AccountEconomicRow      `json:"account_economics,omitempty"`
	HarnessEconomics        []database.HarnessEconomicRow      `json:"harness_economics,omitempty"`
	RateLimits              *database.RateLimitForensics       `json:"rate_limits,omitempty"`
	UnattributedAPICostUSD  float64                            `json:"unattributed_api_cost_usd,omitempty"`
}

func buildPlansFleetSummary(f *database.InsightsForensics) PlansFleetSummary {
	var summary PlansFleetSummary
	if f == nil {
		return summary
	}

	var (
		weeklyWeightedSum float64
		weeklyWeight      int
		trendSum          float64
		trendCount        int
		fiveHourPcts      []float64
	)

	for _, u := range f.SubscriptionUtilization {
		summary.PlanCount++
		if u.Tracked {
			summary.TrackedCount++
		}
		summary.TotalTasks += u.Summary.TotalTasks
		summary.TotalSessions += u.Summary.TotalSessions
		if u.Summary.HasCost || u.Summary.TotalAPIUSD > 0 {
			summary.TotalAPIUSD += u.Summary.TotalAPIUSD
		}
		summary.TotalPlanUSD += u.Summary.TotalProratedPlanUSD

		if u.Completion != nil {
			summary.WeeklyCapHits += u.Completion.WeeklyCapHitCount
			summary.WeeklyCompletedCycles += u.Completion.WeeklyCompletedCycles
			summary.WeeklyUnderUtilCount += u.Completion.WeeklyUnderUtilCount
			summary.FiveHourExhaustedCount += u.Completion.FiveHourExhaustedCount
			summary.FiveHourTotalCount += u.Completion.FiveHourCount

			if u.Completion.HasWeeklyAvg {
				weight := u.Completion.WeeklyCompletedCycles
				if weight <= 0 {
					weight = 1
				}
				weeklyWeightedSum += u.Completion.WeeklyAvgCompletedPct * float64(weight)
				weeklyWeight += weight
			}
			if u.Completion.HasWeeklyTrend {
				trendSum += u.Completion.WeeklyTrendDeltaPts
				trendCount++
			}
			for _, w := range u.Completion.FiveHourWindows {
				fiveHourPcts = append(fiveHourPcts, w.CompletedPct)
			}
		}
	}

	if weeklyWeight > 0 {
		summary.AvgWeeklyCompletionPct = weeklyWeightedSum / float64(weeklyWeight)
		summary.HasAvgWeeklyCompletion = true
	}
	if trendCount > 0 {
		summary.AvgWeeklyTrendDeltaPts = trendSum / float64(trendCount)
		summary.HasWeeklyTrend = true
	}
	if len(fiveHourPcts) > 0 {
		sort.Float64s(fiveHourPcts)
		mid := len(fiveHourPcts) / 2
		if len(fiveHourPcts)%2 == 1 {
			summary.Median5hCompletionPct = fiveHourPcts[mid]
		} else {
			summary.Median5hCompletionPct = (fiveHourPcts[mid-1] + fiveHourPcts[mid]) / 2.0
		}
		summary.HasMedian5hCompletion = true
	}
	if summary.TotalPlanUSD > 0 && summary.TotalAPIUSD > 0 {
		summary.BlendedMultiplier = summary.TotalAPIUSD / summary.TotalPlanUSD
		summary.HasBlendedMultiplier = true
	}

	return summary
}

func plansQueryParams(query database.AnalyticsQuery) url.Values {
	values := url.Values{}
	if query.Period != "" {
		values.Set("period", query.Period)
	}
	if query.Machine != "" {
		values.Set("machine", query.Machine)
	}
	if query.Provider != "" {
		values.Set("provider", query.Provider)
	}
	if query.Model != "" {
		values.Set("model", query.Model)
	}
	if query.Tool != "" {
		values.Set("tool", query.Tool)
	}
	return values
}

func plansAPIURL(query database.AnalyticsQuery) string {
	return "/api/v1/plans?" + plansQueryParams(query).Encode()
}

// PlanValueGroups partitions SubscriptionUtilization entries into active accounts
// sorted by usage descending and idle accounts with zero activity in the window.
type PlanValueGroups struct {
	Active []database.SubscriptionUtilization
	Idle   []database.SubscriptionUtilization
}

func isIdleSubscriptionUtilization(u database.SubscriptionUtilization) bool {
	if u.Summary.TotalTokens > 0 || u.Summary.TotalTasks > 0 || u.Summary.TotalSessions > 0 {
		return false
	}
	if u.Summary.HasCost && u.Summary.TotalAPIUSD > 0 {
		return false
	}
	if u.Live5h != nil && (u.Live5h.HasPct || u.Live5h.UsedTokens > 0 || (u.Live5h.HasUsedAPIUSD && u.Live5h.UsedAPIUSD > 0)) {
		return false
	}
	if u.Live7d != nil && (u.Live7d.HasPct || u.Live7d.UsedTokens > 0 || (u.Live7d.HasUsedAPIUSD && u.Live7d.UsedAPIUSD > 0)) {
		return false
	}
	return true
}

func sortPlanValueByUsage(items []database.SubscriptionUtilization) {
	sort.Slice(items, func(i, j int) bool {
		if items[i].Summary.TotalTokens != items[j].Summary.TotalTokens {
			return items[i].Summary.TotalTokens > items[j].Summary.TotalTokens
		}
		if items[i].Summary.TotalAPIUSD != items[j].Summary.TotalAPIUSD {
			return items[i].Summary.TotalAPIUSD > items[j].Summary.TotalAPIUSD
		}
		if items[i].Summary.TotalTasks != items[j].Summary.TotalTasks {
			return items[i].Summary.TotalTasks > items[j].Summary.TotalTasks
		}
		if items[i].Tracked != items[j].Tracked {
			return items[i].Tracked
		}
		if items[i].Label != items[j].Label {
			return items[i].Label < items[j].Label
		}
		return items[i].Key < items[j].Key
	})
}

func partitionPlanValue(items []database.SubscriptionUtilization) PlanValueGroups {
	var groups PlanValueGroups
	for _, u := range items {
		if isIdleSubscriptionUtilization(u) {
			groups.Idle = append(groups.Idle, u)
		} else {
			groups.Active = append(groups.Active, u)
		}
	}
	sortPlanValueByUsage(groups.Active)
	sortPlanValueByUsage(groups.Idle)
	return groups
}

type utilRowData struct {
	Item       database.SubscriptionUtilization
	Account    *database.AccountEconomicRow
	Index      int
	CSRFToken  string
	CurrentURL string
	Timezone   string
}

func makeUtilRowData(page insightsPageData, u database.SubscriptionUtilization, idx int) utilRowData {
	return utilRowData{
		Item:       u,
		Account:    accountEconomicsForUtil(page.Forensics, u),
		Index:      idx,
		CSRFToken:  page.CSRFToken,
		CurrentURL: page.CurrentURL,
		Timezone:   page.Timezone,
	}
}

func accountEconomicsForUtil(f *database.InsightsForensics, u database.SubscriptionUtilization) *database.AccountEconomicRow {
	if f == nil || u.Tracked {
		return nil
	}
	for i := range f.AccountEconomics {
		acct := &f.AccountEconomics[i]
		if acct.AccountKey != "" && strings.EqualFold(acct.AccountKey, u.AccountKey) {
			return acct
		}
	}
	return nil
}

func hasHarnessEconomicsRows(f *database.InsightsForensics) bool {
	if f == nil {
		return false
	}
	for _, h := range f.HarnessEconomics {
		if h.HasCost && h.APICostUSD > 0 {
			return true
		}
	}
	return false
}

func (s *Server) plansPage(w http.ResponseWriter, r *http.Request) {
	s.renderInsightsPage(w, r, "value")
}

func buildPlansAPIResponse(result database.Insights) PlansAPIResponse {
	resp := PlansAPIResponse{
		Filter:       result.Filter,
		Timezone:     result.Timezone,
		FleetSummary: buildPlansFleetSummary(result.Forensics),
	}
	if result.Forensics != nil {
		resp.SubscriptionUtilization = result.Forensics.SubscriptionUtilization
		resp.Subscriptions = result.Forensics.Subscriptions
		resp.AccountEconomics = result.Forensics.AccountEconomics
		resp.HarnessEconomics = result.Forensics.HarnessEconomics
		resp.RateLimits = result.Forensics.RateLimits
		resp.UnattributedAPICostUSD = result.Forensics.UnattributedAPICostUSD
	}
	return resp
}

func (s *Server) plansAPI(w http.ResponseWriter, r *http.Request) {
	result, err := s.cachedInsightsForScope(r.Context(), analyticsQueryFromRequest(r), "value")
	if err != nil {
		if clientGone(err) {
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	writeJSON(w, http.StatusOK, buildPlansAPIResponse(result))
}

// --- Completion Trend SVG Renderers & Formatters ---

func formatDurationMinutes(mins float64) string {
	if mins <= 0 {
		return "0m"
	}
	totalMins := int(math.Round(mins))
	if totalMins < 60 {
		return fmt.Sprintf("%dm", totalMins)
	}
	hours := totalMins / 60
	rem := totalMins % 60
	if rem == 0 {
		return fmt.Sprintf("%dh", hours)
	}
	return fmt.Sprintf("%dh %dm", hours, rem)
}

func formatTrendDelta(pts float64) string {
	rounded := int(math.Round(pts))
	if rounded == 0 {
		return "0 pts"
	}
	return fmt.Sprintf("%+d pts", rounded)
}

func formatTokenMixShort(m *database.TokenMix) string {
	if m == nil || m.TotalTokens <= 0 {
		return "—"
	}
	var parts []string
	if m.InputTokens > 0 || m.OutputTokens > 0 || m.CacheReadTokens > 0 {
		parts = append(parts, compact(m.InputTokens)+" in", compact(m.OutputTokens)+" out")
		if m.CacheReadTokens > 0 {
			parts = append(parts, compact(m.CacheReadTokens)+" cache")
		}
	} else {
		parts = append(parts, compact(m.TotalTokens)+" tok")
	}
	return strings.Join(parts, " · ")
}

func formatPaceProjection(w *database.LiveQuotaWindow, locName string) string {
	if w == nil || !w.HasPct || w.ResetPassed || !w.HasPace {
		return ""
	}
	loc := time.UTC
	if strings.TrimSpace(locName) != "" {
		if loaded, err := time.LoadLocation(strings.TrimSpace(locName)); err == nil {
			loc = loaded
		}
	}

	var parts []string
	isWeekly := w.WindowMinutes >= 1440
	if isWeekly {
		daysTotal := float64(w.WindowMinutes) / (24.0 * 60.0)
		daysElapsed := (w.ElapsedPct / 100.0) * daysTotal
		parts = append(parts, fmt.Sprintf("Day %.1f / %.0f", daysElapsed, daysTotal))
	} else if w.WindowMinutes > 0 {
		minsTotal := float64(w.WindowMinutes)
		minsElapsed := (w.ElapsedPct / 100.0) * minsTotal
		parts = append(parts, formatDurationMinutes(minsElapsed)+" / "+formatDurationMinutes(minsTotal))
	}

	parts = append(parts, formatTrendDelta(w.PaceDeltaPct))

	if w.UsedPct >= 99.0 {
		parts = append(parts, "At cap (100%)")
	} else if w.ProjectedEndPct >= 100.0 && w.ProjectedHitUnix > 0 {
		timeLayout := "15:04"
		if isWeekly {
			timeLayout = "Mon 15:04"
		}
		hitStr := time.Unix(w.ProjectedHitUnix, 0).In(loc).Format(timeLayout)
		parts = append(parts, "On pace for 100% by "+hitStr)
	} else if w.ProjectedEndPct > 0 {
		spare := math.Max(0, 100.0-w.ProjectedEndPct)
		parts = append(parts, fmt.Sprintf("On pace for %.0f%% · %.0f%% spare", w.ProjectedEndPct, spare))
	}

	return strings.Join(parts, " · ")
}

func shortCycleAxisDate(rawDate, fallbackLabel string) string {
	if t, err := time.Parse("2006-01-02", strings.TrimSpace(rawDate)); err == nil {
		return t.Format("Jan 2")
	}
	return shortSeriesLabel(fallbackLabel, 8)
}

// renderWeeklyCycleCompletionHTML renders chronological vertical bars (0% -> 100%)
// per actual 7-day reset cycle with cap/guide lines, distinct fills, tooltips,
// and an accessible screen-reader data table.
func renderWeeklyCycleCompletionHTML(c *database.CompletionTrends, label string) template.HTML {
	if c == nil || len(c.WeeklyCycles) == 0 {
		return ""
	}
	cycles := c.WeeklyCycles
	if len(cycles) > 24 {
		cycles = cycles[len(cycles)-24:]
	}

	const (
		width    = 480.0
		height   = 188.0
		padL     = 38.0
		padR     = 12.0
		padT     = 14.0
		padB     = 26.0
		axisFont = 8.5
	)
	plotW := width - padL - padR
	plotH := height - padT - padB
	plotRight := width - padR
	baseY := padT + plotH
	step := plotW / float64(len(cycles))
	barW := math.Min(28.0, math.Max(6.0, step*0.64))

	yFor := func(pct float64) float64 {
		clamped := math.Max(0, math.Min(100, pct))
		return padT + plotH*(1.0-clamped/100.0)
	}

	title := fmt.Sprintf("Weekly reset-cycle completion for %s across %d cycle(s)", label, len(cycles))
	var b strings.Builder
	b.WriteString(`<div class="viz-chart comp-chart">`)
	b.WriteString(`<div class="viz-legend-bar"><div class="viz-legend" aria-label="Weekly completion legend">`)
	b.WriteString(`<span class="viz-legend-item"><i class="viz-swatch" style="background:#ffd37a" aria-hidden="true"></i>Capped (&ge;99%)</span>`)
	b.WriteString(`<span class="viz-legend-item"><i class="viz-swatch" style="background:#ff9a6b" aria-hidden="true"></i>Healthy (50–98%)</span>`)
	b.WriteString(`<span class="viz-legend-item"><i class="viz-swatch" style="background:#a8573f" aria-hidden="true"></i>Under 50%</span>`)
	b.WriteString(`<span class="viz-legend-item"><i class="viz-swatch" style="background:#7fa7c5" aria-hidden="true"></i>Current (Now)</span>`)
	b.WriteString(`</div></div>`)

	fmt.Fprintf(&b, `<svg class="viz-svg" viewBox="0 0 %.0f %.0f" role="img" aria-label="%s"><title>%s</title>`,
		width, height, template.HTMLEscapeString(title), template.HTMLEscapeString(title))

	// Horizontal reference lines (0%, 50%, 100%)
	for _, tick := range []float64{0, 50, 100} {
		y := yFor(tick)
		stroke := "#352f42"
		dash := ""
		if tick == 50 {
			stroke = "#262b24"
			dash = ` stroke-dasharray="3 3"`
		} else if tick == 100 {
			stroke = "#ffd37a"
			dash = ` stroke-dasharray="4 3"`
		}
		fmt.Fprintf(&b, `<line x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f" stroke="%s" stroke-opacity="0.7" stroke-width="1"%s/>`,
			padL, y, plotRight, y, stroke, dash)
		fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" text-anchor="end" fill="#b0a2b4" font-size="%.1f" font-family="ui-sans-serif,system-ui,sans-serif">%.0f%%</text>`,
			padL-6, y+3, axisFont, tick)
	}

	// Chronological bars
	for i, cy := range cycles {
		cx := padL + (float64(i)+0.5)*step
		x := cx - barW/2.0
		pct := math.Max(0, math.Min(100, cy.CompletedPct))
		h := 2.0
		if pct > 0 {
			h = math.Max(3.0, (pct/100.0)*plotH)
		}
		y := baseY - h

		fill := "#a8573f"
		extra := ""
		if cy.IsCurrent {
			fill = "#7fa7c5"
			extra = ` stroke="#ff9a6b" stroke-width="1" stroke-dasharray="2 2"`
		} else if cy.HitCap || pct >= 99.0 {
			fill = "#ffd37a"
		} else if pct >= 50.0 {
			fill = "#ff9a6b"
		}

		tipParts := []string{
			fmt.Sprintf("%s (reset %s)", cy.Label, shortCycleAxisDate(cy.ResetDate, cy.ResetDate)),
			fmt.Sprintf("%.0f%% used", cy.CompletedPct),
			fmt.Sprintf("%.0f%% unused", cy.UnusedPct),
		}
		if cy.IsCurrent {
			tipParts[0] += " [Now]"
		}
		if cy.HasHoursToCap {
			tipParts = append(tipParts, fmt.Sprintf("hit cap in %.1fd", cy.HoursToCap/24.0))
		}
		if cy.HasCost {
			tipParts = append(tipParts, money(cy.UsedAPIUSD)+" API")
		} else if cy.UsedTokens > 0 {
			tipParts = append(tipParts, compact(cy.UsedTokens)+" tok")
		}
		if cy.HasCapUSD && cy.UnusedCapUSD > 0 {
			tipParts = append(tipParts, "~"+money(cy.UnusedCapUSD)+" unused")
		}
		tip := strings.Join(tipParts, " · ")

		fmt.Fprintf(&b, `<rect class="viz-vbar-bar" style="--i:%d" x="%.1f" y="%.1f" width="%.1f" height="%.1f" rx="2" fill="%s"%s><title>%s</title></rect>`,
			i, x, y, barW, h, fill, extra, template.HTMLEscapeString(tip))
	}

	// Non-overlapping X-axis reset dates
	maxLabels := int(math.Floor(plotW / 54.0))
	if maxLabels < 2 {
		maxLabels = 2
	}
	stride := 1
	if len(cycles) > maxLabels {
		stride = int(math.Ceil(float64(len(cycles)) / float64(maxLabels)))
	}
	lastShownX := -999.0
	for i, cy := range cycles {
		isLast := i == len(cycles)-1
		if i%stride != 0 && !isLast {
			continue
		}
		cx := padL + (float64(i)+0.5)*step
		if !isLast && cx-lastShownX < 46.0 {
			continue
		}
		if isLast && len(cycles) > 1 && cx-lastShownX < 34.0 {
			continue
		}
		lbl := shortCycleAxisDate(cy.ResetDate, cy.Label)
		if cy.IsCurrent {
			lbl = "Now"
		}
		anchor := "middle"
		if i == 0 && len(cycles) > 2 {
			anchor = "start"
			cx = math.Max(padL, cx-barW/2.0)
		} else if isLast && len(cycles) > 2 {
			anchor = "end"
			cx = math.Min(plotRight, cx+barW/2.0)
		}
		fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" text-anchor="%s" fill="#b0a2b4" font-size="%.1f" font-family="ui-sans-serif,system-ui,sans-serif">%s</text>`,
			cx, height-7, anchor, axisFont, template.HTMLEscapeString(lbl))
		lastShownX = cx
	}

	b.WriteString(`</svg>`)

	// Screen-reader accessible summary table
	b.WriteString(`<div class="sr-only"><table><caption>` + template.HTMLEscapeString(title) + `</caption><thead><tr><th scope="col">Cycle</th><th scope="col">Reset Date</th><th scope="col">Completed %</th><th scope="col">Status</th></tr></thead><tbody>`)
	for _, cy := range cycles {
		status := "Completed"
		if cy.IsCurrent {
			status = "In progress"
		} else if cy.HitCap {
			status = "Hit cap"
		}
		fmt.Fprintf(&b, `<tr><th scope="row">%s</th><td>%s</td><td>%.0f%%</td><td>%s</td></tr>`,
			template.HTMLEscapeString(cy.Label),
			template.HTMLEscapeString(cy.ResetDate),
			cy.CompletedPct,
			status)
	}
	b.WriteString(`</tbody></table></div></div>`)
	return template.HTML(b.String())
}

// renderWeeklyPaceCurveHTML renders a 0..100% elapsed (Day 0 -> Day 7) by
// 0..100% weekly quota used SVG with a dashed 1:1 steady-pace diagonal,
// faint past-cycle curves (up to 4), and a crisp accent curve + endpoint dot
// for the current live cycle (or latest completed cycle).
func renderWeeklyPaceCurveHTML(c *database.CompletionTrends, label string) template.HTML {
	if c == nil || len(c.WeeklyPaceCurves) == 0 {
		return ""
	}

	curves := c.WeeklyPaceCurves
	activeIdx := -1
	for i, cv := range curves {
		if cv.IsCurrent {
			activeIdx = i
		}
	}
	if activeIdx < 0 {
		activeIdx = len(curves) - 1
	}

	var pastCurves []database.WeeklyPaceCurve
	for i, cv := range curves {
		if i == activeIdx {
			continue
		}
		pastCurves = append(pastCurves, cv)
	}
	if len(pastCurves) > 4 {
		pastCurves = pastCurves[len(pastCurves)-4:]
	}
	activeCurve := curves[activeIdx]

	const (
		width    = 480.0
		height   = 188.0
		padL     = 38.0
		padR     = 14.0
		padT     = 14.0
		padB     = 26.0
		axisFont = 8.5
	)
	plotW := width - padL - padR
	plotH := height - padT - padB
	plotRight := width - padR
	baseY := padT + plotH

	xFor := func(elapsedPct float64) float64 {
		clamped := math.Max(0, math.Min(100, elapsedPct))
		return padL + (clamped/100.0)*plotW
	}
	yFor := func(usedPct float64) float64 {
		clamped := math.Max(0, math.Min(100, usedPct))
		return padT + plotH*(1.0-clamped/100.0)
	}

	activeTitle := activeCurve.Label
	if activeCurve.IsCurrent {
		activeTitle += " (current)"
	}
	title := fmt.Sprintf("Weekly burn-down pace curves for %s (%s)", label, activeTitle)

	var b strings.Builder
	b.WriteString(`<div class="viz-chart comp-chart">`)
	b.WriteString(`<div class="viz-legend-bar"><div class="viz-legend" aria-label="Weekly pace curve legend">`)
	b.WriteString(`<span class="viz-legend-item"><i class="rl-swatch-dash" aria-hidden="true"></i>1:1 steady pace</span>`)
	if len(pastCurves) > 0 {
		b.WriteString(`<span class="viz-legend-item"><i class="viz-swatch" style="background:#a8573f" aria-hidden="true"></i>Past cycles</span>`)
	}
	activeLegendLabel := "Latest cycle"
	if activeCurve.IsCurrent {
		activeLegendLabel = "Current cycle"
	}
	fmt.Fprintf(&b, `<span class="viz-legend-item"><i class="viz-swatch" style="background:#ff9a6b" aria-hidden="true"></i>%s (%s)</span>`,
		activeLegendLabel, template.HTMLEscapeString(shortSeriesLabel(activeCurve.Label, 14)))
	b.WriteString(`</div></div>`)

	fmt.Fprintf(&b, `<svg class="viz-svg" viewBox="0 0 %.0f %.0f" role="img" aria-label="%s"><title>%s</title>`,
		width, height, template.HTMLEscapeString(title), template.HTMLEscapeString(title))

	// Gridlines & Y ticks
	for _, tick := range []float64{0, 50, 100} {
		y := yFor(tick)
		stroke := "#352f42"
		dash := ""
		if tick == 50 {
			stroke = "#262b24"
			dash = ` stroke-dasharray="3 3"`
		} else if tick == 100 {
			stroke = "#ffd37a"
			dash = ` stroke-dasharray="4 3"`
		}
		fmt.Fprintf(&b, `<line x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f" stroke="%s" stroke-opacity="0.65" stroke-width="1"%s/>`,
			padL, y, plotRight, y, stroke, dash)
		fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" text-anchor="end" fill="#b0a2b4" font-size="%.1f" font-family="ui-sans-serif,system-ui,sans-serif">%.0f%%</text>`,
			padL-6, y+3, axisFont, tick)
	}

	// X-axis day ticks (Day 0 -> Day 7)
	xTicks := []struct {
		pct    float64
		lbl    string
		anchor string
	}{
		{0, "Day 0", "start"},
		{200.0 / 7.0, "Day 2", "middle"},
		{400.0 / 7.0, "Day 4", "middle"},
		{100, "Day 7", "end"},
	}
	for _, xt := range xTicks {
		x := xFor(xt.pct)
		if xt.pct > 0 && xt.pct < 100 {
			fmt.Fprintf(&b, `<line x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f" stroke="#262b24" stroke-width="1" stroke-dasharray="3 3"/>`,
				x, padT, x, baseY)
		}
		fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" text-anchor="%s" fill="#b0a2b4" font-size="%.1f" font-family="ui-sans-serif,system-ui,sans-serif">%s</text>`,
			x, height-7, xt.anchor, axisFont, xt.lbl)
	}

	// 1:1 steady-pace diagonal
	fmt.Fprintf(&b, `<line x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f" stroke="#b0a2b4" stroke-opacity="0.55" stroke-width="1.3" stroke-dasharray="4 4"/>`,
		xFor(0), yFor(0), xFor(100), yFor(100))

	// Faint past curves
	for _, cv := range pastCurves {
		if len(cv.Points) < 2 {
			continue
		}
		pts := make([]string, 0, len(cv.Points))
		for _, pt := range cv.Points {
			pts = append(pts, fmt.Sprintf("%.1f,%.1f", xFor(pt.ElapsedPct), yFor(pt.UsedPct)))
		}
		lastPt := cv.Points[len(cv.Points)-1]
		tip := fmt.Sprintf("%s · %.0f%% used at %.0f%% elapsed", cv.Label, lastPt.UsedPct, lastPt.ElapsedPct)
		fmt.Fprintf(&b, `<polyline fill="none" stroke="#b0a2b4" stroke-opacity="0.38" stroke-width="1.3" stroke-linejoin="round" stroke-linecap="round" points="%s"><title>%s</title></polyline>`,
			strings.Join(pts, " "), template.HTMLEscapeString(tip))
	}

	// Active/latest curve + endpoint dot
	if len(activeCurve.Points) > 0 {
		pts := make([]string, 0, len(activeCurve.Points))
		for _, pt := range activeCurve.Points {
			pts = append(pts, fmt.Sprintf("%.1f,%.1f", xFor(pt.ElapsedPct), yFor(pt.UsedPct)))
		}
		lastPt := activeCurve.Points[len(activeCurve.Points)-1]
		accentColor := "#ff9a6b"
		if lastPt.UsedPct >= 95.0 {
			accentColor = "#ffd37a"
		}
		if len(pts) >= 2 {
			fmt.Fprintf(&b, `<polyline class="viz-line-path" pathLength="100" fill="none" stroke="%s" stroke-width="2.2" stroke-linejoin="round" stroke-linecap="round" points="%s"/>`,
				accentColor, strings.Join(pts, " "))
		}
		ex := xFor(lastPt.ElapsedPct)
		ey := yFor(lastPt.UsedPct)
		tip := fmt.Sprintf("%s · %.0f%% used at %.0f%% elapsed (Day %.1f / 7)",
			activeCurve.Label, lastPt.UsedPct, lastPt.ElapsedPct, (lastPt.ElapsedPct/100.0)*7.0)
		fmt.Fprintf(&b, `<circle class="viz-dot" cx="%.1f" cy="%.1f" r="4.2" fill="%s" stroke="#15121b" stroke-width="1.4"><title>%s</title></circle>`,
			ex, ey, accentColor, template.HTMLEscapeString(tip))
	}

	b.WriteString(`</svg>`)

	// Screen-reader accessible summary
	b.WriteString(`<div class="sr-only"><table><caption>` + template.HTMLEscapeString(title) + `</caption><thead><tr><th scope="col">Cycle</th><th scope="col">Elapsed %</th><th scope="col">Quota Used %</th></tr></thead><tbody>`)
	for _, cv := range curves {
		if len(cv.Points) == 0 {
			continue
		}
		lastPt := cv.Points[len(cv.Points)-1]
		rowLbl := cv.Label
		if cv.IsCurrent {
			rowLbl += " (current)"
		}
		fmt.Fprintf(&b, `<tr><th scope="row">%s</th><td>%.0f%%</td><td>%.0f%%</td></tr>`,
			template.HTMLEscapeString(rowLbl), lastPt.ElapsedPct, lastPt.UsedPct)
	}
	b.WriteString(`</tbody></table></div></div>`)
	return template.HTML(b.String())
}

// renderFiveHourCompletionHTML renders compact chronological 5-hour completion
// bars (0% -> 100% fill height), a subtle dashed median line, warm highlight on
// exhausted (>=95%) windows, tooltips, and an accessible screen-reader summary.
func renderFiveHourCompletionHTML(c *database.CompletionTrends, label string) template.HTML {
	if c == nil || len(c.FiveHourWindows) == 0 {
		return ""
	}
	windows := c.FiveHourWindows
	if len(windows) > 48 {
		windows = windows[len(windows)-48:]
	}

	const (
		width    = 960.0
		height   = 152.0
		padL     = 40.0
		padR     = 14.0
		padT     = 12.0
		padB     = 24.0
		axisFont = 8.5
	)
	plotW := width - padL - padR
	plotH := height - padT - padB
	plotRight := width - padR
	baseY := padT + plotH
	step := plotW / float64(len(windows))
	barW := math.Min(20.0, math.Max(4.0, step*0.66))

	yFor := func(pct float64) float64 {
		clamped := math.Max(0, math.Min(100, pct))
		return padT + plotH*(1.0-clamped/100.0)
	}

	title := fmt.Sprintf("5-hour window completion history for %s across %d window(s)", label, len(windows))
	var b strings.Builder
	b.WriteString(`<div class="viz-chart comp-chart">`)
	b.WriteString(`<div class="viz-legend-bar"><div class="viz-legend" aria-label="5-hour completion legend">`)
	b.WriteString(`<span class="viz-legend-item"><i class="viz-swatch" style="background:#ffd37a" aria-hidden="true"></i>Exhausted (&ge;95%)</span>`)
	b.WriteString(`<span class="viz-legend-item"><i class="viz-swatch" style="background:#ff9a6b" aria-hidden="true"></i>Under cap (&lt;95%)</span>`)
	if c.HasFiveHourMedian {
		fmt.Fprintf(&b, `<span class="viz-legend-item"><i class="rl-swatch-dash" aria-hidden="true"></i>Median %.0f%%</span>`, c.FiveHourMedianPct)
	}
	b.WriteString(`</div></div>`)

	fmt.Fprintf(&b, `<svg class="viz-svg" viewBox="0 0 %.0f %.0f" role="img" aria-label="%s"><title>%s</title>`,
		width, height, template.HTMLEscapeString(title), template.HTMLEscapeString(title))

	for _, tick := range []float64{0, 50, 100} {
		y := yFor(tick)
		stroke := "#352f42"
		dash := ""
		if tick == 50 {
			stroke = "#262b24"
			dash = ` stroke-dasharray="3 3"`
		} else if tick == 100 {
			stroke = "#51485f"
			dash = ` stroke-dasharray="3 3"`
		}
		fmt.Fprintf(&b, `<line x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f" stroke="%s" stroke-width="1"%s/>`,
			padL, y, plotRight, y, stroke, dash)
		fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" text-anchor="end" fill="#b0a2b4" font-size="%.1f" font-family="ui-sans-serif,system-ui,sans-serif">%.0f%%</text>`,
			padL-6, y+3, axisFont, tick)
	}

	// Bars
	for i, w := range windows {
		cx := padL + (float64(i)+0.5)*step
		x := cx - barW/2.0
		pct := math.Max(0, math.Min(100, w.CompletedPct))
		h := 2.0
		if pct > 0 {
			h = math.Max(3.0, (pct/100.0)*plotH)
		}
		y := baseY - h

		fill := "#ff9a6b"
		if w.HitCap || pct >= 95.0 {
			fill = "#ffd37a"
		} else if w.IsCurrent {
			fill = "#7fa7c5"
		}

		tipParts := []string{
			w.Label,
			fmt.Sprintf("%.0f%% used", w.CompletedPct),
		}
		if w.IsCurrent {
			tipParts[0] += " [Now]"
		}
		if w.HasTimeToCap {
			tipParts = append(tipParts, "cap in "+formatDurationMinutes(w.MinutesToCap))
		}
		if w.HasCost {
			tipParts = append(tipParts, money(w.UsedAPIUSD)+" API")
		} else if w.UsedTokens > 0 {
			tipParts = append(tipParts, compact(w.UsedTokens)+" tok")
		}
		tip := strings.Join(tipParts, " · ")

		fmt.Fprintf(&b, `<rect class="viz-vbar-bar" style="--i:%d" x="%.1f" y="%.1f" width="%.1f" height="%.1f" rx="1.5" fill="%s"><title>%s</title></rect>`,
			i, x, y, barW, h, fill, template.HTMLEscapeString(tip))
	}

	// Median dashed line rendered on top so it remains clearly legible
	if c.HasFiveHourMedian {
		medY := yFor(c.FiveHourMedianPct)
		fmt.Fprintf(&b, `<line x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f" stroke="#fff1e3" stroke-opacity="0.7" stroke-width="1.3" stroke-dasharray="5 4"><title>Median 5h completion: %.0f%%</title></line>`,
			padL, medY, plotRight, medY, c.FiveHourMedianPct)
	}

	// Non-overlapping X-axis date/time labels
	maxLabels := 6
	stride := 1
	if len(windows) > maxLabels {
		stride = int(math.Ceil(float64(len(windows)) / float64(maxLabels)))
	}
	lastShownX := -999.0
	for i, w := range windows {
		isLast := i == len(windows)-1
		if i%stride != 0 && !isLast {
			continue
		}
		cx := padL + (float64(i)+0.5)*step
		if !isLast && cx-lastShownX < 70.0 {
			continue
		}
		if isLast && len(windows) > 1 && cx-lastShownX < 54.0 {
			continue
		}
		lbl := w.Label
		if w.IsCurrent {
			lbl = "Now"
		}
		anchor := "middle"
		if i == 0 && len(windows) > 2 {
			anchor = "start"
			cx = math.Max(padL, cx-barW/2.0)
		} else if isLast && len(windows) > 2 {
			anchor = "end"
			cx = math.Min(plotRight, cx+barW/2.0)
		}
		fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" text-anchor="%s" fill="#b0a2b4" font-size="%.1f" font-family="ui-sans-serif,system-ui,sans-serif">%s</text>`,
			cx, height-6, anchor, axisFont, template.HTMLEscapeString(lbl))
		lastShownX = cx
	}

	b.WriteString(`</svg>`)

	// Screen-reader accessible summary table
	b.WriteString(`<div class="sr-only"><table><caption>` + template.HTMLEscapeString(title) + `</caption><thead><tr><th scope="col">Window</th><th scope="col">Fill %</th><th scope="col">Status</th></tr></thead><tbody>`)
	for _, w := range windows {
		status := "Under cap"
		if w.HitCap || w.CompletedPct >= 95.0 {
			status = "Exhausted"
		} else if w.IsCurrent {
			status = "In progress"
		}
		fmt.Fprintf(&b, `<tr><th scope="row">%s</th><td>%.0f%%</td><td>%s</td></tr>`,
			template.HTMLEscapeString(w.Label), w.CompletedPct, status)
	}
	b.WriteString(`</tbody></table></div></div>`)
	return template.HTML(b.String())
}

// The billing list is independent of the Insights date and usage filters.
// A quiet subscription still belongs in the monthly total.
type planHome struct {
	CSRFToken                                  string
	Notice                                     string
	Facets                                     database.AnalyticsFacets
	Accounts                                   []aliasRow
	MachineAliases                             map[string]string
	DetectedUntracked                          []settingsDetectedAccountRow
	MonthlyUSD                                 float64
	Paid, Metered, Trials, Included, Scheduled []planEntry
	History                                    []settingsSubscriptionRow
	// Meters compares provider dollar meters with the local ledger; it is nil
	// when no provider publishes one.
	Meters *planMeterFold
}

type planEntry struct {
	Plan  settingsSubscriptionRow
	Usage *database.SubscriptionUtilization
}

func (s *Server) buildPlanHome(ctx context.Context, page *insightsPageData, aliases map[string]string) (*planHome, error) {
	subs, err := s.store.ListSubscriptions(ctx)
	if err != nil {
		return nil, err
	}
	detected, err := s.store.ListDetectedAccounts(ctx)
	if err != nil {
		return nil, err
	}
	observed, err := s.store.ObservedAccounts(ctx)
	if err != nil {
		return nil, err
	}
	loc := s.store.Location()
	today := time.Now().In(loc).Format("2006-01-02")
	current, history := settingsSubscriptionRows(subs, today, aliases)
	home := &planHome{
		CSRFToken: page.CSRFToken, Facets: page.Facets, MachineAliases: page.MachineAliases,
		Accounts:          accountAliasRows(observed, aliases, page.MachineAliases),
		DetectedUntracked: settingsDetectedUntrackedRows(detected, today),
		History:           history,
	}
	meters, err := s.buildPlanMeters(ctx, loc)
	if err != nil {
		return nil, err
	}
	home.Meters = meters
	firstUsage := make(map[string]string)
	for _, account := range observed {
		if t, err := time.Parse(time.RFC3339Nano, account.FirstUsedAt); err == nil {
			firstUsage[strings.ToLower(account.AccountKey)] = t.In(loc).Format("2006-01-02")
		}
	}
	for i := range home.DetectedUntracked {
		row := &home.DetectedUntracked[i]
		if row.DefaultStart == "" {
			row.EstimatedStart = firstUsage[strings.ToLower(row.AccountKey)]
		}
	}
	usage := make(map[string]*database.SubscriptionUtilization)
	if page.Forensics != nil {
		for i := range page.Forensics.SubscriptionUtilization {
			item := &page.Forensics.SubscriptionUtilization[i]
			if item.SubscriptionID != "" {
				usage[item.SubscriptionID] = item
			}
		}
	}
	for _, row := range current {
		row.CSRFToken = page.CSRFToken
		entry := planEntry{row, usage[row.ID]}
		switch {
		case !row.IsActive:
			home.Scheduled = append(home.Scheduled, entry)
		case row.BillingMode == database.BillingModeAPI:
			home.Metered = append(home.Metered, entry)
		case row.BillingMode == database.BillingModeTrial:
			home.Trials = append(home.Trials, entry)
		case row.BillingMode == database.BillingModeFree || row.BillingMode == database.BillingModeLocal:
			home.Included = append(home.Included, entry)
		default:
			home.Paid = append(home.Paid, entry)
			home.MonthlyUSD += row.MonthlyUSD
		}
	}
	return home, nil
}

type planForm struct {
	database.Subscription
	Prefix, Action, Token string
}

func (h *planHome) AddForm() planForm {
	return planForm{Prefix: "sub-new", Action: "create", Token: h.CSRFToken}
}

func (r settingsSubscriptionRow) EditForm() planForm {
	return planForm{Subscription: r.Subscription, Prefix: "sub-" + r.ID, Action: "update", Token: r.CSRFToken}
}

func (r settingsSubscriptionRow) ChangeForm() planForm {
	f := r.EditForm()
	f.Prefix = "sub-change-" + r.ID
	f.Action = "change"
	f.EndDate = ""
	return f
}
