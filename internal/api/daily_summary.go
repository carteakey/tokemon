package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/tokemon/tokemon/internal/database"
	insightai "github.com/tokemon/tokemon/internal/insights"
)

const (
	dailySummaryCacheTTL        = 5 * time.Minute
	dailySummaryCacheMaxEntries = 64
	dailySummaryLLMTimeout      = 5 * time.Second
)

// DailyNarrativeProvider is an optional seam for turning a metadata-only
// DailySummary into a short 2-3 sentence narrative.
type DailyNarrativeProvider interface {
	GenerateDaily(context.Context, database.DailySummary) (string, error)
}

// DailySummaryResponse is the JSON and template contract returned by
// GET /api/v1/summary/daily and rendered by the daily-summary template card.
type DailySummaryResponse struct {
	Digest          database.DailySummary `json:"digest"`
	Bullets         []string              `json:"bullets"`
	Narrative       string                `json:"narrative"`
	NarrativeStatus InsightsRecapStatus   `json:"narrative_status"`
}

type dailySummaryCache struct {
	mu       sync.Mutex
	entries  map[string]dailySummaryCacheEntry
	inflight map[string]chan struct{}
}

type dailySummaryCacheEntry struct {
	narrative string
	expires   time.Time
	lastUse   time.Time
}

func (provider aggregateAIRecapProvider) GenerateDaily(ctx context.Context, summary database.DailySummary) (string, error) {
	if provider.synthesizer == nil {
		return "", insightai.ErrDisabled
	}
	output, err := provider.synthesizer.Synthesize(ctx, AggregateDailyAIInput(summary))
	if err != nil {
		return "", err
	}
	summaryText := strings.TrimSpace(output.Summary)
	title := strings.TrimSpace(output.Title)
	if title == "" {
		return summaryText, nil
	}
	if summaryText == "" {
		return title, nil
	}
	return title + " — " + summaryText, nil
}

