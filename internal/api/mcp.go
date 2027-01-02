package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/tokemon/tokemon/internal/database"
	"github.com/tokemon/tokemon/internal/mcp"
	"github.com/tokemon/tokemon/internal/version"
)

// MCPServer returns the opt-in, read-only MCP server backed by this hub's
// store. All tools expose Tokemon usage metadata only: no prompts,
// responses, source code, file paths, or secrets ever cross this surface.
func (s *Server) MCPServer() *mcp.Server {
	return mcp.NewServer(mcp.Options{
		Name:    "tokemon",
		Version: version.Current().Version,
	}, s.mcpTools())
}

// mcpEndpoint serves POST /mcp. The endpoint is fail-closed: unless
// Config.EnableMCP is set it answers 404 (checked before authentication, so
// a disabled deployment does not leak an auth challenge), and when enabled
// it sits behind the same dashboard authentication as /api/v1/*.
func (s *Server) mcpEndpoint(w http.ResponseWriter, r *http.Request) {
	if !s.config.EnableMCP {
		http.NotFound(w, r)
		return
	}
	mcpServer := s.MCPServer()
	s.dashboardAuth(http.HandlerFunc(mcpServer.ServeHTTP)).ServeHTTP(w, r)
}

const (
	mcpDailySummarySchema = `{"type":"object","properties":{"date":{"type":"string","description":"Local calendar date, YYYY-MM-DD (defaults to today in the server timezone)","pattern":"^\\d{4}-\\d{2}-\\d{2}$"},"machine":{"type":"string","description":"Optional machine_id filter; when set, totals and breakdowns cover only that machine"}},"additionalProperties":false}`
	mcpEmptySchema        = `{"type":"object","properties":{},"additionalProperties":false}`
	mcpUsageFilterProps   = `"period":{"type":"string","description":"Relative window: 24h, 7d, 30d, 90d, or all (defaults to 30d; ignored when from/to are set)","enum":["24h","7d","30d","90d","all"]},"machine":{"type":"string","description":"Optional machine_id filter"},"provider":{"type":"string","description":"Optional provider filter"},"model":{"type":"string","description":"Optional model filter"},"tool":{"type":"string","description":"Optional harness/tool filter"},"project":{"type":"string","description":"Optional project filter"},"from":{"type":"string","description":"Optional start date, YYYY-MM-DD (inclusive)"},"to":{"type":"string","description":"Optional end date, YYYY-MM-DD (inclusive)"}`
	mcpOverviewSchema     = `{"type":"object","properties":{` + mcpUsageFilterProps + `},"additionalProperties":false}`
	mcpBreakdownSchema    = `{"type":"object","properties":{"dimension":{"type":"string","description":"Breakdown dimension (defaults to projects)","enum":["projects","harnesses","providers","models","machines"]},` + mcpUsageFilterProps + `},"additionalProperties":false}`
	mcpSessionsSchema     = `{"type":"object","properties":{"limit":{"type":"integer","description":"Maximum sessions to return, 1-200 (defaults to 20)","minimum":1,"maximum":200},` + mcpUsageFilterProps + `},"additionalProperties":false}`
)

