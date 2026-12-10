package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/tokemon/tokemon/internal/database"
	insightai "github.com/tokemon/tokemon/internal/insights"
)

// insightsBriefPayload is the strictly metadata-only telemetry dossier exposed
// at GET /api/v1/insights/brief for local coding agents (Claude Code, Codex,
// Antigravity) or API models to author custom visualization reports.
type insightsBriefPayload struct {
	SchemaVersion string            `json:"schema_version"`
	GeneratedAt   string            `json:"generated_at"`
	Insights      database.Insights `json:"insights"`
	AuthorPrompt  string            `json:"author_prompt"`
}

func (s *Server) insightsBriefAPI(w http.ResponseWriter, r *http.Request) {
	result, err := s.cachedInsights(r.Context(), analyticsQueryFromRequest(r))
	if err != nil {
		if clientGone(err) {
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "insights brief unavailable"})
		return
	}
	writeJSON(w, http.StatusOK, insightsBriefPayload{
		SchemaVersion: insightai.ReportSchemaVersion,
		GeneratedAt:   time.Now().UTC().Format(time.RFC3339),
		Insights:      result,
		AuthorPrompt:  insightai.ReportAuthorPrompt,
	})
}

func (s *Server) insightsReportsListAPI(w http.ResponseWriter, r *http.Request) {
	reports, err := s.store.ListInsightReports(r.Context(), 50)
	if err != nil {
		if clientGone(err) {
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not list insight reports"})
		return
	}
	if reports == nil {
		reports = []database.InsightReportSummary{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"reports": reports})
}

func (s *Server) insightsReportGetAPI(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	report, err := s.store.GetInsightReport(r.Context(), id)
	if errors.Is(err, database.ErrReportNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "report not found"})
		return
	}
	if err != nil {
		if clientGone(err) {
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load report"})
		return
	}
	writeJSON(w, http.StatusOK, report)
}

func (s *Server) requireAPIMutationOrigin(r *http.Request) bool {
	// Bearer/Basic API clients are not ambient-cookie requests; cookie-backed
	// browser mutations must pass same-origin verification.
	if strings.TrimSpace(r.Header.Get("Authorization")) != "" {
		return true
	}
	return s.validSettingsOrigin(r)
}

func (s *Server) insightsReportCreateAPI(w http.ResponseWriter, r *http.Request) {
	if !s.requireAPIMutationOrigin(r) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "cross-origin mutation rejected"})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, insightai.MaxReportJSONBytes+16*1024)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "could not read request body"})
		return
	}
	var envelope struct {
		Generator string                `json:"generator"`
		Model     string                `json:"model"`
		Spec      *insightai.ReportSpec `json:"spec"`
	}
	var spec insightai.ReportSpec
	var generator, model string
	if err := json.Unmarshal(body, &envelope); err == nil && envelope.Spec != nil {
		spec = *envelope.Spec
		generator = envelope.Generator
		model = envelope.Model
	} else {
		parsed, parseErr := insightai.ParseAndValidateReport(body)
		if parseErr != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": parseErr.Error()})
			return
		}
		spec = parsed
		generator = strings.TrimSpace(r.Header.Get("X-Tokemon-Generator"))
		model = strings.TrimSpace(r.Header.Get("X-Tokemon-Model"))
	}
	saved, err := s.store.SaveInsightReport(r.Context(), generator, model, spec)
	if err != nil {
		if errors.Is(err, insightai.ErrInvalidReport) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not save insight report"})
		return
	}
	writeJSON(w, http.StatusCreated, saved)
}

func (s *Server) insightsReportDeleteAPI(w http.ResponseWriter, r *http.Request) {
	if !s.requireAPIMutationOrigin(r) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "cross-origin mutation rejected"})
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	err := s.store.DeleteInsightReport(r.Context(), id)
	if errors.Is(err, database.ErrReportNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "report not found"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not delete report"})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) insightsReportGeneratePage(w http.ResponseWriter, r *http.Request) {
	reportTimeout := s.config.ReportGenerateTimeout
	if reportTimeout <= 0 {
		reportTimeout = DefaultReportGenerateTimeout
	}
	if rc := http.NewResponseController(w); rc != nil {
		_ = rc.SetWriteDeadline(time.Now().Add(reportTimeout + 5*time.Second))
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64*1024)
	if err := r.ParseForm(); err != nil {
		writeAccessibleError(w, http.StatusBadRequest, "Invalid report generation request.")
		return
	}
	if !s.validSettingsOrigin(r) || !s.validCSRFToken(r.Form.Get("csrf_token")) {
		writeAccessibleError(w, http.StatusForbidden, "The form could not be verified. Reload the page and try again.")
		return
	}
	query := database.AnalyticsQuery{
		Period:    strings.TrimSpace(r.Form.Get("period")),
		Dimension: strings.TrimSpace(r.Form.Get("dimension")),
		Machine:   strings.TrimSpace(r.Form.Get("machine")),
		Provider:  strings.TrimSpace(r.Form.Get("provider")),
		Model:     strings.TrimSpace(r.Form.Get("model")),
		Tool:      strings.TrimSpace(r.Form.Get("tool")),
	}
	result, err := s.cachedInsights(r.Context(), query)
	if err != nil {
		writeAccessibleError(w, http.StatusInternalServerError, "Could not compute telemetry for the report.")
		return
	}

	generator := "tokemon-forensics"
	model := "deterministic"
	var spec insightai.ReportSpec
	mode := strings.ToLower(strings.TrimSpace(r.Form.Get("mode")))

	aiCfg, _ := s.effectiveInsightsAIConfig(r.Context())
	if mode != "baseline" && aiCfg.Enabled() {
		briefBytes, marshalErr := json.Marshal(insightsBriefPayload{
			SchemaVersion: insightai.ReportSchemaVersion,
			GeneratedAt:   time.Now().UTC().Format(time.RFC3339),
			Insights:      result,
		})
		if marshalErr == nil {
			aiCtx, cancel := context.WithTimeout(r.Context(), reportTimeout)
			aiSpec, aiErr := insightai.AuthorReportWithAPI(aiCtx, insightai.Config{
				APIKey:  aiCfg.APIKey,
				Model:   aiCfg.Model,
				BaseURL: aiCfg.BaseURL,
				APIMode: aiCfg.APIMode,
				Timeout: reportTimeout,
			}, briefBytes)
			cancel()
			if aiErr == nil {
				spec = aiSpec
				generator = "ai-agent-api"
				model = aiCfg.Model
				if model == "" {
					model = "gpt-5.6-luna"
				}
			} else if s.logger != nil {
				s.logger.Warn("insights_report_api_fallback", "error", aiErr.Error())
			}
		}
	}
	if spec.Title == "" {
		spec = database.BuildBaselineForensicReport(result)
	}
	saved, err := s.store.SaveInsightReport(r.Context(), generator, model, spec)
	if err != nil {
		writeAccessibleError(w, http.StatusInternalServerError, "Could not store generated report.")
		return
	}
	target := insightsReportRedirectURL(result.Filter, saved.ID)
	http.Redirect(w, r, target, http.StatusSeeOther)
}

func (s *Server) insightsReportDeletePage(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 16*1024)
	if err := r.ParseForm(); err != nil {
		writeAccessibleError(w, http.StatusBadRequest, "Invalid delete request.")
		return
	}
	if !s.validSettingsOrigin(r) || !s.validCSRFToken(r.Form.Get("csrf_token")) {
		writeAccessibleError(w, http.StatusForbidden, "The form could not be verified. Reload the page and try again.")
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	_ = s.store.DeleteInsightReport(r.Context(), id)
	period := strings.TrimSpace(r.Form.Get("period"))
	if period == "" {
		period = "30d"
	}
	http.Redirect(w, r, "/insights?tab=reports&period="+url.QueryEscape(period), http.StatusSeeOther)
}

func insightsReportRedirectURL(filter database.AnalyticsQuery, reportID string) string {
	v := url.Values{}
	v.Set("tab", "reports")
	if filter.Period != "" {
		v.Set("period", filter.Period)
	}
	if filter.Dimension != "" {
		v.Set("dimension", filter.Dimension)
	}
	if filter.Machine != "" {
		v.Set("machine", filter.Machine)
	}
	if filter.Provider != "" {
		v.Set("provider", filter.Provider)
	}
	if filter.Model != "" {
		v.Set("model", filter.Model)
	}
	if filter.Tool != "" {
		v.Set("tool", filter.Tool)
	}
	if reportID != "" {
		v.Set("report", reportID)
	}
	return "/insights?" + v.Encode()
}

// --- Native SVG/HTML Chart Renderers for Insights & Agent Reports ---

var vizChartSeq atomic.Uint64

type lineChartOptions struct {
	storageKey    string
	seriesKeys    []string
	defaultHidden []bool
	wide          bool
}

func shortSeriesLabel(name string, maxRunes int) string {
	name = strings.TrimSpace(name)
	runes := []rune(name)
	if len(runes) <= maxRunes || maxRunes <= 1 {
		return name
	}
	return strings.TrimSpace(string(runes[:maxRunes-1])) + "…"
}

func chartToneColor(tone string) string {
	switch strings.ToLower(strings.TrimSpace(tone)) {
	case "warm":
		return "#d2a477"
	case "blue":
		return "#7fa7c5"
	case "violet":
		return "#a995d3"
	case "danger":
		return "#d88b7e"
	case "muted":
		return "#858b80"
	default:
		return "#9bbba0"
	}
}

func formatChartValue(v float64, unit string) string {
	switch unit {
	case "%":
		return fmt.Sprintf("%.1f%%", v)
	case "USD", "$":
		if math.Abs(v) >= 100 {
			return fmt.Sprintf("$%.0f", v)
		}
		return fmt.Sprintf("$%.2f", v)
	case "x", "×":
		return fmt.Sprintf("%.1f×", v)
	case "K":
		if math.Abs(v) >= 100 {
			return fmt.Sprintf("%.0fK", v)
		}
		return fmt.Sprintf("%.1fK", v)
	case "M":
		return fmt.Sprintf("%.1fM", v)
	case "tokens":
		return compact(int64(math.Round(v)))
	default:
		if math.Abs(v-math.Round(v)) < 0.05 {
			return fmt.Sprintf("%.0f%s", v, unit)
		}
		return fmt.Sprintf("%.1f%s", v, unit)
	}
}

func renderReportChartHTML(chart *insightai.ReportChart) template.HTML {
	if chart == nil {
		return ""
	}
	switch chart.Type {
	case "line":
		return renderLineChartHTML(chart)
	case "bar":
		return renderBarChartHTML(chart)
	case "stacked_bar":
		return renderStackedBarChartHTML(chart)
	case "scatter":
		return renderScatterChartHTML(chart)
	case "heatmap":
		return renderHeatmapChartHTML(chart)
	case "table":
		return renderTableChartHTML(chart)
	default:
		return ""
	}
}

func renderLineChartHTML(chart *insightai.ReportChart) template.HTML {
	return renderLineChartWithOptions(chart, lineChartOptions{})
}

