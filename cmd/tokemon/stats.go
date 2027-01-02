package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/tokemon/tokemon/internal/database"
)

const defaultStatsBreakdownLimit = 10

// statsDimensions lists the breakdown dimensions the dashboard analytics view
// supports, in the order help text shows them.
var statsDimensions = []string{"projects", "models", "providers", "machines", "harnesses"}

// statsPeriods mirrors the dashboard's relative period presets.
var statsPeriods = map[string]bool{"24h": true, "7d": true, "30d": true, "90d": true, "all": true}

// runStats prints a read-only window summary built from the same store
// aggregation the dashboard renders, so scripts and notes agree with dashboard
// numbers without dashboard credentials.
func runStats(args []string) error {
	return runStatsWithOutput(args, os.Stdout)
}

func runStatsWithOutput(args []string, out io.Writer) error {
	return runStatsAt(args, out, time.Now())
}

func runStatsAt(args []string, out io.Writer, now time.Time) error {
	flags := flag.NewFlagSet("stats", flag.ContinueOnError)
	databasePath := flags.String("db", envOr("TOKEMON_DATABASE", defaultDatabase), "SQLite database path")
	databaseAlias := flags.String("database", "", "alias for --db")
	catalogPath := flags.String("catalog", envOr("TOKEMON_MODEL_CATALOG", "catalog/models.yaml"), "model catalog YAML path (supplies cache-savings pricing)")
	timezone := flags.String("timezone", envOr("TOKEMON_ANALYTICS_TIMEZONE", "UTC"), "IANA timezone for calendar bucketing")
	period := flags.String("period", "30d", "relative window: 24h, 7d, 30d, 90d, or all (ignored when --from/--to are set)")
	from := flags.String("from", "", "window start date, YYYY-MM-DD or RFC3339")
	to := flags.String("to", "", "window end date, YYYY-MM-DD or RFC3339 (inclusive)")
	project := flags.String("project", "", "project filter")
	machine := flags.String("machine", "", "machine filter")
	provider := flags.String("provider", "", "provider filter")
	model := flags.String("model", "", "model filter")
	harness := flags.String("harness", "", "harness/tool filter")
	dimension := flags.String("dimension", "", "breakdown dimension: projects, models, providers, machines, or harnesses")
	limit := flags.Int("limit", defaultStatsBreakdownLimit, "breakdown rows to print (0 prints all)")
	jsonOut := flags.Bool("json", false, "print machine-readable JSON")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("usage: tokemon stats [--db PATH] [--period 24h|7d|30d|90d|all] [--from DATE] [--to DATE] [--project NAME] [--machine ID] [--provider NAME] [--model NAME] [--harness NAME] [--dimension DIM] [--limit N] [--timezone TZ] [--catalog PATH] [--json]")
	}
	if flagWasSet(flags, "database") {
		if flagWasSet(flags, "db") && *databaseAlias != *databasePath {
			return errors.New("--db and --database disagree; pass only one")
		}
		*databasePath = *databaseAlias
	}
	if strings.TrimSpace(*databasePath) == "" {
		return errors.New("--db must not be empty")
	}
	if strings.TrimSpace(*catalogPath) == "" {
		return errors.New("--catalog must not be empty")
	}
	if *limit < 0 {
		return errors.New("--limit must not be negative")
	}
	*period = strings.ToLower(strings.TrimSpace(*period))
	if !statsPeriods[*period] {
		return fmt.Errorf("invalid --period %q; want one of 24h, 7d, 30d, 90d, all", *period)
	}
	*dimension = strings.ToLower(strings.TrimSpace(*dimension))
	if *dimension != "" && !stringInSlice(*dimension, statsDimensions) {
		return fmt.Errorf("invalid --dimension %q; want one of %s", *dimension, strings.Join(statsDimensions, ", "))
	}
	location, err := loadTimezone(*timezone)
	if err != nil {
		return err
	}
	fromDate, err := statsQueryDate(*from, location)
	if err != nil {
		return fmt.Errorf("--from: %w", err)
	}
	toDate, err := statsQueryDate(*to, location)
	if err != nil {
		return fmt.Errorf("--to: %w", err)
	}
	if fromDate != "" && toDate != "" && fromDate > toDate {
		return fmt.Errorf("invalid date range: --from %s is after --to %s", fromDate, toDate)
	}
	modelCatalog, err := loadCatalog(*catalogPath)
	if err != nil {
		return err
	}
	store, err := database.OpenReadOnly(*databasePath, modelCatalog, location)
	if err != nil {
		return err
	}
	defer store.Close()

	query := database.AnalyticsQuery{
		Period:    *period,
		Dimension: *dimension,
		Machine:   strings.TrimSpace(*machine),
		Provider:  strings.TrimSpace(*provider),
		Model:     strings.TrimSpace(*model),
		Tool:      strings.TrimSpace(*harness),
		Project:   strings.TrimSpace(*project),
		From:      fromDate,
		To:        toDate,
		Now:       now.UTC(),
	}
	result, err := store.AnalyticsWithoutSessions(context.Background(), query)
	if err != nil {
		return err
	}
	report := buildStatsReport(result, *dimension != "")
	if *jsonOut {
		return writeStatsJSON(out, report)
	}
	return writeStatsText(out, report, *dimension, *limit)
}

