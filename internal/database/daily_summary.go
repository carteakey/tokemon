package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/tokemon/tokemon/internal/usage"
)

// ErrInvalidDailySummaryDate indicates a caller supplied a malformed date
// parameter (expected YYYY-MM-DD).
var ErrInvalidDailySummaryDate = errors.New("invalid daily summary date; expected YYYY-MM-DD")

// DailyBreakdown is a metadata-only usage slice for one dimension (project,
// harness, model, or machine) on a single local calendar day.
type DailyBreakdown struct {
	Name     string  `json:"name"`
	Tokens   int64   `json:"tokens"`
	Events   int64   `json:"events"`
	Sessions int64   `json:"sessions"`
	Share    float64 `json:"share"`
}

// DailyLargestSession identifies the highest-token session recorded on the
// target local day using usage metadata only (no prompts, responses, or titles).
type DailyLargestSession struct {
	SessionID string  `json:"session_id,omitempty"`
	Project   string  `json:"project,omitempty"`
	Tool      string  `json:"tool,omitempty"`
	Model     string  `json:"model,omitempty"`
	Machine   string  `json:"machine,omitempty"`
	Provider  string  `json:"provider,omitempty"`
	Tokens    int64   `json:"tokens"`
	Events    int64   `json:"events"`
	Share     float64 `json:"share"`
}

// DailyDeltas compares the target local day against the previous local day
// and the trailing 7-day average ([D-7, D)).
type DailyDeltas struct {
	PreviousDate        string   `json:"previous_date"`
	PreviousTokens      int64    `json:"previous_tokens"`
	PreviousEvents      int64    `json:"previous_events"`
	PreviousSessions    int64    `json:"previous_sessions"`
	HasPreviousDayData  bool     `json:"has_previous_day_data"`
	TokenDelta          int64    `json:"token_delta"`
	TokenDeltaPct       *float64 `json:"token_delta_pct,omitempty"`
	SevenDayTotalTokens int64    `json:"seven_day_total_tokens"`
	SevenDayAvgTokens   float64  `json:"seven_day_avg_tokens"`
	SevenDayActiveDays  int      `json:"seven_day_active_days"`
	HasPrior7DayData    bool     `json:"has_prior_7d_data"`
	SevenDayDeltaTokens float64  `json:"seven_day_delta_tokens"`
	SevenDayDeltaPct    *float64 `json:"seven_day_delta_pct,omitempty"`
}

// DayOverDayLabel formats the percentage change vs the previous day, or an
// empty string when the previous day had no priced/known token baseline.
func (d DailyDeltas) DayOverDayLabel() string {
	if d.TokenDeltaPct == nil {
		return ""
	}
	return fmt.Sprintf("%+.1f%%", *d.TokenDeltaPct)
}

// SevenDayAvgLabel formats the percentage change vs the trailing 7-day daily
// average, or an empty string when the trailing 7-day baseline is zero.
func (d DailyDeltas) SevenDayAvgLabel() string {
	if d.SevenDayDeltaPct == nil {
		return ""
	}
	return fmt.Sprintf("%+.1f%%", *d.SevenDayDeltaPct)
}

// DailySummary is a strictly metadata-only digest for one local calendar day.
type DailySummary struct {
	Date           string               `json:"date"`
	Timezone       string               `json:"timezone"`
	Tokens         int64                `json:"tokens"`
	InputTokens    int64                `json:"input_tokens"`
	OutputTokens   int64                `json:"output_tokens"`
	CacheTokens    int64                `json:"cache_tokens"`
	Events         int64                `json:"events"`
	UnknownEvents  int64                `json:"unknown_events,omitempty"`
	Sessions       int64                `json:"sessions"`
	EstimatedCost  CostSummary          `json:"estimated_cost"`
	FirstActivity  string               `json:"first_activity,omitempty"`
	LastActivity   string               `json:"last_activity,omitempty"`
	Projects       []DailyBreakdown     `json:"projects,omitempty"`
	Harnesses      []DailyBreakdown     `json:"harnesses,omitempty"`
	Models         []DailyBreakdown     `json:"models,omitempty"`
	Machines       []DailyBreakdown     `json:"machines,omitempty"`
	LargestSession *DailyLargestSession `json:"largest_session,omitempty"`
	Deltas         DailyDeltas          `json:"deltas"`
	DataQuality    InsightDataQuality   `json:"data_quality"`
}