func renderLineChartWithOptions(chart *insightai.ReportChart, opts lineChartOptions) template.HTML {
	if len(chart.Labels) == 0 || len(chart.Series) == 0 {
		return ""
	}
	width := 680.0
	height := 224.0
	padL := 42.0
	padR := 104.0
	padT := 16.0
	padB := 28.0
	axisFont := 8.5
	endFont := 8.5
	strokeW := 1.9
	dotR := 3.0
	minGap := 12.0
	if opts.wide {
		// Full-width panels scale ~1.15x at desktop widths; a wider viewBox keeps
		// axis ticks and direct end-of-line series labels crisp and proportional.
		width = 960.0
		height = 224.0
		padL = 42.0
		padR = 116.0
		padT = 16.0
		padB = 28.0
		axisFont = 9.0
		endFont = 8.5
		strokeW = 1.8
		dotR = 2.8
		minGap = 12.0
	}
	plotW := width - padL - padR
	plotH := height - padT - padB
	plotRight := width - padR
	baselineY := padT + plotH

	maxVal := 0.0
	minVal := 0.0
	if chart.Unit == "%" {
		maxVal = 100.0
	} else {
		for _, s := range chart.Series {
			for _, v := range s.Values {
				if v != nil && *v > maxVal {
					maxVal = *v
				}
				if v != nil && *v < minVal {
					minVal = *v
				}
			}
		}
		if maxVal <= minVal {
			maxVal = minVal + 10
		}
		maxVal *= 1.1
	}

	xFor := func(i int) float64 {
		if len(chart.Labels) <= 1 {
			return padL + plotW/2
		}
		return padL + (float64(i)/float64(len(chart.Labels)-1))*plotW
	}
	yFor := func(v float64) float64 {
		ratio := (v - minVal) / (maxVal - minVal)
		if ratio < 0 {
			ratio = 0
		}
		if ratio > 1 {
			ratio = 1
		}
		return padT + plotH*(1-ratio)
	}

	chartID := vizChartSeq.Add(1)
	labelsJSON, _ := json.Marshal(chart.Labels)

	// Precompute end-of-line label vertical placements with >= 13px collision avoidance.
	type endLabelPos struct {
		sIdx    int
		lastIdx int
		lastVal float64
		rawY    float64
		y       float64
		valid   bool
		hidden  bool
	}
	endLabels := make([]endLabelPos, len(chart.Series))
	var activeLabels []*endLabelPos
	for sIdx, s := range chart.Series {
		hidden := sIdx < len(opts.defaultHidden) && opts.defaultHidden[sIdx]
		lastIdx := -1
		var lastVal float64
		for i, v := range s.Values {
			if v != nil && i < len(chart.Labels) {
				lastIdx = i
				lastVal = *v
			}
		}
		if lastIdx >= 0 {
			ry := yFor(lastVal)
			endLabels[sIdx] = endLabelPos{
				sIdx:    sIdx,
				lastIdx: lastIdx,
				lastVal: lastVal,
				rawY:    ry,
				y:       ry,
				valid:   true,
				hidden:  hidden,
			}
			if !hidden {
				activeLabels = append(activeLabels, &endLabels[sIdx])
			}
		}
	}
	topLimit := padT + 6.0
	botLimit := baselineY - 2.0
	if len(activeLabels) > 0 {
		sort.Slice(activeLabels, func(i, j int) bool {
			if activeLabels[i].rawY != activeLabels[j].rawY {
				return activeLabels[i].rawY < activeLabels[j].rawY
			}
			return activeLabels[i].sIdx < activeLabels[j].sIdx
		})
		if activeLabels[0].y < topLimit {
			activeLabels[0].y = topLimit
		}
		for i := 1; i < len(activeLabels); i++ {
			if activeLabels[i].y < activeLabels[i-1].y+minGap {
				activeLabels[i].y = activeLabels[i-1].y + minGap
			}
		}
		if last := activeLabels[len(activeLabels)-1]; last.y > botLimit {
			last.y = botLimit
			for i := len(activeLabels) - 2; i >= 0; i-- {
				if activeLabels[i].y > activeLabels[i+1].y-minGap {
					activeLabels[i].y = activeLabels[i+1].y - minGap
				}
			}
			if activeLabels[0].y < topLimit {
				activeLabels[0].y = topLimit
			}
		}
	}

	var b strings.Builder
	b.WriteString(`<div class="viz-chart viz-line" data-viz-line="1"`)
	if opts.storageKey != "" {
		fmt.Fprintf(&b, ` data-storage-key="%s"`, template.HTMLEscapeString(opts.storageKey))
	}
	fmt.Fprintf(&b, ` data-labels="%s" data-label-gap="%.0f" data-label-top="%.0f" data-label-bot="%.0f">`,
		template.HTMLEscapeString(string(labelsJSON)), minGap, topLimit, botLimit)

	// Interactive legend & filter toggle chips
	b.WriteString(`<div class="viz-legend-bar"><div class="viz-legend" role="group" aria-label="Toggle chart series">`)
	for sIdx, s := range chart.Series {
		sKey := strings.ToLower(strings.TrimSpace(s.Name))
		if sIdx < len(opts.seriesKeys) && opts.seriesKeys[sIdx] != "" {
			sKey = opts.seriesKeys[sIdx]
		}
		hidden := sIdx < len(opts.defaultHidden) && opts.defaultHidden[sIdx]
		pressed := "true"
		if hidden {
			pressed = "false"
		}
		fmt.Fprintf(&b, `<button type="button" class="viz-series-toggle" data-series-idx="%d" data-series-key="%s" data-default-hidden="%t" aria-pressed="%s"><i class="viz-swatch" style="background:%s" aria-hidden="true"></i><span>%s</span></button>`,
			sIdx, template.HTMLEscapeString(sKey), hidden, pressed, chartToneColor(s.Tone), template.HTMLEscapeString(s.Name))
	}
	b.WriteString(`</div>`)
	if opts.storageKey != "" {
		b.WriteString(`<button type="button" class="viz-series-reset" data-viz-reset hidden>Reset</button>`)
	}
	b.WriteString(`</div>`)

	ariaTitle := chart.Title
	if ariaTitle == "" {
		ariaTitle = "Line chart"
	}
	fmt.Fprintf(&b, `<svg class="viz-svg" viewBox="0 0 %.0f %.0f" role="group" aria-label="%s">`, width, height, template.HTMLEscapeString(ariaTitle))
	// Subtle vertical area gradients per series
	b.WriteString(`<defs>`)
	for sIdx, s := range chart.Series {
		color := chartToneColor(s.Tone)
		fmt.Fprintf(&b, `<linearGradient id="viz-grad-%d-%d" x1="0" y1="0" x2="0" y2="1"><stop offset="0%%" stop-color="%s" stop-opacity="0.14"/><stop offset="100%%" stop-color="%s" stop-opacity="0"/></linearGradient>`,
			chartID, sIdx, color, color)
	}
	b.WriteString(`</defs>`)

	// Gridlines & Y labels
	for step := 0; step <= 4; step++ {
		frac := float64(step) / 4.0
		val := minVal + frac*(maxVal-minVal)
		y := padT + plotH*(1-frac)
		stroke := "#262b24"
		dash := ` stroke-dasharray="3 3"`
		if step == 0 {
			stroke = "#30352d"
			dash = ""
		}
		fmt.Fprintf(&b, `<line x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f" stroke="%s" stroke-width="1"%s/>`,
			padL, y, plotRight, y, stroke, dash)
		fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" text-anchor="end" fill="#858b80" font-size="%.1f" font-family="ui-monospace,SFMono-Regular,Menlo,monospace">%s</text>`,
			padL-7, y+3, axisFont, template.HTMLEscapeString(formatChartValue(val, chart.Unit)))
	}
	// X labels
	stepX := 1
	if len(chart.Labels) > 10 {
		stepX = (len(chart.Labels) + 7) / 8
	}
	for i, lbl := range chart.Labels {
		if i%stepX != 0 && i != len(chart.Labels)-1 {
			continue
		}
		x := xFor(i)
		anchor := "middle"
		if i == 0 {
			anchor = "start"
		} else if i == len(chart.Labels)-1 {
			anchor = "end"
		}
		fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" text-anchor="%s" fill="#a2a69b" font-size="%.1f" font-family="ui-monospace,SFMono-Regular,Menlo,monospace">%s</text>`,
			x, height-9, anchor, axisFont, template.HTMLEscapeString(lbl))
	}

	// Interactive vertical hover crosshair
	fmt.Fprintf(&b, `<line class="viz-crosshair" x1="0" y1="%.1f" x2="0" y2="%.1f" stroke="#485044" stroke-width="1" stroke-dasharray="3 2" visibility="hidden"/>`, padT, baselineY)

	// Series groups: area wash, animated line path, dots, and direct end-of-line label
	for sIdx, s := range chart.Series {
		color := chartToneColor(s.Tone)
		sKey := strings.ToLower(strings.TrimSpace(s.Name))
		if sIdx < len(opts.seriesKeys) && opts.seriesKeys[sIdx] != "" {
			sKey = opts.seriesKeys[sIdx]
		}
		hidden := sIdx < len(opts.defaultHidden) && opts.defaultHidden[sIdx]
		hiddenClass := ""
		if hidden {
			hiddenClass = " is-hidden"
		}
		formattedVals := make([]string, len(chart.Labels))
		for i := range chart.Labels {
			if i < len(s.Values) && s.Values[i] != nil {
				formattedVals[i] = formatChartValue(*s.Values[i], chart.Unit)
			}
		}
		valsJSON, _ := json.Marshal(formattedVals)
		fmt.Fprintf(&b, `<g class="viz-series%s" data-series-idx="%d" data-series-key="%s" data-series-name="%s" data-series-color="%s" data-values="%s" style="--s:%d">`,
			hiddenClass, sIdx, template.HTMLEscapeString(sKey), template.HTMLEscapeString(s.Name), color, template.HTMLEscapeString(string(valsJSON)), sIdx)

		type ptXY struct{ x, y float64 }
		var seg []ptXY
		flushSeg := func() {
			if len(seg) >= 2 {
				pts := make([]string, len(seg))
				for k, p := range seg {
					pts[k] = fmt.Sprintf("%.1f,%.1f", p.x, p.y)
				}
				areaPts := fmt.Sprintf("%s %.1f,%.1f %.1f,%.1f",
					strings.Join(pts, " "),
					seg[len(seg)-1].x, baselineY,
					seg[0].x, baselineY,
				)
				fmt.Fprintf(&b, `<polygon class="viz-area" fill="url(#viz-grad-%d-%d)" points="%s"/>`, chartID, sIdx, areaPts)
				fmt.Fprintf(&b, `<polyline class="viz-line-path" pathLength="100" fill="none" stroke="%s" stroke-width="%.1f" stroke-linejoin="round" stroke-linecap="round" points="%s"/>`,
					color, strokeW, strings.Join(pts, " "))
			}
			seg = seg[:0]
		}
		for i, v := range s.Values {
			if i >= len(chart.Labels) {
				break
			}
			if v == nil {
				flushSeg()
				continue
			}
			seg = append(seg, ptXY{x: xFor(i), y: yFor(*v)})
		}
		flushSeg()

		dotOrder := 0
		for i, v := range s.Values {
			if i >= len(chart.Labels) || v == nil {
				continue
			}
			x, y := xFor(i), yFor(*v)
			tip := fmt.Sprintf("%s · %s: %s", s.Name, chart.Labels[i], formatChartValue(*v, chart.Unit))
			fmt.Fprintf(&b, `<circle class="viz-dot" style="--i:%d" cx="%.1f" cy="%.1f" r="%.1f" fill="%s" stroke="#11130f" stroke-width="1.3"><title>%s</title></circle>`,
				dotOrder, x, y, dotR, color, template.HTMLEscapeString(tip))
			dotOrder++
		}

		if el := endLabels[sIdx]; el.valid {
			if el.lastIdx < len(chart.Labels)-1 {
				fmt.Fprintf(&b, `<line class="viz-end-guide" x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f" stroke="%s" stroke-opacity="0.32" stroke-width="1" stroke-dasharray="2 2"/>`,
					xFor(el.lastIdx)+4, el.rawY, plotRight+3, el.y, color)
			}
			endText := fmt.Sprintf("%s %s", shortSeriesLabel(s.Name, 11), formatChartValue(el.lastVal, chart.Unit))
			fmt.Fprintf(&b, `<text class="viz-end-label" data-raw-y="%.1f" x="%.1f" y="%.1f" fill="%s" font-size="%.1f" font-weight="500" font-family="ui-monospace,SFMono-Regular,Menlo,monospace">%s</text>`,
				el.rawY, plotRight+7, el.y+3, color, endFont, template.HTMLEscapeString(endText))
		}
		b.WriteString(`</g>`)
	}

	// Invisible vertical hover/focus columns for interactive crosshair & live readout
	for i, lbl := range chart.Labels {
		cx := xFor(i)
		left := padL
		if i > 0 {
			left = (xFor(i-1) + cx) / 2
		}
		right := plotRight
		if i < len(chart.Labels)-1 {
			right = (cx + xFor(i+1)) / 2
		}
		colW := math.Max(8, right-left)
		fmt.Fprintf(&b, `<rect class="viz-hover-col" data-bucket-idx="%d" data-x="%.1f" x="%.1f" y="%.1f" width="%.1f" height="%.1f" fill="transparent" role="button" tabindex="0" aria-label="Inspect %s"/>`,
			i, cx, left, padT, colW, plotH, template.HTMLEscapeString(lbl))
	}
	b.WriteString(`</svg>`)

	// Compact 1-line live hover/focus readout strip
	b.WriteString(`<div class="viz-readout" data-viz-readout aria-live="polite"><span class="viz-readout-hint">Hover or focus plot columns to inspect bucket values</span></div>`)

	// Accessible sr-only data table
	b.WriteString(`<div class="sr-only"><table><caption>` + template.HTMLEscapeString(ariaTitle) + `</caption><thead><tr><th scope="col">Bucket</th>`)
	for _, s := range chart.Series {
		b.WriteString(`<th scope="col">` + template.HTMLEscapeString(s.Name) + `</th>`)
	}
	b.WriteString(`</tr></thead><tbody>`)
	for i, lbl := range chart.Labels {
		b.WriteString(`<tr><th scope="row">` + template.HTMLEscapeString(lbl) + `</th>`)
		for _, s := range chart.Series {
			cell := "—"
			if i < len(s.Values) && s.Values[i] != nil {
				cell = formatChartValue(*s.Values[i], chart.Unit)
			}
			b.WriteString(`<td>` + template.HTMLEscapeString(cell) + `</td>`)
		}
		b.WriteString(`</tr>`)
	}
	b.WriteString(`</tbody></table></div></div>`)
	return template.HTML(b.String())
}