// statsQueryDate normalizes a --from/--to value to the store's inclusive local
// calendar date. RFC3339 timestamps are converted into the reporting timezone
// first, so a timestamp and the date it falls on agree.
func statsQueryDate(raw string, location *time.Location) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	if parsed, err := time.Parse(time.RFC3339, trimmed); err == nil {
		return parsed.In(location).Format("2006-01-02"), nil
	}
	parsed, err := time.ParseInLocation("2006-01-02", trimmed, location)
	if err != nil {
		return "", fmt.Errorf("invalid date %q; want YYYY-MM-DD or RFC3339", raw)
	}
	return parsed.Format("2006-01-02"), nil
}

// statsReport is the stable machine-readable window summary. Values whose
// inputs are missing stay absent so unknown pricing and cache data are never
// reported as zero.
type statsReport struct {
	Timezone         string                        `json:"timezone"`
	Filter           database.AnalyticsQuery       `json:"filter"`
	Bucket           string                        `json:"bucket"`
	StartDate        string                        `json:"start_date"`
	EndDate          string                        `json:"end_date"`
	Tokens           int64                         `json:"tokens"`
	UnknownEvents    int64                         `json:"unknown_events"`
	Comparison       *statsComparison              `json:"comparison,omitempty"`
	ActiveDays       int64                         `json:"active_days"`
	AverageActiveDay float64                       `json:"average_active_day"`
	Threads          int64                         `json:"threads"`
	TokensPerThread  *int64                        `json:"tokens_per_thread,omitempty"`
	Cache            statsCache                    `json:"cache"`
	Cost             statsCost                     `json:"cost"`
	Peak             *statsPeak                    `json:"peak,omitempty"`
	Breakdown        []database.AnalyticsBreakdown `json:"breakdown,omitempty"`
}

type statsComparison struct {
	PreviousTokens     int64    `json:"previous_tokens"`
	PreviousEvents     int64    `json:"previous_events"`
	TokenChangePercent *float64 `json:"token_change_percent,omitempty"`
}

// statsCache reports the window's prompt-cache efficiency. HitRate is absent
// when the window holds no eligible input tokens and Saved is absent when the
// window holds no cataloged cache pricing.
type statsCache struct {
	HitRate        *float64 `json:"hit_rate,omitempty"`
	CachedTokens   int64    `json:"cached_tokens"`
	EligibleTokens int64    `json:"eligible_tokens"`
	Saved          *float64 `json:"saved,omitempty"`
}

// statsCost reports the estimated API cost. Amount and PerMillion stay absent
// when the window holds no priced tokens, which keeps an unpriced window
// Unknown instead of reporting $0.00.
type statsCost struct {
	Amount         *float64 `json:"amount,omitempty"`
	PricedTokens   int64    `json:"priced_tokens"`
	UnpricedTokens int64    `json:"unpriced_tokens"`
	PerMillion     *float64 `json:"per_million,omitempty"`
}

