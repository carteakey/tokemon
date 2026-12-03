package claude

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tokemon/tokemon/internal/adapters"
	"github.com/tokemon/tokemon/internal/usage"
)

func TestAdapterEmitsHashedAccountKeyWithoutLeakingEmail(t *testing.T) {
	home := t.TempDir()
	secretEmail := "claude.user@private.example"
	uuid := "acct-uuid-claude-test-1"
	if err := os.WriteFile(filepath.Join(home, ".claude.json"), []byte(`{
		"oauthAccount": {"accountUuid": "`+uuid+`", "emailAddress": "`+secretEmail+`"}
	}`), 0o600); err != nil {
		t.Fatal(err)
	}
	projDir := filepath.Join(home, ".claude", "projects", "-tmp-demo")
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatal(err)
	}
	transcriptPath := filepath.Join(projDir, "sess.jsonl")
	line := `{"type":"assistant","timestamp":"2026-12-01T12:00:00Z","sessionId":"s-1","cwd":"/tmp/demo","message":{"model":"claude-sonnet-4-6","usage":{"input_tokens":100,"output_tokens":50,"cache_read_input_tokens":0,"cache_creation_input_tokens":0}}}` + "\n"
	if err := os.WriteFile(transcriptPath, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}

	adapter := New(home)
	res, err := adapter.Parse(context.Background(), adapters.Source{Path: transcriptPath}, adapters.ParseRequest{MachineID: "m2"})
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(res.Events) != 1 {
		t.Fatalf("events = %d, want 1", len(res.Events))
	}
	wantKey := usage.HashAccountID("anthropic", uuid)
	if res.Events[0].AccountKey != wantKey {
		t.Fatalf("AccountKey = %q, want %q", res.Events[0].AccountKey, wantKey)
	}
	if strings.Contains(res.Events[0].AccountKey, "@") || strings.Contains(res.Events[0].AccountKey, uuid) {
		t.Fatalf("raw secret leaked in AccountKey: %q", res.Events[0].AccountKey)
	}
	if err := usage.ValidateOutbound(res.Events[0]); err != nil {
		t.Fatalf("ValidateOutbound: %v", err)
	}
}
