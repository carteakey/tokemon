package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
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

	// 3. Disable ov.hero, ov.trend, and ins.ai-recap via POST /settings/views.
	disabledSet := map[string]bool{"ov.hero": true, "ov.trend": true, "ins.ai-recap": true}
	form := url.Values{
		"csrf_token": {srv.csrfToken()},
		"action":     {"save"},
	}
	for _, spec := range ViewRegistry() {
		if spec.AlwaysEnabled || disabledSet[spec.ID] {
			continue
		}
		form.Add("enabled_view", spec.ID)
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

	// 4. Verify disabled views are hidden on / and /insights, while enabled views remain.
	ovRec := httptest.NewRecorder()
	handler.ServeHTTP(ovRec, httptest.NewRequest(http.MethodGet, "/", nil))
	ovBody := ovRec.Body.String()
	if strings.Contains(ovBody, `data-view-id="ov.hero"`) || strings.Contains(ovBody, `data-view-id="ov.trend"`) {
		t.Fatal("disabled overview views still rendered on /")
	}
	if !strings.Contains(ovBody, `data-view-id="ov.stats"`) {
		t.Fatal("enabled ov.stats missing on /")
	}

	insRec := httptest.NewRecorder()
	handler.ServeHTTP(insRec, httptest.NewRequest(http.MethodGet, "/insights?tab=reports", nil))
	insBody := insRec.Body.String()
	if strings.Contains(insBody, `data-view-id="ins.ai-recap"`) {
		t.Fatal("disabled ins.ai-recap still rendered")
	}
	if !strings.Contains(insBody, `data-view-id="ins.reports"`) {
		t.Fatal("enabled ins.reports missing")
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
	if !strings.Contains(setBody, `data-view-id="set.views"`) || !strings.Contains(setBody, `<strong>3</strong> views currently hidden`) {
		t.Fatalf("settings missing set.views or disabled count")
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
	if !strings.Contains(ovReset.Body.String(), `data-view-id="ov.hero"`) {
		t.Fatal("ov.hero not restored after reset")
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

	// 2. Disabling ov.breakdown only renders Over time share pane directly without hidden attribute.
	if _, err := store.SaveViewPreferences(context.Background(), []string{"ov.breakdown"}, false); err != nil {
		t.Fatal(err)
	}
	srv.setCachedViewPreferences(database.ViewPreferences{Disabled: map[string]bool{"ov.breakdown": true}})
	srv.dropOverviewHTMLCache()

	rec2 := httptest.NewRecorder()
	handler.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/", nil))
	body2 := rec2.Body.String()
	if strings.Contains(body2, `data-view-id="ov.breakdown"`) || strings.Contains(body2, `<table aria-label="Analytics breakdown">`) {
		t.Fatal("expected ov.breakdown totals pane to be hidden when ov.breakdown is disabled")
	}
	if !strings.Contains(body2, `data-view-id="ov.share" data-usage-panel="share" aria-label="Usage share over time">`) {
		t.Fatalf("expected ov.share pane visible by default when ov.breakdown is disabled")
	}

	// 3. Disabling both hides the unified Usage panel completely.
	if _, err := store.SaveViewPreferences(context.Background(), []string{"ov.breakdown", "ov.share"}, false); err != nil {
		t.Fatal(err)
	}
	srv.setCachedViewPreferences(database.ViewPreferences{Disabled: map[string]bool{"ov.breakdown": true, "ov.share": true}})
	srv.dropOverviewHTMLCache()

	rec3 := httptest.NewRecorder()
	handler.ServeHTTP(rec3, httptest.NewRequest(http.MethodGet, "/", nil))
	body3 := rec3.Body.String()
	if strings.Contains(body3, `class="panel breakdown-panel"`) || strings.Contains(body3, `data-view-id="ov.share"`) {
		t.Fatal("expected unified usage panel to be completely hidden when both ov.breakdown and ov.share are disabled")
	}
}