type statsPeak struct {
	Date        string `json:"date"`
	Label       string `json:"label"`
	Tokens      int64  `json:"tokens"`
	TiedBuckets int    `json:"tied_buckets"`
}

func buildStatsReport(result database.Analytics, includeBreakdown bool) statsReport {
	summary := result.Summary
	report := statsReport{
		Timezone:         result.Timezone,
		Filter:           result.Filter,
		Bucket:           result.Bucket,
		StartDate:        result.StartDate,
		EndDate:          result.EndDate,
		Tokens:           summary.Tokens,
		UnknownEvents:    summary.UnknownEvents,
		ActiveDays:       summary.ActiveDays,
		AverageActiveDay: summary.AverageActiveDay,
		Threads:          summary.Threads,
		Cache: statsCache{
			CachedTokens:   summary.Cache.CachedTokens,
			EligibleTokens: summary.Cache.EligibleTokens,
		},
		Cost: statsCost{
			PricedTokens:   summary.EstimatedCost.PricedTokens,
			UnpricedTokens: summary.EstimatedCost.UnpricedTokens,
		},
	}
	if summary.Cache.EligibleTokens > 0 {
		rate := summary.Cache.HitRate
		report.Cache.HitRate = &rate
	}
	if summary.HasCacheSavings {
		saved := summary.CacheSavings
		report.Cache.Saved = &saved
	}
	if summary.EstimatedCost.PricedTokens > 0 {
		amount := summary.EstimatedCost.Amount
		report.Cost.Amount = &amount
	}
	if rate, ok := summary.EffectiveRatePerMillion(); ok {
		report.Cost.PerMillion = &rate
	}
	if summary.Threads > 0 {
		perThread := summary.SessionTokens / summary.Threads
		report.TokensPerThread = &perThread
	}
	if result.Comparison != nil {
		report.Comparison = &statsComparison{
			PreviousTokens:     result.Comparison.PreviousTokens,
			PreviousEvents:     result.Comparison.PreviousEvents,
			TokenChangePercent: result.Comparison.TokenChangePercent,
		}
	}
	if peak, ok := statsPeakBucket(result.Points); ok {
		report.Peak = &peak
	}
	if includeBreakdown {
		report.Breakdown = result.Breakdown
	}
	return report
}

// statsPeakBucket finds the first highest positive-token bucket and counts how
// many buckets tie at that value, mirroring the dashboard's peak readout.
func statsPeakBucket(points []database.AnalyticsPoint) (statsPeak, bool) {
	var peak statsPeak
	found := false
	for _, point := range points {
		if point.Tokens <= 0 {
			continue
		}
		if !found || point.Tokens > peak.Tokens {
			peak = statsPeak{Date: point.Date, Label: point.Label, Tokens: point.Tokens, TiedBuckets: 1}
			found = true
			continue
		}
		if point.Tokens == peak.Tokens {
			peak.TiedBuckets++
		}
	}
	return peak, found
}

func writeStatsJSON(out io.Writer, report statsReport) error {
	encoded, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, string(encoded))
	return err
}

type statsTextLine struct{ label, value string }

// writeStatsText renders the window summary as a compact aligned table.
// dimension is the requested breakdown dimension, empty when the caller asked
// for totals only.
func writeStatsText(out io.Writer, report statsReport, dimension string, limit int) error {
	lines := []statsTextLine{{"Window", statsWindowLabel(report)}}
	if report.StartDate != "" {
		lines = append(lines,
			statsTextLine{"Tokens", statsTokensLine(report)},
			statsTextLine{"Activity", statsActivityLine(report)},
			statsTextLine{"Threads", statsThreadsLine(report)},
			statsTextLine{"Cache", statsCacheLine(report.Cache)},
			statsTextLine{"Cost", statsCostLine(report.Cost)},
			statsTextLine{"Peak", statsPeakLine(report.Peak)},
		)
	}
	for _, line := range lines {
		if _, err := fmt.Fprintf(out, "%-9s%s\n", line.label, line.value); err != nil {
			return err
		}
	}
	if dimension == "" || report.StartDate == "" {
		return nil
	}
	return writeStatsBreakdown(out, report, dimension, limit)
}

