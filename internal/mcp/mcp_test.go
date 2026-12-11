package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func testMCPServer() *Server {
	return NewServer(Options{Name: "tokemon-test", Version: "1.2.3"}, []ToolDef{
		{
			Name:        "echo",
			Description: "Echo the message argument",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"message":{"type":"string"}},"required":["message"],"additionalProperties":false}`),
			Handler: func(_ context.Context, raw json.RawMessage) (any, error) {
				var args struct {
					Message string `json:"message"`
				}
				if err := json.Unmarshal(raw, &args); err != nil {
					return nil, err
				}
				if args.Message == "fail" {
					return nil, errors.New("echo handler exploded")
				}
				return map[string]any{"message": args.Message}, nil
			},
		},
	})
}

func decodeResponse(t *testing.T, raw []byte) Response {
	t.Helper()
	var resp Response
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatalf("decode response %q: %v", raw, err)
	}
	return resp
}

func TestInitializePingToolsListAndCall(t *testing.T) {
	srv := testMCPServer()
	ctx := context.Background()

	out, err := srv.HandleMessage(ctx, []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"test","version":"0"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	resp := decodeResponse(t, out)
	if resp.Error != nil {
		t.Fatalf("initialize error: %+v", resp.Error)
	}
	var init initializeResult
	if err := json.Unmarshal(resp.Result, &init); err != nil {
		t.Fatal(err)
	}
	if init.ProtocolVersion != "2024-11-05" {
		t.Fatalf("protocolVersion = %q, want echoed 2024-11-05", init.ProtocolVersion)
	}
	if init.ServerInfo.Name != "tokemon-test" || init.ServerInfo.Version != "1.2.3" {
		t.Fatalf("serverInfo = %+v", init.ServerInfo)
	}

	// Notifications get no response.
	out, err = srv.HandleMessage(ctx, []byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 0 {
		t.Fatalf("notification response = %q, want empty", out)
	}

	out, err = srv.HandleMessage(ctx, []byte(`{"jsonrpc":"2.0","id":2,"method":"ping"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp = decodeResponse(t, out)
	if resp.Error != nil || string(resp.Result) != "{}" {
		t.Fatalf("ping response = %+v result=%s", resp.Error, resp.Result)
	}

	out, err = srv.HandleMessage(ctx, []byte(`{"jsonrpc":"2.0","id":3,"method":"tools/list","params":{}}`))
	if err != nil {
		t.Fatal(err)
	}
	resp = decodeResponse(t, out)
	var list toolsListResult
	if err := json.Unmarshal(resp.Result, &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Tools) != 1 || list.Tools[0].Name != "echo" {
		t.Fatalf("tools/list = %+v", list.Tools)
	}
	if list.Tools[0].Annotations == nil || !list.Tools[0].Annotations.ReadOnlyHint {
		t.Fatalf("tool annotations = %+v, want readOnlyHint", list.Tools[0].Annotations)
	}

	out, err = srv.HandleMessage(ctx, []byte(`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"echo","arguments":{"message":"hi"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	resp = decodeResponse(t, out)
	if resp.Error != nil {
		t.Fatalf("tools/call error: %+v", resp.Error)
	}
	var call toolCallResult
	if err := json.Unmarshal(resp.Result, &call); err != nil {
		t.Fatal(err)
	}
	if call.IsError || len(call.Content) != 1 || !strings.Contains(call.Content[0].Text, `"hi"`) {
		t.Fatalf("tool call result = %+v", call)
	}
	var structured struct {
		Message string `json:"message"`
	}
	if err := json.Unmarshal(call.StructuredContent, &structured); err != nil {
		t.Fatal(err)
	}
	if structured.Message != "hi" {
		t.Fatalf("structuredContent = %+v", structured)
	}
}

func TestUnknownMethodToolHandlerErrorAndParseError(t *testing.T) {
	srv := testMCPServer()
	ctx := context.Background()
	cases := []struct {
		name string
		raw  string
		code int
	}{
		{"unknown method", `{"jsonrpc":"2.0","id":1,"method":"nope"}`, ErrorMethodNotFound},
		{"unknown tool", `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"ghost","arguments":{}}}`, ErrorInvalidParams},
		{"missing tool name", `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"arguments":{}}}`, ErrorInvalidParams},
		{"wrong version", `{"jsonrpc":"1.0","id":4,"method":"ping"}`, ErrorInvalidRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, err := srv.HandleMessage(ctx, []byte(tc.raw))
			if err != nil {
				t.Fatal(err)
			}
			resp := decodeResponse(t, out)
			if resp.Error == nil || resp.Error.Code != tc.code {
				t.Fatalf("response error = %+v, want code %d", resp.Error, tc.code)
			}
		})
	}

	out, err := srv.HandleMessage(ctx, []byte(`{"jsonrpc":"2.0","id":`))
	if err != nil {
		t.Fatal(err)
	}
	resp := decodeResponse(t, out)
	if resp.Error == nil || resp.Error.Code != ErrorParse || string(resp.ID) != "null" {
		t.Fatalf("parse error response = %+v id=%s", resp.Error, resp.ID)
	}

	out, err = srv.HandleMessage(ctx, []byte(`{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"echo","arguments":{"message":"fail"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	resp = decodeResponse(t, out)
	if resp.Error != nil {
		t.Fatalf("handler failure must be an in-band tool error, got JSON-RPC error %+v", resp.Error)
	}
	var call toolCallResult
	if err := json.Unmarshal(resp.Result, &call); err != nil {
		t.Fatal(err)
	}
	if !call.IsError || len(call.Content) == 0 || !strings.Contains(call.Content[0].Text, "exploded") {
		t.Fatalf("tool error result = %+v", call)
	}
}

func TestServeStdioSkipsNotifications(t *testing.T) {
	srv := testMCPServer()
	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		``,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`,
		``,
	}, "\n")
	var out bytes.Buffer
	if err := ServeStdio(context.Background(), srv, strings.NewReader(input), &out); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("stdio output lines = %d (%q), want 2", len(lines), out.String())
	}
	resp := decodeResponse(t, []byte(lines[1]))
	var list toolsListResult
	if err := json.Unmarshal(resp.Result, &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Tools) != 1 || list.Tools[0].Name != "echo" {
		t.Fatalf("tools = %+v", list.Tools)
	}
}

func TestServeHTTPPostOnlyAndNotification202(t *testing.T) {
	srv := testMCPServer()

	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/mcp", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET status = %d, want 405", rec.Code)
	}

	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","method":"notifications/initialized"}`))
	req.Header.Set("Content-Type", "application/json")
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted || rec.Body.Len() != 0 {
		t.Fatalf("notification status = %d body=%q, want 202 empty", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":7,"method":"ping"}`))
	req.Header.Set("Content-Type", "application/json")
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("ping status = %d, want 200", rec.Code)
	}
	resp := decodeResponse(t, rec.Body.Bytes())
	if string(resp.ID) != "7" {
		t.Fatalf("ping id = %s", resp.ID)
	}
}
