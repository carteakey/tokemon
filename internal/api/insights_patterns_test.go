package api

import (
	"context"
	"encoding/json"
	"html"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tokemon/tokemon/internal/database"
	"github.com/tokemon/tokemon/internal/usage"
)

func TestInsightsPatternsFindingsAndReportActions(t *testing.T) {
	store, err := database.Open(filepath.Join(t.TempDir(), "tokemon.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	now := time.Now().UTC().Add(-time.Hour)
	var events []usage.Event
	for index, machine := range []string{"laptop", "desktop", "desktop"} {
		id := machine + "-" + strconv.Itoa(index)
		events = append(events, usage.Event{
			SchemaVersion: usage.SchemaVersion, EventID: id, SessionID: id, Timestamp: now.Add(time.Duration(index) * time.Minute),
			MachineID: machine, Provider: "openai", Model: "gpt-5.4", Tool: "codex",
			TotalTokens: usage.Int64(int64(100 * (index + 1))), TokenAccuracy: usage.AccuracyReported,
			Source: usage.Source{Adapter: "codex", AdapterVersion: "test"},
		})
	}
	if res, err := store.Ingest(context.Background(), events); err != nil || res.Accepted != len(events) {
		t.Fatal(res.Errors, err)
	}
	server, err := newTestServer(store, "")
	if err != nil {
		t.Fatal(err)
	}
	get := func(path string) string {
		t.Helper()
		rec := httptest.NewRecorder()
		testHandler(server).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d: %s", path, rec.Code, rec.Body.String())
		}
		return rec.Body.String()
	}

	patterns := get("/insights?period=7d&machine=desktop")
	if got := strings.Count(patterns, `class="insight-card"`); got < 1 || got > insightFindingsLimit {
		t.Fatalf("findings = %d, want 1..%d", got, insightFindingsLimit)
	}
	findings := strings.Index(patterns, `<details class="events-details insight-cards"`)
	if chart := strings.Index(patterns, `id="when-you-work"`); chart < 0 || findings < chart {
		t.Fatal("Patterns should lead with the chart and keep findings in a disclosure")
	}
	for _, want := range []string{`href="#when-you-work"`, `href="/sessions?machine=desktop&amp;period=7d"`, "All 2 sessions had one recorded event each."} {
		if !strings.Contains(patterns, want) {
			t.Errorf("Patterns missing %q", want)
		}
	}

	for _, path := range []string{"/insights?machine=desktop", "/insights?tab=efficiency", "/insights?tab=value", "/plans"} {
		body := get(path)
		for _, action := range []string{`action="/insights/reports/generate"`, `href="/api/v1/insights/brief?`} {
			if strings.Contains(body, action) {
				t.Errorf("%s offers report action %s", path, action)
			}
		}
	}

	reports := get("/insights?tab=reports&period=7d&machine=laptop")
	if !strings.Contains(reports, `action="/insights/reports/generate"`) || !strings.Contains(reports, "Export brief (JSON)") {
		t.Fatal("Reports is missing its report actions")
	}
	href := regexp.MustCompile(`href="(/api/v1/insights/brief\?[^"]*)"`).FindStringSubmatch(reports)
	if href == nil {
		t.Fatal("Reports has no brief link")
	}
	var brief insightsBriefPayload
	if err := json.Unmarshal([]byte(get(html.UnescapeString(href[1]))), &brief); err != nil {
		t.Fatal(err)
	}
	if quality := brief.Insights.DataQuality; quality.KnownTokens != 100 || quality.KnownEvents != 1 {
		t.Fatalf("laptop brief exported %d tokens / %d events, want 100 / 1", quality.KnownTokens, quality.KnownEvents)
	}
}

func TestBuildEventsPerSession(t *testing.T) {
	build := func(events int64, sessions ...int64) *eventsPerSession {
		forensics := &database.InsightsForensics{}
		for _, n := range sessions {
			forensics.SessionArchetypes = append(forensics.SessionArchetypes, database.SessionArchetypeRow{Sessions: n})
			forensics.ModelSwitches.TotalSessions += n
		}
		return buildEventsPerSession(database.Insights{Forensics: forensics, DataQuality: database.InsightDataQuality{KnownEvents: events}})
	}
	for _, tc := range []struct {
		events   int64
		sessions []int64
		want     string
	}{
		{65, []int64{65, 0, 0, 0}, "All 65 sessions had one recorded event each."},
		{90, []int64{65, 0, 0, 0}, "All 65 sessions had 1–4 recorded events each."},
		{200, []int64{0, 0, 0, 2}, "All 2 sessions had 61 or more recorded events each."},
		{1, []int64{1, 0, 0, 0}, "The 1 session had one recorded event."},
		{9, []int64{0, 1, 0, 0}, "The 1 session had 5–20 recorded events."},
		{9, []int64{1, 1, 0, 0}, ""},
	} {
		if got := build(tc.events, tc.sessions...).Sentence; got != tc.want {
			t.Errorf("events %d sessions %v: sentence = %q, want %q", tc.events, tc.sessions, got, tc.want)
		}
	}
	if buckets := build(9, 1, 0, 1, 0).Buckets; len(buckets) != 2 || buckets[1].Events != "21–60" {
		t.Errorf("buckets = %+v, want the two non-empty ranges", buckets)
	}
}

func TestBuildEventsPerSessionComparisonShares(t *testing.T) {
	result := database.Insights{
		Forensics: &database.InsightsForensics{
			ModelSwitches: database.ModelSwitchSummary{TotalSessions: 4},
			SessionArchetypes: []database.SessionArchetypeRow{
				{Sessions: 2, SessionShare: .5},
				{Sessions: 2, SessionShare: .5, Tokens: 900, TokenShare: 1},
			},
		},
	}
	view := buildEventsPerSession(result)
	if view == nil || len(view.Buckets) != 2 || view.TopByTokens.Events != "5–20" {
		t.Fatalf("view = %+v, want two buckets with known token share", view)
	}
	if view.Buckets[0].SessionShare == view.Buckets[0].TokenShare {
		t.Fatalf("session share and token share must remain distinct: %+v", view.Buckets[0])
	}
}

func TestBuildEventsPerSessionComparisonKeepsMissingTokenShareUnknown(t *testing.T) {
	result := database.Insights{
		Forensics: &database.InsightsForensics{
			ModelSwitches: database.ModelSwitchSummary{TotalSessions: 3},
			SessionArchetypes: []database.SessionArchetypeRow{
				{Label: "short", Sessions: 2},
				{Label: "medium", Sessions: 1},
			},
		},
	}

	view := buildEventsPerSession(result)
	if view == nil || len(view.Buckets) != 2 || view.TopByTokens.Tokens != 0 {
		t.Fatalf("view = %+v, want two buckets with unknown token share", view)
	}
}
