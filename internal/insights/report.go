package insights

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"regexp"
	"strings"
	"time"
)

const (
	ReportSchemaVersion     = "1"
	MaxReportJSONBytes      = 256 * 1024
	maxReportMetrics        = 8
	maxReportSections       = 10
	maxReportSeries         = 6
	maxReportPoints         = 64
	maxReportTableCols      = 8
	maxReportTableRows      = 24
	maxReportRecs           = 10
	maxReportTitleLen       = 160
	maxReportSubtitleLen    = 260
	maxReportHeadlineLen    = 260
	maxReportSummaryLen     = 1600
	maxReportNarrativeLen   = 1800
	maxReportEvidenceLen    = 800
	maxReportLabelLen       = 96
	maxReportCalloutLen     = 500
	defaultReportAPITimeout = 180 * time.Second
)

// ErrInvalidReport indicates an agent-authored report failed structural,
// safety, or metadata-only privacy validation.
var ErrInvalidReport = errors.New("invalid insight visualization report")

// ReportSpec is the strictly validated, metadata-only visualization report
// authored by an AI agent (local CLI or API) or Tokemon's forensic synthesizer.
// It contains declarative chart specifications and narrative sections that the
// server renders natively without untrusted HTML or JavaScript.
type ReportSpec struct {
	SchemaVersion    string                 `json:"schema_version"`
	Title            string                 `json:"title"`
	Subtitle         string                 `json:"subtitle,omitempty"`
	Period           string                 `json:"period,omitempty"`
	Headline         string                 `json:"headline"`
	ExecutiveSummary string                 `json:"executive_summary"`
	Metrics          []ReportMetric         `json:"metrics,omitempty"`
	Sections         []ReportSection        `json:"sections"`
	Recommendations  []ReportRecommendation `json:"recommendations,omitempty"`
	Methodology      string                 `json:"methodology,omitempty"`
}

type ReportMetric struct {
	Label  string `json:"label"`
	Value  string `json:"value"`
	Detail string `json:"detail,omitempty"`
	Tone   string `json:"tone,omitempty"` // "sage", "warm", "danger", "neutral"
}

type ReportSection struct {
	ID        string         `json:"id"`
	Kicker    string         `json:"kicker,omitempty"`
	Title     string         `json:"title"`
	Narrative string         `json:"narrative"`
	Callout   *ReportCallout `json:"callout,omitempty"`
	Chart     *ReportChart   `json:"chart,omitempty"`
	Evidence  string         `json:"evidence,omitempty"`
	DrillURL  string         `json:"drill_url,omitempty"`
}

type ReportCallout struct {
	Label string `json:"label"`
	Text  string `json:"text"`
	Tone  string `json:"tone,omitempty"` // "sage", "warm", "danger", "neutral"
}

// ReportChart declaratively defines a visual chart rendered natively in SVG/HTML.
type ReportChart struct {
	Type        string               `json:"type"` // "line", "bar", "stacked_bar", "scatter", "heatmap", "table"
	Title       string               `json:"title,omitempty"`
	Subtitle    string               `json:"subtitle,omitempty"`
	Orientation string               `json:"orientation,omitempty"` // for bar: "horizontal" | "vertical"
	Unit        string               `json:"unit,omitempty"`        // "%", "USD", "tokens", "x", "ms", ""
	XLabel      string               `json:"x_label,omitempty"`
	YLabel      string               `json:"y_label,omitempty"`
	Labels      []string             `json:"labels,omitempty"`
	Series      []ReportSeries       `json:"series,omitempty"`
	Points      []ReportScatterPoint `json:"points,omitempty"`
	YLabels     []string             `json:"y_labels,omitempty"`
	Rows        [][]float64          `json:"rows,omitempty"`
	Table       *ReportTable         `json:"table,omitempty"`
}

type ReportSeries struct {
	Name   string     `json:"name"`
	Tone   string     `json:"tone,omitempty"` // "sage", "warm", "blue", "violet", "danger", "muted"
	Values []*float64 `json:"values"`
}

type ReportScatterPoint struct {
	Label  string  `json:"label"`
	X      float64 `json:"x"`
	Y      float64 `json:"y"`
	Size   float64 `json:"size,omitempty"`
	Tone   string  `json:"tone,omitempty"`
	Detail string  `json:"detail,omitempty"`
}

