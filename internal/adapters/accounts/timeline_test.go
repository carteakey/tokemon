package accounts

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tokemon/tokemon/internal/usage"
)

func TestTimelineRecordResolveAndPersist(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "codex-auth-timeline.json")
	tl, err := OpenTimeline(path)
	if err != nil {
		t.Fatalf("OpenTimeline: %v", err)
	}

	t1 := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 12, 26, 10, 5, 0, 0, time.UTC)
	keyA := usage.HashAccountID("openai", "acct-a")
	keyB := usage.HashAccountID("openai", "acct-b")

	if !tl.Record(t1, keyA) {
		t.Fatal("expected first transition to be recorded")
	}
	if tl.Record(t1.Add(time.Minute), keyA) {
		t.Fatal("expected duplicate consecutive key to be skipped")
	}
	if !tl.Record(t2, keyB) {
		t.Fatal("expected second transition to be recorded")
	}

	// Events before timeline start return empty so caller can fall back.
	if got := tl.ResolveAt(t1.Add(-time.Second)); got != "" {
		t.Fatalf("ResolveAt(before start) = %q, want empty", got)
	}
	if got := tl.ResolveAt(t1); got != keyA {
		t.Fatalf("ResolveAt(t1) = %q, want %q", got, keyA)
	}
	if got := tl.ResolveAt(t1.Add(4 * time.Minute)); got != keyA {
		t.Fatalf("ResolveAt(mid) = %q, want %q", got, keyA)
	}
	if got := tl.ResolveAt(t2); got != keyB {
		t.Fatalf("ResolveAt(t2) = %q, want %q", got, keyB)
	}
	if got := tl.ResolveAt(t2.Add(time.Hour)); got != keyB {
		t.Fatalf("ResolveAt(after) = %q, want %q", got, keyB)
	}

	reloaded, err := OpenTimeline(path)
	if err != nil {
		t.Fatalf("OpenTimeline reload: %v", err)
	}
	if got := reloaded.ResolveAt(t1.Add(time.Minute)); got != keyA {
		t.Fatalf("reloaded ResolveAt = %q, want %q", got, keyA)
	}
	if got := reloaded.ResolveAt(t2.Add(time.Minute)); got != keyB {
		t.Fatalf("reloaded ResolveAt = %q, want %q", got, keyB)
	}
}

func TestRunCodexAuthMonitorDetectsSwitch(t *testing.T) {
	home := t.TempDir()
	codexDir := filepath.Join(home, ".codex")
	if err := os.MkdirAll(codexDir, 0o755); err != nil {
		t.Fatal(err)
	}
	authPath := filepath.Join(codexDir, "auth.json")
	writeAuth := func(acctID string) {
		t.Helper()
		payload := `{"auth_mode":"chatgpt","tokens":{"account_id":"` + acctID + `","refresh_token":"rt_secret"}}`
		if err := os.WriteFile(authPath, []byte(payload), 0o600); err != nil {
			t.Fatal(err)
		}
		// Ensure mtime differs even on coarse filesystems.
		future := time.Now().Add(time.Second)
		_ = os.Chtimes(authPath, future, future)
	}

	writeAuth("acct-one")
	tl := NewTimeline(filepath.Join(t.TempDir(), "timeline.json"))
	cache := NewKeyCache()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	switched := make(chan string, 1)
	go RunCodexAuthMonitor(ctx, home, cache, tl, 25*time.Millisecond, func(key string) {
		select {
		case switched <- key:
		default:
		}
	})

	// Wait briefly for initial seed to record acct-one.
	keyOne := usage.HashAccountID("openai", "acct-one")
	keyTwo := usage.HashAccountID("openai", "acct-two")
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if len(tl.Entries()) == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(tl.Entries()) != 1 || tl.Entries()[0].AccountKey != keyOne {
		t.Fatalf("expected initial entry %q, got %+v", keyOne, tl.Entries())
	}

	writeAuth("acct-two")
	select {
	case got := <-switched:
		if got != keyTwo {
			t.Fatalf("switched key = %q, want %q", got, keyTwo)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for switch notification")
	}
	entries := tl.Entries()
	if len(entries) != 2 || entries[1].AccountKey != keyTwo {
		t.Fatalf("expected two entries ending in %q, got %+v", keyTwo, entries)
	}
}
