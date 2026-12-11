package codex

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/tokemon/tokemon/internal/adapters"
	"github.com/tokemon/tokemon/internal/agent"
	"github.com/tokemon/tokemon/internal/catalog"
	"github.com/tokemon/tokemon/internal/database"
	"github.com/tokemon/tokemon/internal/usage"
	_ "modernc.org/sqlite"
)

func TestParseThreadSnapshotsWithoutConversationContent(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(home, ".codex")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "state_5.sqlite")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`CREATE TABLE threads (
id TEXT PRIMARY KEY,
created_at_ms INTEGER NOT NULL,
updated_at_ms INTEGER NOT NULL,
model_provider TEXT NOT NULL,
model TEXT,
cwd TEXT NOT NULL,
tokens_used INTEGER NOT NULL DEFAULT 0
)`)
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	_, err = db.Exec(`INSERT INTO threads (id, created_at_ms, updated_at_ms, model_provider, model, cwd, tokens_used)
VALUES (?, ?, ?, ?, ?, ?, ?), (?, ?, ?, ?, ?, ?, ?)`,
		"thread-1", 1783787474000, 1783787475000, "openai", "gpt-5.5", "/private/repos/Carteakey.dev", 42,
		"thread-empty", 1783787474000, 1783787475000, "openai", "gpt-5.5", "/private/repos/other", 0)
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	adapter := New(home)
	sources, err := adapter.Discover(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(sources) != 1 {
		t.Fatalf("sources = %d, want 1", len(sources))
	}
	result, err := adapter.Parse(context.Background(), sources[0], adapters.ParseRequest{MachineID: "machine"})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Events) != 1 {
		t.Fatalf("events = %d, want 1", len(result.Events))
	}
	event := result.Events[0]
	if event.TotalTokens == nil || *event.TotalTokens != 42 || event.Model != "gpt-5.5" || event.Provider != "openai" {
		t.Fatalf("unexpected event: %+v", event)
	}
	if event.Project != "carteakey.dev" {
		t.Fatalf("project = %q, want privacy-safe basename", event.Project)
	}
	if event.TokenAccuracy != usage.AccuracyReported || event.Metadata != nil {
		t.Fatalf("unexpected privacy or accuracy fields: %+v", event)
	}
	if err := event.Validate(); err != nil {
		t.Fatal(err)
	}
	repeated, err := adapter.Parse(context.Background(), sources[0], adapters.ParseRequest{MachineID: "machine", Cursor: result.Cursor})
	if err != nil || len(repeated.Events) != 0 || repeated.Cursor != result.Cursor {
		t.Fatalf("unchanged thread snapshot was reparsed: %+v, error: %v", repeated, err)
	}
}

func TestParseSessionLogPriceDefiningTokensWithoutConversationContent(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(home, ".codex", "sessions", "2026", "07", "12")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "session.jsonl")
	log := strings.Join([]string{
		`{"timestamp":"2026-07-12T12:00:00Z","type":"session_meta","payload":{"id":"session-123","model_provider":"openai","cwd":"/private/repos/SecretProject","base_instructions":"do not export"}}`,
		`{"timestamp":"2026-07-12T12:00:01Z","type":"event_msg","payload":{"type":"user_message","message":"private prompt"}}`,
		`{"timestamp":"2026-07-12T12:00:02Z","type":"turn_context","payload":{"model":"gpt-5.6-luna","cwd":"/private/repos/SecretProject","summary":"private summary"}}`,
		`{"timestamp":"2026-07-12T12:00:03Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":100,"cached_input_tokens":80,"output_tokens":20,"reasoning_output_tokens":5,"total_tokens":120},"total_token_usage":{"input_tokens":100,"cached_input_tokens":80,"output_tokens":20,"reasoning_output_tokens":5,"total_tokens":120}}}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(path, []byte(log), 0o600); err != nil {
		t.Fatal(err)
	}

	adapter := New(home)
	sources, err := adapter.Discover(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(sources) != 1 || sources[0].Path != path {
		t.Fatalf("unexpected sources: %+v", sources)
	}
	result, err := adapter.Parse(context.Background(), sources[0], adapters.ParseRequest{MachineID: "machine"})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Events) != 1 {
		t.Fatalf("events = %d, want 1", len(result.Events))
	}
	event := result.Events[0]
	if event.InputTokens == nil || *event.InputTokens != 20 || event.CacheReadTokens == nil || *event.CacheReadTokens != 80 || event.OutputTokens == nil || *event.OutputTokens != 20 || event.ReasoningTokens == nil || *event.ReasoningTokens != 5 || event.TotalTokens == nil || *event.TotalTokens != 120 {
		t.Fatalf("unexpected token components: %+v", event)
	}
	if event.Model != "gpt-5.6-luna" || event.SessionID != "session-123" || event.Project != "secretproject" || event.TokenAccuracy != usage.AccuracyReported {
		t.Fatalf("unexpected normalized event: %+v", event)
	}
	encoded, err := json.Marshal(event)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"private prompt", "private summary", "do not export", "/private/repos"} {
		if strings.Contains(string(encoded), forbidden) {
			t.Fatalf("event leaked %q: %s", forbidden, encoded)
		}
	}
	repeated, err := adapter.Parse(context.Background(), sources[0], adapters.ParseRequest{MachineID: "machine", Cursor: result.Cursor})
	if err != nil || len(repeated.Events) != 0 || repeated.Cursor != result.Cursor {
		t.Fatalf("unchanged session log was reparsed: %+v, error: %v", repeated, err)
	}
}

func TestParseSessionLogHashesFilenameFallbackAndRemainsStable(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(home, ".codex", "sessions", "2026", "07", "12")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "private title.jsonl")
	log := `{"timestamp":"2026-07-12T12:00:03Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":10,"output_tokens":5,"total_tokens":15}}}}` + "\n"
	if err := os.WriteFile(path, []byte(log), 0o600); err != nil {
		t.Fatal(err)
	}
	adapter := New(home)
	sources, err := adapter.Discover(context.Background())
	if err != nil || len(sources) != 1 {
		t.Fatalf("sources = %+v, error: %v", sources, err)
	}
	first, err := adapter.Parse(context.Background(), sources[0], adapters.ParseRequest{MachineID: "machine"})
	if err != nil || len(first.Events) != 1 {
		t.Fatalf("first parse = %+v, error: %v", first, err)
	}
	second, err := adapter.Parse(context.Background(), sources[0], adapters.ParseRequest{MachineID: "machine"})
	if err != nil || len(second.Events) != 1 {
		t.Fatalf("second parse = %+v, error: %v", second, err)
	}
	if !strings.HasPrefix(first.Events[0].SessionID, "sha256:") || strings.Contains(first.Events[0].SessionID, "private title") {
		t.Fatalf("filename leaked through session ID: %q", first.Events[0].SessionID)
	}
	if first.Events[0].EventID != second.Events[0].EventID {
		t.Fatalf("fallback session ID changed event identity: first=%+v second=%+v", first.Events[0], second.Events[0])
	}
}

func TestDiscoveringNewSessionDoesNotInvalidateUnchangedSession(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(home, ".codex", "sessions", "2026", "07", "12")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	firstPath := filepath.Join(root, "first.jsonl")
	firstLog := strings.Join([]string{
		`{"timestamp":"2026-07-12T12:00:00Z","type":"session_meta","payload":{"id":"first-session","model_provider":"openai"}}`,
		`{"timestamp":"2026-07-12T12:00:01Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":80,"cached_input_tokens":20,"output_tokens":20,"total_tokens":100}}}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(firstPath, []byte(firstLog), 0o600); err != nil {
		t.Fatal(err)
	}

	adapter := New(home)
	sources, err := adapter.Discover(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	first, err := adapter.Parse(context.Background(), sources[0], adapters.ParseRequest{MachineID: "machine"})
	if err != nil || len(first.Events) != 1 {
		t.Fatalf("initial parse = %+v, error: %v", first, err)
	}

	secondPath := filepath.Join(root, "second.jsonl")
	secondLog := strings.Join([]string{
		`{"timestamp":"2026-07-12T12:01:00Z","type":"session_meta","payload":{"id":"second-session","model_provider":"openai"}}`,
		`{"timestamp":"2026-07-12T12:01:01Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":40,"cached_input_tokens":10,"output_tokens":10,"total_tokens":50}}}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(secondPath, []byte(secondLog), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err = adapter.Discover(context.Background()); err != nil {
		t.Fatal(err)
	}

	unchanged, err := adapter.Parse(context.Background(), adapters.Source{Path: firstPath, Identity: adapters.HashIdentity(firstPath)}, adapters.ParseRequest{MachineID: "machine", Cursor: first.Cursor})
	if err != nil || len(unchanged.Events) != 0 || unchanged.Cursor != first.Cursor {
		t.Fatalf("new session invalidated unchanged session: %+v, error: %v", unchanged, err)
	}
}

func TestLateForkParentInvalidatesOnlyDependentChild(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(home, ".codex", "sessions", "2026", "07", "12")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	childPath := filepath.Join(root, "child.jsonl")
	childLog := strings.Join([]string{
		`{"timestamp":"2026-07-12T12:00:03Z","type":"session_meta","payload":{"id":"child-session","forked_from_id":"parent-session","timestamp":"2026-07-12T12:00:01Z","model_provider":"openai"}}`,
		`{"timestamp":"2026-07-12T12:00:04Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":80,"cached_input_tokens":20,"output_tokens":20,"total_tokens":100}}}}`,
		`{"timestamp":"2026-07-12T12:00:05Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":104,"cached_input_tokens":26,"output_tokens":26,"total_tokens":130}}}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(childPath, []byte(childLog), 0o600); err != nil {
		t.Fatal(err)
	}

	adapter := New(home)
	sources, err := adapter.Discover(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	beforeParent, err := adapter.Parse(context.Background(), sources[0], adapters.ParseRequest{MachineID: "machine"})
	if err != nil || len(beforeParent.Events) != 2 {
		t.Fatalf("initial child parse = %+v, error: %v", beforeParent, err)
	}

	parentPath := filepath.Join(root, "parent.jsonl")
	parentLog := strings.Join([]string{
		`{"timestamp":"2026-07-12T12:00:00Z","type":"session_meta","payload":{"id":"parent-session","model_provider":"openai"}}`,
		`{"timestamp":"2026-07-12T12:00:00Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":80,"cached_input_tokens":20,"output_tokens":20,"total_tokens":100}}}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(parentPath, []byte(parentLog), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := adapter.Discover(context.Background()); err != nil {
		t.Fatal(err)
	}

	withParent, err := adapter.Parse(context.Background(), adapters.Source{Path: childPath, Identity: adapters.HashIdentity(childPath)}, adapters.ParseRequest{MachineID: "machine", Cursor: beforeParent.Cursor})
	if err != nil || len(withParent.Events) != 2 {
		t.Fatalf("dependent child was not reparsed: %+v, error: %v", withParent, err)
	}
	if withParent.Events[0].TotalTokens == nil || *withParent.Events[0].TotalTokens != 0 || withParent.Events[1].TotalTokens == nil || *withParent.Events[1].TotalTokens != 30 {
		t.Fatalf("late parent baseline was not applied: %+v", withParent.Events)
	}
}

func TestParseSessionLogUsesCumulativeUsageDeltas(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(home, ".codex", "sessions", "2026", "07", "12")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "cumulative.jsonl")
	log := strings.Join([]string{
		`{"timestamp":"2026-07-12T12:00:00Z","type":"session_meta","payload":{"id":"session-cumulative","model_provider":"openai"}}`,
		`{"timestamp":"2026-07-12T12:00:01Z","type":"turn_context","payload":{"model":"gpt-5.6"}}`,
		`{"timestamp":"2026-07-12T12:00:02Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":100,"cached_input_tokens":80,"output_tokens":20,"reasoning_output_tokens":5,"total_tokens":120},"last_token_usage":{"input_tokens":100,"cached_input_tokens":80,"output_tokens":20,"reasoning_output_tokens":5,"total_tokens":120}}}}`,
		`{"timestamp":"2026-07-12T12:00:03Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":150,"cached_input_tokens":120,"output_tokens":30,"reasoning_output_tokens":10,"total_tokens":180},"last_token_usage":{"input_tokens":999,"cached_input_tokens":900,"output_tokens":999,"reasoning_output_tokens":999,"total_tokens":1998}}}}`,
		`{"timestamp":"2026-07-12T12:00:04Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":150,"cached_input_tokens":120,"output_tokens":30,"reasoning_output_tokens":10,"total_tokens":180},"last_token_usage":{"input_tokens":700,"cached_input_tokens":600,"output_tokens":700,"reasoning_output_tokens":600,"total_tokens":1400}}}}`,
		`{"timestamp":"2026-07-12T12:00:05Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":180,"cached_input_tokens":140,"output_tokens":40,"reasoning_output_tokens":12,"total_tokens":220},"last_token_usage":{"input_tokens":800,"cached_input_tokens":700,"output_tokens":800,"reasoning_output_tokens":700,"total_tokens":1600}}}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(path, []byte(log), 0o600); err != nil {
		t.Fatal(err)
	}

	adapter := New(home)
	sources, err := adapter.Discover(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	result, err := adapter.Parse(context.Background(), sources[0], adapters.ParseRequest{MachineID: "machine"})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Events) != 4 {
		t.Fatalf("events = %d, want 4: %+v", len(result.Events), result.Events)
	}
	wantTotals := []int64{120, 60, 0, 40}
	var total int64
	for index, event := range result.Events {
		if event.TotalTokens == nil || *event.TotalTokens != wantTotals[index] {
			t.Fatalf("event %d total = %v, want %d: %+v", index, event.TotalTokens, wantTotals[index], event)
		}
		total += *event.TotalTokens
	}
	if total != 220 {
		t.Fatalf("summed totals = %d, want cumulative final total 220", total)
	}
	if result.Events[1].InputTokens == nil || *result.Events[1].InputTokens != 10 || result.Events[1].CacheReadTokens == nil || *result.Events[1].CacheReadTokens != 40 || result.Events[1].OutputTokens == nil || *result.Events[1].OutputTokens != 10 {
		t.Fatalf("second event was not a cumulative delta: %+v", result.Events[1])
	}
}