func (s *Server) mcpTools() []mcp.ToolDef {
	return []mcp.ToolDef{
		{
			Name:        "get_daily_summary",
			Description: "Metadata-only usage summary for one local calendar day (totals, cost estimate, and per-dimension breakdowns).",
			InputSchema: json.RawMessage(mcpDailySummarySchema),
			Handler:     s.mcpGetDailySummary,
		},
		{
			Name:        "get_quota_status",
			Description: "Current status of every configured usage quota over its current period.",
			InputSchema: json.RawMessage(mcpEmptySchema),
			Handler:     s.mcpGetQuotaStatus,
		},
		{
			Name:        "get_usage_overview",
			Description: "Aggregate usage totals for a relative period or explicit date range, with optional machine/provider/model/tool/project filters.",
			InputSchema: json.RawMessage(mcpOverviewSchema),
			Handler:     s.mcpGetUsageOverview,
		},
		{
			Name:        "get_usage_breakdown",
			Description: "Usage broken down by dimension (projects, harnesses, providers, models, or machines) for a period or date range.",
			InputSchema: json.RawMessage(mcpBreakdownSchema),
			Handler:     s.mcpGetUsageBreakdown,
		},
		{
			Name:        "list_recent_sessions",
			Description: "Most recent metadata-only session records (token counts, durations, cost estimates; never transcripts), newest first.",
			InputSchema: json.RawMessage(mcpSessionsSchema),
			Handler:     s.mcpListRecentSessions,
		},
		{
			Name:        "list_machines",
			Description: "Machines known to the hub with heartbeat status and today/week/lifetime token totals.",
			InputSchema: json.RawMessage(mcpEmptySchema),
			Handler:     s.mcpListMachines,
		},
		{
			Name:        "get_plans",
			Description: "Subscription ROI, API-equivalent multipliers, utilization, account/harness economics, and rate-limit forensics for a period or date range (mirrors GET /api/v1/plans).",
			InputSchema: json.RawMessage(mcpOverviewSchema),
			Handler:     s.mcpGetPlans,
		},
		{
			Name:        "get_available_limits",
			Description: "Live normalized provider rate-limit headroom per account (remaining fractions, spent/ready state, reset times, plan names, and reporting machines).",
			InputSchema: json.RawMessage(mcpEmptySchema),
			Handler:     s.mcpGetAvailableLimits,
		},
		{
			Name:        "get_billing_reconcile",
			Description: "Cycle-aligned comparison of each provider dollar meter (for example the Mistral Vibe and API budgets) against locally logged usage over the same interval, with provider spend, local estimate, gap, and neutral possible causes (mirrors GET /api/v1/billing/reconcile).",
			InputSchema: json.RawMessage(mcpEmptySchema),
			Handler:     s.mcpGetBillingReconcile,
		},
		{
			Name:        "get_rate_limit_forensics",
			Description: "Historical 5-hour and weekly rate-limit windows, cap hits, per-provider medians, and per-model quota burn for a period or date range.",
			InputSchema: json.RawMessage(mcpOverviewSchema),
			Handler:     s.mcpGetRateLimitForensics,
		},
		{
			Name:        "get_usage_suggestions",
			Description: "Up to three deterministic, metadata-only suggestions to use fewer tokens, ranked by tokens involved, each with evidence and a filtered sessions URL (mirrors the Insights Suggestions section for the same query/filters).",
			InputSchema: json.RawMessage(mcpOverviewSchema),
			Handler:     s.mcpGetUsageSuggestions,
		},
	}
}

type mcpDailySummaryArgs struct {
	Date    string `json:"date"`
	Machine string `json:"machine"`
}

type mcpUsageArgs struct {
	Period    string `json:"period"`
	Dimension string `json:"dimension"`
	Machine   string `json:"machine"`
	Provider  string `json:"provider"`
	Model     string `json:"model"`
	Tool      string `json:"tool"`
	Project   string `json:"project"`
	From      string `json:"from"`
	To        string `json:"to"`
}

type mcpSessionsArgs struct {
	Limit    int    `json:"limit"`
	Period   string `json:"period"`
	Machine  string `json:"machine"`
	Provider string `json:"provider"`
	Model    string `json:"model"`
	Tool     string `json:"tool"`
	Project  string `json:"project"`
	From     string `json:"from"`
	To       string `json:"to"`
}

func decodeMCPArgs(raw json.RawMessage, target any) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return nil
	}
	decoder := json.NewDecoder(bytes.NewReader(trimmed))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return fmt.Errorf("invalid arguments: %w", err)
	}
	return nil
}

// validateMCPEmptyArgs rejects arguments for tools that define none.
func validateMCPEmptyArgs(raw json.RawMessage) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" || string(trimmed) == "{}" {
		return nil
	}
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &probe); err != nil {
		return fmt.Errorf("invalid arguments: %w", err)
	}
	if len(probe) > 0 {
		return fmt.Errorf("invalid arguments: this tool takes no arguments")
	}
	return nil
}

var (
	mcpValidPeriods    = map[string]bool{"24h": true, "7d": true, "30d": true, "90d": true, "all": true}
	mcpValidDimensions = map[string]bool{"projects": true, "harnesses": true, "providers": true, "models": true, "machines": true}
)

