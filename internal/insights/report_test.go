package insights

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func floatPtr(v float64) *float64 { return &v }

func TestValidateReportAcceptsAllChartTypes(t *testing.T) {
	spec := ReportSpec{
		SchemaVersion:    ReportSchemaVersion,
		Title:            "Weekly Caching & Spend Report",
		Subtitle:         "30d window · metadata-only",
		Period:           "30d",
		Headline:         "Cache survival cliffs after 5m idle gaps on Google",
		ExecutiveSummary: "Prompt caching saved $420 over 30 days while short-gap evictions caused 90 cold misses.",
		Metrics: []ReportMetric{
			{Label: "Cache Saved", Value: "$420", Detail: "across priced models", Tone: "sage"},
			{Label: "Cold Misses", Value: "90", Detail: "under 2m gap", Tone: "warm"},
		},
		Sections: []ReportSection{
			{
				ID:        "survival-line",
				Kicker:    "CACHING",
				Title:     "Survival curve",
				Narrative: "Drop observed past 2m.",
				Callout:   &ReportCallout{Label: "CLIFF", Text: "Drop of 31pp.", Tone: "warm"},
				Chart: &ReportChart{
					Type:   "line",
					Title:  "Hit rate vs idle gap",
					Unit:   "%",
					Labels: []string{"<30s", "2–5m", "5–15m"},
					Series: []ReportSeries{{Name: "google", Tone: "sage", Values: []*float64{floatPtr(96.4), floatPtr(88.9), floatPtr(64.1)}}},
				},
				DrillURL: "/analytics?period=30d&provider=google",
			},
			{
				ID:        "sub-bar",
				Title:     "Multiplier bars",
				Narrative: "Flat plans return high API multiples.",
				Chart: &ReportChart{
					Type:        "bar",
					Orientation: "horizontal",
					Unit:        "x",
					Labels:      []string{"anthropic", "google"},
					Series:      []ReportSeries{{Name: "Multiplier", Tone: "warm", Values: []*float64{floatPtr(7.5), floatPtr(20.1)}}},
				},
			},
			{
				ID:        "mix-stacked",
				Title:     "Token mix",
				Narrative: "Cached reads dominate.",
				Chart: &ReportChart{
					Type:   "stacked_bar",
					Unit:   "%",
					Labels: []string{"antigravity", "claude-code"},
					Series: []ReportSeries{
						{Name: "Cached", Tone: "sage", Values: []*float64{floatPtr(92), floatPtr(97)}},
						{Name: "Uncached", Tone: "warm", Values: []*float64{floatPtr(8), floatPtr(3)}},
					},
				},
			},
			{
				ID:        "depth-scatter",
				Title:     "Turns vs cache hit",
				Narrative: "Bubble scatter.",
				Chart: &ReportChart{
					Type:   "scatter",
					XLabel: "Turns",
					YLabel: "Hit %",
					Points: []ReportScatterPoint{{Label: "google", X: 42, Y: 94.5, Size: 100, Tone: "blue"}},
				},
			},
			{
				ID:        "gap-heatmap",
				Title:     "Gap matrix",
				Narrative: "Provider by gap.",
				Chart: &ReportChart{
					Type:    "heatmap",
					Unit:    "%",
					Labels:  []string{"<30s", "15m+"},
					YLabels: []string{"google", "anthropic"},
					Rows:    [][]float64{{96.4, 22.5}, {98.1, 61.5}},
				},
			},
			{
				ID:        "econ-table",
				Title:     "Model table",
				Narrative: "Summary metrics.",
				Chart: &ReportChart{
					Type: "table",
					Table: &ReportTable{
						Columns: []string{"Model", "Cache"},
						Rows:    [][]string{{"gemini-4-neon", "94.5%"}},
					},
				},
			},
		},
		Recommendations: []ReportRecommendation{
			{Title: "Keep turns under 2m", Impact: "-$45/mo", Category: "Caching", Detail: "Avoid 5m pauses.", DrillURL: "/sessions?period=30d"},
		},
	}

	valid, err := ValidateReport(spec)
	if err != nil {
		t.Fatalf("ValidateReport failed: %v", err)
	}
	if len(valid.Sections) != 6 {
		t.Fatalf("validated sections = %d, want 6", len(valid.Sections))
	}
}