func TestParseForkedSessionUsesChildIDAndDeduplicatesRepeatedUsage(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(home, ".codex", "sessions", "2026", "07", "12")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "fork.jsonl")
	log := strings.Join([]string{
		`{"timestamp":"2026-07-12T12:00:00Z","type":"session_meta","payload":{"id":"child-session","session_id":"parent-session","model_provider":"openai"}}`,
		`{"timestamp":"2026-07-12T12:00:00Z","type":"session_meta","payload":{"id":"parent-session","session_id":"parent-session","model_provider":"openai"}}`,
		`{"timestamp":"2026-07-12T12:00:01Z","type":"turn_context","payload":{"model":"gpt-5.6"}}`,
		`{"timestamp":"2026-07-12T12:00:02Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":100,"cached_input_tokens":80,"output_tokens":20,"reasoning_output_tokens":5}}}}`,
		`{"timestamp":"2026-07-12T12:00:02Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":100,"cached_input_tokens":80,"output_tokens":20,"reasoning_output_tokens":5}}}}`,
		`{"timestamp":"2026-07-12T12:00:03Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":110,"cached_input_tokens":80,"output_tokens":20,"reasoning_output_tokens":5}}}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(path, []byte(log), 0o600); err != nil {
		t.Fatal(err)
	}

	adapter := New(home)
	sources, err := adapter.Discover(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	result, err := adapter.Parse(context.Background(), sources[0], adapters.ParseRequest{MachineID: "machine"})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Events) != 2 {
		t.Fatalf("events = %d, want 2: %+v", len(result.Events), result.Events)
	}
	for _, event := range result.Events {
		if event.SessionID != "child-session" {
			t.Fatalf("session ID = %q, want child-session: %+v", event.SessionID, event)
		}
	}

	legacyIdentity := adapters.HashIdentity("codex:session:parent-session")
	wantID := usage.DeterministicID("machine", "codex", legacyIdentity, 4, "2026-07-12T12:00:02Z", "parent-session")
	if result.Events[0].EventID != wantID || result.Events[0].Source.Identity != legacyIdentity {
		t.Fatalf("fork event identity changed incompatibly: got %+v, want ID %q and identity %q", result.Events[0], wantID, legacyIdentity)
	}
}

func TestParseForkedSessionSubtractsParentPrefixAtForkBoundary(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(home, ".codex", "sessions", "2026", "07", "12")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	parentPath := filepath.Join(root, "parent.jsonl")
	childPath := filepath.Join(root, "child.jsonl")
	parentLog := strings.Join([]string{
		`{"timestamp":"2026-07-12T12:00:00Z","type":"session_meta","payload":{"id":"parent-session","model_provider":"openai"}}`,
		`{"timestamp":"2026-07-12T12:00:00Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":80,"cached_input_tokens":20,"output_tokens":20,"total_tokens":100}}}}`,
		`{"timestamp":"2026-07-12T12:00:02Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":160,"cached_input_tokens":40,"output_tokens":40,"total_tokens":200}}}}`,
	}, "\n") + "\n"
	childLog := strings.Join([]string{
		`{"timestamp":"2026-07-12T12:00:03Z","type":"session_meta","payload":{"id":"child-session","forked_from_id":"parent-session","timestamp":"2026-07-12T12:00:01Z","model_provider":"openai"}}`,
		`{"timestamp":"2026-07-12T12:00:03Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":16,"cached_input_tokens":4,"output_tokens":4,"total_tokens":20}}}}`,
		`{"timestamp":"2026-07-12T12:00:04Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":80,"cached_input_tokens":20,"output_tokens":20,"total_tokens":100}}}}`,
		`{"timestamp":"2026-07-12T12:00:05Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":104,"cached_input_tokens":26,"output_tokens":26,"total_tokens":130}}}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(parentPath, []byte(parentLog), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(childPath, []byte(childLog), 0o600); err != nil {
		t.Fatal(err)
	}

	adapter := New(home)
	sources, err := adapter.Discover(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(sources) != 2 {
		t.Fatalf("sources = %d, want 2", len(sources))
	}
	var childSource adapters.Source
	for _, source := range sources {
		if source.Path == childPath {
			childSource = source
		}
	}
	if childSource.Path == "" {
		t.Fatal("child source was not discovered")
	}
	result, err := adapter.Parse(context.Background(), childSource, adapters.ParseRequest{MachineID: "machine"})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Events) != 3 {
		t.Fatalf("child events = %d, want 3: %+v", len(result.Events), result.Events)
	}
	if result.Events[0].TotalTokens == nil || *result.Events[0].TotalTokens != 0 || result.Events[1].TotalTokens == nil || *result.Events[1].TotalTokens != 0 || result.Events[2].TotalTokens == nil || *result.Events[2].TotalTokens != 30 {
		t.Fatalf("child prefix was not removed: %+v", result.Events)
	}
	if result.Events[0].SessionID != "child-session" || result.Events[1].SessionID != "child-session" {
		t.Fatalf("child session attribution changed: %+v", result.Events)
	}
}

