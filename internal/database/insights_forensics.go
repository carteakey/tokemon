package database

import (
	"context"
	"database/sql"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/tokemon/tokemon/internal/catalog"
)

// InsightsForensics holds strictly metadata-only behavioral telemetry computed
// from usage_events for the active window and filters. It intentionally omits
// session identifiers, raw event timestamps, prompts, responses, and paths.
type InsightsForensics struct {
	WindowDays              float64                   `json:"window_days"`
	CacheSurvival           CacheSurvivalReport       `json:"cache_survival"`
	ContextGrowth           []ContextDepthBucket      `json:"context_growth,omitempty"`
	Subscriptions           []SubscriptionROI         `json:"subscriptions,omitempty"`
	UnattributedAPICostUSD  float64                   `json:"unattributed_api_cost_usd,omitempty"`
	AccountEconomics        []AccountEconomicRow      `json:"account_economics,omitempty"`
	HarnessEconomics        []HarnessEconomicRow      `json:"harness_economics,omitempty"`
	ProviderEconomics       []ProviderEconomicRow     `json:"provider_economics,omitempty"`
	ModelEconomics          []ModelEconomicRow        `json:"model_economics,omitempty"`
	SessionArchetypes       []SessionArchetypeRow     `json:"session_archetypes,omitempty"`
	ModelSwitches           ModelSwitchSummary        `json:"model_switches"`
	RateLimits              *RateLimitForensics       `json:"rate_limits,omitempty"`
	SubscriptionUtilization []SubscriptionUtilization `json:"subscription_utilization,omitempty"`
	Suggestions             []UsageSuggestion         `json:"suggestions,omitempty"`
}

// CacheSurvivalReport tracks prompt cache hit rate across inter-turn idle gaps
// and quantifies mid-session cold misses.
type CacheSurvivalReport struct {
	Buckets            []string              `json:"buckets"`
	Overall            []CacheGapPoint       `json:"overall,omitempty"`
	ByProvider         []CacheSurvivalSeries `json:"by_provider,omitempty"`
	TotalColdMisses    int64                 `json:"total_cold_misses"`
	ShortGapColdMisses int64                 `json:"short_gap_cold_misses"`
	ColdMissTokens     int64                 `json:"cold_miss_tokens"`
	ColdMissPenaltyUSD float64               `json:"cold_miss_penalty_usd"`
	HasPenalty         bool                  `json:"has_penalty"`
}

type CacheSurvivalSeries struct {
	Provider           string          `json:"provider"`
	Turns              int64           `json:"turns"`
	OverallHitRate     float64         `json:"overall_hit_rate"`
	ColdMisses         int64           `json:"cold_misses"`
	ColdMissPenaltyUSD float64         `json:"cold_miss_penalty_usd"`
	DefaultHidden      bool            `json:"default_hidden,omitempty"`
	Points             []CacheGapPoint `json:"points"`
}

type CacheGapPoint struct {
	Bucket         string  `json:"bucket"`
	Turns          int64   `json:"turns"`
	HitRate        float64 `json:"hit_rate"`
	HasData        bool    `json:"has_data"`
	ColdMisses     int64   `json:"cold_misses"`
	ColdMissTokens int64   `json:"cold_miss_tokens"`
	PenaltyUSD     float64 `json:"penalty_usd"`
}

type ContextDepthBucket struct {
	Label              string  `json:"label"`
	Turns              int64   `json:"turns"`
	Tokens             int64   `json:"tokens"`
	TokenShare         float64 `json:"token_share"`
	AvgPromptTokens    int64   `json:"avg_prompt_tokens"`
	AvgOutputTokens    int64   `json:"avg_output_tokens"`
	AvgReasoningTokens int64   `json:"avg_reasoning_tokens"`
	HasReasoning       bool    `json:"has_reasoning"`
	CacheHitRate       float64 `json:"cache_hit_rate"`
	HasCacheRate       bool    `json:"has_cache_rate"`
}

type AccountEconomicRow struct {
	AccountKey            string   `json:"account_key"`
	Label                 string   `json:"label"`
	Provider              string   `json:"provider"`
	Harnesses             []string `json:"harnesses,omitempty"`
	Machines              []string `json:"machines,omitempty"`
	Tokens                int64    `json:"tokens"`
	Events                int64    `json:"events"`
	Sessions              int64    `json:"sessions"`
	PricedTokens          int64    `json:"priced_tokens"`
	UnpricedTokens        int64    `json:"unpriced_tokens"`
	APICostUSD            float64  `json:"api_cost_usd"`
	HasCost               bool     `json:"has_cost"`
	MonthlyRunRateUSD     float64  `json:"monthly_run_rate_usd"`
	HasMonthlyRunRate     bool     `json:"has_monthly_run_rate"`
	CacheSavingsUSD       float64  `json:"cache_savings_usd"`
	HasCacheSavings       bool     `json:"has_cache_savings"`
	SuggestedPlanUSD      float64  `json:"suggested_plan_usd"`
	DefaultExcluded       bool     `json:"default_excluded,omitempty"`
	DetectedPlanName      string   `json:"detected_plan_name,omitempty"`
	DetectedBillingMode   string   `json:"detected_billing_mode,omitempty"`
	DetectedActiveStart   string   `json:"detected_active_start,omitempty"`
	DetectedActiveUntil   string   `json:"detected_active_until,omitempty"`
	DetectedSuggestedUSD  float64  `json:"detected_suggested_usd,omitempty"`
	CoveredBySubscription bool     `json:"covered_by_subscription,omitempty"`
}

type HarnessEconomicRow struct {
	Key               string  `json:"key"`
	Provider          string  `json:"provider"`
	Tool              string  `json:"tool"`
	Tokens            int64   `json:"tokens"`
	Events            int64   `json:"events"`
	Sessions          int64   `json:"sessions"`
	PricedTokens      int64   `json:"priced_tokens"`
	UnpricedTokens    int64   `json:"unpriced_tokens"`
	APICostUSD        float64 `json:"api_cost_usd"`
	HasCost           bool    `json:"has_cost"`
	MonthlyRunRateUSD float64 `json:"monthly_run_rate_usd"`
	HasMonthlyRunRate bool    `json:"has_monthly_run_rate"`
	CacheSavingsUSD   float64 `json:"cache_savings_usd"`
	HasCacheSavings   bool    `json:"has_cache_savings"`
	SuggestedPlanUSD  float64 `json:"suggested_plan_usd"`
	DefaultExcluded   bool    `json:"default_excluded,omitempty"`
}

type ProviderEconomicRow struct {
	Provider          string  `json:"provider"`
	Tokens            int64   `json:"tokens"`
	Events            int64   `json:"events"`
	Sessions          int64   `json:"sessions"`
	PricedTokens      int64   `json:"priced_tokens"`
	UnpricedTokens    int64   `json:"unpriced_tokens"`
	APICostUSD        float64 `json:"api_cost_usd"`
	HasCost           bool    `json:"has_cost"`
	MonthlyRunRateUSD float64 `json:"monthly_run_rate_usd"`
	HasMonthlyRunRate bool    `json:"has_monthly_run_rate"`
	CacheHitRate      float64 `json:"cache_hit_rate"`
	HasCacheRate      bool    `json:"has_cache_rate"`
	CacheSavingsUSD   float64 `json:"cache_savings_usd"`
	HasCacheSavings   bool    `json:"has_cache_savings"`
	ReasoningShare    float64 `json:"reasoning_share"`
	HasReasoning      bool    `json:"has_reasoning"`
	SuggestedPlanUSD  float64 `json:"suggested_plan_usd"`
}

