package api

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/tokemon/tokemon/internal/catalog"
	"github.com/tokemon/tokemon/internal/database"
	"github.com/tokemon/tokemon/internal/usage"
)

type tokedexWhatIfRow struct {
	ID                 string
	DisplayName        string
	Provider           string
	Tier               string
	Archived           bool
	Priced             bool
	InputRate          *float64
	CacheReadRate      *float64
	OutputRate         *float64
	InputEff           float64
	CacheReadEff       float64
	CacheWriteEff      float64
	OutputEff          float64
	InputRateAttr      string
	CacheReadRateAttr  string
	CacheWriteRateAttr string
	OutputRateAttr     string
	Cost               float64
	CostLabel          string
	Note               string
	DetailURL          string
}

type catalogTier struct {
	Name   string
	Models []database.CatalogEntry
}

// catalogTierInfo is one legend row: a tier letter and what it means.
type catalogTierInfo struct {
	Name        string
	Description string
}

// catalogTierDescriptions explains the bundled tier letters. Tiers are an
// editorial grouping in catalog/models.yaml, not a measurement of quality,
// and the legend copy says so explicitly so the page cannot imply otherwise.
var catalogTierDescriptions = map[string]string{
	"S+":       "Frontier flagship models with peak long-horizon coding reliability.",
	"S":        "Frontier capability — the strongest fit for hard, long-running work.",
	"A":        "Strong general-purpose models for most coding and analysis work.",
	"B":        "Balanced everyday models; cheaper defaults for routine tasks.",
	"C":        "Lightweight models for high-volume or simple jobs.",
	"D":        "Minimal models; lowest cost, narrow use.",
	"Unranked": "Not yet tiered; the catalog has no editorial ranking for this family.",
}

// catalogTierLegend builds one row per tier that actually has models, in the
// catalog's tier order. A legend for an empty tier would be noise.
func catalogTierLegend(tiers []catalogTier) []catalogTierInfo {
	legend := make([]catalogTierInfo, 0, len(tiers))
	for _, tier := range tiers {
		description, ok := catalogTierDescriptions[tier.Name]
		if !ok {
			description = "Editorial tier from the bundled catalog."
		}
		legend = append(legend, catalogTierInfo{Name: tier.Name, Description: description})
	}
	return legend
}

// catalogProviders lists the distinct providers present in the rendered
// tiers, sorted so the client-side provider filter keeps a stable order.
func catalogProviders(tiers []catalogTier) []string {
	return catalogAllProviders(tiers, nil)
}

func catalogAllProviders(tiers []catalogTier, archived []database.CatalogEntry) []string {
	seen := make(map[string]bool)
	providers := make([]string, 0, len(tiers))
	for _, tier := range tiers {
		for _, model := range tier.Models {
			if model.Provider == "" || seen[model.Provider] {
				continue
			}
			seen[model.Provider] = true
			providers = append(providers, model.Provider)
		}
	}
	for _, model := range archived {
		if model.Provider == "" || seen[model.Provider] {
			continue
		}
		seen[model.Provider] = true
		providers = append(providers, model.Provider)
	}
	sort.Strings(providers)
	return providers
}

type catalogPageData struct {
	PageChrome
	Tiers                  []catalogTier
	ArchivedModels         []database.CatalogEntry
	ActiveCount            int
	ArchivedCount          int
	TierLegend             []catalogTierInfo
	Providers              []string
	ModelCount             int
	Uncataloged            []database.UncatalogedModel
	ObservedTokens         int64
	PricedTokens           int64
	CatalogedUnknownTokens int64
	UncatalogedModels      int
	Recent30d              database.ComponentUsageTotals
	WhatIfRows             []tokedexWhatIfRow
	WhatIfByID             map[string]tokedexWhatIfRow
	WhatIfHasUsage         bool
}

func formatCompactPriceNumber(v float64) string {
	return "$" + strconv.FormatFloat(v, 'f', -1, 64)
}