// Incremental tail-parsing must produce exactly the events a full re-parse of
// the same file produces: identical event IDs (they encode the absolute line
// number), identical token deltas, and identical cursor positions.
func TestCodexTailParseMatchesFullParse(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(home, ".codex", "sessions", "2026", "11", "05")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "incremental.jsonl")
	baseLines := []string{
		`{"timestamp":"2026-11-05T12:00:00Z","type":"session_meta","payload":{"id":"session-incremental","model_provider":"openai"}}`,
		`{"timestamp":"2026-11-05T12:00:01Z","type":"turn_context","payload":{"model":"gpt-5.6","cwd":"/home/user/project"}}`,
		`{"timestamp":"2026-11-05T12:00:02Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":100,"cached_input_tokens":80,"output_tokens":20,"reasoning_output_tokens":5,"total_tokens":120}}}}`,
		`{"timestamp":"2026-11-05T12:00:03Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":150,"cached_input_tokens":120,"output_tokens":30,"reasoning_output_tokens":10,"total_tokens":180}}}}`,
	}
	appendedLines := []string{
		`{"timestamp":"2026-11-05T12:00:04Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":180,"cached_input_tokens":140,"output_tokens":40,"reasoning_output_tokens":12,"total_tokens":220}}}}`,
		// A cumulative reset (total drops) starts a new sequence.
		`{"timestamp":"2026-11-05T12:00:05Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":60,"cached_input_tokens":10,"output_tokens":50,"reasoning_output_tokens":20,"total_tokens":110}}}}`,
	}
	writeLog := func(lines []string) {
		if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeLog(baseLines)

	adapter := New(home)
	sources, err := adapter.Discover(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	source := sources[0]
	first, err := adapter.Parse(context.Background(), source, adapters.ParseRequest{MachineID: "machine"})
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Events) != 2 || first.Cursor.Offset == 0 || first.Cursor.Line != 4 || first.Cursor.State == "" {
		t.Fatalf("first parse = %d events, cursor %+v", len(first.Events), first.Cursor)
	}

	// Append: the classic active-session shape (size and mtime change).
	writeLog(append(baseLines, appendedLines...))
	resumed, err := adapter.Parse(context.Background(), source, adapters.ParseRequest{MachineID: "machine", Cursor: first.Cursor})
	if err != nil {
		t.Fatal(err)
	}
	if len(resumed.Events) != 2 {
		t.Fatalf("resumed parse = %d events, want only the 2 appended: %+v", len(resumed.Events), resumed.Events)
	}

	// Ground truth: a from-scratch full parse of the same final content.
	fullAdapter := New(home)
	fullSources, err := fullAdapter.Discover(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	full, err := fullAdapter.Parse(context.Background(), fullSources[0], adapters.ParseRequest{MachineID: "machine"})
	if err != nil {
		t.Fatal(err)
	}
	combined := append(append([]usage.Event{}, first.Events...), resumed.Events...)
	if len(combined) != len(full.Events) {
		t.Fatalf("incremental produced %d events, full parse produced %d", len(combined), len(full.Events))
	}
	for index := range combined {
		got, want := combined[index], full.Events[index]
		if got.EventID != want.EventID || got.TotalTokens == nil || want.TotalTokens == nil || *got.TotalTokens != *want.TotalTokens ||
			got.Project != want.Project || got.Provider != want.Provider || got.Model != want.Model || got.SessionID != want.SessionID ||
			got.InputTokens == nil || want.InputTokens == nil || *got.InputTokens != *want.InputTokens {
			t.Fatalf("event %d diverged:\n incremental %+v\n full       %+v", index, got, want)
		}
	}
	if resumed.Cursor.Offset != full.Cursor.Offset || resumed.Cursor.Line != full.Cursor.Line {
		t.Fatalf("incremental cursor %+v != full cursor %+v", resumed.Cursor, full.Cursor)
	}
}

func TestCodexTailParseFallsBackAfterTruncation(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(home, ".codex", "sessions", "2026", "11", "05")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "truncated.jsonl")
	log := strings.Join([]string{
		`{"timestamp":"2026-11-05T12:00:00Z","type":"session_meta","payload":{"id":"session-truncated","model_provider":"openai"}}`,
		`{"timestamp":"2026-11-05T12:00:02Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":100,"output_tokens":20,"total_tokens":120}}}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(path, []byte(log), 0o600); err != nil {
		t.Fatal(err)
	}
	adapter := New(home)
	sources, err := adapter.Discover(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	first, err := adapter.Parse(context.Background(), sources[0], adapters.ParseRequest{MachineID: "machine"})
	if err != nil || len(first.Events) != 1 {
		t.Fatalf("first parse = %+v, err %v", first, err)
	}

	// Simulate replacement with a smaller file: the cursor offset now points
	// past the end, which must reset to a full re-parse.
	if err := os.WriteFile(path, []byte(log[:len(log)/2]), 0o600); err != nil {
		t.Fatal(err)
	}
	second, err := adapter.Parse(context.Background(), sources[0], adapters.ParseRequest{MachineID: "machine", Cursor: first.Cursor})
	if err != nil {
		t.Fatal(err)
	}
	// The stored offset points past the smaller file, so the parse must reset:
	// the cursor describes a full parse of the truncated content, stopping
	// before the incomplete final record so it is re-read when it completes.
	if second.Cursor.Offset != 122 || second.Cursor.Line != 1 || len(second.Events) != 0 {
		t.Fatalf("truncated file parse = %d events, cursor %+v, want a full re-parse rewound before the partial record", len(second.Events), second.Cursor)
	}
}

func TestCodexTailParseRewindsPartialFinalRecord(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(home, ".codex", "sessions", "2026", "11", "05")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "partial.jsonl")
	complete := []string{
		`{"timestamp":"2026-11-05T12:00:00Z","type":"session_meta","payload":{"id":"session-partial","model_provider":"openai"}}`,
		`{"timestamp":"2026-11-05T12:00:02Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":100,"output_tokens":20,"total_tokens":120}}}}`,
	}
	partial := `{"timestamp":"2026-11-05T12:00:03Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_us`
	if err := os.WriteFile(path, []byte(strings.Join(complete, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	adapter := New(home)
	sources, err := adapter.Discover(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	first, err := adapter.Parse(context.Background(), sources[0], adapters.ParseRequest{MachineID: "machine"})
	if err != nil || len(first.Events) != 1 {
		t.Fatalf("first parse = %+v, err %v", first, err)
	}

	// An active session mid-write: only a fragment of the next record exists.
	if err := os.WriteFile(path, []byte(strings.Join(complete, "\n")+"\n"+partial), 0o600); err != nil {
		t.Fatal(err)
	}
	resumed, err := adapter.Parse(context.Background(), sources[0], adapters.ParseRequest{MachineID: "machine", Cursor: first.Cursor})
	if err != nil {
		t.Fatal(err)
	}
	if len(resumed.Events) != 0 || resumed.Cursor.Offset != first.Cursor.Offset || resumed.Cursor.Line != first.Cursor.Line {
		t.Fatalf("partial-tail parse = %d events, cursor %+v, want an unchanged cursor", len(resumed.Events), resumed.Cursor)
	}

	// The record completes; the next parse emits it exactly once with the line
	// number a full parse would have assigned.
	completed := partial + `age":{"input_tokens":130,"output_tokens":30,"total_tokens":160}}}}`
	if err := os.WriteFile(path, []byte(strings.Join(complete, "\n")+"\n"+completed+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	final, err := adapter.Parse(context.Background(), sources[0], adapters.ParseRequest{MachineID: "machine", Cursor: resumed.Cursor})
	if err != nil {
		t.Fatal(err)
	}
	if len(final.Events) != 1 || final.Events[0].TotalTokens == nil || *final.Events[0].TotalTokens != 40 || final.Events[0].Source.Offset != 3 {
		t.Fatalf("completed-tail parse = %+v", final.Events)
	}
}

func TestCodexTailParseSurvivesStateStoreRoundTrip(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(home, ".codex", "sessions", "2026", "11", "05")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "roundtrip.jsonl")
	log := strings.Join([]string{
		`{"timestamp":"2026-11-05T12:00:00Z","type":"session_meta","payload":{"id":"session-roundtrip","model_provider":"openai"}}`,
		`{"timestamp":"2026-11-05T12:00:02Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":100,"output_tokens":20,"total_tokens":120}}}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(path, []byte(log), 0o600); err != nil {
		t.Fatal(err)
	}
	adapter := New(home)
	sources, err := adapter.Discover(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	first, err := adapter.Parse(context.Background(), sources[0], adapters.ParseRequest{MachineID: "machine"})
	if err != nil || first.Cursor.State == "" {
		t.Fatalf("first parse cursor %+v, err %v", first.Cursor, err)
	}

	statePath := filepath.Join(t.TempDir(), "state.db")
	store, err := agent.OpenState(statePath)
	if err != nil {
		t.Fatal(err)
	}
	const machineID = "machine"
	report := adapters.SourceReport{Adapter: "codex", Path: path, Source: adapters.Source{Path: path}, Cursor: first.Cursor}
	if err := store.Commit(context.Background(), machineID, agent.StateSnapshot{}, []adapters.SourceReport{report}, nil, time.Now()); err != nil {
		store.Close()
		t.Fatal(err)
	}
	snapshot, err := store.Snapshot(context.Background(), machineID)
	if err != nil {
		store.Close()
		t.Fatal(err)
	}
	store.Close()
	restored := snapshot.Cursors[sourceKey(report.Adapter, report.Path)]
	if restored != first.Cursor {
		t.Fatalf("state store round trip lost cursor state: %+v != %+v", restored, first.Cursor)
	}

	// A resumed parse driven by the restored cursor parses only new lines.
	if err := os.WriteFile(path, []byte(log+`{"timestamp":"2026-11-05T12:00:03Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":120,"output_tokens":25,"total_tokens":145}}}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	resumed, err := adapter.Parse(context.Background(), sources[0], adapters.ParseRequest{MachineID: "machine", Cursor: restored})
	if err != nil {
		t.Fatal(err)
	}
	if len(resumed.Events) != 1 || resumed.Events[0].TotalTokens == nil || *resumed.Events[0].TotalTokens != 25 {
		t.Fatalf("post-roundtrip resume = %+v", resumed.Events)
	}
}

func sourceKey(adapter, path string) string {
	return adapter + "\x00" + path
}

// The benchmarks quantify the phase-2 win: with a committed cursor the parse
// touches only the appended tail, while a from-scratch parse of the same file
// walks every line. Run with:
//
//	go test ./internal/adapters/codex/ -bench BenchmarkCodex -run '^$'
func benchmarkCodexLog(b *testing.B, lines int) (*Adapter, []adapters.Source, adapters.Cursor) {
	b.Helper()
	home := b.TempDir()
	root := filepath.Join(home, ".codex", "sessions", "2026", "11", "05")
	if err := os.MkdirAll(root, 0o755); err != nil {
		b.Fatal(err)
	}
	path := filepath.Join(root, "benchmark.jsonl")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		b.Fatal(err)
	}
	writer := bufio.NewWriterSize(file, 1<<20)
	fmt.Fprintf(writer, "%s\n", `{"timestamp":"2026-11-05T12:00:00Z","type":"session_meta","payload":{"id":"session-benchmark","model_provider":"openai"}}`)
	fmt.Fprintf(writer, "%s\n", `{"timestamp":"2026-11-05T12:00:01Z","type":"turn_context","payload":{"model":"gpt-5.6","cwd":"/home/user/project"}}`)
	var cumulative int64
	for index := 0; index < lines; index++ {
		cumulative += 40
		fmt.Fprintf(writer, `{"timestamp":"2026-11-05T12:00:%02dZ","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":%d,"cached_input_tokens":%d,"output_tokens":%d,"reasoning_output_tokens":%d,"total_tokens":%d}}}}`+"\n",
			index%60, cumulative, cumulative*3/4, cumulative/4, cumulative/8, cumulative)
	}
	if err := writer.Flush(); err != nil {
		b.Fatal(err)
	}
	if err := file.Close(); err != nil {
		b.Fatal(err)
	}

	adapter := New(home)
	sources, err := adapter.Discover(context.Background())
	if err != nil {
		b.Fatal(err)
	}
	first, err := adapter.Parse(context.Background(), sources[0], adapters.ParseRequest{MachineID: "machine"})
	if err != nil {
		b.Fatal(err)
	}
	return adapter, sources, first.Cursor
}

func BenchmarkCodexParseFull(b *testing.B) {
	adapter, sources, _ := benchmarkCodexLog(b, 20000)
	b.SetBytes(int64(20000))
	b.ResetTimer()
	for index := 0; index < b.N; index++ {
		result, err := adapter.Parse(context.Background(), sources[0], adapters.ParseRequest{MachineID: "machine"})
		if err != nil {
			b.Fatal(err)
		}
		if len(result.Events) != 20000 {
			b.Fatalf("events = %d", len(result.Events))
		}
	}
}

func BenchmarkCodexParseTail(b *testing.B) {
	adapter, sources, cursor := benchmarkCodexLog(b, 20000)
	path := sources[0].Path
	// Append the tail a real active session would produce between polls.
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		b.Fatal(err)
	}
	var tail int64 = 800000
	tailLines := 100
	for index := 0; index < tailLines; index++ {
		tail += 40
		fmt.Fprintf(file, `{"timestamp":"2026-11-05T13:00:%02dZ","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":%d,"cached_input_tokens":%d,"output_tokens":%d,"reasoning_output_tokens":%d,"total_tokens":%d}}}}`+"\n",
			index%60, tail, tail*3/4, tail/4, tail/8, tail)
	}
	if err := file.Close(); err != nil {
		b.Fatal(err)
	}
	b.SetBytes(int64(tailLines))
	b.ResetTimer()
	for index := 0; index < b.N; index++ {
		result, err := adapter.Parse(context.Background(), sources[0], adapters.ParseRequest{MachineID: "machine", Cursor: cursor})
		if err != nil {
			b.Fatal(err)
		}
		if len(result.Events) != tailLines {
			b.Fatalf("events = %d, want only the tail", len(result.Events))
		}
	}
}

// Regression for the partial-final-record data-loss bug: a full parse must
// NOT advance the cursor past an unterminated final record. The old behavior
// stored a cursor after the partial bytes, so when the record completed the
// resume seeked past its start and the event was lost (offset=404, then zero
// events after completion).
func TestCodexFullParseRewindsPartialTailAndCompletesIt(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(home, ".codex", "sessions", "2026", "11", "05")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "late-completion.jsonl")
	complete := []string{
		`{"timestamp":"2026-11-05T12:00:00Z","type":"session_meta","payload":{"id":"session-late","model_provider":"openai"}}`,
		`{"timestamp":"2026-11-05T12:00:01Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":100,"output_tokens":20,"total_tokens":120}}}}`,
	}
	partial := `{"timestamp":"2026-11-05T12:00:02Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_us`
	writeLog := func(body string) {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeLog(strings.Join(complete, "\n") + "\n" + partial)

	adapter := New(home)
	sources, err := adapter.Discover(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	// Full parse (no cursor): line 3 is still being written, so the cursor
	// must stop before it — never past its first bytes.
	first, err := adapter.Parse(context.Background(), sources[0], adapters.ParseRequest{MachineID: "machine"})
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Events) != 1 || first.Cursor.Line != 2 || first.Cursor.Offset == 0 {
		t.Fatalf("full parse with partial tail = %d events, cursor %+v", len(first.Events), first.Cursor)
	}

	completed := partial + `age":{"input_tokens":130,"output_tokens":30,"total_tokens":160}}}}`
	writeLog(strings.Join(complete, "\n") + "\n" + completed + "\n")
	second, err := adapter.Parse(context.Background(), sources[0], adapters.ParseRequest{MachineID: "machine", Cursor: first.Cursor})
	if err != nil {
		t.Fatal(err)
	}
	if len(second.Events) != 1 {
		t.Fatalf("completed record produced %d events, want exactly 1: %+v", len(second.Events), second.Events)
	}
	if second.Events[0].TotalTokens == nil || *second.Events[0].TotalTokens != 40 || second.Events[0].Source.Offset != 3 {
		t.Fatalf("completed record = %+v, want total 40 at line 3", second.Events[0])
	}

	// The event must be byte-identical to what a from-scratch parse yields.
	fresh, err := New(home).Parse(context.Background(), sources[0], adapters.ParseRequest{MachineID: "machine"})
	if err != nil {
		t.Fatal(err)
	}
	if len(fresh.Events) != 2 || fresh.Events[1].EventID != second.Events[0].EventID {
		t.Fatalf("resumed event diverged from full parse: %+v vs %+v", fresh.Events, second.Events)
	}
}

// The session metadata index must persist across polls keyed by file
// signature: unchanged logs are never re-read, new or changed logs are read
// exactly once, and removed logs drop out of the index.
func TestSessionIndexReadsOnlyNewOrChangedLogs(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(home, ".codex", "sessions", "2026", "11", "05")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	writeSession := func(name, id string) {
		log := `{"timestamp":"2026-11-05T12:00:00Z","type":"session_meta","payload":{"id":"` + id + `","model_provider":"openai"}}` + "\n"
		if err := os.WriteFile(filepath.Join(root, name), []byte(log), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeSession("first.jsonl", "session-first")
	writeSession("second.jsonl", "session-second")

	reads := map[string]int{}
	adapter := New(home)
	adapter.readMetadata = func(ctx context.Context, path string) (sessionMetadata, bool, error) {
		reads[path]++
		return readSessionMetadata(ctx, path)
	}

	if _, err := adapter.Discover(context.Background()); err != nil {
		t.Fatal(err)
	}
	if reads[filepath.Join(root, "first.jsonl")] != 1 || reads[filepath.Join(root, "second.jsonl")] != 1 {
		t.Fatalf("initial index reads = %v, want one per log", reads)
	}

	// A poll with nothing changed: no reads at all.
	if _, err := adapter.Discover(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(reads) != 2 || reads[filepath.Join(root, "first.jsonl")] != 1 || reads[filepath.Join(root, "second.jsonl")] != 1 {
		t.Fatalf("unchanged poll re-read logs: %v", reads)
	}

	// An active session appends: only that log is re-read (the session_meta
	// line never moves, so the re-read stops at the first line).
	if err := os.WriteFile(filepath.Join(root, "first.jsonl"), []byte(`{"timestamp":"2026-11-05T12:00:00Z","type":"session_meta","payload":{"id":"session-first","model_provider":"openai"}}`+"\n"+`{"timestamp":"2026-11-05T12:00:05Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"total_tokens":10}}}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeSession("third.jsonl", "session-third")
	if _, err := adapter.Discover(context.Background()); err != nil {
		t.Fatal(err)
	}
	if reads[filepath.Join(root, "first.jsonl")] != 2 || reads[filepath.Join(root, "second.jsonl")] != 1 || reads[filepath.Join(root, "third.jsonl")] != 1 {
		t.Fatalf("changed-poll reads = %v, want only first re-read and third read once", reads)
	}
	if len(adapter.metadataByPath) != 3 || len(adapter.sessionFiles) != 3 {
		t.Fatalf("index = %d metadata / %d sessions, want 3 each", len(adapter.metadataByPath), len(adapter.sessionFiles))
	}

	// A removed log leaves the index.
	if err := os.Remove(filepath.Join(root, "second.jsonl")); err != nil {
		t.Fatal(err)
	}
	if _, err := adapter.Discover(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(adapter.metadataByPath) != 2 || len(adapter.sessionFiles) != 2 {
		t.Fatalf("index after removal = %d metadata / %d sessions, want 2 each", len(adapter.metadataByPath), len(adapter.sessionFiles))
	}
	if _, ok := adapter.metadataByPath[filepath.Join(root, "second.jsonl")]; ok {
		t.Fatal("removed log stayed in the metadata index")
	}
}

func BenchmarkDiscoverSessionIndex(b *testing.B) {
	home := b.TempDir()
	root := filepath.Join(home, ".codex", "sessions", "2026", "11", "05")
	if err := os.MkdirAll(root, 0o755); err != nil {
		b.Fatal(err)
	}
	for index := 0; index < 200; index++ {
		log := `{"timestamp":"2026-11-05T12:00:00Z","type":"session_meta","payload":{"id":"session-` + fmt.Sprintf("%03d", index) + `","model_provider":"openai"}}` + "\n"
		if err := os.WriteFile(filepath.Join(root, fmt.Sprintf("session-%03d.jsonl", index)), []byte(log), 0o600); err != nil {
			b.Fatal(err)
		}
	}
	adapter := New(home)
	b.ResetTimer()
	for index := 0; index < b.N; index++ {
		if _, err := adapter.Discover(context.Background()); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkDiscoverSessionIndexCold is the pre-optimization shape: a fresh
// index every cycle re-reads every log. Compare with BenchmarkDiscoverSessionIndex.
func BenchmarkDiscoverSessionIndexCold(b *testing.B) {
	home := b.TempDir()
	root := filepath.Join(home, ".codex", "sessions", "2026", "11", "05")
	if err := os.MkdirAll(root, 0o755); err != nil {
		b.Fatal(err)
	}
	for index := 0; index < 200; index++ {
		log := `{"timestamp":"2026-11-05T12:00:00Z","type":"session_meta","payload":{"id":"session-` + fmt.Sprintf("%03d", index) + `","model_provider":"openai"}}` + "\n"
		if err := os.WriteFile(filepath.Join(root, fmt.Sprintf("session-%03d.jsonl", index)), []byte(log), 0o600); err != nil {
			b.Fatal(err)
		}
	}
	b.ResetTimer()
	for index := 0; index < b.N; index++ {
		adapter := New(home)
		if _, err := adapter.Discover(context.Background()); err != nil {
			b.Fatal(err)
		}
	}
}

func writeZstdFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	enc, err := zstd.NewWriter(file)
	if err != nil {
		file.Close()
		t.Fatal(err)
	}
	if _, err := enc.Write([]byte(content)); err != nil {
		enc.Close()
		file.Close()
		t.Fatal(err)
	}
	if err := enc.Close(); err != nil {
		file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestParseArchivedZstdRolloutAndColdRestartCursor(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, ".codex", "archived_sessions", "2026", "07", "rollout-archived.jsonl.zst")
	log := strings.Join([]string{
		`{"timestamp":"2026-07-12T12:00:00Z","type":"session_meta","payload":{"id":"archived-session-1","model_provider":"openai","cwd":"/private/repos/SecretProject"}}`,
		`{"timestamp":"2026-07-12T12:00:01Z","type":"turn_context","payload":{"model":"gpt-5.6-luna","cwd":"/private/repos/SecretProject"}}`,
		`{"timestamp":"2026-07-12T12:00:02Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":100,"cached_input_tokens":60,"output_tokens":20,"reasoning_output_tokens":5,"total_tokens":120}}}}`,
	}, "\n") + "\n"
	writeZstdFile(t, path, log)

	adapter := New(home)
	sources, err := adapter.Discover(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(sources) != 1 || sources[0].Path != path {
		t.Fatalf("discovered sources = %+v, want [%s]", sources, path)
	}
	first, err := adapter.Parse(context.Background(), sources[0], adapters.ParseRequest{MachineID: "machine"})
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Events) != 1 {
		t.Fatalf("events = %d, want 1", len(first.Events))
	}
	event := first.Events[0]
	if event.InputTokens == nil || *event.InputTokens != 40 || *event.CacheReadTokens != 60 || *event.OutputTokens != 20 || *event.ReasoningTokens != 5 || *event.TotalTokens != 120 {
		t.Fatalf("unexpected token breakdown: %+v", event)
	}
	if event.Project != "secretproject" || event.Model != "gpt-5.6-luna" || event.SessionID != "archived-session-1" {
		t.Fatalf("unexpected event metadata: %+v", event)
	}
	if err := usage.ValidateOutbound(event); err != nil {
		t.Fatalf("ValidateOutbound failed: %v", err)
	}

	// Same adapter (SnapshotCache) and cold-cache new adapter both skip re-parsing unchanged .jsonl.zst.
	warmRepeat, err := adapter.Parse(context.Background(), sources[0], adapters.ParseRequest{MachineID: "machine", Cursor: first.Cursor})
	if err != nil || len(warmRepeat.Events) != 0 || warmRepeat.Cursor != first.Cursor {
		t.Fatalf("warm repeat = %+v, err=%v", warmRepeat, err)
	}
	coldAdapter := New(home)
	coldRepeat, err := coldAdapter.Parse(context.Background(), sources[0], adapters.ParseRequest{MachineID: "machine", Cursor: first.Cursor})
	if err != nil || len(coldRepeat.Events) != 0 || coldRepeat.Cursor != first.Cursor {
		t.Fatalf("cold repeat = %+v, err=%v", coldRepeat, err)
	}

	// If the compressed archive changes, full stream re-parse picks up new lines.
	updatedLog := log + `{"timestamp":"2026-07-12T12:00:05Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":150,"cached_input_tokens":80,"output_tokens":30,"reasoning_output_tokens":5,"total_tokens":180}}}}` + "\n"
	writeZstdFile(t, path, updatedLog)
	reparsed, err := New(home).Parse(context.Background(), sources[0], adapters.ParseRequest{MachineID: "machine", Cursor: first.Cursor})
	if err != nil {
		t.Fatal(err)
	}
	if len(reparsed.Events) != 2 {
		t.Fatalf("reparsed events = %d, want 2", len(reparsed.Events))
	}
	if reparsed.Events[0].EventID != event.EventID {
		t.Fatalf("first event ID changed on archive rewrite: got %q want %q", reparsed.Events[0].EventID, event.EventID)
	}
}

func TestArchivedZstdDeduplicatesWithUncompressedSessionLog(t *testing.T) {
	home := t.TempDir()
	log := strings.Join([]string{
		`{"timestamp":"2026-07-12T12:00:00Z","type":"session_meta","payload":{"id":"moved-session","model_provider":"openai","cwd":"/private/repos/App"}}`,
		`{"timestamp":"2026-07-12T12:00:01Z","type":"turn_context","payload":{"model":"gpt-5.6-luna"}}`,
		`{"timestamp":"2026-07-12T12:00:02Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":50,"output_tokens":10,"total_tokens":60}}}}`,
	}, "\n") + "\n"

	activePath := filepath.Join(home, ".codex", "sessions", "2026", "07", "12", "rollout.jsonl")
	if err := os.MkdirAll(filepath.Dir(activePath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(activePath, []byte(log), 0o600); err != nil {
		t.Fatal(err)
	}
	activeResult, err := New(home).Parse(context.Background(), adapters.Source{Path: activePath}, adapters.ParseRequest{MachineID: "machine"})
	if err != nil || len(activeResult.Events) != 1 {
		t.Fatalf("active parse = %+v, err=%v", activeResult, err)
	}

	if err := os.Remove(activePath); err != nil {
		t.Fatal(err)
	}
	archivedPath := filepath.Join(home, ".codex", "archived_sessions", "rollout.jsonl.zst")
	writeZstdFile(t, archivedPath, log)
	archivedResult, err := New(home).Parse(context.Background(), adapters.Source{Path: archivedPath}, adapters.ParseRequest{MachineID: "machine"})
	if err != nil || len(archivedResult.Events) != 1 {
		t.Fatalf("archived parse = %+v, err=%v", archivedResult, err)
	}

	if archivedResult.Events[0].EventID != activeResult.Events[0].EventID {
		t.Fatalf("event ID diverged across archive: active=%q archived=%q", activeResult.Events[0].EventID, archivedResult.Events[0].EventID)
	}
	if archivedResult.Events[0].Source.Identity != activeResult.Events[0].Source.Identity {
		t.Fatalf("source identity diverged across archive: active=%q archived=%q", activeResult.Events[0].Source.Identity, archivedResult.Events[0].Source.Identity)
	}
}

func TestForkedSessionSubtractsArchivedZstdParentBaseline(t *testing.T) {
	home := t.TempDir()
	parentPath := filepath.Join(home, ".codex", "archived_sessions", "parent.jsonl.zst")
	parentLog := strings.Join([]string{
		`{"timestamp":"2026-07-12T12:00:00Z","type":"session_meta","payload":{"id":"parent-session","model_provider":"openai","cwd":"/private/repos/App"}}`,
		`{"timestamp":"2026-07-12T12:00:01Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":100,"cached_input_tokens":20,"output_tokens":30,"total_tokens":130}}}}`,
	}, "\n") + "\n"
	writeZstdFile(t, parentPath, parentLog)

	childPath := filepath.Join(home, ".codex", "sessions", "2026", "07", "12", "child.jsonl")
	if err := os.MkdirAll(filepath.Dir(childPath), 0o755); err != nil {
		t.Fatal(err)
	}
	childLog := strings.Join([]string{
		`{"timestamp":"2026-07-12T12:05:00Z","type":"session_meta","payload":{"id":"child-session","forked_from_id":"parent-session","model_provider":"openai","cwd":"/private/repos/App","timestamp":"2026-07-12T12:05:00Z"}}`,
		`{"timestamp":"2026-07-12T12:05:01Z","type":"turn_context","payload":{"model":"gpt-5.6-luna"}}`,
		`{"timestamp":"2026-07-12T12:05:02Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":100,"cached_input_tokens":20,"output_tokens":30,"total_tokens":130}}}}`,
		`{"timestamp":"2026-07-12T12:05:03Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":150,"cached_input_tokens":40,"output_tokens":45,"total_tokens":195}}}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(childPath, []byte(childLog), 0o600); err != nil {
		t.Fatal(err)
	}

	adapter := New(home)
	sources, err := adapter.Discover(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(sources) != 2 {
		t.Fatalf("sources = %d, want 2", len(sources))
	}
	result, err := adapter.Parse(context.Background(), adapters.Source{Path: childPath}, adapters.ParseRequest{MachineID: "machine"})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Events) != 2 {
		t.Fatalf("child events = %d, want 2: %+v", len(result.Events), result.Events)
	}
	if result.Events[0].TotalTokens == nil || *result.Events[0].TotalTokens != 0 {
		t.Fatalf("copied prefix was not zeroed: %+v", result.Events[0])
	}
	event := result.Events[1]
	if *event.TotalTokens != 65 || *event.InputTokens != 30 || *event.CacheReadTokens != 20 || *event.OutputTokens != 15 {
		t.Fatalf("fork child delta tokens = %+v, want input=30 cache=20 output=15 total=65", event)
	}
}

