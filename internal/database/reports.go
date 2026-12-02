package database

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	insightai "github.com/tokemon/tokemon/internal/insights"
)

// ErrReportNotFound indicates no stored insight visualization report matches the ID.
var ErrReportNotFound = sql.ErrNoRows

// InsightReport is a persisted agent-authored or baseline visualization report.
type InsightReport struct {
	ID        string               `json:"id"`
	Title     string               `json:"title"`
	Subtitle  string               `json:"subtitle,omitempty"`
	Period    string               `json:"period"`
	Generator string               `json:"generator"`
	Model     string               `json:"model,omitempty"`
	Summary   string               `json:"summary"`
	Pinned    bool                 `json:"pinned"`
	Note      string               `json:"note,omitempty"`
	CreatedAt string               `json:"created_at"`
	Spec      insightai.ReportSpec `json:"spec"`
}

// InsightReportSummary is a lightweight index row for the report switcher.
type InsightReportSummary struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	Subtitle  string `json:"subtitle,omitempty"`
	Period    string `json:"period"`
	Generator string `json:"generator"`
	Model     string `json:"model,omitempty"`
	Summary   string `json:"summary"`
	Pinned    bool   `json:"pinned"`
	Note      string `json:"note,omitempty"`
	CreatedAt string `json:"created_at"`
}

func newReportID(now time.Time) string {
	var buf [4]byte
	_, _ = rand.Read(buf[:])
	return fmt.Sprintf("rep-%s-%s", now.UTC().Format("20060102-150405"), hex.EncodeToString(buf[:]))
}

// SaveInsightReport validates and persists a metadata-only visualization report.
func (s *Store) SaveInsightReport(ctx context.Context, generator, model string, spec insightai.ReportSpec) (InsightReport, error) {
	validated, err := insightai.ValidateReport(spec)
	if err != nil {
		return InsightReport{}, err
	}
	generator = strings.TrimSpace(generator)
	if generator == "" {
		generator = "agent"
	}
	if len(generator) > 48 {
		generator = generator[:48]
	}
	model = strings.TrimSpace(model)
	if len(model) > 96 {
		model = model[:96]
	}
	period := strings.TrimSpace(validated.Period)
	if period == "" {
		period = "30d"
		validated.Period = period
	}
	encoded, err := json.Marshal(validated)
	if err != nil {
		return InsightReport{}, err
	}
	now := time.Now().UTC()
	id := newReportID(now)
	createdAt := now.Format(time.RFC3339Nano)
	_, err = s.db.ExecContext(ctx, `INSERT INTO insight_reports (
id, title, subtitle, period, scope_json, generator, model, summary, report_json, created_at
) VALUES (?, ?, ?, ?, '{}', ?, ?, ?, ?, ?)`,
		id, validated.Title, validated.Subtitle, period, generator, model, validated.Headline, string(encoded), createdAt,
	)
	if err != nil {
		return InsightReport{}, fmt.Errorf("save insight report: %w", err)
	}
	return InsightReport{
		ID:        id,
		Title:     validated.Title,
		Subtitle:  validated.Subtitle,
		Period:    period,
		Generator: generator,
		Model:     model,
		Summary:   validated.Headline,
		CreatedAt: createdAt,
		Spec:      validated,
	}, nil
}

