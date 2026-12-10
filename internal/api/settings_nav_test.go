package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/tokemon/tokemon/internal/catalog"
	"github.com/tokemon/tokemon/internal/database"
	"github.com/tokemon/tokemon/internal/usage"
)

func TestChromeNavConsolidationAndActiveNavMapping(t *testing.T) {
	store, err := database.Open(t.TempDir()+"/nav-chrome.db", catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	if _, err := store.Ingest(context.Background(), []usage.Event{{
		SchemaVersion: usage.SchemaVersion,
		EventID:       "nav-ev-1",
		Timestamp:     time.Now().UTC(),
		MachineID:     "nav-box",
		Provider:      "openai",
		Model:         "gpt-5",
		Tool:          "codex",
		TotalTokens:   usage.Int64(100),
		TokenAccuracy: usage.AccuracyReported,
		Source:        usage.Source{Adapter: "codex", AdapterVersion: "1"},
	}}); err != nil {
		t.Fatal(err)
	}

	srv, err := NewWithConfig(store, Config{
		IngestToken:    "nav-ingest",
		DashboardToken: testDashboardToken,
		EnableTokedex:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	navRe := regexp.MustCompile(`(?s)<nav class="nav"[^>]*>(.*?)</nav>`)
	linkRe := regexp.MustCompile(`<a\b[^>]*>.*?</a>`)

	cases := []struct {
		path         string
		wantActive   string
		wantSettings bool
	}{
		{"/", "/", false},
		{"/analytics", "/", false},
		{"/insights", "/insights", false},
		{"/plans", "/insights", false},
		{"/sessions", "/sessions", false},
		{"/tokedex", "/tokedex", false},
		{"/settings", "", true},
	}

	for _, tc := range cases {
		rec := httptest.NewRecorder()
		testHandler(srv).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d", tc.path, rec.Code)
		}
		body := rec.Body.String()
		m := navRe.FindStringSubmatch(body)
		if len(m) < 2 {
			t.Fatalf("%s missing <nav class=\"nav\">", tc.path)
		}
		nav := m[1]
		if strings.Contains(nav, `href="/analytics"`) || strings.Contains(nav, `href="/plans"`) {
			t.Fatalf("%s nav still contains removed /analytics or /plans link: %s", tc.path, nav)
		}
		// Check exact link order: Overview, Insights, Sessions, Tokedex.
		idxOverview := strings.Index(nav, `href="/"`)
		idxInsights := strings.Index(nav, `href="/insights"`)
		idxSessions := strings.Index(nav, `href="/sessions"`)
		idxTokedex := strings.Index(nav, `href="/tokedex"`)
		if !(idxOverview >= 0 && idxOverview < idxInsights && idxInsights < idxSessions && idxSessions < idxTokedex) {
			t.Fatalf("%s nav order unexpected (overview=%d insights=%d sessions=%d tokedex=%d)", tc.path, idxOverview, idxInsights, idxSessions, idxTokedex)
		}
		links := linkRe.FindAllString(nav, -1)
		activeCount := 0
		for _, link := range links {
			if strings.Contains(link, " active") || strings.Contains(link, `aria-current="page"`) {
				activeCount++
				if tc.wantActive == "" || !strings.Contains(link, `href="`+tc.wantActive+`"`) {
					t.Fatalf("%s highlighted wrong nav link %s (want %q)", tc.path, link, tc.wantActive)
				}
				if !strings.Contains(link, `aria-current="page"`) {
					t.Fatalf("%s active nav link missing aria-current=\"page\": %s", tc.path, link)
				}
			}
		}
		if tc.wantActive != "" && activeCount != 1 {
			t.Fatalf("%s active nav count = %d, want 1", tc.path, activeCount)
		}
		if tc.wantActive == "" && activeCount != 0 {
			t.Fatalf("%s active nav count = %d, want 0", tc.path, activeCount)
		}
		settingsActive := strings.Contains(body, `class="settings-link active" href="/settings" aria-label="Settings"`) &&
			strings.Contains(body, `href="/settings" aria-label="Settings" title="Settings" data-tooltip="Settings" aria-current="page"`)
		if settingsActive != tc.wantSettings {
			t.Fatalf("%s settings-link active=%v, want %v", tc.path, settingsActive, tc.wantSettings)
		}
	}
}

func TestSettingsRegroupedSectionsMachineHealthAndEmptyPanelHiding(t *testing.T) {
	store, err := database.Open(t.TempDir()+"/settings-regroup.db", catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	srv, err := newTestServer(store, "settings-regroup-token")
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	// Empty DB: machine health, empty alias lists, and zero-value subscription KPIs are hidden;
	// configuration forms and backup status remain visible.
	emptyRec := httptest.NewRecorder()
	testHandler(srv).ServeHTTP(emptyRec, httptest.NewRequest(http.MethodGet, "/settings", nil))
	if emptyRec.Code != http.StatusOK {
		t.Fatalf("empty GET /settings = %d", emptyRec.Code)
	}
	emptyBody := emptyRec.Body.String()
	for _, want := range []string{
		`href="#sources"`,
		`href="#limits"`,
		`href="#system"`,
		`id="sources"`,
		`id="limits"`,
		`id="system"`,
		`id="quotas-title"`,
		`id="subscriptions"`,
		`id="subscriptions-title"`,
		`id="ai-insights"`,
		`id="ai-insights-title"`,
		`id="backup-title"`,
		`<summary>How this is calculated</summary>`,
	} {
		if !strings.Contains(emptyBody, want) {
			t.Fatalf("empty /settings missing %q", want)
		}
	}
	for _, hidden := range []string{
		`id="machine-health"`,
		`class="subs-summary"`,
		`No machine heartbeats yet.`,
		`No models recorded yet.`,
		`No machines recorded yet.`,
	} {
		if strings.Contains(emptyBody, hidden) {
			t.Fatalf("empty /settings rendered empty-only element %q", hidden)
		}
	}

	// Seed a heartbeat with sources, an event, and a machine alias: Machine health appears inside #sources.
	now := time.Now().UTC()
	fresh := now.Add(-1 * time.Minute)
	if err := store.RecordHeartbeat(context.Background(), database.AgentHeartbeat{
		MachineID:       "m-regroup",
		OperatingSystem: "darwin",
		Architecture:    "arm64",
		SourceCount:     1,
		Sources: []database.AgentSourceHealth{
			{Adapter: "codex", SourceHash: "src-1", LastSuccessfulSync: &fresh},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Ingest(context.Background(), []usage.Event{{
		SchemaVersion: usage.SchemaVersion,
		EventID:       "regroup-ev-1",
		Timestamp:     now.Add(-30 * time.Second),
		MachineID:     "m-regroup",
		Provider:      "openai",
		Model:         "gpt-5",
		Tool:          "codex",
		TotalTokens:   usage.Int64(500),
		TokenAccuracy: usage.AccuracyReported,
		Source:        usage.Source{Adapter: "codex", AdapterVersion: "1"},
	}}); err != nil {
		t.Fatal(err)
	}
	if err := store.SetDisplayAlias(context.Background(), database.AliasKindMachine, "m-regroup", "Regroup Mac"); err != nil {
		t.Fatal(err)
	}
	srv.invalidateOverviewCache()

	popRec := httptest.NewRecorder()
	testHandler(srv).ServeHTTP(popRec, httptest.NewRequest(http.MethodGet, "/settings", nil))
	if popRec.Code != http.StatusOK {
		t.Fatalf("populated GET /settings = %d", popRec.Code)
	}
	popBody := popRec.Body.String()
	sourcesIdx := strings.Index(popBody, `id="sources"`)
	healthIdx := strings.Index(popBody, `id="machine-health"`)
	limitsIdx := strings.Index(popBody, `id="limits"`)
	systemIdx := strings.Index(popBody, `id="system"`)
	if !(sourcesIdx >= 0 && sourcesIdx < healthIdx && healthIdx < limitsIdx && limitsIdx < systemIdx) {
		t.Fatalf("regrouped section order invalid: sources=%d health=%d limits=%d system=%d", sourcesIdx, healthIdx, limitsIdx, systemIdx)
	}
	for _, want := range []string{
		`id="health-title"`,
		`table class="health-table"`,
		`data-machine="m-regroup"`,
		`Regroup Mac`,
		`href="/api/v1/machines"`,
		`id="settings-form-title"`,
		`id="machines-title"`,
	} {
		if !strings.Contains(popBody, want) {
			t.Fatalf("populated /settings missing %q", want)
		}
	}
}