// DailyBulletOptions customizes how deterministic bullets render display
// names and token counts. Zero-value functions fall back to built-in defaults.
type DailyBulletOptions struct {
	FormatHarness func(string) string
	FormatModel   func(string) string
	FormatMachine func(string) string
	FormatTokens  func(int64) string
	FormatMoney   func(float64) string
}

// DailySummary computes the metadata-only daily summary for date (YYYY-MM-DD in
// the store's reporting location), defaulting to today when date is empty.
func (s *Store) DailySummary(ctx context.Context, date string) (DailySummary, error) {
	return s.DailySummaryAt(ctx, date, time.Now())
}

// DailySummaryAt computes the metadata-only daily summary for date relative to
// now in the store's reporting location.
func (s *Store) DailySummaryAt(ctx context.Context, date string, now time.Time) (DailySummary, error) {
	if s == nil {
		return DailySummary{}, errors.New("database store is nil")
	}
	loc := s.reportingLocation()
	trimmed := strings.TrimSpace(date)
	var dayStart time.Time
	if trimmed == "" {
		dayStart = s.dateOnly(now.In(loc))
	} else {
		parsed, err := parseLocalDay(trimmed, loc)
		if err != nil {
			return DailySummary{}, fmt.Errorf("%w: %v", ErrInvalidDailySummaryDate, err)
		}
		dayStart = parsed
	}

	targetDate := dayStart.Format("2006-01-02")
	prevDate := dayStart.AddDate(0, 0, -1).Format("2006-01-02")
	windowStart := dayStart.AddDate(0, 0, -7)
	dayEnd := dayStart.AddDate(0, 0, 1)

	pred, args := timestampWindowPredicate(windowStart, dayEnd)
	rows, err := s.readHandle().QueryContext(ctx, `SELECT
timestamp, machine_id, provider,
COALESCE(NULLIF(canonical_model, ''), raw_model),
tool, project, session_id,
input_tokens, output_tokens, cache_read_tokens, cache_write_tokens,
total_tokens, cost, token_accuracy
FROM usage_events
WHERE `+pred+`
ORDER BY timestamp ASC`, args...)
	if err != nil {
		return DailySummary{}, err
	}
	defer rows.Close()

	summary := DailySummary{
		Date:     targetDate,
		Timezone: s.Timezone(),
		Deltas: DailyDeltas{
			PreviousDate: prevDate,
		},
	}

	type dimAccum struct {
		tokens   int64
		events   int64
		sessions map[string]struct{}
	}
	newDimAccum := func() *dimAccum {
		return &dimAccum{sessions: make(map[string]struct{})}
	}
	addDim := func(m map[string]*dimAccum, key, sessionKey string, total sql.NullInt64) {
		if strings.TrimSpace(key) == "" {
			key = "Unknown"
		}
		entry := m[key]
		if entry == nil {
			entry = newDimAccum()
			m[key] = entry
		}
		entry.events++
		if total.Valid {
			entry.tokens += total.Int64
		}
		if sessionKey != "" {
			entry.sessions[sessionKey] = struct{}{}
		}
	}

	type sessionAccum struct {
		key       string
		sessionID string
		project   string
		tool      string
		model     string
		machine   string
		provider  string
		tokens    int64
		events    int64
		hasTokens bool
		lastAt    time.Time
	}

	projects := make(map[string]*dimAccum)
	harnesses := make(map[string]*dimAccum)
	models := make(map[string]*dimAccum)
	machines := make(map[string]*dimAccum)
	daySessions := make(map[string]*sessionAccum)
	prevSessions := make(map[string]struct{})
	prior7ActiveDays := make(map[string]struct{})
	accuracy := make(map[usage.Accuracy]int64)

	var (
		hasActivity      bool
		firstAt, lastAt  time.Time
		prevTokens       int64
		prevEvents       int64
		prior7TotalToken int64
	)

	for rows.Next() {
		var tsRaw, machine, provider, effectiveModel, tool, project, acc string
		var session sql.NullString
		var input, output, cacheRead, cacheWrite, total sql.NullInt64
		var cost sql.NullFloat64
		if err := rows.Scan(
			&tsRaw, &machine, &provider, &effectiveModel, &tool, &project, &session,
			&input, &output, &cacheRead, &cacheWrite, &total, &cost, &acc,
		); err != nil {
			return DailySummary{}, err
		}

		parsed, err := timeParse(tsRaw)
		if err != nil {
			return DailySummary{}, err
		}
		localAt := parsed.In(loc)
		dayKey := localAt.Format("2006-01-02")

		sessionKey := ""
		trimmedSession := ""
		if session.Valid && strings.TrimSpace(session.String) != "" {
			trimmedSession = session.String
			sessionKey = machine + "\x1f" + provider + "\x1f" + tool + "\x1f" + trimmedSession
		}

		if dayKey != targetDate {
			if dayKey < targetDate {
				prior7ActiveDays[dayKey] = struct{}{}
				if total.Valid {
					prior7TotalToken += total.Int64
				}
				if dayKey == prevDate {
					prevEvents++
					if total.Valid {
						prevTokens += total.Int64
					}
					if sessionKey != "" {
						prevSessions[sessionKey] = struct{}{}
					}
				}
			}
			continue
		}

		summary.Events++
		accuracy[usage.Accuracy(acc)]++
		if !hasActivity || localAt.Before(firstAt) {
			firstAt = localAt
		}
		if !hasActivity || localAt.After(lastAt) {
			lastAt = localAt
		}
		hasActivity = true

		if total.Valid {
			summary.Tokens += total.Int64
			if cost.Valid {
				summary.EstimatedCost.PricedTokens += total.Int64
			} else {
				summary.EstimatedCost.UnpricedTokens += total.Int64
			}
		} else {
			summary.UnknownEvents++
		}
		if cost.Valid {
			summary.EstimatedCost.Amount += cost.Float64
		}
		if input.Valid {
			summary.InputTokens += input.Int64
		}
		if output.Valid {
			summary.OutputTokens += output.Int64
		}
		if cacheRead.Valid {
			summary.CacheTokens += cacheRead.Int64
		}
		if cacheWrite.Valid {
			summary.CacheTokens += cacheWrite.Int64
		}

		if sessionKey != "" {
			sa := daySessions[sessionKey]
			if sa == nil {
				sa = &sessionAccum{
					key:       sessionKey,
					sessionID: trimmedSession,
					project:   project,
					tool:      tool,
					model:     effectiveModel,
					machine:   machine,
					provider:  provider,
					lastAt:    localAt,
				}
				daySessions[sessionKey] = sa
			}
			sa.events++
			if total.Valid {
				sa.tokens += total.Int64
				sa.hasTokens = true
			}
			if !localAt.Before(sa.lastAt) {
				sa.lastAt = localAt
				if effectiveModel != "" {
					sa.model = effectiveModel
				}
				if project != "" {
					sa.project = project
				}
			}
		}

		addDim(projects, project, sessionKey, total)
		addDim(harnesses, tool, sessionKey, total)
		addDim(models, effectiveModel, sessionKey, total)
		addDim(machines, machine, sessionKey, total)
	}
	if err := rows.Err(); err != nil {
		return DailySummary{}, err
	}

	summary.Sessions = int64(len(daySessions))
	if hasActivity {
		summary.FirstActivity = firstAt.In(loc).Format(time.RFC3339)
		summary.LastActivity = lastAt.In(loc).Format(time.RFC3339)
	}

	toBreakdowns := func(m map[string]*dimAccum) []DailyBreakdown {
		if len(m) == 0 {
			return nil
		}
		out := make([]DailyBreakdown, 0, len(m))
		for name, acc := range m {
			var share float64
			if summary.Tokens > 0 && acc.tokens > 0 {
				share = float64(acc.tokens) / float64(summary.Tokens)
			}
			out = append(out, DailyBreakdown{
				Name:     name,
				Tokens:   acc.tokens,
				Events:   acc.events,
				Sessions: int64(len(acc.sessions)),
				Share:    share,
			})
		}
		sort.Slice(out, func(i, j int) bool {
			if out[i].Tokens != out[j].Tokens {
				return out[i].Tokens > out[j].Tokens
			}
			if out[i].Sessions != out[j].Sessions {
				return out[i].Sessions > out[j].Sessions
			}
			if out[i].Events != out[j].Events {
				return out[i].Events > out[j].Events
			}
			return out[i].Name < out[j].Name
		})
		return out
	}

	summary.Projects = toBreakdowns(projects)
	summary.Harnesses = toBreakdowns(harnesses)
	summary.Models = toBreakdowns(models)
	summary.Machines = toBreakdowns(machines)

	var bestSession *sessionAccum
	for _, sa := range daySessions {
		if !sa.hasTokens || sa.tokens <= 0 {
			continue
		}
		if bestSession == nil ||
			sa.tokens > bestSession.tokens ||
			(sa.tokens == bestSession.tokens && (sa.events > bestSession.events ||
				(sa.events == bestSession.events && (sa.lastAt.After(bestSession.lastAt) ||
					(sa.lastAt.Equal(bestSession.lastAt) && sa.key < bestSession.key))))) {
			bestSession = sa
		}
	}
	if bestSession != nil {
		var share float64
		if summary.Tokens > 0 {
			share = float64(bestSession.tokens) / float64(summary.Tokens)
		}
		summary.LargestSession = &DailyLargestSession{
			SessionID: bestSession.sessionID,
			Project:   bestSession.project,
			Tool:      bestSession.tool,
			Model:     bestSession.model,
			Machine:   bestSession.machine,
			Provider:  bestSession.provider,
			Tokens:    bestSession.tokens,
			Events:    bestSession.events,
			Share:     share,
		}
	}

	summary.Deltas.PreviousTokens = prevTokens
	summary.Deltas.PreviousEvents = prevEvents
	summary.Deltas.PreviousSessions = int64(len(prevSessions))
	summary.Deltas.HasPreviousDayData = prevEvents > 0
	summary.Deltas.TokenDelta = summary.Tokens - prevTokens
	if prevTokens > 0 {
		pct := float64(summary.Tokens-prevTokens) * 100 / float64(prevTokens)
		summary.Deltas.TokenDeltaPct = &pct
	}

	summary.Deltas.SevenDayTotalTokens = prior7TotalToken
	summary.Deltas.SevenDayAvgTokens = float64(prior7TotalToken) / 7.0
	summary.Deltas.SevenDayActiveDays = len(prior7ActiveDays)
	summary.Deltas.HasPrior7DayData = len(prior7ActiveDays) > 0
	summary.Deltas.SevenDayDeltaTokens = float64(summary.Tokens) - summary.Deltas.SevenDayAvgTokens
	if summary.Deltas.SevenDayAvgTokens > 0 {
		pct := (float64(summary.Tokens) - summary.Deltas.SevenDayAvgTokens) * 100 / summary.Deltas.SevenDayAvgTokens
		summary.Deltas.SevenDayDeltaPct = &pct
	}

	summary.DataQuality = insightQuality(summary.Events, summary.Tokens, summary.UnknownEvents, accuracy)
	return summary, nil
}

