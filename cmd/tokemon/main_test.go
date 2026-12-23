package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	localagent "github.com/tokemon/tokemon/internal/agent"
	"github.com/tokemon/tokemon/internal/catalog"
	"github.com/tokemon/tokemon/internal/database"
	"github.com/tokemon/tokemon/internal/usage"
	"golang.org/x/crypto/bcrypt"
)

func TestRunCatalogValidate(t *testing.T) {
	path := filepath.Join("..", "..", "catalog", "models.yaml")
	if err := run([]string{"catalog", "validate", "--catalog", path}); err != nil {
		t.Fatal(err)
	}
}

func TestServeHTTPGracefulShutdown(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: http.NotFoundHandler()}
	go func() {
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()
	if err := serveHTTP(ctx, server, listener, time.Second); err != nil {
		t.Fatalf("serveHTTP shutdown: %v", err)
	}
}

func TestServeHTTPShutdownClosesIdleStateNewConnectionsPromptly(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: http.NotFoundHandler()}
	errCh := make(chan error, 1)
	go func() {
		errCh <- serveHTTP(ctx, server, listener, 10*time.Second)
	}()

	// Open a raw TCP connection without sending any HTTP bytes (StateNew on server).
	conn, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatalf("dial %s: %v", listener.Addr().String(), err)
	}
	defer conn.Close()

	// Ensure server has accepted and registered the connection in StateNew.
	time.Sleep(30 * time.Millisecond)

	started := time.Now()
	cancel()
	if err := <-errCh; err != nil {
		t.Fatalf("serveHTTP shutdown with StateNew conn: %v", err)
	}
	if elapsed := time.Since(started); elapsed >= 2*time.Second {
		t.Fatalf("serveHTTP shutdown took %v with idle StateNew conn; expected prompt close (<2s)", elapsed)
	}
}

func TestServeHTTPShutdownAllowsInFlightStateActiveRequestToFinish(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	inHandler := make(chan struct{})
	release := make(chan struct{})
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(inHandler)
		<-release
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("completed"))
	})}
	errCh := make(chan error, 1)
	go func() {
		errCh <- serveHTTP(ctx, server, listener, 2*time.Second)
	}()

	respCh := make(chan *http.Response, 1)
	reqErrCh := make(chan error, 1)
	go func() {
		resp, err := http.Get("http://" + listener.Addr().String() + "/work")
		if err != nil {
			reqErrCh <- err
			return
		}
		respCh <- resp
	}()

	<-inHandler
	// Begin graceful shutdown while the StateActive request is in flight.
	cancel()
	// Hold past newConnShutdownGrace (250ms) so we prove StateActive is NOT killed by registerNewConnShutdown.
	time.Sleep(350 * time.Millisecond)
	close(release)

	select {
	case err := <-reqErrCh:
		t.Fatalf("in-flight StateActive request aborted: %v", err)
	case resp := <-respCh:
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || string(body) != "completed" {
			t.Fatalf("in-flight response = %d %q, want 200 completed", resp.StatusCode, string(body))
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for in-flight response")
	}

	if err := <-errCh; err != nil {
		t.Fatalf("serveHTTP shutdown returned error: %v", err)
	}
}

func TestServeHTTPShutdownDeadlineExceededForcesClose(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	inHandler := make(chan struct{})
	unblock := make(chan struct{})
	defer close(unblock)

	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(inHandler)
		// Deliberately ignore r.Context() to simulate a stuck handler.
		<-unblock
	})}
	errCh := make(chan error, 1)
	go func() {
		errCh <- serveHTTP(ctx, server, listener, 80*time.Millisecond)
	}()

	reqDone := make(chan error, 1)
	go func() {
		resp, err := http.Get("http://" + listener.Addr().String() + "/stuck")
		if err == nil {
			resp.Body.Close()
		}
		reqDone <- err
	}()

	<-inHandler
	cancel()

	serveErr := <-errCh
	if !errors.Is(serveErr, context.DeadlineExceeded) {
		t.Fatalf("serveHTTP error = %v, want context.DeadlineExceeded", serveErr)
	}
	select {
	case err := <-reqDone:
		if err == nil {
			t.Fatal("expected stuck client request to fail after server.Close()")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("stuck client request was not closed by server.Close()")
	}
}

func TestRunArtValidate(t *testing.T) {
	path := filepath.Join("..", "..", "web", "static", "tokemon")
	if err := run([]string{"art", "validate", "--dir", path}); err != nil {
		t.Fatal(err)
	}
}