func TestValidateReportRejectsPrivacyAndSafetyViolations(t *testing.T) {
	base := func() ReportSpec {
		return ReportSpec{
			SchemaVersion:    ReportSchemaVersion,
			Title:            "Safe Title",
			Headline:         "Safe Headline",
			ExecutiveSummary: "Safe summary.",
			Sections: []ReportSection{
				{ID: "s1", Title: "Sec 1", Narrative: "Narrative."},
			},
		}
	}

	cases := []struct {
		name   string
		mutate func(*ReportSpec)
		want   string
	}{
		{
			name:   "unix path leak",
			mutate: func(s *ReportSpec) { s.ExecutiveSummary = "Read /Users/alice/secret/repo.go" },
			want:   "filesystem paths",
		},
		{
			name:   "session hash leak",
			mutate: func(s *ReportSpec) { s.Sections[0].Narrative = "Saw sha256:0123456789abcdef012345" },
			want:   "session identifiers",
		},
		{
			name:   "external drill URL",
			mutate: func(s *ReportSpec) { s.Sections[0].DrillURL = "https://evil.example/steal" },
			want:   "local Tokemon route",
		},
		{
			name:   "javascript drill URL",
			mutate: func(s *ReportSpec) { s.Sections[0].DrillURL = "javascript:alert(1)" },
			want:   "local Tokemon route",
		},
		{
			name: "non-finite value",
			mutate: func(s *ReportSpec) {
				s.Sections[0].Chart = &ReportChart{
					Type:   "line",
					Labels: []string{"a"},
					Series: []ReportSeries{{Name: "s", Values: []*float64{floatPtr(math.NaN())}}},
				}
			},
			want: "finite",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec := base()
			tc.mutate(&spec)
			_, err := ValidateReport(spec)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("ValidateReport(%s) = %v, want error containing %q", tc.name, err, tc.want)
			}
		})
	}
}

func TestParseAndValidateReportExtractsFencedJSON(t *testing.T) {
	raw := "Here is your report:\n```json\n{\"schema_version\":\"1\",\"title\":\"Agent Deep Dive\",\"headline\":\"Cache hits stay high under 1m\",\"executive_summary\":\"Summary text.\",\"sections\":[{\"id\":\"sec1\",\"title\":\"Finding\",\"narrative\":\"Grounded text.\"}]}\n```\nDone!"
	spec, err := ParseAndValidateReport([]byte(raw))
	if err != nil {
		t.Fatalf("ParseAndValidateReport failed: %v", err)
	}
	if spec.Title != "Agent Deep Dive" || len(spec.Sections) != 1 {
		t.Fatalf("unexpected parsed spec: %+v", spec)
	}
}

func TestAuthorReportWithOpenAICompatibleChatCompletions(t *testing.T) {
	var seenPath, seenAuth string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenPath = r.URL.Path
		seenAuth = r.Header.Get("Authorization")
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if body["model"] != "inkling-2-mini" {
			t.Errorf("model = %#v, want inkling-2-mini", body["model"])
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{
				"finish_reason": "stop",
				"message": map[string]any{
					"role":    "assistant",
					"content": "<think>analyzing cache curves</think>\n```json\n{\"schema_version\":\"1\",\"title\":\"Inkling Telemetry Report\",\"headline\":\"Cache hits hold above 90% under 2m\",\"executive_summary\":\"Grounded findings from the telemetry brief.\",\"sections\":[{\"id\":\"cache-cliff\",\"title\":\"Cache cliff\",\"narrative\":\"Idle gaps drive cold misses.\"}]}\n```",
				},
			}},
		})
	}))
	defer server.Close()

	spec, err := AuthorReportWithAPI(context.Background(), Config{
		BaseURL: server.URL + "/v1",
		Model:   "inkling-2-mini",
		APIKey:  "llama-key",
		Timeout: 2 * time.Second,
	}, []byte(`{"period":"30d"}`))
	if err != nil {
		t.Fatalf("AuthorReportWithAPI() error = %v", err)
	}
	if seenPath != "/v1/chat/completions" {
		t.Fatalf("path = %q, want /v1/chat/completions", seenPath)
	}
	if seenAuth != "Bearer llama-key" {
		t.Fatalf("auth = %q, want Bearer llama-key", seenAuth)
	}
	if spec.Title != "Inkling Telemetry Report" || len(spec.Sections) != 1 {
		t.Fatalf("unexpected spec: %+v", spec)
	}
}

func TestAuthorReportFallsBackFromResponses404ToChatCompletions(t *testing.T) {
	var paths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		if r.URL.Path == "/v1/responses" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{
				"finish_reason": "stop",
				"message": map[string]any{
					"content": `{"schema_version":"1","title":"Fallback Report","headline":"Works via chat completions","executive_summary":"Summary.","sections":[{"id":"s1","title":"Sec","narrative":"Details."}]}`,
				},
			}},
		})
	}))
	defer server.Close()

	spec, err := AuthorReportWithAPI(context.Background(), Config{
		BaseURL: server.URL,
		Model:   "inkling-2-mini",
		Timeout: 2 * time.Second,
	}, []byte(`{"period":"30d"}`))
	if err != nil {
		t.Fatalf("AuthorReportWithAPI fallback error = %v", err)
	}
	if spec.Title != "Fallback Report" {
		t.Fatalf("unexpected spec: %+v", spec)
	}
	if len(paths) != 2 || paths[0] != "/v1/responses" || paths[1] != "/v1/chat/completions" {
		t.Fatalf("unexpected path sequence: %v", paths)
	}
}

func TestReportAuthorPromptEnforcesConciseChartFirstRules(t *testing.T) {
	for _, want := range []string{
		"max 100 chars",
		"max 220 chars",
		"max 150 chars",
		"max 85 chars",
		"max 3 crisp actionable items",
		"default_hidden",
		"Metadata only",
	} {
		if !strings.Contains(ReportAuthorPrompt, want) {
			t.Errorf("ReportAuthorPrompt missing %q", want)
		}
	}
}