func statsWindowLabel(report statsReport) string {
	if report.StartDate == "" {
		return "— no usable range for " + report.Filter.Period + " · " + report.Timezone
	}
	label := report.StartDate
	if report.EndDate != "" && report.EndDate != report.StartDate {
		label += " → " + report.EndDate
	}
	window := report.Filter.Period
	if report.Filter.From != "" || report.Filter.To != "" {
		window = "custom range"
	}
	return fmt.Sprintf("%s · %s · %s buckets · %s", label, window, report.Bucket, report.Timezone)
}

func statsTokensLine(report statsReport) string {
	line := statsCommas(report.Tokens) + " tokens"
	if compact := statsCompact(report.Tokens); compact != statsCommas(report.Tokens) {
		line += " (" + compact + ")"
	}
	if report.UnknownEvents > 0 {
		line += " · " + statsCount(report.UnknownEvents, "event with unknown totals", "events with unknown totals")
	}
	if report.Comparison != nil && report.Comparison.TokenChangePercent != nil {
		line += fmt.Sprintf(" · %+.1f%% vs previous period", *report.Comparison.TokenChangePercent)
	}
	return line
}

func statsActivityLine(report statsReport) string {
	line := statsCount(report.ActiveDays, "active day", "active days")
	if report.ActiveDays > 0 {
		line += fmt.Sprintf(" · avg %s tokens/active day", statsCommas(int64(math.Round(report.AverageActiveDay))))
	}
	return line
}

func statsThreadsLine(report statsReport) string {
	line := statsCount(report.Threads, "thread", "threads")
	if report.TokensPerThread != nil {
		line += fmt.Sprintf(" · avg %s tokens/thread", statsCommas(*report.TokensPerThread))
	}
	return line
}

func statsCacheLine(cache statsCache) string {
	if cache.HitRate == nil {
		return "— no eligible input tokens"
	}
	line := fmt.Sprintf("%.1f%% hit · %s cached of %s eligible", *cache.HitRate*100, statsCommas(cache.CachedTokens), statsCommas(cache.EligibleTokens))
	if cache.Saved != nil {
		line += " · " + statsMoney(*cache.Saved) + " saved (est)"
	}
	return line
}

func statsCostLine(cost statsCost) string {
	if cost.Amount == nil {
		line := "— no priced tokens"
		if cost.UnpricedTokens > 0 {
			line += " · " + statsCommas(cost.UnpricedTokens) + " unpriced"
		}
		return line
	}
	line := statsMoney(*cost.Amount) + " est"
	if cost.PerMillion != nil {
		line += " · " + statsMoney(*cost.PerMillion) + "/1M"
	}
	line += " · " + statsCommas(cost.PricedTokens) + " priced"
	if cost.UnpricedTokens > 0 {
		line += " · " + statsCommas(cost.UnpricedTokens) + " unpriced"
	}
	return line
}

func statsPeakLine(peak *statsPeak) string {
	if peak == nil {
		return "— no token activity in this window"
	}
	label := peak.Label
	if label == "" {
		label = peak.Date
	}
	line := fmt.Sprintf("%s · %s tokens", label, statsCommas(peak.Tokens))
	if peak.TiedBuckets > 1 {
		unit := "days"
		if !strings.Contains(label, " ") {
			unit = "buckets"
		}
		line += fmt.Sprintf(" · %d %s tied", peak.TiedBuckets, unit)
	}
	return line
}