func TestRunCatalogValidateRejectsInvalidCatalog(t *testing.T) {
	path := filepath.Join(t.TempDir(), "models.yaml")
	if err := os.WriteFile(path, []byte("schema_version: 1\nmodels: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := run([]string{"catalog", "validate", "--catalog", path})
	if err == nil || !strings.Contains(err.Error(), `schema_version must be "2"`) {
		t.Fatalf("unexpected validation error: %v", err)
	}
}

func TestReadEventsRejectsSensitiveFieldsBeforeInspectOutput(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sensitive.jsonl")
	line := `{"schema_version":"1","event_id":"inspect-sensitive","timestamp":"2026-07-12T12:00:00Z","machine_id":"machine","provider":"example","model":"model","tool":"generic-jsonl","token_accuracy":"reported","prompt":"private prompt","total_tokens":1}` + "\n"
	if err := os.WriteFile(path, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readEvents(path); err == nil || !strings.Contains(err.Error(), "disallowed sensitive content") {
		t.Fatalf("readEvents error = %v, want privacy rejection", err)
	}
}

func TestReadEventsRejectsSensitiveNestedSourceFields(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested-sensitive.jsonl")
	line := `{"schema_version":"1","event_id":"inspect-source-sensitive","timestamp":"2026-07-12T12:00:00Z","machine_id":"machine","provider":"example","model":"model","tool":"generic-jsonl","token_accuracy":"reported","source":{"adapter":"generic-jsonl","path":"/private/repository"}}` + "\n"
	if err := os.WriteFile(path, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readEvents(path); err == nil || !strings.Contains(err.Error(), "disallowed sensitive content") {
		t.Fatalf("readEvents error = %v, want nested privacy rejection", err)
	}
}

func TestApplyServerConfigPrecedence(t *testing.T) {
	t.Setenv("TOKEMON_SERVER_ADDR", "")
	t.Setenv("TOKEMON_DATABASE", "")
	t.Setenv("TOKEMON_INGEST_TOKEN", "")
	t.Setenv("TOKEMON_MODEL_CATALOG", "")
	t.Setenv("TOKEMON_ANALYTICS_TIMEZONE", "")
	t.Setenv("TOKEMON_QUOTAS", "")
	t.Setenv("TOKEMON_BACKUP_DIR", "")
	t.Setenv("TOKEMON_BACKUP_RETENTION", "")
	t.Setenv("TOKEMON_BACKUP_INTERVAL", "")

	flags := flag.NewFlagSet("serve", flag.ContinueOnError)
	addr := flags.String("addr", ":8080", "")
	databasePath := flags.String("database", "tokemon.db", "")
	ingestToken := flags.String("ingest-token", "", "")
	catalogPath := flags.String("catalog", "catalog/models.yaml", "")
	timezone := flags.String("timezone", "UTC", "")
	quotasPath := flags.String("quotas", "", "")
	backupDir := flags.String("backup-dir", "", "")
	backupRetention := flags.Int("backup-retention", defaultBackupRetention, "")
	backupInterval := flags.Duration("backup-interval", defaultBackupInterval, "")
	if err := flags.Parse([]string{}); err != nil {
		t.Fatal(err)
	}
	applyServerConfig(flags, map[string]string{
		"TOKEMON_SERVER_ADDR":        "0.0.0.0:18080",
		"TOKEMON_DATABASE":           "/tmp/tokemon.db",
		"TOKEMON_INGEST_TOKEN":       "file-token",
		"TOKEMON_MODEL_CATALOG":      "/tmp/models.yaml",
		"TOKEMON_ANALYTICS_TIMEZONE": "America/Toronto",
		"TOKEMON_QUOTAS":             "/tmp/quotas.yaml",
		"TOKEMON_BACKUP_DIR":         "/tmp/backups",
		"TOKEMON_BACKUP_RETENTION":   "14",
		"TOKEMON_BACKUP_INTERVAL":    "12h",
	}, addr, databasePath, ingestToken, catalogPath, timezone, quotasPath, backupDir, backupRetention, backupInterval)
	if *addr != "0.0.0.0:18080" || *databasePath != "/tmp/tokemon.db" || *ingestToken != "file-token" || *catalogPath != "/tmp/models.yaml" || *timezone != "America/Toronto" || *quotasPath != "/tmp/quotas.yaml" || *backupDir != "/tmp/backups" || *backupRetention != 14 || *backupInterval != 12*time.Hour {
		t.Fatalf("config values not applied: addr=%q database=%q token=%q catalog=%q timezone=%q quotas=%q backupDir=%q retention=%d interval=%v",
			*addr, *databasePath, *ingestToken, *catalogPath, *timezone, *quotasPath, *backupDir, *backupRetention, *backupInterval)
	}

	// Environment variables override server.env.
	t.Setenv("TOKEMON_QUOTAS", "/env/quotas.yaml")
	t.Setenv("TOKEMON_BACKUP_INTERVAL", "0")
	flags2 := flag.NewFlagSet("serve", flag.ContinueOnError)
	addr2 := flags2.String("addr", ":8080", "")
	databasePath2 := flags2.String("database", "tokemon.db", "")
	ingestToken2 := flags2.String("ingest-token", "", "")
	catalogPath2 := flags2.String("catalog", "catalog/models.yaml", "")
	timezone2 := flags2.String("timezone", "UTC", "")
	quotasPath2 := flags2.String("quotas", envOr("TOKEMON_QUOTAS", ""), "")
	backupDir2 := flags2.String("backup-dir", "", "")
	backupRetention2 := flags2.Int("backup-retention", configIntEnv("TOKEMON_BACKUP_RETENTION", defaultBackupRetention), "")
	backupInterval2 := flags2.Duration("backup-interval", configDurationEnv("TOKEMON_BACKUP_INTERVAL", defaultBackupInterval), "")
	if err := flags2.Parse([]string{}); err != nil {
		t.Fatal(err)
	}
	applyServerConfig(flags2, map[string]string{
		"TOKEMON_QUOTAS":          "/tmp/quotas.yaml",
		"TOKEMON_BACKUP_INTERVAL": "12h",
	}, addr2, databasePath2, ingestToken2, catalogPath2, timezone2, quotasPath2, backupDir2, backupRetention2, backupInterval2)
	if *quotasPath2 != "/env/quotas.yaml" || *backupInterval2 != 0 {
		t.Fatalf("env did not override config file: quotas=%q interval=%v", *quotasPath2, *backupInterval2)
	}

	// Explicit CLI flags override both env and server.env.
	if err := flags.Set("addr", "127.0.0.1:9999"); err != nil {
		t.Fatal(err)
	}
	if err := flags.Set("quotas", "/flag/quotas.yaml"); err != nil {
		t.Fatal(err)
	}
	if err := flags.Set("backup-retention", "5"); err != nil {
		t.Fatal(err)
	}
	applyServerConfig(flags, map[string]string{
		"TOKEMON_SERVER_ADDR":      "0.0.0.0:18080",
		"TOKEMON_QUOTAS":           "/tmp/quotas.yaml",
		"TOKEMON_BACKUP_RETENTION": "14",
	}, addr, databasePath, ingestToken, catalogPath, timezone, quotasPath, backupDir, backupRetention, backupInterval)
	if *addr != "127.0.0.1:9999" || *quotasPath != "/flag/quotas.yaml" || *backupRetention != 5 {
		t.Fatalf("explicit flags were overwritten: addr=%q quotas=%q retention=%d", *addr, *quotasPath, *backupRetention)
	}
}

func TestApplyServerAlertConfigPrecedence(t *testing.T) {
	t.Setenv("TOKEMON_ALERT_WEBHOOK_URL", "")
	t.Setenv("TOKEMON_ALERT_NTFY_URL", "")

	flags := flag.NewFlagSet("serve", flag.ContinueOnError)
	webhook := flags.String("alert-webhook-url", "", "")
	ntfy := flags.String("alert-ntfy-url", "", "")
	if err := flags.Parse([]string{}); err != nil {
		t.Fatal(err)
	}
	applyServerAlertConfig(flags, map[string]string{
		"TOKEMON_ALERT_WEBHOOK_URL": "https://hooks.example.com/tokemon",
		"TOKEMON_ALERT_NTFY_URL":    "https://ntfy.sh/tokemon-file",
	}, webhook, ntfy)
	if *webhook != "https://hooks.example.com/tokemon" || *ntfy != "https://ntfy.sh/tokemon-file" {
		t.Fatalf("dotenv alert config not applied: webhook=%q ntfy=%q", *webhook, *ntfy)
	}

	t.Setenv("TOKEMON_ALERT_WEBHOOK_URL", "https://env.example.com/hook")
	flags2 := flag.NewFlagSet("serve", flag.ContinueOnError)
	webhook2 := flags2.String("alert-webhook-url", os.Getenv("TOKEMON_ALERT_WEBHOOK_URL"), "")
	ntfy2 := flags2.String("alert-ntfy-url", os.Getenv("TOKEMON_ALERT_NTFY_URL"), "")
	if err := flags2.Parse([]string{}); err != nil {
		t.Fatal(err)
	}
	applyServerAlertConfig(flags2, map[string]string{
		"TOKEMON_ALERT_WEBHOOK_URL": "https://hooks.example.com/tokemon",
		"TOKEMON_ALERT_NTFY_URL":    "https://ntfy.sh/tokemon-file",
	}, webhook2, ntfy2)
	if *webhook2 != "https://env.example.com/hook" || *ntfy2 != "https://ntfy.sh/tokemon-file" {
		t.Fatalf("env did not override dotenv: webhook=%q ntfy=%q", *webhook2, *ntfy2)
	}

	if err := flags.Set("alert-ntfy-url", "https://ntfy.sh/flag-override"); err != nil {
		t.Fatal(err)
	}
	applyServerAlertConfig(flags, map[string]string{
		"TOKEMON_ALERT_NTFY_URL": "https://ntfy.sh/tokemon-file",
	}, webhook, ntfy)
	if *ntfy != "https://ntfy.sh/flag-override" {
		t.Fatalf("CLI flag was overwritten: ntfy=%q", *ntfy)
	}
}

func TestApplyAgentConfigProjectLabelOptOut(t *testing.T) {
	t.Setenv("TOKEMON_INCLUDE_PROJECTS", "")
	flags := flag.NewFlagSet("agent", flag.ContinueOnError)
	serverURL := flags.String("server", "http://localhost", "")
	token := flags.String("token", "token", "")
	machineID := flags.String("machine-id", "machine", "")
	home := flags.String("home", "/tmp/home", "")
	adapters := flags.String("adapters", "codex", "")
	interval := flags.Duration("interval", time.Minute, "")
	statePath := flags.String("state", "/tmp/state.db", "")
	includeProjects := flags.Bool("include-projects", true, "")
	if err := flags.Parse(nil); err != nil {
		t.Fatal(err)
	}
	applyAgentConfig(flags, map[string]string{"TOKEMON_INCLUDE_PROJECTS": "false"}, serverURL, token, machineID, home, adapters, interval, statePath, includeProjects)
	if *includeProjects {
		t.Fatal("config opt-out did not disable project labels")
	}
}

func TestRunAgentPersistsStateAndRetriesAfterFailedUpload(t *testing.T) {
	home := t.TempDir()
	transcriptDir := filepath.Join(home, ".claude", "projects", "project")
	if err := os.MkdirAll(transcriptDir, 0o755); err != nil {
		t.Fatal(err)
	}
	transcript := `{"type":"assistant","timestamp":"2026-07-13T12:00:00Z","sessionId":"session-1","message":{"model":"claude-sonnet","usage":{"input_tokens":10,"output_tokens":20,"cache_read_input_tokens":30,"cache_creation_input_tokens":40}}}` + "\n"
	if err := os.WriteFile(filepath.Join(transcriptDir, "session.jsonl"), []byte(transcript), 0o600); err != nil {
		t.Fatal(err)
	}

	calls := 0
	failUpload, failHeartbeat := true, false
	var heartbeats []localagent.HeartbeatRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.URL.Path == "/api/v1/agents/heartbeat" {
			var heartbeat localagent.HeartbeatRequest
			if err := json.NewDecoder(r.Body).Decode(&heartbeat); err != nil {
				t.Errorf("decode heartbeat: %v", err)
			}
			heartbeats = append(heartbeats, heartbeat)
			if failHeartbeat {
				http.Error(w, "heartbeat failure", http.StatusServiceUnavailable)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"ok"}`))
			return
		}
		if r.URL.Path != "/api/v1/events/batch" {
			t.Fatalf("unexpected agent request path: %q", r.URL.Path)
		}
		calls++
		if failUpload {
			http.Error(w, "temporary failure", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"accepted":1,"duplicates":0,"current_lifetime_tokens":100}`))
	}))
	defer server.Close()
	statePath := filepath.Join(t.TempDir(), "agent-state.db")
	args := []string{"agent", "--server", server.URL, "--home", home, "--machine-id", "machine", "--state", statePath, "--once", "--timeout", "5s"}
	// Each run is a fresh agent process over the same state database.
	poll := func(wantErr bool, wantCalls int) localagent.SourceHealthHeartbeat {
		t.Helper()
		sent := len(heartbeats)
		if err := run(args); (err != nil) != wantErr {
			t.Fatalf("run error = %v, want error %t", err, wantErr)
		}
		if calls != wantCalls {
			t.Fatalf("upload calls = %d, want %d", calls, wantCalls)
		}
		if len(heartbeats) != sent+1 {
			t.Fatalf("heartbeats sent = %d, want 1", len(heartbeats)-sent)
		}
		for _, source := range heartbeats[sent].Sources {
			if source.Adapter == "claude-code" {
				return source
			}
		}
		t.Fatalf("heartbeat has no claude-code source: %+v", heartbeats[sent].Sources)
		return localagent.SourceHealthHeartbeat{}
	}

	failed := poll(true, 1)
	if failed.LastSuccessfulSync != nil || failed.LastErrorClass != "undelivered" || heartbeats[0].SourceErrorCount != 1 {
		t.Fatalf("never-delivered source = %+v (errors %d)", failed, heartbeats[0].SourceErrorCount)
	}
	failUpload = false
	retried := poll(false, 2)
	if retried.LastSuccessfulSync == nil || retried.LastErrorClass != "" {
		t.Fatalf("delivered source = %+v", retried)
	}
	idle := poll(false, 2)
	if idle.LastSuccessfulSync == nil || !idle.LastSuccessfulSync.After(*retried.LastSuccessfulSync) || idle.LastErrorClass != "" {
		t.Fatalf("idle poll did not confirm delivery: %+v after %+v", idle, retried)
	}

	appended := strings.Replace(transcript, "session-1", "session-2", 1)
	if err := os.WriteFile(filepath.Join(transcriptDir, "session.jsonl"), []byte(transcript+appended), 0o600); err != nil {
		t.Fatal(err)
	}
	failUpload = true
	// Twice: the confirmed time must survive a restart while still failing.
	for attempt := range 2 {
		stuck := poll(true, 3+attempt)
		if stuck.LastSuccessfulSync == nil || !stuck.LastSuccessfulSync.Equal(*idle.LastSuccessfulSync) || stuck.LastErrorClass != "undelivered" {
			t.Fatalf("failed upload changed confirmed delivery: %+v, want %v", stuck, idle.LastSuccessfulSync)
		}
	}

	failUpload, failHeartbeat = false, true
	poll(false, 5)
	poll(false, 5) // a lost heartbeat does not block the commit
}

