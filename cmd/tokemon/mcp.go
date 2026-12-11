package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/tokemon/tokemon/internal/api"
	"github.com/tokemon/tokemon/internal/database"
	"github.com/tokemon/tokemon/internal/mcp"
)

const defaultMCPTimeout = 30 * time.Second

// runMCP serves Tokemon's read-only MCP tools over stdio. By default it is a
// bridge: each newline-delimited JSON-RPC message from the MCP client is
// forwarded to the hub's POST /mcp endpoint (--server, with --token as the
// dashboard token). With --local it instead opens a local SQLite database
// (--database) and serves the same tools directly in-process, no hub and no
// HTTP listener required.
func runMCP(args []string) error {
	return runMCPWithIO(args, os.Stdin, os.Stdout)
}

func runMCPWithIO(args []string, in io.Reader, out io.Writer) error {
	flags := flag.NewFlagSet("mcp", flag.ContinueOnError)
	serverURL := flags.String("server", envOr("TOKEMON_SERVER_URL", "http://127.0.0.1:8080"), "Tokemon hub base URL (or full /mcp URL) for the stdio bridge")
	token := flags.String("token", mcpTokenFromEnv(), "dashboard token for the hub (defaults to TOKEMON_MCP_TOKEN or TOKEMON_DASHBOARD_TOKEN)")
	databasePath := flags.String("database", "", "local SQLite database path for --local mode")
	catalogPath := flags.String("catalog", envOr("TOKEMON_MODEL_CATALOG", "catalog/models.yaml"), "model catalog YAML path for --local mode")
	timezone := flags.String("timezone", envOr("TOKEMON_ANALYTICS_TIMEZONE", "UTC"), "IANA timezone for --local mode calendar bucketing")
	local := flags.Bool("local", false, "serve tools directly from --database instead of bridging to --server")
	timeout := flags.Duration("timeout", configDurationEnv("TOKEMON_MCP_TIMEOUT", defaultMCPTimeout), "per-request timeout for the hub bridge")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("usage: tokemon mcp [--server URL] [--token TOKEN] | tokemon mcp --local --database PATH")
	}
	if *timeout <= 0 {
		return errors.New("--timeout must be positive")
	}

	if *local {
		if strings.TrimSpace(*databasePath) == "" {
			return errors.New("--database is required with --local")
		}
		return runMCPLocal(*databasePath, *catalogPath, *timezone, in, out)
	}

	client := &mcpBridgeClient{
		endpoint:   mcpEndpointURL(*serverURL),
		token:      *token,
		httpClient: &http.Client{Timeout: *timeout},
	}
	return serveMCPBridge(context.Background(), client, in, out)
}

func mcpTokenFromEnv() string {
	if value := strings.TrimSpace(os.Getenv("TOKEMON_MCP_TOKEN")); value != "" {
		return value
	}
	return strings.TrimSpace(os.Getenv("TOKEMON_DASHBOARD_TOKEN"))
}

func runMCPLocal(databasePath, catalogPath, timezoneName string, in io.Reader, out io.Writer) error {
	modelCatalog, err := loadCatalog(catalogPath)
	if err != nil {
		return err
	}
	location, err := loadTimezone(timezoneName)
	if err != nil {
		return err
	}
	store, err := database.OpenWithLocation(databasePath, modelCatalog, location)
	if err != nil {
		return err
	}
	defer store.Close()
	server, err := api.NewWithConfig(store, api.Config{EnableMCP: true})
	if err != nil {
		return err
	}
	defer server.Close()
	return mcp.ServeStdio(context.Background(), server.MCPServer(), in, out)
}

// mcpBridgeClient forwards raw JSON-RPC messages to a Tokemon hub /mcp
// endpoint and returns the hub's raw response message. A notification
// acknowledgement (202 with no body) yields a nil response.
type mcpBridgeClient struct {
	endpoint   string
	token      string
	httpClient *http.Client
}

func (c *mcpBridgeClient) call(ctx context.Context, raw []byte) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	token := strings.TrimSpace(c.token)
	if len(token) >= len("Bearer ") && strings.EqualFold(token[:len("Bearer ")], "Bearer ") {
		token = strings.TrimSpace(token[len("Bearer "):])
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	client := c.httpClient
	if client == nil {
		client = &http.Client{Timeout: defaultMCPTimeout}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("tokemon hub MCP request: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusAccepted && len(bytes.TrimSpace(body)) == 0 {
		return nil, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		detail := strings.TrimSpace(string(body))
		if detail == "" {
			detail = resp.Status
		}
		return nil, fmt.Errorf("tokemon hub MCP endpoint returned %s: %s", resp.Status, detail)
	}
	return body, nil
}

// serveMCPBridge pumps newline-delimited JSON-RPC between in/out and the hub
// client until EOF. Notification lines the hub acknowledges without a body
// produce no output line.
func serveMCPBridge(ctx context.Context, client *mcpBridgeClient, in io.Reader, out io.Writer) error {
	reader := bufio.NewReader(in)
	writer := bufio.NewWriter(out)
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		line, err := reader.ReadBytes('\n')
		if trimmed := bytes.TrimSpace(line); len(trimmed) > 0 {
			resp, callErr := client.call(ctx, trimmed)
			if callErr != nil {
				return callErr
			}
			if len(bytes.TrimSpace(resp)) > 0 {
				// One JSON-RPC message per line on stdout, regardless of
				// any trailing newline the hub added.
				if _, writeErr := writer.Write(bytes.TrimRight(resp, " \t\r\n")); writeErr != nil {
					return writeErr
				}
				if writeErr := writer.WriteByte('\n'); writeErr != nil {
					return writeErr
				}
				if flushErr := writer.Flush(); flushErr != nil {
					return flushErr
				}
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
}

// mcpEndpointURL normalizes a hub base URL (or an already-complete /mcp URL)
// to the MCP endpoint URL.
func mcpEndpointURL(server string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(server), "/")
	if strings.HasSuffix(trimmed, "/mcp") {
		return trimmed
	}
	return trimmed + "/mcp"
}
