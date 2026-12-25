package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/tokemon/tokemon/internal/catalog"
	"github.com/tokemon/tokemon/internal/database"
	"github.com/tokemon/tokemon/internal/quota"
	"github.com/tokemon/tokemon/internal/usage"
)

func newMCPTestServer(t *testing.T, store *database.Store, enabled bool) *Server {
	t.Helper()
	server, err := NewWithConfig(store, Config{
		IngestToken:    "secret",
		DashboardToken: testDashboardToken,
		EnableMCP:      enabled,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { server.Close() })
	return server
}

func seedMCPEvents(t *testing.T, store *database.Store) {
	t.Helper()
	day := time.Date(2026, 1, 15, 12, 0, 0, 0, time.UTC)
	events := []usage.Event{
		{
			SchemaVersion:   usage.SchemaVersion,
			EventID:         "mcp-event-1",
			Timestamp:       day,
			MachineID:       "mcp-machine",
			Project:         "mcp-project",
			Provider:        "anthropic",
			Model:           "claude-sonnet-4-5",
			Tool:            "claude-code",
			SessionID:       "sess-mcp-1",
			InputTokens:     usage.Int64(200),
			OutputTokens:    usage.Int64(100),
			CacheReadTokens: usage.Int64(700),
			TotalTokens:     usage.Int64(1000),
			Cost:            usage.Float64(0.25),
			TokenAccuracy:   usage.AccuracyReported,
			Source:          usage.Source{Adapter: "claude-code", AdapterVersion: "test"},
		},
		{
			SchemaVersion: usage.SchemaVersion,
			EventID:       "mcp-event-2",
			Timestamp:     day.Add(time.Hour),
			MachineID:     "other-machine",
			Project:       "mcp-project",
			Provider:      "anthropic",
			Model:         "claude-sonnet-4-5",
			Tool:          "claude-code",
			SessionID:     "sess-mcp-2",
			TotalTokens:   usage.Int64(500),
			TokenAccuracy: usage.AccuracyReported,
			Source:        usage.Source{Adapter: "claude-code", AdapterVersion: "test"},
		},
	}
	if _, err := store.Ingest(context.Background(), events); err != nil {
		t.Fatal(err)
	}
}

type mcpRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func postMCP(t *testing.T, server *Server, body string, authed bool) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if authed {
		req.Header.Set("Authorization", "Bearer "+testDashboardToken)
	}
	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, req)
	return rec
}

func callMCPTool(t *testing.T, server *Server, id int, name, arguments string) (map[string]any, string) {
	t.Helper()
	body := `{"jsonrpc":"2.0","id":` + jsonNumber(id) + `,"method":"tools/call","params":{"name":` + jsonString(name) + `,"arguments":` + arguments + `}}`
	rec := postMCP(t, server, body, true)
	if rec.Code != http.StatusOK {
		t.Fatalf("tools/call %s status = %d: %s", name, rec.Code, rec.Body.String())
	}
	var resp mcpRPCResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Error != nil {
		t.Fatalf("tools/call %s JSON-RPC error: %+v", name, resp.Error)
	}
	var result struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		StructuredContent map[string]any `json:"structuredContent"`
		IsError           bool           `json:"isError"`
	}
	if err := json.Unmarshal(resp.Result, &result); err != nil {
		t.Fatal(err)
	}
	if result.IsError {
		t.Fatalf("tools/call %s returned tool error: %s", name, rec.Body.String())
	}
	text := ""
	if len(result.Content) > 0 {
		text = result.Content[0].Text
	}
	return result.StructuredContent, text
}

func jsonNumber(v int) string {
	raw, _ := json.Marshal(v)
	return string(raw)
}

func jsonString(v string) string {
	raw, _ := json.Marshal(v)
	return string(raw)
}

