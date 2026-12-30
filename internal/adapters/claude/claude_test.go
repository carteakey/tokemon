package claude

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/tokemon/tokemon/internal/adapters"
	"github.com/tokemon/tokemon/internal/usage"
)

func TestParseAssistantUsageWithoutConversationContent(t *testing.T) {
	home := t.TempDir()
	transcriptDir := filepath.Join(home, ".claude", "projects", "encoded-project")
	if err := os.MkdirAll(transcriptDir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(transcriptDir, "session-123.jsonl")
	content := strings.Join([]string{
		`{"type":"user","timestamp":"2026-07-12T12:00:00Z","message":{"role":"user","content":"do not export this prompt /private/repo"}}`,
		`{"type":"assistant","timestamp":"2026-07-12T12:00:01Z","sessionId":"session-123","message":{"model":"claude-opus-4","content":"do not export this response","usage":{"input_tokens":10,"output_tokens":20,"cache_read_input_tokens":30,"cache_creation_input_tokens":40}}}`,
		`{"type":"system","subtype":"turn_duration","timestamp":"2026-07-12T12:00:02Z","sessionId":"session-123","durationMs":1234}`,
	}, "\n") + "\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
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
	if event.TotalTokens == nil || *event.TotalTokens != 100 || event.TokenAccuracy != usage.AccuracyDerived {
		t.Fatalf("unexpected total: %+v", event)
	}
	if event.DurationMS == nil || *event.DurationMS != 1234 {
		t.Fatalf("unexpected duration: %+v", event)
	}
	if event.Model != "claude-opus-4" || event.Provider != "anthropic" || event.SessionID != "session-123" {
		t.Fatalf("unexpected identity: %+v", event)
	}
	if event.Source.Identity == "" || strings.Contains(event.Source.Identity, "encoded-project") || strings.Contains(event.Source.Identity, home) {
		t.Fatalf("source identity leaked a local path: %+v", event.Source)
	}
	serialized, err := json.Marshal(event)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(serialized), "do not export") || strings.Contains(string(serialized), "/private/repo") {
		t.Fatalf("conversation content leaked into event: %s", serialized)
	}
	if err := event.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestParseLargeClaudeRecordWithinBound(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, ".claude", "projects", "project", "session.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	privateContent := strings.Repeat("private conversation content", 100000)
	line := `{"type":"assistant","timestamp":"2026-07-12T12:00:01Z","sessionId":"session","message":{"model":"claude-sonnet","content":"` + privateContent + `","usage":{"input_tokens":10,"output_tokens":20}}}` + "\n"
	if len(line) <= adapters.MaxRecordBytes || len(line) >= maxRecordBytes {
		t.Fatalf("fixture size = %d, want between default and Claude bounds", len(line))
	}
	if err := os.WriteFile(path, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	result, err := New(home).Parse(context.Background(), adapters.Source{Path: path}, adapters.ParseRequest{MachineID: "machine"})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Events) != 1 || result.Events[0].InputTokens == nil || *result.Events[0].InputTokens != 10 || result.Events[0].OutputTokens == nil || *result.Events[0].OutputTokens != 20 {
		t.Fatalf("large record usage = %+v", result.Events)
	}
	payload, err := json.Marshal(result.Events[0])
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(payload), "private conversation content") {
		t.Fatal("conversation content leaked into usage event")
	}
}

