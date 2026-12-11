package transcripts

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func openTestStore(t *testing.T) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "tokemon-transcripts.db")
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store, path
}

func sampleBatch() Batch {
	at := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	return Batch{
		Sessions: []Session{{
			SessionID: "ses-test-1", MachineID: "machine", Provider: "provider",
			Model: "model", Tool: "codex", Project: "tokemon", ProjectPath: "/repos/tokemon",
			StartedAt: at,
		}},
		Messages: []Message{
			{MessageID: "m1", SessionID: "ses-test-1", Role: "user", Content: "please refactor the zebra module", Seq: 1, CreatedAt: at},
			{MessageID: "m2", SessionID: "ses-test-1", Role: "assistant", Content: "done. internal note: OPENAI_API_KEY=sk-liveSecretValue99 was rotated", Seq: 2, CreatedAt: at},
		},
	}
}

func TestStoreIngestRedactsAndSearches(t *testing.T) {
	store, _ := openTestStore(t)
	ctx := context.Background()
	result, err := store.IngestBatch(ctx, sampleBatch())
	if err != nil {
		t.Fatal(err)
	}
	if result.AcceptedSessions != 1 || result.AcceptedMessages != 2 || result.Duplicates != 0 {
		t.Fatalf("result = %+v, want 1 session / 2 messages / 0 duplicates", result)
	}
	if result.Redactions != 1 {
		t.Fatalf("redactions = %d, want 1", result.Redactions)
	}
	// The pinned modernc.org/sqlite build does ship FTS5 (verified here);
	// if a future driver bump drops it, this fails loudly instead of
	// silently degrading search to LIKE.
	if !store.HasFTS() {
		t.Fatal("FTS5 table unavailable in modernc.org/sqlite build; search falls back to LIKE")
	}

	detail, err := store.GetSession(ctx, "ses-test-1")
	if err != nil {
		t.Fatal(err)
	}
	if detail.Project != "tokemon" || len(detail.Messages) != 2 {
		t.Fatalf("detail = %+v", detail)
	}
	joined := detail.Messages[0].Content + "\n" + detail.Messages[1].Content
	if strings.Contains(joined, "sk-liveSecretValue99") {
		t.Fatalf("secret stored unredacted: %q", joined)
	}
	if !strings.Contains(joined, Redacted) || !strings.Contains(joined, "zebra") {
		t.Fatalf("stored content = %q, want redaction marker and normal text", joined)
	}

	hits, err := store.Search(ctx, "zebra", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || hits[0].MessageID != "m1" || hits[0].SessionID != "ses-test-1" {
		t.Fatalf("search hits = %+v, want the zebra message", hits)
	}
	secretHits, err := store.Search(ctx, "sk-liveSecretValue99", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(secretHits) != 0 {
		t.Fatalf("redacted secret still searchable: %+v", secretHits)
	}
	if _, err := store.GetSession(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing session error = %v, want ErrNotFound", err)
	}
}

func TestStoreIngestIsIdempotent(t *testing.T) {
	store, _ := openTestStore(t)
	ctx := context.Background()
	if _, err := store.IngestBatch(ctx, sampleBatch()); err != nil {
		t.Fatal(err)
	}
	result, err := store.IngestBatch(ctx, sampleBatch())
	if err != nil {
		t.Fatal(err)
	}
	if result.AcceptedMessages != 0 || result.Duplicates != 2 {
		t.Fatalf("re-ingest result = %+v, want 0 accepted / 2 duplicates", result)
	}
	detail, err := store.GetSession(ctx, "ses-test-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(detail.Messages) != 2 {
		t.Fatalf("messages after duplicate ingest = %d, want 2", len(detail.Messages))
	}
}

func TestStoreRejectsUnknownSessionAndBadInput(t *testing.T) {
	store, _ := openTestStore(t)
	ctx := context.Background()
	orphan := Batch{Messages: []Message{{MessageID: "m1", SessionID: "nope", Role: "user", Content: "hi"}}}
	if _, err := store.IngestBatch(ctx, orphan); !errors.Is(err, ErrValidation) {
		t.Fatalf("orphan message error = %v, want ErrValidation", err)
	}
	bad := sampleBatch()
	bad.Sessions[0].SessionID = " "
	if _, err := store.IngestBatch(ctx, bad); !errors.Is(err, ErrValidation) {
		t.Fatalf("empty session error = %v, want ErrValidation", err)
	}
	if _, err := store.Search(ctx, "  ", 5); !errors.Is(err, ErrValidation) {
		t.Fatalf("empty search error = %v, want ErrValidation", err)
	}
}

func TestStoreDatabaseIsSeparateFileWithOnlyVaultTables(t *testing.T) {
	store, path := openTestStore(t)
	ctx := context.Background()
	if _, err := store.IngestBatch(ctx, sampleBatch()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("vault file missing: %v", err)
	}
	if filepath.Base(path) == "tokemon.db" {
		t.Fatalf("vault path must not be the telemetry database name: %s", path)
	}
	// The vault holds redacted content only, even on disk (main file; WAL
	// content is covered by the same redaction-before-write path).
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "sk-liveSecretValue99") {
		t.Fatal("raw vault file contains the unredacted secret")
	}
}

func TestSamePath(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "tokemon-transcripts.db")
	b := filepath.Join(dir, "tokemon.db")
	if !SamePath(a, a) {
		t.Fatal("identical paths must match")
	}
	if SamePath(a, b) {
		t.Fatal("distinct paths must not match")
	}
	if SamePath("", a) || SamePath(":memory:", ":memory:") {
		t.Fatal("empty/memory paths must never match a file path")
	}
	rel, err := filepath.Rel(mustwd(t), a)
	if err == nil && !SamePath(a, filepath.Join(mustwd(t), rel)) {
		t.Fatal("relative and absolute spellings of one file must match")
	}
	if err := ValidateDistinctPaths(b, a); err != nil {
		t.Fatalf("distinct paths rejected: %v", err)
	}
	if err := ValidateDistinctPaths(a, a); !errors.Is(err, ErrValidation) {
		t.Fatalf("overlapping paths error = %v, want ErrValidation", err)
	}
	if err := ValidateDistinctPaths(b, ""); !errors.Is(err, ErrValidation) {
		t.Fatalf("empty transcripts path error = %v, want ErrValidation", err)
	}
}

func mustwd(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	return wd
}

func TestFilterAllowDeny(t *testing.T) {
	session := Session{Project: "tokemon", ProjectPath: "/Users/k/repos/tokemon"}
	if !(Filter{}).AllowedSession(session) {
		t.Fatal("empty filter must allow")
	}
	if (Filter{DenyProjects: []string{"tokemon"}}).AllowedSession(session) {
		t.Fatal("denied project must not pass")
	}
	if (Filter{DenyPaths: []string{"/Users/k/repos/*"}}).AllowedSession(session) {
		t.Fatal("denied path glob must not pass")
	}
	if !(Filter{AllowProjects: []string{"tokemon"}}).AllowedSession(session) {
		t.Fatal("allowlisted project must pass")
	}
	if (Filter{AllowProjects: []string{"other"}}).AllowedSession(session) {
		t.Fatal("non-allowlisted project must fail when allowlist is set")
	}
	if !(Filter{DenyProjects: []string{"other"}, AllowPaths: []string{"/Users/k/repos"}}).AllowedSession(session) {
		t.Fatal("allowlisted path prefix must pass when not denied")
	}
	// Deny wins over allow.
	if (Filter{DenyProjects: []string{"tokemon"}, AllowProjects: []string{"tokemon"}}).AllowedSession(session) {
		t.Fatal("deny must win over allow")
	}
}
