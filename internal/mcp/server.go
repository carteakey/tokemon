// Package mcp implements a minimal, read-only Model Context Protocol (MCP)
// server over JSON-RPC 2.0 using only the Go standard library.
//
// It supports the methods a stateless MCP client needs at minimum:
// initialize, notifications/initialized (and other notifications), ping,
// tools/list, and tools/call. Tool handlers are supplied by the caller, so
// this package stays free of any Tokemon storage concerns. The same Server
// can be driven over HTTP (ServeHTTP, the Streamable HTTP JSON mode) or over
// newline-delimited stdio (ServeStdio); see stdio.go.
package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// DefaultProtocolVersion is the MCP protocol version offered when the client
// does not request a version this server supports.
const DefaultProtocolVersion = "2025-03-26"

// supportedProtocolVersions are echoed back when a client requests them.
var supportedProtocolVersions = map[string]bool{
	"2024-11-05": true,
	"2025-03-26": true,
	"2025-06-18": true,
}

// JSON-RPC 2.0 error codes used by this package.
const (
	ErrorParse           = -32700
	ErrorInvalidRequest  = -32600
	ErrorMethodNotFound  = -32601
	ErrorInvalidParams   = -32602
	ErrorInternal        = -32603
	jsonRPCVersion       = "2.0"
	defaultMaxMessage    = 1 << 20
	defaultServerName    = "tokemon"
	defaultServerVersion = "dev"
)

// Request is one JSON-RPC 2.0 request or notification.
type Request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

// IsNotification reports whether the request must not be answered. A
// notification has no id member; any notifications/* method is also treated
// as a notification even if a client mistakenly adds an id.
func (r Request) IsNotification() bool {
	if strings.HasPrefix(r.Method, "notifications/") {
		return true
	}
	return len(bytes.TrimSpace(r.ID)) == 0
}

// Error is a JSON-RPC 2.0 error object.
type Error struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

func (e *Error) Error() string {
	if e == nil {
		return "<nil>"
	}
	return e.Message
}

// Response is one JSON-RPC 2.0 response. Exactly one of Result or Error is
// set. An absent id marshals as omitted; parse errors use an explicit null id.
type Response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *Error          `json:"error,omitempty"`
}

// ToolAnnotations carries MCP tool hints. Tokemon tools are read-only, so
// handlers registered here advertise readOnlyHint: true by default.
type ToolAnnotations struct {
	ReadOnlyHint    bool `json:"readOnlyHint,omitempty"`
	DestructiveHint bool `json:"destructiveHint,omitempty"`
	IdempotentHint  bool `json:"idempotentHint,omitempty"`
	OpenWorldHint   bool `json:"openWorldHint,omitempty"`
}

// Tool is a tool as advertised in tools/list.
type Tool struct {
	Name        string           `json:"name"`
	Description string           `json:"description,omitempty"`
	InputSchema json.RawMessage  `json:"inputSchema"`
	Annotations *ToolAnnotations `json:"annotations,omitempty"`
}

// HandlerFunc executes one tool call. args is the raw arguments object from
// the tools/call params (it may be empty or null). The returned value becomes
// both the structuredContent and the JSON text content of the result.
type HandlerFunc func(ctx context.Context, args json.RawMessage) (any, error)

// ToolDef registers one tool with the server.
type ToolDef struct {
	Name        string
	Description string
	// InputSchema is a JSON Schema object for the tool arguments. An empty
	// schema defaults to a permissive object schema.
	InputSchema json.RawMessage
	Handler     HandlerFunc
}

// Options configures a Server. Zero values fall back to Tokemon defaults.
type Options struct {
	Name            string
	Version         string
	ProtocolVersion string
}

// Server is a stateless JSON-RPC 2.0 MCP server.
type Server struct {
	name            string
	version         string
	protocolVersion string
	tools           []ToolDef
	byName          map[string]ToolDef
}

