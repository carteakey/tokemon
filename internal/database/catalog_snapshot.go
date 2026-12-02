package database

import (
	"context"
	"sort"
	"strings"
	"time"

	"github.com/tokemon/tokemon/internal/catalog"
)

// CatalogEntry joins the bundled YAML model metadata with observed usage
// context. The aliases and pricing provenance are safe, non-secret metadata.
type CatalogEntry struct {
	ID            string          `json:"id"`
	Provider      string          `json:"provider"`
	DisplayName   string          `json:"display_name"`
	Aliases       []string        `json:"aliases"`
	Tier          string          `json:"tier"`
	Archived      bool            `json:"archived,omitempty"`
	Rank          int             `json:"rank,omitempty"`
	Verdict       string          `json:"verdict,omitempty"`
	ContextWindow int             `json:"context_window,omitempty"`
	OpenWeights   bool            `json:"open_weights,omitempty"`
	Pricing       catalog.Pricing `json:"pricing"`
	UsageTokens   int64           `json:"usage_tokens"`
	UsageEvents   int64           `json:"usage_events"`
	Context       string          `json:"context"`
}

type CatalogSnapshot struct {
	SchemaVersion  string             `json:"schema_version"`
	Models         []CatalogEntry     `json:"models"`
	Tiers          []string           `json:"tiers"`
	Uncataloged    []UncatalogedModel `json:"uncataloged,omitempty"`
	ObservedTokens int64              `json:"observed_tokens,omitempty"`
	// PricedTokens counts usage on cataloged models whose pricing mode is
	// standard with published rates — the only usage the dashboard can
	// honestly call priced. Cataloged models with mode unknown (rates not
	// published) are counted separately so the coverage line cannot claim
	// 100% priced while rates are missing.
	PricedTokens           int64 `json:"priced_tokens,omitempty"`
	CatalogedUnknownTokens int64 `json:"cataloged_unknown_tokens,omitempty"`
	// UncatalogedModels counts identifiers missing from the catalog that are
	// real models. The documented non-model sentinels stay disclosed in
	// Uncataloged verbatim but are not counted here.
	UncatalogedModels int                  `json:"uncataloged_models,omitempty"`
	Recent30d         ComponentUsageTotals `json:"recent_30d"`
}

// nonModelSentinelIDs are observed identifiers that are not real models, kept
// out of the uncataloged-model count while remaining fully disclosed in the
// Uncataloged section: the Unknown-model vocabulary sentinel, synthetic
// event markers, and adapter default placeholders. The bundled-catalog
// coverage test pins exactly this set as the deliberately-uncataloged
// disclosure.
var nonModelSentinelIDs = map[string]bool{
	"unknown":        true,
	"<synthetic>":    true,
	"gemini-default": true,
}

// UncatalogedModel is a model identifier observed in usage that the bundled
// catalog does not know. Its tokens still count toward totals but contribute
// no cost estimate.
type UncatalogedModel struct {
	ID     string `json:"id"`
	Tokens int64  `json:"tokens"`
	Events int64  `json:"events"`
}

func (s *Store) CatalogSnapshot(ctx context.Context) (CatalogSnapshot, error) {
	return s.catalogSnapshotAt(ctx, time.Now())
}