// AggregateDailyAIInput converts a DailySummary into a strictly redacted,
// aggregate-only insightai.Input matching the aggregateAIInput privacy boundary.
// Project, machine, model, tool, provider, and session names are never sent.
func AggregateDailyAIInput(summary database.DailySummary) insightai.Input {
	periodLabel := "Daily " + strings.TrimSpace(summary.Date)
	if strings.TrimSpace(summary.Date) == "" {
		periodLabel = "Daily summary"
	}
	tz := strings.TrimSpace(summary.Timezone)
	if tz == "" {
		tz = "UTC"
	}
	qualityLevel := strings.TrimSpace(summary.DataQuality.Confidence)
	if qualityLevel == "" {
		qualityLevel = "unknown"
	}

	evidence := make([]insightai.Evidence, 0, 5)

	// 1. Volume & composition.
	var volumeObs string
	switch {
	case summary.Events == 0:
		volumeObs = fmt.Sprintf("0 tokens across 0 events and 0 sessions on %s.", summary.Date)
	case summary.DataQuality.KnownEvents == 0:
		volumeObs = fmt.Sprintf("%d events and %d sessions recorded; token totals unavailable.", summary.Events, summary.Sessions)
	default:
		volumeObs = fmt.Sprintf(
			"%s tokens across %d events and %d sessions (%s input, %s output, %s cache).",
			compact(summary.Tokens),
			summary.Events,
			summary.Sessions,
			compact(summary.InputTokens),
			compact(summary.OutputTokens),
			compact(summary.CacheTokens),
		)
		if summary.EstimatedCost.PricedTokens > 0 {
			volumeObs += " Estimated API cost " + formatSubDollarCost(summary.EstimatedCost.Amount) + "."
		}
		if summary.UnknownEvents > 0 {
			volumeObs += fmt.Sprintf(" %d events had unavailable token totals.", summary.UnknownEvents)
		}
	}
	evidence = append(evidence, insightai.Evidence{
		ID:          "daily-volume",
		Category:    "volume",
		Observation: volumeObs,
		Basis:       "daily sum of stored usage totals and token components",
	})

	// 2. Day-over-day & 7-day baseline deltas.
	if summary.Deltas.HasPreviousDayData || summary.Deltas.HasPrior7DayData {
		var parts []string
		if summary.Deltas.TokenDeltaPct != nil {
			parts = append(parts, fmt.Sprintf("%+.1f%% vs prior day (%s tokens)", *summary.Deltas.TokenDeltaPct, compact(summary.Deltas.PreviousTokens)))
		} else if summary.Deltas.HasPreviousDayData {
			parts = append(parts, fmt.Sprintf("prior day had %s tokens across %d events", compact(summary.Deltas.PreviousTokens), summary.Deltas.PreviousEvents))
		}
		if summary.Deltas.SevenDayDeltaPct != nil {
			parts = append(parts, fmt.Sprintf("%+.1f%% vs 7-day average (%s tokens/day across %d active days)", *summary.Deltas.SevenDayDeltaPct, compact(int64(math.Round(summary.Deltas.SevenDayAvgTokens))), summary.Deltas.SevenDayActiveDays))
		} else if summary.Deltas.HasPrior7DayData {
			parts = append(parts, fmt.Sprintf("7-day average was %s tokens/day across %d active days", compact(int64(math.Round(summary.Deltas.SevenDayAvgTokens))), summary.Deltas.SevenDayActiveDays))
		}
		if len(parts) > 0 {
			evidence = append(evidence, insightai.Evidence{
				ID:          "daily-deltas",
				Category:    "momentum",
				Observation: "Day comparison " + strings.Join(parts, "; ") + ".",
				Basis:       "comparison against previous local day and trailing 7-day average",
			})
		}
	}

	// 3. Anonymized distribution concentration (no names).
	if summary.Events > 0 {
		var distParts []string
		if len(summary.Projects) > 0 {
			distParts = append(distParts, fmt.Sprintf("top project %.0f%% of %d", summary.Projects[0].Share*100, len(summary.Projects)))
		}
		if len(summary.Harnesses) > 0 {
			distParts = append(distParts, fmt.Sprintf("top harness %.0f%% of %d", summary.Harnesses[0].Share*100, len(summary.Harnesses)))
		}
		if len(summary.Models) > 0 {
			distParts = append(distParts, fmt.Sprintf("top model %.0f%% of %d", summary.Models[0].Share*100, len(summary.Models)))
		}
		if len(summary.Machines) > 0 {
			distParts = append(distParts, fmt.Sprintf("top machine %.0f%% of %d", summary.Machines[0].Share*100, len(summary.Machines)))
		}
		if len(distParts) > 0 {
			evidence = append(evidence, insightai.Evidence{
				ID:          "daily-concentration",
				Category:    "concentration",
				Observation: "Distribution shares " + strings.Join(distParts, ", ") + "; category names withheld.",
				Basis:       "largest category token shares and counts; category labels withheld",
			})
		}
	}

	// 4. Local activity timing.
	if summary.FirstActivity != "" {
		firstHHMM := formatDailyHHMM(summary.FirstActivity)
		lastHHMM := formatDailyHHMM(summary.LastActivity)
		if firstHHMM != "" && lastHHMM != "" {
			obs := "Local activity spanned " + firstHHMM + " to " + lastHHMM + "."
			if firstHHMM == lastHHMM {
				obs = "Local activity occurred at " + firstHHMM + "."
			}
			evidence = append(evidence, insightai.Evidence{
				ID:          "daily-rhythm",
				Category:    "rhythm",
				Observation: obs,
				Basis:       "earliest and latest local activity times",
			})
		}
	}

	// 5. Largest single work unit share (no identifiers).
	if summary.LargestSession != nil {
		evidence = append(evidence, insightai.Evidence{
			ID:          "daily-workload",
			Category:    "workload",
			Observation: fmt.Sprintf("Largest single work unit used %s tokens (%.0f%% of daily total across %d events).", compact(summary.LargestSession.Tokens), summary.LargestSession.Share*100, summary.LargestSession.Events),
			Basis:       "highest-token unit share of daily total; identifiers withheld",
		})
	}

	return insightai.Input{
		PeriodLabel: periodLabel,
		Timezone:    tz,
		ScopeLabels: []insightai.ScopeLabel{{Label: insightai.ScopeSelectedPeriod, Count: len(evidence)}},
		DataQuality: insightai.DataQuality{Level: qualityLevel, Note: summary.DataQuality.Qualifier},
		Evidence:    evidence,
	}
}

