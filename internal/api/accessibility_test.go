package api

import (
	"context"
	"math"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tokemon/tokemon/internal/catalog"
	"github.com/tokemon/tokemon/internal/database"
	"github.com/tokemon/tokemon/internal/usage"
	"golang.org/x/crypto/bcrypt"
)

var (
	tablePattern      = regexp.MustCompile(`(?s)<table\b([^>]*)>(.*?)</table>`)
	headerPattern     = regexp.MustCompile(`(?s)<th\b([^>]*)>`)
	colorPattern      = regexp.MustCompile(`--([a-z-]+):\s*(#[0-9a-fA-F]{6})`)
	focusNoneRegex    = regexp.MustCompile(`(?is):focus-visible[^}]*outline\s*:\s*none`)
	positiveTabRegex  = regexp.MustCompile(`(?i)tabindex\s*=\s*["']?[1-9]`)
	stylesheetPattern = regexp.MustCompile(`(?i)<link\b[^>]*rel=["']stylesheet["'][^>]*href=["']([^"']+)["']`)
	inlineStyleRegex  = regexp.MustCompile(`(?is)<style\b[^>]*>(.*?)</style>`)
)

func TestAccessiblePagesExposeDeterministicContracts(t *testing.T) {
	store, err := database.Open(t.TempDir()+"/tokemon.db", catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err := store.Ingest(context.Background(), []usage.Event{{
		SchemaVersion: usage.SchemaVersion,
		EventID:       "accessibility-fixture",
		Timestamp:     time.Now().UTC(),
		MachineID:     "accessibility-machine",
		Provider:      "provider",
		Model:         "model",
		Tool:          "tool",
		SessionID:     "accessibility-session",
		TotalTokens:   usage.Int64(42),
		TokenAccuracy: usage.AccuracyReported,
		Source:        usage.Source{Adapter: "test", AdapterVersion: "1"},
	}}); err != nil {
		t.Fatal(err)
	}
	server, err := newTestServer(store, "secret")
	if err != nil {
		t.Fatal(err)
	}

	for _, path := range []string{"/", "/settings", "/analytics", "/sessions", "/sessions/accessibility-session", "/plans", "/insights", "/tokedex", "/tokedex/model"} {
		body, css := renderAccessibleBundle(t, server, path)
		assertAccessibleDocument(t, path, body, css)
	}
	// The sign-in form only renders when a password account is configured, so
	// it comes from its own server; it still owes the same document contract,
	// including the skip link and its main target.
	loginBody, loginCSS := renderAccessibleBundle(t, passwordAccountServer(t, store), "/login")
	assertAccessibleDocument(t, "/login", loginBody, loginCSS)

	invalid := httptest.NewRequest(http.MethodPost, "/settings/aliases", strings.NewReader("model_identity=a&model_alias=b"))
	invalid.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	invalid.SetBasicAuth("tokemon", testDashboardToken)
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, invalid)
	if response.Code != http.StatusForbidden || !strings.Contains(response.Body.String(), `role="alert"`) {
		t.Fatalf("settings error response = %d %s", response.Code, response.Body.String())
	}
}

func renderAccessiblePage(t *testing.T, server *Server, path string) string {
	t.Helper()
	request := httptest.NewRequest(http.MethodGet, path, nil)
	request.SetBasicAuth("tokemon", testDashboardToken)
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("%s status = %d: %s", path, response.Code, response.Body.String())
	}
	return response.Body.String()
}

func renderAccessibleBundle(t *testing.T, server *Server, path string) (string, string) {
	t.Helper()
	body := renderAccessiblePage(t, server, path)
	matches := stylesheetPattern.FindAllStringSubmatch(body, -1)
	if len(matches) == 0 {
		t.Fatalf("%s missing linked stylesheet", path)
	}
	var css strings.Builder
	for _, match := range matches {
		href := match[1]
		req := httptest.NewRequest(http.MethodGet, href, nil)
		rec := httptest.NewRecorder()
		server.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s stylesheet %s status = %d", path, href, rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/css") {
			t.Fatalf("%s stylesheet %s Content-Type = %q, want text/css", path, href, ct)
		}
		css.WriteString(rec.Body.String())
		css.WriteByte('\n')
	}
	for _, style := range inlineStyleRegex.FindAllStringSubmatch(body, -1) {
		css.WriteString(style[1])
		css.WriteByte('\n')
	}
	return body, css.String()
}