func writeStatsBreakdown(out io.Writer, report statsReport, dimension string, limit int) error {
	rows := report.Breakdown
	if limit > 0 && len(rows) > limit {
		rows = rows[:limit]
	}
	if _, err := fmt.Fprintf(out, "\n%s (dimension)\n", dimension); err != nil {
		return err
	}
	if len(report.Breakdown) == 0 {
		_, err := fmt.Fprintln(out, "  no rows in this window")
		return err
	}
	table := [][]string{{"NAME", "TOKENS", "SHARE", "THREADS", "CACHE", "COST", "$/1M", "SAVED"}}
	for _, row := range rows {
		table = append(table, []string{
			statsDimensionName(row.Name),
			statsCommas(row.Tokens),
			fmt.Sprintf("%.1f%%", row.Share*100),
			statsCommas(row.Sessions),
			statsOptionalPercent(row.HasCacheRate, row.CacheHitRate),
			statsOptionalMoney(row.HasCost, row.Cost),
			statsOptionalMoney(row.HasEffectiveCost, row.EffectiveCostPerMillion),
			statsOptionalMoney(row.HasCacheSavings, row.CacheSavings),
		})
	}
	widths := make([]int, len(table[0]))
	for _, row := range table {
		for index, cell := range row {
			if width := len([]rune(cell)); width > widths[index] {
				widths[index] = width
			}
		}
	}
	for _, row := range table {
		cells := make([]string, len(row))
		for index, cell := range row {
			padding := strings.Repeat(" ", widths[index]-len([]rune(cell)))
			if index == 0 {
				cells[index] = cell + padding
				continue
			}
			cells[index] = padding + cell
		}
		if _, err := fmt.Fprintln(out, "  "+strings.TrimRight(strings.Join(cells, "  "), " ")); err != nil {
			return err
		}
	}
	if omitted := len(report.Breakdown) - len(rows); omitted > 0 {
		if _, err := fmt.Fprintf(out, "  … %d more %s row(s); use --limit 0 for all\n", omitted, dimension); err != nil {
			return err
		}
	}
	return nil
}

// statsDimensionName names an empty breakdown bucket the way the dashboard
// does, so an unnamed project or machine stays explicitly Unknown.
func statsDimensionName(name string) string {
	if strings.TrimSpace(name) == "" {
		return "Unknown"
	}
	return name
}

func statsOptionalPercent(valid bool, value float64) string {
	if !valid {
		return "—"
	}
	return fmt.Sprintf("%.1f%%", value*100)
}

func statsOptionalMoney(valid bool, value float64) string {
	if !valid {
		return "—"
	}
	return statsMoney(value)
}

// statsCount formats a count with the noun that agrees with it.
func statsCount(count int64, singular, plural string) string {
	if count == 1 {
		return statsCommas(count) + " " + singular
	}
	return statsCommas(count) + " " + plural
}

func statsMoney(value float64) string {
	cents := int64(math.Round(value * 100))
	sign := ""
	if cents < 0 {
		sign, cents = "-", -cents
	}
	return fmt.Sprintf("%s$%s.%02d", sign, statsCommas(cents/100), cents%100)
}

func statsCommas(value int64) string {
	text := strconv.FormatInt(value, 10)
	start := 0
	if strings.HasPrefix(text, "-") {
		start = 1
	}
	first := (len(text) - start) % 3
	if first == 0 {
		first = 3
	}
	var builder strings.Builder
	builder.WriteString(text[:start+first])
	for index := start + first; index < len(text); index += 3 {
		builder.WriteByte(',')
		builder.WriteString(text[index : index+3])
	}
	return builder.String()
}

func statsCompact(value int64) string {
	for _, unit := range []struct {
		threshold float64
		suffix    string
	}{
		{1_000_000_000_000, "T"},
		{1_000_000_000, "B"},
		{1_000_000, "M"},
		{1_000, "K"},
	} {
		absolute := math.Abs(float64(value))
		if absolute >= unit.threshold {
			return strings.TrimSuffix(fmt.Sprintf("%.1f", float64(value)/unit.threshold), ".0") + unit.suffix
		}
	}
	return strconv.FormatInt(value, 10)
}

func stringInSlice(value string, values []string) bool {
	for _, candidate := range values {
		if candidate == value {
			return true
		}
	}
	return false
}