type ModelEconomicRow struct {
	Model                   string  `json:"model"`
	Provider                string  `json:"provider"`
	Tokens                  int64   `json:"tokens"`
	Events                  int64   `json:"events"`
	Sessions                int64   `json:"sessions"`
	AvgTurnsPerSession      float64 `json:"avg_turns_per_session"`
	APICostUSD              float64 `json:"api_cost_usd"`
	HasCost                 bool    `json:"has_cost"`
	EffectiveCostPerMillion float64 `json:"effective_cost_per_million"`
	HasEffectiveCost        bool    `json:"has_effective_cost"`
	CacheHitRate            float64 `json:"cache_hit_rate"`
	HasCacheRate            bool    `json:"has_cache_rate"`
	CacheSavingsUSD         float64 `json:"cache_savings_usd"`
	HasCacheSavings         bool    `json:"has_cache_savings"`
	ReasoningShare          float64 `json:"reasoning_share"`
	HasReasoning            bool    `json:"has_reasoning"`
	OutputInputRatio        float64 `json:"output_input_ratio"`
	HasOutputInputRatio     bool    `json:"has_output_input_ratio"`
}

type SessionArchetypeRow struct {
	Label        string  `json:"label"`
	Sessions     int64   `json:"sessions"`
	SessionShare float64 `json:"session_share"`
	Tokens       int64   `json:"tokens"`
	TokenShare   float64 `json:"token_share"`
	AvgTokens    int64   `json:"avg_tokens"`
	CacheHitRate float64 `json:"cache_hit_rate"`
	HasCacheRate bool    `json:"has_cache_rate"`
	CostUSD      float64 `json:"cost_usd"`
	HasCost      bool    `json:"has_cost"`
}

type ModelSwitchSummary struct {
	TotalSwitches        int64   `json:"total_switches"`
	SessionsWithSwitches int64   `json:"sessions_with_switches"`
	TotalSessions        int64   `json:"total_sessions"`
	SwitchTurnHitRate    float64 `json:"switch_turn_hit_rate"`
	HasSwitchHitRate     bool    `json:"has_switch_hit_rate"`
	SteadyTurnHitRate    float64 `json:"steady_turn_hit_rate"`
	HasSteadyHitRate     bool    `json:"has_steady_hit_rate"`
}

var cacheGapBucketLabels = []string{
	"First turn",
	"<30s",
	"30–60s",
	"1–2m",
	"2–5m",
	"5–15m",
	"15m+",
}

var contextDepthLabels = []string{
	"1–5",
	"6–15",
	"16–30",
	"31–60",
	"61–120",
	"121+",
}

var archetypeLabels = []string{
	"Quick (1–4 turns)",
	"Focused (5–20)",
	"Deep Agentic (21–60)",
	"Marathon (61+)",
}

func cacheGapBucketIndex(gapSeconds float64, isFirst bool) int {
	if isFirst || gapSeconds < 0 {
		return 0
	}
	switch {
	case gapSeconds < 30:
		return 1
	case gapSeconds < 60:
		return 2
	case gapSeconds < 120:
		return 3
	case gapSeconds < 300:
		return 4
	case gapSeconds < 900:
		return 5
	default:
		return 6
	}
}

func contextDepthIndex(turnIndex int) int {
	switch {
	case turnIndex <= 5:
		return 0
	case turnIndex <= 15:
		return 1
	case turnIndex <= 30:
		return 2
	case turnIndex <= 60:
		return 3
	case turnIndex <= 120:
		return 4
	default:
		return 5
	}
}

func sessionArchetypeIndex(turns int) int {
	switch {
	case turns <= 4:
		return 0
	case turns <= 20:
		return 1
	case turns <= 60:
		return 2
	default:
		return 3
	}
}

// normalizeForensicProvider maps raw provider strings (including account-prefixed
// or harness-scoped aliases) into canonical account/provider keys while keeping
// distinct subscription plans like opencode-go separate.
func normalizeForensicProvider(provider string) string {
	p := strings.ToLower(strings.TrimSpace(provider))
	if p == "" {
		return ""
	}
	if strings.HasPrefix(p, "account:") {
		rest := strings.TrimPrefix(p, "account:")
		switch {
		case strings.Contains(rest, "zai") || strings.Contains(rest, "zhipu"):
			return "zai"
		case strings.Contains(rest, "anthropic") || strings.Contains(rest, "claude"):
			return "anthropic"
		case strings.Contains(rest, "openai") || strings.Contains(rest, "codex"):
			return "openai"
		case strings.Contains(rest, "google") || strings.Contains(rest, "gemini"):
			return "google"
		}
	}
	switch p {
	case "z.ai", "zhipu", "zai":
		return "zai"
	case "openai-codex":
		return "openai"
	case "opencode-go":
		return "opencode-go"
	default:
		return p
	}
}

func accountDisplayLabel(normProvider, accountKey string) string {
	if trimmed := strings.TrimSpace(accountKey); trimmed != "" {
		// Format opaque hashed provider keys such as "google-1a2b3c4d" as
		// "Google · 1a2b3c4d" while keeping user-defined labels verbatim.
		if prefix, suffix, ok := strings.Cut(trimmed, "-"); ok && isShortHexHash(suffix) {
			provName := providerShortName(normalizeForensicProvider(prefix))
			if provName != "" {
				return provName + " · " + strings.ToLower(suffix)
			}
		}
		return trimmed
	}
	switch normProvider {
	case "anthropic":
		return "Anthropic Account"
	case "openai":
		return "OpenAI Account"
	case "google":
		return "Google Account"
	case "opencode-go":
		return "OpenCode Go"
	case "opencode":
		return "OpenCode Account"
	case "zai":
		return "Z.ai Plan"
	case "deepseek":
		return "DeepSeek Account"
	case "github":
		return "GitHub Copilot"
	case "xai", "spacexai":
		return "xAI Account"
	case "mistral":
		return "Mistral Account"
	case "alibaba", "qwen":
		return "Alibaba Account"
	case "moonshot":
		return "Moonshot Account"
	case "minimax":
		return "MiniMax Account"
	case "meta":
		return "Meta Account"
	case "nvidia":
		return "NVIDIA Account"
	case "", "unknown":
		return "Unknown Account"
	default:
		return strings.ToUpper(normProvider[:1]) + normProvider[1:] + " Account"
	}
}