func (catalogPageData) CompactRate(p catalog.Pricing) string {
	if !pricingHasKnownRates(p) {
		return "Unknown"
	}
	return formatCompactPriceNumber(*p.InputPricePerMillion) + "/" + formatCompactPriceNumber(*p.OutputPricePerMillion)
}

func (catalogPageData) RateShort(v *float64) string {
	if v == nil {
		return "Unknown"
	}
	return formatCompactPriceNumber(*v) + "/M"
}

func formatContextWindowLabel(tokens int) string {
	if tokens <= 0 {
		return ""
	}
	if tokens >= 1_000_000 {
		if tokens <= 1_048_576 {
			return "1M"
		}
		millions := float64(tokens) / 1_000_000.0
		return strings.TrimRight(strings.TrimRight(fmt.Sprintf("%.2f", millions), "0"), ".") + "M"
	}
	if tokens >= 1_000 {
		return fmt.Sprintf("%dK", (tokens+500)/1000)
	}
	return strconv.Itoa(tokens)
}

func (catalogPageData) ContextLabel(tokens int) string {
	return formatContextWindowLabel(tokens)
}

func (catalogPageData) TierSlug(name string) string {
	switch name {
	case "S+":
		return "s-plus"
	case "S":
		return "s"
	case "A":
		return "a"
	case "B":
		return "b"
	case "C":
		return "c"
	case "D":
		return "d"
	default:
		return "unranked"
	}
}

func (catalogPageData) AnalyticsModelURL(id string) string {
	if !isDrillableBucket(id) {
		return ""
	}
	return "/analytics?period=all&dimension=projects&model=" + url.QueryEscape(id)
}

func (catalogPageData) ProviderMonogram(provider string) string {
	p := strings.TrimSpace(provider)
	if p == "" {
		return "??"
	}
	runes := []rune(p)
	if len(runes) > 2 {
		runes = runes[:2]
	}
	return strings.ToUpper(string(runes))
}

type tokedexDetailPageData struct {
	PageChrome
	Detail          database.TokedexModelDetail
	ModelAliases    map[string]string
	MachineAliases  map[string]string
	AnalyticsURL    string
	SessionsURL     string
	WeeklyMaxTokens int64
}

func (tokedexDetailPageData) ContextLabel(tokens int) string {
	return formatContextWindowLabel(tokens)
}

func pricingHasKnownRates(pricing catalog.Pricing) bool {
	return pricing.Mode == "standard" && pricing.InputPricePerMillion != nil && pricing.OutputPricePerMillion != nil
}

func catalogWhatIfEstimate(pricing catalog.Pricing, recent30d database.ComponentUsageTotals) (priced bool, inEff, crEff, cwEff, outEff, cost float64, note string) {
	if !pricingHasKnownRates(pricing) {
		return false, 0, 0, 0, 0, 0, ""
	}
	inEff = *pricing.InputPricePerMillion
	outEff = *pricing.OutputPricePerMillion
	crEff = inEff
	cwEff = inEff
	cacheFallback := false
	if pricing.CacheReadPricePerMillion != nil {
		crEff = *pricing.CacheReadPricePerMillion
	} else if recent30d.CacheReadTokens > 0 {
		cacheFallback = true
	}
	if pricing.CacheWritePricePerMillion != nil {
		cwEff = *pricing.CacheWritePricePerMillion
	} else if recent30d.CacheWriteTokens > 0 {
		cacheFallback = true
	}
	if cacheFallback {
		note = "cache @ input rate"
	}
	if recent30d.ComponentEvents > 0 {
		cost = (float64(recent30d.InputTokens)*inEff +
			float64(recent30d.CacheReadTokens)*crEff +
			float64(recent30d.CacheWriteTokens)*cwEff +
			float64(recent30d.OutputTokens)*outEff) / 1_000_000.0
	}
	return true, inEff, crEff, cwEff, outEff, cost, note
}