// mcpAnalyticsQuery validates tool filter arguments into a store query. A
// typo'd period/dimension is a tool error rather than a silent default.
func mcpAnalyticsQuery(period, dimension, machine, provider, model, tool, project, from, to string) (database.AnalyticsQuery, error) {
	period = strings.TrimSpace(period)
	if period == "" {
		period = "30d"
	}
	if !mcpValidPeriods[period] {
		return database.AnalyticsQuery{}, fmt.Errorf("invalid period %q; want one of 24h, 7d, 30d, 90d, all", period)
	}
	dimension = strings.TrimSpace(dimension)
	if dimension == "" {
		dimension = "projects"
	}
	if !mcpValidDimensions[dimension] {
		return database.AnalyticsQuery{}, fmt.Errorf("invalid dimension %q; want one of projects, harnesses, providers, models, machines", dimension)
	}
	from = strings.TrimSpace(from)
	to = strings.TrimSpace(to)
	if from != "" && parseQueryDate(from) == "" {
		return database.AnalyticsQuery{}, fmt.Errorf("invalid from date %q; want YYYY-MM-DD", from)
	}
	if to != "" && parseQueryDate(to) == "" {
		return database.AnalyticsQuery{}, fmt.Errorf("invalid to date %q; want YYYY-MM-DD", to)
	}
	if from != "" && to != "" && from > to {
		return database.AnalyticsQuery{}, fmt.Errorf("invalid date range: from %s is after to %s", from, to)
	}
	return database.AnalyticsQuery{
		Period:    period,
		Dimension: dimension,
		Machine:   strings.TrimSpace(machine),
		Provider:  strings.TrimSpace(provider),
		Model:     strings.TrimSpace(model),
		Tool:      strings.TrimSpace(tool),
		Project:   strings.TrimSpace(project),
		From:      from,
		To:        to,
		Now:       time.Now().UTC(),
	}, nil
}

func (s *Server) mcpGetDailySummary(ctx context.Context, raw json.RawMessage) (any, error) {
	var args mcpDailySummaryArgs
	if err := decodeMCPArgs(raw, &args); err != nil {
		return nil, err
	}
	args.Machine = strings.TrimSpace(args.Machine)
	summary, err := s.store.DailySummary(ctx, strings.TrimSpace(args.Date))
	if err != nil {
		return nil, err
	}
	if args.Machine == "" {
		return summary, nil
	}
	return s.mcpDailySummaryForMachine(ctx, summary, args.Machine)
}

// mcpDailySummaryForMachine recomputes the day's totals and breakdowns for a
// single machine via the analytics store, so a filtered summary never
// presents unfiltered totals under a machine name. Fields that only exist on
// the unfiltered digest (first/last activity, day-over-day deltas) are left
// empty rather than copied across.
func (s *Server) mcpDailySummaryForMachine(ctx context.Context, summary database.DailySummary, machine string) (database.DailySummary, error) {
	date := summary.Date
	breakdownFor := func(dimension string) ([]database.DailyBreakdown, *database.Analytics, error) {
		query, err := mcpAnalyticsQuery("30d", dimension, machine, "", "", "", "", date, date)
		if err != nil {
			return nil, nil, err
		}
		result, err := s.store.AnalyticsWithoutSessions(ctx, query)
		if err != nil {
			return nil, nil, err
		}
		rows := make([]database.DailyBreakdown, 0, len(result.Breakdown))
		for _, row := range result.Breakdown {
			rows = append(rows, database.DailyBreakdown{
				Name: row.Name, Tokens: row.Tokens, Events: row.Events,
				Sessions: row.Sessions, Share: row.Share,
			})
		}
		return rows, &result, nil
	}

	machines, totalsResult, err := breakdownFor("machines")
	if err != nil {
		return database.DailySummary{}, err
	}
	projects, _, err := breakdownFor("projects")
	if err != nil {
		return database.DailySummary{}, err
	}
	harnesses, _, err := breakdownFor("harnesses")
	if err != nil {
		return database.DailySummary{}, err
	}
	models, _, err := breakdownFor("models")
	if err != nil {
		return database.DailySummary{}, err
	}

	result := database.DailySummary{
		Date:          date,
		Timezone:      summary.Timezone,
		Tokens:        totalsResult.Summary.Tokens,
		Events:        totalsResult.Summary.Events,
		Sessions:      totalsResult.Summary.Threads,
		EstimatedCost: totalsResult.Summary.EstimatedCost,
		Projects:      projects,
		Harnesses:     harnesses,
		Models:        models,
		Machines:      machines,
	}
	for _, point := range totalsResult.Points {
		result.InputTokens += point.InputTokens
		result.OutputTokens += point.OutputTokens
		result.CacheTokens += point.CachedTokens
	}
	if len(totalsResult.Points) == 0 {
		result.CacheTokens = totalsResult.Summary.Cache.CachedTokens
	}
	unknown := totalsResult.Summary.UnknownEvents
	result.UnknownEvents = unknown
	known := result.Events - unknown
	if known < 0 {
		known = 0
	}
	coverage := 0.0
	if result.Events > 0 {
		coverage = float64(known) / float64(result.Events)
	}
	result.DataQuality = database.InsightDataQuality{
		KnownEvents:   known,
		UnknownEvents: unknown,
		KnownTokens:   result.Tokens,
		EventCoverage: coverage,
		Confidence:    summary.DataQuality.Confidence,
		Qualifier:     summary.DataQuality.Qualifier,
	}
	if summary.LargestSession != nil && summary.LargestSession.Machine == machine {
		result.LargestSession = summary.LargestSession
	}
	return result, nil
}