type ReportTable struct {
	Columns []string   `json:"columns"`
	Rows    [][]string `json:"rows"`
}

type ReportRecommendation struct {
	Title    string `json:"title"`
	Impact   string `json:"impact,omitempty"`
	Category string `json:"category,omitempty"`
	Detail   string `json:"detail"`
	DrillURL string `json:"drill_url,omitempty"`
}

var (
	reportPathPattern      = regexp.MustCompile(`(?i)(?:/users/[^\s"'<>]+|/home/[^\s"'<>]+|[a-z]:\\[^\s"'<>]+)`)
	reportSessionIDPattern = regexp.MustCompile(`(?i)(?:session_id|sha256:[0-9a-f]{16,})`)
	reportIDCleanPattern   = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
)

func validateReportText(name, value string, maxLen int, required bool) (string, error) {
	value = strings.TrimSpace(value)
	if required && value == "" {
		return "", fmt.Errorf("%s is required", name)
	}
	if len([]rune(value)) > maxLen {
		return "", fmt.Errorf("%s exceeds %d characters", name, maxLen)
	}
	for _, r := range value {
		if r == '\u0000' || (r < 0x20 && r != '\n' && r != '\t') {
			return "", fmt.Errorf("%s contains control characters", name)
		}
	}
	if reportPathPattern.MatchString(value) {
		return "", fmt.Errorf("%s must not contain local filesystem paths", name)
	}
	if reportSessionIDPattern.MatchString(value) {
		return "", fmt.Errorf("%s must not contain session identifiers", name)
	}
	return value, nil
}

func validateReportTone(tone string, allowSeries bool) string {
	switch strings.ToLower(strings.TrimSpace(tone)) {
	case "sage", "warm", "danger", "neutral":
		return strings.ToLower(strings.TrimSpace(tone))
	case "blue", "violet", "muted":
		if allowSeries {
			return strings.ToLower(strings.TrimSpace(tone))
		}
		return "neutral"
	default:
		return "sage"
	}
}

func validateReportDrillURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	if len(raw) > 320 || strings.ContainsAny(raw, " \t\r\n<>\"'") {
		return "", errors.New("drill_url contains invalid characters or exceeds limit")
	}
	for _, prefix := range []string{"/analytics", "/sessions", "/tokedex", "/insights"} {
		if raw == prefix || strings.HasPrefix(raw, prefix+"?") || strings.HasPrefix(raw, prefix+"#") || (prefix == "/tokedex" && strings.HasPrefix(raw, "/tokedex/")) {
			if reportSessionIDPattern.MatchString(raw) {
				return "", errors.New("drill_url must not reference raw session identifiers")
			}
			return raw, nil
		}
	}
	return "", errors.New("drill_url must be a local Tokemon route (/analytics, /sessions, /tokedex, or /insights)")
}