func renderBarChartHTML(chart *insightai.ReportChart) template.HTML {
	if len(chart.Labels) == 0 || len(chart.Series) == 0 {
		return ""
	}
	maxVal := 0.0
	for _, s := range chart.Series {
		for _, v := range s.Values {
			if v != nil && *v > maxVal {
				maxVal = *v
			}
		}
	}
	if maxVal <= 0 {
		maxVal = 1
	}

	var b strings.Builder
	b.WriteString(`<div class="viz-chart viz-bar">`)
	if len(chart.Series) > 1 {
		b.WriteString(`<div class="viz-legend" aria-label="Chart legend">`)
		for _, s := range chart.Series {
			fmt.Fprintf(&b, `<span class="viz-legend-item"><i class="viz-swatch" style="background:%s" aria-hidden="true"></i>%s</span>`,
				chartToneColor(s.Tone), template.HTMLEscapeString(s.Name))
		}
		b.WriteString(`</div>`)
	}

	if chart.Orientation == "horizontal" {
		b.WriteString(`<div class="viz-hbars">`)
		barIdx := 0
		for i, lbl := range chart.Labels {
			b.WriteString(`<div class="viz-hbar-group"><div class="viz-hbar-label">` + template.HTMLEscapeString(lbl) + `</div><div class="viz-hbar-tracks">`)
			for _, s := range chart.Series {
				if i >= len(s.Values) || s.Values[i] == nil {
					continue
				}
				val := *s.Values[i]
				pct := math.Max(1.5, math.Min(100, val*100/maxVal))
				color := chartToneColor(s.Tone)
				fmt.Fprintf(&b, `<div class="viz-hbar-row" title="%s · %s: %s"><span class="viz-hbar-track"><span class="viz-hbar-fill" style="--i:%d;width:%.1f%%;background:%s"></span></span><span class="viz-hbar-val">%s</span></div>`,
					template.HTMLEscapeString(lbl), template.HTMLEscapeString(s.Name), template.HTMLEscapeString(formatChartValue(val, chart.Unit)),
					barIdx, pct, color, template.HTMLEscapeString(formatChartValue(val, chart.Unit)))
				barIdx++
			}
			b.WriteString(`</div></div>`)
		}
		b.WriteString(`</div>`)
	} else {
		fmt.Fprintf(&b, `<div class="viz-vbars" style="--cols:%d">`, len(chart.Labels))
		for i, lbl := range chart.Labels {
			b.WriteString(`<div class="viz-vbar-col"><div class="viz-vbar-pair">`)
			for _, s := range chart.Series {
				val := 0.0
				has := i < len(s.Values) && s.Values[i] != nil
				if has {
					val = *s.Values[i]
				}
				pct := 0.0
				if has && val > 0 {
					pct = math.Max(3, math.Min(100, val*100/maxVal))
				}
				color := chartToneColor(s.Tone)
				valLabel := "—"
				if has {
					valLabel = formatChartValue(val, chart.Unit)
				}
				fmt.Fprintf(&b, `<div class="viz-vbar-slot" title="%s · %s: %s"><span class="viz-vbar-top">%s</span><span class="viz-vbar-bar" style="--i:%d;height:%.1f%%;background:%s"></span></div>`,
					template.HTMLEscapeString(lbl), template.HTMLEscapeString(s.Name), template.HTMLEscapeString(valLabel),
					template.HTMLEscapeString(valLabel), i, pct, color)
			}
			b.WriteString(`</div><span class="viz-vbar-lbl">` + template.HTMLEscapeString(lbl) + `</span></div>`)
		}
		b.WriteString(`</div>`)
	}
	b.WriteString(`</div>`)
	return template.HTML(b.String())
}

func renderStackedBarChartHTML(chart *insightai.ReportChart) template.HTML {
	if len(chart.Labels) == 0 || len(chart.Series) == 0 {
		return ""
	}
	maxTotal := 0.0
	totals := make([]float64, len(chart.Labels))
	for i := range chart.Labels {
		sum := 0.0
		for _, s := range chart.Series {
			if i < len(s.Values) && s.Values[i] != nil && *s.Values[i] > 0 {
				sum += *s.Values[i]
			}
		}
		totals[i] = sum
		if sum > maxTotal {
			maxTotal = sum
		}
	}
	if maxTotal <= 0 {
		maxTotal = 1
	}
	var b strings.Builder
	b.WriteString(`<div class="viz-chart viz-stacked"><div class="viz-legend" aria-label="Chart legend">`)
	for _, s := range chart.Series {
		fmt.Fprintf(&b, `<span class="viz-legend-item"><i class="viz-swatch" style="background:%s" aria-hidden="true"></i>%s</span>`,
			chartToneColor(s.Tone), template.HTMLEscapeString(s.Name))
	}
	b.WriteString(`</div><div class="viz-hbars">`)
	for i, lbl := range chart.Labels {
		b.WriteString(`<div class="viz-hbar-group"><div class="viz-hbar-label">` + template.HTMLEscapeString(lbl) + `</div><div class="viz-hbar-row"><span class="viz-stacked-track">`)
		for _, s := range chart.Series {
			if i >= len(s.Values) || s.Values[i] == nil || *s.Values[i] <= 0 {
				continue
			}
			pct := (*s.Values[i] / maxTotal) * 100
			fmt.Fprintf(&b, `<span class="viz-stacked-seg" style="--i:%d;width:%.2f%%;background:%s" title="%s · %s: %s"></span>`,
				i, pct, chartToneColor(s.Tone), template.HTMLEscapeString(lbl), template.HTMLEscapeString(s.Name),
				template.HTMLEscapeString(formatChartValue(*s.Values[i], chart.Unit)))
		}
		fmt.Fprintf(&b, `</span><span class="viz-hbar-val">%s</span></div></div>`, template.HTMLEscapeString(formatChartValue(totals[i], chart.Unit)))
	}
	b.WriteString(`</div></div>`)
	return template.HTML(b.String())
}

func renderScatterChartHTML(chart *insightai.ReportChart) template.HTML {
	if len(chart.Points) == 0 {
		return ""
	}
	const (
		width  = 680.0
		height = 232.0
		padL   = 52.0
		padR   = 54.0
		padT   = 18.0
		padB   = 38.0
	)
	plotW := width - padL - padR
	plotH := height - padT - padB
	minX, maxX := chart.Points[0].X, chart.Points[0].X
	minY, maxY := chart.Points[0].Y, chart.Points[0].Y
	maxSize := 1.0
	for _, p := range chart.Points {
		if p.X < minX {
			minX = p.X
		}
		if p.X > maxX {
			maxX = p.X
		}
		if p.Y < minY {
			minY = p.Y
		}
		if p.Y > maxY {
			maxY = p.Y
		}
		if p.Size > maxSize {
			maxSize = p.Size
		}
	}
	if maxX <= minX {
		maxX = minX + 1
	}
	if maxY <= minY {
		maxY = minY + 1
	}
	var b strings.Builder
	ariaTitle := chart.Title
	if ariaTitle == "" {
		ariaTitle = "Scatter chart"
	}
	fmt.Fprintf(&b, `<div class="viz-chart viz-scatter"><svg class="viz-svg" viewBox="0 0 %.0f %.0f" role="img" aria-label="%s">`, width, height, template.HTMLEscapeString(ariaTitle))
	for step := 0; step <= 4; step++ {
		frac := float64(step) / 4.0
		y := padT + plotH*(1-frac)
		valY := minY + frac*(maxY-minY)
		fmt.Fprintf(&b, `<line x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f" stroke="#262b24" stroke-width="1" stroke-dasharray="3 3"/>`, padL, y, width-padR, y)
		fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" text-anchor="end" fill="#858b80" font-size="9" font-family="ui-monospace,SFMono-Regular,Menlo,monospace">%.1f</text>`, padL-7, y+3, valY)
	}
	for step := 0; step <= 2; step++ {
		frac := float64(step) / 2.0
		x := padL + frac*plotW
		valX := minX + frac*(maxX-minX)
		anchor := "middle"
		if step == 0 {
			anchor = "start"
		} else if step == 2 {
			anchor = "end"
		}
		fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" text-anchor="%s" fill="#858b80" font-size="8.5" font-family="ui-monospace,SFMono-Regular,Menlo,monospace">%.1f</text>`, x, padT+plotH+13, anchor, valX)
	}
	if chart.XLabel != "" {
		fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" text-anchor="middle" fill="#a2a69b" font-size="9" font-family="ui-monospace,SFMono-Regular,Menlo,monospace">%s</text>`,
			padL+plotW/2, height-6, template.HTMLEscapeString(chart.XLabel))
	}
	for i, p := range chart.Points {
		cx := padL + ((p.X-minX)/(maxX-minX))*plotW
		cy := padT + plotH*(1-((p.Y-minY)/(maxY-minY)))
		r := 5.0
		if p.Size > 0 {
			r = 4.5 + 8.5*math.Sqrt(p.Size/maxSize)
		}
		color := chartToneColor(p.Tone)
		tip := fmt.Sprintf("%s (%.1f, %.1f)", p.Label, p.X, p.Y)
		if p.Detail != "" {
			tip += " · " + p.Detail
		}
		fmt.Fprintf(&b, `<circle class="viz-scatter-dot" style="--i:%d" cx="%.1f" cy="%.1f" r="%.1f" fill="%s" fill-opacity="0.72" stroke="%s" stroke-width="1.5"><title>%s</title></circle>`,
			i, cx, cy, r, color, color, template.HTMLEscapeString(tip))
		lblX := cx + r + 5
		anchor := "start"
		if cx > width-padR-72 {
			lblX = cx - r - 5
			anchor = "end"
		}
		fmt.Fprintf(&b, `<text class="viz-scatter-label" style="--i:%d" x="%.1f" y="%.1f" text-anchor="%s" fill="#d8dcd2" font-size="8.5" font-family="ui-monospace,SFMono-Regular,Menlo,monospace">%s</text>`,
			i, lblX, cy+3, anchor, template.HTMLEscapeString(shortSeriesLabel(p.Label, 14)))
	}
	b.WriteString(`</svg></div>`)
	return template.HTML(b.String())
}