// BuildDailyBullets produces 3-5 concise deterministic plain-text bullets for
// an active day (or 1-2 bullets when no events occurred on that day).
func BuildDailyBullets(summary DailySummary, opts ...DailyBulletOptions) []string {
	var opt DailyBulletOptions
	if len(opts) > 0 {
		opt = opts[0]
	}
	fmtHarness := opt.FormatHarness
	if fmtHarness == nil {
		fmtHarness = func(v string) string { return v }
	}
	fmtModel := opt.FormatModel
	if fmtModel == nil {
		fmtModel = func(v string) string { return v }
	}
	fmtMachine := opt.FormatMachine
	if fmtMachine == nil {
		fmtMachine = func(v string) string { return v }
	}
	fmtTokens := opt.FormatTokens
	if fmtTokens == nil {
		fmtTokens = formatDailyCompactTokens
	}
	fmtMoney := opt.FormatMoney
	if fmtMoney == nil {
		fmtMoney = formatDailyMoney
	}

	if summary.Events == 0 {
		bullets := []string{
			fmt.Sprintf("No usage events recorded on %s (%s).", summary.Date, summary.Timezone),
		}
		if summary.Deltas.HasPrior7DayData {
			bullets = append(bullets, fmt.Sprintf(
				"Trailing 7-day average was %s tokens/day across %d active day%s (%s tokens on %s).",
				fmtTokens(int64(math.Round(summary.Deltas.SevenDayAvgTokens))),
				summary.Deltas.SevenDayActiveDays,
				pluralSuffix(summary.Deltas.SevenDayActiveDays),
				fmtTokens(summary.Deltas.PreviousTokens),
				summary.Deltas.PreviousDate,
			))
		}
		return bullets
	}

	bullets := make([]string, 0, 5)

	// 1. Volume & composition (+ cost when priced, unknown note when present).
	var volume string
	if summary.DataQuality.KnownEvents == 0 {
		volume = fmt.Sprintf(
			"%d event%s and %d session%s (token totals unavailable)",
			summary.Events, pluralSuffix(int(summary.Events)),
			summary.Sessions, pluralSuffix(int(summary.Sessions)),
		)
	} else {
		volume = fmt.Sprintf(
			"%s tokens across %d event%s and %d session%s (%s input, %s output, %s cache)",
			fmtTokens(summary.Tokens),
			summary.Events, pluralSuffix(int(summary.Events)),
			summary.Sessions, pluralSuffix(int(summary.Sessions)),
			fmtTokens(summary.InputTokens),
			fmtTokens(summary.OutputTokens),
			fmtTokens(summary.CacheTokens),
		)
		if summary.EstimatedCost.PricedTokens > 0 {
			volume += "; " + fmtMoney(summary.EstimatedCost.Amount) + " est. cost"
		}
		if summary.UnknownEvents > 0 {
			volume += fmt.Sprintf("; %d unknown-total event%s excluded", summary.UnknownEvents, pluralSuffix(int(summary.UnknownEvents)))
		}
	}
	bullets = append(bullets, volume+".")

	// 2. Day-over-day & 7-day average deltas.
	var deltaParts []string
	if summary.Deltas.TokenDeltaPct != nil {
		deltaParts = append(deltaParts, fmt.Sprintf("%+.1f%% vs yesterday (%s)", *summary.Deltas.TokenDeltaPct, fmtTokens(summary.Deltas.PreviousTokens)))
	} else if summary.Deltas.HasPreviousDayData {
		deltaParts = append(deltaParts, fmt.Sprintf("compared to 0 tokens across %d event%s yesterday", summary.Deltas.PreviousEvents, pluralSuffix(int(summary.Deltas.PreviousEvents))))
	}
	if summary.Deltas.SevenDayDeltaPct != nil {
		deltaParts = append(deltaParts, fmt.Sprintf("%+.1f%% vs 7-day avg (%s/day)", *summary.Deltas.SevenDayDeltaPct, fmtTokens(int64(math.Round(summary.Deltas.SevenDayAvgTokens)))))
	}
	if len(deltaParts) > 0 {
		bullets = append(bullets, "Pace: "+strings.Join(deltaParts, " and ")+".")
	}

	// 3. Top project & breadth.
	if len(summary.Projects) > 0 {
		top := summary.Projects[0]
		if top.Name == "Unknown" && len(summary.Projects) == 1 {
			bullets = append(bullets, "Project metadata unavailable for this day's events.")
		} else {
			line := fmt.Sprintf("Top project: %s (%.0f%% of tokens, %d session%s)", top.Name, top.Share*100, top.Sessions, pluralSuffix(int(top.Sessions)))
			if len(summary.Projects) > 1 {
				line += fmt.Sprintf("; %d projects active", len(summary.Projects))
			}
			bullets = append(bullets, line+".")
		}
	}

	// 4. Harnesses, models, machines.
	var stackParts []string
	if len(summary.Harnesses) > 0 {
		top := summary.Harnesses[0]
		stackParts = append(stackParts, fmt.Sprintf("harness %s (%.0f%%)", fmtHarness(top.Name), top.Share*100))
	}
	if len(summary.Models) > 0 {
		top := summary.Models[0]
		stackParts = append(stackParts, fmt.Sprintf("model %s (%.0f%%)", fmtModel(top.Name), top.Share*100))
	}
	if len(summary.Machines) > 0 {
		top := summary.Machines[0]
		if len(summary.Machines) > 1 {
			stackParts = append(stackParts, fmt.Sprintf("%d machines (%s %.0f%%)", len(summary.Machines), fmtMachine(top.Name), top.Share*100))
		} else {
			stackParts = append(stackParts, fmt.Sprintf("machine %s", fmtMachine(top.Name)))
		}
	}
	if len(stackParts) > 0 {
		bullets = append(bullets, "Led by "+strings.Join(stackParts, ", ")+".")
	}

	// 5. Active span & largest session.
	var timingParts []string
	if summary.FirstActivity != "" {
		firstHHMM := formatRFC3339LocalHHMM(summary.FirstActivity)
		lastHHMM := formatRFC3339LocalHHMM(summary.LastActivity)
		if firstHHMM != "" && lastHHMM != "" {
			if firstHHMM == lastHHMM {
				timingParts = append(timingParts, "active at "+firstHHMM)
			} else {
				timingParts = append(timingParts, "active "+firstHHMM+"–"+lastHHMM)
			}
		}
	}
	if summary.LargestSession != nil {
		ls := summary.LargestSession
		meta := make([]string, 0, 3)
		meta = append(meta, fmt.Sprintf("%.0f%% of day", ls.Share*100))
		if ls.Project != "" {
			meta = append(meta, "project "+ls.Project)
		}
		if ls.Tool != "" {
			meta = append(meta, fmtHarness(ls.Tool))
		}
		timingParts = append(timingParts, fmt.Sprintf("largest session %s tokens (%s)", fmtTokens(ls.Tokens), strings.Join(meta, ", ")))
	}
	if len(timingParts) > 0 {
		text := timingParts[0]
		text = strings.ToUpper(text[:1]) + text[1:]
		if len(timingParts) > 1 {
			text += "; " + strings.Join(timingParts[1:], "; ")
		}
		bullets = append(bullets, text+".")
	}

	return bullets
}

func formatRFC3339LocalHHMM(raw string) string {
	if raw == "" {
		return ""
	}
	parsed, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return ""
	}
	return parsed.Format("15:04")
}

func formatDailyCompactTokens(value int64) string {
	abs := value
	if abs < 0 {
		abs = -abs
	}
	for _, unit := range []struct {
		threshold int64
		suffix    string
	}{
		{1_000_000_000, "B"},
		{1_000_000, "M"},
		{1_000, "K"},
	} {
		if abs >= unit.threshold {
			return strings.TrimSuffix(fmt.Sprintf("%.1f", float64(value)/float64(unit.threshold)), ".0") + unit.suffix
		}
	}
	return strconv.FormatInt(value, 10)
}

func formatDailyMoney(amount float64) string {
	return fmt.Sprintf("$%.2f", amount)
}