func TestRunAgentReportsScanOutcome(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{}`))
	}))
	defer server.Close()
	unreadable := filepath.Join(t.TempDir(), "usage.jsonl")
	if err := os.WriteFile(unreadable, []byte("{}\n"), 0); err != nil {
		t.Fatal(err)
	}
	for name, extra := range map[string][]string{
		"no sources":        nil,
		"unreadable source": {"--jsonl", unreadable},
	} {
		t.Run(name, func(t *testing.T) {
			args := append([]string{"agent", "--server", server.URL, "--home", t.TempDir(), "--state", filepath.Join(t.TempDir(), "state.db"), "--once"}, extra...)
			output, err := os.CreateTemp(t.TempDir(), "stdout")
			if err != nil {
				t.Fatal(err)
			}
			defer output.Close()
			stdout := os.Stdout
			os.Stdout = output
			runErr := run(args)
			os.Stdout = stdout
			if (runErr != nil) != (extra != nil) {
				t.Fatalf("run error = %v", runErr)
			}
			printed, err := os.ReadFile(output.Name())
			if err != nil {
				t.Fatal(err)
			}
			want := fmt.Sprintf("scanned %d sources (0 session snapshots)\nNo supported local usage records found.\n", len(extra)/2)
			if string(printed) != want {
				t.Fatalf("output = %q, want %q", printed, want)
			}
		})
	}
}

func TestConfiguredInsightsValuesPreferEnvironment(t *testing.T) {
	t.Setenv("TOKEMON_INSIGHTS_OPENAI_MODEL", "env-model")
	t.Setenv("TOKEMON_INSIGHTS_OPENAI_API_KEY", "env-secret")
	values := map[string]string{
		"TOKEMON_INSIGHTS_OPENAI_MODEL":   "file-model",
		"TOKEMON_INSIGHTS_OPENAI_API_KEY": "file-secret",
	}
	if got := configuredValue(values, "TOKEMON_INSIGHTS_OPENAI_MODEL"); got != "env-model" {
		t.Fatalf("configured model = %q, want env-model", got)
	}
	if got := configuredSecret(values, "TOKEMON_INSIGHTS_OPENAI_API_KEY"); got != "env-secret" {
		t.Fatalf("configured secret = %q, want env-secret", got)
	}
	t.Setenv("TOKEMON_INSIGHTS_OPENAI_MODEL", "")
	t.Setenv("TOKEMON_INSIGHTS_OPENAI_API_KEY", "")
	if got := configuredValue(values, "TOKEMON_INSIGHTS_OPENAI_MODEL"); got != "file-model" {
		t.Fatalf("file model = %q, want file-model", got)
	}
	if got := configuredSecret(values, "TOKEMON_INSIGHTS_OPENAI_API_KEY"); got != "file-secret" {
		t.Fatalf("file secret = %q, want file-secret", got)
	}
}

// Ported from the production-hardening line: a rejected upload must not
// advance agent state, so the next pass retries the same events.
func TestRunAgentDoesNotCommitRejectedEvents(t *testing.T) {
	home := t.TempDir()
	transcriptDir := filepath.Join(home, ".claude", "projects", "project")
	if err := os.MkdirAll(transcriptDir, 0o755); err != nil {
		t.Fatal(err)
	}
	transcript := `{"type":"assistant","timestamp":"2026-07-13T12:00:00Z","sessionId":"session-1","message":{"model":"claude-sonnet","usage":{"input_tokens":10,"output_tokens":20}}}` + "\n"
	if err := os.WriteFile(filepath.Join(transcriptDir, "session.jsonl"), []byte(transcript), 0o600); err != nil {
		t.Fatal(err)
	}

	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz":
			w.WriteHeader(http.StatusNoContent)
		case "/api/v1/agents/heartbeat":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		case "/api/v1/events/batch":
			calls++
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"rejected":1,"errors":["event 1: invalid"]}`))
		default:
			t.Fatalf("unexpected agent request path: %q", r.URL.Path)
		}
	}))
	defer server.Close()
	statePath := filepath.Join(t.TempDir(), "agent-state.db")
	args := []string{"agent", "--server", server.URL, "--home", home, "--machine-id", "machine", "--state", statePath, "--once", "--timeout", "5s"}
	for attempt := 0; attempt < 2; attempt++ {
		err := run(args)
		if err == nil || !strings.Contains(err.Error(), "hub rejected 1") {
			t.Fatalf("attempt %d error = %v, want rejected-event error", attempt+1, err)
		}
	}
	if calls != 2 {
		t.Fatalf("rejected event upload calls = %d, want retry on the next run", calls)
	}
}

