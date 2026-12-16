package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/tokemon/tokemon/internal/database"
)

// ViewSpec describes one inventoried UI view across the Tokemon dashboard.
type ViewSpec struct {
	ID            string `json:"id"`
	Page          string `json:"page"`
	PageLabel     string `json:"page_label"`
	Title         string `json:"title"`
	Description   string `json:"description"`
	Template      string `json:"template"`
	Handler       string `json:"handler"`
	DefaultOn     bool   `json:"default_enabled"`
	AlwaysEnabled bool   `json:"always_enabled"`
}

var viewRegistry = []ViewSpec{
	// Overview (/)
	{ID: "ov.hero", Page: "overview", PageLabel: "Overview", Title: "Evolution hero", Description: "Tokemon stage sprite, lifetime tokens across all machines, and evolution progress.", Template: "dashboard.html", Handler: "dashboard", DefaultOn: true},
	{ID: "ov.stats", Page: "overview", PageLabel: "Overview", Title: "Usage summary", Description: "Today and This week period token cards across all machines.", Template: "dashboard.html", Handler: "dashboard", DefaultOn: true},
	{ID: "ov.limits", Page: "overview", PageLabel: "Overview", Title: "Available now", Description: "Live per-account rate-limit headroom, reset countdowns, and monthly budget history.", Template: "dashboard.html", Handler: "dashboard", DefaultOn: true},
	{ID: "ov.filters", Page: "overview", PageLabel: "Overview", Title: "Analytics filters", Description: "Date range, dimension, provider, model, harness, and machine filter controls.", Template: "dashboard.html", Handler: "dashboard", DefaultOn: true},
	{ID: "ov.insights-strip", Page: "overview", PageLabel: "Overview", Title: "Usage insights strip", Description: "Compact trend and top-contributor summary strip above the trend chart.", Template: "dashboard.html", Handler: "dashboard", DefaultOn: true},
	{ID: "ov.trend", Page: "overview", PageLabel: "Overview", Title: "Token trend", Description: "Time-series token volume chart (hourly, daily, or monthly buckets).", Template: "dashboard.html", Handler: "dashboard", DefaultOn: true},
	{ID: "ov.breakdown", Page: "overview", PageLabel: "Overview", Title: "Usage by dimension (Totals)", Description: "Ranked token breakdown table by project, harness, provider, model, or machine inside the unified Usage panel.", Template: "dashboard.html", Handler: "dashboard", DefaultOn: true},
	{ID: "ov.share", Page: "overview", PageLabel: "Overview", Title: "Usage by dimension (Over time)", Description: "Multi-series share-over-time chart toggled inside the unified Usage panel.", Template: "dashboard.html", Handler: "dashboard", DefaultOn: true},
	{ID: "ov.recent-sessions", Page: "overview", PageLabel: "Overview", Title: "Recent sessions", Description: "Latest active and completed sessions table with links to session details.", Template: "dashboard.html", Handler: "dashboard", DefaultOn: true},
	{ID: "ov.activity", Page: "overview", PageLabel: "Overview", Title: "Activity calendar", Description: "Collapsed-by-default 53-week daily token activity calendar and streak summary.", Template: "dashboard.html", Handler: "dashboard", DefaultOn: true},

	// Insights (/insights)
	{ID: "ins.filters", Page: "insights", PageLabel: "Insights", Title: "Insights filters", Description: "Time window, provider, model, harness, and machine scope for forensics.", Template: "insights.html", Handler: "insightsPage", DefaultOn: true},
	{ID: "ins.rhythm-24h", Page: "insights", PageLabel: "Insights", Title: "24-hour rhythm", Description: "Token activity distribution by hour of day.", Template: "insights.html", Handler: "insightsPage", DefaultOn: true},
	{ID: "ins.weekday", Page: "insights", PageLabel: "Insights", Title: "Weekday distribution", Description: "Token activity distribution across days of the week.", Template: "insights.html", Handler: "insightsPage", DefaultOn: true},
	{ID: "ins.session-types", Page: "insights", PageLabel: "Insights", Title: "Session types", Description: "Session archetype breakdown across short, deep, and switched threads.", Template: "insights.html", Handler: "insightsPage", DefaultOn: true},
	{ID: "ins.evidence-cards", Page: "insights", PageLabel: "Insights", Title: "Evidence-backed insights", Description: "Rule-based efficiency and anomaly cards derived from stored metadata.", Template: "insights.html", Handler: "insightsPage", DefaultOn: true},
	{ID: "ins.cache-survival", Page: "insights", PageLabel: "Insights", Title: "Cache survival", Description: "Prompt cache hit rate and turn-to-turn survival curve.", Template: "insights.html", Handler: "insightsPage", DefaultOn: true},
	{ID: "ins.context-bloat", Page: "insights", PageLabel: "Insights", Title: "Context bloat", Description: "Average prompt size growth per turn across long sessions.", Template: "insights.html", Handler: "insightsPage", DefaultOn: true},
	{ID: "ins.reasoning-cost", Page: "insights", PageLabel: "Insights", Title: "Reasoning cost", Description: "Reasoning-token share and cost breakdown for top models.", Template: "insights.html", Handler: "insightsPage", DefaultOn: true},
	{ID: "ins.quota-burn", Page: "insights", PageLabel: "Insights", Title: "Quota burn", Description: "Per-model burn rate against configured quotas and rate-limit windows.", Template: "insights.html", Handler: "insightsPage", DefaultOn: true},
	{ID: "ins.fleet-summary", Page: "insights", PageLabel: "Insights", Title: "Fleet completion & value", Description: "Fleet-wide completion efficiency and subscription coverage summary.", Template: "insights.html", Handler: "insightsPage", DefaultOn: true},
	{ID: "ins.plan-value", Page: "insights", PageLabel: "Insights", Title: "Plan value", Description: "Subscription utilization, effective API equivalent, and plan sizing hints.", Template: "insights.html", Handler: "insightsPage", DefaultOn: true},
	{ID: "ins.harness-roi", Page: "insights", PageLabel: "Insights", Title: "Harness ROI", Description: "Output-per-token and cost efficiency comparison across coding harnesses.", Template: "insights.html", Handler: "insightsPage", DefaultOn: true},
	{ID: "ins.ai-recap", Page: "insights", PageLabel: "Insights", Title: "AI recap", Description: "Optional LLM-synthesized aggregate narrative summary.", Template: "insights.html", Handler: "insightsPage", DefaultOn: true},
	{ID: "ins.reports", Page: "insights", PageLabel: "Insights", Title: "Generated reports", Description: "Report studio for custom multi-panel usage reports.", Template: "insights.html", Handler: "insightsPage", DefaultOn: true},
	{ID: "ins.pinned-reports", Page: "insights", PageLabel: "Insights", Title: "Pinned reports", Description: "Saved and pinned generated reports.", Template: "insights.html", Handler: "insightsPage", DefaultOn: true},
	{ID: "ins.saved-views", Page: "insights", PageLabel: "Insights", Title: "Saved views", Description: "Quick-launch bookmarks for filtered Insights queries.", Template: "insights.html", Handler: "insightsPage", DefaultOn: true},

	// Sessions (/sessions, /sessions/{id})
	{ID: "ses.filters", Page: "sessions", PageLabel: "Sessions", Title: "Session filters", Description: "Filter controls and page-size selector for the session timeline.", Template: "sessions.html", Handler: "sessionsPage", DefaultOn: true},
	{ID: "ses.timeline", Page: "sessions", PageLabel: "Sessions", Title: "Session timeline", Description: "Paginated, sortable table of sessions with duration, tokens, and cost.", Template: "sessions.html", Handler: "sessionsPage", DefaultOn: true},
	{ID: "ses.detail-summary", Page: "sessions", PageLabel: "Sessions", Title: "Session token summary", Description: "Aggregate token, cost, duration, and turn counts for one session.", Template: "session_detail.html", Handler: "sessionDetailPage", DefaultOn: true},
	{ID: "ses.detail-context", Page: "sessions", PageLabel: "Sessions", Title: "Context metadata", Description: "Harness, machine, project, and model-switch metadata for one session.", Template: "session_detail.html", Handler: "sessionDetailPage", DefaultOn: true},
	{ID: "ses.detail-models", Page: "sessions", PageLabel: "Sessions", Title: "Model breakdown", Description: "Per-model token and cost split within a single session.", Template: "session_detail.html", Handler: "sessionDetailPage", DefaultOn: true},
	{ID: "ses.detail-events", Page: "sessions", PageLabel: "Sessions", Title: "Event timeline", Description: "Per-turn timestamped metadata event log for one session.", Template: "session_detail.html", Handler: "sessionDetailPage", DefaultOn: true},

	// Tokedex (/tokedex, /tokedex/{model})
	{ID: "dex.filters", Page: "tokedex", PageLabel: "Tokedex", Title: "Catalog filters", Description: "Search, sort, tier, provider, and pricing filters for model cards.", Template: "catalog.html", Handler: "catalogPage", DefaultOn: true},
	{ID: "dex.tier-board", Page: "tokedex", PageLabel: "Tokedex", Title: "Tier board", Description: "S–F tiered model grid with usage totals and custom tier placement.", Template: "catalog.html", Handler: "catalogPage", DefaultOn: true},
	{ID: "dex.archived", Page: "tokedex", PageLabel: "Tokedex", Title: "Archived models", Description: "Collapsible drawer of deprecated or archived catalog models.", Template: "catalog.html", Handler: "catalogPage", DefaultOn: true},
	{ID: "dex.uncataloged", Page: "tokedex", PageLabel: "Tokedex", Title: "Uncataloged models", Description: "Observed models not yet defined in catalog/models.yaml.", Template: "catalog.html", Handler: "catalogPage", DefaultOn: true},
	{ID: "dex.whatif", Page: "tokedex", PageLabel: "Tokedex", Title: "What-if pricing", Description: "30-day counterfactual cost comparison across catalog models.", Template: "catalog.html", Handler: "catalogPage", DefaultOn: true},
	{ID: "dex.legend", Page: "tokedex", PageLabel: "Tokedex", Title: "Tier legend", Description: "Tier scoring explanation and catalog provenance drawer.", Template: "catalog.html", Handler: "catalogPage", DefaultOn: true},
	{ID: "dex.detail-summary", Page: "tokedex", PageLabel: "Tokedex", Title: "Model usage summary", Description: "Lifetime tokens, events, cost, and sessions for one model.", Template: "tokedex_detail.html", Handler: "tokedexDetailPage", DefaultOn: true},
	{ID: "dex.detail-meta", Page: "tokedex", PageLabel: "Tokedex", Title: "Pricing & provenance", Description: "Catalog pricing rates, context window, and release metadata.", Template: "tokedex_detail.html", Handler: "tokedexDetailPage", DefaultOn: true},
	{ID: "dex.detail-trend", Page: "tokedex", PageLabel: "Tokedex", Title: "12-week usage trend", Description: "Weekly token trajectory for the selected model.", Template: "tokedex_detail.html", Handler: "tokedexDetailPage", DefaultOn: true},
	{ID: "dex.detail-machines", Page: "tokedex", PageLabel: "Tokedex", Title: "Machine distribution", Description: "Breakdown of model usage across enrolled machines.", Template: "tokedex_detail.html", Handler: "tokedexDetailPage", DefaultOn: true},
	{ID: "dex.detail-sessions", Page: "tokedex", PageLabel: "Tokedex", Title: "Model recent sessions", Description: "Latest sessions that used the selected model.", Template: "tokedex_detail.html", Handler: "tokedexDetailPage", DefaultOn: true},

	// Settings (/settings) — AlwaysEnabled so operators can never lock out management UI
	{ID: "set.sources", Page: "settings", PageLabel: "Settings", Title: "Sources & aliases", Description: "Display name aliases for models, machines, and accounts.", Template: "settings.html", Handler: "settings", DefaultOn: true, AlwaysEnabled: true},
	{ID: "set.machine-health", Page: "settings", PageLabel: "Settings", Title: "Machine health", Description: "Per-machine agent heartbeat status and connector diagnostics.", Template: "settings.html", Handler: "settings", DefaultOn: true, AlwaysEnabled: true},
	{ID: "set.add-machine", Page: "settings", PageLabel: "Settings", Title: "Add a machine", Description: "Per-machine ingest token provisioning and agent install snippets.", Template: "settings.html", Handler: "settings", DefaultOn: true, AlwaysEnabled: true},
	{ID: "set.quotas", Page: "settings", PageLabel: "Settings", Title: "Monthly quotas", Description: "Operator-defined monthly token or dollar usage budgets.", Template: "settings.html", Handler: "settings", DefaultOn: true, AlwaysEnabled: true},
	{ID: "set.subscriptions", Page: "settings", PageLabel: "Settings", Title: "Subscriptions", Description: "Plan billing records used by Plan value and Harness ROI.", Template: "settings.html", Handler: "settings", DefaultOn: true, AlwaysEnabled: true},
	{ID: "set.views", Page: "settings", PageLabel: "Settings", Title: "Dashboard views", Description: "View inventory toggles and View-ID inspector preferences.", Template: "settings.html", Handler: "settings", DefaultOn: true, AlwaysEnabled: true},
	{ID: "set.ai-insights", Page: "settings", PageLabel: "Settings", Title: "AI Insights", Description: "OpenAI-compatible endpoint settings for optional AI recap synthesis.", Template: "settings.html", Handler: "settings", DefaultOn: true, AlwaysEnabled: true},
	{ID: "set.backups", Page: "settings", PageLabel: "Settings", Title: "Database backups", Description: "Automated SQLite backup schedule, count, and latest snapshot status.", Template: "settings.html", Handler: "settings", DefaultOn: true, AlwaysEnabled: true},
}

