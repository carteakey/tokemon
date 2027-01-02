package api

import (
	"context"
	"html"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/tokemon/tokemon/internal/catalog"
	"github.com/tokemon/tokemon/internal/database"
	"github.com/tokemon/tokemon/internal/usage"
)

// seedSuggestionFiringEvents writes a fleet that fires exactly the
// start-fresh-sooner rule: four 250K-prompt requests plus six small ones.
func seedSuggestionFiringEvents(t *testing.T, store *database.Store, now time.Time) {
	t.Helper()
	var events []usage.Event
	for i := 0; i < 4; i++ {
		events = append(events, usage.Event{
			SchemaVersion:    usage.SchemaVersion,
			EventID:          "page-large-" + string(rune('a'+i)),
			Timestamp:        now.Add(-time.Hour).Add(time.Duration(i) * time.Minute),
			MachineID:        "machine-a",
			SessionID:        "sess-large",
			Provider:         "anthropic",
			Model:            "claude-sonnet-4-5",
			Tool:             "claude-code",
			InputTokens:      usage.Int64(250_000),
			OutputTokens:     usage.Int64(1_000),
			CacheReadTokens:  usage.Int64(0),
			CacheWriteTokens: usage.Int64(0),
			TotalTokens:      usage.Int64(251_000),
			TokenAccuracy:    usage.AccuracyReported,
			Source:           usage.Source{Adapter: "claude-code", AdapterVersion: "test"},
		})
	}
	for i := 0; i < 6; i++ {
		events = append(events, usage.Event{
			SchemaVersion:    usage.SchemaVersion,
			EventID:          "page-small-" + string(rune('a'+i)),
			Timestamp:        now.Add(-30 * time.Minute).Add(time.Duration(i) * time.Minute),
			MachineID:        "machine-a",
			SessionID:        "sess-small",
			Provider:         "anthropic",
			Model:            "claude-sonnet-4-5",
			Tool:             "claude-code",
			InputTokens:      usage.Int64(10_000),
			OutputTokens:     usage.Int64(1_000),
			CacheReadTokens:  usage.Int64(0),
			CacheWriteTokens: usage.Int64(0),
			TotalTokens:      usage.Int64(11_000),
			TokenAccuracy:    usage.AccuracyReported,
			Source:           usage.Source{Adapter: "claude-code", AdapterVersion: "test"},
		})
	}
	if _, err := store.Ingest(context.Background(), events); err != nil {
		t.Fatal(err)
	}
}

// seedSuggestionQuietEvents writes two short sessions that fire no rule.
func seedSuggestionQuietEvents(t *testing.T, store *database.Store, now time.Time) {
	t.Helper()
	var events []usage.Event
	for s := 0; s < 2; s++ {
		for i := 0; i < 3; i++ {
			events = append(events, usage.Event{
				SchemaVersion:    usage.SchemaVersion,
				EventID:          "page-quiet-" + string(rune('a'+s)) + "-" + string(rune('a'+i)),
				Timestamp:        now.Add(-time.Hour).Add(time.Duration(s*20+i*10) * time.Minute),
				MachineID:        "machine-a",
				SessionID:        "sess-quiet-" + string(rune('a'+s)),
				Provider:         "anthropic",
				Model:            "claude-sonnet-4-5",
				Tool:             "claude-code",
				InputTokens:      usage.Int64(40_000),
				OutputTokens:     usage.Int64(1_000),
				CacheReadTokens:  usage.Int64(5_000),
				CacheWriteTokens: usage.Int64(0),
				TotalTokens:      usage.Int64(46_000),
				TokenAccuracy:    usage.AccuracyReported,
				Source:           usage.Source{Adapter: "claude-code", AdapterVersion: "test"},
			})
		}
	}
	if _, err := store.Ingest(context.Background(), events); err != nil {
		t.Fatal(err)
	}
}

func getInsightsPage(t *testing.T, server *Server, target string) string {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, target, nil)
	req.Header.Set("Authorization", "Bearer "+testDashboardToken)
	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s status = %d: %s", target, rec.Code, rec.Body.String())
	}
	return rec.Body.String()
}

func TestInsightsPageRendersSuggestionsSection(t *testing.T) {
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	store, err := database.Open(t.TempDir()+"/tokemon.db", catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	seedSuggestionFiringEvents(t, store, now)
	server := newMCPTestServer(t, store, true)

	body := getInsightsPage(t, server, "/insights?from=2027-01-01&to=2027-01-03")
	for _, want := range []string{
		`data-view-id="ins.suggestions"`,
		"Start fresh sooner",
		"tokens involved",
		"/sessions?",
		"tool=claude-code",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("insights page missing %q", want)
		}
	}
	if strings.Contains(body, "you will save") {
		t.Errorf("insights page uses savings promise wording")
	}
}

