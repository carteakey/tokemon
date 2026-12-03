package codex

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tokemon/tokemon/internal/adapters"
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