var viewRegistryIndex = func() map[string]ViewSpec {
	index := make(map[string]ViewSpec, len(viewRegistry))
	for _, spec := range viewRegistry {
		index[spec.ID] = spec
	}
	return index
}()

// ViewRegistry returns a copy of the canonical view inventory.
func ViewRegistry() []ViewSpec {
	out := make([]ViewSpec, len(viewRegistry))
	copy(out, viewRegistry)
	return out
}

// ViewSpecByID looks up one view by ID.
func ViewSpecByID(id string) (ViewSpec, bool) {
	spec, ok := viewRegistryIndex[id]
	return spec, ok
}

// ViewEnabled reports whether a view should render for the current request.
func (p PageChrome) ViewEnabled(id string) bool {
	if spec, ok := viewRegistryIndex[id]; ok && spec.AlwaysEnabled {
		return true
	}
	if len(p.DisabledViews) == 0 {
		return true
	}
	return !p.DisabledViews[id]
}

type settingsViewRow struct {
	ViewSpec
	Enabled bool
}

type settingsViewGroup struct {
	Page      string
	PageLabel string
	Views     []settingsViewRow
}

func cloneDisabledMap(in map[string]bool) map[string]bool {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]bool, len(in))
	for k, v := range in {
		if v {
			out[k] = true
		}
	}
	return out
}

