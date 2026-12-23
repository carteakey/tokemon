package api

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tokemon/tokemon/internal/catalog"
	"github.com/tokemon/tokemon/internal/database"
	"github.com/tokemon/tokemon/internal/usage"
)

func TestViewRegistryIntegrity(t *testing.T) {
	registry := ViewRegistry()
	if len(registry) == 0 {
		t.Fatal("view registry is empty")
	}
	idPattern := regexp.MustCompile(`^[a-z]+\.[a-z0-9-]+$`)
	seen := make(map[string]bool, len(registry))
	templateCache := make(map[string]string)

	for _, spec := range registry {
		if !idPattern.MatchString(spec.ID) {
			t.Errorf("invalid view ID format %q", spec.ID)
		}
		if seen[spec.ID] {
			t.Errorf("duplicate view ID %q", spec.ID)
		}
		seen[spec.ID] = true

		content, ok := templateCache[spec.Template]
		if !ok {
			raw, err := os.ReadFile(filepath.Join("templates", spec.Template))
			if err != nil {
				t.Fatalf("read template %s for %s: %v", spec.Template, spec.ID, err)
			}
			content = string(raw)
			templateCache[spec.Template] = content
		}
		attr := `data-view-id="` + spec.ID + `"`
		if !strings.Contains(content, attr) {
			t.Errorf("template %s missing %s", spec.Template, attr)
		}
		if !spec.AlwaysEnabled {
			gate := `.ViewEnabled "` + spec.ID + `"`
			if !strings.Contains(content, gate) {
				t.Errorf("template %s missing %s", spec.Template, gate)
			}
		}
	}
}

func TestViewsInventoryAPIAndSettingsToggle(t *testing.T) {
	store, err := database.Open(filepath.Join(t.TempDir(), "views-api.db"), catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	if _, err := store.Ingest(context.Background(), []usage.Event{{
		SchemaVersion: usage.SchemaVersion,
		EventID:       "view-ev-1",
		Timestamp:     time.Now().UTC(),
		MachineID:     "box-1",
		Provider:      "openai",
		Model:         "gpt-5",
		Tool:          "codex",
		TotalTokens:   usage.Int64(1200),
		TokenAccuracy: usage.AccuracyReported,
		Source:        usage.Source{Adapter: "codex", AdapterVersion: "1"},
	}}); err != nil {
		t.Fatal(err)
	}

	srv, err := NewWithConfig(store, Config{
		IngestToken:    "views-ingest",
		DashboardToken: testDashboardToken,
		EnableTokedex:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	handler := testHandler(srv)

	// 1. Initial GET /api/v1/views lists full inventory, all enabled.
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/views", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/views = %d", rec.Code)
	}
	var inv viewInventoryResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &inv); err != nil {
		t.Fatal(err)
	}
	if inv.ShowViewIDs {
		t.Fatal("expected initial show_view_ids=false")
	}
	if len(inv.Views) != len(ViewRegistry()) {
		t.Fatalf("view count = %d, want %d", len(inv.Views), len(ViewRegistry()))
	}

	// 2. Prime overview HTML cache before toggling views.
	warmRec := httptest.NewRecorder()
	handler.ServeHTTP(warmRec, httptest.NewRequest(http.MethodGet, "/", nil))
	if warmRec.Code != http.StatusOK || !strings.Contains(warmRec.Body.String(), `data-view-id="ov.hero"`) {
		t.Fatalf("warm / failed or missing ov.hero: %d", warmRec.Code)
	}

	// 3. Hide the recent-sessions group via POST /settings/views.
	disabledSet := map[string]bool{"ov.recent-sessions": true}
	form := url.Values{
		"csrf_token": {srv.csrfToken()},
		"action":     {"save"},
		"group":      {"activity", "share", "advanced"},
		"was_shown":  {"activity", "share", "recent", "advanced"},
	}
	saveReq := httptest.NewRequest(http.MethodPost, "/settings/views", strings.NewReader(form.Encode()))
	saveReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	saveReq.Header.Set("Origin", "http://example.com")
	saveReq.Host = "example.com"
	saveRec := httptest.NewRecorder()
	handler.ServeHTTP(saveRec, saveReq)
	if saveRec.Code != http.StatusSeeOther || saveRec.Header().Get("Location") != "/settings?views_saved=1#views" {
		t.Fatalf("POST /settings/views = %d %q", saveRec.Code, saveRec.Header().Get("Location"))
	}

	// 4. Verify the hidden group is gone from /, while other views remain.
	ovRec := httptest.NewRecorder()
	handler.ServeHTTP(ovRec, httptest.NewRequest(http.MethodGet, "/", nil))
	ovBody := ovRec.Body.String()
	if strings.Contains(ovBody, `data-view-id="ov.recent-sessions"`) {
		t.Fatal("hidden ov.recent-sessions still rendered on /")
	}
	if !strings.Contains(ovBody, `data-view-id="ov.stats"`) {
		t.Fatal("enabled ov.stats missing on /")
	}

	// 5. Verify /api/v1/views reports disabled state and /settings stays reachable.
	rec2 := httptest.NewRecorder()
	handler.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/api/v1/views", nil))
	var inv2 viewInventoryResponse
	if err := json.Unmarshal(rec2.Body.Bytes(), &inv2); err != nil {
		t.Fatal(err)
	}
	for _, item := range inv2.Views {
		wantEnabled := !disabledSet[item.ID]
		if item.Enabled != wantEnabled {
			t.Errorf("view %s enabled=%v, want %v", item.ID, item.Enabled, wantEnabled)
		}
	}

	setRec := httptest.NewRecorder()
	handler.ServeHTTP(setRec, httptest.NewRequest(http.MethodGet, "/settings", nil))
	setBody := setRec.Body.String()
	for _, want := range []string{`data-view-id="set.views"`, "Restore defaults", "<summary>Diagnostics</summary>", `name="group" value="recent">`} {
		if !strings.Contains(setBody, want) {
			t.Fatalf("settings missing %q", want)
		}
	}

	// 6. Reset restores all views.
	resetForm := url.Values{"csrf_token": {srv.csrfToken()}, "action": {"reset"}}
	resetReq := httptest.NewRequest(http.MethodPost, "/settings/views", strings.NewReader(resetForm.Encode()))
	resetReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resetReq.Header.Set("Origin", "http://example.com")
	resetReq.Host = "example.com"
	resetRec := httptest.NewRecorder()
	handler.ServeHTTP(resetRec, resetReq)
	if resetRec.Code != http.StatusSeeOther || resetRec.Header().Get("Location") != "/settings?views_saved=reset#views" {
		t.Fatalf("reset POST /settings/views = %d %q", resetRec.Code, resetRec.Header().Get("Location"))
	}
	ovReset := httptest.NewRecorder()
	handler.ServeHTTP(ovReset, httptest.NewRequest(http.MethodGet, "/", nil))
	if !strings.Contains(ovReset.Body.String(), `data-view-id="ov.recent-sessions"`) {
		t.Fatal("ov.recent-sessions not restored after reset")
	}
}