type mcpQuotaStatusResult struct {
	Quotas []database.QuotaStatus `json:"quotas"`
	Count  int                    `json:"count"`
}

func (s *Server) mcpGetQuotaStatus(ctx context.Context, raw json.RawMessage) (any, error) {
	if err := validateMCPEmptyArgs(raw); err != nil {
		return nil, err
	}
	statuses := s.store.QuotaStatus(ctx, time.Now())
	if statuses == nil {
		statuses = []database.QuotaStatus{}
	}
	return mcpQuotaStatusResult{Quotas: statuses, Count: len(statuses)}, nil
}

type mcpUsageOverviewResult struct {
	Timezone       string                        `json:"timezone"`
	Filter         database.AnalyticsQuery       `json:"filter"`
	StartDate      string                        `json:"start_date"`
	EndDate        string                        `json:"end_date"`
	Bucket         string                        `json:"bucket"`
	LifetimeTokens int64                         `json:"lifetime_tokens"`
	Summary        database.AnalyticsSummary     `json:"summary"`
	Comparison     *database.AnalyticsComparison `json:"comparison,omitempty"`
}

func (s *Server) mcpGetUsageOverview(ctx context.Context, raw json.RawMessage) (any, error) {
	var args mcpUsageArgs
	if err := decodeMCPArgs(raw, &args); err != nil {
		return nil, err
	}
	query, err := mcpAnalyticsQuery(args.Period, args.Dimension, args.Machine, args.Provider, args.Model, args.Tool, args.Project, args.From, args.To)
	if err != nil {
		return nil, err
	}
	result, err := s.store.AnalyticsWithoutSessions(ctx, query)
	if err != nil {
		return nil, err
	}
	return mcpUsageOverviewResult{
		Timezone:       result.Timezone,
		Filter:         result.Filter,
		StartDate:      result.StartDate,
		EndDate:        result.EndDate,
		Bucket:         result.Bucket,
		LifetimeTokens: result.LifetimeTokens,
		Summary:        result.Summary,
		Comparison:     result.Comparison,
	}, nil
}

type mcpUsageBreakdownResult struct {
	Dimension   string                        `json:"dimension"`
	Period      string                        `json:"period"`
	StartDate   string                        `json:"start_date"`
	EndDate     string                        `json:"end_date"`
	TotalTokens int64                         `json:"total_tokens"`
	Breakdown   []database.AnalyticsBreakdown `json:"breakdown"`
}

func (s *Server) mcpGetUsageBreakdown(ctx context.Context, raw json.RawMessage) (any, error) {
	var args mcpUsageArgs
	if err := decodeMCPArgs(raw, &args); err != nil {
		return nil, err
	}
	query, err := mcpAnalyticsQuery(args.Period, args.Dimension, args.Machine, args.Provider, args.Model, args.Tool, args.Project, args.From, args.To)
	if err != nil {
		return nil, err
	}
	result, err := s.store.AnalyticsWithoutSessions(ctx, query)
	if err != nil {
		return nil, err
	}
	breakdown := result.Breakdown
	if breakdown == nil {
		breakdown = []database.AnalyticsBreakdown{}
	}
	return mcpUsageBreakdownResult{
		Dimension:   result.Filter.Dimension,
		Period:      result.Filter.Period,
		StartDate:   result.StartDate,
		EndDate:     result.EndDate,
		TotalTokens: result.Summary.Tokens,
		Breakdown:   breakdown,
	}, nil
}

type mcpSessionsResult struct {
	Sessions []database.SessionRecord `json:"sessions"`
	Count    int                      `json:"count"`
	Limit    int                      `json:"limit"`
}

func (s *Server) mcpListRecentSessions(ctx context.Context, raw json.RawMessage) (any, error) {
	var args mcpSessionsArgs
	if err := decodeMCPArgs(raw, &args); err != nil {
		return nil, err
	}
	limit := args.Limit
	if limit <= 0 {
		limit = 20
	}
	if limit > database.MaxSessionsPageSize {
		limit = database.MaxSessionsPageSize
	}
	query, err := mcpAnalyticsQuery(args.Period, "projects", args.Machine, args.Provider, args.Model, args.Tool, args.Project, args.From, args.To)
	if err != nil {
		return nil, err
	}
	rows, err := s.store.SessionsWithLimit(ctx, query, "when", "desc", limit)
	if err != nil {
		return nil, err
	}
	if rows == nil {
		rows = []database.SessionRecord{}
	}
	return mcpSessionsResult{Sessions: rows, Count: len(rows), Limit: limit}, nil
}