func (s *Server) currentViewPreferences(ctx context.Context) database.ViewPreferences {
	s.viewsMu.RLock()
	loaded := s.viewsLoaded
	cached := s.viewsPrefs
	s.viewsMu.RUnlock()
	if loaded {
		return database.ViewPreferences{
			Disabled: cloneDisabledMap(cached.Disabled),
			ShowIDs:  cached.ShowIDs,
		}
	}
	prefs := database.ViewPreferences{Disabled: make(map[string]bool)}
	if s.store != nil {
		if loadedPrefs, err := s.store.GetViewPreferences(ctx); err == nil {
			prefs = loadedPrefs
		}
	}
	s.setCachedViewPreferences(prefs)
	return database.ViewPreferences{
		Disabled: cloneDisabledMap(prefs.Disabled),
		ShowIDs:  prefs.ShowIDs,
	}
}

func (s *Server) setCachedViewPreferences(prefs database.ViewPreferences) {
	s.viewsMu.Lock()
	s.viewsPrefs = database.ViewPreferences{
		Disabled: cloneDisabledMap(prefs.Disabled),
		ShowIDs:  prefs.ShowIDs,
	}
	s.viewsLoaded = true
	s.viewsMu.Unlock()
}

func buildSettingsViewGroups(prefs database.ViewPreferences) ([]settingsViewGroup, int) {
	pageOrder := []string{"overview", "insights", "sessions", "tokedex"}
	groupsByPage := make(map[string]*settingsViewGroup, len(pageOrder))
	groups := make([]settingsViewGroup, 0, len(pageOrder))
	disabledCount := 0
	for _, spec := range viewRegistry {
		if spec.AlwaysEnabled {
			continue
		}
		enabled := !prefs.Disabled[spec.ID]
		if !enabled {
			disabledCount++
		}
		grp, ok := groupsByPage[spec.Page]
		if !ok {
			groups = append(groups, settingsViewGroup{Page: spec.Page, PageLabel: spec.PageLabel})
			grp = &groups[len(groups)-1]
			groupsByPage[spec.Page] = grp
		}
		grp.Views = append(grp.Views, settingsViewRow{ViewSpec: spec, Enabled: enabled})
	}
	return groups, disabledCount
}