func (s *Store) catalogSnapshotAt(ctx context.Context, now time.Time) (CatalogSnapshot, error) {
	result := CatalogSnapshot{SchemaVersion: catalog.SchemaVersion, Tiers: []string{"S+", "S", "A", "B", "C", "D", "Unranked"}}
	if s.catalog == nil {
		return result, nil
	}
	recent30d, err := s.componentUsageTotals30dAt(ctx, now)
	if err != nil {
		return CatalogSnapshot{}, err
	}
	result.Recent30d = recent30d
	usageRows, err := s.readHandle().QueryContext(ctx, `SELECT COALESCE(NULLIF(canonical_model, ''), raw_model),
COALESCE(SUM(total_tokens), 0), COUNT(*), COALESCE(SUM(CASE WHEN total_tokens IS NULL THEN 1 ELSE 0 END), 0)
FROM usage_events GROUP BY 1`)
	if err != nil {
		return CatalogSnapshot{}, err
	}
	type usageContext struct{ tokens, events, unknown int64 }
	observed := make(map[string]usageContext)
	for usageRows.Next() {
		var id string
		var context usageContext
		if err := usageRows.Scan(&id, &context.tokens, &context.events, &context.unknown); err != nil {
			usageRows.Close()
			return CatalogSnapshot{}, err
		}
		observed[id] = context
	}
	if err := usageRows.Close(); err != nil {
		return CatalogSnapshot{}, err
	}
	// Usage recorded under a raw alias folds into its catalog model so late
	// catalog additions and alias-form identifiers stay attributed; whatever
	// remains is disclosed as uncataloged instead of disappearing.
	for id, usage := range observed {
		if _, known := s.catalog.Models[id]; known {
			continue
		}
		if resolved, _, ok := s.catalog.Resolve(id); ok {
			if _, known := s.catalog.Models[resolved]; known {
				merged := observed[resolved]
				merged.tokens += usage.tokens
				merged.events += usage.events
				merged.unknown += usage.unknown
				observed[resolved] = merged
				delete(observed, id)
			}
		}
	}
	uncataloged := make([]UncatalogedModel, 0, len(observed))
	uncatalogedModels := 0
	for id, usage := range observed {
		result.ObservedTokens += usage.tokens
		if model, known := s.catalog.Models[id]; known {
			if model.Pricing.Mode == "standard" && model.Pricing.InputPricePerMillion != nil && model.Pricing.OutputPricePerMillion != nil {
				result.PricedTokens += usage.tokens
			} else {
				result.CatalogedUnknownTokens += usage.tokens
			}
			continue
		}
		uncataloged = append(uncataloged, UncatalogedModel{ID: id, Tokens: usage.tokens, Events: usage.events})
		if !nonModelSentinelIDs[id] {
			uncatalogedModels++
		}
	}
	sort.Slice(uncataloged, func(left, right int) bool { return uncataloged[left].Tokens > uncataloged[right].Tokens })
	result.Uncataloged = uncataloged
	result.UncatalogedModels = uncatalogedModels
	ids := make([]string, 0, len(s.catalog.Models))
	for id := range s.catalog.Models {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		model := s.catalog.Models[id]
		usage := observed[id]
		contextLabel := "No usage observed"
		if usage.events > 0 {
			contextLabel = "Observed in usage"
		}
		result.Models = append(result.Models, CatalogEntry{
			ID: id, Provider: model.Provider, DisplayName: model.DisplayName,
			Aliases: append([]string(nil), model.Aliases...), Tier: normalizeTier(model.Tier),
			Archived: model.Archived, Rank: model.Rank, Verdict: model.Verdict,
			ContextWindow: model.ContextWindow, OpenWeights: model.OpenWeights,
			Pricing: model.Pricing, UsageTokens: usage.tokens, UsageEvents: usage.events, Context: contextLabel,
		})
	}
	sort.Slice(result.Models, func(left, right int) bool {
		a, b := result.Models[left], result.Models[right]
		if ta, tb := tierSortOrder(a.Tier), tierSortOrder(b.Tier); ta != tb {
			return ta < tb
		}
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
	return result, nil
}

func tierSortOrder(tier string) int {
	switch tier {
	case "S+":
		return 0
	case "S":
		return 1
	case "A":
		return 2
	case "B":
		return 3
	case "C":
		return 4
	case "D":
		return 5
	default:
		return 6
	}
}

func normalizeTier(value string) string {
	value = strings.TrimSpace(value)
	switch value {
	case "S+", "S", "A", "B", "C", "D":
		return value
	default:
		return "Unranked"
	}
}