// ListInsightReports returns stored visualization reports with pinned reports
// prioritized first, followed by newest created_at descending.
func (s *Store) ListInsightReports(ctx context.Context, limit int) ([]InsightReportSummary, error) {
	if limit <= 0 || limit > 100 {
		limit = 25
	}
	rows, err := s.readHandle().QueryContext(ctx, `SELECT id, title, subtitle, period, generator, model, summary, pinned, note, created_at
FROM insight_reports
ORDER BY pinned DESC, created_at DESC, id DESC
LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []InsightReportSummary
	for rows.Next() {
		var item InsightReportSummary
		var pinnedInt int
		if err := rows.Scan(&item.ID, &item.Title, &item.Subtitle, &item.Period, &item.Generator, &item.Model, &item.Summary, &pinnedInt, &item.Note, &item.CreatedAt); err != nil {
			return nil, err
		}
		item.Pinned = pinnedInt != 0
		result = append(result, item)
	}
	return result, rows.Err()
}

// GetInsightReport loads one stored visualization report by ID.
func (s *Store) GetInsightReport(ctx context.Context, id string) (InsightReport, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return InsightReport{}, ErrReportNotFound
	}
	var item InsightReport
	var rawJSON string
	var pinnedInt int
	err := s.readHandle().QueryRowContext(ctx, `SELECT id, title, subtitle, period, generator, model, summary, report_json, pinned, note, created_at
FROM insight_reports WHERE id = ?`, id).Scan(
		&item.ID, &item.Title, &item.Subtitle, &item.Period, &item.Generator, &item.Model, &item.Summary, &rawJSON, &pinnedInt, &item.Note, &item.CreatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return InsightReport{}, ErrReportNotFound
	}
	if err != nil {
		return InsightReport{}, err
	}
	item.Pinned = pinnedInt != 0
	if err := json.Unmarshal([]byte(rawJSON), &item.Spec); err != nil {
		return InsightReport{}, fmt.Errorf("decode stored report %s: %w", id, err)
	}
	return item, nil
}

// SetInsightReportPinned pins or unpins a report so favored analyses stay
// preserved at the top of the report library.
func (s *Store) SetInsightReportPinned(ctx context.Context, id string, pinned bool, note string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return ErrReportNotFound
	}
	note = strings.TrimSpace(note)
	if len([]rune(note)) > 160 {
		note = string([]rune(note)[:160])
	}
	pinVal := 0
	if pinned {
		pinVal = 1
	}
	res, err := s.db.ExecContext(ctx, `UPDATE insight_reports SET pinned = ?, note = CASE WHEN ? != '' THEN ? ELSE note END WHERE id = ?`,
		pinVal, note, note, id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrReportNotFound
	}
	return nil
}

// LatestInsightReport returns the most recently saved visualization report, or ErrReportNotFound.
func (s *Store) LatestInsightReport(ctx context.Context) (InsightReport, error) {
	var id string
	err := s.readHandle().QueryRowContext(ctx, `SELECT id FROM insight_reports ORDER BY created_at DESC, id DESC LIMIT 1`).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return InsightReport{}, ErrReportNotFound
	}
	if err != nil {
		return InsightReport{}, err
	}
	return s.GetInsightReport(ctx, id)
}

// DeleteInsightReport removes a stored report by ID.
func (s *Store) DeleteInsightReport(ctx context.Context, id string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return ErrReportNotFound
	}
	res, err := s.db.ExecContext(ctx, `DELETE FROM insight_reports WHERE id = ?`, id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrReportNotFound
	}
	return nil
}

// BuildBaselineForensicReport synthesizes a complete, publication-grade
// multi-chart ReportSpec directly from Tokemon's live forensic telemetry so
// users get rich visual reports immediately even without external API keys.
func BuildBaselineForensicReport(ins Insights) insightai.ReportSpec {
	ptr := func(v float64) *float64 {
		r := float64(int64(v*100+0.5)) / 100
		return &r
	}
	periodLabel := strings.ToUpper(ins.Period)
	if periodLabel == "" {
		periodLabel = "30D"
	}
	f := ins.Forensics
	spec := insightai.ReportSpec{
		SchemaVersion: insightai.ReportSchemaVersion,
		Title:         fmt.Sprintf("Telemetry Forensics · %s", periodLabel),
		Subtitle:      fmt.Sprintf("%s to %s · %s", ins.StartDate, ins.EndDate, ins.Timezone),
		Period:        ins.Period,
		Methodology:   "Metadata-only telemetry (token components, cache reads/writes, catalog rates, turn gaps). Unpriced models stay excluded.",
	}

	// Build KPI metrics strip
	var totalCost float64
	var totalSavings float64
	var totalPriced int64
	var totalUnpriced int64
	if f != nil {
		for _, p := range f.ProviderEconomics {
			totalCost += p.APICostUSD
			totalSavings += p.CacheSavingsUSD
			totalPriced += p.PricedTokens
			totalUnpriced += p.UnpricedTokens
		}
	}
	spec.Metrics = append(spec.Metrics, insightai.ReportMetric{
		Label:  "Window Volume",
		Value:  compactTokensText(ins.DataQuality.KnownTokens),
		Detail: fmt.Sprintf("%s events · %s", formatIntCommas(ins.DataQuality.KnownEvents), ins.DataQuality.Confidence),
		Tone:   "sage",
	})
	if totalCost > 0 {
		detail := fmt.Sprintf("%s priced", compactTokensText(totalPriced))
		if totalUnpriced > 0 {
			detail += fmt.Sprintf(" · %s unpriced", compactTokensText(totalUnpriced))
		}
		spec.Metrics = append(spec.Metrics, insightai.ReportMetric{
			Label:  "Cost (Est.)",
			Value:  fmt.Sprintf("$%.2f", totalCost),
			Detail: detail,
			Tone:   "warm",
		})
	}
	if totalSavings > 0 {
		spec.Metrics = append(spec.Metrics, insightai.ReportMetric{
			Label:  "Cache Saved",
			Value:  fmt.Sprintf("$%.2f", totalSavings),
			Detail: "vs uncached input",
			Tone:   "sage",
		})
	}
	if f != nil && f.CacheSurvival.TotalColdMisses > 0 {
		detail := fmt.Sprintf("%s under 2m", formatIntCommas(f.CacheSurvival.ShortGapColdMisses))
		if f.CacheSurvival.HasPenalty {
			detail = fmt.Sprintf("~$%.2f penalty · %s", f.CacheSurvival.ColdMissPenaltyUSD, detail)
		}
		spec.Metrics = append(spec.Metrics, insightai.ReportMetric{
			Label:  "Cold Misses",
			Value:  formatIntCommas(f.CacheSurvival.TotalColdMisses),
			Detail: detail,
			Tone:   "danger",
		})
	}

	// Section 1: Prompt Cache Survival Curve (Line Chart) — excludes DefaultHidden providers (e.g. zai)
	tones := []string{"sage", "warm", "blue", "violet", "danger", "muted"}
	if f != nil && len(f.CacheSurvival.ByProvider) > 0 {
		labels := f.CacheSurvival.Buckets
		series := make([]insightai.ReportSeries, 0, len(f.CacheSurvival.ByProvider))
		var worstDropProvider string
		var worstDropDelta float64
		for _, ps := range f.CacheSurvival.ByProvider {
			if ps.DefaultHidden {
				continue
			}
			vals := make([]*float64, len(labels))
			var fastHit, slowHit float64
			var hasFast, hasSlow bool
			for j, pt := range ps.Points {
				if pt.HasData && j < len(vals) {
					pct := pt.HitRate * 100
					vals[j] = ptr(pct)
					if j == 1 {
						fastHit, hasFast = pct, true
					}
					if j == 5 {
						slowHit, hasSlow = pct, true
					}
				}
			}
			if hasFast && hasSlow && fastHit-slowHit > worstDropDelta {
				worstDropDelta = fastHit - slowHit
				worstDropProvider = ps.Provider
			}
			series = append(series, insightai.ReportSeries{
				Name:   baselineProviderName(ps.Provider),
				Tone:   tones[len(series)%len(tones)],
				Values: vals,
			})
		}
		if len(series) > 0 {
			var callout *insightai.ReportCallout
			if worstDropProvider != "" && worstDropDelta >= 5 {
				callout = &insightai.ReportCallout{
					Label: "CLIFF",
					Text:  fmt.Sprintf("%s drops %.1fpp from <30s to 5–15m.", baselineProviderName(worstDropProvider), worstDropDelta),
					Tone:  "warm",
				}
			} else if f.CacheSurvival.TotalColdMisses > 0 {
				callout = &insightai.ReportCallout{
					Label: "COLD MISSES",
					Text:  fmt.Sprintf("%s misses (>=10K prompt), %s under 2m.", formatIntCommas(f.CacheSurvival.TotalColdMisses), formatIntCommas(f.CacheSurvival.ShortGapColdMisses)),
					Tone:  "warm",
				}
			}
			spec.Sections = append(spec.Sections, insightai.ReportSection{
				ID:        "cache-survival",
				Kicker:    "PROMPT CACHING",
				Title:     "Cache survival by idle gap",
				Narrative: "Steep drops after 1–5m mark provider TTL cliffs that force cold re-reads.",
				Callout:   callout,
				Chart: &insightai.ReportChart{
					Type:   "line",
					Title:  "Cache hit % by inter-turn idle gap",
					Unit:   "%",
					XLabel: "Idle gap",
					YLabel: "Hit %",
					Labels: labels,
					Series: series,
				},
				Evidence: "cache_read / (input + cache_read + cache_write) across session follow-up turns.",
				DrillURL: "/analytics?period=" + ins.Period + "&dimension=providers",
			})
			if worstDropProvider != "" && worstDropDelta >= 10 {
				spec.Recommendations = append(spec.Recommendations, insightai.ReportRecommendation{
					Title:    fmt.Sprintf("Keep %s follow-ups under 2m", baselineProviderName(worstDropProvider)),
					Impact:   fmt.Sprintf("-%.1fpp after 5m", worstDropDelta),
					Category: "Caching",
					Detail:   fmt.Sprintf("Batch active %s turns inside 2m to avoid cold prefix re-reads.", baselineProviderName(worstDropProvider)),
					DrillURL: "/analytics?period=" + ins.Period + "&provider=" + worstDropProvider,
				})
			}
		}
	}

	// Section 2: API-Equivalent Burn by Provider (Horizontal Bar)
	if f != nil && len(f.ProviderEconomics) > 0 {
		var labels []string
		var costVals []*float64
		var savingsVals []*float64
		var topProv ProviderEconomicRow
		for _, p := range f.ProviderEconomics {
			if !p.HasCost && p.APICostUSD <= 0 {
				continue
			}
			if topProv.Provider == "" {
				topProv = p
			}
			labels = append(labels, baselineProviderName(p.Provider))
			costVals = append(costVals, ptr(p.APICostUSD))
			savingsVals = append(savingsVals, ptr(p.CacheSavingsUSD))
		}
		if len(labels) > 0 {
			mult := 0.0
			if topProv.SuggestedPlanUSD > 0 && topProv.HasMonthlyRunRate {
				mult = topProv.MonthlyRunRateUSD / topProv.SuggestedPlanUSD
			}
			callout := &insightai.ReportCallout{
				Label: "TOP LAB",
				Text:  fmt.Sprintf("%s: $%.2f (~%.1fx a $%.0f/mo plan).", baselineProviderName(topProv.Provider), topProv.APICostUSD, mult, topProv.SuggestedPlanUSD),
				Tone:  "sage",
			}
			spec.Sections = append(spec.Sections, insightai.ReportSection{
				ID:        "provider-economics",
				Kicker:    "SUBSCRIPTION VALUE",
				Title:     "Estimated API burn vs cache savings",
				Narrative: "Prompt caching absorbs most raw input cost across high-volume labs.",
				Callout:   callout,
				Chart: &insightai.ReportChart{
					Type:        "bar",
					Orientation: "horizontal",
					Title:       "Cost (Est.) vs cache saved",
					Unit:        "USD",
					Labels:      labels,
					Series: []insightai.ReportSeries{
						{Name: "Cost (Est.)", Tone: "warm", Values: costVals},
						{Name: "Cache saved", Tone: "sage", Values: savingsVals},
					},
				},
				Evidence: fmt.Sprintf("%s priced · %s unpriced tokens.", compactTokensText(totalPriced), compactTokensText(totalUnpriced)),
				DrillURL: "/analytics?period=" + ins.Period + "&dimension=providers",
			})
		}
	}

	// Section 3: Context Depth & Bloat (Bar Chart)
	if f != nil && len(f.ContextGrowth) >= 2 {
		labels := make([]string, len(f.ContextGrowth))
		promptK := make([]*float64, len(f.ContextGrowth))
		var deepShare float64
		for i, b := range f.ContextGrowth {
			labels[i] = "Turns " + b.Label
			promptK[i] = ptr(float64(b.AvgPromptTokens) / 1000.0)
			if b.Label == "31–60" || b.Label == "61–120" || b.Label == "121+" {
				deepShare += b.TokenShare * 100
			}
		}
		spec.Sections = append(spec.Sections, insightai.ReportSection{
			ID:        "context-depth",
			Kicker:    "CONTEXT BLOAT",
			Title:     "Prompt weight by turn depth",
			Narrative: "Long agentic loops carry heavier prompt weight on every tool call.",
			Callout: &insightai.ReportCallout{
				Label: "DEEP SHARE",
				Text:  fmt.Sprintf("%.1f%% of tokens occur past turn 30.", deepShare),
				Tone:  "sage",
			},
			Chart: &insightai.ReportChart{
				Type:        "bar",
				Orientation: "vertical",
				Title:       "Avg prompt (K) by turn depth",
				Unit:        "K",
				Labels:      labels,
				Series: []insightai.ReportSeries{
					{Name: "Avg prompt (K)", Tone: "blue", Values: promptK},
				},
			},
			Evidence: "Mean input + cached prompt per sequential session turn.",
			DrillURL: "/sessions?period=" + ins.Period,
		})
		if deepShare >= 40 {
			spec.Recommendations = append(spec.Recommendations, insightai.ReportRecommendation{
				Title:    "Compact or reset threads past 30 turns",
				Impact:   fmt.Sprintf("%.1f%% past turn 30", deepShare),
				Category: "Context",
				Detail:   "Split distinct subtasks into fresh threads to cut deep context re-reads.",
				DrillURL: "/sessions?period=" + ins.Period + "&sort=tokens&dir=desc",
			})
		}
	}

	// Section 4: Model & Reasoning Efficiency Table
	if f != nil && len(f.ModelEconomics) > 0 {
		tbl := &insightai.ReportTable{
			Columns: []string{"Model", "Tokens", "Cache", "Reasoning", "Eff. $/1M", "Cost (Est.)"},
		}
		limit := len(f.ModelEconomics)
		if limit > 8 {
			limit = 8
		}
		for _, m := range f.ModelEconomics[:limit] {
			cacheStr := "—"
			if m.HasCacheRate {
				cacheStr = fmt.Sprintf("%.1f%%", m.CacheHitRate*100)
			}
			reasonStr := "—"
			if m.HasReasoning {
				reasonStr = fmt.Sprintf("%.1f%%", m.ReasoningShare*100)
			}
			effStr := "—"
			if m.HasEffectiveCost {
				effStr = fmt.Sprintf("$%.2f", m.EffectiveCostPerMillion)
			}
			costStr := "Unknown"
			if m.HasCost {
				costStr = fmt.Sprintf("$%.2f", m.APICostUSD)
			}
			tbl.Rows = append(tbl.Rows, []string{
				m.Model, compactTokensText(m.Tokens), cacheStr, reasonStr, effStr, costStr,
			})
		}
		spec.Sections = append(spec.Sections, insightai.ReportSection{
			ID:        "model-economics",
			Kicker:    "MODEL EFFICIENCY",
			Title:     "Thinking overhead & effective $/1M",
			Narrative: "Blended $/1M separates cached workhorses from reasoning-heavy frontier models.",
			Chart: &insightai.ReportChart{
				Type:  "table",
				Title: "Top observed models",
				Table: tbl,
			},
			Evidence: "Effective $/1M = est. API cost / priced tokens × 1M.",
			DrillURL: "/analytics?period=" + ins.Period + "&dimension=models",
		})
	}

	// Section 5: Session Archetypes
	if f != nil && len(f.SessionArchetypes) > 0 {
		labels := make([]string, len(f.SessionArchetypes))
		sessPct := make([]*float64, len(f.SessionArchetypes))
		tokPct := make([]*float64, len(f.SessionArchetypes))
		for i, a := range f.SessionArchetypes {
			labels[i] = a.Label
			sessPct[i] = ptr(a.SessionShare * 100)
			tokPct[i] = ptr(a.TokenShare * 100)
		}
		spec.Sections = append(spec.Sections, insightai.ReportSection{
			ID:        "session-archetypes",
			Kicker:    "WORKFLOW SHAPE",
			Title:     "Thread share vs token share",
			Narrative: "A small minority of deep sessions accounts for most total token burn.",
			Chart: &insightai.ReportChart{
				Type:        "bar",
				Orientation: "vertical",
				Title:       "Threads % vs tokens %",
				Unit:        "%",
				Labels:      labels,
				Series: []insightai.ReportSeries{
					{Name: "Threads %", Tone: "muted", Values: sessPct},
					{Name: "Tokens %", Tone: "warm", Values: tokPct},
				},
			},
			Evidence: fmt.Sprintf("%s threads · %d mid-session model switches.", formatIntCommas(f.ModelSwitches.TotalSessions), f.ModelSwitches.TotalSwitches),
			DrillURL: "/sessions?period=" + ins.Period,
		})
	}

	// Guarantee at least one valid section even on empty windows.
	if len(spec.Sections) == 0 {
		spec.Sections = append(spec.Sections, insightai.ReportSection{
			ID:        "window-summary",
			Kicker:    "OVERVIEW",
			Title:     "Window activity snapshot",
			Narrative: "Record multi-turn sessions in this window to populate forensic curves.",
			Evidence:  fmt.Sprintf("%s events · %s tokens.", formatIntCommas(ins.DataQuality.KnownEvents), compactTokensText(ins.DataQuality.KnownTokens)),
			DrillURL:  "/analytics?period=" + ins.Period,
		})
	}

	// Headline & executive summary
	if totalCost > 0 && f != nil && f.CacheSurvival.TotalColdMisses > 0 {
		spec.Headline = fmt.Sprintf("%s tokens · $%.2f API-equiv · %s cold misses (%s)", compactTokensText(ins.DataQuality.KnownTokens), totalCost, formatIntCommas(f.CacheSurvival.TotalColdMisses), periodLabel)
		spec.ExecutiveSummary = fmt.Sprintf("%s tokens across %s events (~$%.2f API-equiv, $%.2f cache saved). %s cold misses (>=10K prompt), %s under 2m.", compactTokensText(ins.DataQuality.KnownTokens), formatIntCommas(ins.DataQuality.KnownEvents), totalCost, totalSavings, formatIntCommas(f.CacheSurvival.TotalColdMisses), formatIntCommas(f.CacheSurvival.ShortGapColdMisses))
	} else {
		spec.Headline = fmt.Sprintf("%s tokens across %s events (%s)", compactTokensText(ins.DataQuality.KnownTokens), formatIntCommas(ins.DataQuality.KnownEvents), periodLabel)
		spec.ExecutiveSummary = fmt.Sprintf("Baseline snapshot for %s to %s (%s). Run tokemon insights generate for custom agent investigations.", ins.StartDate, ins.EndDate, ins.Timezone)
	}

	if f != nil && f.ModelSwitches.TotalSwitches > 0 && f.ModelSwitches.HasSwitchHitRate && f.ModelSwitches.HasSteadyHitRate {
		drop := (f.ModelSwitches.SteadyTurnHitRate - f.ModelSwitches.SwitchTurnHitRate) * 100
		if drop >= 5 {
			spec.Recommendations = append(spec.Recommendations, insightai.ReportRecommendation{
				Title:    "Avoid mid-session model switches",
				Impact:   fmt.Sprintf("-%.1fpp on switch turns", drop),
				Category: "Caching",
				Detail:   fmt.Sprintf("Hit rate fell %.1f%% to %.1f%% across %d model switches.", f.ModelSwitches.SteadyTurnHitRate*100, f.ModelSwitches.SwitchTurnHitRate*100, f.ModelSwitches.TotalSwitches),
				DrillURL: "/analytics?period=" + ins.Period + "&dimension=models",
			})
		}
	}
	if len(spec.Recommendations) > 3 {
		spec.Recommendations = spec.Recommendations[:3]
	}

	return spec
}

func baselineProviderName(provider string) string {
	switch normalizeForensicProvider(provider) {
	case "anthropic":
		return "Anthropic"
	case "openai":
		return "OpenAI"
	case "google":
		return "Google"
	case "zai":
		return "Z.ai"
	case "opencode-go":
		return "OpenCode Go"
	case "opencode":
		return "OpenCode"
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
	default:
		return provider
	}
}

func compactTokensText(n int64) string {
	switch {
	case n >= 1_000_000_000:
		return fmt.Sprintf("%.2fB", float64(n)/1e9)
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1e6)
	case n >= 1_000:
		return fmt.Sprintf("%.1fK", float64(n)/1e3)
	default:
		return fmt.Sprintf("%d", n)
	}
}

func formatIntCommas(n int64) string {
	s := fmt.Sprintf("%d", n)
	if len(s) <= 3 {
		return s
	}
	var b strings.Builder
	rem := len(s) % 3
	if rem > 0 {
		b.WriteString(s[:rem])
	}
	for i := rem; i < len(s); i += 3 {
		if b.Len() > 0 {
			b.WriteByte(',')
		}
		b.WriteString(s[i : i+3])
	}
	return b.String()
}