// ValidateReport enforces strict bounds, finite chart numerics, safe local
// drill links, and metadata-only privacy guarantees on an agent-authored report.
func ValidateReport(spec ReportSpec) (ReportSpec, error) {
	if strings.TrimSpace(spec.SchemaVersion) == "" {
		spec.SchemaVersion = ReportSchemaVersion
	}
	if spec.SchemaVersion != ReportSchemaVersion {
		return ReportSpec{}, fmt.Errorf("%w: schema_version must be %q", ErrInvalidReport, ReportSchemaVersion)
	}
	var err error
	if spec.Title, err = validateReportText("title", spec.Title, maxReportTitleLen, true); err != nil {
		return ReportSpec{}, fmt.Errorf("%w: %v", ErrInvalidReport, err)
	}
	if spec.Subtitle, err = validateReportText("subtitle", spec.Subtitle, maxReportSubtitleLen, false); err != nil {
		return ReportSpec{}, fmt.Errorf("%w: %v", ErrInvalidReport, err)
	}
	if spec.Period, err = validateReportText("period", spec.Period, 32, false); err != nil {
		return ReportSpec{}, fmt.Errorf("%w: %v", ErrInvalidReport, err)
	}
	if spec.Headline, err = validateReportText("headline", spec.Headline, maxReportHeadlineLen, true); err != nil {
		return ReportSpec{}, fmt.Errorf("%w: %v", ErrInvalidReport, err)
	}
	if spec.ExecutiveSummary, err = validateReportText("executive_summary", spec.ExecutiveSummary, maxReportSummaryLen, true); err != nil {
		return ReportSpec{}, fmt.Errorf("%w: %v", ErrInvalidReport, err)
	}
	if spec.Methodology, err = validateReportText("methodology", spec.Methodology, maxReportEvidenceLen, false); err != nil {
		return ReportSpec{}, fmt.Errorf("%w: %v", ErrInvalidReport, err)
	}
	if len(spec.Metrics) > maxReportMetrics {
		return ReportSpec{}, fmt.Errorf("%w: metrics exceed %d", ErrInvalidReport, maxReportMetrics)
	}
	metrics := make([]ReportMetric, len(spec.Metrics))
	for i, m := range spec.Metrics {
		if m.Label, err = validateReportText(fmt.Sprintf("metrics[%d].label", i), m.Label, 64, true); err != nil {
			return ReportSpec{}, fmt.Errorf("%w: %v", ErrInvalidReport, err)
		}
		if m.Value, err = validateReportText(fmt.Sprintf("metrics[%d].value", i), m.Value, 64, true); err != nil {
			return ReportSpec{}, fmt.Errorf("%w: %v", ErrInvalidReport, err)
		}
		if m.Detail, err = validateReportText(fmt.Sprintf("metrics[%d].detail", i), m.Detail, 160, false); err != nil {
			return ReportSpec{}, fmt.Errorf("%w: %v", ErrInvalidReport, err)
		}
		m.Tone = validateReportTone(m.Tone, false)
		metrics[i] = m
	}
	spec.Metrics = metrics

	if len(spec.Sections) == 0 {
		return ReportSpec{}, fmt.Errorf("%w: at least one section is required", ErrInvalidReport)
	}
	if len(spec.Sections) > maxReportSections {
		return ReportSpec{}, fmt.Errorf("%w: sections exceed %d", ErrInvalidReport, maxReportSections)
	}
	seenIDs := make(map[string]struct{}, len(spec.Sections))
	sections := make([]ReportSection, len(spec.Sections))
	for i, sec := range spec.Sections {
		sec.ID = strings.ToLower(strings.TrimSpace(sec.ID))
		if sec.ID == "" {
			sec.ID = fmt.Sprintf("section-%d", i+1)
		}
		if !reportIDCleanPattern.MatchString(sec.ID) {
			return ReportSpec{}, fmt.Errorf("%w: sections[%d].id %q must be lowercase alphanumeric/hyphen", ErrInvalidReport, i, sec.ID)
		}
		if _, dup := seenIDs[sec.ID]; dup {
			return ReportSpec{}, fmt.Errorf("%w: duplicate section id %q", ErrInvalidReport, sec.ID)
		}
		seenIDs[sec.ID] = struct{}{}
		if sec.Kicker, err = validateReportText(fmt.Sprintf("sections[%d].kicker", i), sec.Kicker, 80, false); err != nil {
			return ReportSpec{}, fmt.Errorf("%w: %v", ErrInvalidReport, err)
		}
		if sec.Title, err = validateReportText(fmt.Sprintf("sections[%d].title", i), sec.Title, maxReportTitleLen, true); err != nil {
			return ReportSpec{}, fmt.Errorf("%w: %v", ErrInvalidReport, err)
		}
		if sec.Narrative, err = validateReportText(fmt.Sprintf("sections[%d].narrative", i), sec.Narrative, maxReportNarrativeLen, true); err != nil {
			return ReportSpec{}, fmt.Errorf("%w: %v", ErrInvalidReport, err)
		}
		if sec.Evidence, err = validateReportText(fmt.Sprintf("sections[%d].evidence", i), sec.Evidence, maxReportEvidenceLen, false); err != nil {
			return ReportSpec{}, fmt.Errorf("%w: %v", ErrInvalidReport, err)
		}
		if sec.DrillURL, err = validateReportDrillURL(sec.DrillURL); err != nil {
			return ReportSpec{}, fmt.Errorf("%w: sections[%d]: %v", ErrInvalidReport, i, err)
		}
		if sec.Callout != nil {
			c := *sec.Callout
			if c.Label, err = validateReportText(fmt.Sprintf("sections[%d].callout.label", i), c.Label, 64, true); err != nil {
				return ReportSpec{}, fmt.Errorf("%w: %v", ErrInvalidReport, err)
			}
			if c.Text, err = validateReportText(fmt.Sprintf("sections[%d].callout.text", i), c.Text, maxReportCalloutLen, true); err != nil {
				return ReportSpec{}, fmt.Errorf("%w: %v", ErrInvalidReport, err)
			}
			c.Tone = validateReportTone(c.Tone, false)
			sec.Callout = &c
		}
		if sec.Chart != nil {
			chart, cerr := validateReportChart(fmt.Sprintf("sections[%d].chart", i), *sec.Chart)
			if cerr != nil {
				return ReportSpec{}, fmt.Errorf("%w: %v", ErrInvalidReport, cerr)
			}
			sec.Chart = &chart
		}
		sections[i] = sec
	}
	spec.Sections = sections

	if len(spec.Recommendations) > maxReportRecs {
		return ReportSpec{}, fmt.Errorf("%w: recommendations exceed %d", ErrInvalidReport, maxReportRecs)
	}
	recs := make([]ReportRecommendation, len(spec.Recommendations))
	for i, r := range spec.Recommendations {
		if r.Title, err = validateReportText(fmt.Sprintf("recommendations[%d].title", i), r.Title, maxReportTitleLen, true); err != nil {
			return ReportSpec{}, fmt.Errorf("%w: %v", ErrInvalidReport, err)
		}
		if r.Impact, err = validateReportText(fmt.Sprintf("recommendations[%d].impact", i), r.Impact, 140, false); err != nil {
			return ReportSpec{}, fmt.Errorf("%w: %v", ErrInvalidReport, err)
		}
		if r.Category, err = validateReportText(fmt.Sprintf("recommendations[%d].category", i), r.Category, 64, false); err != nil {
			return ReportSpec{}, fmt.Errorf("%w: %v", ErrInvalidReport, err)
		}
		if r.Detail, err = validateReportText(fmt.Sprintf("recommendations[%d].detail", i), r.Detail, 600, true); err != nil {
			return ReportSpec{}, fmt.Errorf("%w: %v", ErrInvalidReport, err)
		}
		if r.DrillURL, err = validateReportDrillURL(r.DrillURL); err != nil {
			return ReportSpec{}, fmt.Errorf("%w: recommendations[%d]: %v", ErrInvalidReport, i, err)
		}
		recs[i] = r
	}
	spec.Recommendations = recs

	encoded, err := json.Marshal(spec)
	if err != nil {
		return ReportSpec{}, fmt.Errorf("%w: marshal check: %v", ErrInvalidReport, err)
	}
	if len(encoded) > MaxReportJSONBytes {
		return ReportSpec{}, fmt.Errorf("%w: encoded report exceeds %d bytes", ErrInvalidReport, MaxReportJSONBytes)
	}
	return spec, nil
}