func isShortHexHash(s string) bool {
	if len(s) != 8 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

func providerShortName(normProvider string) string {
	switch normProvider {
	case "google":
		return "Google"
	case "anthropic":
		return "Anthropic"
	case "openai":
		return "OpenAI"
	case "zai":
		return "Z.ai"
	case "deepseek":
		return "DeepSeek"
	case "github":
		return "GitHub"
	case "xai", "spacexai":
		return "xAI"
	case "mistral":
		return "Mistral"
	case "alibaba", "qwen":
		return "Alibaba"
	case "moonshot":
		return "Moonshot"
	case "minimax":
		return "MiniMax"
	case "meta":
		return "Meta"
	case "nvidia":
		return "NVIDIA"
	case "opencode", "opencode-go":
		return "OpenCode"
	default:
		return ""
	}
}

func sortedStringSet(set map[string]struct{}) []string {
	if len(set) == 0 {
		return nil
	}
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func suggestedMonthlyPlanUSD(provider string) float64 {
	switch normalizeForensicProvider(provider) {
	case "anthropic":
		return 200
	case "openai":
		return 200
	case "google":
		return 20
	default:
		return 20
	}
}

type forensicCacheRates struct {
	valid          bool
	inputRate      float64
	cacheReadRate  float64
	cacheWriteRate float64
}

func (s *Store) forensicRatesForModel(modelID string) forensicCacheRates {
	if s.catalog == nil || modelID == "" {
		return forensicCacheRates{}
	}
	_, model, ok := s.catalog.Resolve(modelID)
	if !ok || model.Pricing.Mode != "standard" || model.Pricing.InputPricePerMillion == nil {
		return forensicCacheRates{}
	}
	inRate := *model.Pricing.InputPricePerMillion
	crRate := inRate
	if model.Pricing.CacheReadPricePerMillion != nil {
		crRate = *model.Pricing.CacheReadPricePerMillion
	}
	cwRate := inRate
	if model.Pricing.CacheWritePricePerMillion != nil {
		cwRate = *model.Pricing.CacheWritePricePerMillion
	}
	return forensicCacheRates{
		valid:          true,
		inputRate:      inRate,
		cacheReadRate:  crRate,
		cacheWriteRate: cwRate,
	}
}

func (s *Store) insightsForensicsWithOptions(ctx context.Context, where string, args []any, query AnalyticsQuery, start, end time.Time, opts InsightsOptions) (*InsightsForensics, error) {
	needSubsAndAcct := opts.IncludeValue
	needSessions := opts.IncludeArchetypes || opts.IncludeEfficiency || opts.IncludeValue || opts.IncludeSuggestions
	needRates := opts.IncludeEfficiency || opts.IncludeValue
	needUsageByProv := opts.IncludeEfficiency || opts.IncludeValue
	needUtilEvents := opts.IncludeValue
	fullForensics := opts.IncludeArchetypes && opts.IncludeEfficiency && opts.IncludeValue

	var (
		subs              []Subscription
		acctAliases       map[string]string
		detectedList      []DetectedAccountSummary
		detectedByProvKey map[string]DetectedAccountSummary
		detectedByProv    map[string][]DetectedAccountSummary
	)
	if needSubsAndAcct {
		subs, _ = s.ListSubscriptions(ctx)
		aliases, _ := s.DisplayAliases(ctx)
		acctAliases = accountAliasLookup(aliases)
		detectedList, _ = s.ListDetectedAccounts(ctx)
		detectedByProvKey = make(map[string]DetectedAccountSummary, len(detectedList))
		detectedByProv = make(map[string][]DetectedAccountSummary)
		for _, det := range detectedList {
			normProv := normalizeForensicProvider(det.Provider)
			detectedByProvKey[normProv+"\x1f"+strings.ToLower(strings.TrimSpace(det.AccountKey))] = det
			detectedByProv[normProv] = append(detectedByProv[normProv], det)
		}
	}
	loc := s.reportingLocation()
	nowLocal := query.Now
	if nowLocal.IsZero() {
		nowLocal = time.Now().UTC()
	}
	nowLocal = nowLocal.In(loc)
	todayDate := nowLocal.Format("2006-01-02")

	type subAccum struct {
		sub            Subscription
		matchedTokens  int64
		matchedEvents  int64
		pricedTokens   int64
		unpricedTokens int64
		costUSD        float64
		hasCost        bool
		cacheSavings   float64
		hasSavings     bool
		cycleStart     string
		cycleEnd       string
		cycleCostUSD   float64
		cycleTokens    int64
		activeNow      bool
		harnesses      map[string]struct{}
	}
	var subAccums []subAccum
	if needSubsAndAcct {
		subAccums = make([]subAccum, len(subs))
		for i, sub := range subs {
			active := sub.StartDate <= todayDate && (sub.EndDate == "" || todayDate <= sub.EndDate)
			cs, ce := "", ""
			if active && (sub.BillingMode == BillingModeSubscription || (sub.BillingMode == BillingModeTrial && sub.MonthlyUSD > 0)) {
				cs, ce = currentBillingCycleDates(sub.BillingDay, nowLocal)
			}
			subAccums[i] = subAccum{
				sub:        sub,
				cycleStart: cs,
				cycleEnd:   ce,
				activeNow:  active,
				harnesses:  make(map[string]struct{}),
			}
		}
	}
	var unattributedAPICost float64

	orderClause := ""
	if needSessions {
		orderClause = "\nORDER BY machine_id, tool, session_id, timestamp, event_id"
	}
	rows, err := s.readHandle().QueryContext(ctx, `SELECT
timestamp, machine_id, tool, provider, COALESCE(account_key, ''),
COALESCE(NULLIF(canonical_model, ''), raw_model),
COALESCE(session_id, ''),
input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, reasoning_tokens, total_tokens, cost,
COALESCE(user_turns, 0), COALESCE(tool_calls, 0), duration_ms, adapter
FROM usage_events
WHERE `+where+orderClause, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	type gapAccum struct {
		turns          int64
		cached         int64
		prompt         int64
		coldMisses     int64
		coldMissTokens int64
		penaltyUSD     float64
	}
	type providerGapAccum struct {
		provider       string
		turns          int64
		cached         int64
		prompt         int64
		coldMisses     int64
		coldMissTokens int64
		penaltyUSD     float64
		buckets        [7]gapAccum
	}
	type depthAccum struct {
		turns          int64
		tokens         int64
		promptSum      int64
		promptEvents   int64
		outputSum      int64
		outputEvents   int64
		reasonSum      int64
		reasonEvents   int64
		cachedSum      int64
		cachePromptSum int64
	}
	type acctEconAccum struct {
		accountKey     string
		rawAccountKey  string
		label          string
		provider       string
		harnesses      map[string]struct{}
		machines       map[string]struct{}
		tokens         int64
		events         int64
		coveredEvents  int64
		sessions       int64
		pricedTokens   int64
		unpricedTokens int64
		costUSD        float64
		hasCost        bool
		cacheSavings   float64
		hasSavings     bool
	}
	type harnessEconAccum struct {
		key            string
		provider       string
		tool           string
		tokens         int64
		events         int64
		sessions       int64
		pricedTokens   int64
		unpricedTokens int64
		costUSD        float64
		hasCost        bool
		cacheSavings   float64
		hasSavings     bool
	}
	type provEconAccum struct {
		provider       string
		tokens         int64
		events         int64
		sessions       int64
		pricedTokens   int64
		unpricedTokens int64
		costUSD        float64
		hasCost        bool
		cachedSum      int64
		cachePromptSum int64
		cacheSavings   float64
		hasSavings     bool
		reasonSum      int64
		reasonOutSum   int64
		hasReasoning   bool
	}
	type modelEconAccum struct {
		model          string
		provider       string
		tokens         int64
		events         int64
		sessions       int64
		pricedTokens   int64
		costUSD        float64
		hasCost        bool
		cachedSum      int64
		cachePromptSum int64
		cacheSavings   float64
		hasSavings     bool
		reasonSum      int64
		reasonOutSum   int64
		hasReasoning   bool
		inputSum       int64
		outputSum      int64
		ioEvents       int64
	}
	type archetypeAccum struct {
		sessions       int64
		tokens         int64
		cachedSum      int64
		cachePromptSum int64
		costUSD        float64
		hasCost        bool
	}
	type sessionState struct {
		active         bool
		key            string
		turns          int
		tokens         int64
		cachedSum      int64
		cachePromptSum int64
		costUSD        float64
		hasCost        bool
		hasSwitch      bool
		lastTime       time.Time
		hasLastTime    bool
		lastModel      string
		seenProviders  map[string]struct{}
		seenAccounts   map[string]struct{}
		seenHarnesses  map[string]struct{}
		seenModels     map[string]struct{}
	}

	var (
		overallGaps        [7]gapAccum
		providerGaps       = make(map[string]*providerGapAccum)
		depthBuckets       [6]depthAccum
		provEcons          = make(map[string]*provEconAccum)
		acctEcons          = make(map[string]*acctEconAccum)
		harnessEcons       = make(map[string]*harnessEconAccum)
		modelEcons         = make(map[string]*modelEconAccum)
		archetypes         [4]archetypeAccum
		rateCache          = make(map[string]forensicCacheRates)
		usageByProv        = make(map[string][]forensicUsageSlice)
		utilEvents         []utilUsageEvent
		totalWindowTokens  int64
		totalColdMisses    int64
		shortGapColdMisses int64
		coldMissTokens     int64
		coldMissPenaltyUSD float64
		hasPenalty         bool
		totalSessions      int64
		totalSwitches      int64
		sessionsWithSwitch int64
		switchCached       int64
		switchPrompt       int64
		steadyCached       int64
		steadyPrompt       int64
		minObserved        time.Time
		maxObserved        time.Time
		curSession         sessionState
	)

	var suggestionAccum *suggestionAccumulator
	if opts.IncludeSuggestions {
		suggestionAccum = newSuggestionAccumulator()
	}

	getRates := func(modelID string) forensicCacheRates {
		if r, ok := rateCache[modelID]; ok {
			return r
		}
		r := s.forensicRatesForModel(modelID)
		rateCache[modelID] = r
		return r
	}

	flushSession := func() {
		if !curSession.active {
			return
		}
		totalSessions++
		idx := sessionArchetypeIndex(curSession.turns)
		a := &archetypes[idx]
		a.sessions++
		a.tokens += curSession.tokens
		a.cachedSum += curSession.cachedSum
		a.cachePromptSum += curSession.cachePromptSum
		if curSession.hasCost {
			a.costUSD += curSession.costUSD
			a.hasCost = true
		}
		if curSession.hasSwitch {
			sessionsWithSwitch++
		}
		for p := range curSession.seenProviders {
			if pe := provEcons[p]; pe != nil {
				pe.sessions++
			}
		}
		for ak := range curSession.seenAccounts {
			if ae := acctEcons[ak]; ae != nil {
				ae.sessions++
			}
		}
		for hk := range curSession.seenHarnesses {
			if he := harnessEcons[hk]; he != nil {
				he.sessions++
			}
		}
		for m := range curSession.seenModels {
			if me := modelEcons[m]; me != nil {
				me.sessions++
			}
		}
		curSession = sessionState{}
	}

	for rows.Next() {
		var tsRaw, machine, tool, provider, accountKey, model, sessionID, adapterName string
		var input, output, cacheRead, cacheWrite, reasoning, total, durationMS sql.NullInt64
		var userTurns, toolCalls int64
		var cost sql.NullFloat64
		if err := rows.Scan(&tsRaw, &machine, &tool, &provider, &accountKey, &model, &sessionID,
			&input, &output, &cacheRead, &cacheWrite, &reasoning, &total, &cost,
			&userTurns, &toolCalls, &durationMS, &adapterName); err != nil {
			return nil, err
		}
		if provider == "" {
			provider = "unknown"
		}
		normProv := normalizeForensicProvider(provider)
		if normProv == "" {
			normProv = "unknown"
		}
		toolNorm := strings.ToLower(strings.TrimSpace(tool))
		if model == "" {
			model = "unknown"
		}
		var inVal, crVal, cwVal, outVal, reasonVal int64
		if input.Valid {
			inVal = input.Int64
		}
		if cacheRead.Valid {
			crVal = cacheRead.Int64
		}
		if cacheWrite.Valid {
			cwVal = cacheWrite.Int64
		}
		if output.Valid {
			outVal = output.Int64
		}
		if reasoning.Valid {
			reasonVal = reasoning.Int64
		}

		parsedAt, parseErr := timeParse(tsRaw)
		if parseErr == nil && needUsageByProv {
			if minObserved.IsZero() || parsedAt.Before(minObserved) {
				minObserved = parsedAt
			}
			if maxObserved.IsZero() || parsedAt.After(maxObserved) {
				maxObserved = parsedAt
			}
			if normProv == "openai" || normProv == "anthropic" || normProv == "google" {
				usageByProv[normProv] = append(usageByProv[normProv], forensicUsageSlice{
					ts:               parsedAt.UTC(),
					provider:         normProv,
					accountKey:       strings.TrimSpace(accountKey),
					model:            model,
					tokens:           total.Int64,
					inputTokens:      inVal,
					outputTokens:     outVal,
					cacheReadTokens:  crVal,
					cacheWriteTokens: cwVal,
					reasoningTokens:  reasonVal,
					cost:             cost.Float64,
					hasCost:          cost.Valid,
				})
			}
		} else if parseErr == nil {
			if minObserved.IsZero() || parsedAt.Before(minObserved) {
				minObserved = parsedAt
			}
			if maxObserved.IsZero() || parsedAt.After(maxObserved) {
				maxObserved = parsedAt
			}
		}

		if suggestionAccum != nil {
			suggestionAccum.observe(parsedAt, parseErr, machine, tool, adapterName, sessionID, input, cacheRead, cacheWrite)
		}

		if !needSessions {
			continue
		}

		// Manage session boundary when sessionID is present.
		hasSession := sessionID != ""
		var sessionKey string
		if hasSession {
			sessionKey = machine + "\x1f" + tool + "\x1f" + sessionID
			if !curSession.active || curSession.key != sessionKey {
				flushSession()
				curSession = sessionState{
					active:        true,
					key:           sessionKey,
					seenProviders: make(map[string]struct{}, 2),
					seenAccounts:  make(map[string]struct{}, 2),
					seenHarnesses: make(map[string]struct{}, 2),
					seenModels:    make(map[string]struct{}, 2),
				}
			}
		} else if curSession.active {
			flushSession()
		}

		var evTokens int64
		if total.Valid {
			evTokens = total.Int64
			totalWindowTokens += evTokens
		}
		if parseErr == nil && needUtilEvents {
			utilEvents = append(utilEvents, utilUsageEvent{
				ts:               parsedAt.UTC(),
				provider:         provider,
				normProvider:     normProv,
				tool:             toolNorm,
				machineID:        strings.TrimSpace(machine),
				accountKey:       strings.TrimSpace(accountKey),
				sessionID:        sessionID,
				tokens:           evTokens,
				inputTokens:      inVal,
				outputTokens:     outVal,
				cacheReadTokens:  crVal,
				cacheWriteTokens: cwVal,
				reasoningTokens:  reasonVal,
				cost:             cost.Float64,
				hasCost:          cost.Valid,
				userTurns:        userTurns,
				toolCalls:        toolCalls,
				durationMS:       durationMS.Int64,
			})
		}

		// Prompt components & true cache hit denominator (includes cache_write for Anthropic).
		promptTokens := inVal + crVal + cwVal
		cacheEligible := input.Valid && cacheRead.Valid && promptTokens > 0

		var rates forensicCacheRates
		var cacheSavings float64
		hasSavings := false
		if needRates {
			rates = getRates(model)
			if rates.valid && cacheRead.Valid && crVal > 0 && rates.inputRate > rates.cacheReadRate {
				cacheSavings = float64(crVal) * (rates.inputRate - rates.cacheReadRate) / 1_000_000
				hasSavings = true
			}
		}

		// Provider economics (normalized provider key)
		if fullForensics {
			pe := provEcons[normProv]
			if pe == nil {
				pe = &provEconAccum{provider: normProv}
				provEcons[normProv] = pe
			}
			pe.events++
			if total.Valid {
				pe.tokens += evTokens
				if cost.Valid {
					pe.pricedTokens += evTokens
				} else {
					pe.unpricedTokens += evTokens
				}
			}
			if cost.Valid {
				pe.costUSD += cost.Float64
				pe.hasCost = true
			}
			if cacheEligible {
				pe.cachedSum += crVal
				pe.cachePromptSum += promptTokens
			}
			if hasSavings {
				pe.cacheSavings += cacheSavings
				pe.hasSavings = true
			}
			if reasoning.Valid && output.Valid && outVal > 0 {
				pe.reasonSum += reasonVal
				pe.reasonOutSum += outVal
				pe.hasReasoning = true
			}
		}

		var acctMapKey string
		var harnessKey string
		if needSubsAndAcct {
			// Account-basis economics (rolls up all harnesses under each provider/account)
			trimmedAcct := strings.TrimSpace(accountKey)
			acctKeyField := normProv
			acctMapKey = normProv
			acctLabel := resolveAccountDisplayLabel(normProv, "", acctAliases)
			if trimmedAcct != "" {
				acctLower := strings.ToLower(trimmedAcct)
				acctKeyField = strings.TrimPrefix(acctLower, "acct:")
				acctMapKey = normProv + "\x1f" + acctKeyField
				acctLabel = resolveAccountDisplayLabel(normProv, trimmedAcct, acctAliases)
			}
			ae := acctEcons[acctMapKey]
			if ae == nil {
				ae = &acctEconAccum{
					accountKey:    acctKeyField,
					rawAccountKey: trimmedAcct,
					label:         acctLabel,
					provider:      normProv,
					harnesses:     make(map[string]struct{}, 2),
					machines:      make(map[string]struct{}, 2),
				}
				acctEcons[acctMapKey] = ae
			}
			ae.events++
			if toolNorm != "" {
				ae.harnesses[toolNorm] = struct{}{}
			}
			if mach := strings.TrimSpace(machine); mach != "" {
				ae.machines[mach] = struct{}{}
			}
			if total.Valid {
				ae.tokens += evTokens
				if cost.Valid {
					ae.pricedTokens += evTokens
				} else {
					ae.unpricedTokens += evTokens
				}
			}
			if cost.Valid {
				ae.costUSD += cost.Float64
				ae.hasCost = true
			}
			if hasSavings {
				ae.cacheSavings += cacheSavings
				ae.hasSavings = true
			}

			// Harness-basis economics (keyed by provider + tool)
			harnessTool := toolNorm
			if harnessTool == "" {
				harnessTool = "unknown"
			}
			harnessKey = normProv + ":" + harnessTool
			he := harnessEcons[harnessKey]
			if he == nil {
				he = &harnessEconAccum{
					key:      harnessKey,
					provider: normProv,
					tool:     harnessTool,
				}
				harnessEcons[harnessKey] = he
			}
			he.events++
			if total.Valid {
				he.tokens += evTokens
				if cost.Valid {
					he.pricedTokens += evTokens
				} else {
					he.unpricedTokens += evTokens
				}
			}
			if cost.Valid {
				he.costUSD += cost.Float64
				he.hasCost = true
			}
			if hasSavings {
				he.cacheSavings += cacheSavings
				he.hasSavings = true
			}

			// Date-bounded subscription attribution
			if len(subs) > 0 && parseErr == nil {
				localDate := parsedAt.In(loc).Format("2006-01-02")
				if sIdx := matchSubscriptionWithAliases(subs, localDate, provider, tool, machine, accountKey, acctAliases); sIdx >= 0 {
					ae.coveredEvents++
					sa := &subAccums[sIdx]
					sa.matchedEvents++
					if toolNorm != "" {
						sa.harnesses[toolNorm] = struct{}{}
					}
					if total.Valid {
						sa.matchedTokens += evTokens
						if cost.Valid {
							sa.pricedTokens += evTokens
						} else {
							sa.unpricedTokens += evTokens
						}
					}
					if cost.Valid {
						sa.costUSD += cost.Float64
						sa.hasCost = true
					}
					if hasSavings {
						sa.cacheSavings += cacheSavings
						sa.hasSavings = true
					}
					if sa.cycleStart != "" && localDate >= sa.cycleStart && localDate <= sa.cycleEnd {
						if total.Valid {
							sa.cycleTokens += evTokens
						}
						if cost.Valid {
							sa.cycleCostUSD += cost.Float64
						}
					}
				} else if cost.Valid {
					unattributedAPICost += cost.Float64
				}
			}
		}

		// Model economics
		var modelKey string
		if opts.IncludeEfficiency {
			modelKey = normProv + "\x1f" + model
			me := modelEcons[modelKey]
			if me == nil {
				me = &modelEconAccum{model: model, provider: normProv}
				modelEcons[modelKey] = me
			}
			me.events++
			if total.Valid {
				me.tokens += evTokens
				if cost.Valid {
					me.pricedTokens += evTokens
				}
			}
			if cost.Valid {
				me.costUSD += cost.Float64
				me.hasCost = true
			}
			if cacheEligible {
				me.cachedSum += crVal
				me.cachePromptSum += promptTokens
			}
			if hasSavings {
				me.cacheSavings += cacheSavings
				me.hasSavings = true
			}
			if reasoning.Valid && output.Valid && outVal > 0 {
				me.reasonSum += reasonVal
				me.reasonOutSum += outVal
				me.hasReasoning = true
			}
			if input.Valid && output.Valid {
				me.inputSum += inVal + crVal + cwVal
				me.outputSum += outVal
				me.ioEvents++
			}
		}

		// Session-scoped forensics: gap survival, depth bloat, model switches, archetypes.
		if hasSession {
			curSession.turns++
			curSession.tokens += evTokens
			if fullForensics {
				curSession.seenProviders[normProv] = struct{}{}
			}
			if needSubsAndAcct {
				curSession.seenAccounts[acctMapKey] = struct{}{}
				curSession.seenHarnesses[harnessKey] = struct{}{}
			}
			if opts.IncludeEfficiency {
				curSession.seenModels[modelKey] = struct{}{}
			}
			if cacheEligible {
				curSession.cachedSum += crVal
				curSession.cachePromptSum += promptTokens
			}
			if cost.Valid {
				curSession.costUSD += cost.Float64
				curSession.hasCost = true
			}

			isFirstTurn := curSession.turns == 1
			var gapSeconds float64
			if !isFirstTurn && parseErr == nil && curSession.hasLastTime {
				gapSeconds = parsedAt.Sub(curSession.lastTime).Seconds()
				if gapSeconds < 0 {
					gapSeconds = 0
				}
			}

			if opts.IncludeArchetypes {
				isModelSwitch := !isFirstTurn && curSession.lastModel != "" && curSession.lastModel != model
				if isModelSwitch {
					totalSwitches++
					curSession.hasSwitch = true
				}
				if cacheEligible {
					if isModelSwitch {
						switchCached += crVal
						switchPrompt += promptTokens
					} else if !isFirstTurn {
						steadyCached += crVal
						steadyPrompt += promptTokens
					}
				}
			}

			if opts.IncludeEfficiency {
				if cacheEligible {
					gapIdx := cacheGapBucketIndex(gapSeconds, isFirstTurn || !curSession.hasLastTime)

					// Cold miss detection on follow-up turns (gapIdx > 0):
					// - Implicit caching (Google/OpenAI): cache_read == 0 on a >=10K prompt
					// - Explicit cache-write (Anthropic): cache_write >= 10K dominating prompt
					isColdMiss := false
					var coldTok int64
					var penalty float64
					if gapIdx > 0 {
						if cwVal >= 10_000 && cwVal > crVal {
							isColdMiss = true
							coldTok = cwVal
							if rates.valid && rates.cacheWriteRate > rates.cacheReadRate {
								penalty = float64(cwVal) * (rates.cacheWriteRate - rates.cacheReadRate) / 1_000_000
							}
						} else if crVal == 0 && inVal >= 10_000 {
							isColdMiss = true
							coldTok = inVal
							if rates.valid && rates.inputRate > rates.cacheReadRate {
								penalty = float64(inVal) * (rates.inputRate - rates.cacheReadRate) / 1_000_000
							}
						}
					}

					og := &overallGaps[gapIdx]
					og.turns++
					og.cached += crVal
					og.prompt += promptTokens
					if isColdMiss {
						og.coldMisses++
						og.coldMissTokens += coldTok
						og.penaltyUSD += penalty
						totalColdMisses++
						if gapIdx <= 3 { // <2m gap cold miss
							shortGapColdMisses++
						}
						coldMissTokens += coldTok
						if penalty > 0 {
							coldMissPenaltyUSD += penalty
							hasPenalty = true
						}
					}

					pg := providerGaps[normProv]
					if pg == nil {
						pg = &providerGapAccum{provider: normProv}
						providerGaps[normProv] = pg
					}
					pg.turns++
					pg.cached += crVal
					pg.prompt += promptTokens
					pb := &pg.buckets[gapIdx]
					pb.turns++
					pb.cached += crVal
					pb.prompt += promptTokens
					if isColdMiss {
						pg.coldMisses++
						pg.coldMissTokens += coldTok
						pg.penaltyUSD += penalty
						pb.coldMisses++
						pb.coldMissTokens += coldTok
						pb.penaltyUSD += penalty
					}
				}

				// Context depth bucket
				dIdx := contextDepthIndex(curSession.turns)
				db := &depthBuckets[dIdx]
				db.turns++
				db.tokens += evTokens
				if promptTokens > 0 {
					db.promptSum += promptTokens
					db.promptEvents++
				}
				if output.Valid {
					db.outputSum += outVal
					db.outputEvents++
				}
				if reasoning.Valid {
					db.reasonSum += reasonVal
					db.reasonEvents++
				}
				if cacheEligible {
					db.cachedSum += crVal
					db.cachePromptSum += promptTokens
				}
			}

			if parseErr == nil {
				curSession.lastTime = parsedAt
				curSession.hasLastTime = true
			}
			curSession.lastModel = model
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if needSessions {
		flushSession()
	}

	var suggestions []UsageSuggestion
	if suggestionAccum != nil {
		suggestions = suggestionAccum.build()
	}

	// Determine effective window length in days for 30d run-rate normalization.
	windowDays := float64(0)
	if !start.IsZero() && !end.IsZero() && end.After(start) {
		windowDays = end.Sub(start).Hours() / 24
	} else if !minObserved.IsZero() && !maxObserved.IsZero() && maxObserved.After(minObserved) {
		windowDays = math.Max(1, maxObserved.Sub(minObserved).Hours()/24)
	} else if totalWindowTokens > 0 {
		windowDays = 1
	}

	var survival CacheSurvivalReport
	var contextGrowth []ContextDepthBucket
	if opts.IncludeEfficiency {
		// Build CacheSurvivalReport
		survival = CacheSurvivalReport{
			Buckets:            append([]string(nil), cacheGapBucketLabels...),
			TotalColdMisses:    totalColdMisses,
			ShortGapColdMisses: shortGapColdMisses,
			ColdMissTokens:     coldMissTokens,
			ColdMissPenaltyUSD: coldMissPenaltyUSD,
			HasPenalty:         hasPenalty,
		}
		hasAnySurvival := false
		overallPts := make([]CacheGapPoint, len(cacheGapBucketLabels))
		for i, label := range cacheGapBucketLabels {
			g := overallGaps[i]
			pt := CacheGapPoint{
				Bucket:         label,
				Turns:          g.turns,
				ColdMisses:     g.coldMisses,
				ColdMissTokens: g.coldMissTokens,
				PenaltyUSD:     g.penaltyUSD,
			}
			if g.prompt > 0 {
				pt.HitRate = float64(g.cached) / float64(g.prompt)
				pt.HasData = true
				hasAnySurvival = true
			}
			overallPts[i] = pt
		}
		if hasAnySurvival {
			survival.Overall = overallPts
		}

		type provSeriesCandidate struct {
			pg            *providerGapAccum
			defaultHidden bool
		}
		provSeriesList := make([]provSeriesCandidate, 0, len(providerGaps))
		for _, pg := range providerGaps {
			if pg.turns >= 5 && pg.prompt > 0 {
				bucketsWithData := 0
				for i := range pg.buckets {
					if pg.buckets[i].prompt > 0 {
						bucketsWithData++
					}
				}
				defaultHidden := pg.provider == "zai" || bucketsWithData <= 2
				provSeriesList = append(provSeriesList, provSeriesCandidate{
					pg:            pg,
					defaultHidden: defaultHidden,
				})
			}
		}
		sort.Slice(provSeriesList, func(i, j int) bool {
			if provSeriesList[i].defaultHidden != provSeriesList[j].defaultHidden {
				return !provSeriesList[i].defaultHidden
			}
			if provSeriesList[i].pg.turns != provSeriesList[j].pg.turns {
				return provSeriesList[i].pg.turns > provSeriesList[j].pg.turns
			}
			return provSeriesList[i].pg.provider < provSeriesList[j].pg.provider
		})
		if len(provSeriesList) > 8 {
			provSeriesList = provSeriesList[:8]
		}
		for _, cand := range provSeriesList {
			pg := cand.pg
			pts := make([]CacheGapPoint, len(cacheGapBucketLabels))
			for i, label := range cacheGapBucketLabels {
				b := pg.buckets[i]
				pt := CacheGapPoint{
					Bucket:         label,
					Turns:          b.turns,
					ColdMisses:     b.coldMisses,
					ColdMissTokens: b.coldMissTokens,
					PenaltyUSD:     b.penaltyUSD,
				}
				if b.prompt > 0 {
					pt.HitRate = float64(b.cached) / float64(b.prompt)
					pt.HasData = true
				}
				pts[i] = pt
			}
			overallRate := float64(0)
			if pg.prompt > 0 {
				overallRate = float64(pg.cached) / float64(pg.prompt)
			}
			survival.ByProvider = append(survival.ByProvider, CacheSurvivalSeries{
				Provider:           pg.provider,
				Turns:              pg.turns,
				OverallHitRate:     overallRate,
				ColdMisses:         pg.coldMisses,
				ColdMissPenaltyUSD: pg.penaltyUSD,
				DefaultHidden:      cand.defaultHidden,
				Points:             pts,
			})
		}

		// Build ContextGrowth
		for i, label := range contextDepthLabels {
			b := depthBuckets[i]
			if b.turns == 0 {
				continue
			}
			row := ContextDepthBucket{
				Label:  label,
				Turns:  b.turns,
				Tokens: b.tokens,
			}
			if totalWindowTokens > 0 {
				row.TokenShare = float64(b.tokens) / float64(totalWindowTokens)
			}
			if b.promptEvents > 0 {
				row.AvgPromptTokens = b.promptSum / b.promptEvents
			}
			if b.outputEvents > 0 {
				row.AvgOutputTokens = b.outputSum / b.outputEvents
			}
			if b.reasonEvents > 0 {
				row.AvgReasoningTokens = b.reasonSum / b.reasonEvents
				row.HasReasoning = true
			}
			if b.cachePromptSum > 0 {
				row.CacheHitRate = float64(b.cachedSum) / float64(b.cachePromptSum)
				row.HasCacheRate = true
			}
			contextGrowth = append(contextGrowth, row)
		}
	} // end if opts.IncludeEfficiency

	// Build AccountEconomics & HarnessEconomics
	var acctList []AccountEconomicRow
	var harnessList []HarnessEconomicRow
	if opts.IncludeValue {
		runRateScale := 0.0
		if windowDays > 0 {
			runRateScale = 30.0 / windowDays
			if query.Period == "30d" && math.Abs(windowDays-30) < 1.5 {
				runRateScale = 1.0
			}
		}
		acctList = make([]AccountEconomicRow, 0, len(acctEcons))
		for _, ae := range acctEcons {
			suggestedUSD := suggestedMonthlyPlanUSD(ae.provider)
			var det DetectedAccountSummary
			hasDet := false
			if cand, ok := detectedByProvKey[ae.provider+"\x1f"+strings.ToLower(ae.accountKey)]; ok {
				det = cand
				hasDet = true
			} else if ae.rawAccountKey == "" && len(detectedByProv[ae.provider]) == 1 {
				det = detectedByProv[ae.provider][0]
				hasDet = true
			}
			if hasDet && det.SuggestedUSD > 0 {
				suggestedUSD = det.SuggestedUSD
			}
			covered := ae.coveredEvents > 0
			if !covered && len(subs) > 0 {
				acctHint := ae.rawAccountKey
				if acctHint == "" && hasDet {
					acctHint = det.AccountKey
				}
				if matchSubscriptionWithAliases(subs, todayDate, ae.provider, "", "", acctHint, acctAliases) >= 0 {
					covered = true
				}
			}
			row := AccountEconomicRow{
				AccountKey:            ae.accountKey,
				Label:                 ae.label,
				Provider:              ae.provider,
				Harnesses:             sortedStringSet(ae.harnesses),
				Machines:              sortedStringSet(ae.machines),
				Tokens:                ae.tokens,
				Events:                ae.events,
				Sessions:              ae.sessions,
				PricedTokens:          ae.pricedTokens,
				UnpricedTokens:        ae.unpricedTokens,
				APICostUSD:            ae.costUSD,
				HasCost:               ae.hasCost,
				CacheSavingsUSD:       ae.cacheSavings,
				HasCacheSavings:       ae.hasSavings,
				SuggestedPlanUSD:      suggestedUSD,
				DefaultExcluded:       ae.provider == "zai",
				CoveredBySubscription: covered,
			}
			if hasDet {
				row.DetectedPlanName = det.PlanName
				row.DetectedBillingMode = det.BillingMode
				row.DetectedActiveStart = det.ActiveStart
				row.DetectedActiveUntil = det.ActiveUntil
				row.DetectedSuggestedUSD = det.SuggestedUSD
			}
			if ae.hasCost && runRateScale > 0 {
				row.MonthlyRunRateUSD = ae.costUSD * runRateScale
				row.HasMonthlyRunRate = true
			}
			acctList = append(acctList, row)
		}
		sort.Slice(acctList, func(i, j int) bool {
			if acctList[i].APICostUSD != acctList[j].APICostUSD {
				return acctList[i].APICostUSD > acctList[j].APICostUSD
			}
			if acctList[i].Tokens != acctList[j].Tokens {
				return acctList[i].Tokens > acctList[j].Tokens
			}
			return acctList[i].AccountKey < acctList[j].AccountKey
		})
		if len(acctList) > 12 {
			acctList = acctList[:12]
		}

		// Build HarnessEconomics
		harnessList = make([]HarnessEconomicRow, 0, len(harnessEcons))
		for _, he := range harnessEcons {
			row := HarnessEconomicRow{
				Key:              he.key,
				Provider:         he.provider,
				Tool:             he.tool,
				Tokens:           he.tokens,
				Events:           he.events,
				Sessions:         he.sessions,
				PricedTokens:     he.pricedTokens,
				UnpricedTokens:   he.unpricedTokens,
				APICostUSD:       he.costUSD,
				HasCost:          he.hasCost,
				CacheSavingsUSD:  he.cacheSavings,
				HasCacheSavings:  he.hasSavings,
				SuggestedPlanUSD: suggestedMonthlyPlanUSD(he.provider),
				DefaultExcluded:  he.provider == "zai",
			}
			if he.hasCost && runRateScale > 0 {
				row.MonthlyRunRateUSD = he.costUSD * runRateScale
				row.HasMonthlyRunRate = true
			}
			harnessList = append(harnessList, row)
		}
		sort.Slice(harnessList, func(i, j int) bool {
			if harnessList[i].APICostUSD != harnessList[j].APICostUSD {
				return harnessList[i].APICostUSD > harnessList[j].APICostUSD
			}
			if harnessList[i].Tokens != harnessList[j].Tokens {
				return harnessList[i].Tokens > harnessList[j].Tokens
			}
			return harnessList[i].Key < harnessList[j].Key
		})
		if len(harnessList) > 16 {
			harnessList = harnessList[:16]
		}
	} // end if opts.IncludeValue

	// Build ProviderEconomics
	var provList []ProviderEconomicRow
	if fullForensics {
		provList = make([]ProviderEconomicRow, 0, len(provEcons))
		for _, pe := range provEcons {
			row := ProviderEconomicRow{
				Provider:         pe.provider,
				Tokens:           pe.tokens,
				Events:           pe.events,
				Sessions:         pe.sessions,
				PricedTokens:     pe.pricedTokens,
				UnpricedTokens:   pe.unpricedTokens,
				APICostUSD:       pe.costUSD,
				HasCost:          pe.hasCost,
				CacheSavingsUSD:  pe.cacheSavings,
				HasCacheSavings:  pe.hasSavings,
				SuggestedPlanUSD: suggestedMonthlyPlanUSD(pe.provider),
			}
			if pe.hasCost && windowDays > 0 {
				scale := 30.0 / windowDays
				if query.Period == "30d" && math.Abs(windowDays-30) < 1.5 {
					scale = 1.0
				}
				row.MonthlyRunRateUSD = pe.costUSD * scale
				row.HasMonthlyRunRate = true
			}
			if pe.cachePromptSum > 0 {
				row.CacheHitRate = float64(pe.cachedSum) / float64(pe.cachePromptSum)
				row.HasCacheRate = true
			}
			if pe.hasReasoning && pe.reasonOutSum > 0 {
				row.ReasoningShare = float64(pe.reasonSum) / float64(pe.reasonOutSum)
				row.HasReasoning = true
			}
			provList = append(provList, row)
		}
		sort.Slice(provList, func(i, j int) bool {
			if provList[i].APICostUSD != provList[j].APICostUSD {
				return provList[i].APICostUSD > provList[j].APICostUSD
			}
			if provList[i].Tokens != provList[j].Tokens {
				return provList[i].Tokens > provList[j].Tokens
			}
			return provList[i].Provider < provList[j].Provider
		})
		if len(provList) > 8 {
			provList = provList[:8]
		}
	} // end if fullForensics

	// Build ModelEconomics
	var modelList []ModelEconomicRow
	if opts.IncludeEfficiency {
		modelList = make([]ModelEconomicRow, 0, len(modelEcons))
		for _, me := range modelEcons {
			row := ModelEconomicRow{
				Model:           me.model,
				Provider:        me.provider,
				Tokens:          me.tokens,
				Events:          me.events,
				Sessions:        me.sessions,
				APICostUSD:      me.costUSD,
				HasCost:         me.hasCost,
				CacheSavingsUSD: me.cacheSavings,
				HasCacheSavings: me.hasSavings,
			}
			if me.sessions > 0 {
				row.AvgTurnsPerSession = float64(me.events) / float64(me.sessions)
			}
			if me.hasCost && me.pricedTokens > 0 {
				row.EffectiveCostPerMillion = me.costUSD * 1_000_000 / float64(me.pricedTokens)
				row.HasEffectiveCost = true
			}
			if me.cachePromptSum > 0 {
				row.CacheHitRate = float64(me.cachedSum) / float64(me.cachePromptSum)
				row.HasCacheRate = true
			}
			if me.hasReasoning && me.reasonOutSum > 0 {
				row.ReasoningShare = float64(me.reasonSum) / float64(me.reasonOutSum)
				row.HasReasoning = true
			}
			if me.ioEvents > 0 && me.inputSum > 0 {
				row.OutputInputRatio = float64(me.outputSum) / float64(me.inputSum)
				row.HasOutputInputRatio = true
			}
			modelList = append(modelList, row)
		}
		sort.Slice(modelList, func(i, j int) bool {
			if modelList[i].Tokens != modelList[j].Tokens {
				return modelList[i].Tokens > modelList[j].Tokens
			}
			return modelList[i].Model < modelList[j].Model
		})
		if len(modelList) > 10 {
			modelList = modelList[:10]
		}
	} // end if opts.IncludeEfficiency

	// Build SessionArchetypes
	var archetypeRows []SessionArchetypeRow
	var switches ModelSwitchSummary
	if opts.IncludeArchetypes {
		if totalSessions > 0 {
			var archTokens int64
			for _, a := range archetypes {
				archTokens += a.tokens
			}
			for i, label := range archetypeLabels {
				a := archetypes[i]
				row := SessionArchetypeRow{
					Label:    label,
					Sessions: a.sessions,
					Tokens:   a.tokens,
					CostUSD:  a.costUSD,
					HasCost:  a.hasCost,
				}
				row.SessionShare = float64(a.sessions) / float64(totalSessions)
				if archTokens > 0 {
					row.TokenShare = float64(a.tokens) / float64(archTokens)
				}
				if a.sessions > 0 {
					row.AvgTokens = a.tokens / a.sessions
				}
				if a.cachePromptSum > 0 {
					row.CacheHitRate = float64(a.cachedSum) / float64(a.cachePromptSum)
					row.HasCacheRate = true
				}
				archetypeRows = append(archetypeRows, row)
			}
		}

		switches = ModelSwitchSummary{
			TotalSwitches:        totalSwitches,
			SessionsWithSwitches: sessionsWithSwitch,
			TotalSessions:        totalSessions,
		}
		if switchPrompt > 0 {
			switches.SwitchTurnHitRate = float64(switchCached) / float64(switchPrompt)
			switches.HasSwitchHitRate = true
		}
		if steadyPrompt > 0 {
			switches.SteadyTurnHitRate = float64(steadyCached) / float64(steadyPrompt)
			switches.HasSteadyHitRate = true
		}
	} // end if opts.IncludeArchetypes

	// Build date-bounded SubscriptionROI rows
	var subROIRows []SubscriptionROI
	if opts.IncludeValue && len(subAccums) > 0 {
		winStartDate := ""
		winEndDate := ""
		if !start.IsZero() && !end.IsZero() && end.After(start) {
			winStartDate = start.In(loc).Format("2006-01-02")
			winEndDate = end.Add(-time.Nanosecond).In(loc).Format("2006-01-02")
		} else if !minObserved.IsZero() && !maxObserved.IsZero() {
			winStartDate = minObserved.In(loc).Format("2006-01-02")
			winEndDate = maxObserved.In(loc).Format("2006-01-02")
		}
		for _, sa := range subAccums {
			overlapDays := subscriptionOverlapDays(sa.sub, winStartDate, winEndDate, todayDate)
			if overlapDays <= 0 && sa.matchedEvents == 0 {
				continue
			}
			isPaidPlan := sa.sub.BillingMode == BillingModeSubscription || (sa.sub.BillingMode == BillingModeTrial && sa.sub.MonthlyUSD > 0)
			prorated := 0.0
			if isPaidPlan && sa.sub.MonthlyUSD > 0 && overlapDays > 0 {
				if query.Period == "30d" && math.Abs(overlapDays-30.0) <= 1.5 {
					prorated = sa.sub.MonthlyUSD
				} else {
					prorated = sa.sub.MonthlyUSD * (overlapDays / 30.0)
				}
			}
			harnesses := sortedStringSet(sa.harnesses)
			if len(harnesses) == 0 && sa.sub.Tool != "" {
				harnesses = []string{sa.sub.Tool}
			}
			subProv := normalizeForensicProvider(sa.sub.Provider)
			if subProv == "" {
				subProv = sa.sub.Provider
			}
			daysRemaining, hasExpiry := subscriptionDaysRemaining(sa.sub.EndDate, todayDate)
			acctDisplay := sa.sub.AccountLabel
			if acctDisplay != "" {
				acctDisplay = resolveAccountDisplayLabel(subProv, sa.sub.AccountLabel, acctAliases)
			}
			row := SubscriptionROI{
				SubscriptionID:      sa.sub.ID,
				Label:               sa.sub.Label,
				Provider:            subProv,
				Tool:                sa.sub.Tool,
				MachineID:           sa.sub.MachineID,
				AccountLabel:        sa.sub.AccountLabel,
				AccountDisplayLabel: acctDisplay,
				Harnesses:           harnesses,
				BillingMode:         sa.sub.BillingMode,
				MonthlyUSD:          sa.sub.MonthlyUSD,
				WeeklyBudgetUSD:     sa.sub.WeeklyBudgetUSD,
				WeeklyBudgetTokens:  sa.sub.WeeklyBudgetTokens,
				BillingDay:          sa.sub.BillingDay,
				StartDate:           sa.sub.StartDate,
				EndDate:             sa.sub.EndDate,
				ActiveNow:           sa.activeNow,
				HasExpiry:           hasExpiry,
				DaysRemaining:       daysRemaining,
				OverlapDays:         overlapDays,
				ProratedPlanUSD:     prorated,
				MatchedTokens:       sa.matchedTokens,
				MatchedEvents:       sa.matchedEvents,
				PricedTokens:        sa.pricedTokens,
				UnpricedTokens:      sa.unpricedTokens,
				APICostUSD:          sa.costUSD,
				HasCost:             sa.hasCost,
				CacheSavingsUSD:     sa.cacheSavings,
				HasCacheSavings:     sa.hasSavings,
				CycleStartDate:      sa.cycleStart,
				CycleEndDate:        sa.cycleEnd,
				CycleAPICostUSD:     sa.cycleCostUSD,
				CycleTokens:         sa.cycleTokens,
				HasCycleData:        sa.cycleStart != "" && (sa.cycleTokens > 0 || sa.cycleCostUSD > 0),
			}
			if isPaidPlan && prorated > 0 && sa.hasCost {
				row.ValueMultiplier = sa.costUSD / prorated
				row.HasMultiplier = true
				row.NetSavingsUSD = sa.costUSD - prorated
			} else if sa.sub.BillingMode == BillingModeAPI && sa.hasCost {
				row.ValueMultiplier = 1.0
				row.HasMultiplier = true
			}
			subROIRows = append(subROIRows, row)
		}
		sort.Slice(subROIRows, func(i, j int) bool {
			if subROIRows[i].ActiveNow != subROIRows[j].ActiveNow {
				return subROIRows[i].ActiveNow
			}
			if subROIRows[i].APICostUSD != subROIRows[j].APICostUSD {
				return subROIRows[i].APICostUSD > subROIRows[j].APICostUSD
			}
			return subROIRows[i].Label < subROIRows[j].Label
		})
	}

	var rateLimits *RateLimitForensics
	if needUsageByProv {
		rateLimits = s.computeRateLimitForensics(ctx, query, start, end, loc, usageByProv)
	}
	var subUtil []SubscriptionUtilization
	if opts.IncludeValue {
		subUtil = s.computeSubscriptionUtilization(ctx, query, start, end, nowLocal, loc, utilEvents, subs, detectedList, acctAliases, rateLimits)
	}

	// Ensure unused import guard stays clean if catalog evolves.
	var _ = catalog.SchemaVersion

	return &InsightsForensics{
		WindowDays:              windowDays,
		CacheSurvival:           survival,
		ContextGrowth:           contextGrowth,
		Subscriptions:           subROIRows,
		UnattributedAPICostUSD:  unattributedAPICost,
		AccountEconomics:        acctList,
		HarnessEconomics:        harnessList,
		ProviderEconomics:       provList,
		ModelEconomics:          modelList,
		SessionArchetypes:       archetypeRows,
		ModelSwitches:           switches,
		RateLimits:              rateLimits,
		SubscriptionUtilization: subUtil,
		Suggestions:             suggestions,
	}, nil
}