func renderHeatmapChartHTML(chart *insightai.ReportChart) template.HTML {
	if len(chart.Labels) == 0 || len(chart.YLabels) == 0 {
		return ""
	}
	maxVal := 0.0
	for _, row := range chart.Rows {
		for _, v := range row {
			if v > maxVal {
				maxVal = v
			}
		}
	}
	if maxVal <= 0 {
		maxVal = 1
	}
	var b strings.Builder
	b.WriteString(`<div class="viz-chart viz-heatmap"><div class="table-scroll"><table class="viz-heat-table"><thead><tr><th scope="col"></th>`)
	for _, lbl := range chart.Labels {
		b.WriteString(`<th scope="col">` + template.HTMLEscapeString(lbl) + `</th>`)
	}
	b.WriteString(`</tr></thead><tbody>`)
	for rIdx, yLbl := range chart.YLabels {
		b.WriteString(`<tr><th scope="row">` + template.HTMLEscapeString(yLbl) + `</th>`)
		for cIdx := range chart.Labels {
			v := 0.0
			if rIdx < len(chart.Rows) && cIdx < len(chart.Rows[rIdx]) {
				v = chart.Rows[rIdx][cIdx]
			}
			alpha := 0.08 + 0.55*math.Max(0, math.Min(1, v/maxVal))
			fmt.Fprintf(&b, `<td style="background:rgba(155,187,160,%.2f)">%s</td>`, alpha, template.HTMLEscapeString(formatChartValue(v, chart.Unit)))
		}
		b.WriteString(`</tr>`)
	}
	b.WriteString(`</tbody></table></div></div>`)
	return template.HTML(b.String())
}

func renderTableChartHTML(chart *insightai.ReportChart) template.HTML {
	if chart.Table == nil || len(chart.Table.Columns) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString(`<div class="viz-chart viz-table"><div class="table-scroll"><table class="forensic-table"><thead><tr>`)
	for _, col := range chart.Table.Columns {
		b.WriteString(`<th scope="col">` + template.HTMLEscapeString(col) + `</th>`)
	}
	b.WriteString(`</tr></thead><tbody>`)
	for _, row := range chart.Table.Rows {
		b.WriteString(`<tr>`)
		for _, cell := range row {
			cls := ""
			if cell == "Unknown" || cell == "—" {
				cls = ` class="unknown-value"`
			}
			b.WriteString(`<td` + cls + `>` + template.HTMLEscapeString(cell) + `</td>`)
		}
		b.WriteString(`</tr>`)
	}
	b.WriteString(`</tbody></table></div></div>`)
	return template.HTML(b.String())
}

// renderForensicCacheSurvivalHTML turns live Store.InsightsForensics cache
// survival data into the same crisp interactive SVG line chart format.
func renderForensicCacheSurvivalHTML(report database.CacheSurvivalReport) template.HTML {
	if len(report.ByProvider) == 0 && len(report.Overall) == 0 {
		return ""
	}
	tones := []string{"sage", "warm", "blue", "violet", "danger", "muted"}
	series := make([]insightai.ReportSeries, 0, len(report.ByProvider)+1)
	opts := lineChartOptions{
		storageKey: "tokemon-cache-series-v1",
		wide:       true,
	}
	if len(report.ByProvider) > 0 {
		opts.seriesKeys = make([]string, 0, len(report.ByProvider))
		opts.defaultHidden = make([]bool, 0, len(report.ByProvider))
		for i, ps := range report.ByProvider {
			vals := make([]*float64, len(report.Buckets))
			for j, pt := range ps.Points {
				if pt.HasData && j < len(vals) {
					v := pt.HitRate * 100
					vals[j] = &v
				}
			}
			series = append(series, insightai.ReportSeries{
				Name:   providerDisplayLabel(ps.Provider),
				Tone:   tones[i%len(tones)],
				Values: vals,
			})
			opts.seriesKeys = append(opts.seriesKeys, strings.ToLower(strings.TrimSpace(ps.Provider)))
			opts.defaultHidden = append(opts.defaultHidden, ps.DefaultHidden)
		}
	} else {
		vals := make([]*float64, len(report.Buckets))
		for j, pt := range report.Overall {
			if pt.HasData && j < len(vals) {
				v := pt.HitRate * 100
				vals[j] = &v
			}
		}
		series = append(series, insightai.ReportSeries{
			Name:   "All providers",
			Tone:   "sage",
			Values: vals,
		})
		opts.seriesKeys = []string{"all"}
		opts.defaultHidden = []bool{false}
	}
	return renderLineChartWithOptions(&insightai.ReportChart{
		Type:   "line",
		Title:  "Prompt cache hit rate by inter-turn idle gap",
		Unit:   "%",
		Labels: report.Buckets,
		Series: series,
	}, opts)
}

func renderForensicContextGrowthHTML(buckets []database.ContextDepthBucket) template.HTML {
	if len(buckets) == 0 {
		return ""
	}
	labels := make([]string, len(buckets))
	promptK := make([]*float64, len(buckets))
	for i, b := range buckets {
		labels[i] = b.Label
		v := float64(b.AvgPromptTokens) / 1000.0
		promptK[i] = &v
	}
	return renderBarChartHTML(&insightai.ReportChart{
		Type:        "bar",
		Orientation: "vertical",
		Title:       "Average prompt size (K tokens) by turn depth",
		Unit:        "K",
		Labels:      labels,
		Series: []insightai.ReportSeries{
			{Name: "Avg prompt (K)", Tone: "blue", Values: promptK},
		},
	})
}

func rateLimitProviderColor(provider string) string {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "openai", "openai-codex":
		return "#9bbba0" // sage
	case "anthropic":
		return "#d2a477" // warm amber
	case "google", "google-antigravity":
		return "#7fa7c5" // blue
	default:
		return "#a995d3" // violet
	}
}

// renderRateLimitTimelineHTML plots observed 5-hour quota windows chronologically,
// showing API-equivalent USD per full 5h limit over time (falling back to implied
// full-5h tokens when no observed windows carry pricing), with per-provider median
// reference lines, weekly-only regime bands, and interactive hover/focus readouts.
func renderRateLimitTimelineHTML(rl *database.RateLimitForensics) template.HTML {
	if rl == nil || len(rl.Windows) == 0 {
		return ""
	}
	return renderAllowanceTimelineSVG(rl.Windows, rl.Providers, rl.WeeklyOnlySpans, "5h")
}

// renderRateLimitWeeklyTimelineHTML plots observed 7-day weekly quota windows
// chronologically (including weekly-only regimes such as OpenAI's Jul–Aug 7d-only
// period and Claude Code weekly hits).
func renderRateLimitWeeklyTimelineHTML(rl *database.RateLimitForensics) template.HTML {
	if rl == nil || len(rl.WeeklyWindows) == 0 {
		return ""
	}
	return renderAllowanceTimelineSVG(rl.WeeklyWindows, rl.Providers, nil, "weekly")
}