func validateReportChart(prefix string, c ReportChart) (ReportChart, error) {
	var err error
	c.Type = strings.ToLower(strings.TrimSpace(c.Type))
	if c.Title, err = validateReportText(prefix+".title", c.Title, maxReportTitleLen, false); err != nil {
		return ReportChart{}, err
	}
	if c.Subtitle, err = validateReportText(prefix+".subtitle", c.Subtitle, maxReportSubtitleLen, false); err != nil {
		return ReportChart{}, err
	}
	if c.Unit, err = validateReportText(prefix+".unit", c.Unit, 24, false); err != nil {
		return ReportChart{}, err
	}
	if c.XLabel, err = validateReportText(prefix+".x_label", c.XLabel, 64, false); err != nil {
		return ReportChart{}, err
	}
	if c.YLabel, err = validateReportText(prefix+".y_label", c.YLabel, 64, false); err != nil {
		return ReportChart{}, err
	}

	switch c.Type {
	case "line", "bar", "stacked_bar":
		if c.Type == "bar" {
			orient := strings.ToLower(strings.TrimSpace(c.Orientation))
			if orient != "horizontal" && orient != "vertical" {
				orient = "vertical"
			}
			c.Orientation = orient
		}
		if len(c.Labels) == 0 || len(c.Labels) > maxReportPoints {
			return ReportChart{}, fmt.Errorf("%s.labels must have 1..%d entries", prefix, maxReportPoints)
		}
		labels := make([]string, len(c.Labels))
		for i, lbl := range c.Labels {
			if labels[i], err = validateReportText(fmt.Sprintf("%s.labels[%d]", prefix, i), lbl, maxReportLabelLen, true); err != nil {
				return ReportChart{}, err
			}
		}
		c.Labels = labels
		if len(c.Series) == 0 || len(c.Series) > maxReportSeries {
			return ReportChart{}, fmt.Errorf("%s.series must have 1..%d series", prefix, maxReportSeries)
		}
		series := make([]ReportSeries, len(c.Series))
		for i, s := range c.Series {
			if s.Name, err = validateReportText(fmt.Sprintf("%s.series[%d].name", prefix, i), s.Name, maxReportLabelLen, true); err != nil {
				return ReportChart{}, err
			}
			s.Tone = validateReportTone(s.Tone, true)
			if len(s.Values) != len(c.Labels) {
				return ReportChart{}, fmt.Errorf("%s.series[%d].values length (%d) must match labels (%d)", prefix, i, len(s.Values), len(c.Labels))
			}
			vals := make([]*float64, len(s.Values))
			for j, v := range s.Values {
				if v != nil {
					if math.IsNaN(*v) || math.IsInf(*v, 0) {
						return ReportChart{}, fmt.Errorf("%s.series[%d].values[%d] must be finite", prefix, i, j)
					}
					cp := *v
					vals[j] = &cp
				}
			}
			s.Values = vals
			series[i] = s
		}
		c.Series = series

	case "scatter":
		if len(c.Points) == 0 || len(c.Points) > maxReportPoints {
			return ReportChart{}, fmt.Errorf("%s.points must have 1..%d entries", prefix, maxReportPoints)
		}
		pts := make([]ReportScatterPoint, len(c.Points))
		for i, p := range c.Points {
			if p.Label, err = validateReportText(fmt.Sprintf("%s.points[%d].label", prefix, i), p.Label, maxReportLabelLen, true); err != nil {
				return ReportChart{}, err
			}
			if p.Detail, err = validateReportText(fmt.Sprintf("%s.points[%d].detail", prefix, i), p.Detail, 120, false); err != nil {
				return ReportChart{}, err
			}
			if math.IsNaN(p.X) || math.IsInf(p.X, 0) || math.IsNaN(p.Y) || math.IsInf(p.Y, 0) || math.IsNaN(p.Size) || math.IsInf(p.Size, 0) || p.Size < 0 {
				return ReportChart{}, fmt.Errorf("%s.points[%d] coordinates must be finite", prefix, i)
			}
			p.Tone = validateReportTone(p.Tone, true)
			pts[i] = p
		}
		c.Points = pts

	case "heatmap":
		if len(c.Labels) == 0 || len(c.Labels) > 24 || len(c.YLabels) == 0 || len(c.YLabels) > 16 {
			return ReportChart{}, fmt.Errorf("%s heatmap dimensions out of bounds", prefix)
		}
		if len(c.Rows) != len(c.YLabels) {
			return ReportChart{}, fmt.Errorf("%s.rows length must match y_labels", prefix)
		}
		for i, lbl := range c.Labels {
			if c.Labels[i], err = validateReportText(fmt.Sprintf("%s.labels[%d]", prefix, i), lbl, 32, true); err != nil {
				return ReportChart{}, err
			}
		}
		for i, lbl := range c.YLabels {
			if c.YLabels[i], err = validateReportText(fmt.Sprintf("%s.y_labels[%d]", prefix, i), lbl, 48, true); err != nil {
				return ReportChart{}, err
			}
		}
		for i, row := range c.Rows {
			if len(row) != len(c.Labels) {
				return ReportChart{}, fmt.Errorf("%s.rows[%d] length must match labels", prefix, i)
			}
			for j, v := range row {
				if math.IsNaN(v) || math.IsInf(v, 0) {
					return ReportChart{}, fmt.Errorf("%s.rows[%d][%d] must be finite", prefix, i, j)
				}
			}
		}

	case "table":
		if c.Table == nil || len(c.Table.Columns) == 0 || len(c.Table.Columns) > maxReportTableCols {
			return ReportChart{}, fmt.Errorf("%s.table must have 1..%d columns", prefix, maxReportTableCols)
		}
		if len(c.Table.Rows) == 0 || len(c.Table.Rows) > maxReportTableRows {
			return ReportChart{}, fmt.Errorf("%s.table must have 1..%d rows", prefix, maxReportTableRows)
		}
		tbl := ReportTable{
			Columns: make([]string, len(c.Table.Columns)),
			Rows:    make([][]string, len(c.Table.Rows)),
		}
		for i, col := range c.Table.Columns {
			if tbl.Columns[i], err = validateReportText(fmt.Sprintf("%s.table.columns[%d]", prefix, i), col, 64, true); err != nil {
				return ReportChart{}, err
			}
		}
		for i, row := range c.Table.Rows {
			if len(row) != len(tbl.Columns) {
				return ReportChart{}, fmt.Errorf("%s.table.rows[%d] column count mismatch", prefix, i)
			}
			cleanRow := make([]string, len(row))
			for j, cell := range row {
				if cleanRow[j], err = validateReportText(fmt.Sprintf("%s.table.rows[%d][%d]", prefix, i, j), cell, 140, false); err != nil {
					return ReportChart{}, err
				}
			}
			tbl.Rows[i] = cleanRow
		}
		c.Table = &tbl

	default:
		return ReportChart{}, fmt.Errorf("%s.type %q must be line, bar, stacked_bar, scatter, heatmap, or table", prefix, c.Type)
	}
	return c, nil
}