// NewServer builds a Server advertising tools in the given order. Tools with
// an empty name or a nil handler are skipped; later duplicates of a name win.
func NewServer(opts Options, tools []ToolDef) *Server {
	s := &Server{
		name:            strings.TrimSpace(opts.Name),
		version:         strings.TrimSpace(opts.Version),
		protocolVersion: strings.TrimSpace(opts.ProtocolVersion),
		byName:          make(map[string]ToolDef, len(tools)),
	}
	if s.name == "" {
		s.name = defaultServerName
	}
	if s.version == "" {
		s.version = defaultServerVersion
	}
	if s.protocolVersion == "" {
		s.protocolVersion = DefaultProtocolVersion
	}
	for _, tool := range tools {
		if strings.TrimSpace(tool.Name) == "" || tool.Handler == nil {
			continue
		}
		replaced := false
		for i, existing := range s.tools {
			if existing.Name == tool.Name {
				s.tools[i] = tool
				replaced = true
				break
			}
		}
		if !replaced {
			s.tools = append(s.tools, tool)
		}
		s.byName[tool.Name] = tool
	}
	return s
}

// Tools returns the advertised tool list, in registration order.
func (s *Server) Tools() []Tool {
	tools := make([]Tool, 0, len(s.tools))
	for _, def := range s.tools {
		tools = append(tools, def.listing())
	}
	return tools
}

func (def ToolDef) listing() Tool {
	schema := def.InputSchema
	if len(bytes.TrimSpace(schema)) == 0 {
		schema = json.RawMessage(`{"type":"object","properties":{}}`)
	}
	return Tool{
		Name:        def.Name,
		Description: def.Description,
		InputSchema: schema,
		Annotations: &ToolAnnotations{ReadOnlyHint: true, IdempotentHint: true},
	}
}

type initializeParams struct {
	ProtocolVersion string `json:"protocolVersion"`
}

type initializeResult struct {
	ProtocolVersion string               `json:"protocolVersion"`
	Capabilities    initializeCaps       `json:"capabilities"`
	ServerInfo      initializeServerInfo `json:"serverInfo"`
}

type initializeCaps struct {
	Tools toolsCapability `json:"tools"`
}

type toolsCapability struct {
	ListChanged bool `json:"listChanged"`
}

type initializeServerInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

type toolsListResult struct {
	Tools []Tool `json:"tools"`
}

type toolsCallParams struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

type contentBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type toolCallResult struct {
	Content           []contentBlock  `json:"content"`
	StructuredContent json.RawMessage `json:"structuredContent,omitempty"`
	IsError           bool            `json:"isError,omitempty"`
}

// Handle processes one decoded JSON-RPC request. The second return value is
// false for notifications, which never receive a response.
func (s *Server) Handle(ctx context.Context, req Request) (Response, bool) {
	if req.IsNotification() {
		return Response{}, false
	}
	fail := func(code int, message string) (Response, bool) {
		return Response{
			JSONRPC: jsonRPCVersion,
			ID:      req.ID,
			Error:   &Error{Code: code, Message: message},
		}, true
	}
	if req.JSONRPC != jsonRPCVersion {
		return fail(ErrorInvalidRequest, fmt.Sprintf("invalid jsonrpc version %q; want %q", req.JSONRPC, jsonRPCVersion))
	}
	if strings.TrimSpace(req.Method) == "" {
		return fail(ErrorInvalidRequest, "missing method")
	}

	succeed := func(result any) (Response, bool) {
		raw, err := json.Marshal(result)
		if err != nil {
			return fail(ErrorInternal, err.Error())
		}
		return Response{JSONRPC: jsonRPCVersion, ID: req.ID, Result: raw}, true
	}

	switch req.Method {
	case "initialize":
		var params initializeParams
		if len(bytes.TrimSpace(req.Params)) > 0 && string(bytes.TrimSpace(req.Params)) != "null" {
			if err := json.Unmarshal(req.Params, &params); err != nil {
				return fail(ErrorInvalidParams, fmt.Sprintf("invalid initialize params: %v", err))
			}
		}
		protocolVersion := s.protocolVersion
		if supportedProtocolVersions[params.ProtocolVersion] {
			protocolVersion = params.ProtocolVersion
		}
		return succeed(initializeResult{
			ProtocolVersion: protocolVersion,
			Capabilities:    initializeCaps{Tools: toolsCapability{ListChanged: false}},
			ServerInfo:      initializeServerInfo{Name: s.name, Version: s.version},
		})
	case "ping":
		return succeed(struct{}{})
	case "tools/list":
		tools := s.Tools()
		if tools == nil {
			tools = []Tool{}
		}
		return succeed(toolsListResult{Tools: tools})
	case "tools/call":
		var params toolsCallParams
		if err := json.Unmarshal(req.Params, &params); err != nil {
			return fail(ErrorInvalidParams, fmt.Sprintf("invalid tools/call params: %v", err))
		}
		if strings.TrimSpace(params.Name) == "" {
			return fail(ErrorInvalidParams, "tools/call requires a tool name")
		}
		def, ok := s.byName[params.Name]
		if !ok {
			return fail(ErrorInvalidParams, fmt.Sprintf("unknown tool %q", params.Name))
		}
		value, err := def.Handler(ctx, params.Arguments)
		if err != nil {
			// Tool execution failures are reported in-band as a result with
			// isError, per the MCP spec, not as a JSON-RPC error.
			return succeed(toolCallResult{
				Content: []contentBlock{{Type: "text", Text: err.Error()}},
				IsError: true,
			})
		}
		return succeed(makeToolCallResult(value))
	default:
		return fail(ErrorMethodNotFound, fmt.Sprintf("method %q not found", req.Method))
	}
}