func renderAllowanceTimelineSVG(
	rawWindows []database.LimitWindowPoint,
	providers []database.ProviderLimitSummary,
	regimeBands []database.RegimeBand,
	windowKind string,
) template.HTML {
	if len(rawWindows) == 0 {
		return ""
	}
	isWeekly := windowKind == "weekly"
	useUSD := false
	for _, w := range rawWindows {
		if w.HasAPIUSD && w.ImpliedFull5hUSD > 0 {
			useUSD = true
			break
		}
	}
	type plotPoint struct {
		win database.LimitWindowPoint
		val float64
	}
	var pts []plotPoint
	unpricedOmitted := 0
	for _, w := range rawWindows {
		if useUSD {
			if w.HasAPIUSD && w.ImpliedFull5hUSD > 0 {
				pts = append(pts, plotPoint{win: w, val: w.ImpliedFull5hUSD})
			} else {
				unpricedOmitted++
			}
		} else if w.ImpliedFull5hTokens > 0 {
			pts = append(pts, plotPoint{win: w, val: float64(w.ImpliedFull5hTokens)})
		}
	}
	if len(pts) == 0 {
		return ""
	}

	const (
		width    = 960.0
		height   = 236.0
		padL     = 54.0
		padR     = 162.0
		padT     = 18.0
		padB     = 30.0
		axisFont = 9.0
		endFont  = 8.5
		minGap   = 13.0
	)
	plotW := width - padL - padR
	plotH := height - padT - padB
	plotRight := width - padR
	baselineY := padT + plotH

	unit := "$"
	winSuffix := "5h"
	chartTitle := "Implied 5-hour API-equivalent allowance over time"
	if isWeekly {
		winSuffix = "7d"
		chartTitle = "Implied 7-day weekly API-equivalent allowance over time"
	}
	if !useUSD {
		unit = "tokens"
		if isWeekly {
			chartTitle = "Implied 7-day weekly token allowance over time"
		} else {
			chartTitle = "Implied 5-hour token allowance over time"
		}
	}

	minT := pts[0].win.Timestamp.Unix()
	maxT := minT
	maxVal := 0.0
	seenProvOrder := make([]string, 0, len(providers))
	seenProv := make(map[string]bool)
	for _, p := range pts {
		ts := p.win.Timestamp.Unix()
		if ts < minT {
			minT = ts
		}
		if ts > maxT {
			maxT = ts
		}
		if p.val > maxVal {
			maxVal = p.val
		}
		if !seenProv[p.win.Provider] {
			seenProv[p.win.Provider] = true
			seenProvOrder = append(seenProvOrder, p.win.Provider)
		}
	}
	provMedians := make(map[string]float64)
	for _, ps := range providers {
		if !seenProv[ps.Provider] {
			continue
		}
		if isWeekly {
			if useUSD && ps.HasWeeklyAPIUSD && ps.MedianWeeklyAPIUSD > 0 {
				provMedians[ps.Provider] = ps.MedianWeeklyAPIUSD
				if ps.MedianWeeklyAPIUSD > maxVal {
					maxVal = ps.MedianWeeklyAPIUSD
				}
			}
		} else {
			if useUSD && ps.Has5hAPIUSD && ps.Median5hAPIUSD > 0 {
				provMedians[ps.Provider] = ps.Median5hAPIUSD
				if ps.Median5hAPIUSD > maxVal {
					maxVal = ps.Median5hAPIUSD
				}
			} else if !useUSD && ps.Median5hTokens > 0 {
				v := float64(ps.Median5hTokens)
				provMedians[ps.Provider] = v
				if v > maxVal {
					maxVal = v
				}
			}
		}
	}
	if maxVal <= 0 {
		maxVal = 10
	}
	maxVal *= 1.16

	xFor := func(ts int64) float64 {
		if maxT <= minT {
			return padL + plotW/2
		}
		inset := 12.0
		usable := plotW - 2*inset
		if usable <= 0 {
			usable = plotW
			inset = 0
		}
		frac := float64(ts-minT) / float64(maxT-minT)
		if frac < 0 {
			frac = 0
		}
		if frac > 1 {
			frac = 1
		}
		return padL + inset + frac*usable
	}
	yFor := func(v float64) float64 {
		ratio := v / maxVal
		if ratio < 0 {
			ratio = 0
		}
		if ratio > 1 {
			ratio = 1
		}
		return padT + plotH*(1-ratio)
	}

	var b strings.Builder
	defaultHint := "Hover or focus any " + winSuffix + " window dot to inspect API equivalent, tokens, and quota details"
	fmt.Fprintf(&b, `<div class="viz-chart viz-rl-timeline" data-rl-timeline="1" data-rl-hint="%s">`, template.HTMLEscapeString(defaultHint))

	// Legend bar: providers + full hit vs scaled partial + median + regime band note
	b.WriteString(`<div class="viz-legend-bar"><div class="viz-legend" aria-label="Allowance timeline legend">`)
	for _, prov := range seenProvOrder {
		fmt.Fprintf(&b, `<span class="viz-legend-item"><i class="viz-swatch" style="background:%s" aria-hidden="true"></i>%s</span>`,
			rateLimitProviderColor(prov), template.HTMLEscapeString(providerDisplayLabel(prov)))
	}
	b.WriteString(`<span class="viz-legend-sep" aria-hidden="true">·</span>`)
	fmt.Fprintf(&b, `<span class="viz-legend-item"><i class="rl-swatch-dot solid" aria-hidden="true"></i>Full %s hit</span>`, winSuffix)
	b.WriteString(`<span class="viz-legend-item"><i class="rl-swatch-dot hollow" aria-hidden="true"></i>Scaled window</span>`)
	b.WriteString(`<span class="viz-legend-item"><i class="rl-swatch-dash" aria-hidden="true"></i>Median</span>`)
	hasVisibleBand := false
	for _, band := range regimeBands {
		if band.EndUnix >= minT && band.StartUnix <= maxT {
			hasVisibleBand = true
			break
		}
	}
	if hasVisibleBand {
		b.WriteString(`<span class="viz-legend-item"><i class="rl-swatch-band" aria-hidden="true"></i>Weekly-only quota (no 5h limit)</span>`)
	}
	if unpricedOmitted > 0 {
		fmt.Fprintf(&b, `<span class="viz-legend-note">%d unpriced omitted</span>`, unpricedOmitted)
	}
	b.WriteString(`</div></div>`)

	fmt.Fprintf(&b, `<svg class="viz-svg" viewBox="0 0 %.0f %.0f" role="group" aria-label="%s">`, width, height, template.HTMLEscapeString(chartTitle))

	// Shaded vertical bands for weekly-only quota regimes (e.g. Jul 12 – Aug 17)
	if maxT > minT {
		for _, band := range regimeBands {
			if band.EndUnix < minT || band.StartUnix > maxT {
				continue
			}
			sT := band.StartUnix
			if sT < minT {
				sT = minT
			}
			eT := band.EndUnix
			if eT > maxT {
				eT = maxT
			}
			x1 := xFor(sT)
			x2 := xFor(eT)
			bw := x2 - x1
			if bw < 6 {
				continue
			}
			tip := fmt.Sprintf("%s: %s – %s · %s (switch to Weekly 7d view)",
				providerDisplayLabel(band.Provider), band.StartLabel, band.EndLabel, band.Label)
			fmt.Fprintf(&b, `<rect x="%.1f" y="%.1f" width="%.1f" height="%.1f" fill="rgba(155,187,160,0.06)" stroke="rgba(155,187,160,0.22)" stroke-width="1" stroke-dasharray="3 3"><title>%s</title></rect>`,
				x1, padT, bw, plotH, template.HTMLEscapeString(tip))
			if bw >= 110 {
				lbl := fmt.Sprintf("Weekly-only · %s–%s", band.StartLabel, band.EndLabel)
				fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" text-anchor="middle" fill="#858b80" font-size="8" font-family="ui-monospace,SFMono-Regular,Menlo,monospace">%s</text>`,
					(x1+x2)/2, padT+12, template.HTMLEscapeString(lbl))
			}
		}
	}

	// Horizontal gridlines & Y labels
	for step := 0; step <= 4; step++ {
		frac := float64(step) / 4.0
		val := frac * maxVal
		y := padT + plotH*(1-frac)
		stroke := "#262b24"
		dash := ` stroke-dasharray="3 3"`
		if step == 0 {
			stroke = "#30352d"
			dash = ""
		}
		fmt.Fprintf(&b, `<line x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f" stroke="%s" stroke-width="1"%s/>`,
			padL, y, plotRight, y, stroke, dash)
		fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" text-anchor="end" fill="#858b80" font-size="%.1f" font-family="ui-monospace,SFMono-Regular,Menlo,monospace">%s</text>`,
			padL-8, y+3, axisFont, template.HTMLEscapeString(formatChartValue(val, unit)))
	}

	// Chronological X-axis ticks
	if maxT <= minT {
		lbl := pts[0].win.Date
		if len(pts[0].win.Label) > 0 {
			lbl = pts[0].win.Label
		}
		fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" text-anchor="middle" fill="#a2a69b" font-size="%.1f" font-family="ui-monospace,SFMono-Regular,Menlo,monospace">%s</text>`,
			padL+plotW/2, height-9, axisFont, template.HTMLEscapeString(lbl))
	} else {
		const tickCount = 5
		for i := 0; i < tickCount; i++ {
			frac := float64(i) / float64(tickCount-1)
			tSec := minT + int64(math.Round(frac*float64(maxT-minT)))
			x := xFor(tSec)
			anchor := "middle"
			if i == 0 {
				anchor = "start"
			} else if i == tickCount-1 {
				anchor = "end"
			}
			tickLbl := time.Unix(tSec, 0).In(pts[0].win.Timestamp.Location()).Format("Jan 2")
			if maxT-minT < 48*3600 {
				tickLbl = time.Unix(tSec, 0).In(pts[0].win.Timestamp.Location()).Format("Jan 2 15:04")
			}
			fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" text-anchor="%s" fill="#a2a69b" font-size="%.1f" font-family="ui-monospace,SFMono-Regular,Menlo,monospace">%s</text>`,
				x, height-9, anchor, axisFont, template.HTMLEscapeString(tickLbl))
		}
	}

	// Hover crosshair
	fmt.Fprintf(&b, `<line class="viz-crosshair" x1="0" y1="%.1f" x2="0" y2="%.1f" stroke="#485044" stroke-width="1" stroke-dasharray="3 2" visibility="hidden"/>`, padT, baselineY)

	// Per-provider median reference lines with right-margin label collision avoidance
	type medLabel struct {
		prov  string
		val   float64
		rawY  float64
		y     float64
		color string
	}
	var medLabels []medLabel
	for _, prov := range seenProvOrder {
		if med, ok := provMedians[prov]; ok && med > 0 {
			ry := yFor(med)
			medLabels = append(medLabels, medLabel{
				prov:  prov,
				val:   med,
				rawY:  ry,
				y:     ry,
				color: rateLimitProviderColor(prov),
			})
		}
	}
	sort.Slice(medLabels, func(i, j int) bool { return medLabels[i].rawY < medLabels[j].rawY })
	topLimit := padT + 7.0
	botLimit := baselineY - 3.0
	if len(medLabels) > 0 {
		if medLabels[0].y < topLimit {
			medLabels[0].y = topLimit
		}
		for i := 1; i < len(medLabels); i++ {
			if medLabels[i].y < medLabels[i-1].y+minGap {
				medLabels[i].y = medLabels[i-1].y + minGap
			}
		}
		if last := &medLabels[len(medLabels)-1]; last.y > botLimit {
			last.y = botLimit
			for i := len(medLabels) - 2; i >= 0; i-- {
				if medLabels[i].y > medLabels[i+1].y-minGap {
					medLabels[i].y = medLabels[i+1].y - minGap
				}
			}
		}
		for _, ml := range medLabels {
			fmt.Fprintf(&b, `<line x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f" stroke="%s" stroke-opacity="0.45" stroke-width="1.2" stroke-dasharray="5 4"/>`,
				padL, ml.rawY, plotRight, ml.rawY, ml.color)
			txt := fmt.Sprintf("%s med %s", shortSeriesLabel(providerDisplayLabel(ml.prov), 10), formatChartValue(ml.val, unit))
			fmt.Fprintf(&b, `<text class="viz-end-label" x="%.1f" y="%.1f" fill="%s" font-size="%.1f" font-weight="600" font-family="ui-monospace,SFMono-Regular,Menlo,monospace">%s</text>`,
				plotRight+8, ml.y+3, ml.color, endFont, template.HTMLEscapeString(txt))
		}
	}

	// Connecting trajectory polylines per provider, breaking cleanly across long inactivity/regime gaps
	maxBridgeGap := 10 * 24 * time.Hour
	if isWeekly {
		maxBridgeGap = 21 * 24 * time.Hour
	}
	for _, prov := range seenProvOrder {
		var segCoords []string
		var prevTS time.Time
		flushSeg := func() {
			if len(segCoords) >= 2 {
				fmt.Fprintf(&b, `<polyline class="viz-line-path" pathLength="100" fill="none" stroke="%s" stroke-opacity="0.45" stroke-width="1.6" stroke-linejoin="round" stroke-linecap="round" points="%s"/>`,
					rateLimitProviderColor(prov), strings.Join(segCoords, " "))
			}
			segCoords = segCoords[:0]
		}
		for _, p := range pts {
			if p.win.Provider != prov {
				continue
			}
			if !prevTS.IsZero() && p.win.Timestamp.Sub(prevTS) > maxBridgeGap {
				flushSeg()
			}
			segCoords = append(segCoords, fmt.Sprintf("%.1f,%.1f", xFor(p.win.Timestamp.Unix()), yFor(p.val)))
			prevTS = p.win.Timestamp
		}
		flushSeg()
	}

	// Plotted window dots + focusable hit targets
	for i, p := range pts {
		w := p.win
		cx := xFor(w.Timestamp.Unix())
		cy := yFor(p.val)
		color := rateLimitProviderColor(w.Provider)

		var parts []string
		parts = append(parts, w.Label)
		parts = append(parts, providerDisplayLabel(w.Provider))
		if useUSD {
			parts = append(parts, fmt.Sprintf("%s / %s", formatChartValue(w.ImpliedFull5hUSD, "$"), winSuffix))
		}
		if w.ImpliedFull5hTokens > 0 {
			parts = append(parts, fmt.Sprintf("%s tok/%s", compact(w.ImpliedFull5hTokens), winSuffix))
		}
		if w.IsFullHit {
			parts = append(parts, fmt.Sprintf("%.0f%% observed (full hit)", w.DeltaPrimaryPct))
		} else {
			parts = append(parts, fmt.Sprintf("%.0f%% observed (scaled)", w.DeltaPrimaryPct))
		}
		if !isWeekly && w.HasWeeklyShare && w.WeeklySharePct > 0 {
			parts = append(parts, fmt.Sprintf("%.1f%% of weekly", w.WeeklySharePct))
		}
		if w.PrimaryModel != "" {
			parts = append(parts, w.PrimaryModel)
		}
		detail := strings.Join(parts, " · ")

		if w.IsFullHit {
			fmt.Fprintf(&b, `<circle class="viz-dot rl-dot-solid" style="--i:%d" cx="%.1f" cy="%.1f" r="4.5" fill="%s" stroke="#11130f" stroke-width="1.4"/>`,
				i, cx, cy, color)
		} else {
			fmt.Fprintf(&b, `<circle class="viz-dot rl-dot-hollow" style="--i:%d" cx="%.1f" cy="%.1f" r="4.0" fill="#11130f" stroke="%s" stroke-width="1.9"/>`,
				i, cx, cy, color)
		}
		fmt.Fprintf(&b, `<circle class="rl-hit-dot" cx="%.1f" cy="%.1f" r="10" fill="transparent" role="button" tabindex="0" data-x="%.1f" data-detail="%s" aria-label="%s"><title>%s</title></circle>`,
			cx, cy, cx, template.HTMLEscapeString(detail), template.HTMLEscapeString(detail), template.HTMLEscapeString(detail))
	}

	b.WriteString(`</svg>`)
	fmt.Fprintf(&b, `<div class="viz-readout" data-rl-readout aria-live="polite"><span class="viz-readout-hint">%s</span></div>`, template.HTMLEscapeString(defaultHint))

	// Accessible screen-reader data table
	b.WriteString(`<div class="sr-only"><table><caption>` + template.HTMLEscapeString(chartTitle) + `</caption><thead><tr><th scope="col">Window</th><th scope="col">Provider</th><th scope="col">Implied ` + winSuffix + `</th><th scope="col">Observed %</th><th scope="col">Weekly share</th><th scope="col">Primary model</th></tr></thead><tbody>`)
	for _, p := range pts {
		w := p.win
		wk := "—"
		if !isWeekly && w.HasWeeklyShare && w.WeeklySharePct > 0 {
			wk = fmt.Sprintf("%.1f%%", w.WeeklySharePct)
		}
		mdl := w.PrimaryModel
		if mdl == "" {
			mdl = "—"
		}
		fmt.Fprintf(&b, `<tr><th scope="row">%s</th><td>%s</td><td>%s</td><td>%.0f%%</td><td>%s</td><td>%s</td></tr>`,
			template.HTMLEscapeString(w.Label),
			template.HTMLEscapeString(providerDisplayLabel(w.Provider)),
			template.HTMLEscapeString(formatChartValue(p.val, unit)),
			w.DeltaPrimaryPct,
			template.HTMLEscapeString(wk),
			template.HTMLEscapeString(mdl))
	}
	b.WriteString(`</tbody></table></div></div>`)
	return template.HTML(b.String())
}