type mcpMachinesResult struct {
	Machines []database.MachineInfo `json:"machines"`
	Count    int                    `json:"count"`
}

func (s *Server) mcpListMachines(ctx context.Context, raw json.RawMessage) (any, error) {
	if err := validateMCPEmptyArgs(raw); err != nil {
		return nil, err
	}
	machines, err := s.store.MachinesAt(ctx, time.Now())
	if err != nil {
		return nil, err
	}
	if machines == nil {
		machines = []database.MachineInfo{}
	}
	return mcpMachinesResult{Machines: machines, Count: len(machines)}, nil
}

func (s *Server) mcpGetPlans(ctx context.Context, raw json.RawMessage) (any, error) {
	var args mcpUsageArgs
	if err := decodeMCPArgs(raw, &args); err != nil {
		return nil, err
	}
	query, err := mcpAnalyticsQuery(args.Period, args.Dimension, args.Machine, args.Provider, args.Model, args.Tool, args.Project, args.From, args.To)
	if err != nil {
		return nil, err
	}
	result, err := s.cachedInsightsForScope(ctx, query, "value")
	if err != nil {
		return nil, err
	}
	return buildPlansAPIResponse(result), nil
}

type mcpAvailableLimitsResult struct {
	Accounts []database.AvailableLimitAccount `json:"accounts"`
	Count    int                              `json:"count"`
}

func (s *Server) mcpGetAvailableLimits(ctx context.Context, raw json.RawMessage) (any, error) {
	if err := validateMCPEmptyArgs(raw); err != nil {
		return nil, err
	}
	accounts, err := s.store.AvailableLimits(ctx, time.Now())
	if err != nil {
		return nil, err
	}
	if accounts == nil {
		accounts = []database.AvailableLimitAccount{}
	}
	return mcpAvailableLimitsResult{Accounts: accounts, Count: len(accounts)}, nil
}

type mcpRateLimitForensicsResult struct {
	Timezone   string                       `json:"timezone"`
	Filter     database.AnalyticsQuery      `json:"filter"`
	StartDate  string                       `json:"start_date"`
	EndDate    string                       `json:"end_date"`
	RateLimits *database.RateLimitForensics `json:"rate_limits,omitempty"`
}

func (s *Server) mcpGetRateLimitForensics(ctx context.Context, raw json.RawMessage) (any, error) {
	var args mcpUsageArgs
	if err := decodeMCPArgs(raw, &args); err != nil {
		return nil, err
	}
	query, err := mcpAnalyticsQuery(args.Period, args.Dimension, args.Machine, args.Provider, args.Model, args.Tool, args.Project, args.From, args.To)
	if err != nil {
		return nil, err
	}
	result, err := s.cachedInsightsForScope(ctx, query, "value")
	if err != nil {
		return nil, err
	}
	var rl *database.RateLimitForensics
	if result.Forensics != nil {
		rl = result.Forensics.RateLimits
	}
	return mcpRateLimitForensicsResult{
		Timezone:   result.Timezone,
		Filter:     result.Filter,
		StartDate:  result.StartDate,
		EndDate:    result.EndDate,
		RateLimits: rl,
	}, nil
}

type mcpUsageSuggestionsResult struct {
	Timezone    string                  `json:"timezone"`
	Filter      database.AnalyticsQuery `json:"filter"`
	StartDate   string                  `json:"start_date"`
	EndDate     string                  `json:"end_date"`
	Suggestions []suggestionView        `json:"suggestions"`
	Count       int                     `json:"count"`
}

func (s *Server) mcpGetUsageSuggestions(ctx context.Context, raw json.RawMessage) (any, error) {
	var args mcpUsageArgs
	if err := decodeMCPArgs(raw, &args); err != nil {
		return nil, err
	}
	query, err := mcpAnalyticsQuery(args.Period, args.Dimension, args.Machine, args.Provider, args.Model, args.Tool, args.Project, args.From, args.To)
	if err != nil {
		return nil, err
	}
	// The patterns scope computes suggestions; sharing it with the Insights
	// page keeps both surfaces on the same cached result for the same query.
	result, err := s.cachedInsightsForScope(ctx, query, "patterns")
	if err != nil {
		return nil, err
	}
	suggestions := buildSuggestionsView(result)
	if suggestions == nil {
		suggestions = []suggestionView{}
	}
	return mcpUsageSuggestionsResult{
		Timezone:    result.Timezone,
		Filter:      result.Filter,
		StartDate:   result.StartDate,
		EndDate:     result.EndDate,
		Suggestions: suggestions,
		Count:       len(suggestions),
	}, nil
}
