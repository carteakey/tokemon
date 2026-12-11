package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tokemon/tokemon/internal/catalog"
	"github.com/tokemon/tokemon/internal/database"
	"github.com/tokemon/tokemon/internal/transcripts"
)

func transcriptTestBatch() transcripts.Batch {
	return transcripts.Batch{
		Sessions: []transcripts.Session{{
			SessionID: "ses-api-1", MachineID: "machine", Provider: "provider",
			Model: "model", Tool: "codex", Project: "tokemon",
		}},
		Messages: []transcripts.Message{
			{MessageID: "m1", SessionID: "ses-api-1", Role: "user", Content: "find the quokka login bug", Seq: 1},
			{MessageID: "m2", SessionID: "ses-api-1", Role: "assistant", Content: "fixed; note GITHUB_TOKEN=ghp_secretValue123456 was in the env", Seq: 2},
		},
	}
}

func newTranscriptTestServer(t *testing.T, config Config) (*Server, string, string) {
	t.Helper()
	dir := t.TempDir()
	telemetryPath := filepath.Join(dir, "tokemon.db")
	transcriptsPath := filepath.Join(dir, "tokemon-transcripts.db")
	store, err := database.Open(telemetryPath, catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	config.DatabasePath = telemetryPath
	config.TranscriptsDatabase = transcriptsPath
	config.IngestToken = "secret"
	config.DashboardToken = testDashboardToken
	server, err := NewWithConfig(store, config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Close() })
	return server, telemetryPath, transcriptsPath
}

func TestTranscriptsDisabledFailClosedAndNeverCreateDatabase(t *testing.T) {
	server, _, transcriptsPath := newTranscriptTestServer(t, Config{})

	payload, err := json.Marshal(transcriptTestBatch())
	if err != nil {
		t.Fatal(err)
	}
	post := httptest.NewRequest(http.MethodPost, "/api/v1/transcripts/batch", bytes.NewReader(payload))
	post.Header.Set("Content-Type", "application/json")
	post.Header.Set("Authorization", "Bearer secret")
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, post)
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("disabled POST status = %d, want 404: %s", recorder.Code, recorder.Body.String())
	}

	search := httptest.NewRequest(http.MethodGet, "/api/v1/transcripts/search?q=quokka", nil)
	searchRecorder := httptest.NewRecorder()
	testHandler(server).ServeHTTP(searchRecorder, search)
	if searchRecorder.Code != http.StatusNotFound {
		t.Fatalf("disabled search status = %d, want 404: %s", searchRecorder.Code, searchRecorder.Body.String())
	}

	sessionReq := httptest.NewRequest(http.MethodGet, "/api/v1/transcripts/sessions/ses-api-1", nil)
	sessionRecorder := httptest.NewRecorder()
	testHandler(server).ServeHTTP(sessionRecorder, sessionReq)
	if sessionRecorder.Code != http.StatusNotFound {
		t.Fatalf("disabled session status = %d, want 404: %s", sessionRecorder.Code, sessionRecorder.Body.String())
	}

	if _, err := os.Stat(transcriptsPath); !os.IsNotExist(err) {
		t.Fatalf("transcript database must not be created while disabled (stat err = %v)", err)
	}
}

func TestTranscriptsEnabledWithInvalidDatabaseFailsStartup(t *testing.T) {
	dir := t.TempDir()
	telemetryPath := filepath.Join(dir, "tokemon.db")
	store, err := database.Open(telemetryPath, catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	_, err = NewWithConfig(store, Config{
		IngestToken: "secret", DatabasePath: telemetryPath,
		EnableTranscripts: true, TranscriptsDatabase: "",
	})
	if err == nil {
		t.Fatal("enabled with empty transcripts database must fail startup")
	}
	_, err = NewWithConfig(store, Config{
		IngestToken: "secret", DatabasePath: telemetryPath,
		EnableTranscripts: true, TranscriptsDatabase: telemetryPath,
	})
	if err == nil {
		t.Fatal("enabled with the telemetry database path must fail startup")
	}
	if _, statErr := os.Stat(telemetryPath + "-transcripts"); !os.IsNotExist(statErr) {
		// Sanity only: no sidecar vault should have been invented.
		t.Fatalf("unexpected vault file: %v", statErr)
	}
}

func TestTranscriptsEnabledIngestSearchAndSession(t *testing.T) {
	server, telemetryPath, transcriptsPath := newTranscriptTestServer(t, Config{EnableTranscripts: true})

	payload, err := json.Marshal(transcriptTestBatch())
	if err != nil {
		t.Fatal(err)
	}
	// Unauthenticated ingest is rejected even when enabled.
	unauth := httptest.NewRequest(http.MethodPost, "/api/v1/transcripts/batch", bytes.NewReader(payload))
	unauthRecorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(unauthRecorder, unauth)
	if unauthRecorder.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated POST status = %d, want 401", unauthRecorder.Code)
	}

	post := httptest.NewRequest(http.MethodPost, "/api/v1/transcripts/batch", bytes.NewReader(payload))
	post.Header.Set("Content-Type", "application/json")
	post.Header.Set("Authorization", "Bearer secret")
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, post)
	if recorder.Code != http.StatusOK {
		t.Fatalf("POST status = %d, want 200: %s", recorder.Code, recorder.Body.String())
	}
	var result transcripts.IngestResult
	if err := json.Unmarshal(recorder.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if result.AcceptedSessions != 1 || result.AcceptedMessages != 2 || result.Redactions != 1 {
		t.Fatalf("result = %+v, want 1 session / 2 messages / 1 redaction", result)
	}
	if _, err := os.Stat(transcriptsPath); err != nil {
		t.Fatalf("vault file not created when enabled: %v", err)
	}

	searchReq := httptest.NewRequest(http.MethodGet, "/api/v1/transcripts/search?q=quokka", nil)
	searchRecorder := httptest.NewRecorder()
	testHandler(server).ServeHTTP(searchRecorder, searchReq)
	if searchRecorder.Code != http.StatusOK {
		t.Fatalf("search status = %d, want 200: %s", searchRecorder.Code, searchRecorder.Body.String())
	}
	var search transcriptSearchResponse
	if err := json.Unmarshal(searchRecorder.Body.Bytes(), &search); err != nil {
		t.Fatal(err)
	}
	if len(search.Hits) != 1 || search.Hits[0].MessageID != "m1" {
		t.Fatalf("search hits = %+v, want the quokka message", search.Hits)
	}

	sessionReq := httptest.NewRequest(http.MethodGet, "/api/v1/transcripts/sessions/ses-api-1", nil)
	sessionRecorder := httptest.NewRecorder()
	testHandler(server).ServeHTTP(sessionRecorder, sessionReq)
	if sessionRecorder.Code != http.StatusOK {
		t.Fatalf("session status = %d, want 200: %s", sessionRecorder.Code, sessionRecorder.Body.String())
	}
	body := sessionRecorder.Body.String()
	if strings.Contains(body, "ghp_secretValue123456") {
		t.Fatalf("secret leaked in session response: %s", body)
	}
	var detail transcripts.SessionDetail
	if err := json.Unmarshal(sessionRecorder.Body.Bytes(), &detail); err != nil {
		t.Fatal(err)
	}
	if len(detail.Messages) != 2 || detail.Messages[0].Content != "find the quokka login bug" {
		t.Fatalf("detail = %+v", detail)
	}

	// Physical isolation: nothing transcript-shaped lands in tokemon.db.
	raw, err := os.ReadFile(telemetryPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "quokka") || strings.Contains(string(raw), "ghp_secretValue123456") {
		t.Fatal("telemetry database contains transcript content")
	}
}