// renderRateLimitWeeklyShareHTML plots how much of the 7-day weekly quota each
// full 5-hour exhaustion consumes over time (% of weekly per 100% 5h burst),
// with per-provider median reference lines (including Anthropic's reconstructed
// 5h/weekly ratio) and weekly-only regime shading.
func renderRateLimitWeeklyShareHTML(rl *database.RateLimitForensics) template.HTML {
	if rl == nil {
		return ""
	}
	var pts []database.LimitWindowPoint
	for _, w := range rl.Windows {
		if w.HasWeeklyShare && w.WeeklySharePct > 0 {
			pts = append(pts, w)
		}
	}
	var refProvs []database.ProviderLimitSummary
	for _, ps := range rl.Providers {
		if ps.HasWeeklyShare && ps.WeeklySharePer5hPct > 0 {
			refProvs = append(refProvs, ps)
		}
	}
	if len(pts) == 0 && len(refProvs) == 0 {
		return ""
	}

	const (
		width    = 960.0
		height   = 212.0
		padL     = 48.0
		padR     = 176.0
		padT     = 18.0
		padB     = 30.0
		axisFont = 9.0
		endFont  = 8.5
		minGap   = 13.0
	)
	plotW := width - padL - padR
	plotH := height - padT - padB
	plotRight := width - padR
	baselineY := padT + plotH

	// Determine chronological span from plotted points (or fallback to all 5h windows).
	var minT, maxT int64
	if len(pts) > 0 {
		minT = pts[0].Timestamp.Unix()
		maxT = minT
		for _, w := range pts {
			ts := w.Timestamp.Unix()
			if ts < minT {
				minT = ts
			}
			if ts > maxT {
				maxT = ts
			}
		}
	} else if len(rl.Windows) > 0 {
		minT = rl.Windows[0].Timestamp.Unix()
		maxT = rl.Windows[len(rl.Windows)-1].Timestamp.Unix()
	}

	maxVal := 25.0
	for _, w := range pts {
		if w.WeeklySharePct > maxVal {
			maxVal = w.WeeklySharePct
		}
	}
	for _, ps := range refProvs {
		if ps.WeeklySharePer5hPct > maxVal {
			maxVal = ps.WeeklySharePer5hPct
		}
	}
	maxVal = math.Min(100.0, math.Ceil((maxVal*1.18)/5.0)*5.0)
	if maxVal < 20.0 {
		maxVal = 20.0
	}

	xFor := func(ts int64) float64 {
		if maxT <= minT {
			return padL + plotW/2
		}
		inset := 12.0
		usable := plotW - 2*inset
		if usable <= 0 {
			usable = plotW
			inset = 0
		}
		frac := float64(ts-minT) / float64(maxT-minT)
		if frac < 0 {
			frac = 0
		}
		if frac > 1 {
			frac = 1
		}
		return padL + inset + frac*usable
	}
	yFor := func(v float64) float64 {
		ratio := v / maxVal
		if ratio < 0 {
			ratio = 0
		}
		if ratio > 1 {
			ratio = 1
		}
		return padT + plotH*(1-ratio)
	}

	var b strings.Builder
	defaultHint := "Hover or focus any 5h dot to inspect weekly quota share, Δ5h → Δ7d, and implied bursts/wk"
	fmt.Fprintf(&b, `<div class="viz-chart viz-rl-timeline" data-rl-timeline="1" data-rl-hint="%s">`, template.HTMLEscapeString(defaultHint))

	// Legend bar
	b.WriteString(`<div class="viz-legend-bar"><div class="viz-legend" aria-label="Weekly share per 5h exhaustion legend">`)
	seenLegend := make(map[string]bool)
	for _, w := range pts {
		if !seenLegend[w.Provider] {
			seenLegend[w.Provider] = true
			fmt.Fprintf(&b, `<span class="viz-legend-item"><i class="viz-swatch" style="background:%s" aria-hidden="true"></i>%s</span>`,
				rateLimitProviderColor(w.Provider), template.HTMLEscapeString(providerDisplayLabel(w.Provider)))
		}
	}
	for _, ps := range refProvs {
		if !seenLegend[ps.Provider] {
			seenLegend[ps.Provider] = true
			fmt.Fprintf(&b, `<span class="viz-legend-item"><i class="viz-swatch" style="background:%s" aria-hidden="true"></i>%s (5h/7d ratio)</span>`,
				rateLimitProviderColor(ps.Provider), template.HTMLEscapeString(providerDisplayLabel(ps.Provider)))
		}
	}
	b.WriteString(`<span class="viz-legend-sep" aria-hidden="true">·</span>`)
	b.WriteString(`<span class="viz-legend-item"><i class="rl-swatch-dot solid" aria-hidden="true"></i>Full 5h hit</span>`)
	b.WriteString(`<span class="viz-legend-item"><i class="rl-swatch-dot hollow" aria-hidden="true"></i>Scaled 5h window</span>`)
	b.WriteString(`<span class="viz-legend-item"><i class="rl-swatch-dash" aria-hidden="true"></i>Median / ratio</span>`)
	b.WriteString(`</div></div>`)

	chartTitle := "Weekly quota share consumed per full 5-hour exhaustion"
	fmt.Fprintf(&b, `<svg class="viz-svg" viewBox="0 0 %.0f %.0f" role="group" aria-label="%s">`, width, height, template.HTMLEscapeString(chartTitle))

	// Weekly-only regime bands
	if maxT > minT {
		for _, band := range rl.WeeklyOnlySpans {
			if band.EndUnix < minT || band.StartUnix > maxT {
				continue
			}
			sT := band.StartUnix
			if sT < minT {
				sT = minT
			}
			eT := band.EndUnix
			if eT > maxT {
				eT = maxT
			}
			x1 := xFor(sT)
			x2 := xFor(eT)
			bw := x2 - x1
			if bw < 6 {
				continue
			}
			fmt.Fprintf(&b, `<rect x="%.1f" y="%.1f" width="%.1f" height="%.1f" fill="rgba(155,187,160,0.06)" stroke="rgba(155,187,160,0.22)" stroke-width="1" stroke-dasharray="3 3"><title>%s: %s – %s · %s</title></rect>`,
				x1, padT, bw, plotH, template.HTMLEscapeString(providerDisplayLabel(band.Provider)),
				template.HTMLEscapeString(band.StartLabel), template.HTMLEscapeString(band.EndLabel), template.HTMLEscapeString(band.Label))
			if bw >= 110 {
				lbl := fmt.Sprintf("Weekly-only · %s–%s", band.StartLabel, band.EndLabel)
				fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" text-anchor="middle" fill="#858b80" font-size="8" font-family="ui-monospace,SFMono-Regular,Menlo,monospace">%s</text>`,
					(x1+x2)/2, padT+12, template.HTMLEscapeString(lbl))
			}
		}
	}

	// Horizontal gridlines & Y ticks
	for step := 0; step <= 4; step++ {
		frac := float64(step) / 4.0
		val := frac * maxVal
		y := padT + plotH*(1-frac)
		stroke := "#262b24"
		dash := ` stroke-dasharray="3 3"`
		if step == 0 {
			stroke = "#30352d"
			dash = ""
		}
		fmt.Fprintf(&b, `<line x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f" stroke="%s" stroke-width="1"%s/>`,
			padL, y, plotRight, y, stroke, dash)
		fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" text-anchor="end" fill="#858b80" font-size="%.1f" font-family="ui-monospace,SFMono-Regular,Menlo,monospace">%.0f%%</text>`,
			padL-8, y+3, axisFont, val)
	}

	// Chronological X ticks
	if maxT > minT {
		const tickCount = 5
		loc := time.UTC
		if len(pts) > 0 {
			loc = pts[0].Timestamp.Location()
		} else if len(rl.Windows) > 0 {
			loc = rl.Windows[0].Timestamp.Location()
		}
		for i := 0; i < tickCount; i++ {
			frac := float64(i) / float64(tickCount-1)
			tSec := minT + int64(math.Round(frac*float64(maxT-minT)))
			x := xFor(tSec)
			anchor := "middle"
			if i == 0 {
				anchor = "start"
			} else if i == tickCount-1 {
				anchor = "end"
			}
			tickLbl := time.Unix(tSec, 0).In(loc).Format("Jan 2")
			if maxT-minT < 48*3600 {
				tickLbl = time.Unix(tSec, 0).In(loc).Format("Jan 2 15:04")
			}
			fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" text-anchor="%s" fill="#a2a69b" font-size="%.1f" font-family="ui-monospace,SFMono-Regular,Menlo,monospace">%s</text>`,
				x, height-9, anchor, axisFont, template.HTMLEscapeString(tickLbl))
		}
	} else if len(pts) == 1 {
		fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" text-anchor="middle" fill="#a2a69b" font-size="%.1f" font-family="ui-monospace,SFMono-Regular,Menlo,monospace">%s</text>`,
			padL+plotW/2, height-9, axisFont, template.HTMLEscapeString(pts[0].Label))
	}

	// Hover crosshair
	fmt.Fprintf(&b, `<line class="viz-crosshair" x1="0" y1="%.1f" x2="0" y2="%.1f" stroke="#485044" stroke-width="1" stroke-dasharray="3 2" visibility="hidden"/>`, padT, baselineY)

	// Per-provider horizontal median / ratio reference lines with right-margin collision avoidance
	type refLabel struct {
		prov   string
		val    float64
		bursts float64
		rawY   float64
		y      float64
		color  string
	}
	var refs []refLabel
	for _, ps := range refProvs {
		ry := yFor(ps.WeeklySharePer5hPct)
		refs = append(refs, refLabel{
			prov:   ps.Provider,
			val:    ps.WeeklySharePer5hPct,
			bursts: ps.BurstsPerWeek,
			rawY:   ry,
			y:      ry,
			color:  rateLimitProviderColor(ps.Provider),
		})
	}
	sort.Slice(refs, func(i, j int) bool { return refs[i].rawY < refs[j].rawY })
	topLimit := padT + 7.0
	botLimit := baselineY - 3.0
	if len(refs) > 0 {
		if refs[0].y < topLimit {
			refs[0].y = topLimit
		}
		for i := 1; i < len(refs); i++ {
			if refs[i].y < refs[i-1].y+minGap {
				refs[i].y = refs[i-1].y + minGap
			}
		}
		if last := &refs[len(refs)-1]; last.y > botLimit {
			last.y = botLimit
			for i := len(refs) - 2; i >= 0; i-- {
				if refs[i].y > refs[i+1].y-minGap {
					refs[i].y = refs[i+1].y - minGap
				}
			}
		}
		for _, rf := range refs {
			fmt.Fprintf(&b, `<line x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f" stroke="%s" stroke-opacity="0.5" stroke-width="1.3" stroke-dasharray="5 4"/>`,
				padL, rf.rawY, plotRight, rf.rawY, rf.color)
			txt := fmt.Sprintf("%s %.1f%% (~%.1f/wk)", shortSeriesLabel(providerDisplayLabel(rf.prov), 9), rf.val, rf.bursts)
			fmt.Fprintf(&b, `<text class="viz-end-label" x="%.1f" y="%.1f" fill="%s" font-size="%.1f" font-weight="600" font-family="ui-monospace,SFMono-Regular,Menlo,monospace">%s</text>`,
				plotRight+8, rf.y+3, rf.color, endFont, template.HTMLEscapeString(txt))
		}
	}

	// Connecting polylines per provider, broken across >10-day gaps
	seenProvs := make([]string, 0, 2)
	provSeen := make(map[string]bool)
	for _, w := range pts {
		if !provSeen[w.Provider] {
			provSeen[w.Provider] = true
			seenProvs = append(seenProvs, w.Provider)
		}
	}
	for _, prov := range seenProvs {
		var segCoords []string
		var prevTS time.Time
		flushSeg := func() {
			if len(segCoords) >= 2 {
				fmt.Fprintf(&b, `<polyline class="viz-line-path" pathLength="100" fill="none" stroke="%s" stroke-opacity="0.45" stroke-width="1.6" stroke-linejoin="round" stroke-linecap="round" points="%s"/>`,
					rateLimitProviderColor(prov), strings.Join(segCoords, " "))
			}
			segCoords = segCoords[:0]
		}
		for _, w := range pts {
			if w.Provider != prov {
				continue
			}
			if !prevTS.IsZero() && w.Timestamp.Sub(prevTS) > 10*24*time.Hour {
				flushSeg()
			}
			segCoords = append(segCoords, fmt.Sprintf("%.1f,%.1f", xFor(w.Timestamp.Unix()), yFor(w.WeeklySharePct)))
			prevTS = w.Timestamp
		}
		flushSeg()
	}

	// Plotted dots + accessible hit targets
	for i, w := range pts {
		cx := xFor(w.Timestamp.Unix())
		cy := yFor(w.WeeklySharePct)
		color := rateLimitProviderColor(w.Provider)
		bursts := 0.0
		if w.WeeklySharePct > 0 {
			bursts = 100.0 / w.WeeklySharePct
		}
		parts := []string{
			w.Label,
			providerDisplayLabel(w.Provider),
			fmt.Sprintf("%.1f%% of weekly (~%.1f bursts/wk)", w.WeeklySharePct, bursts),
			fmt.Sprintf("+%.0f%% 5h → +%.0f%% weekly", w.DeltaPrimaryPct, w.DeltaWeeklyPct),
		}
		if w.PrimaryModel != "" {
			parts = append(parts, w.PrimaryModel)
		}
		detail := strings.Join(parts, " · ")

		if w.IsFullHit {
			fmt.Fprintf(&b, `<circle class="viz-dot rl-dot-solid" style="--i:%d" cx="%.1f" cy="%.1f" r="4.5" fill="%s" stroke="#11130f" stroke-width="1.4"/>`,
				i, cx, cy, color)
		} else {
			fmt.Fprintf(&b, `<circle class="viz-dot rl-dot-hollow" style="--i:%d" cx="%.1f" cy="%.1f" r="4.0" fill="#11130f" stroke="%s" stroke-width="1.9"/>`,
				i, cx, cy, color)
		}
		fmt.Fprintf(&b, `<circle class="rl-hit-dot" cx="%.1f" cy="%.1f" r="10" fill="transparent" role="button" tabindex="0" data-x="%.1f" data-detail="%s" aria-label="%s"><title>%s</title></circle>`,
			cx, cy, cx, template.HTMLEscapeString(detail), template.HTMLEscapeString(detail), template.HTMLEscapeString(detail))
	}

	b.WriteString(`</svg>`)
	fmt.Fprintf(&b, `<div class="viz-readout" data-rl-readout aria-live="polite"><span class="viz-readout-hint">%s</span></div>`, template.HTMLEscapeString(defaultHint))

	// Accessible sr-only data table
	b.WriteString(`<div class="sr-only"><table><caption>` + template.HTMLEscapeString(chartTitle) + `</caption><thead><tr><th scope="col">Window</th><th scope="col">Provider</th><th scope="col">Weekly share per 5h</th><th scope="col">Bursts per week</th><th scope="col">Primary model</th></tr></thead><tbody>`)
	for _, w := range pts {
		bursts := 0.0
		if w.WeeklySharePct > 0 {
			bursts = 100.0 / w.WeeklySharePct
		}
		mdl := w.PrimaryModel
		if mdl == "" {
			mdl = "—"
		}
		fmt.Fprintf(&b, `<tr><th scope="row">%s</th><td>%s</td><td>%.1f%%</td><td>%.1f</td><td>%s</td></tr>`,
			template.HTMLEscapeString(w.Label),
			template.HTMLEscapeString(providerDisplayLabel(w.Provider)),
			w.WeeklySharePct, bursts,
			template.HTMLEscapeString(mdl))
	}
	b.WriteString(`</tbody></table></div></div>`)
	return template.HTML(b.String())
}