// Adapted from the production-hardening line to main's serve security model:
// an empty ingest token fails closed unless --dev-loopback is paired with an
// explicit loopback address (api.ValidateServeConfig coverage lives in
// internal/api/security_test.go).
func TestRunServeFailsClosedWithoutIngestToken(t *testing.T) {
	t.Setenv("TOKEMON_INGEST_TOKEN", "")
	config := filepath.Join(t.TempDir(), "server.env")
	err := run([]string{"serve", "--addr", "127.0.0.1:0", "--config", config, "--database", filepath.Join(t.TempDir(), "tokemon.db")})
	if err == nil || !strings.Contains(err.Error(), "TOKEMON_INGEST_TOKEN is required") {
		t.Fatalf("serve without a token = %v, want a token requirement error", err)
	}
}

func TestRunServeDevLoopbackRequiresLoopbackAddress(t *testing.T) {
	t.Setenv("TOKEMON_INGEST_TOKEN", "")
	config := filepath.Join(t.TempDir(), "server.conf")
	err := run([]string{"serve", "--dev-loopback", "--addr", "0.0.0.0:0", "--config", config, "--database", filepath.Join(t.TempDir(), "tokemon.db")})
	if err == nil || !strings.Contains(err.Error(), "loopback") {
		t.Fatalf("dev-loopback on a non-loopback address = %v, want a loopback error", err)
	}
}

func TestRunAgentSkipsCollectionWhenHubIsUnavailable(t *testing.T) {
	healthCalls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			t.Fatalf("agent continued past failed health check: %s", r.URL.Path)
		}
		healthCalls++
		http.Error(w, "offline", http.StatusServiceUnavailable)
	}))
	defer server.Close()

	home := t.TempDir()
	statePath := filepath.Join(t.TempDir(), "agent-state.db")
	err := run([]string{"agent", "--server", server.URL, "--home", home, "--machine-id", "machine", "--state", statePath, "--once", "--timeout", "5s"})
	if err == nil || !strings.Contains(err.Error(), "hub health check") {
		t.Fatalf("agent error = %v, want hub health failure", err)
	}
	if healthCalls != 1 {
		t.Fatalf("health calls = %d, want 1", healthCalls)
	}
}

// The passwd subcommand (ported from the pre-merge auth design) must emit a
// hash that bcrypt accepts and that verifies against the source password.
func TestRunPasswdGeneratesVerifiableHash(t *testing.T) {
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := writer.WriteString("hunter2\n"); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	originalStdin := os.Stdin
	os.Stdin = reader
	originalStdout := os.Stdout
	readBack, readBackWriter, err := os.Pipe()
	if err != nil {
		os.Stdin = originalStdin
		t.Fatal(err)
	}
	os.Stdout = readBackWriter
	err = run([]string{"passwd", "--stdin"})
	os.Stdin = originalStdin
	if err := readBackWriter.Close(); err != nil {
		t.Fatal(err)
	}
	os.Stdout = originalStdout
	if err != nil {
		t.Fatal(err)
	}
	output, err := io.ReadAll(readBack)
	if err != nil {
		t.Fatal(err)
	}
	hash := strings.TrimSpace(string(output))
	if !strings.HasPrefix(hash, "$2a$") && !strings.HasPrefix(hash, "$2b$") {
		t.Fatalf("passwd output = %q, want a bcrypt hash", hash)
	}
	if _, err := bcrypt.Cost([]byte(hash)); err != nil {
		t.Fatalf("passwd produced an unusable hash: %v", err)
	}
	if bcrypt.CompareHashAndPassword([]byte(hash), []byte("hunter2")) != nil {
		t.Fatal("passwd hash does not verify against the entered password")
	}
	if bcrypt.CompareHashAndPassword([]byte(hash), []byte("other")) == nil {
		t.Fatal("passwd hash verifies against the wrong password")
	}
}

// runPasswdInput feeds one line to the passwd subcommand and captures stderr,
// returning whatever it warned about alongside the subcommand error.
func runPasswdInput(t *testing.T, password string) (string, error) {
	t.Helper()
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := writer.WriteString(password + "\n"); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	originalStdin := os.Stdin
	os.Stdin = reader
	originalStderr := os.Stderr
	warningReadBack, warningWriter, err := os.Pipe()
	if err != nil {
		os.Stdin = originalStdin
		t.Fatal(err)
	}
	os.Stderr = warningWriter
	err = run([]string{"passwd", "--stdin"})
	os.Stdin = originalStdin
	if closeErr := warningWriter.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	os.Stderr = originalStderr
	warningBytes, readErr := io.ReadAll(warningReadBack)
	if readErr != nil {
		t.Fatal(readErr)
	}
	return string(warningBytes), err
}

// A password beyond bcrypt's 72-byte input limit must produce the stderr
// warning and a clear refusal, never a hash that silently drops the tail.
func TestRunPasswdWarnsBeyondBcryptInputLimit(t *testing.T) {
	warning, err := runPasswdInput(t, strings.Repeat("x", maxBcryptPasswordBytes+1))
	if err == nil || !strings.Contains(err.Error(), "72") {
		t.Fatalf("over-limit passwd error = %v, want a 72-byte limit message", err)
	}
	if !strings.Contains(warning, "72") {
		t.Fatalf("passwd stderr = %q, want a bcrypt 72-byte warning", warning)
	}
}