// passwordAccountServer serves the same store behind a dashboard password
// account so the sign-in form renders; /login answers 404 without one.
func passwordAccountServer(t *testing.T, store *database.Store) *Server {
	t.Helper()
	hash, err := bcrypt.GenerateFromPassword([]byte("accessibility-passphrase"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	server, err := NewWithConfig(store, Config{
		IngestToken:           "secret",
		DashboardToken:        testDashboardToken,
		DashboardUsername:     "accessibility-operator",
		DashboardPasswordHash: hash,
		AllowLoopbackDev:      true,
		EnableTokedex:         true,
	})
	if err != nil {
		t.Fatal(err)
	}
	return server
}

func assertAccessibleDocument(t *testing.T, path, body, css string) {
	t.Helper()
	htmlRequired := []string{
		`<html lang="en">`,
		`<meta name="viewport"`,
		`<a class="skip-link" href="#main-content">Skip to content</a>`,
		`<h1`,
	}
	cssRequired := []string{
		`:focus-visible`,
		`prefers-reduced-motion`,
	}
	// The sign-in form is a single card: it has no section headings and no
	// responsive breakpoint of its own to assert.
	if path != "/login" {
		htmlRequired = append(htmlRequired, `<h2`)
		cssRequired = append(cssRequired, `@media (max-width:`)
	}
	for _, contract := range htmlRequired {
		if !strings.Contains(body, contract) {
			t.Errorf("%s missing accessibility contract %q", path, contract)
		}
	}
	for _, contract := range cssRequired {
		if !strings.Contains(css, contract) {
			t.Errorf("%s missing CSS accessibility contract %q", path, contract)
		}
	}
	if focusNoneRegex.MatchString(css) {
		t.Errorf("%s removes the visible focus indicator", path)
	}
	if positiveTabRegex.MatchString(body) {
		t.Errorf("%s uses a positive tabindex and breaks predictable keyboard order", path)
	}
	assertContrastPolicy(t, path, css)

	// Pages built from cards, charts, and forms rather than tabular data have
	// no data table to name; every other page must expose one.
	tableless := map[string]bool{"/settings": true, "/tokedex": true, "/login": true}
	tables := tablePattern.FindAllStringSubmatch(body, -1)
	if len(tables) == 0 && !tableless[path] {
		t.Errorf("%s has no semantic data table", path)
	}
	for index, table := range tables {
		attrs, contents := table[1], table[2]
		if !strings.Contains(attrs, "aria-label=") && !strings.Contains(contents, "<caption") {
			t.Errorf("%s table %d has no accessible name", path, index+1)
		}
		for _, header := range headerPattern.FindAllStringSubmatch(contents, -1) {
			if !strings.Contains(header[1], "scope=") {
				t.Errorf("%s table %d has a header without scope", path, index+1)
			}
		}
	}

	if path == "/" {
		for _, required := range []string{`role="grid"`, `role="gridcell"`, `aria-label="Analytics breakdown"`, `aria-label="Usage share data table"`, `name="dimension"`, `for="project-filter"`} {
			if !strings.Contains(body, required) {
				t.Errorf("overview missing %q", required)
			}
		}
	}
	if path == "/settings" {
		for _, required := range []string{`for="alias-filter"`, `aria-label="Alias for`, `aria-label="Display name aliases"`, `type="submit"`} {
			if !strings.Contains(body, required) {
				t.Errorf("settings missing %q", required)
			}
		}
	}
	if path == "/plans" {
		for _, required := range []string{`aria-label="Insights filters"`, `aria-label="Time window"`, `role="region"`, `type="button"`} {
			if !strings.Contains(body, required) {
				t.Errorf("plans missing %q", required)
			}
		}
	}
	if path == "/insights" {
		for _, required := range []string{`aria-label="24-hour rhythm data table"`, `aria-live="polite"`, `role="region"`, `type="button"`} {
			if !strings.Contains(body, required) {
				t.Errorf("insights missing %q", required)
			}
		}
	}
	if path == "/analytics" {
		for _, required := range []string{`name="dimension"`, `for="project-filter"`, `for="machine-filter"`, `for="provider-filter"`, `for="model-filter"`, `for="harness-filter"`, `aria-label="Usage share data table"`, `aria-describedby="share-tooltip"`, `type="button"`} {
			if !strings.Contains(body, required) {
				t.Errorf("analytics missing %q", required)
			}
		}
	}
}

func assertContrastPolicy(t *testing.T, path, body string) {
	t.Helper()
	colors := make(map[string]string)
	for _, match := range colorPattern.FindAllStringSubmatch(body, -1) {
		if _, exists := colors[match[1]]; !exists {
			colors[match[1]] = match[2]
		}
	}
	background, ok := colors["bg"]
	if !ok {
		t.Errorf("%s has no background color token", path)
		return
	}
	for _, name := range []string{"text", "muted", "faint", "accent", "warm"} {
		foreground, ok := colors[name]
		if !ok {
			t.Errorf("%s has no %s color token", path, name)
			continue
		}
		if ratio := contrastRatio(foreground, background); ratio < 4.5 {
			t.Errorf("%s %s contrast = %.2f, want at least 4.5", path, name, ratio)
		}
	}
	// Form-control boundaries are UI components, not text: WCAG 1.4.11 asks
	// for 3:1 against the surface they sit on. axe's A/AA tag set does not
	// test this, so the policy is asserted here instead.
	controlBorder, ok := colors["control-border"]
	if !ok {
		t.Errorf("%s has no control-border color token", path)
		return
	}
	surface, ok := colors["surface"]
	if !ok {
		t.Errorf("%s has no surface color token", path)
		return
	}
	if ratio := contrastRatio(controlBorder, surface); ratio < 3 {
		t.Errorf("%s control-border contrast = %.2f, want at least 3", path, ratio)
	}
}

func contrastRatio(foreground, background string) float64 {
	foregroundLuminance := relativeLuminance(parseHexColor(foreground))
	backgroundLuminance := relativeLuminance(parseHexColor(background))
	if foregroundLuminance < backgroundLuminance {
		foregroundLuminance, backgroundLuminance = backgroundLuminance, foregroundLuminance
	}
	return (foregroundLuminance + 0.05) / (backgroundLuminance + 0.05)
}

func parseHexColor(value string) [3]float64 {
	var channels [3]float64
	for index := range channels {
		component := value[index*2+1 : index*2+3]
		parsed, _ := strconv.ParseUint(component, 16, 8)
		channels[index] = float64(parsed) / 255
	}
	return channels
}

func relativeLuminance(color [3]float64) float64 {
	for index, channel := range color {
		if channel <= 0.03928 {
			color[index] = channel / 12.92
		} else {
			color[index] = math.Pow((channel+0.055)/1.055, 2.4)
		}
	}
	return .2126*color[0] + .7152*color[1] + .0722*color[2]
}