// renderHourlySparklineHTML renders a compact 24-hour local hourly activity bar
// sparkline SVG with accessible aria-label, <title>, and sr-only summary.
func renderHourlySparklineHTML(points []database.HourlyUsagePoint) template.HTML {
	if len(points) == 0 {
		return ""
	}
	var totalTokens, totalTasks, maxTokens int64
	var totalUSD float64
	var hasCost bool
	peakIdx := -1
	for i, pt := range points {
		totalTokens += pt.Tokens
		totalTasks += pt.Tasks
		if pt.HasCost {
			hasCost = true
			totalUSD += pt.APIUSD
		}
		if pt.Tokens > maxTokens {
			maxTokens = pt.Tokens
			peakIdx = i
		}
	}

	if maxTokens == 0 && totalTasks == 0 {
		return template.HTML(`<div class="util-spark util-spark-empty"><div class="util-spark-head"><span class="util-spark-title">24h hourly activity</span><span class="util-spark-meta">No 24h activity</span></div></div>`)
	}

	const (
		width  = 360.0
		height = 52.0
		padL   = 2.0
		padR   = 2.0
		padT   = 4.0
		padB   = 12.0
	)
	plotW := width - padL - padR
	plotH := height - padT - padB
	baseY := padT + plotH
	step := plotW / float64(len(points))
	barW := math.Max(4.0, step-3.0)

	totalSummary := fmt.Sprintf("%s tok (24h)", compact(totalTokens))
	if hasCost {
		totalSummary += " · " + money(totalUSD)
	}
	ariaLabel := fmt.Sprintf("24-hour hourly usage activity: %s across %d hours", totalSummary, len(points))
	if peakIdx >= 0 && maxTokens > 0 {
		ariaLabel += fmt.Sprintf(", peak %s at %s", compact(maxTokens), points[peakIdx].HourLabel)
	}

	var b strings.Builder
	b.WriteString(`<div class="util-spark">`)
	b.WriteString(`<div class="util-spark-head"><span class="util-spark-title">24h hourly activity</span>`)
	fmt.Fprintf(&b, `<span class="util-spark-meta">%s</span></div>`, template.HTMLEscapeString(totalSummary))
	fmt.Fprintf(&b, `<svg class="util-spark-svg" viewBox="0 0 %.0f %.0f" role="img" aria-label="%s"><title>%s</title>`,
		width, height, template.HTMLEscapeString(ariaLabel), template.HTMLEscapeString(ariaLabel))
	fmt.Fprintf(&b, `<line x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f" stroke="#30352d" stroke-width="1"/>`,
		padL, baseY, width-padR, baseY)

	for i, pt := range points {
		x := padL + float64(i)*step + (step-barW)/2.0
		h := 2.0
		fill := "#262b24"
		if maxTokens > 0 && pt.Tokens > 0 {
			h = math.Max(3.0, (float64(pt.Tokens)/float64(maxTokens))*plotH)
			if i == peakIdx {
				fill = "#d2a477"
			} else {
				fill = "#9bbba0"
			}
		}
		y := baseY - h
		tip := fmt.Sprintf("%s · %s tok", pt.HourLabel, compact(pt.Tokens))
		if pt.HasCost {
			tip += " · " + money(pt.APIUSD)
		}
		if pt.Tasks > 0 {
			tip += fmt.Sprintf(" · %d task", pt.Tasks)
			if pt.Tasks != 1 {
				tip += "s"
			}
		}
		fmt.Fprintf(&b, `<rect x="%.1f" y="%.1f" width="%.1f" height="%.1f" rx="1" fill="%s"><title>%s</title></rect>`,
			x, y, barW, h, fill, template.HTMLEscapeString(tip))
	}

	tickIndices := []int{0}
	if len(points) > 2 {
		tickIndices = append(tickIndices, len(points)/2)
	}
	if len(points) > 1 {
		tickIndices = append(tickIndices, len(points)-1)
	}
	for idxPos, ptIdx := range tickIndices {
		anchor := "middle"
		x := padL + (float64(ptIdx)+0.5)*step
		if idxPos == 0 {
			anchor = "start"
			x = padL
		} else if idxPos == len(tickIndices)-1 {
			anchor = "end"
			x = width - padR
		}
		fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" text-anchor="%s" fill="#a5ad9c" font-size="8" font-family="ui-monospace,SFMono-Regular,Menlo,monospace">%s</text>`,
			x, height-1.5, anchor, template.HTMLEscapeString(points[ptIdx].HourLabel))
	}
	b.WriteString(`</svg>`)
	fmt.Fprintf(&b, `<span class="sr-only">%s</span>`, template.HTMLEscapeString(ariaLabel))
	b.WriteString(`</div>`)
	return template.HTML(b.String())
}

