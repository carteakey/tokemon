package agent

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/tokemon/tokemon/internal/transcripts"
)

func agentTestBatch() transcripts.Batch {
	return transcripts.Batch{
		Sessions: []transcripts.Session{
			{SessionID: "ses-keep", Project: "tokemon", Tool: "codex"},
			{SessionID: "ses-drop", Project: "personal-diary", Tool: "codex"},
		},
		Messages: []transcripts.Message{
			{MessageID: "m1", SessionID: "ses-keep", Role: "user", Content: "hello quokka", Seq: 1},
			{MessageID: "m2", SessionID: "ses-keep", Role: "assistant", Content: "key sk-abcdefgh12345678 in env", Seq: 2},
			{MessageID: "m3", SessionID: "ses-drop", Role: "user", Content: "private diary text", Seq: 1},
		},
	}
}

func TestUploadTranscriptsDisabledMakesNoRequest(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		http.Error(w, "must not be called", http.StatusInternalServerError)
	}))
	defer server.Close()

	result, err := (Client{ServerURL: server.URL}).UploadTranscripts(
		context.Background(), agentTestBatch(), TranscriptConfig{Enabled: false})
	if err != nil {
		t.Fatal(err)
	}
	if result != (transcripts.IngestResult{}) {
		t.Fatalf("disabled upload result = %+v, want zero", result)
	}
	if requests != 0 {
		t.Fatalf("disabled capture made %d HTTP requests, want 0", requests)
	}
}

func TestUploadTranscriptsRedactsAndFiltersBeforeUpload(t *testing.T) {
	var captured transcripts.Batch
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/transcripts/batch" {
			t.Errorf("path = %q, want /api/v1/transcripts/batch", r.URL.Path)
		}
		body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if strings.Contains(string(body), "sk-abcdefgh12345678") {
			t.Errorf("secret reached the wire unredacted: %s", body)
		}
		if strings.Contains(string(body), "private diary text") || strings.Contains(string(body), "ses-drop") {
			t.Errorf("denied session reached the wire: %s", body)
		}
		if err := json.Unmarshal(body, &captured); err != nil {
			t.Errorf("decode upload: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(transcripts.IngestResult{AcceptedSessions: 1, AcceptedMessages: 2})
	}))
	defer server.Close()

	config := TranscriptConfig{
		Enabled: true,
		Filter:  transcripts.Filter{DenyProjects: []string{"personal-diary"}},
	}
	result, err := (Client{ServerURL: server.URL}).UploadTranscripts(context.Background(), agentTestBatch(), config)
	if err != nil {
		t.Fatal(err)
	}
	if result.AcceptedSessions != 1 || result.AcceptedMessages != 2 {
		t.Fatalf("result = %+v, want the fake hub counts", result)
	}
	if len(captured.Sessions) != 1 || captured.Sessions[0].SessionID != "ses-keep" {
		t.Fatalf("uploaded sessions = %+v, want only ses-keep", captured.Sessions)
	}
	if len(captured.Messages) != 2 {
		t.Fatalf("uploaded messages = %+v, want 2 kept messages", captured.Messages)
	}
	if strings.Contains(captured.Messages[1].Content, "sk-abcdefgh12345678") ||
		!strings.Contains(captured.Messages[1].Content, transcripts.Redacted) {
		t.Fatalf("uploaded message not redacted locally: %q", captured.Messages[1].Content)
	}
}

func TestUploadTranscriptsAllFilteredMakesNoRequest(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
	}))
	defer server.Close()

	config := TranscriptConfig{
		Enabled: true,
		Filter:  transcripts.Filter{DenyProjects: []string{"tokemon", "personal-diary"}},
	}
	if _, err := (Client{ServerURL: server.URL}).UploadTranscripts(context.Background(), agentTestBatch(), config); err != nil {
		t.Fatal(err)
	}
	if requests != 0 {
		t.Fatalf("fully filtered upload made %d requests, want 0", requests)
	}
}

func TestTranscriptConfigFromLookupDefaultsOff(t *testing.T) {
	empty := func(string) string { return "" }
	if cfg := TranscriptConfigFromLookup(empty); cfg.Enabled {
		t.Fatal("capture must default to disabled")
	}
	values := map[string]string{
		"TOKEMON_CAPTURE_TRANSCRIPTS":       "true",
		"TOKEMON_TRANSCRIPT_ALLOW_PROJECTS": "tokemon, cartebase ",
		"TOKEMON_TRANSCRIPT_DENY_PATHS":     "/Users/k/repos/personal",
	}
	cfg := TranscriptConfigFromLookup(func(name string) string { return values[name] })
	if !cfg.Enabled {
		t.Fatal("TOKEMON_CAPTURE_TRANSCRIPTS=true must enable capture")
	}
	if len(cfg.Filter.AllowProjects) != 2 || cfg.Filter.AllowProjects[1] != "cartebase" {
		t.Fatalf("allow projects = %v, want trimmed pair", cfg.Filter.AllowProjects)
	}
	if len(cfg.Filter.DenyPaths) != 1 || cfg.Filter.DenyPaths[0] != "/Users/k/repos/personal" {
		t.Fatalf("deny paths = %v", cfg.Filter.DenyPaths)
	}
	for _, off := range []string{"false", "0", "no", "off", "garbage"} {
		lookup := func(string) string { return off }
		// Only TOKEMON_CAPTURE_TRANSCRIPTS carries this value in the loop;
		// other keys return it too but parse as inert lists.
		if TranscriptConfigFromLookup(lookup).Enabled {
			t.Fatalf("value %q must not enable capture", off)
		}
	}
}