func TestViewInspectorToggleAndCSRF(t *testing.T) {
	store, err := database.Open(filepath.Join(t.TempDir(), "views-inspector.db"), catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	srv, err := NewWithConfig(store, Config{
		IngestToken:    "views-ingest",
		DashboardToken: testDashboardToken,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	handler := testHandler(srv)

	// Missing CSRF token is rejected.
	badReq := httptest.NewRequest(http.MethodPost, "/api/v1/views/inspector", strings.NewReader(`{"show_view_ids":true}`))
	badReq.Header.Set("Content-Type", "application/json")
	badRec := httptest.NewRecorder()
	handler.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusForbidden {
		t.Fatalf("inspector without CSRF = %d, want 403", badRec.Code)
	}

	// Valid toggle enables data-show-view-ids="1" across pages.
	onReq := httptest.NewRequest(http.MethodPost, "/api/v1/views/inspector", strings.NewReader(`{"show_view_ids":true}`))
	onReq.Header.Set("Content-Type", "application/json")
	onReq.Header.Set("X-CSRF-Token", srv.csrfToken())
	onReq.Header.Set("Origin", "http://example.com")
	onReq.Host = "example.com"
	onRec := httptest.NewRecorder()
	handler.ServeHTTP(onRec, onReq)
	if onRec.Code != http.StatusOK {
		t.Fatalf("inspector enable = %d: %s", onRec.Code, onRec.Body.String())
	}

	for _, path := range []string{"/", "/settings"} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if !strings.Contains(rec.Body.String(), `data-show-view-ids="1"`) {
			t.Errorf("%s missing data-show-view-ids=\"1\" when inspector enabled", path)
		}
	}

	// Toggle back off.
	offReq := httptest.NewRequest(http.MethodPost, "/api/v1/views/inspector", strings.NewReader(`{"show_view_ids":false}`))
	offReq.Header.Set("Content-Type", "application/json")
	offReq.Header.Set("X-CSRF-Token", srv.csrfToken())
	offReq.Header.Set("Origin", "http://example.com")
	offReq.Host = "example.com"
	offRec := httptest.NewRecorder()
	handler.ServeHTTP(offRec, offReq)
	if offRec.Code != http.StatusOK {
		t.Fatalf("inspector disable = %d", offRec.Code)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if strings.Contains(rec.Body.String(), `data-show-view-ids="1"`) {
		t.Error("/ still has data-show-view-ids=\"1\" after disabling")
	}
}

func TestUnifiedUsageBreakdownAndShareBackwardCompatibility(t *testing.T) {
	store, err := database.Open(filepath.Join(t.TempDir(), "views-usage-compat.db"), catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	if _, err := store.Ingest(context.Background(), []usage.Event{{
		SchemaVersion: usage.SchemaVersion,
		EventID:       "compat-ev-1",
		Timestamp:     time.Now().UTC(),
		MachineID:     "box-1",
		Project:       "tokemon",
		Provider:      "openai",
		Model:         "gpt-5",
		Tool:          "codex",
		TotalTokens:   usage.Int64(1200),
		TokenAccuracy: usage.AccuracyReported,
		Source:        usage.Source{Adapter: "codex", AdapterVersion: "1"},
	}}); err != nil {
		t.Fatal(err)
	}

	srv, err := NewWithConfig(store, Config{
		IngestToken:    "views-compat",
		DashboardToken: testDashboardToken,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	handler := testHandler(srv)

	// 1. Disabling ov.share only keeps Totals visible and hides Over time toggle & share pane.
	if _, err := store.SaveViewPreferences(context.Background(), []string{"ov.share"}, false); err != nil {
		t.Fatal(err)
	}
	srv.setCachedViewPreferences(database.ViewPreferences{Disabled: map[string]bool{"ov.share": true}})
	srv.dropOverviewHTMLCache()

	rec1 := httptest.NewRecorder()
	handler.ServeHTTP(rec1, httptest.NewRequest(http.MethodGet, "/", nil))
	body1 := rec1.Body.String()
	if !strings.Contains(body1, `data-view-id="ov.breakdown"`) || !strings.Contains(body1, `data-usage-panel="totals"`) {
		t.Fatal("expected ov.breakdown totals pane when only ov.share is disabled")
	}
	if strings.Contains(body1, `data-view-id="ov.share"`) || strings.Contains(body1, `data-usage-mode="share"`) {
		t.Fatal("expected ov.share and Over time toggle to be hidden when ov.share is disabled")
	}

	// 2. A stored ov.breakdown preference no longer hides the primary totals pane.
	if _, err := store.SaveViewPreferences(context.Background(), []string{"ov.breakdown", "ov.share"}, false); err != nil {
		t.Fatal(err)
	}
	srv.setCachedViewPreferences(database.ViewPreferences{Disabled: map[string]bool{"ov.breakdown": true, "ov.share": true}})
	srv.dropOverviewHTMLCache()

	rec2 := httptest.NewRecorder()
	handler.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/", nil))
	body2 := rec2.Body.String()
	if !strings.Contains(body2, `data-view-id="ov.breakdown"`) || strings.Contains(body2, `data-view-id="ov.share"`) {
		t.Fatal("expected totals pane without the share pane")
	}
}

func TestViewGroupSaveMergesOnlyEditedGroups(t *testing.T) {
	store, err := database.Open(filepath.Join(t.TempDir(), "views-merge.db"), catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	// Stored per-view choices: Tokedex (disabled feature), an ungrouped view,
	// and one member of the advanced group.
	stored := []string{"dex.whatif", "dex.legend", "ov.hero", "ins.cache-survival"}
	if _, err := store.SaveViewPreferences(context.Background(), stored, true); err != nil {
		t.Fatal(err)
	}
	srv, err := NewWithConfig(store, Config{IngestToken: "views-merge", DashboardToken: testDashboardToken})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	handler := testHandler(srv)

	post := func(form url.Values) {
		t.Helper()
		form.Set("csrf_token", srv.csrfToken())
		req := httptest.NewRequest(http.MethodPost, "/settings/views", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", "http://example.com")
		req.Host = "example.com"
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusSeeOther {
			t.Fatalf("POST /settings/views = %d: %s", rec.Code, rec.Body.String())
		}
	}
	assertStored := func(showIDs bool, want ...string) {
		t.Helper()
		prefs, err := store.GetViewPreferences(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		got := slices.Sorted(maps.Keys(prefs.Disabled))
		slices.Sort(want)
		if !slices.Equal(got, want) || prefs.ShowIDs != showIDs {
			t.Fatalf("stored = %v showIDs=%v, want %v showIDs=%v", got, prefs.ShowIDs, want, showIDs)
		}
	}

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/settings", nil))
	body := rec.Body.String()
	for _, want := range []string{"Partly hidden", "1 other panel hidden"} {
		if !strings.Contains(body, want) {
			t.Errorf("settings missing %q", want)
		}
	}
	if strings.Contains(body, `href="/tokedex"`) {
		t.Error("disabled Tokedex is linked from settings")
	}

	all := []string{"activity", "share", "recent", "advanced"}
	// Saving an untouched form changes nothing, including a partly hidden group.
	post(url.Values{"action": {"save"}, "group": all, "was_shown": all})
	assertStored(true, stored...)

	// Editing one group leaves every other preference alone.
	post(url.Values{"action": {"save"}, "group": {"share", "recent", "advanced"}, "was_shown": all})
	assertStored(true, append([]string{"ov.activity"}, stored...)...)

	post(url.Values{"action": {"save"}, "group": {"share", "recent"}, "was_shown": {"share", "recent", "advanced"}})
	assertStored(true, "dex.whatif", "dex.legend", "ov.hero", "ov.activity",
		"ins.session-types", "ins.cache-survival", "ins.context-bloat", "ins.reasoning-cost", "ins.quota-burn", "ins.harness-roi")

	post(url.Values{"action": {"save"}, "group": all, "was_shown": {"share", "recent"}})
	assertStored(true, "dex.whatif", "dex.legend", "ov.hero")

	// The inspector form changes only the inspector.
	post(url.Values{"action": {"inspector"}})
	assertStored(false, "dex.whatif", "dex.legend", "ov.hero")

	post(url.Values{"action": {"reset"}})
	assertStored(false)
}

func TestOverviewLinksMachineProblemsOnlyWhenNeeded(t *testing.T) {
	fresh := database.MachineSourceHealth{Adapter: "codex", State: "Fresh"}
	errored := database.MachineSourceHealth{Adapter: "codex", State: "Fresh", LastErrorClass: "parse"}
	for _, tc := range []struct {
		name    string
		machine database.MachineInfo
		want    int
	}{
		{"healthy", database.MachineInfo{Status: "Connected", Sources: []database.MachineSourceHealth{fresh}}, 0},
		{"late heartbeat only", database.MachineInfo{Status: "Stale"}, 0},
		{"offline", database.MachineInfo{Status: "Offline"}, 1},
		{"source errors", database.MachineInfo{Status: "Connected", SourceErrorCount: 1}, 1},
		{"errored source", database.MachineInfo{Status: "Connected", Sources: []database.MachineSourceHealth{errored}}, 1},
		{"stale source", database.MachineInfo{Status: "Connected", Sources: []database.MachineSourceHealth{{Adapter: "codex", State: "Stale"}}}, 1},
	} {
		if got := machinesNeedingAttention([]database.MachineInfo{tc.machine}); got != tc.want {
			t.Errorf("%s: machinesNeedingAttention = %d, want %d", tc.name, got, tc.want)
		}
	}

	store, err := database.Open(filepath.Join(t.TempDir(), "views-alert.db"), catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	srv, err := NewWithConfig(store, Config{IngestToken: "views-alert", DashboardToken: testDashboardToken})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	for count, want := range map[int]string{
		0: `<div class="machine-alert"></div>`,
		1: `href="/settings#machine-health">1 machine needs attention`,
		2: `href="/settings#machine-health">2 machines need attention`,
	} {
		var buffer strings.Builder
		if err := srv.template.ExecuteTemplate(&buffer, "dashboard", dashboardPage{MachineProblems: count}); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(buffer.String(), want) {
			t.Errorf("count %d: overview missing %q", count, want)
		}
	}
}

func TestOverviewServesMachineProblemLink(t *testing.T) {
	for _, tc := range []struct {
		name         string
		sourceErrors int
		want         string
	}{
		{"healthy", 0, `<div class="machine-alert"></div>`},
		{"source error", 1, `href="/settings#machine-health">1 machine needs attention`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, err := database.Open(filepath.Join(t.TempDir(), "views-served-alert.db"), catalog.Empty())
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			if err := store.RecordHeartbeat(context.Background(), database.AgentHeartbeat{MachineID: "box-1", SourceCount: 1, SourceErrorCount: tc.sourceErrors}); err != nil {
				t.Fatal(err)
			}
			srv, err := NewWithConfig(store, Config{IngestToken: "views-alert", DashboardToken: testDashboardToken})
			if err != nil {
				t.Fatal(err)
			}
			defer srv.Close()
			handler := testHandler(srv)
			for _, path := range []string{"/", "/?period=7d"} {
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
				if !strings.Contains(rec.Body.String(), tc.want) {
					t.Errorf("GET %s = %d, missing %q", path, rec.Code, tc.want)
				}
			}
		})
	}
}
