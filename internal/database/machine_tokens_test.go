package database

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tokemon/tokemon/internal/catalog"
)

func openMachineTokenTestStore(t *testing.T) *Store {
	t.Helper()
	store, err := Open(t.TempDir()+"/tokemon.db", catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	return store
}

func TestCreateMachineTokenStoresOnlyHash(t *testing.T) {
	ctx := context.Background()
	store := openMachineTokenTestStore(t)

	token, plaintext, err := store.CreateMachineToken(ctx, "Laptop", "laptop-1")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(plaintext, MachineTokenPrefix) || len(plaintext) != len(MachineTokenPrefix)+64 {
		t.Fatalf("plaintext token shape = %q", plaintext)
	}
	if token.Label != "Laptop" || token.MachineID != "laptop-1" {
		t.Fatalf("token = %+v", token)
	}
	if token.TokenPrefix != plaintext[:machineTokenPrefixLength] {
		t.Fatalf("token_prefix = %q, want prefix of plaintext", token.TokenPrefix)
	}
	if token.CreatedAt == "" || token.LastUsedAt != "" || token.RevokedAt != "" {
		t.Fatalf("token timestamps = %+v", token)
	}

	var storedHash, storedPrefix string
	if err := store.db.QueryRowContext(ctx,
		`SELECT token_hash, token_prefix FROM machine_tokens WHERE id = ?`, token.ID).Scan(&storedHash, &storedPrefix); err != nil {
		t.Fatal(err)
	}
	if storedHash != HashMachineToken(plaintext) {
		t.Fatalf("stored hash = %q, want sha256 of plaintext", storedHash)
	}
	if storedHash == plaintext || strings.Contains(storedHash, plaintext) {
		t.Fatal("plaintext token was stored")
	}
	if storedPrefix != token.TokenPrefix {
		t.Fatalf("stored prefix = %q, want %q", storedPrefix, token.TokenPrefix)
	}

	// A second token never collides and gets an independent secret.
	other, otherPlaintext, err := store.CreateMachineToken(ctx, "Laptop", "laptop-1")
	if err != nil {
		t.Fatal(err)
	}
	if other.ID == token.ID || otherPlaintext == plaintext {
		t.Fatalf("tokens collided: %+v vs %+v", token, other)
	}
}

func TestAuthenticateMachineTokenLifecycle(t *testing.T) {
	ctx := context.Background()
	store := openMachineTokenTestStore(t)

	token, plaintext, err := store.CreateMachineToken(ctx, "Workstation", "ws-1")
	if err != nil {
		t.Fatal(err)
	}

	got, ok, err := store.AuthenticateMachineToken(ctx, plaintext)
	if err != nil || !ok {
		t.Fatalf("authenticate = %+v, %v, err=%v", got, ok, err)
	}
	if got.ID != token.ID || got.LastUsedAt == "" {
		t.Fatalf("authenticated token = %+v, want last_used_at recorded", got)
	}

	for _, candidate := range []string{"", "tkm_deadbeef", plaintext + "x", "secret-global-token"} {
		if _, ok, err := store.AuthenticateMachineToken(ctx, candidate); err != nil || ok {
			t.Fatalf("authenticate(%q) = ok=%v err=%v, want rejection", candidate, ok, err)
		}
	}

	revoked, err := store.RevokeMachineToken(ctx, token.ID)
	if err != nil {
		t.Fatal(err)
	}
	if revoked.RevokedAt == "" || !revoked.Revoked() {
		t.Fatalf("revoked token = %+v", revoked)
	}
	if _, ok, err := store.AuthenticateMachineToken(ctx, plaintext); err != nil || ok {
		t.Fatalf("authenticate revoked = ok=%v err=%v", ok, err)
	}

	// Revocation is idempotent for an already-revoked token.
	again, err := store.RevokeMachineToken(ctx, token.ID)
	if err != nil || again.RevokedAt != revoked.RevokedAt {
		t.Fatalf("second revoke = %+v err=%v", again, err)
	}
	if _, err := store.RevokeMachineToken(ctx, "no-such-token"); err == nil {
		t.Fatal("revoke unknown token succeeded")
	}
}

func TestListMachineTokensAndDefaults(t *testing.T) {
	ctx := context.Background()
	store := openMachineTokenTestStore(t)

	if tokens, err := store.ListMachineTokens(ctx); err != nil || len(tokens) != 0 {
		t.Fatalf("empty list = %+v err=%v", tokens, err)
	}
	first, _, err := store.CreateMachineToken(ctx, "", "only-machine")
	if err != nil {
		t.Fatal(err)
	}
	if first.Label != "only-machine" {
		t.Fatalf("default label = %q, want machine id", first.Label)
	}
	second, _, err := store.CreateMachineToken(ctx, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if second.Label != "New machine" {
		t.Fatalf("default label = %q", second.Label)
	}

	tokens, err := store.ListMachineTokens(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(tokens) != 2 || tokens[0].ID != second.ID || tokens[1].ID != first.ID {
		t.Fatalf("list order = %+v, want newest first", tokens)
	}
}

func TestCreateMachineTokenValidation(t *testing.T) {
	ctx := context.Background()
	store := openMachineTokenTestStore(t)

	if _, _, err := store.CreateMachineToken(ctx, strings.Repeat("x", machineTokenLabelMaxLength+1), ""); err == nil {
		t.Fatal("overlong label accepted")
	}
	if _, _, err := store.CreateMachineToken(ctx, "ok", strings.Repeat("x", machineTokenMachineIDMaxLength+1)); err == nil {
		t.Fatal("overlong machine_id accepted")
	}
	if _, _, err := store.CreateMachineToken(ctx, "ok", "has space"); err == nil {
		t.Fatal("machine_id with whitespace accepted")
	}
}

func TestMachineTokensSchemaV11AndMigrationFromV10(t *testing.T) {
	ctx := context.Background()

	fresh := openMachineTokenTestStore(t)
	ver, err := schemaVersion(ctx, fresh.db)
	if err != nil || ver != databaseSchemaVersion {
		t.Fatalf("fresh schemaVersion = %d err=%v, want %d", ver, err, databaseSchemaVersion)
	}
	var table string
	if err := fresh.db.QueryRowContext(ctx,
		`SELECT name FROM sqlite_master WHERE type = 'table' AND name = 'machine_tokens'`).Scan(&table); err != nil {
		t.Fatalf("machine_tokens table missing: %v", err)
	}
	fresh.Close()

	// A v10 database gains the table (and only the table) on open.
	path := filepath.Join(t.TempDir(), "tokemon.db")
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`CREATE TABLE sentinel (value TEXT); INSERT INTO sentinel VALUES ('preserved'); PRAGMA user_version = 10;`); err != nil {
		raw.Close()
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}
	store, err := Open(path, catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ver, err = schemaVersion(ctx, store.db)
	if err != nil || ver != databaseSchemaVersion {
		t.Fatalf("migrated schemaVersion = %d err=%v, want %d", ver, err, databaseSchemaVersion)
	}
	var value string
	if err := store.db.QueryRowContext(ctx, `SELECT value FROM sentinel`).Scan(&value); err != nil || value != "preserved" {
		t.Fatalf("sentinel = %q err=%v", value, err)
	}
	if _, _, err := store.CreateMachineToken(ctx, "After migration", ""); err != nil {
		t.Fatalf("create after v10 migration: %v", err)
	}
}