func TestRunPasswdAcceptsPasswordAtBcryptInputLimit(t *testing.T) {
	warning, err := runPasswdInput(t, strings.Repeat("x", maxBcryptPasswordBytes))
	if err != nil {
		t.Fatalf("passwd at the %d-byte limit rejected: %v", maxBcryptPasswordBytes, err)
	}
	if warning != "" {
		t.Fatalf("limit-sized password produced a warning: %q", warning)
	}
}

func TestRunPasswdRejectsNonTerminalWithoutStdinFlag(t *testing.T) {
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := writer.WriteString("hunter2\n"); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	originalStdin := os.Stdin
	os.Stdin = reader
	err = run([]string{"passwd"})
	os.Stdin = originalStdin
	if err == nil || !strings.Contains(err.Error(), "--stdin") {
		t.Fatalf("pipe without --stdin = %v, want a --stdin hint", err)
	}
}

func TestApplyDashboardTokenFallback(t *testing.T) {
	newFlags := func(setDashboardToken bool, value string) *flag.FlagSet {
		flags := flag.NewFlagSet("serve", flag.ContinueOnError)
		flags.String("dashboard-token", "", "")
		if setDashboardToken {
			if err := flags.Set("dashboard-token", value); err != nil {
				t.Fatal(err)
			}
		}
		return flags
	}
	cases := []struct {
		name      string
		dashboard string
		ingest    string
		setDash   bool
		dashValue string
		want      string
	}{
		{"documented default applies", "", "secret", false, "", "secret"},
		{"explicit dashboard token wins", "own-token", "secret", true, "own-token", "own-token"},
		{"explicit empty stays closed", "", "secret", true, "", ""},
		{"no ingest token stays closed", "", "", false, "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := applyDashboardTokenFallback(tc.dashboard, tc.ingest, newFlags(tc.setDash, tc.dashValue))
			if got != tc.want {
				t.Fatalf("dashboard token = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestApplyServerSecurityConfigPasswordPairing(t *testing.T) {
	t.Setenv("TOKEMON_DASHBOARD_USERNAME", "")
	t.Setenv("TOKEMON_DASHBOARD_PASSWORD_HASH", "")
	t.Setenv("TOKEMON_DASHBOARD_TOKEN", "")
	t.Setenv("TOKEMON_DEV_LOOPBACK", "")
	t.Setenv("TOKEMON_TRUSTED_PROXY_CIDRS", "")

	flags := flag.NewFlagSet("serve", flag.ContinueOnError)
	dashboardToken := flags.String("dashboard-token", "", "")
	devLoopback := flags.Bool("dev-loopback", false, "")
	enableTokedex := flags.Bool("enable-tokedex", false, "")
	trustedProxyCIDRs := flags.String("trusted-proxy-cidrs", "", "")
	dashboardUsername := flags.String("dashboard-username", "", "")
	dashboardPasswordHash := flags.String("dashboard-password-hash", "", "")

	values := map[string]string{
		"TOKEMON_DASHBOARD_USERNAME":      "kim",
		"TOKEMON_DASHBOARD_PASSWORD_HASH": "$2a$10$examplehashfromconfigfile",
		"TOKEMON_ENABLE_TOKEDEX":          "true",
	}
	applyServerSecurityConfig(flags, values, dashboardToken, devLoopback, enableTokedex, trustedProxyCIDRs, dashboardUsername, dashboardPasswordHash)
	if *dashboardUsername != "kim" || *dashboardPasswordHash != "$2a$10$examplehashfromconfigfile" {
		t.Fatalf("config-file values lost: username=%q hash=%q", *dashboardUsername, *dashboardPasswordHash)
	}
	if !*enableTokedex {
		t.Fatal("config-file TOKEMON_ENABLE_TOKEDEX=true was ignored")
	}

	flags = flag.NewFlagSet("serve", flag.ContinueOnError)
	dashboardToken = flags.String("dashboard-token", "", "")
	devLoopback = flags.Bool("dev-loopback", false, "")
	enableTokedex = flags.Bool("enable-tokedex", false, "")
	trustedProxyCIDRs = flags.String("trusted-proxy-cidrs", "", "")
	dashboardUsername = flags.String("dashboard-username", "", "")
	dashboardPasswordHash = flags.String("dashboard-password-hash", "", "")
	if err := flags.Set("dashboard-username", "flag-user"); err != nil {
		t.Fatal(err)
	}
	if err := flags.Set("dashboard-password-hash", "$2a$flaghash"); err != nil {
		t.Fatal(err)
	}
	applyServerSecurityConfig(flags, values, dashboardToken, devLoopback, enableTokedex, trustedProxyCIDRs, dashboardUsername, dashboardPasswordHash)
	if *dashboardUsername != "flag-user" || *dashboardPasswordHash != "$2a$flaghash" {
		t.Fatalf("explicit flags were overwritten: username=%q hash=%q", *dashboardUsername, *dashboardPasswordHash)
	}
	if !*enableTokedex {
		t.Fatal("config-file TOKEMON_ENABLE_TOKEDEX=true was ignored when other flags were set")
	}

	// An explicit --enable-tokedex=false beats the config file's true.
	flags = flag.NewFlagSet("serve", flag.ContinueOnError)
	dashboardToken = flags.String("dashboard-token", "", "")
	devLoopback = flags.Bool("dev-loopback", false, "")
	enableTokedex = flags.Bool("enable-tokedex", false, "")
	trustedProxyCIDRs = flags.String("trusted-proxy-cidrs", "", "")
	dashboardUsername = flags.String("dashboard-username", "", "")
	dashboardPasswordHash = flags.String("dashboard-password-hash", "", "")
	if err := flags.Set("enable-tokedex", "false"); err != nil {
		t.Fatal(err)
	}
	applyServerSecurityConfig(flags, values, dashboardToken, devLoopback, enableTokedex, trustedProxyCIDRs, dashboardUsername, dashboardPasswordHash)
	if *enableTokedex {
		t.Fatal("explicit --enable-tokedex=false was overwritten by the config file")
	}
}

func TestAgentLogLevel(t *testing.T) {
	cases := map[string]slog.Level{
		"":        slog.LevelInfo,
		"bogus":   slog.LevelInfo,
		"debug":   slog.LevelDebug,
		" DEBUG ": slog.LevelDebug,
		"warn":    slog.LevelWarn,
		"error":   slog.LevelError,
		"INFO":    slog.LevelInfo,
	}
	for value, want := range cases {
		t.Setenv("TOKEMON_LOG_LEVEL", value)
		if got := agentLogLevel(); got != want {
			t.Fatalf("agentLogLevel(%q) = %v, want %v", value, got, want)
		}
	}
}

func TestNormalizeServerURL(t *testing.T) {
	cases := map[string]string{
		":8080":                       "http://127.0.0.1:8080",
		"0.0.0.0:18787":               "http://127.0.0.1:18787",
		"[::]:18787":                  "http://127.0.0.1:18787",
		"127.0.0.1:18787":             "http://127.0.0.1:18787",
		"http://0.0.0.0:18787/":       "http://127.0.0.1:18787",
		"https://[::]:8443/":          "https://127.0.0.1:8443",
		"https://hub.example.test///": "https://hub.example.test",
		"":                            "",
	}
	for input, want := range cases {
		if got := normalizeServerURL(input); got != want {
			t.Errorf("normalizeServerURL(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestResolveStatusConfigPrecedenceAndIsolation(t *testing.T) {
	dir := t.TempDir()
	agentEnv := filepath.Join(dir, "agent.env")
	serverEnv := filepath.Join(dir, "server.env")
	if err := os.WriteFile(agentEnv, []byte("TOKEMON_SERVER_URL=http://agent.local:9000\nTOKEMON_INGEST_TOKEN=agent-ingest\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(serverEnv, []byte("TOKEMON_SERVER_ADDR=0.0.0.0:18787\nTOKEMON_DASHBOARD_TOKEN=server-dash\nTOKEMON_INGEST_TOKEN=server-ingest\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	clearEnv := func() {
		for _, k := range []string{"TOKEMON_AGENT_CONFIG", "TOKEMON_SERVER_CONFIG", "TOKEMON_SERVER_URL", "TOKEMON_SERVER_ADDR", "TOKEMON_DASHBOARD_TOKEN", "TOKEMON_INGEST_TOKEN"} {
			t.Setenv(k, "")
		}
	}
	clearEnv()

	// 1. Explicit --server-config isolates from default agent.env and falls back TOKEMON_DASHBOARD_TOKEN -> TOKEMON_INGEST_TOKEN.
	t.Setenv("HOME", dir) // no ~/.config/tokemon files here, but check explicit isolation with fake agent.env at default path
	defaultAgent := filepath.Join(dir, ".config", "tokemon", "agent.env")
	if err := os.MkdirAll(filepath.Dir(defaultAgent), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(defaultAgent, []byte("TOKEMON_SERVER_URL=http://should-not-win:9999\nTOKEMON_DASHBOARD_TOKEN=should-not-win\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	flags := flag.NewFlagSet("status", flag.ContinueOnError)
	cfg := flags.String("config", "", "")
	srvCfg := flags.String("server-config", "", "")
	srv := flags.String("server", "", "")
	tok := flags.String("token", "", "")
	if err := flags.Parse([]string{"--server-config", serverEnv}); err != nil {
		t.Fatal(err)
	}
	gotURL, gotTok, err := resolveStatusConfig(flags, *cfg, *srvCfg, *srv, *tok)
	if err != nil {
		t.Fatal(err)
	}
	if gotURL != "http://127.0.0.1:18787" || gotTok != "server-dash" {
		t.Fatalf("server-config isolated = (%q, %q), want (http://127.0.0.1:18787, server-dash)", gotURL, gotTok)
	}

	// 2. Explicit --config isolates from server.env and uses ingest fallback.
	clearEnv()
	flags = flag.NewFlagSet("status", flag.ContinueOnError)
	cfg = flags.String("config", "", "")
	srvCfg = flags.String("server-config", "", "")
	srv = flags.String("server", "", "")
	tok = flags.String("token", "", "")
	if err := flags.Parse([]string{"--config", agentEnv}); err != nil {
		t.Fatal(err)
	}
	gotURL, gotTok, err = resolveStatusConfig(flags, *cfg, *srvCfg, *srv, *tok)
	if err != nil {
		t.Fatal(err)
	}
	if gotURL != "http://agent.local:9000" || gotTok != "agent-ingest" {
		t.Fatalf("agent-config isolated = (%q, %q), want (http://agent.local:9000, agent-ingest)", gotURL, gotTok)
	}

	// 3. CLI --server and --token override env and files.
	t.Setenv("TOKEMON_SERVER_URL", "http://env.local:8080")
	t.Setenv("TOKEMON_DASHBOARD_TOKEN", "env-dash")
	flags = flag.NewFlagSet("status", flag.ContinueOnError)
	cfg = flags.String("config", "", "")
	srvCfg = flags.String("server-config", "", "")
	srv = flags.String("server", "", "")
	tok = flags.String("token", "", "")
	if err := flags.Parse([]string{"--config", agentEnv, "--server", "0.0.0.0:9191", "--token", "cli-token"}); err != nil {
		t.Fatal(err)
	}
	gotURL, gotTok, err = resolveStatusConfig(flags, *cfg, *srvCfg, *srv, *tok)
	if err != nil {
		t.Fatal(err)
	}
	if gotURL != "http://127.0.0.1:9191" || gotTok != "cli-token" {
		t.Fatalf("CLI override = (%q, %q)", gotURL, gotTok)
	}
}

func TestRunStatusOutputsDefaultShortAndJSON(t *testing.T) {
	now := time.Now().UTC().Add(-4 * time.Minute)
	next := int64(2_000_000)
	rem := int64(500_000)
	const secretToken = "tok-secret-never-print"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/analytics/overview" {
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer "+secretToken {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"lifetime_tokens": 1_500_000,
			"timezone":        "America/Toronto",
			"today":           map[string]any{"tokens": 45_000, "events": 12},
			"week":            map[string]any{"tokens": 300_000, "events": 80},
			"evolution": map[string]any{
				"stage": 4, "form": "sapling", "form_name": "Sapling",
				"lower_threshold": 1_000_000, "next_threshold": next, "tokens_remaining": rem, "progress": 0.5,
			},
			"newest_event": now.Format(time.RFC3339Nano),
			"machines": []map[string]any{
				{
					"id": "m1", "name": "macbook", "status": "Connected", "last_seen_at": now.Format(time.RFC3339Nano),
					"today_tokens": 45_000, "week_tokens": 300_000, "lifetime_tokens": 1_500_000,
					"source_count": 3, "source_error_count": 0, "sync_context": "/private/home/secret",
					"sources": []map[string]any{{"adapter": "codex", "identity_hash": "sha256:secret"}},
				},
			},
			"by_project": []map[string]any{{"project": "secret-project-name", "tokens": 1_500_000}},
		})
	}))
	defer server.Close()

	// Default multi-line output.
	var defOut bytes.Buffer
	if err := runStatusWithOutput([]string{"--server", server.URL, "--token", secretToken}, &defOut); err != nil {
		t.Fatal(err)
	}
	defStr := defOut.String()
	for _, want := range []string{"Stage 04 Sapling", "1,500,000", "45,000", "Fresh", "1 connected", "macbook"} {
		if !strings.Contains(defStr, want) {
			t.Fatalf("default status missing %q:\n%s", want, defStr)
		}
	}
	for _, forbidden := range []string{secretToken, "secret-project-name", "/private/home/secret", "sha256:secret"} {
		if strings.Contains(defStr, forbidden) {
			t.Fatalf("default status leaked %q:\n%s", forbidden, defStr)
		}
	}

	// --short single-line output.
	var shortOut bytes.Buffer
	if err := runStatusWithOutput([]string{"--server", server.URL, "--token", secretToken, "--short"}, &shortOut); err != nil {
		t.Fatal(err)
	}
	shortStr := shortOut.String()
	if strings.Count(shortStr, "\n") != 1 || !strings.Contains(shortStr, "Stage 04 Sapling") || !strings.Contains(shortStr, "1/1 online") {
		t.Fatalf("unexpected --short output: %q", shortStr)
	}

	// --json privacy-safe output.
	var jsonOut bytes.Buffer
	if err := runStatusWithOutput([]string{"--server", server.URL, "--token", secretToken, "--json"}, &jsonOut); err != nil {
		t.Fatal(err)
	}
	jsonStr := jsonOut.String()
	for _, forbidden := range []string{secretToken, "secret-project-name", "by_project", "/private/home/secret", "sha256:secret", `"sources"`} {
		if strings.Contains(jsonStr, forbidden) {
			t.Fatalf("--json status leaked %q:\n%s", forbidden, jsonStr)
		}
	}
	var decoded statusReport
	if err := json.Unmarshal(jsonOut.Bytes(), &decoded); err != nil {
		t.Fatalf("invalid --json output: %v\n%s", err, jsonStr)
	}
	if decoded.Stage != 4 || decoded.LifetimeTokens != 1_500_000 || decoded.Machines.Connected != 1 {
		t.Fatalf("unexpected decoded statusReport: %+v", decoded)
	}
}

func TestRunStatusErrorExitPaths(t *testing.T) {
	for _, tc := range []struct {
		code int
		want string
	}{
		{http.StatusUnauthorized, "401"},
		{http.StatusForbidden, "403"},
		{http.StatusInternalServerError, "500"},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "err", tc.code)
		}))
		var out bytes.Buffer
		err := runStatusWithOutput([]string{"--server", server.URL, "--token", "secret-token"}, &out)
		server.Close()
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("status %d err = %v, want %q", tc.code, err, tc.want)
		}
		if strings.Contains(err.Error(), "secret-token") {
			t.Fatalf("error leaked token: %v", err)
		}
	}

	// Unreachable server.
	dead := httptest.NewServer(http.NewServeMux())
	dead.Close()
	if err := runStatusWithOutput([]string{"--server", dead.URL, "--timeout", "1s"}, io.Discard); err == nil {
		t.Fatal("unreachable server unexpectedly succeeded")
	}

	// Invalid flags.
	if err := runStatusWithOutput([]string{"--short", "--json"}, io.Discard); err == nil {
		t.Fatal("--short --json unexpectedly succeeded")
	}
	if err := runStatusWithOutput([]string{"--timeout", "0s"}, io.Discard); err == nil {
		t.Fatal("--timeout 0s unexpectedly succeeded")
	}
	if err := runStatusWithOutput([]string{"extra-arg"}, io.Discard); err == nil {
		t.Fatal("extra positional arg unexpectedly succeeded")
	}
}

func TestAutomatedBackupsStartupAndSchedule(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "tokemon.db")
	store, err := database.Open(dbPath, catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Ingest(context.Background(), []usage.Event{{
		SchemaVersion: usage.SchemaVersion,
		EventID:       "auto-backup-1",
		Timestamp:     time.Now().UTC(),
		MachineID:     "m1",
		Provider:      "openai",
		Model:         "gpt-5",
		Tool:          "codex",
		TotalTokens:   usage.Int64(123),
		TokenAccuracy: usage.AccuracyReported,
		Source:        usage.Source{Adapter: "codex", AdapterVersion: "1"},
	}}); err != nil {
		store.Close()
		t.Fatal(err)
	}

	// 1. Interval 0 disables backups.
	disabledDir := filepath.Join(dir, "disabled")
	var wg sync.WaitGroup
	ctx0, cancel0 := context.WithCancel(context.Background())
	startAutomatedBackups(ctx0, &wg, slog.New(slog.NewTextHandler(io.Discard, nil)), dbPath, disabledDir, 10, 0)
	cancel0()
	wg.Wait()
	if _, err := os.Stat(disabledDir); !os.IsNotExist(err) {
		t.Fatalf("disabled automated backups created directory: %v", err)
	}

	// 2. Startup skips when latest backup is fresh (age < interval), creates when stale/missing, preserves migration snapshots, and prunes to retention.
	backupDir := filepath.Join(dir, "backups")
	if err := os.MkdirAll(backupDir, 0o755); err != nil {
		store.Close()
		t.Fatal(err)
	}
	migration := filepath.Join(backupDir, "tokemon-v3-before-v4-20260810T000000.000000000Z.db")
	if err := os.WriteFile(migration, []byte("migration"), 0o600); err != nil {
		store.Close()
		t.Fatal(err)
	}
	// Create an old backup (older than 24h) so startup triggers immediately.
	if _, err := database.CreateBackup(context.Background(), database.BackupOptions{
		DatabasePath:   dbPath,
		DestinationDir: backupDir,
		Retention:      10,
		Now:            time.Now().UTC().Add(-48 * time.Hour),
	}); err != nil {
		store.Close()
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	startAutomatedBackups(ctx, &wg, slog.New(slog.NewTextHandler(io.Discard, nil)), dbPath, backupDir, 2, 24*time.Hour)
	deadline := time.Now().Add(5 * time.Second)
	for {
		info, infoErr := database.LatestBackupInfo(dbPath, backupDir)
		if infoErr == nil && info.Exists && info.Count == 2 && info.Age < time.Minute {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			wg.Wait()
			store.Close()
			t.Fatalf("startup automated backup did not run in time: info=%+v err=%v", info, infoErr)
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	wg.Wait()

	// Fresh backup skips on next startup.
	ctxFresh, cancelFresh := context.WithCancel(context.Background())
	startAutomatedBackups(ctxFresh, &wg, slog.New(slog.NewTextHandler(io.Discard, nil)), dbPath, backupDir, 2, 24*time.Hour)
	time.Sleep(50 * time.Millisecond)
	cancelFresh()
	wg.Wait()
	freshInfo, err := database.LatestBackupInfo(dbPath, backupDir)
	if err != nil || freshInfo.Count != 2 {
		store.Close()
		t.Fatalf("fresh startup should not have created a 3rd backup: %+v, err=%v", freshInfo, err)
	}
	if _, err := os.Stat(migration); err != nil {
		store.Close()
		t.Fatalf("migration snapshot was touched: %v", err)
	}

	// 3. Periodic tick runs and prunes to retention.
	tickDir := filepath.Join(dir, "tick-backups")
	ctxTick, cancelTick := context.WithCancel(context.Background())
	startAutomatedBackups(ctxTick, &wg, slog.New(slog.NewTextHandler(io.Discard, nil)), dbPath, tickDir, 2, 40*time.Millisecond)
	var firstTickPath string
	tickDeadline := time.Now().Add(5 * time.Second)
	for {
		info, infoErr := database.LatestBackupInfo(dbPath, tickDir)
		if infoErr == nil && info.Exists {
			if firstTickPath == "" {
				firstTickPath = info.Path
			} else if info.Path != firstTickPath && info.Count <= 2 {
				break
			}
		}
		if time.Now().After(tickDeadline) {
			cancelTick()
			wg.Wait()
			store.Close()
			t.Fatalf("periodic automated backup did not tick in time: info=%+v err=%v", info, infoErr)
		}
		time.Sleep(25 * time.Millisecond)
	}
	cancelTick()
	wg.Wait()

	// 4. Failure path (backupDir is a regular file) does not panic and exits cleanly.
	fileTarget := filepath.Join(dir, "not-a-dir")
	if err := os.WriteFile(fileTarget, []byte("x"), 0o600); err != nil {
		store.Close()
		t.Fatal(err)
	}
	ctxErr, cancelErr := context.WithCancel(context.Background())
	startAutomatedBackups(ctxErr, &wg, slog.New(slog.NewTextHandler(io.Discard, nil)), dbPath, fileTarget, 2, 24*time.Hour)
	time.Sleep(50 * time.Millisecond)
	cancelErr()
	wg.Wait()

	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestRunClaudeStatusline(t *testing.T) {
	dir := t.TempDir()
	spoolPath := filepath.Join(dir, "claude-ratelimits.jsonl")

	validPayload := `{
		"cwd": "/Users/secret/project",
		"session_id": "sess-secret",
		"model": {"id": "claude-opus-4-6"},
		"rate_limits": {
			"five_hour": {"used_percentage": 24.4, "resets_at": 1796766000},
			"seven_day": {"used_percentage": 41.2, "resets_at": 1797200000}
		}
	}`

	// 1. Valid JSON writes spool + prints compact summary.
	var out bytes.Buffer
	if err := runClaudeStatuslineWithIO([]string{"--output", spoolPath}, strings.NewReader(validPayload), &out); err != nil {
		t.Fatalf("runClaudeStatuslineWithIO valid: %v", err)
	}
	if got := strings.TrimSpace(out.String()); got != "5h 24% · 7d 41%" {
		t.Fatalf("stdout = %q, want %q", got, "5h 24% · 7d 41%")
	}
	raw, err := os.ReadFile(spoolPath)
	if err != nil {
		t.Fatalf("read spool: %v", err)
	}
	if !strings.Contains(string(raw), `"five_hour_pct":24.4`) || strings.Contains(string(raw), "sess-secret") || strings.Contains(string(raw), "/Users/secret") {
		t.Fatalf("unexpected spool contents: %s", raw)
	}

	// 2. --quiet suppresses stdout while still supporting TOKEMON_CLAUDE_RATELIMITS_PATH env default.
	envSpool := filepath.Join(dir, "env-ratelimits.jsonl")
	t.Setenv("TOKEMON_CLAUDE_RATELIMITS_PATH", envSpool)
	var quietOut bytes.Buffer
	if err := runClaudeStatuslineWithIO([]string{"--quiet"}, strings.NewReader(validPayload), &quietOut); err != nil {
		t.Fatalf("runClaudeStatuslineWithIO --quiet: %v", err)
	}
	if quietOut.Len() != 0 {
		t.Fatalf("--quiet wrote stdout: %q", quietOut.String())
	}
	if _, err := os.Stat(envSpool); err != nil {
		t.Fatalf("expected env spool written: %v", err)
	}

	// 3. Empty, malformed, missing rate_limits, and oversized stdin exit 0 cleanly without writing anything.
	noopSpool := filepath.Join(dir, "noop-ratelimits.jsonl")
	for name, body := range map[string]string{
		"empty":         "",
		"malformed":     "{not-json",
		"no-ratelimits": `{"model":{"id":"claude-opus-4-6"}}`,
		"oversized":     strings.Repeat(" ", 512*1024+16),
	} {
		var noopOut bytes.Buffer
		if err := runClaudeStatuslineWithIO([]string{"--output", noopSpool}, strings.NewReader(body), &noopOut); err != nil {
			t.Fatalf("%s returned error: %v", name, err)
		}
		if noopOut.Len() != 0 {
			t.Fatalf("%s unexpectedly wrote stdout: %q", name, noopOut.String())
		}
		if _, err := os.Stat(noopSpool); !os.IsNotExist(err) {
			t.Fatalf("%s unexpectedly wrote spool file", name)
		}
	}

	// 4. Invalid spool path (best-effort) does not crash / fail claude-statusline.
	badTarget := filepath.Join(dir, "file-as-parent")
	if err := os.WriteFile(badTarget, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	var bestEffortOut bytes.Buffer
	if err := runClaudeStatuslineWithIO([]string{"--output", filepath.Join(badTarget, "child.jsonl")}, strings.NewReader(validPayload), &bestEffortOut); err != nil {
		t.Fatalf("transient FS error should exit cleanly: %v", err)
	}
	if got := strings.TrimSpace(bestEffortOut.String()); got != "5h 24% · 7d 41%" {
		t.Fatalf("stdout on FS error = %q, want %q", got, "5h 24% · 7d 41%")
	}
}

func TestApplyServerOIDCConfigPrecedence(t *testing.T) {
	envs := []string{
		"TOKEMON_OIDC_ISSUER_URL",
		"TOKEMON_OIDC_CLIENT_ID",
		"TOKEMON_OIDC_CLIENT_SECRET",
		"TOKEMON_OIDC_REDIRECT_URL",
		"TOKEMON_OIDC_PROVIDER_NAME",
		"TOKEMON_OIDC_SCOPES",
		"TOKEMON_OIDC_ALLOWED_EMAILS",
		"TOKEMON_OIDC_ALLOWED_GROUPS",
	}
	for _, key := range envs {
		t.Setenv(key, "")
	}

	values := map[string]string{
		"TOKEMON_OIDC_ISSUER_URL":     "https://id.file.example",
		"TOKEMON_OIDC_CLIENT_ID":      "file-client",
		"TOKEMON_OIDC_CLIENT_SECRET":  "file-secret",
		"TOKEMON_OIDC_REDIRECT_URL":   "https://tokemon.file.example/auth/oidc/callback",
		"TOKEMON_OIDC_PROVIDER_NAME":  "Pocket ID",
		"TOKEMON_OIDC_SCOPES":         "openid profile email",
		"TOKEMON_OIDC_ALLOWED_EMAILS": "a@example.com",
		"TOKEMON_OIDC_ALLOWED_GROUPS": "ops",
	}

	newFlagSet := func() (*flag.FlagSet, [8]*string) {
		fs := flag.NewFlagSet("serve", flag.ContinueOnError)
		ptrs := [8]*string{
			fs.String("oidc-issuer-url", os.Getenv("TOKEMON_OIDC_ISSUER_URL"), ""),
			fs.String("oidc-client-id", os.Getenv("TOKEMON_OIDC_CLIENT_ID"), ""),
			fs.String("oidc-client-secret", os.Getenv("TOKEMON_OIDC_CLIENT_SECRET"), ""),
			fs.String("oidc-redirect-url", os.Getenv("TOKEMON_OIDC_REDIRECT_URL"), ""),
			fs.String("oidc-provider-name", os.Getenv("TOKEMON_OIDC_PROVIDER_NAME"), ""),
			fs.String("oidc-scopes", os.Getenv("TOKEMON_OIDC_SCOPES"), ""),
			fs.String("oidc-allowed-emails", os.Getenv("TOKEMON_OIDC_ALLOWED_EMAILS"), ""),
			fs.String("oidc-allowed-groups", os.Getenv("TOKEMON_OIDC_ALLOWED_GROUPS"), ""),
		}
		return fs, ptrs
	}

	// 1. Config file supplies unset env/flags.
	fs, p := newFlagSet()
	applyServerOIDCConfig(fs, values, p[0], p[1], p[2], p[3], p[4], p[5], p[6], p[7])
	if *p[0] != "https://id.file.example" || *p[1] != "file-client" || *p[4] != "Pocket ID" {
		t.Fatalf("config-file values lost: issuer=%q client=%q provider=%q", *p[0], *p[1], *p[4])
	}

	// 2. Environment overrides config file.
	t.Setenv("TOKEMON_OIDC_ISSUER_URL", "https://id.env.example")
	t.Setenv("TOKEMON_OIDC_PROVIDER_NAME", "Env SSO")
	fs, p = newFlagSet()
	applyServerOIDCConfig(fs, values, p[0], p[1], p[2], p[3], p[4], p[5], p[6], p[7])
	if *p[0] != "https://id.env.example" || *p[4] != "Env SSO" {
		t.Fatalf("env did not override config file: issuer=%q provider=%q", *p[0], *p[4])
	}
	if *p[1] != "file-client" {
		t.Fatalf("unset env clobbered config-file client id: %q", *p[1])
	}

	// 3. Explicit CLI flag overrides both env and config file.
	fs, p = newFlagSet()
	if err := fs.Set("oidc-issuer-url", "https://id.flag.example"); err != nil {
		t.Fatal(err)
	}
	if err := fs.Set("oidc-client-id", "flag-client"); err != nil {
		t.Fatal(err)
	}
	applyServerOIDCConfig(fs, values, p[0], p[1], p[2], p[3], p[4], p[5], p[6], p[7])
	if *p[0] != "https://id.flag.example" || *p[1] != "flag-client" {
		t.Fatalf("flag did not override env/config: issuer=%q client=%q", *p[0], *p[1])
	}
}