func makeToolCallResult(value any) toolCallResult {
	if value == nil {
		value = map[string]any{}
	}
	raw, err := json.Marshal(value)
	if err != nil {
		raw = []byte("null")
	}
	return toolCallResult{
		Content:           []contentBlock{{Type: "text", Text: string(raw)}},
		StructuredContent: raw,
	}
}

// HandleMessage processes one raw JSON-RPC message: a single request object
// or a batch array. It returns the response bytes, or nil (with a nil error)
// for notifications. Malformed JSON yields a parse-error response rather
// than a Go error, so HTTP transports can answer it as a JSON-RPC error.
func (s *Server) HandleMessage(ctx context.Context, raw []byte) ([]byte, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, nil
	}
	if trimmed[0] == '[' {
		var batch []json.RawMessage
		if err := json.Unmarshal(trimmed, &batch); err != nil {
			return marshalResponse(errorResponse(json.RawMessage("null"), ErrorParse, "parse error: "+err.Error()))
		}
		if len(batch) == 0 {
			return marshalResponse(errorResponse(json.RawMessage("null"), ErrorInvalidRequest, "empty batch request"))
		}
		responses := make([]Response, 0, len(batch))
		for _, item := range batch {
			resp, ok := s.handleRaw(ctx, item)
			if ok {
				responses = append(responses, resp)
			}
		}
		if len(responses) == 0 {
			return nil, nil
		}
		return json.Marshal(responses)
	}
	resp, ok := s.handleRaw(ctx, trimmed)
	if !ok {
		return nil, nil
	}
	return marshalResponse(resp)
}

func (s *Server) handleRaw(ctx context.Context, raw []byte) (Response, bool) {
	var req Request
	if err := json.Unmarshal(raw, &req); err != nil {
		return errorResponse(json.RawMessage("null"), ErrorParse, "parse error: "+err.Error()), true
	}
	return s.Handle(ctx, req)
}

func errorResponse(id json.RawMessage, code int, message string) Response {
	return Response{
		JSONRPC: jsonRPCVersion,
		ID:      id,
		Error:   &Error{Code: code, Message: message},
	}
}

func marshalResponse(resp Response) ([]byte, error) {
	return json.Marshal(resp)
}

// ServeHTTP implements the stateless Streamable HTTP JSON mode: POST one
// JSON-RPC message, receive one JSON response (or 202 Accepted for
// notifications). Only POST is supported; there is no server-initiated SSE
// stream, so GET is rejected with 405. Authentication and endpoint gating
// are the caller's responsibility.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
		return
	}
	if contentType := strings.TrimSpace(r.Header.Get("Content-Type")); contentType != "" && !strings.HasPrefix(strings.ToLower(contentType), "application/json") {
		http.Error(w, http.StatusText(http.StatusUnsupportedMediaType), http.StatusUnsupportedMediaType)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, defaultMaxMessage+1))
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(errorResponse(json.RawMessage("null"), ErrorInvalidRequest, "could not read request body"))
		return
	}
	if len(body) > defaultMaxMessage {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusRequestEntityTooLarge)
		_ = json.NewEncoder(w).Encode(errorResponse(json.RawMessage("null"), ErrorInvalidRequest, "message too large"))
		return
	}
	out, err := s.HandleMessage(r.Context(), body)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(errorResponse(json.RawMessage("null"), ErrorInternal, err.Error()))
		return
	}
	if len(bytes.TrimSpace(out)) == 0 {
		// Notification: acknowledged with no response body.
		w.WriteHeader(http.StatusAccepted)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(out)
}