func viewsNoticeMessage(code string) string {
	switch code {
	case "1":
		return "View settings saved."
	case "reset":
		return "All views reset to defaults."
	default:
		return ""
	}
}

type viewInventoryEntry struct {
	ViewSpec
	Enabled bool `json:"enabled"`
}

type viewInventoryResponse struct {
	ShowViewIDs bool                 `json:"show_view_ids"`
	Views       []viewInventoryEntry `json:"views"`
}

func (s *Server) viewsAPI(w http.ResponseWriter, r *http.Request) {
	prefs := s.currentViewPreferences(r.Context())
	entries := make([]viewInventoryEntry, 0, len(viewRegistry))
	for _, spec := range viewRegistry {
		enabled := spec.AlwaysEnabled || !prefs.Disabled[spec.ID]
		entries = append(entries, viewInventoryEntry{ViewSpec: spec, Enabled: enabled})
	}
	writeJSON(w, http.StatusOK, viewInventoryResponse{
		ShowViewIDs: prefs.ShowIDs,
		Views:       entries,
	})
}

func (s *Server) viewsInspectorAPI(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	var payload struct {
		ShowViewIDs bool `json:"show_view_ids"`
	}
	csrf := strings.TrimSpace(r.Header.Get("X-CSRF-Token"))
	if strings.Contains(r.Header.Get("Content-Type"), "application/x-www-form-urlencoded") {
		if err := r.ParseForm(); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid form body"})
			return
		}
		if csrf == "" {
			csrf = strings.TrimSpace(r.Form.Get("csrf_token"))
		}
		raw := strings.TrimSpace(r.Form.Get("show_view_ids"))
		if parsed, err := strconv.ParseBool(raw); err == nil {
			payload.ShowViewIDs = parsed
		} else {
			payload.ShowViewIDs = raw == "1" || strings.EqualFold(raw, "on")
		}
	} else {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body"})
			return
		}
		if err := json.Unmarshal(body, &payload); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body"})
			return
		}
	}
	if !s.validSettingsOrigin(r) || !s.validCSRFToken(csrf) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "invalid CSRF token"})
		return
	}
	if s.store != nil {
		if _, err := s.store.SetShowViewIDs(r.Context(), payload.ShowViewIDs); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to save view inspector preference"})
			return
		}
	}
	prefs := s.currentViewPreferences(r.Context())
	prefs.ShowIDs = payload.ShowViewIDs
	s.setCachedViewPreferences(prefs)
	s.dropOverviewHTMLCache()
	writeJSON(w, http.StatusOK, map[string]bool{"show_view_ids": payload.ShowViewIDs})
}