// renderWeeklyUtilizationChartHTML renders a cross-subscription weekly quota
// utilization % line chart (up to 12 most recent weeks) with a 100% ceiling
// guide, clean legend, role="img", aria-label, <title>, and sr-only table.
func renderWeeklyUtilizationChartHTML(items []database.SubscriptionUtilization) template.HTML {
	type weekAxis struct {
		start string
		label string
	}
	weekMap := make(map[string]string)
	type subSeries struct {
		label string
		color string
		byWk  map[string]float64
	}
	palette := []string{"#9bbba0", "#d2a477", "#7fa7c5", "#a995d3", "#d88b7e"}

	var series []subSeries
	for _, item := range items {
		byWk := make(map[string]float64)
		for _, w := range item.Weeks {
			if w.HasWeeklyPct {
				byWk[w.WeekStart] = w.WeeklyUsedPct
				weekMap[w.WeekStart] = w.WeekLabel
			}
		}
		if len(byWk) == 0 {
			continue
		}
		color := palette[len(series)%len(palette)]
		series = append(series, subSeries{
			label: item.Label,
			color: color,
			byWk:  byWk,
		})
	}
	if len(series) == 0 || len(weekMap) == 0 {
		return ""
	}

	weeks := make([]weekAxis, 0, len(weekMap))
	for start, label := range weekMap {
		weeks = append(weeks, weekAxis{start: start, label: label})
	}
	sort.Slice(weeks, func(i, j int) bool { return weeks[i].start < weeks[j].start })
	if len(weeks) > 12 {
		weeks = weeks[len(weeks)-12:]
	}

	maxVal := 100.0
	for _, s := range series {
		for _, w := range weeks {
			if v, ok := s.byWk[w.start]; ok && v > maxVal {
				maxVal = math.Ceil(v/10.0) * 10.0
			}
		}
	}

	const (
		width    = 960.0
		height   = 196.0
		padL     = 44.0
		padR     = 24.0
		padT     = 16.0
		padB     = 28.0
		axisFont = 9.0
	)
	plotW := width - padL - padR
	plotH := height - padT - padB
	plotRight := width - padR
	baselineY := padT + plotH

	xFor := func(i int) float64 {
		if len(weeks) <= 1 {
			return padL + plotW/2
		}
		return padL + (float64(i)/float64(len(weeks)-1))*plotW
	}
	yFor := func(v float64) float64 {
		ratio := v / maxVal
		if ratio < 0 {
			ratio = 0
		}
		if ratio > 1 {
			ratio = 1
		}
		return padT + plotH*(1-ratio)
	}

	var b strings.Builder
	b.WriteString(`<div class="rl-subchart-block">`)
	b.WriteString(`<div class="rl-subchart-head"><span class="rl-subchart-title">Weekly quota utilization across subscriptions</span>`)
	fmt.Fprintf(&b, `<span class="rl-subchart-meta">Up to %d recent weeks · 100%% ceiling</span></div>`, len(weeks))

	b.WriteString(`<div class="viz-legend-bar"><div class="viz-legend" aria-label="Subscriptions plotted">`)
	for _, s := range series {
		fmt.Fprintf(&b, `<span class="viz-legend-item"><i class="viz-swatch" style="background:%s" aria-hidden="true"></i>%s</span>`,
			s.color, template.HTMLEscapeString(s.label))
	}
	b.WriteString(`<span class="viz-legend-sep" aria-hidden="true">·</span>`)
	b.WriteString(`<span class="viz-legend-item"><i class="rl-swatch-dash" aria-hidden="true"></i>100% ceiling</span>`)
	b.WriteString(`</div></div>`)

	chartTitle := fmt.Sprintf("Weekly quota utilization percentage across %d subscription(s) and %d week(s)", len(series), len(weeks))
	fmt.Fprintf(&b, `<svg class="viz-svg" viewBox="0 0 %.0f %.0f" role="img" aria-label="%s"><title>%s</title>`,
		width, height, template.HTMLEscapeString(chartTitle), template.HTMLEscapeString(chartTitle))

	// Gridlines & Y axis
	for _, pctTick := range []float64{0, 25, 50, 75, 100} {
		if pctTick > maxVal {
			continue
		}
		y := yFor(pctTick)
		stroke := "#262b24"
		dash := ` stroke-dasharray="3 3"`
		if pctTick == 0 {
			stroke = "#30352d"
			dash = ""
		} else if pctTick == 100 {
			stroke = "#d2a477"
			dash = ` stroke-dasharray="5 4"`
		}
		fmt.Fprintf(&b, `<line x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f" stroke="%s" stroke-opacity="0.7" stroke-width="1"%s/>`,
			padL, y, plotRight, y, stroke, dash)
		fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" text-anchor="end" fill="#a5ad9c" font-size="%.1f" font-family="ui-monospace,SFMono-Regular,Menlo,monospace">%.0f%%</text>`,
			padL-7, y+3, axisFont, pctTick)
	}

	// X axis week labels
	stepX := 1
	if len(weeks) > 6 {
		stepX = 2
	}
	for i, w := range weeks {
		if i%stepX != 0 && i != len(weeks)-1 {
			continue
		}
		x := xFor(i)
		anchor := "middle"
		if len(weeks) > 1 && i == 0 {
			anchor = "start"
		} else if len(weeks) > 1 && i == len(weeks)-1 {
			anchor = "end"
		}
		fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" text-anchor="%s" fill="#a5ad9c" font-size="%.1f" font-family="ui-monospace,SFMono-Regular,Menlo,monospace">%s</text>`,
			x, height-9, anchor, axisFont, template.HTMLEscapeString(w.label))
	}
	_ = baselineY

	// Series lines & dots
	for sIdx, s := range series {
		var segPts []string
		flush := func() {
			if len(segPts) >= 2 {
				fmt.Fprintf(&b, `<polyline class="viz-line-path" pathLength="100" fill="none" stroke="%s" stroke-width="2" stroke-linejoin="round" stroke-linecap="round" style="--s:%d" points="%s"/>`,
					s.color, sIdx, strings.Join(segPts, " "))
			}
			segPts = segPts[:0]
		}
		for i, w := range weeks {
			v, ok := s.byWk[w.start]
			if !ok {
				flush()
				continue
			}
			segPts = append(segPts, fmt.Sprintf("%.1f,%.1f", xFor(i), yFor(v)))
		}
		flush()

		for i, w := range weeks {
			v, ok := s.byWk[w.start]
			if !ok {
				continue
			}
			cx := xFor(i)
			cy := yFor(v)
			tip := fmt.Sprintf("%s · %s · %.0f%% used", s.label, w.label, v)
			fmt.Fprintf(&b, `<circle class="viz-dot" style="--i:%d" cx="%.1f" cy="%.1f" r="4" fill="%s" stroke="#11130f" stroke-width="1.3"><title>%s</title></circle>`,
				i, cx, cy, s.color, template.HTMLEscapeString(tip))
		}
	}

	b.WriteString(`</svg>`)

	// Screen-reader accessible summary table
	b.WriteString(`<div class="sr-only"><table><caption>Weekly quota utilization by subscription</caption><thead><tr><th scope="col">Subscription</th>`)
	for _, w := range weeks {
		fmt.Fprintf(&b, `<th scope="col">%s</th>`, template.HTMLEscapeString(w.label))
	}
	b.WriteString(`</tr></thead><tbody>`)
	for _, s := range series {
		fmt.Fprintf(&b, `<tr><th scope="row">%s</th>`, template.HTMLEscapeString(s.label))
		for _, w := range weeks {
			if v, ok := s.byWk[w.start]; ok {
				fmt.Fprintf(&b, `<td>%.0f%%</td>`, v)
			} else {
				b.WriteString(`<td>—</td>`)
			}
		}
		b.WriteString(`</tr>`)
	}
	b.WriteString(`</tbody></table></div></div>`)
	return template.HTML(b.String())
}

func formatResetCountdown(resetsAt int64, resetPassed bool) string {
	return formatResetCountdownAt(resetsAt, resetPassed, time.Now().UTC())
}

func formatResetCountdownAt(resetsAt int64, resetPassed bool, now time.Time) string {
	if resetPassed {
		return "Reset · 100% avail"
	}
	if resetsAt <= 0 {
		return ""
	}
	rem := time.Unix(resetsAt, 0).Sub(now)
	if rem <= 0 {
		return "Reset · 100% avail"
	}
	if rem >= 24*time.Hour {
		days := int(rem.Hours() / 24)
		hours := int(rem.Hours()) % 24
		return fmt.Sprintf("Resets in %dd %dh", days, hours)
	}
	if rem >= time.Hour {
		hours := int(rem.Hours())
		mins := int(rem.Minutes()) % 60
		return fmt.Sprintf("Resets in %dh %dm", hours, mins)
	}
	mins := int(math.Ceil(rem.Minutes()))
	if mins < 1 {
		mins = 1
	}
	return fmt.Sprintf("Resets in %dm", mins)
}

func quotaBasisLabel(basis string) string {
	switch strings.ToLower(strings.TrimSpace(basis)) {
	case "reported":
		return "Reported"
	case "hit_calibrated":
		return "Est. from hits"
	case "configured":
		return "Budget"
	default:
		return "Usage only"
	}
}

func quotaBasisShortLabel(basis string) string {
	switch strings.ToLower(strings.TrimSpace(basis)) {
	case "reported":
		return "Reported"
	case "hit_calibrated":
		return "Est."
	case "configured":
		return "Budget"
	default:
		return "Usage"
	}
}

func taskBasisLabel(basis string) string {
	switch strings.ToLower(strings.TrimSpace(basis)) {
	case "reported":
		return "Reported"
	case "burst_est":
		return "Burst est."
	default:
		return "Sessions"
	}
}