func (s *Server) catalogPage(w http.ResponseWriter, r *http.Request) {
	if !s.config.EnableTokedex {
		// The catalog UI is opt-in (TOKEMON_ENABLE_TOKEDEX, see
		// docs/tokedex-roadmap.md): hide the route instead of rendering a
		// page the release does not consider finished. The check runs after
		// dashboard auth, so unauthenticated requests still see 401 and the
		// read API (/api/v1/catalog) is unaffected.
		http.NotFound(w, r)
		return
	}
	snapshot, err := s.cachedCatalog(r.Context())
	if err != nil {
		if clientGone(err) {
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	byTier := make(map[string][]database.CatalogEntry)
	archivedModels := make([]database.CatalogEntry, 0)
	whatIfRows := make([]tokedexWhatIfRow, 0, len(snapshot.Models))
	whatIfByID := make(map[string]tokedexWhatIfRow, len(snapshot.Models))
	hasUsage := snapshot.Recent30d.ComponentEvents > 0
	activeCount := 0
	for _, model := range snapshot.Models {
		priced, inEff, crEff, cwEff, outEff, cost, note := catalogWhatIfEstimate(model.Pricing, snapshot.Recent30d)
		row := tokedexWhatIfRow{
			ID:            model.ID,
			DisplayName:   model.DisplayName,
			Provider:      model.Provider,
			Tier:          model.Tier,
			Archived:      model.Archived,
			Priced:        priced,
			InputRate:     model.Pricing.InputPricePerMillion,
			CacheReadRate: model.Pricing.CacheReadPricePerMillion,
			OutputRate:    model.Pricing.OutputPricePerMillion,
			InputEff:      inEff,
			CacheReadEff:  crEff,
			CacheWriteEff: cwEff,
			OutputEff:     outEff,
			Cost:          cost,
			Note:          note,
			DetailURL:     tokedexDetailURL(model.ID),
		}
		if priced {
			row.InputRateAttr = strconv.FormatFloat(inEff, 'f', -1, 64)
			row.CacheReadRateAttr = strconv.FormatFloat(crEff, 'f', -1, 64)
			row.CacheWriteRateAttr = strconv.FormatFloat(cwEff, 'f', -1, 64)
			row.OutputRateAttr = strconv.FormatFloat(outEff, 'f', -1, 64)
			if hasUsage {
				row.CostLabel = formatSubDollarCost(cost)
			} else {
				row.CostLabel = "—"
			}
		} else {
			row.CostLabel = "Unknown"
		}
		whatIfByID[model.ID] = row
		if model.Archived {
			archivedModels = append(archivedModels, model)
		} else {
			activeCount++
			byTier[model.Tier] = append(byTier[model.Tier], model)
			whatIfRows = append(whatIfRows, row)
		}
	}
	sort.SliceStable(archivedModels, func(i, j int) bool {
		if archivedModels[i].UsageTokens != archivedModels[j].UsageTokens {
			return archivedModels[i].UsageTokens > archivedModels[j].UsageTokens
		}
		if archivedModels[i].DisplayName != archivedModels[j].DisplayName {
			return archivedModels[i].DisplayName < archivedModels[j].DisplayName
		}
		return archivedModels[i].ID < archivedModels[j].ID
	})
	sort.SliceStable(whatIfRows, func(i, j int) bool {
		if whatIfRows[i].Priced != whatIfRows[j].Priced {
			return whatIfRows[i].Priced
		}
		if whatIfRows[i].Priced && whatIfRows[i].Cost != whatIfRows[j].Cost {
			return whatIfRows[i].Cost < whatIfRows[j].Cost
		}
		return whatIfRows[i].DisplayName < whatIfRows[j].DisplayName
	})
	page := catalogPageData{
		PageChrome:             s.pageChrome("Tokemon · Tokedex", "tokedex", false),
		Tiers:                  make([]catalogTier, 0, len(snapshot.Tiers)),
		ArchivedModels:         archivedModels,
		ActiveCount:            activeCount,
		ArchivedCount:          len(archivedModels),
		Uncataloged:            snapshot.Uncataloged,
		ObservedTokens:         snapshot.ObservedTokens,
		PricedTokens:           snapshot.PricedTokens,
		CatalogedUnknownTokens: snapshot.CatalogedUnknownTokens,
		UncatalogedModels:      snapshot.UncatalogedModels,
		Recent30d:              snapshot.Recent30d,
		WhatIfRows:             whatIfRows,
		WhatIfByID:             whatIfByID,
		WhatIfHasUsage:         hasUsage,
	}
	for _, tier := range snapshot.Tiers {
		models := byTier[tier]
		if len(models) == 0 {
			continue
		}
		sort.SliceStable(models, func(i, j int) bool {
			a, b := models[i], models[j]
			if (a.Rank > 0) != (b.Rank > 0) {
				return a.Rank > 0
			}
			if a.Rank > 0 && a.Rank != b.Rank {
				return a.Rank < b.Rank
			}
			if a.UsageTokens != b.UsageTokens {
				return a.UsageTokens > b.UsageTokens
			}
			if a.DisplayName != b.DisplayName {
				return a.DisplayName < b.DisplayName
			}
			return a.ID < b.ID
		})
		page.Tiers = append(page.Tiers, catalogTier{Name: tier, Models: models})
	}
	page.TierLegend = catalogTierLegend(page.Tiers)
	page.Providers = catalogAllProviders(page.Tiers, page.ArchivedModels)
	page.ModelCount = len(snapshot.Models) + len(snapshot.Uncataloged)
	if err := s.template.ExecuteTemplate(w, "catalog", page); err != nil {
		return
	}
}

func containsBackslashOrControl(value string) bool {
	for _, r := range value {
		if r == '\\' || unicode.IsControl(r) {
			return true
		}
	}
	return false
}

func (s *Server) tokedexDetailPage(w http.ResponseWriter, r *http.Request) {
	if !s.config.EnableTokedex {
		http.NotFound(w, r)
		return
	}
	modelID := strings.TrimSpace(r.PathValue("model"))
	if modelID == "" || modelID == "." || modelID == ".." || len([]rune(modelID)) > usage.MaxModelLength || containsBackslashOrControl(modelID) {
		http.NotFound(w, r)
		return
	}
	started := time.Now()
	detail, err := s.store.TokedexModelDetail(r.Context(), modelID)
	s.metrics.observeDB(started)
	if err != nil {
		if errors.Is(err, database.ErrModelNotFound) {
			http.NotFound(w, r)
			return
		}
		if clientGone(err) {
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	started = time.Now()
	aliases, err := s.store.DisplayAliases(r.Context())
	s.metrics.observeDB(started)
	if err != nil {
		if clientGone(err) {
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	modelAliases, machineAliases := aliasMaps(aliases)
	var weeklyMax int64
	for _, wk := range detail.WeeklyTrend {
		if wk.Tokens > weeklyMax {
			weeklyMax = wk.Tokens
		}
	}
	var analyticsURL, sessionsURL string
	if isDrillableBucket(detail.ID) {
		analyticsURL = "/analytics?period=all&dimension=projects&model=" + url.QueryEscape(detail.ID)
		sessionsURL = "/sessions?period=all&model=" + url.QueryEscape(detail.ID)
	}
	page := tokedexDetailPageData{
		PageChrome:      s.pageChrome("Tokemon · "+detail.DisplayName, "tokedex", false),
		Detail:          detail,
		ModelAliases:    modelAliases,
		MachineAliases:  machineAliases,
		AnalyticsURL:    analyticsURL,
		SessionsURL:     sessionsURL,
		WeeklyMaxTokens: weeklyMax,
	}
	if err := s.template.ExecuteTemplate(w, "tokedex_detail", page); err != nil {
		return
	}
}