// ReportAuthorPrompt describes the declarative JSON contract any local agent
// (Claude Code, Codex, Antigravity) or API model uses to author a Tokemon
// visualization report from the metadata-only telemetry brief.
const ReportAuthorPrompt = `You are authoring a terse, chart-first Tokemon Visualization Report — crisp, high-signal AI coding telemetry (prompt-cache survival curves, account-basis subscription multipliers, context depth, and token economics).

STRICT PRIVACY & HONESTY RULES:
1. Metadata only: never reference or invent prompts, responses, source code, file paths, or session IDs.
2. Never fabricate numbers: every plotted point, metric, and claim must come directly from the supplied telemetry brief JSON.
3. Unknown stays unknown: never treat unpriced models as $0.00; disclose unpriced token coverage honestly.
4. Never use the standalone word "known" in labels or prose (use "available", "reported", "observed", or "verified").
5. Only link drill_url to local Tokemon routes: /analytics?..., /sessions?..., /tokedex, or /insights.

BREVITY & CHART-FIRST STYLE (MANDATORY):
- Let charts speak; eliminate filler, throat-clearing, and prose that restates what is already plotted.
- headline: max 100 chars, pure high-signal quantitative takeaway.
- executive_summary: 1-2 short crisp sentences (max 220 chars), zero filler.
- sections[].narrative: EXACTLY 1 short punchy sentence (max 150 chars) stating the non-obvious insight — NEVER repeat axis labels, formulas, or numbers already visible on the chart.
- sections[].callout: OPTIONAL short badge + 1 concise phrase (max 85 chars); omit if redundant.
- recommendations: max 3 crisp actionable items, 1 short sentence each.
- Exclude default_hidden cache-survival providers (such as zai or <=2-bucket series) unless specifically investigating them.

OUTPUT FORMAT:
Return ONLY valid JSON matching schema_version "1":
{
  "schema_version": "1",
  "title": "Short editorial title",
  "subtitle": "Window & scope",
  "period": "30d",
  "headline": "Max 100 chars quantitative takeaway",
  "executive_summary": "1-2 short crisp sentences (max 220 chars).",
  "metrics": [
    {"label": "KPI LABEL", "value": "compact value", "detail": "short context", "tone": "sage|warm|danger|neutral"}
  ],
  "sections": [
    {
      "id": "cache-eviction",
      "kicker": "PROMPT CACHING",
      "title": "Short chart title",
      "narrative": "1 punchy sentence (max 150 chars) with the non-obvious takeaway.",
      "callout": {"label": "SIGNAL", "text": "Optional concise phrase (max 85 chars)", "tone": "warm"},
      "chart": {
        "type": "line|bar|stacked_bar|scatter|heatmap|table",
        "title": "Chart title",
        "subtitle": "Short axis/scope note",
        "orientation": "horizontal|vertical (for bar only)",
        "unit": "%|USD|tokens|x|K|M|",
        "x_label": "...",
        "y_label": "...",
        "labels": ["..."],
        "series": [{"name": "Series", "tone": "sage|warm|blue|violet|danger|muted", "values": [95.2, 88.9]}]
      },
      "evidence": "Short formula or sample count.",
      "drill_url": "/analytics?period=30d"
    }
  ],
  "recommendations": [
    {"title": "Actionable change", "impact": "Short badge (e.g. -$45/mo)", "category": "Caching|Spend|Models|Pacing", "detail": "1 short concrete sentence.", "drill_url": "/analytics?period=30d"}
  ],
  "methodology": "1 short line on metadata-only basis & unpriced coverage."
}
CHART FIELDS BY TYPE (omit unused fields):
- "line", "bar", "stacked_bar": require "labels" (string[]) and "series" ([{name, tone, values: (number|null)[]}] matching labels length).
- "scatter": requires "points" ([{label, x, y, size?, tone?, detail?}]); omit labels/series.
- "heatmap": requires "labels" (x cols), "y_labels" (rows), and "rows" (number[][] matching y_labels x labels).
- "table": requires "table": {"columns": ["Col1", "Col2"], "rows": [["val1", "val2"]]} (string cells; omit labels/series).

Pick 3-5 varied visual sections (line, bar, stacked_bar, scatter, heatmap, table) grounded in the brief. Output compact valid JSON directly.`

