package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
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

func TestMCPEndpointURL(t *testing.T) {
	cases := []struct{ server, want string }{
		{"http://127.0.0.1:8080", "http://127.0.0.1:8080/mcp"},
		{"http://127.0.0.1:8080/", "http://127.0.0.1:8080/mcp"},
		{"http://127.0.0.1:8080/mcp", "http://127.0.0.1:8080/mcp"},
		{"http://127.0.0.1:8080/mcp/", "http://127.0.0.1:8080/mcp"},
		{"  https://hub.example.test  ", "https://hub.example.test/mcp"},
	}
	for _, tc := range cases {
		if got := mcpEndpointURL(tc.server); got != tc.want {
			t.Errorf("mcpEndpointURL(%q) = %q, want %q", tc.server, got, tc.want)
		}
	}
}

func TestMCPBridgeForwardsMessagesAndSkipsNotificationAck(t *testing.T) {
	var authHeaders []string
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeaders = append(authHeaders, r.Header.Get("Authorization"))
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		if strings.Contains(string(body), "notifications/") {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		// Echo the message back as the JSON-RPC response for the bridge test.
		_, _ = w.Write(body)
	}))
	defer hub.Close()

	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"ping"}`,
		``,
	}, "\n")

	var out bytes.Buffer
	var err error
	// Drive the bridge through the public flag surface.
	err = runMCPWithIO([]string{"--server", hub.URL, "--token", "bridge-secret"}, strings.NewReader(input), &out)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("bridge output lines = %d (%q), want 2", len(lines), out.String())
	}
	for i, line := range lines {
		var msg map[string]any
		if err := json.Unmarshal([]byte(line), &msg); err != nil {
			t.Fatalf("bridge output line %d not JSON: %v", i, err)
		}
	}
	if len(authHeaders) != 3 {
		t.Fatalf("hub saw %d requests, want 3", len(authHeaders))
	}
	for _, header := range authHeaders {
		if header != "Bearer bridge-secret" {
			t.Fatalf("Authorization header = %q, want Bearer bridge-secret", header)
		}
	}
}

func TestMCPBridgeSurfacesHubErrors(t *testing.T) {
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "mcp disabled", http.StatusNotFound)
	}))
	defer hub.Close()

	client := &mcpBridgeClient{endpoint: hub.URL + "/mcp", httpClient: hub.Client()}
	_, err := client.call(context.Background(), []byte(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	if err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("call error = %v, want 404 mention", err)
	}
}

func TestRunMCPRejectsExtraArgsAndLocalWithoutDatabase(t *testing.T) {
	var out bytes.Buffer
	if err := runMCPWithIO([]string{"extra"}, strings.NewReader(""), &out); err == nil {
		t.Fatal("extra args: want error")
	}
	if err := runMCPWithIO([]string{"--local"}, strings.NewReader(""), &out); err == nil || !strings.Contains(err.Error(), "--database") {
		t.Fatalf("--local without --database error = %v", err)
	}
}

func TestRunMCPLocalStdioServesTools(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "tokemon.db")
	store, err := database.Open(dbPath, catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	_, err = store.Ingest(context.Background(), []usage.Event{
		{
			SchemaVersion: usage.SchemaVersion,
			EventID:       "mcp-local-1",
			Timestamp:     time.Date(2026, 1, 15, 12, 0, 0, 0, time.UTC),
			MachineID:     "mcp-machine",
			Provider:      "anthropic",
			Model:         "claude-sonnet-4-5",
			Tool:          "claude-code",
			SessionID:     "sess-local",
			TotalTokens:   usage.Int64(42),
			TokenAccuracy: usage.AccuracyReported,
			Source:        usage.Source{Adapter: "claude-code", AdapterVersion: "test"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"get_daily_summary","arguments":{"date":"2026-01-15"}}}`,
		``,
	}, "\n")
	var out bytes.Buffer
	err = runMCPWithIO([]string{"--local", "--database", dbPath, "--catalog", filepath.Join(t.TempDir(), "missing.yaml")}, strings.NewReader(input), &out)
	if err != nil {
		t.Fatal(err)
	}
	body := out.String()
	for _, want := range []string{`"name":"get_daily_summary"`, `"name":"list_machines"`, `"tokens":42`} {
		if !strings.Contains(body, want) {
			t.Fatalf("local stdio output missing %s: %s", want, body)
		}
	}
	if lines := strings.Count(strings.TrimSpace(body), "\n"); lines != 2 {
		t.Fatalf("local stdio output = %d lines, want 3 responses:\n%s", lines+1, body)
	}
}
