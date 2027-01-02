package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tokemon/tokemon/internal/catalog"
	"github.com/tokemon/tokemon/internal/database"
	"github.com/tokemon/tokemon/internal/usage"
)

func TestTokedexDenseTierBoardArchivedDrawerAndDialog(t *testing.T) {
	bundled, err := catalog.Load(filepath.Join("..", "..", "catalog", "models.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	store, err := database.OpenWithLocation(filepath.Join(t.TempDir(), "tokedex-board.db"), bundled, time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	now := time.Now().UTC()
	if _, err := store.Ingest(context.Background(), []usage.Event{
		{
			SchemaVersion: usage.SchemaVersion, EventID: "td-board-1", Timestamp: now.Add(-time.Hour),
			MachineID: "mac-1", Project: "tokemon", SessionID: "sess-1",
			Provider: "anthropic", Model: "claude-opus-5-5", Tool: "claude-code",
			InputTokens: usage.Int64(1_000_000), CacheReadTokens: usage.Int64(500_000), OutputTokens: usage.Int64(100_000),
			TotalTokens: usage.Int64(1_600_000), TokenAccuracy: usage.AccuracyReported,
			Source: usage.Source{Adapter: "claude-code", AdapterVersion: "1"},
		},
		{
			SchemaVersion: usage.SchemaVersion, EventID: "td-board-2", Timestamp: now.Add(-2 * time.Hour),
			MachineID: "mac-1", Project: "tokemon", SessionID: "sess-2",
			Provider: "openai", Model: "gpt-5.4", Tool: "codex",
			InputTokens: usage.Int64(500_000), OutputTokens: usage.Int64(50_000),
			TotalTokens: usage.Int64(550_000), TokenAccuracy: usage.AccuracyReported,
			Source: usage.Source{Adapter: "codex", AdapterVersion: "1"},
		},
	}); err != nil {
		t.Fatal(err)
	}

	srv, err := NewWithConfig(store, Config{IngestToken: "secret", DashboardToken: testDashboardToken, EnableTokedex: true})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	rec := httptest.NewRecorder()
	testHandler(srv).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/tokedex", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /tokedex = %d: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()

	// Verify dense tier board, S+..B rows, provider SVG icons, open-weights badge, and native dialog contract.
	for _, want := range []string{
		`id="tier-board"`,
		`class="tier-row tier-s-plus"`,
		`data-tier-row="S&#43;"`,
		`data-tier-row="S"`,
		`data-tier-row="A"`,
		`data-tier-row="B"`,
		`33 active`,
		`31 archived`,
		`class="provider-icon provider-anthropic"`,
		`class="provider-icon provider-google"`,
		`class="provider-icon provider-openai"`,
		`class="provider-icon provider-moonshot"`,
		`class="ow-badge"`,
		`id="tokedex-include-archived"`,
		`id="tokedex-reset-tiers"`,
		`id="tokedex-move-tier"`,
		`draggable="true"`,
		`tokemon-tokedex-custom-order`,
		`<details class="panel drawer archived-section"`,
		`Archived &amp; superseded models (31)`,
		`<details class="panel drawer whatif-panel">`,
		`<dialog id="tokedex-model-dialog" closedby="any" aria-labelledby="tokedex-dialog-title">`,
		`overscroll-behavior: contain`,
		`@starting-style`,
		`transition-behavior: allow-discrete`,
		`!('closedBy' in HTMLDialogElement.prototype)`,
		`<option value="mistral">mistral</option>`,
		`<option value="opencode">opencode</option>`,
		`<option value="moonshot">moonshot</option>`,
		`<option value="xai">xai</option>`,
		`<option value="nvidia">nvidia</option>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("/tokedex missing %q", want)
		}
	}

	// Native <dialog> must not carry redundant ARIA attributes.
	for _, forbidden := range []string{`role="dialog"`, `aria-modal`, `onclick=`, `onchange=`, `oninput=`, `onsubmit=`} {
		if strings.Contains(body, forbidden) {
			t.Errorf("/tokedex rendered forbidden attribute %q", forbidden)
		}
	}

	// Verify rank ordering inside S+ tier on the main board and that archived gpt-5.4 is NOT in #tier-board.
	boardStart := strings.Index(body, `id="tier-board"`)
	archivedStart := strings.Index(body, `data-archived-drawer`)
	if boardStart < 0 || archivedStart < 0 || archivedStart <= boardStart {
		t.Fatalf("expected #tier-board before archived drawer: board=%d archived=%d", boardStart, archivedStart)
	}
	boardHTML := body[boardStart:archivedStart]
	archivedHTML := body[archivedStart:]

	idxOpus := strings.Index(boardHTML, `data-model-id="claude-opus-5-5"`)
	idxCarbon := strings.Index(boardHTML, `data-model-id="gemini-4-carbon"`)
	idxFable := strings.Index(boardHTML, `data-model-id="claude-fable-5-2"`)
	idxNeon := strings.Index(boardHTML, `data-model-id="gemini-4-neon"`)
	idxAstra := strings.Index(boardHTML, `data-model-id="gpt-6-astra"`)
	if !(idxOpus >= 0 && idxOpus < idxCarbon && idxCarbon < idxFable && idxFable < idxNeon && idxNeon < idxAstra) {
		t.Fatalf("S+ tier rank order broken: opus=%d carbon=%d fable=%d neon=%d astra=%d", idxOpus, idxCarbon, idxFable, idxNeon, idxAstra)
	}
	if strings.Contains(boardHTML, `data-model-id="gpt-5.4"`) {
		t.Error("archived model gpt-5.4 appeared inside active #tier-board")
	}
	if !strings.Contains(archivedHTML, `data-model-id="gpt-5.4"`) {
		t.Error("archived model gpt-5.4 missing from archived drawer")
	}

	// What-If table stays focused on active models (archived gpt-5.4 omitted from WhatIfRows).
	whatIfStart := strings.Index(body, `id="whatif-title"`)
	if whatIfStart < 0 {
		t.Fatal("missing whatif section")
	}
	whatIfHTML := body[whatIfStart:]
	if strings.Contains(whatIfHTML, `data-whatif-row data-model-id="gpt-5.4"`) {
		t.Error("archived model gpt-5.4 should be excluded from default active What-If rows")
	}
	if !strings.Contains(whatIfHTML, `data-whatif-row data-model-id="claude-opus-5-5"`) {
		t.Error("active model claude-opus-5-5 missing from What-If rows")
	}
}

func TestTokedexDetailShowsProviderIconArchivedBadgeAndCostEst(t *testing.T) {
	bundled, err := catalog.Load(filepath.Join("..", "..", "catalog", "models.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	store, err := database.OpenWithLocation(filepath.Join(t.TempDir(), "tokedex-detail.db"), bundled, time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	now := time.Now().UTC()
	if _, err := store.Ingest(context.Background(), []usage.Event{
		{
			SchemaVersion: usage.SchemaVersion, EventID: "det-1", Timestamp: now.Add(-time.Hour),
			MachineID: "mac-1", Project: "tokemon", SessionID: "sess-legacy",
			Provider: "openai", Model: "gpt-5.4", Tool: "codex",
			InputTokens: usage.Int64(100_000), OutputTokens: usage.Int64(20_000), TotalTokens: usage.Int64(120_000),
			TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "codex", AdapterVersion: "1"},
		},
	}); err != nil {
		t.Fatal(err)
	}

	srv, err := NewWithConfig(store, Config{IngestToken: "secret", DashboardToken: testDashboardToken, EnableTokedex: true})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	handler := testHandler(srv)

	// Archived model detail page: provider icon + Archived badge + Cost (Est.) header.
	archRec := httptest.NewRecorder()
	handler.ServeHTTP(archRec, httptest.NewRequest(http.MethodGet, "/tokedex/gpt-5.4", nil))
	if archRec.Code != http.StatusOK {
		t.Fatalf("GET /tokedex/gpt-5.4 = %d", archRec.Code)
	}
	archBody := archRec.Body.String()
	for _, want := range []string{
		`class="provider-icon provider-openai"`,
		`<span class="archived-badge">Archived</span>`,
		`<th scope="col">Cost (Est.)</th>`,
		`data-label="Cost (Est.)"`,
	} {
		if !strings.Contains(archBody, want) {
			t.Errorf("/tokedex/gpt-5.4 missing %q", want)
		}
	}

	// Active open-weights model detail page: provider icon + Open weights badge + verdict + NO Archived badge.
	activeRec := httptest.NewRecorder()
	handler.ServeHTTP(activeRec, httptest.NewRequest(http.MethodGet, "/tokedex/kimi-k3", nil))
	if activeRec.Code != http.StatusOK {
		t.Fatalf("GET /tokedex/kimi-k3 = %d", activeRec.Code)
	}
	activeBody := activeRec.Body.String()
	for _, want := range []string{
		`class="provider-icon provider-moonshot"`,
		`<span class="ow-badge">Open weights</span>`,
		`1M context`,
		`leading open-weight frontier coding model`,
		`<th scope="col">Cost (Est.)</th>`,
	} {
		if !strings.Contains(activeBody, want) {
			t.Errorf("/tokedex/kimi-k3 missing %q", want)
		}
	}
	if strings.Contains(activeBody, `<span class="archived-badge">Archived</span>`) {
		t.Error("active model /tokedex/kimi-k3 rendered Archived badge")
	}
}