// AuthorReportWithAPI sends a metadata-only telemetry brief to the configured
// OpenAI Responses or OpenAI-compatible Chat Completions endpoint and validates
// the returned ReportSpec.
func AuthorReportWithAPI(ctx context.Context, cfg Config, briefJSON []byte) (ReportSpec, error) {
	if !cfg.Enabled() {
		return ReportSpec{}, ErrDisabled
	}
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if base == "" {
		base = defaultBaseURL
	}
	model := strings.TrimSpace(cfg.Model)
	if model == "" {
		model = defaultModel
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = defaultReportAPITimeout
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: timeout}
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	mode := resolveEndpointMode(base, cfg.APIMode)
	if mode == APIModeChatCompletions {
		return authorReportChatCompletions(reqCtx, client, base, model, cfg.APIKey, briefJSON)
	}
	spec, statusCode, err := authorReportResponses(reqCtx, client, base, model, cfg.APIKey, briefJSON)
	if err != nil && allowsAutoFallback(cfg.APIMode) && isEndpointUnsupportedStatus(statusCode) {
		return authorReportChatCompletions(reqCtx, client, base, model, cfg.APIKey, briefJSON)
	}
	return spec, err
}

func authorReportResponses(ctx context.Context, client *http.Client, base, model, apiKey string, briefJSON []byte) (ReportSpec, int, error) {
	payload := map[string]any{
		"model":             model,
		"store":             false,
		"max_output_tokens": 8192,
		"input":             ReportAuthorPrompt + "\n\nTELEMETRY BRIEF JSON:\n" + string(briefJSON),
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return ReportSpec{}, 0, err
	}
	endpoint := buildEndpointURL(base, APIModeResponses)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return ReportSpec{}, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	setAuthHeader(req, apiKey)

	resp, err := client.Do(req)
	if err != nil {
		return ReportSpec{}, 0, err
	}
	defer resp.Body.Close()
	rawResp, err := io.ReadAll(io.LimitReader(resp.Body, maxHTTPBodyBytes+1))
	if err != nil {
		return ReportSpec{}, resp.StatusCode, err
	}
	if len(rawResp) > maxHTTPBodyBytes {
		return ReportSpec{}, resp.StatusCode, errors.New("responses API body exceeds size limit")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return ReportSpec{}, resp.StatusCode, fmt.Errorf("responses API returned %s: %s", resp.Status, compactBody(rawResp))
	}
	var env responseEnvelope
	if err := json.Unmarshal(rawResp, &env); err != nil {
		return ReportSpec{}, resp.StatusCode, fmt.Errorf("%w: decode envelope: %v", ErrInvalidReport, err)
	}
	if refusal := findRefusal(rawResp); refusal != "" {
		return ReportSpec{}, resp.StatusCode, fmt.Errorf("%w: %s", ErrRefused, refusal)
	}
	text := strings.TrimSpace(env.OutputText)
	if text == "" {
		text = findOutputText(env.Output)
	}
	if text == "" {
		return ReportSpec{}, resp.StatusCode, fmt.Errorf("%w: empty model output", ErrInvalidReport)
	}
	spec, err := ParseAndValidateReport([]byte(text))
	return spec, resp.StatusCode, err
}