func TestNormalizedPayloadIsExactAndMetadataOnly(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, ".claude", "projects", "private-project", "session.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	content := strings.Join([]string{
		`{"type":"assistant","timestamp":"2026-07-12T12:00:01Z","sessionId":"session-123","cwd":"/private/repo","slug":"private title","message":{"model":"claude-sonnet-4","content":"private response","usage":{"input_tokens":10,"output_tokens":20,"cache_read_input_tokens":30,"cache_creation_input_tokens":40}}}`,
		`{"type":"system","subtype":"turn_duration","timestamp":"2026-07-12T12:00:02Z","sessionId":"session-123","durationMs":1234}`,
	}, "\n") + "\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	result, err := New(home).Parse(context.Background(), adapters.Source{Path: path}, adapters.ParseRequest{MachineID: "machine"})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Events) != 1 {
		t.Fatalf("events = %d, want 1", len(result.Events))
	}
	payload, err := json.Marshal(result.Events[0])
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"schema_version":"1","event_id":"sha256:18ff56ed97210f57f21a30ce17b70bd266d25b66b52f13bf6f9c6ed26ef90ecf","timestamp":"2026-07-12T12:00:01Z","machine_id":"machine","session_id":"session-123","project":"repo","provider":"anthropic","model":"claude-sonnet-4","tool":"claude-code","input_tokens":10,"output_tokens":20,"cache_read_tokens":30,"cache_write_tokens":40,"reasoning_tokens":null,"total_tokens":100,"duration_ms":1234,"cost":null,"currency":"USD","token_accuracy":"derived","source":{"adapter":"claude-code","adapter_version":"0.4.0","identity":"sha256:51e816557d9eccffd61d80ae073d8208c3a0b2b46332013f8cbb292ad8f9d7c1","offset":1}}`
	if string(payload) != want {
		t.Fatalf("payload mismatch\n got: %s\nwant: %s", payload, want)
	}
}

func TestParseUnknownCacheFieldsDoesNotInventTotal(t *testing.T) {
	home := t.TempDir()
	transcriptDir := filepath.Join(home, ".claude", "projects", "project")
	if err := os.MkdirAll(transcriptDir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(transcriptDir, "session.jsonl")
	line := `{"type":"assistant","timestamp":"2026-07-12T12:00:01Z","message":{"model":"claude-sonnet","usage":{"input_tokens":10,"output_tokens":20}}}` + "\n"
	if err := os.WriteFile(path, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	result, err := New(home).Parse(context.Background(), adapters.Source{Path: path}, adapters.ParseRequest{MachineID: "machine"})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Events) != 1 || result.Events[0].TotalTokens != nil || result.Events[0].TokenAccuracy != usage.AccuracyUnknown {
		t.Fatalf("unknown fields were silently converted: %+v", result.Events)
	}
}

func TestFallbackSessionIDHashesFilenameAndRemainsStable(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, ".claude", "projects", "project", "private title.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	line := `{"type":"assistant","timestamp":"2026-07-12T12:00:01Z","message":{"model":"claude-sonnet","usage":{"input_tokens":10,"output_tokens":20}}}` + "\n"
	if err := os.WriteFile(path, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	adapter := New(home)
	first, err := adapter.Parse(context.Background(), adapters.Source{Path: path}, adapters.ParseRequest{MachineID: "machine"})
	if err != nil || len(first.Events) != 1 {
		t.Fatalf("first parse = %+v, error: %v", first, err)
	}
	second, err := adapter.Parse(context.Background(), adapters.Source{Path: path}, adapters.ParseRequest{MachineID: "machine"})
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

func TestParseUsesCommittedCursorForAppendedRecords(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, ".claude", "projects", "project", "session.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	first := `{"type":"assistant","timestamp":"2026-07-12T12:00:01Z","sessionId":"session-123","message":{"model":"claude-sonnet","usage":{"input_tokens":10,"output_tokens":20,"cache_read_input_tokens":30,"cache_creation_input_tokens":40}}}` + "\n"
	second := `{"type":"assistant","timestamp":"2026-07-12T12:00:02Z","sessionId":"session-123","message":{"model":"claude-sonnet","usage":{"input_tokens":11,"output_tokens":21,"cache_read_input_tokens":31,"cache_creation_input_tokens":41}}}` + "\n"
	if err := os.WriteFile(path, []byte(first), 0o600); err != nil {
		t.Fatal(err)
	}
	adapter := New(home)
	source := adapters.Source{Path: path}
	initial, err := adapter.Parse(context.Background(), source, adapters.ParseRequest{MachineID: "machine"})
	if err != nil {
		t.Fatal(err)
	}
	if len(initial.Events) != 1 || initial.Cursor.Offset != int64(len(first)) || initial.Cursor.Line != 1 {
		t.Fatalf("unexpected initial parse: %+v", initial)
	}
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(second); err != nil {
		file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	incremental, err := adapter.Parse(context.Background(), source, adapters.ParseRequest{MachineID: "machine", Cursor: initial.Cursor})
	if err != nil {
		t.Fatal(err)
	}
	full, err := adapter.Parse(context.Background(), source, adapters.ParseRequest{MachineID: "machine"})
	if err != nil {
		t.Fatal(err)
	}
	if len(incremental.Events) != 1 || len(full.Events) != 2 || incremental.Events[0].EventID != full.Events[1].EventID {
		t.Fatalf("cursor changed event identity: incremental=%+v full=%+v", incremental.Events, full.Events)
	}
}

func TestParseLeavesIncompleteFinalRecordForRetry(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, ".claude", "projects", "project", "session.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	complete := `{"type":"assistant","timestamp":"2026-07-12T12:00:01Z","sessionId":"session-123","message":{"model":"claude-sonnet","usage":{"input_tokens":10,"output_tokens":20,"cache_read_input_tokens":30,"cache_creation_input_tokens":40}}}` + "\n"
	partial := `{"type":"assistant","timestamp":"2026-07-12T12:00:02Z","sessionId":"session-123","message":{"model":"claude-sonnet","usage":{"input_tokens":11`
	if err := os.WriteFile(path, []byte(complete+partial), 0o600); err != nil {
		t.Fatal(err)
	}
	adapter := New(home)
	result, err := adapter.Parse(context.Background(), adapters.Source{Path: path}, adapters.ParseRequest{MachineID: "machine"})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Events) != 1 || result.Cursor.Offset != int64(len(complete)) {
		t.Fatalf("incomplete record advanced cursor: %+v", result)
	}
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(`,"output_tokens":21,"cache_read_input_tokens":31,"cache_creation_input_tokens":41}}}` + "\n"); err != nil {
		file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	retry, err := adapter.Parse(context.Background(), adapters.Source{Path: path}, adapters.ParseRequest{MachineID: "machine", Cursor: result.Cursor})
	if err != nil {
		t.Fatal(err)
	}
	if len(retry.Events) != 1 {
		t.Fatalf("completed record was not retried: %+v", retry.Events)
	}
}

func TestParseReplaysPreviousLineForLateDurationMetadata(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, ".claude", "projects", "project", "session.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	assistant := `{"type":"assistant","timestamp":"2026-07-12T12:00:01Z","sessionId":"session-123","message":{"model":"claude-sonnet","usage":{"input_tokens":10,"output_tokens":20,"cache_read_input_tokens":30,"cache_creation_input_tokens":40}}}` + "\n"
	if err := os.WriteFile(path, []byte(assistant), 0o600); err != nil {
		t.Fatal(err)
	}
	adapter := New(home)
	initial, err := adapter.Parse(context.Background(), adapters.Source{Path: path}, adapters.ParseRequest{MachineID: "machine"})
	if err != nil {
		t.Fatal(err)
	}
	if len(initial.Events) != 1 || initial.Events[0].DurationMS != nil {
		t.Fatalf("unexpected initial parse: %+v", initial)
	}
	duration := `{"type":"system","subtype":"turn_duration","timestamp":"2026-07-12T12:00:02Z","sessionId":"session-123","durationMs":1234}` + "\n"
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(duration); err != nil {
		file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	updated, err := adapter.Parse(context.Background(), adapters.Source{Path: path}, adapters.ParseRequest{MachineID: "machine", Cursor: initial.Cursor})
	if err != nil {
		t.Fatal(err)
	}
	if len(updated.Events) != 1 || updated.Events[0].DurationMS == nil || *updated.Events[0].DurationMS != 1234 {
		t.Fatalf("late duration was not attached: %+v", updated)
	}
	if updated.Events[0].EventID != initial.Events[0].EventID {
		t.Fatalf("late duration changed event ID: initial=%q updated=%q", initial.Events[0].EventID, updated.Events[0].EventID)
	}
}

// Project labels come from the transcript's cwd field, normalized like every
// other adapter. Transcripts without a cwd fall back to the last dash-segment
// of the encoded projects folder — a privacy-safe hint that never exposes the
// full encoded path — or to empty (Unknown project).
func TestClaudeProjectLabelPrefersCWDFallsBackToFolderSegment(t *testing.T) {
	cases := []struct {
		name       string
		cwd        string
		sourcePath string
		want       string
	}{
		{"cwd basename", "/Users/alice/repos/18-dawns", "/home/user/.claude/projects/-Users-alice-repos-18-dawns/session.jsonl", "18-dawns"},
		{"cwd wins over folder", "/Users/alice/repos/other", "/home/user/.claude/projects/-Users-alice-repos-18-dawns/session.jsonl", "other"},
		{"folder last dash-segment", "", "/home/user/.claude/projects/-Users-alice-repos-18-dawns/session.jsonl", "dawns"},
		{"folder last dash-segment only", "", "/home/user/.claude/projects/encoded-project/session.jsonl", "project"},
		{"dash-free folder", "", "/home/user/.claude/projects/MyProject/session.jsonl", "myproject"},
		{"degenerate folder", "", "/home/user/.claude/projects/-/session.jsonl", ""},
	}
	for _, tc := range cases {
		if got := claudeProjectLabel(tc.cwd, tc.sourcePath); got != tc.want {
			t.Errorf("%s: claudeProjectLabel(%q, %q) = %q, want %q", tc.name, tc.cwd, tc.sourcePath, got, tc.want)
		}
	}
}

func TestClaudeProjectLabelResolvesWorktreesAndFiltersEphemeral(t *testing.T) {
	root := t.TempDir()
	repoDir := filepath.Join(root, "repos", "Orcherd")
	wtAdmin := filepath.Join(repoDir, ".git", "worktrees", "neon1")
	wtDir := filepath.Join(root, "seats", "neon1")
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

	cases := []struct {
		name       string
		cwd        string
		sourcePath string
		want       string
	}{
		{"on-disk linked worktree cwd", wtDir, "/home/user/.claude/projects/-seats-neon1/session.jsonl", "orcherd"},
		{"deleted wt cwd", "/home/kchauhan/repos/l3ms-wt/builder-a", "/home/user/.claude/projects/-home-kchauhan-repos-l3ms-wt-builder-a/session.jsonl", "l3ms"},
		{"encoded wt fallback", "", "/home/user/.claude/projects/-home-kchauhan-repos-l3ms-wt-builder-a/session.jsonl", "l3ms"},
		{"encoded orcherd wt fallback", "", "/home/user/.claude/projects/-home-kchauhan-repos-orcherd-wt-neon-review/session.jsonl", "orcherd"},
		{"encoded cartebase wt fallback", "", "/home/user/.claude/projects/-home-kchauhan-repos-cartebase-wt-agent-trajectories/session.jsonl", "cartebase"},
		{"encoded dot-worktrees fallback", "", "/home/user/.claude/projects/-Users-kchauhan-repos-tokemon--worktrees-slice-1/session.jsonl", "tokemon"},
		{"encoded codex worktrees fallback", "", "/home/user/.claude/projects/-Users-kchauhan--codex-worktrees-9f8a-tokemon/session.jsonl", "tokemon"},
		{"encoded orcherd worktrees fallback", "", "/home/user/.claude/projects/-Users-kchauhan--orcherd-worktrees-tokemon-w4/session.jsonl", "tokemon"},
		{"ephemeral cwd does not fall back to folder", "/Users/kchauhan/draft-1f04e47d-073b-43d1-af53-5a6accb97a25", "/home/user/.claude/projects/-Users-kchauhan-draft-1f04e47d-073b-43d1-af53-5a6accb97a25/session.jsonl", ""},
		{"ephemeral encoded draft fallback", "", "/home/user/.claude/projects/-Users-kchauhan-draft-1f04e47d-073b-43d1-af53-5a6accb97a25/session.jsonl", ""},
		{"ephemeral encoded scratch fallback", "", "/home/user/.claude/projects/-tmp-scratch-2026-10-13-2ab3cc/session.jsonl", ""},
		{"ephemeral encoded https fallback", "", "/home/user/.claude/projects/-Users-kchauhan-https-luna-amazon-ca-claims-home/session.jsonl", ""},
	}
	for _, tc := range cases {
		if got := claudeProjectLabel(tc.cwd, tc.sourcePath); got != tc.want {
			t.Errorf("%s: claudeProjectLabel(%q, %q) = %q, want %q", tc.name, tc.cwd, tc.sourcePath, got, tc.want)
		}
	}
}

// End to end: the label comes from the transcript cwd when present and from
// the folder-segment fallback when the transcript never carries one. In both
// cases every event of the session reports the same project.
func TestParseReportsProjectFromCWDFallsBackToFolder(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, ".claude", "projects", "-Users-alice-repos-18-dawns", "session.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	withCWD := `{"type":"assistant","timestamp":"2026-07-12T12:00:01Z","sessionId":"session-123","cwd":"/Users/alice/repos/18-dawns","message":{"model":"claude-sonnet-4","usage":{"input_tokens":10,"output_tokens":20}}}` + "\n"
	withoutCWD := `{"type":"assistant","timestamp":"2026-07-12T12:00:02Z","sessionId":"session-123","message":{"model":"claude-sonnet-4","usage":{"input_tokens":10,"output_tokens":20}}}` + "\n"
	if err := os.WriteFile(path, []byte(withCWD+withoutCWD), 0o600); err != nil {
		t.Fatal(err)
	}
	result, err := New(home).Parse(context.Background(), adapters.Source{Path: path}, adapters.ParseRequest{MachineID: "machine"})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Events) != 2 {
		t.Fatalf("events = %d, want 2", len(result.Events))
	}
	for index, want := range []string{"18-dawns", "18-dawns"} {
		if result.Events[index].Project != want {
			t.Fatalf("event %d project = %q, want %q", index, result.Events[index].Project, want)
		}
	}
}

func TestParseSeparatesClaudeDesktopEntrypoint(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, ".claude", "projects", "project", "desktop.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	lines := strings.Join([]string{
		`{"type":"assistant","timestamp":"2026-07-12T12:00:01Z","sessionId":"s1","entrypoint":"claude-desktop","message":{"model":"claude-sonnet-4","usage":{"input_tokens":10,"output_tokens":20}}}`,
		`{"type":"assistant","timestamp":"2026-07-12T12:00:02Z","sessionId":"s1","entrypoint":" CLAUDE-DESKTOP ","message":{"model":"claude-sonnet-4","usage":{"input_tokens":10,"output_tokens":20}}}`,
		`{"type":"assistant","timestamp":"2026-07-12T12:00:03Z","sessionId":"s1","entrypoint":"cli","message":{"model":"claude-sonnet-4","usage":{"input_tokens":10,"output_tokens":20}}}`,
		`{"type":"assistant","timestamp":"2026-07-12T12:00:04Z","sessionId":"s1","message":{"model":"claude-sonnet-4","usage":{"input_tokens":10,"output_tokens":20}}}`,
		`{"type":"assistant","timestamp":"2026-07-12T12:00:05Z","sessionId":"s1","entrypoint":"/Users/alice/claude-desktop","message":{"model":"claude-sonnet-4","usage":{"input_tokens":10,"output_tokens":20}}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(path, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}

	result, err := New(home).Parse(context.Background(), adapters.Source{Path: path}, adapters.ParseRequest{MachineID: "machine"})
	if err != nil {
		t.Fatal(err)
	}
	wantTools := []string{"claude-desktop", "claude-desktop", "claude-code", "claude-code", "claude-code"}
	if len(result.Events) != len(wantTools) {
		t.Fatalf("events = %d, want %d", len(result.Events), len(wantTools))
	}
	for i, wantTool := range wantTools {
		event := result.Events[i]
		if event.Tool != wantTool {
			t.Fatalf("event %d tool = %q, want %q", i, event.Tool, wantTool)
		}
		if event.Source.Adapter != adapterID {
			t.Fatalf("event %d adapter = %q, want %q", i, event.Source.Adapter, adapterID)
		}
		if err := usage.ValidateOutbound(event); err != nil {
			t.Fatalf("event %d failed ValidateOutbound: %v", i, err)
		}
	}
}

