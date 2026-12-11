package api

import (
	"context"
	"encoding/json"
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

func TestMachineTokenCreateListRevokeAndIngestScope(t *testing.T) {
	store, err := database.Open(t.TempDir()+"/tokemon.db", catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	server, err := newTestServer(store, "secret")
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	handler := server.Handler()

	// Create through the dashboard-protected API.
	createReq := httptest.NewRequest(http.MethodPost, "/api/v1/machines/tokens",
		strings.NewReader(`{"label":"Laptop","machine_id":"laptop-1"}`))
	createReq.Header.Set("Content-Type", "application/json")
	createRec := httptest.NewRecorder()
	testHandler(server).ServeHTTP(createRec, createReq)
	if createRec.Code != http.StatusCreated {
		t.Fatalf("create status = %d, want %d: %s", createRec.Code, http.StatusCreated, createRec.Body.String())
	}
	var created machineTokenCreateResponse
	if err := json.Unmarshal(createRec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(created.PlaintextToken, "tkm_") {
		t.Fatalf("plaintext token = %q", created.PlaintextToken)
	}
	if created.Token.Label != "Laptop" || created.Token.MachineID != "laptop-1" || created.Token.TokenPrefix != created.PlaintextToken[:12] {
		t.Fatalf("created token = %+v", created.Token)
	}
	if created.HubURL != "http://example.com" {
		t.Fatalf("hub_url = %q, want request-derived http://example.com", created.HubURL)
	}
	if !strings.Contains(created.InstallSnippet, created.HubURL) || !strings.Contains(created.InstallSnippet, created.PlaintextToken) {
		t.Fatalf("install snippet missing hub/token: %q", created.InstallSnippet)
	}
	if !strings.Contains(created.InstallSnippet, "--token-stdin") || strings.Contains(created.InstallSnippet, "--token ") {
		t.Fatalf("install snippet must feed the token via stdin, not inline argv: %q", created.InstallSnippet)
	}
	if !strings.Contains(created.ComposeSnippet, "TOKEMON_INGEST_TOKEN: \""+created.PlaintextToken+"\"") ||
		!strings.Contains(created.ComposeSnippet, "TOKEMON_SERVER_URL: \""+created.HubURL+"\"") {
		t.Fatalf("compose snippet missing hub/token: %q", created.ComposeSnippet)
	}

	plaintext := created.PlaintextToken

	send := func(method, path, body string, headers map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		for key, value := range headers {
			req.Header.Set(key, value)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}
	machineAuth := map[string]string{"Authorization": "Bearer " + plaintext}

	// The machine token authorizes event ingest.
	event := usage.Event{
		SchemaVersion: usage.SchemaVersion,
		EventID:       "machine-token-event-1",
		Timestamp:     time.Date(2026, 12, 11, 18, 0, 0, 0, time.UTC),
		MachineID:     "laptop-1",
		Provider:      "provider",
		Model:         "model",
		Tool:          "generic-jsonl",
		TotalTokens:   usage.Int64(10),
		TokenAccuracy: usage.AccuracyReported,
		Source:        usage.Source{Adapter: "generic-jsonl", AdapterVersion: "test"},
	}
	eventPayload, err := json.Marshal(batchRequest{Events: []usage.Event{event}})
	if err != nil {
		t.Fatal(err)
	}
	if rec := send(http.MethodPost, "/api/v1/events/batch", string(eventPayload), machineAuth); rec.Code != http.StatusOK {
		t.Fatalf("event ingest with machine token = %d: %s", rec.Code, rec.Body.String())
	}

	// It also authorizes heartbeats (Bearer) and rate-limit batches
	// (X-Tokemon-Ingest-Token header), the other two ingest surfaces.
	heartbeat := `{"machine_id":"laptop-1","agent_version":"test","operating_system":"linux","architecture":"arm64","adapters":[{"id":"codex"}],"source_count":1,"source_error_count":0}`
	if rec := send(http.MethodPost, "/api/v1/agents/heartbeat", heartbeat, machineAuth); rec.Code != http.StatusOK {
		t.Fatalf("heartbeat with machine token = %d: %s", rec.Code, rec.Body.String())
	}
	if rec := send(http.MethodPost, "/api/v1/agents/heartbeat", heartbeat,
		map[string]string{"X-Tokemon-Ingest-Token": plaintext}); rec.Code != http.StatusOK {
		t.Fatalf("heartbeat with machine token header = %d: %s", rec.Code, rec.Body.String())
	}
	percent := 12.5
	samplePayload, err := json.Marshal(rateLimitBatchRequest{Samples: []usage.RateLimitSample{{
		SampleID:             "machine-token-sample-1",
		ObservedAt:           time.Now().UTC(),
		MachineID:            "laptop-1",
		Provider:             "openai",
		Tool:                 "codex",
		LimitID:              "codex",
		PrimaryWindowMinutes: 300,
		PrimaryUsedPercent:   &percent,
		Source:               "codex-rollout",
	}}})
	if err != nil {
		t.Fatal(err)
	}
	if rec := send(http.MethodPost, "/api/v1/ratelimits/batch", string(samplePayload), machineAuth); rec.Code != http.StatusOK {
		t.Fatalf("rate-limit ingest with machine token = %d: %s", rec.Code, rec.Body.String())
	}

	// The global token keeps working untouched.
	if rec := send(http.MethodPost, "/api/v1/agents/heartbeat", heartbeat,
		map[string]string{"Authorization": "Bearer secret"}); rec.Code != http.StatusOK {
		t.Fatalf("heartbeat with global token = %d: %s", rec.Code, rec.Body.String())
	}

	// A wrong token is still rejected everywhere.
	if rec := send(http.MethodPost, "/api/v1/agents/heartbeat", heartbeat,
		map[string]string{"Authorization": "Bearer tkm_nope"}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("heartbeat with wrong token = %d, want 401", rec.Code)
	}

	// The machine token is NOT a dashboard credential: it cannot read the
	// machines API, list tokens, or open Settings.
	if rec := send(http.MethodGet, "/api/v1/machines", "", machineAuth); rec.Code != http.StatusUnauthorized {
		t.Fatalf("machines API with machine token = %d, want 401", rec.Code)
	}
	if rec := send(http.MethodGet, "/api/v1/machines/tokens", "", machineAuth); rec.Code != http.StatusUnauthorized {
		t.Fatalf("token list with machine token = %d, want 401", rec.Code)
	}
	if rec := send(http.MethodGet, "/settings", "", machineAuth); rec.Code != http.StatusUnauthorized {
		t.Fatalf("settings with machine token = %d, want 401", rec.Code)
	}

	// The dashboard list never exposes the plaintext or any hash.
	listReq := httptest.NewRequest(http.MethodGet, "/api/v1/machines/tokens", nil)
	listRec := httptest.NewRecorder()
	testHandler(server).ServeHTTP(listRec, listReq)
	if listRec.Code != http.StatusOK {
		t.Fatalf("list status = %d: %s", listRec.Code, listRec.Body.String())
	}
	if strings.Contains(listRec.Body.String(), plaintext) || strings.Contains(listRec.Body.String(), "token_hash") {
		t.Fatalf("list leaked secret material: %s", listRec.Body.String())
	}
	var listed struct {
		Tokens []database.MachineToken `json:"tokens"`
	}
	if err := json.Unmarshal(listRec.Body.Bytes(), &listed); err != nil {
		t.Fatal(err)
	}
	if len(listed.Tokens) != 1 || listed.Tokens[0].ID != created.Token.ID {
		t.Fatalf("listed tokens = %+v", listed.Tokens)
	}
	if listed.Tokens[0].LastUsedAt == "" {
		t.Fatal("list shows no last_used_at after authenticated ingest")
	}

	// Settings renders the card, the token row (prefix only), and no plaintext.
	settingsRec := httptest.NewRecorder()
	testHandler(server).ServeHTTP(settingsRec, httptest.NewRequest(http.MethodGet, "/settings", nil))
	if settingsRec.Code != http.StatusOK {
		t.Fatalf("settings status = %d: %s", settingsRec.Code, settingsRec.Body.String())
	}
	settingsBody := settingsRec.Body.String()
	for _, want := range []string{"Add a machine", "machine-token-create-form", created.Token.TokenPrefix, "Laptop", "data-revoke-machine-token"} {
		if !strings.Contains(settingsBody, want) {
			t.Fatalf("settings missing %q", want)
		}
	}
	if strings.Contains(settingsBody, plaintext) {
		t.Fatal("settings leaked the plaintext machine token")
	}

	// Revoke through the API; afterwards the token authenticates nothing.
	revokeReq := httptest.NewRequest(http.MethodPost, "/api/v1/machines/tokens/"+created.Token.ID+"/revoke", nil)
	revokeRec := httptest.NewRecorder()
	testHandler(server).ServeHTTP(revokeRec, revokeReq)
	if revokeRec.Code != http.StatusOK {
		t.Fatalf("revoke status = %d: %s", revokeRec.Code, revokeRec.Body.String())
	}
	if rec := send(http.MethodPost, "/api/v1/agents/heartbeat", heartbeat, machineAuth); rec.Code != http.StatusUnauthorized {
		t.Fatalf("heartbeat with revoked token = %d, want 401", rec.Code)
	}

	// Revoking an unknown id is a 404.
	missingReq := httptest.NewRequest(http.MethodPost, "/api/v1/machines/tokens/nope/revoke", nil)
	missingRec := httptest.NewRecorder()
	testHandler(server).ServeHTTP(missingRec, missingReq)
	if missingRec.Code != http.StatusNotFound {
		t.Fatalf("revoke unknown status = %d, want 404", missingRec.Code)
	}
}

func TestMachineTokenSnippetHelpers(t *testing.T) {
	install := machineTokenInstallSnippet("https://hub.example.ts.net", "tkm_abc123", "my-machine")
	if !strings.Contains(install, "--server 'https://hub.example.ts.net'") ||
		!strings.Contains(install, "--machine-id 'my-machine'") ||
		!strings.Contains(install, "--token-stdin") {
		t.Fatalf("install snippet = %q", install)
	}
	if strings.Contains(install, "\n") {
		t.Fatalf("install snippet must be one line: %q", install)
	}
	compose := machineTokenComposeSnippet("https://hub.example.ts.net", "tkm_abc123", "")
	if strings.Contains(compose, "TOKEMON_MACHINE_ID") {
		t.Fatalf("compose snippet without machine id = %q", compose)
	}
	if !strings.Contains(compose, "tokemon-agent:") {
		t.Fatalf("compose snippet = %q", compose)
	}
	// Shell quoting neutralizes embedded single quotes.
	quoted := machineTokenInstallSnippet("https://hub.example", "tkm_a'b", "x'y")
	if !strings.Contains(quoted, `'tkm_a'\''b'`) {
		t.Fatalf("shell-quoted snippet = %q", quoted)
	}
}

func TestMachineTokenCreateValidation(t *testing.T) {
	store, err := database.Open(filepath.Join(t.TempDir(), "tokemon.db"), catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	server, err := newTestServer(store, "secret")
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()

	req := httptest.NewRequest(http.MethodPost, "/api/v1/machines/tokens",
		strings.NewReader(`{"label":"`+strings.Repeat("x", 81)+`"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	testHandler(server).ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("overlong label status = %d, want 400: %s", rec.Code, rec.Body.String())
	}

	// An empty JSON body still creates a token with default labelling.
	ctx := context.Background()
	emptyReq := httptest.NewRequest(http.MethodPost, "/api/v1/machines/tokens", strings.NewReader(`{}`))
	emptyRec := httptest.NewRecorder()
	testHandler(server).ServeHTTP(emptyRec, emptyReq)
	if emptyRec.Code != http.StatusCreated {
		t.Fatalf("empty create status = %d: %s", emptyRec.Code, emptyRec.Body.String())
	}
	tokens, err := store.ListMachineTokens(ctx)
	if err != nil || len(tokens) != 1 || tokens[0].Label != "New machine" {
		t.Fatalf("tokens after empty create = %+v err=%v", tokens, err)
	}
}