func TestMCPDisabledReturns404BeforeAuth(t *testing.T) {
	store, err := database.Open(t.TempDir()+"/tokemon.db", catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	server := newMCPTestServer(t, store, false)

	// Even unauthenticated, a disabled endpoint must be indistinguishable
	// from an unregistered route.
	rec := postMCP(t, server, `{"jsonrpc":"2.0","id":1,"method":"ping"}`, false)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("disabled /mcp status = %d, want 404: %s", rec.Code, rec.Body.String())
	}
	rec = postMCP(t, server, `{"jsonrpc":"2.0","id":1,"method":"ping"}`, true)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("disabled /mcp (authed) status = %d, want 404", rec.Code)
	}
}

func TestMCPEnabledRequiresDashboardAuth(t *testing.T) {
	store, err := database.Open(t.TempDir()+"/tokemon.db", catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	server := newMCPTestServer(t, store, true)

	rec := postMCP(t, server, `{"jsonrpc":"2.0","id":1,"method":"ping"}`, false)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated /mcp status = %d, want 401: %s", rec.Code, rec.Body.String())
	}

	rec = postMCP(t, server, `{"jsonrpc":"2.0","id":1,"method":"ping"}`, true)
	if rec.Code != http.StatusOK {
		t.Fatalf("authenticated /mcp status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if !bytes.Contains(rec.Body.Bytes(), []byte(`"id":1`)) {
		t.Fatalf("ping response = %s", rec.Body.String())
	}
}

func TestMCPToolsEndToEnd(t *testing.T) {
	budget := int64(10_000)
	testQuota := quota.Quota{
		Provider: "anthropic",
		Model:    "claude-sonnet-4-5",
		Label:    "MCP test quota",
		ResetDay: 1,
		Budget:   quota.Budget{TokensPerMonth: &budget},
	}
	store, err := database.Open(t.TempDir()+"/tokemon.db", catalog.Empty(), testQuota)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	seedMCPEvents(t, store)
	server := newMCPTestServer(t, store, true)

	// initialize + tools/list
	rec := postMCP(t, server, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"test","version":"0"}}}`, true)
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte(`"serverInfo"`)) {
		t.Fatalf("initialize status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = postMCP(t, server, `{"jsonrpc":"2.0","method":"notifications/initialized"}`, true)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("notification status = %d, want 202: %s", rec.Code, rec.Body.String())
	}
	rec = postMCP(t, server, `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`, true)
	if rec.Code != http.StatusOK {
		t.Fatalf("tools/list status = %d: %s", rec.Code, rec.Body.String())
	}
	for _, name := range []string{
		"get_daily_summary",
		"get_quota_status",
		"get_usage_overview",
		"get_usage_breakdown",
		"list_recent_sessions",
		"list_machines",
		"get_plans",
		"get_available_limits",
		"get_rate_limit_forensics",
	} {
		if !bytes.Contains(rec.Body.Bytes(), []byte(`"name":"`+name+`"`)) {
			t.Fatalf("tools/list missing %s: %s", name, rec.Body.String())
		}
	}

	structured, _ := callMCPTool(t, server, 3, "get_daily_summary", `{"date":"2026-01-15"}`)
	if got := structured["tokens"]; got != float64(1500) {
		t.Fatalf("daily summary tokens = %v, want 1500 (%v)", got, structured)
	}

	// Machine filtering must not present fleet totals.
	structured, _ = callMCPTool(t, server, 4, "get_daily_summary", `{"date":"2026-01-15","machine":"other-machine"}`)
	if got := structured["tokens"]; got != float64(500) {
		t.Fatalf("machine daily summary tokens = %v, want 500 (%v)", got, structured)
	}
	if got := structured["events"]; got != float64(1) {
		t.Fatalf("machine daily summary events = %v, want 1", got)
	}

	structured, _ = callMCPTool(t, server, 5, "get_quota_status", `{}`)
	quotas, _ := structured["quotas"].([]any)
	if len(quotas) != 1 {
		t.Fatalf("quotas = %v, want 1 configured quota", structured["quotas"])
	}

	structured, _ = callMCPTool(t, server, 6, "get_usage_overview", `{"from":"2026-01-15","to":"2026-01-15"}`)
	summary, _ := structured["summary"].(map[string]any)
	if summary == nil || summary["tokens"] != float64(1500) {
		t.Fatalf("overview summary = %v, want tokens 1500", structured["summary"])
	}

	structured, _ = callMCPTool(t, server, 7, "get_usage_breakdown", `{"dimension":"models","from":"2026-01-15","to":"2026-01-15"}`)
	if structured["total_tokens"] != float64(1500) {
		t.Fatalf("breakdown total_tokens = %v, want 1500", structured["total_tokens"])
	}
	breakdown, _ := structured["breakdown"].([]any)
	if len(breakdown) != 1 {
		t.Fatalf("breakdown = %v, want 1 model row", structured["breakdown"])
	}

	structured, _ = callMCPTool(t, server, 8, "list_recent_sessions", `{"limit":10,"from":"2026-01-15","to":"2026-01-15"}`)
	if structured["count"] != float64(2) {
		t.Fatalf("sessions count = %v, want 2 (%v)", structured["count"], structured)
	}

	structured, text := callMCPTool(t, server, 9, "list_machines", `{}`)
	if _, ok := structured["machines"]; !ok {
		t.Fatalf("machines result missing machines key: %v text=%s", structured, text)
	}
	// Ingest registers the two fixture machines, so the canonical machines
	// query returns both with lifetime totals.
	if structured["count"] != float64(2) {
		t.Fatalf("machines count = %v, want 2 seeded machines: %v", structured["count"], structured)
	}
	machines, _ := structured["machines"].([]any)
	foundMachine := false
	for _, entry := range machines {
		row, _ := entry.(map[string]any)
		if row["id"] == "mcp-machine" && row["lifetime_tokens"] == float64(1000) {
			foundMachine = true
		}
	}
	if !foundMachine {
		t.Fatalf("machines list missing mcp-machine lifetime 1000: %v", structured["machines"])
	}
	for _, forbidden := range []string{"prompt", "response", "transcript", "source_code"} {
		if strings.Contains(strings.ToLower(text), `"`+forbidden+`"`) {
			t.Fatalf("tool output leaked forbidden field %q: %s", forbidden, text)
		}
	}

	structured, _ = callMCPTool(t, server, 10, "get_plans", `{"from":"2026-01-15","to":"2026-01-15"}`)
	if _, ok := structured["fleet_summary"]; !ok {
		t.Fatalf("get_plans missing fleet_summary: %v", structured)
	}

	structured, _ = callMCPTool(t, server, 11, "get_available_limits", `{}`)
	if _, ok := structured["accounts"]; !ok {
		t.Fatalf("get_available_limits missing accounts: %v", structured)
	}

	structured, _ = callMCPTool(t, server, 12, "get_rate_limit_forensics", `{"from":"2026-01-15","to":"2026-01-15"}`)
	if structured["start_date"] != "2026-01-15" || structured["end_date"] != "2026-01-15" {
		t.Fatalf("get_rate_limit_forensics dates = %v..%v, want 2026-01-15", structured["start_date"], structured["end_date"])
	}
}

func TestMCPToolErrorsAreInBand(t *testing.T) {
	store, err := database.Open(t.TempDir()+"/tokemon.db", catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	server := newMCPTestServer(t, store, true)

	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"get_daily_summary","arguments":{"date":"not-a-date"}}}`
	rec := postMCP(t, server, body, true)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 with in-band tool error: %s", rec.Code, rec.Body.String())
	}
	var resp mcpRPCResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Error != nil {
		t.Fatalf("tool validation failure must not be a JSON-RPC error: %+v", resp.Error)
	}
	var result struct {
		IsError bool `json:"isError"`
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(resp.Result, &result); err != nil {
		t.Fatal(err)
	}
	if !result.IsError || len(result.Content) == 0 || !strings.Contains(result.Content[0].Text, "invalid daily summary date") {
		t.Fatalf("tool error result = %+v", result)
	}
}