func TestParsePartialCacheCreationTiers(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, ".claude", "projects", "project", "partial-cache.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	lines := strings.Join([]string{
		`{"type":"assistant","timestamp":"2026-07-12T12:00:01Z","sessionId":"s-5m","message":{"model":"claude-sonnet-4","usage":{"input_tokens":10,"output_tokens":20,"cache_read_input_tokens":30,"cache_creation":{"ephemeral_5m_input_tokens":40}}}}`,
		`{"type":"assistant","timestamp":"2026-07-12T12:00:02Z","sessionId":"s-1h","message":{"model":"claude-sonnet-4","usage":{"input_tokens":10,"output_tokens":20,"cache_read_input_tokens":30,"cache_creation":{"ephemeral_1h_input_tokens":50}}}}`,
		`{"type":"assistant","timestamp":"2026-07-12T12:00:03Z","sessionId":"s-both","message":{"model":"claude-sonnet-4","usage":{"input_tokens":10,"output_tokens":20,"cache_read_input_tokens":30,"cache_creation":{"ephemeral_5m_input_tokens":40,"ephemeral_1h_input_tokens":50}}}}`,
		`{"type":"assistant","timestamp":"2026-07-12T12:00:04Z","sessionId":"s-neither","message":{"model":"claude-sonnet-4","usage":{"input_tokens":10,"output_tokens":20,"cache_read_input_tokens":30,"cache_creation":{}}}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(path, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}

	result, err := New(home).Parse(context.Background(), adapters.Source{Path: path}, adapters.ParseRequest{MachineID: "machine"})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Events) != 4 {
		t.Fatalf("events = %d, want 4", len(result.Events))
	}

	// 5m only -> cache_write=40, total=100, derived
	e0 := result.Events[0]
	if e0.CacheWriteTokens == nil || *e0.CacheWriteTokens != 40 || e0.TotalTokens == nil || *e0.TotalTokens != 100 || e0.TokenAccuracy != usage.AccuracyDerived {
		t.Fatalf("5m-only event = %+v, want cacheWrite=40 total=100 derived", e0)
	}
	// 1h only -> cache_write=50, total=110, derived
	e1 := result.Events[1]
	if e1.CacheWriteTokens == nil || *e1.CacheWriteTokens != 50 || e1.TotalTokens == nil || *e1.TotalTokens != 110 || e1.TokenAccuracy != usage.AccuracyDerived {
		t.Fatalf("1h-only event = %+v, want cacheWrite=50 total=110 derived", e1)
	}
	if e0.CacheWrite1hTokens != nil || e1.CacheWrite1hTokens == nil || *e1.CacheWrite1hTokens != 50 {
		t.Fatalf("one-hour writes = %v and %v, want unknown and 50", e0.CacheWrite1hTokens, e1.CacheWrite1hTokens)
	}
	// both -> cache_write=90, total=150, derived
	e2 := result.Events[2]
	if e2.CacheWriteTokens == nil || *e2.CacheWriteTokens != 90 || e2.TotalTokens == nil || *e2.TotalTokens != 150 || e2.TokenAccuracy != usage.AccuracyDerived {
		t.Fatalf("both-tiers event = %+v, want cacheWrite=90 total=150 derived", e2)
	}
	if e2.CacheWrite1hTokens == nil || *e2.CacheWrite1hTokens != 50 {
		t.Fatalf("one-hour writes = %v, want 50", e2.CacheWrite1hTokens)
	}
	// neither -> cache_write=nil, total=nil, unknown
	e3 := result.Events[3]
	if e3.CacheWriteTokens != nil || e3.TotalTokens != nil || e3.TokenAccuracy != usage.AccuracyUnknown {
		t.Fatalf("neither-tier event = %+v, want cacheWrite=nil total=nil unknown", e3)
	}
}

func TestParseStructuralUserTurnsToolCallsAndDurationReplay(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, ".claude", "projects", "project", "structural.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	poll1 := strings.Join([]string{
		// Ignored user records (isMeta, isSidechain, pure tool_result)
		`{"type":"user","isMeta":true,"timestamp":"2026-12-01T10:00:00Z","sessionId":"s-struct","message":{"role":"user","content":"secret meta prompt"}}`,
		`{"type":"user","isSidechain":true,"timestamp":"2026-12-01T10:00:00Z","sessionId":"s-struct","message":{"role":"user","content":"secret sidechain prompt"}}`,
		// Real human prompt (string) + assistant with 2 tool_use blocks
		`{"type":"user","timestamp":"2026-12-01T10:00:01Z","sessionId":"s-struct","message":{"role":"user","content":"secret human prompt 1"}}`,
		`{"type":"assistant","timestamp":"2026-12-01T10:00:02Z","sessionId":"s-struct","message":{"model":"claude-sonnet-4","content":[{"type":"text","text":"secret thought"},{"type":"tool_use","id":"t1","name":"secret_bash","input":{"cmd":"ls"}},{"type":"tool_use","id":"t2","name":"secret_read","input":{"path":"/secret/file"}}],"usage":{"input_tokens":10,"output_tokens":20,"cache_read_input_tokens":30,"cache_creation_input_tokens":40}}}`,
		// Tool result user message must NOT count as a human turn
		`{"type":"user","timestamp":"2026-12-01T10:00:03Z","sessionId":"s-struct","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"secret tool output"}]}}`,
		`{"type":"assistant","timestamp":"2026-12-01T10:00:04Z","sessionId":"s-struct","message":{"model":"claude-sonnet-4","content":[{"type":"tool_use","id":"t3","name":"secret_grep","input":{}}],"usage":{"input_tokens":15,"output_tokens":25,"cache_read_input_tokens":35,"cache_creation_input_tokens":45}}}`,
		// Follow-up human prompt using array content with a text block + tool_result
		`{"type":"user","timestamp":"2026-12-01T10:00:05Z","sessionId":"s-struct","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t3","content":"ok"},{"type":"text","text":"secret follow up"}]}}`,
		`{"type":"assistant","timestamp":"2026-12-01T10:00:06Z","sessionId":"s-struct","message":{"model":"claude-sonnet-4","content":[{"type":"text","text":"secret final reply"}],"usage":{"input_tokens":20,"output_tokens":30,"cache_read_input_tokens":40,"cache_creation_input_tokens":50}}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(path, []byte(poll1), 0o600); err != nil {
		t.Fatal(err)
	}

	adapter := New(home)
	res1, err := adapter.Parse(context.Background(), adapters.Source{Path: path}, adapters.ParseRequest{MachineID: "machine"})
	if err != nil || len(res1.Events) != 3 {
		t.Fatalf("res1 = %+v, err %v", res1, err)
	}
	// Event 0: user_turns=1, tool_calls=2
	if res1.Events[0].Metadata == nil || res1.Events[0].Metadata["tokemon_user_turns"] != 1 || res1.Events[0].Metadata["tokemon_tool_calls"] != 2 {
		t.Fatalf("event 0 metadata = %+v, want user_turns=1 tool_calls=2", res1.Events[0].Metadata)
	}
	// Event 1: only tool_calls=1 (tool_result user turn was NOT counted)
	if res1.Events[1].Metadata == nil || res1.Events[1].Metadata["tokemon_tool_calls"] != 1 {
		t.Fatalf("event 1 metadata = %+v, want tool_calls=1", res1.Events[1].Metadata)
	}
	if _, hasTurns := res1.Events[1].Metadata["tokemon_user_turns"]; hasTurns {
		t.Fatalf("event 1 unexpectedly counted tool_result as user turn: %+v", res1.Events[1].Metadata)
	}
	// Event 2: follow-up user_turns=1, no tool_calls
	if res1.Events[2].Metadata == nil || res1.Events[2].Metadata["tokemon_user_turns"] != 1 {
		t.Fatalf("event 2 metadata = %+v, want user_turns=1", res1.Events[2].Metadata)
	}
	if _, hasTools := res1.Events[2].Metadata["tokemon_tool_calls"]; hasTools {
		t.Fatalf("event 2 unexpectedly has tool_calls: %+v", res1.Events[2].Metadata)
	}
	for i, ev := range res1.Events {
		if err := ev.Validate(); err != nil {
			t.Fatalf("event %d Validate: %v", i, err)
		}
		if err := usage.ValidateOutbound(ev); err != nil {
			t.Fatalf("event %d ValidateOutbound: %v", i, err)
		}
		encoded, err := json.Marshal(ev)
		if err != nil {
			t.Fatal(err)
		}
		for _, forbidden := range []string{"secret", "bash", "grep", "/secret/file"} {
			if strings.Contains(string(encoded), forbidden) {
				t.Fatalf("event %d leaked %q: %s", i, forbidden, encoded)
			}
		}
	}

	// Appending turn_duration replays the last assistant line and must NOT drop tokemon_user_turns.
	duration := `{"type":"system","subtype":"turn_duration","timestamp":"2026-12-01T10:00:07Z","sessionId":"s-struct","durationMs":4321}` + "\n"
	if err := os.WriteFile(path, []byte(poll1+duration), 0o600); err != nil {
		t.Fatal(err)
	}
	res2, err := adapter.Parse(context.Background(), adapters.Source{Path: path}, adapters.ParseRequest{MachineID: "machine", Cursor: res1.Cursor})
	if err != nil || len(res2.Events) != 1 {
		t.Fatalf("res2 replay = %+v, err %v", res2, err)
	}
	if res2.Events[0].DurationMS == nil || *res2.Events[0].DurationMS != 4321 {
		t.Fatalf("replayed event missing duration: %+v", res2.Events[0])
	}
	if res2.Events[0].Metadata == nil || res2.Events[0].Metadata["tokemon_user_turns"] != 1 {
		t.Fatalf("replayed event dropped metadata: %+v", res2.Events[0].Metadata)
	}
}

func TestParseSkipsOversizedRecordAndKeepsTheRest(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, ".claude", "projects", "project", "session.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	assistant := func(id string) string {
		return `{"type":"assistant","uuid":"` + id + `","timestamp":"2026-12-22T12:00:01Z","sessionId":"session","message":{"id":"` + id + `","model":"claude-sonnet","usage":{"input_tokens":10,"output_tokens":20}}}` + "\n"
	}
	blob := `{"type":"api-request-blob","data":"` + strings.Repeat("x", maxRecordBytes+100_000) + `"}`
	write := func(content string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	parse := func(cursor adapters.Cursor) adapters.ParseResult {
		t.Helper()
		result, err := New(home).Parse(context.Background(), adapters.Source{Path: path}, adapters.ParseRequest{MachineID: "machine", Cursor: cursor})
		if err != nil {
			t.Fatal(err)
		}
		return result
	}

	complete := assistant("a") + blob + "\n" + assistant("b")
	write(complete)
	result := parse(adapters.Cursor{})
	if len(result.Events) != 2 || result.Cursor.Offset != int64(len(complete)) || result.Cursor.Line != 3 {
		t.Fatalf("events = %d cursor = %+v, want both usage records and the full file", len(result.Events), result.Cursor)
	}

	// A blob still being written is retried from its start on the next poll.
	write(assistant("a") + blob)
	result = parse(adapters.Cursor{})
	if len(result.Events) != 1 || result.Cursor.Offset != int64(len(assistant("a"))) || result.Cursor.Line != 1 {
		t.Fatalf("partial blob: events = %d cursor = %+v", len(result.Events), result.Cursor)
	}
}

// Claude Code repeats a message's usage on every content-block row. The
// message must count once however the polls split its rows.
func TestParseRereadsLogsSavedByAnOlderVersion(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, ".claude", "projects", "p", "s1.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	row := `{"type":"assistant","timestamp":"2026-12-24T10:00:01Z","sessionId":"s1","message":{"id":"m1","model":"claude-opus-5-6","usage":{"input_tokens":1,"output_tokens":2,"cache_read_input_tokens":3,"cache_creation_input_tokens":4,"cache_creation":{"ephemeral_1h_input_tokens":4}}}}` + "\n"
	if err := os.WriteFile(path, []byte(row), 0o600); err != nil {
		t.Fatal(err)
	}
	adapter := New(home)
	parse := func(cursor adapters.Cursor) adapters.ParseResult {
		t.Helper()
		result, err := adapter.Parse(context.Background(), adapters.Source{Path: path}, adapters.ParseRequest{MachineID: "m", Cursor: cursor})
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	first := parse(adapters.Cursor{})
	if len(first.Events) != 1 {
		t.Fatalf("events = %d, want 1", len(first.Events))
	}
	if again := parse(first.Cursor); len(again.Events) != 0 {
		t.Fatalf("current cursor re-read %d events, want 0", len(again.Events))
	}
	for _, state := range []string{"", `{"version":1,"last_line":1}`} {
		old := first.Cursor
		old.State = state
		if got := parse(old); !reflect.DeepEqual(got.Events, first.Events) {
			t.Errorf("state %q re-read %+v, want the same event", state, got.Events)
		}
	}
}

func TestParseCountsEachMessageOnce(t *testing.T) {
	assistant := func(second int, id string, output int, content string) string {
		return fmt.Sprintf(`{"type":"assistant","timestamp":"2026-12-24T10:00:%02dZ","sessionId":"s1","message":{"id":%q,"model":"claude-opus-5-6","content":[%s],"usage":{"input_tokens":1,"output_tokens":%d,"cache_read_input_tokens":10,"cache_creation_input_tokens":2}}}`, second, id, content, output)
	}
	const tool, text = `{"type":"tool_use","name":"x"}`, `{"type":"text","text":"hi"}`
	rows := []string{
		`{"type":"user","sessionId":"s1","message":{"content":"go"}}`,
		assistant(1, "msg_1", 50, text),
		assistant(2, "msg_1", 100, tool),
		`{"type":"user","sessionId":"s1","message":{"content":[{"type":"tool_result"}]}}`,
		assistant(3, "msg_1", 100, tool),
		`{"type":"system","subtype":"turn_duration","sessionId":"s1","durationMs":900}`,
		assistant(4, "msg_2", 7, text),
	}

	parse := func(t *testing.T, splits ...int) map[string]usage.Event {
		t.Helper()
		home := t.TempDir()
		path := filepath.Join(home, ".claude", "projects", "p", "s1.jsonl")
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		adapter := New(home)
		stored := map[string]usage.Event{}
		var cursor adapters.Cursor
		for _, end := range append(splits, len(rows)) {
			if err := os.WriteFile(path, []byte(strings.Join(rows[:end], "\n")+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			result, err := adapter.Parse(context.Background(), adapters.Source{Path: path}, adapters.ParseRequest{MachineID: "m", Cursor: cursor})
			if err != nil {
				t.Fatal(err)
			}
			for _, event := range result.Events {
				stored[event.EventID] = event // the hub refreshes a repeated ID
			}
			cursor = result.Cursor
		}
		return stored
	}

	want := parse(t)
	if len(want) != 2 {
		t.Fatalf("events = %d, want one per message", len(want))
	}
	firstRow := usage.DeterministicID("m", adapterID, New("/h").sourceIdentity("/h/.claude/projects/p/s1.jsonl"), 2, "2026-12-24T10:00:01Z", "s1")
	event, ok := want[firstRow]
	if !ok {
		t.Fatal("the message must keep its first row's event ID, which hubs already store")
	}
	if *event.OutputTokens != 100 || *event.TotalTokens != 113 {
		t.Fatalf("output = %d, total = %d, want the message's final usage", *event.OutputTokens, *event.TotalTokens)
	}
	if event.DurationMS == nil || *event.DurationMS != 900 {
		t.Fatalf("duration = %v, want 900", event.DurationMS)
	}
	if !reflect.DeepEqual(event.Metadata, structuralMetadata(1, 2)) {
		t.Fatalf("metadata = %v, want 1 user turn and 2 tool calls", event.Metadata)
	}

	for first := 1; first < len(rows); first++ {
		for second := first; second < len(rows); second++ {
			if got := parse(t, first, second); !reflect.DeepEqual(got, want) {
				t.Errorf("polls ending at rows %d and %d stored %+v, want %+v", first, second, got, want)
			}
		}
	}
}