func TestInsightsPageOmitsSuggestionsWhenEmpty(t *testing.T) {
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	store, err := database.Open(t.TempDir()+"/tokemon.db", catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	seedSuggestionQuietEvents(t, store, now)
	server := newMCPTestServer(t, store, true)

	body := getInsightsPage(t, server, "/insights?from=2027-01-01&to=2027-01-03")
	if strings.Contains(body, `data-view-id="ins.suggestions"`) {
		t.Errorf("insights page rendered the Suggestions section with thin evidence")
	}
	// Neighboring Insights charts still render.
	if !strings.Contains(body, `data-view-id="ins.rhythm-24h"`) && !strings.Contains(body, "When you work") {
		t.Errorf("insights page lost its existing Patterns content")
	}
}

// TestMCPGetUsageSuggestionsParity checks the MCP tool returns the exact same
// structured suggestions the Insights page renders for the same query.
func TestMCPGetUsageSuggestionsParity(t *testing.T) {
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	store, err := database.Open(t.TempDir()+"/tokemon.db", catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	seedSuggestionFiringEvents(t, store, now)
	server := newMCPTestServer(t, store, true)

	// tools/list advertises the new tool.
	rec := postMCP(t, server, `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`, true)
	if !strings.Contains(rec.Body.String(), `"name":"get_usage_suggestions"`) {
		t.Fatalf("tools/list missing get_usage_suggestions: %s", rec.Body.String())
	}

	structured, _ := callMCPTool(t, server, 2, "get_usage_suggestions", `{"from":"2027-01-01","to":"2027-01-03"}`)
	if structured["count"] != float64(1) {
		t.Fatalf("count = %v, want 1: %v", structured["count"], structured)
	}
	suggestions, _ := structured["suggestions"].([]any)
	if len(suggestions) != 1 {
		t.Fatalf("suggestions = %v, want 1 entry", structured["suggestions"])
	}
	entry, _ := suggestions[0].(map[string]any)
	if entry["rule"] != "start-fresh-sooner" || entry["title"] != "Start fresh sooner" {
		t.Errorf("rule/title = %v/%v", entry["rule"], entry["title"])
	}
	if entry["tokens_involved"] != float64(1_000_000) {
		t.Errorf("tokens_involved = %v, want 1000000", entry["tokens_involved"])
	}
	evidence, _ := entry["evidence"].(string)
	if !strings.Contains(evidence, "tokens involved") {
		t.Errorf("evidence missing \"tokens involved\": %q", evidence)
	}
	sessionsURL, _ := entry["sessions_url"].(string)
	if !strings.HasPrefix(sessionsURL, "/sessions?") || !strings.Contains(sessionsURL, "tool=claude-code") {
		t.Errorf("sessions_url = %q, want a filtered /sessions URL", sessionsURL)
	}

	// The page renders the same suggestion for the same window (HTML-escaped).
	body := getInsightsPage(t, server, "/insights?from=2027-01-01&to=2027-01-03")
	for _, want := range []string{"Start fresh sooner", html.EscapeString(evidence), html.EscapeString(sessionsURL)} {
		if !strings.Contains(body, want) {
			t.Errorf("page missing MCP-returned %q (parity broken)", want)
		}
	}

	// Empty evidence returns an empty list, not an error or null.
	quiet := newMCPTestServer(t, func() *database.Store {
		quietStore, err := database.Open(t.TempDir()+"/quiet.db", catalog.Empty())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { quietStore.Close() })
		seedSuggestionQuietEvents(t, quietStore, now)
		return quietStore
	}(), true)
	empty, _ := callMCPTool(t, quiet, 3, "get_usage_suggestions", `{"from":"2027-01-01","to":"2027-01-03"}`)
	if empty["count"] != float64(0) {
		t.Errorf("empty count = %v, want 0: %v", empty["count"], empty)
	}
	if list, ok := empty["suggestions"].([]any); !ok || len(list) != 0 {
		t.Errorf("empty suggestions = %v, want []", empty["suggestions"])
	}
}

func TestViewRegistryIncludesSuggestions(t *testing.T) {
	for _, view := range ViewRegistry() {
		if view.ID == "ins.suggestions" {
			if view.Page != "insights" || view.Template != "insights.html" {
				t.Errorf("ins.suggestions page/template = %q/%q", view.Page, view.Template)
			}
			return
		}
	}
	t.Error("view registry missing ins.suggestions")
}