func (s *Server) saveViewSettings(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	if err := r.ParseForm(); err != nil {
		writeAccessibleError(w, http.StatusBadRequest, "Invalid view settings form.")
		return
	}
	if !s.validSettingsOrigin(r) || !s.validCSRFToken(r.Form.Get("csrf_token")) {
		writeAccessibleError(w, http.StatusForbidden, "The settings form could not be verified. Reload the page and try again.")
		return
	}

	action := strings.TrimSpace(r.Form.Get("action"))
	var disabled []string
	var showIDs bool
	noticeCode := "1"

	if action == "reset" {
		noticeCode = "reset"
	} else {
		enabledSet := r.Form["enabled_view"]
		for _, spec := range viewRegistry {
			if spec.AlwaysEnabled {
				continue
			}
			if !slices.Contains(enabledSet, spec.ID) {
				disabled = append(disabled, spec.ID)
			}
		}
		if raw := strings.TrimSpace(r.Form.Get("show_view_ids")); raw != "" {
			if parsed, err := strconv.ParseBool(raw); err == nil {
				showIDs = parsed
			} else if raw == "1" || strings.EqualFold(raw, "on") {
				showIDs = true
			}
		}
	}

	prefs := database.ViewPreferences{Disabled: make(map[string]bool), ShowIDs: showIDs}
	for _, id := range disabled {
		prefs.Disabled[id] = true
	}
	if s.store != nil {
		saved, err := s.store.SaveViewPreferences(r.Context(), disabled, showIDs)
		if err != nil {
			s.renderSettingsError(w, r, http.StatusInternalServerError, "Could not save view settings.")
			return
		}
		prefs = saved
	}
	s.setCachedViewPreferences(prefs)
	s.dropOverviewHTMLCache()
	s.invalidateInsightsCache()
	http.Redirect(w, r, "/settings?views_saved="+noticeCode+"#views", http.StatusSeeOther)
}