func authorReportChatCompletions(ctx context.Context, client *http.Client, base, model, apiKey string, briefJSON []byte) (ReportSpec, error) {
	spec, statusCode, err := doAuthorReportChatCompletions(ctx, client, base, model, apiKey, briefJSON, true)
	if err != nil && (statusCode == http.StatusBadRequest || statusCode == http.StatusUnprocessableEntity) {
		spec, _, err = doAuthorReportChatCompletions(ctx, client, base, model, apiKey, briefJSON, false)
	}
	return spec, err
}

func doAuthorReportChatCompletions(ctx context.Context, client *http.Client, base, model, apiKey string, briefJSON []byte, strictOptions bool) (ReportSpec, int, error) {
	payload := map[string]any{
		"model":       model,
		"max_tokens":  8192,
		"temperature": 0.2,
		"messages": []map[string]string{
			{"role": "system", "content": ReportAuthorPrompt},
			{"role": "user", "content": "TELEMETRY BRIEF JSON:\n" + string(briefJSON)},
		},
	}
	if strictOptions {
		payload["response_format"] = map[string]string{"type": "json_object"}
		payload["reasoning_effort"] = "low"
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return ReportSpec{}, 0, err
	}
	endpoint := buildEndpointURL(base, APIModeChatCompletions)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return ReportSpec{}, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	setAuthHeader(req, apiKey)

	resp, err := client.Do(req)
	if err != nil {
		return ReportSpec{}, 0, err
	}
	defer resp.Body.Close()
	rawResp, err := io.ReadAll(io.LimitReader(resp.Body, maxHTTPBodyBytes+1))
	if err != nil {
		return ReportSpec{}, resp.StatusCode, err
	}
	if len(rawResp) > maxHTTPBodyBytes {
		return ReportSpec{}, resp.StatusCode, errors.New("chat completions API body exceeds size limit")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return ReportSpec{}, resp.StatusCode, fmt.Errorf("chat completions API returned %s: %s", resp.Status, compactBody(rawResp))
	}
	var env chatCompletionsEnvelope
	if err := json.Unmarshal(rawResp, &env); err != nil {
		return ReportSpec{}, resp.StatusCode, fmt.Errorf("%w: decode envelope: %v", ErrInvalidReport, err)
	}
	if len(env.Error) > 0 && string(env.Error) != "null" {
		return ReportSpec{}, resp.StatusCode, fmt.Errorf("chat completions API returned an error: %s", compactBody(env.Error))
	}
	if len(env.Choices) == 0 {
		return ReportSpec{}, resp.StatusCode, fmt.Errorf("%w: empty choices", ErrInvalidReport)
	}
	choice := env.Choices[0]
	if refusal := strings.TrimSpace(choice.Message.Refusal); refusal != "" {
		return ReportSpec{}, resp.StatusCode, fmt.Errorf("%w: %s", ErrRefused, refusal)
	}
	text := extractChatMessageContent(choice.Message.Content)
	if text == "" {
		if strings.EqualFold(strings.TrimSpace(choice.FinishReason), "length") {
			return ReportSpec{}, resp.StatusCode, fmt.Errorf("%w: model output truncated at max_tokens", ErrInvalidReport)
		}
		return ReportSpec{}, resp.StatusCode, fmt.Errorf("%w: empty model output", ErrInvalidReport)
	}
	spec, err := ParseAndValidateReport([]byte(text))
	return spec, resp.StatusCode, err
}

// ParseAndValidateReport extracts JSON (handling optional reasoning blocks,
// Markdown fences, or surrounding text from CLI agent stdout) and validates it
// as a ReportSpec.
func ParseAndValidateReport(raw []byte) (ReportSpec, error) {
	text := strings.TrimSpace(stripJSONFence(stripThinkBlocks(string(raw))))
	if !strings.HasPrefix(text, "{") {
		start := strings.IndexByte(text, '{')
		end := strings.LastIndexByte(text, '}')
		if start >= 0 && end > start {
			text = text[start : end+1]
		}
	}
	var spec ReportSpec
	dec := json.NewDecoder(strings.NewReader(text))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&spec); err != nil {
		return ReportSpec{}, fmt.Errorf("%w: %v", ErrInvalidReport, err)
	}
	return ValidateReport(spec)
}