func TestArchivedZstdEdgeAndErrorCases(t *testing.T) {
	home := t.TempDir()
	archivedDir := filepath.Join(home, ".codex", "archived_sessions")
	if err := os.MkdirAll(archivedDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// 1. 0-byte .jsonl.zst file parses cleanly with 0 events.
	zeroPath := filepath.Join(archivedDir, "zero.jsonl.zst")
	if err := os.WriteFile(zeroPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	resZero, err := New(home).Parse(context.Background(), adapters.Source{Path: zeroPath}, adapters.ParseRequest{MachineID: "machine"})
	if err != nil || len(resZero.Events) != 0 {
		t.Fatalf("zero-byte zstd parse = %+v, err=%v", resZero, err)
	}

	// 2. Valid empty zstd frame parses cleanly with 0 events.
	emptyFramePath := filepath.Join(archivedDir, "empty-frame.jsonl.zst")
	writeZstdFile(t, emptyFramePath, "")
	resEmpty, err := New(home).Parse(context.Background(), adapters.Source{Path: emptyFramePath}, adapters.ParseRequest{MachineID: "machine"})
	if err != nil || len(resEmpty.Events) != 0 {
		t.Fatalf("empty frame zstd parse = %+v, err=%v", resEmpty, err)
	}

	// 3. Corrupt / truncated zstd stream returns an error without panicking.
	corruptPath := filepath.Join(archivedDir, "corrupt.jsonl.zst")
	if err := os.WriteFile(corruptPath, []byte("not a valid zstd stream"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := New(home).Parse(context.Background(), adapters.Source{Path: corruptPath}, adapters.ParseRequest{MachineID: "machine"}); err == nil {
		t.Fatal("corrupt zstd stream unexpectedly succeeded")
	}

	// 4. Context cancellation aborts cleanly.
	canceledPath := filepath.Join(archivedDir, "canceled.jsonl.zst")
	writeZstdFile(t, canceledPath, `{"timestamp":"2026-07-12T12:00:00Z","type":"session_meta","payload":{"id":"s1"}}`+"\n")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := New(home).Parse(ctx, adapters.Source{Path: canceledPath}, adapters.ParseRequest{MachineID: "machine"}); err == nil {
		t.Fatal("canceled context unexpectedly succeeded")
	}

	// 5. Valid .jsonl.zst without trailing newline processes the final record normally.
	noNewlinePath := filepath.Join(archivedDir, "no-trailing-newline.jsonl.zst")
	noNewlineLog := strings.Join([]string{
		`{"timestamp":"2026-07-12T12:00:00Z","type":"session_meta","payload":{"id":"no-nl-sess","model_provider":"openai","cwd":"/private/repos/App"}}`,
		`{"timestamp":"2026-07-12T12:00:01Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":20,"output_tokens":10,"total_tokens":30}}}}`,
	}, "\n") // intentionally no trailing \n
	writeZstdFile(t, noNewlinePath, noNewlineLog)
	resNoNL, err := New(home).Parse(context.Background(), adapters.Source{Path: noNewlinePath}, adapters.ParseRequest{MachineID: "machine"})
	if err != nil {
		t.Fatalf("no-trailing-newline zstd parse error: %v", err)
	}
	if len(resNoNL.Events) != 1 || *resNoNL.Events[0].TotalTokens != 30 || resNoNL.Events[0].SessionID != "no-nl-sess" {
		t.Fatalf("no-trailing-newline zstd events = %+v, want 1 event with 30 tokens", resNoNL.Events)
	}

	// 6. Multi-frame concatenated .jsonl.zst decodes all frames seamlessly.
	multiFramePath := filepath.Join(archivedDir, "multi-frame.jsonl.zst")
	frame1 := encodeZstdBytes(t, `{"timestamp":"2026-07-12T12:00:00Z","type":"session_meta","payload":{"id":"multi-sess","model_provider":"openai"}}`+"\n")
	frame2 := encodeZstdBytes(t, `{"timestamp":"2026-07-12T12:00:01Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":12,"output_tokens":3,"total_tokens":15}}}}`+"\n")
	if err := os.WriteFile(multiFramePath, append(frame1, frame2...), 0o600); err != nil {
		t.Fatal(err)
	}
	resMulti, err := New(home).Parse(context.Background(), adapters.Source{Path: multiFramePath}, adapters.ParseRequest{MachineID: "machine"})
	if err != nil {
		t.Fatalf("multi-frame zstd parse error: %v", err)
	}
	if len(resMulti.Events) != 1 || *resMulti.Events[0].TotalTokens != 15 || resMulti.Events[0].SessionID != "multi-sess" {
		t.Fatalf("multi-frame zstd events = %+v, want 1 event with 15 tokens", resMulti.Events)
	}

	// 7. Truncated second zstd frame after valid line 1 returns an error (never silent partial success).
	truncFramePath := filepath.Join(archivedDir, "truncated-after-line1.jsonl.zst")
	validLine1 := encodeZstdBytes(t, `{"timestamp":"2026-07-12T12:00:00Z","type":"session_meta","payload":{"id":"trunc-sess","model_provider":"openai"}}`+"\n")
	truncatedFrame2 := encodeZstdBytes(t, `{"timestamp":"2026-07-12T12:00:01Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":12,"output_tokens":3,"total_tokens":15}}}}`+"\n")
	if len(truncatedFrame2) > 4 {
		truncatedFrame2 = truncatedFrame2[:len(truncatedFrame2)-4]
	}
	if err := os.WriteFile(truncFramePath, append(validLine1, truncatedFrame2...), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := New(home).Parse(context.Background(), adapters.Source{Path: truncFramePath}, adapters.ParseRequest{MachineID: "machine"}); err == nil {
		t.Fatal("truncated second zstd frame unexpectedly succeeded")
	}

	// 8. Symlink .jsonl.zst is excluded by Discover, and unreadable .jsonl.zst returns permission error on Parse.
	symlinkHome := t.TempDir()
	symlinkArchivedDir := filepath.Join(symlinkHome, ".codex", "archived_sessions")
	if err := os.MkdirAll(symlinkArchivedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	targetFile := filepath.Join(t.TempDir(), "outside.jsonl.zst")
	writeZstdFile(t, targetFile, `{"timestamp":"2026-07-12T12:00:00Z","type":"session_meta","payload":{"id":"sym-sess"}}`+"\n")
	if err := os.Symlink(targetFile, filepath.Join(symlinkArchivedDir, "link.jsonl.zst")); err != nil {
		t.Fatal(err)
	}
	discovered, err := New(symlinkHome).Discover(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(discovered) != 0 {
		t.Fatalf("Discover included symlink .jsonl.zst: %+v", discovered)
	}

	if os.Geteuid() != 0 {
		unreadablePath := filepath.Join(symlinkArchivedDir, "unreadable.jsonl.zst")
		writeZstdFile(t, unreadablePath, `{"timestamp":"2026-07-12T12:00:00Z","type":"session_meta","payload":{"id":"unreadable-sess"}}`+"\n")
		if err := os.Chmod(unreadablePath, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(unreadablePath, 0o600) })
		if _, err := New(symlinkHome).Parse(context.Background(), adapters.Source{Path: unreadablePath}, adapters.ParseRequest{MachineID: "machine"}); err == nil {
			t.Fatal("unreadable .jsonl.zst unexpectedly parsed without error")
		}
	}
}

func TestSimultaneousJSONLAndZstdWithShiftedLinesZeroDoubleCount(t *testing.T) {
	home := t.TempDir()
	activePath := filepath.Join(home, ".codex", "sessions", "2026", "07", "12", "rollout.jsonl")
	if err := os.MkdirAll(filepath.Dir(activePath), 0o755); err != nil {
		t.Fatal(err)
	}
	activeLog := strings.Join([]string{
		`{"timestamp":"2026-07-12T12:00:00Z","type":"session_meta","payload":{"id":"dup-sess","model_provider":"openai","cwd":"/private/repos/App"}}`,
		`{"timestamp":"2026-07-12T12:00:01Z","type":"turn_context","payload":{"model":"gpt-5.6-luna"}}`,
		`{"timestamp":"2026-07-12T12:00:02Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":50,"output_tokens":10,"total_tokens":60}}}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(activePath, []byte(activeLog), 0o600); err != nil {
		t.Fatal(err)
	}

	// Archived copy has an extra benign event line before token_count, shifting its line number from 3 to 4.
	archivedPath := filepath.Join(home, ".codex", "archived_sessions", "rollout.jsonl.zst")
	archivedLog := strings.Join([]string{
		`{"timestamp":"2026-07-12T12:00:00Z","type":"session_meta","payload":{"id":"dup-sess","model_provider":"openai","cwd":"/private/repos/App"}}`,
		`{"timestamp":"2026-07-12T12:00:00.500Z","type":"event_msg","payload":{"type":"agent_reasoning"}}`,
		`{"timestamp":"2026-07-12T12:00:01Z","type":"turn_context","payload":{"model":"gpt-5.6-luna"}}`,
		`{"timestamp":"2026-07-12T12:00:02Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":50,"output_tokens":10,"total_tokens":60}}}}`,
	}, "\n") + "\n"
	writeZstdFile(t, archivedPath, archivedLog)

	adapter := New(home)
	sources, err := adapter.Discover(context.Background())
	if err != nil || len(sources) != 2 {
		t.Fatalf("Discover = %+v, err=%v (want 2)", sources, err)
	}
	var allEvents []usage.Event
	for _, src := range sources {
		res, err := adapter.Parse(context.Background(), src, adapters.ParseRequest{MachineID: "machine"})
		if err != nil {
			t.Fatalf("Parse(%s): %v", src.Path, err)
		}
		allEvents = append(allEvents, res.Events...)
	}
	if len(allEvents) != 2 || allEvents[0].EventID == allEvents[1].EventID {
		t.Fatalf("expected 2 events with shifted line EventIDs, got %+v", allEvents)
	}

	store, err := database.Open(filepath.Join(t.TempDir(), "tokemon.db"), catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	res, err := store.Ingest(context.Background(), allEvents)
	if err != nil {
		t.Fatal(err)
	}
	if res.Accepted != 1 || res.Duplicates != 1 {
		t.Fatalf("Ingest result = %+v, want accepted=1 duplicates=1", res)
	}
	total, err := store.LifetimeTokens(context.Background())
	if err != nil || total != 60 {
		t.Fatalf("LifetimeTokens = %d, err=%v (want 60, zero double-counting)", total, err)
	}
}

func TestParseResolvesGitWorktreeAndFiltersEphemeralProjects(t *testing.T) {
	home := t.TempDir()

	// Real on-disk linked worktree under a non-*-wt directory.
	repoDir := filepath.Join(home, "repos", "Tokemon")
	wtAdmin := filepath.Join(repoDir, ".git", "worktrees", "w4")
	wtDir := filepath.Join(home, "seats", "w4")
	if err := os.MkdirAll(wtAdmin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtAdmin, "commondir"), []byte("../..\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(wtDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtDir, ".git"), []byte("gitdir: "+wtAdmin+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Session log with on-disk worktree CWD and deleted worktree turn CWD.
	sessionRoot := filepath.Join(home, ".codex", "sessions", "2026", "12", "02")
	if err := os.MkdirAll(sessionRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	wtJSON, err := json.Marshal(wtDir)
	if err != nil {
		t.Fatal(err)
	}
	log := strings.Join([]string{
		`{"timestamp":"2026-12-02T12:00:00Z","type":"session_meta","payload":{"id":"wt-session","model_provider":"openai","cwd":` + string(wtJSON) + `}}`,
		`{"timestamp":"2026-12-02T12:00:01Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":100,"output_tokens":20,"total_tokens":120}}}}`,
		`{"timestamp":"2026-12-02T12:00:02Z","type":"turn_context","payload":{"model":"gpt-5.6-luna","cwd":"/home/kchauhan/repos/l3ms-wt/builder-a"}}`,
		`{"timestamp":"2026-12-02T12:00:03Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":150,"output_tokens":30,"total_tokens":180}}}}`,
	}, "\n") + "\n"
	sessionPath := filepath.Join(sessionRoot, "worktree.jsonl")
	if err := os.WriteFile(sessionPath, []byte(log), 0o600); err != nil {
		t.Fatal(err)
	}

	// Thread snapshot DB covering .codex/worktrees, on-disk worktree, and ephemeral scratch.
	dbPath := filepath.Join(home, ".codex", "state_5.sqlite")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE threads (
id TEXT PRIMARY KEY,
created_at_ms INTEGER NOT NULL,
updated_at_ms INTEGER NOT NULL,
model_provider TEXT NOT NULL,
model TEXT,
cwd TEXT NOT NULL,
tokens_used INTEGER NOT NULL DEFAULT 0
)`); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO threads (id, created_at_ms, updated_at_ms, model_provider, model, cwd, tokens_used) VALUES
('t-codex-wt', 1783787474000, 1783787475000, 'openai', 'gpt-5.6', '/Users/kchauhan/.codex/worktrees/9f8a/tokemon', 50),
('t-disk-wt',  1783787476000, 1783787477000, 'openai', 'gpt-5.6', ?, 60),
('t-scratch',  1783787478000, 1783787479000, 'openai', 'gpt-5.6', '/tmp/scratch-2026-10-13-2ab3cc', 70)`, wtDir); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	adapter := New(home)
	sources, err := adapter.Discover(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(sources) != 2 {
		t.Fatalf("sources = %d, want 2", len(sources))
	}

	var sessionEvents, snapshotEvents []usage.Event
	for _, src := range sources {
		res, err := adapter.Parse(context.Background(), src, adapters.ParseRequest{MachineID: "machine"})
		if err != nil {
			t.Fatalf("Parse(%s): %v", src.Path, err)
		}
		if err := usage.ValidateOutboundBatch(res.Events); err != nil {
			t.Fatalf("ValidateOutboundBatch(%s): %v", src.Path, err)
		}
		if src.Path == sessionPath {
			sessionEvents = res.Events
		} else {
			snapshotEvents = res.Events
		}
	}

	if len(sessionEvents) != 2 || sessionEvents[0].Project != "tokemon" || sessionEvents[1].Project != "l3ms" {
		t.Fatalf("session projects = %+v, want [tokemon, l3ms]", sessionEvents)
	}
	wantSnapshots := map[string]string{
		"t-codex-wt": "tokemon",
		"t-disk-wt":  "tokemon",
		"t-scratch":  "",
	}
	if len(snapshotEvents) != len(wantSnapshots) {
		t.Fatalf("snapshot events = %d, want %d", len(snapshotEvents), len(wantSnapshots))
	}
	for _, ev := range snapshotEvents {
		if want, ok := wantSnapshots[ev.SessionID]; !ok || ev.Project != want {
			t.Errorf("snapshot %q project = %q, want %q", ev.SessionID, ev.Project, want)
		}
	}
}

func encodeZstdBytes(t *testing.T, content string) []byte {
	t.Helper()
	var buf strings.Builder
	enc, err := zstd.NewWriter(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := enc.Write([]byte(content)); err != nil {
		enc.Close()
		t.Fatal(err)
	}
	if err := enc.Close(); err != nil {
		t.Fatal(err)
	}
	return []byte(buf.String())
}

func TestParseStructuralUserTurnsAndToolCalls(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(home, ".codex", "sessions", "2026", "12", "01")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}

	// Minimal fixture with only token_count leaves Metadata == nil.
	minimalPath := filepath.Join(root, "minimal.jsonl")
	minimalLog := strings.Join([]string{
		`{"timestamp":"2026-12-01T10:00:00Z","type":"session_meta","payload":{"id":"session-minimal","model_provider":"openai"}}`,
		`{"timestamp":"2026-12-01T10:00:01Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":100,"output_tokens":20,"total_tokens":120}}}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(minimalPath, []byte(minimalLog), 0o600); err != nil {
		t.Fatal(err)
	}

	// Rich rollout with task_started + user_message (no double count), function_call, custom_tool_call, and non-tool response_item.
	richPath := filepath.Join(root, "rich.jsonl")
	poll1 := strings.Join([]string{
		`{"timestamp":"2026-12-01T11:00:00Z","type":"session_meta","payload":{"id":"session-rich","model_provider":"openai"}}`,
		`{"timestamp":"2026-12-01T11:00:01Z","type":"event_msg","payload":{"type":"task_started"}}`,
		`{"timestamp":"2026-12-01T11:00:01Z","type":"event_msg","payload":{"type":"user_message","message":"secret prompt text"}}`,
		`{"timestamp":"2026-12-01T11:00:02Z","type":"response_item","payload":{"type":"reasoning","summary":"secret reasoning"}}`,
		`{"timestamp":"2026-12-01T11:00:03Z","type":"response_item","payload":{"type":"function_call","name":"secret_tool","arguments":"{\"cmd\":\"rm\"}"}}`,
		`{"timestamp":"2026-12-01T11:00:04Z","type":"response_item","payload":{"type":"custom_tool_call","name":"secret_custom","input":"secret arg"}}`,
		`{"timestamp":"2026-12-01T11:00:05Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":200,"output_tokens":40,"total_tokens":240}}}}`,
		// Start a second turn and tool call before poll 1 ends, prior to the next token_count.
		`{"timestamp":"2026-12-01T11:00:06Z","type":"event_msg","payload":{"type":"task_started"}}`,
		`{"timestamp":"2026-12-01T11:00:07Z","type":"response_item","payload":{"type":"function_call","name":"secret_tool_2","arguments":"{}"}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(richPath, []byte(poll1), 0o600); err != nil {
		t.Fatal(err)
	}

	adapter := New(home)
	minRes, err := adapter.Parse(context.Background(), adapters.Source{Path: minimalPath}, adapters.ParseRequest{MachineID: "machine"})
	if err != nil || len(minRes.Events) != 1 {
		t.Fatalf("minimal parse = %+v, err %v", minRes, err)
	}
	if minRes.Events[0].Metadata != nil {
		t.Fatalf("minimal event metadata = %+v, want nil", minRes.Events[0].Metadata)
	}

	first, err := adapter.Parse(context.Background(), adapters.Source{Path: richPath}, adapters.ParseRequest{MachineID: "machine"})
	if err != nil || len(first.Events) != 1 {
		t.Fatalf("rich first parse = %+v, err %v", first, err)
	}
	ev1 := first.Events[0]
	if ev1.Metadata == nil || ev1.Metadata["tokemon_user_turns"] != 1 || ev1.Metadata["tokemon_tool_calls"] != 2 {
		t.Fatalf("ev1 metadata = %+v, want tokemon_user_turns=1 tokemon_tool_calls=2", ev1.Metadata)
	}
	if err := ev1.Validate(); err != nil {
		t.Fatalf("ev1 Validate: %v", err)
	}
	if err := usage.ValidateOutbound(ev1); err != nil {
		t.Fatalf("ev1 ValidateOutbound: %v", err)
	}
	encoded, err := json.Marshal(ev1)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"secret prompt", "secret reasoning", "secret_tool", "secret_custom", "secret arg"} {
		if strings.Contains(string(encoded), forbidden) {
			t.Fatalf("ev1 leaked %q: %s", forbidden, encoded)
		}
	}

	// Poll 2 appends user_message (must NOT double-count because sawTaskStarted persisted),
	// one more custom_tool_call, and the second token_count.
	poll2 := poll1 + strings.Join([]string{
		`{"timestamp":"2026-12-01T11:00:08Z","type":"event_msg","payload":{"type":"user_message","message":"second turn secret"}}`,
		`{"timestamp":"2026-12-01T11:00:09Z","type":"response_item","payload":{"type":"custom_tool_call","name":"secret_custom_2"}}`,
		`{"timestamp":"2026-12-01T11:00:10Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":350,"output_tokens":70,"total_tokens":420}}}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(richPath, []byte(poll2), 0o600); err != nil {
		t.Fatal(err)
	}
	second, err := adapter.Parse(context.Background(), adapters.Source{Path: richPath}, adapters.ParseRequest{MachineID: "machine", Cursor: first.Cursor})
	if err != nil || len(second.Events) != 1 {
		t.Fatalf("rich second parse = %+v, err %v", second, err)
	}
	ev2 := second.Events[0]
	if ev2.Metadata == nil || ev2.Metadata["tokemon_user_turns"] != 1 || ev2.Metadata["tokemon_tool_calls"] != 2 {
		t.Fatalf("ev2 metadata = %+v, want tokemon_user_turns=1 tokemon_tool_calls=2", ev2.Metadata)
	}
	if err := ev2.Validate(); err != nil {
		t.Fatalf("ev2 Validate: %v", err)
	}
	if err := usage.ValidateOutbound(ev2); err != nil {
		t.Fatalf("ev2 ValidateOutbound: %v", err)
	}
}
