package api

import (
	"context"
	"fmt"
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
		`href="#add-machine"`,
		`href="/insights?tab=value"`,
		`href="#views"`,
		`href="#quotas"`,
		`href="#ai-insights"`,
		`href="#backups"`,
		`id="sources"`,
		`id="limits"`,
		`id="system"`,
		`id="quotas-title"`,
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
		`data-settings-task="plans"`, `id="subscriptions"`, `action="/settings/subscriptions"`,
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
	srv.clearOverviewCache()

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
		`href="#machine-health"`,
		`href="#aliases"`,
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

func TestSettingsAliasCollapsingAndThresholds(t *testing.T) {
	store, err := database.Open(t.TempDir()+"/settings-collapse.db", catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	now := time.Now().UTC()
	oldTS := now.AddDate(0, 0, -45)
	recentTS := now.Add(-2 * time.Hour)

	events := []usage.Event{
		{
			SchemaVersion: usage.SchemaVersion, EventID: "col-m-recent-1", Timestamp: recentTS,
			MachineID: "m-1", Provider: "openai", Model: "recent-high", Tool: "codex", AccountKey: "acct-1",
			TotalTokens: usage.Int64(5000), TokenAccuracy: usage.AccuracyReported,
			Source: usage.Source{Adapter: "codex", AdapterVersion: "1"},
		},
		{
			SchemaVersion: usage.SchemaVersion, EventID: "col-m-recent-2", Timestamp: recentTS,
			MachineID: "m-2", Provider: "openai", Model: "recent-low", Tool: "codex", AccountKey: "acct-2",
			TotalTokens: usage.Int64(1000), TokenAccuracy: usage.AccuracyReported,
			Source: usage.Source{Adapter: "codex", AdapterVersion: "1"},
		},
		{
			SchemaVersion: usage.SchemaVersion, EventID: "col-m-old-aliased", Timestamp: oldTS,
			MachineID: "m-3", Provider: "openai", Model: "old-aliased", Tool: "codex", AccountKey: "acct-3",
			TotalTokens: usage.Int64(9000), TokenAccuracy: usage.AccuracyReported,
			Source: usage.Source{Adapter: "codex", AdapterVersion: "1"},
		},
		{
			SchemaVersion: usage.SchemaVersion, EventID: "col-m-old-unaliased", Timestamp: oldTS,
			MachineID: "m-4", Provider: "openai", Model: "old-unaliased", Tool: "codex", AccountKey: "acct-4",
			TotalTokens: usage.Int64(8000), TokenAccuracy: usage.AccuracyReported,
			Source: usage.Source{Adapter: "codex", AdapterVersion: "1"},
		},
		{
			SchemaVersion: usage.SchemaVersion, EventID: "col-m-5", Timestamp: oldTS,
			MachineID: "m-5", Provider: "openai", Model: "recent-low", Tool: "codex", AccountKey: "acct-5",
			TotalTokens: usage.Int64(200), TokenAccuracy: usage.AccuracyReported,
			Source: usage.Source{Adapter: "codex", AdapterVersion: "1"},
		},
	}
	// Add 5 more accounts so Accounts has 10 rows (> 8 threshold): 2 recent, 1 old aliased, 2 old unaliased.
	for i := 6; i <= 10; i++ {
		ts := oldTS
		if i <= 7 {
			ts = recentTS
		}
		events = append(events, usage.Event{
			SchemaVersion: usage.SchemaVersion, EventID: fmt.Sprintf("col-acct-%d", i), Timestamp: ts,
			MachineID: "m-1", Provider: "openai", Model: "recent-high", Tool: "codex",
			AccountKey:  fmt.Sprintf("acct-%d", i),
			TotalTokens: usage.Int64(int64(100 * i)), TokenAccuracy: usage.AccuracyReported,
			Source: usage.Source{Adapter: "codex", AdapterVersion: "1"},
		})
	}
	if _, err := store.Ingest(context.Background(), events); err != nil {
		t.Fatal(err)
	}
	if err := store.SetDisplayAlias(context.Background(), database.AliasKindModel, "old-aliased", "Favorite Old Model"); err != nil {
		t.Fatal(err)
	}
	if err := store.SetDisplayAlias(context.Background(), database.AliasKindAccount, "acct-8", "Legacy Account"); err != nil {
		t.Fatal(err)
	}

	srv, err := newTestServer(store, "settings-collapse-token")
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	rec := httptest.NewRecorder()
	testHandler(srv).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/settings", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /settings = %d", rec.Code)
	}
	body := rec.Body.String()

	modelsBlock := body[strings.Index(body, `id="settings-form-title"`):strings.Index(body, `id="machines-title"`)]
	machinesBlock := body[strings.Index(body, `id="machines-title"`):strings.Index(body, `id="accounts-title"`)]
	accountsBlock := body[strings.Index(body, `id="accounts-title"`):strings.Index(body, `class="save-aliases"`)]

	// Models: old-unaliased is inside <details data-alias-more="models">, while recent + old-aliased stay visible outside.
	modelsDetailsIdx := strings.Index(modelsBlock, `data-alias-more="models"`)
	if modelsDetailsIdx < 0 || !strings.Contains(modelsBlock, "1 more model") {
		t.Fatalf("expected 1 more model collapsed details, got: %s", modelsBlock)
	}
	modelsPrimary := modelsBlock[:modelsDetailsIdx]
	modelsCollapsed := modelsBlock[modelsDetailsIdx:]
	for _, want := range []string{`data-identity="old-aliased"`, `data-identity="recent-high"`, `data-identity="recent-low"`} {
		if !strings.Contains(modelsPrimary, want) {
			t.Fatalf("models primary missing %s", want)
		}
	}
	if strings.Contains(modelsPrimary, `data-identity="old-unaliased"`) || !strings.Contains(modelsCollapsed, `data-identity="old-unaliased"`) {
		t.Fatalf("old-unaliased should be inside collapsed models details")
	}

	// Machines: 5 <= 8 rows, so nothing is collapsed even though some machines are >30d old.
	if strings.Contains(machinesBlock, `data-alias-more="machines"`) {
		t.Fatalf("machines <= 8 rows should not collapse")
	}

	// Accounts: 10 > 8 rows; acct-3, acct-4, acct-5, acct-9, acct-10 are >30d and unaliased (5 collapsed).
	acctDetailsIdx := strings.Index(accountsBlock, `data-alias-more="accounts"`)
	if acctDetailsIdx < 0 || !strings.Contains(accountsBlock, "5 more accounts") {
		t.Fatalf("expected 5 more accounts collapsed details, got: %s", accountsBlock)
	}
	acctPrimary := accountsBlock[:acctDetailsIdx]
	acctCollapsed := accountsBlock[acctDetailsIdx:]
	for _, want := range []string{`data-identity="acct-1"`, `data-identity="acct-2"`, `data-identity="acct-6"`, `data-identity="acct-7"`, `data-identity="acct-8"`} {
		if !strings.Contains(acctPrimary, want) {
			t.Fatalf("accounts primary missing %s", want)
		}
	}
	if !strings.Contains(acctCollapsed, `data-identity="acct-9"`) || !strings.Contains(acctCollapsed, `data-identity="acct-10"`) {
		t.Fatalf("old unaliased accounts should be inside collapsed accounts details")
	}
}

func TestLargeAliasListKeepsEveryEditableRow(t *testing.T) {
	var rows []aliasRow
	for i := 0; i < 12; i++ {
		rows = append(rows, aliasRow{Identity: fmt.Sprint(i), Alias: "custom"})
	}
	rows = append(rows, aliasRow{Identity: "old"})
	primary, more := partitionAliasRows(rows, nil, 8, false)
	if len(primary) != 6 || len(more) != 7 || more[0].Identity != "6" || more[6].Identity != "old" {
		t.Fatalf("unexpected alias preview: %v, %v", primary, more)
	}
	for i, row := range append(primary, more...) {
		if row.Index != i {
			t.Fatalf("row %d has form index %d", i, row.Index)
		}
	}
}