func formatDailyHHMM(rfc3339 string) string {
	parsed, err := time.Parse(time.RFC3339, rfc3339)
	if err != nil {
		return ""
	}
	return parsed.Format("15:04")
}

func (s *Server) buildDailyBullets(ctx context.Context, summary database.DailySummary) []string {
	var modelAliases, machineAliases map[string]string
	if aliases, err := s.store.DisplayAliases(ctx); err == nil {
		modelAliases, machineAliases = aliasMaps(aliases)
	}
	return database.BuildDailyBullets(summary, database.DailyBulletOptions{
		FormatHarness: harnessName,
		FormatModel:   func(raw string) string { return modelDisplayName(modelAliases, raw) },
		FormatMachine: func(raw string) string { return machineDisplayName(machineAliases, raw) },
		FormatTokens:  compact,
		FormatMoney:   formatSubDollarCost,
	})
}

func dailyDigestHash(summary database.DailySummary) string {
	encoded, err := json.Marshal(summary)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

func (s *Server) dailyNarrativeProviderKey(ctx context.Context, provider InsightsRecapProvider) string {
	if provider == nil {
		return "disabled"
	}
	if ap, ok := provider.(aggregateAIRecapProvider); ok {
		if s.customRecapInjected && !s.uiAIOverrideActive(ctx) {
			return fmt.Sprintf("injected:%T", ap.synthesizer)
		}
		cfg, _ := s.effectiveInsightsAIConfig(ctx)
		sum := sha256.Sum256([]byte(cfg.BaseURL + "\x1f" + cfg.Model + "\x1f" + cfg.APIMode + "\x1f" + cfg.APIKey))
		return "ai:" + hex.EncodeToString(sum[:8])
	}
	return fmt.Sprintf("custom:%T", provider)
}

func (s *Server) dailySummaryNarrative(ctx context.Context, summary database.DailySummary, allowSync bool) (string, InsightsRecapStatus) {
	provider := s.currentRecapProvider()
	if provider == nil {
		return "", InsightsRecapDisabled
	}
	dailyProvider, ok := provider.(DailyNarrativeProvider)
	if !ok {
		return "", InsightsRecapDisabled
	}

	digestHash := dailyDigestHash(summary)
	cacheKey := summary.Date + "\x1f" + digestHash + "\x1f" + s.dailyNarrativeProviderKey(ctx, provider)

	for {
		now := time.Now()
		s.dailySummary.mu.Lock()
		if entry, exists := s.dailySummary.entries[cacheKey]; exists {
			if now.Before(entry.expires) {
				entry.lastUse = now
				s.dailySummary.entries[cacheKey] = entry
				s.dailySummary.mu.Unlock()
				return entry.narrative, InsightsRecapGenerated
			}
			delete(s.dailySummary.entries, cacheKey)
		}

		ready := s.dailySummary.inflight[cacheKey]
		if !allowSync {
			if ready == nil && s.tryStartBackground() {
				ready = make(chan struct{})
				if s.dailySummary.inflight == nil {
					s.dailySummary.inflight = make(map[string]chan struct{})
				}
				s.dailySummary.inflight[cacheKey] = ready
				s.dailySummary.mu.Unlock()
				go func() {
					defer s.bgWG.Done()
					llmCtx, cancel := context.WithTimeout(s.backgroundContext(), dailySummaryLLMTimeout)
					defer cancel()
					text, err := dailyProvider.GenerateDaily(llmCtx, summary)
					s.finishDailyNarrative(cacheKey, ready, text, err)
				}()
				return "", InsightsRecapUnavailable
			}
			s.dailySummary.mu.Unlock()
			return "", InsightsRecapUnavailable
		}

		if ready != nil {
			s.dailySummary.mu.Unlock()
			select {
			case <-ready:
				continue
			case <-ctx.Done():
				return "", InsightsRecapUnavailable
			}
		}

		ready = make(chan struct{})
		if s.dailySummary.inflight == nil {
			s.dailySummary.inflight = make(map[string]chan struct{})
		}
		s.dailySummary.inflight[cacheKey] = ready
		s.dailySummary.mu.Unlock()

		llmCtx, cancel := context.WithTimeout(ctx, dailySummaryLLMTimeout)
		text, err := dailyProvider.GenerateDaily(llmCtx, summary)
		cancel()
		cleaned := s.finishDailyNarrative(cacheKey, ready, text, err)
		if cleaned == "" {
			return "", InsightsRecapUnavailable
		}
		return cleaned, InsightsRecapGenerated
	}
}

func (s *Server) finishDailyNarrative(cacheKey string, ready chan struct{}, text string, err error) string {
	cleaned := strings.TrimSpace(text)
	if err != nil {
		cleaned = ""
	}
	now := time.Now()
	s.dailySummary.mu.Lock()
	if cleaned != "" {
		if s.dailySummary.entries == nil {
			s.dailySummary.entries = make(map[string]dailySummaryCacheEntry)
		}
		s.dailySummary.entries[cacheKey] = dailySummaryCacheEntry{
			narrative: cleaned,
			expires:   now.Add(dailySummaryCacheTTL),
			lastUse:   now,
		}
		evictDailySummaryCacheLocked(&s.dailySummary)
	}
	if cur, exists := s.dailySummary.inflight[cacheKey]; exists && cur == ready {
		delete(s.dailySummary.inflight, cacheKey)
	}
	s.dailySummary.mu.Unlock()
	close(ready)
	return cleaned
}

func evictDailySummaryCacheLocked(cache *dailySummaryCache) {
	for len(cache.entries) > dailySummaryCacheMaxEntries {
		var victim string
		var oldest time.Time
		for key, entry := range cache.entries {
			if victim == "" || entry.lastUse.Before(oldest) {
				victim = key
				oldest = entry.lastUse
			}
		}
		if victim == "" {
			return
		}
		delete(cache.entries, victim)
	}
}

// DailySummaryForPage builds a DailySummaryResponse for server-rendered HTML
// pages. It never blocks on an uncached LLM call: if the narrative for
// (date, digestHash) is not cached yet, it returns the deterministic bullets
// immediately and triggers a background fill.
func (s *Server) DailySummaryForPage(ctx context.Context, date string) (DailySummaryResponse, error) {
	summary, err := s.store.DailySummary(ctx, date)
	if err != nil {
		return DailySummaryResponse{}, err
	}
	bullets := s.buildDailyBullets(ctx, summary)
	narrative, status := s.dailySummaryNarrative(ctx, summary, false)
	return DailySummaryResponse{
		Digest:          summary,
		Bullets:         bullets,
		Narrative:       narrative,
		NarrativeStatus: status,
	}, nil
}

func (s *Server) dailySummaryAPI(w http.ResponseWriter, r *http.Request) {
	date := strings.TrimSpace(r.URL.Query().Get("date"))
	summary, err := s.store.DailySummary(r.Context(), date)
	if err != nil {
		if errors.Is(err, database.ErrInvalidDailySummaryDate) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		if clientGone(err) {
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	bullets := s.buildDailyBullets(r.Context(), summary)
	narrative, status := s.dailySummaryNarrative(r.Context(), summary, true)
	writeJSON(w, http.StatusOK, DailySummaryResponse{
		Digest:          summary,
		Bullets:         bullets,
		Narrative:       narrative,
		NarrativeStatus: status,
	})
}
