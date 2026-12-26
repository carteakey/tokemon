package codex

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tokemon/tokemon/internal/adapters"
	"github.com/tokemon/tokemon/internal/adapters/accounts"
	"github.com/tokemon/tokemon/internal/usage"
)

func TestAdapterEmitsHashedAccountKeyWithoutLeakingID(t *testing.T) {
	home := t.TempDir()
	acctID := "org-codex-secret-id-42"
	codexDir := filepath.Join(home, ".codex")
	sessDir := filepath.Join(codexDir, "sessions", "2026", "12", "01")
	if err := os.MkdirAll(sessDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(codexDir, "auth.json"), []byte(`{
		"auth_mode": "chatgpt",
		"tokens": {"account_id": "`+acctID+`", "refresh_token": "rt_secret"}
	}`), 0o600); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(sessDir, "rollout-1.jsonl")
	lines := strings.Join([]string{
		`{"type":"session_meta","timestamp":"2026-12-01T10:00:00Z","payload":{"id":"sess-1","model_provider":"openai","cwd":"/tmp/demo"}}`,
		`{"type":"turn_context","timestamp":"2026-12-01T10:00:01Z","payload":{"model":"gpt-5"}}`,
		`{"type":"event_msg","timestamp":"2026-12-01T10:00:02Z","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":100,"cached_input_tokens":20,"output_tokens":30,"reasoning_output_tokens":5,"total_tokens":130}}}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(logPath, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}

	adapter := New(home)
	res, err := adapter.Parse(context.Background(), adapters.Source{Path: logPath}, adapters.ParseRequest{MachineID: "m1"})
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(res.Events) != 1 {
		t.Fatalf("events = %d, want 1", len(res.Events))
	}
	wantKey := usage.HashAccountID("openai", acctID)
	if res.Events[0].AccountKey != wantKey {
		t.Fatalf("AccountKey = %q, want %q", res.Events[0].AccountKey, wantKey)
	}
	if strings.Contains(res.Events[0].AccountKey, acctID) {
		t.Fatalf("raw account_id leaked: %q", res.Events[0].AccountKey)
	}
	if err := usage.ValidateOutbound(res.Events[0]); err != nil {
		t.Fatalf("ValidateOutbound: %v", err)
	}
}

func TestAdapterUsesTimelineForHistoricalAccountAttribution(t *testing.T) {
	home := t.TempDir()
	codexDir := filepath.Join(home, ".codex")
	sessDir := filepath.Join(codexDir, "sessions", "2026", "12", "26")
	if err := os.MkdirAll(sessDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// auth.json currently points to acct-new, but event 1 happened while acct-old was active.
	if err := os.WriteFile(filepath.Join(codexDir, "auth.json"), []byte(`{
		"auth_mode": "chatgpt",
		"tokens": {"account_id": "acct-new", "refresh_token": "rt_secret"}
	}`), 0o600); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(sessDir, "rollout-switch.jsonl")
	lines := strings.Join([]string{
		`{"type":"session_meta","timestamp":"2026-12-26T10:00:00Z","payload":{"id":"sess-sw","model_provider":"openai","cwd":"/tmp/demo"}}`,
		`{"type":"turn_context","timestamp":"2026-12-26T10:00:01Z","payload":{"model":"gpt-5"}}`,
		`{"type":"event_msg","timestamp":"2026-12-26T10:01:00Z","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":100,"cached_input_tokens":0,"output_tokens":10,"reasoning_output_tokens":0,"total_tokens":110}}}}`,
		`{"type":"event_msg","timestamp":"2026-12-26T10:06:00Z","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":200,"cached_input_tokens":0,"output_tokens":20,"reasoning_output_tokens":0,"total_tokens":220}}}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(logPath, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}

	tl := accounts.NewTimeline("")
	oldKey := usage.HashAccountID("openai", "acct-old")
	newKey := usage.HashAccountID("openai", "acct-new")
	tl.Record(time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC), oldKey)
	tl.Record(time.Date(2026, 12, 26, 10, 5, 0, 0, time.UTC), newKey)

	adapter := New(home).WithAccountTimeline(tl)
	res, err := adapter.Parse(context.Background(), adapters.Source{Path: logPath}, adapters.ParseRequest{MachineID: "m1"})
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(res.Events) != 2 {
		t.Fatalf("events = %d, want 2", len(res.Events))
	}
	if res.Events[0].AccountKey != oldKey {
		t.Fatalf("event[0].AccountKey = %q, want %q", res.Events[0].AccountKey, oldKey)
	}
	if res.Events[1].AccountKey != newKey {
		t.Fatalf("event[1].AccountKey = %q, want %q", res.Events[1].AccountKey, newKey)
	}
}
