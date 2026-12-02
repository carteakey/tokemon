package antigravity

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tokemon/tokemon/internal/adapters"
	"github.com/tokemon/tokemon/internal/usage"
	_ "modernc.org/sqlite"
)

func TestHashGoogleAccountEmailValidationAndPrivacy(t *testing.T) {
	a1 := hashGoogleAccountEmail("Alice.Primary@gmail.com")
	a2 := hashGoogleAccountEmail("  alice.primary@gmail.com  ")
	b1 := hashGoogleAccountEmail("bob.secondary@gmail.com")

	if a1 == "" || a1 != a2 {
		t.Fatalf("expected deterministic normalized hash, got %q vs %q", a1, a2)
	}
	if a1 == b1 {
		t.Fatalf("expected distinct hashes for distinct accounts, both = %q", a1)
	}
	if !strings.HasPrefix(a1, "google-") || len(a1) != len("google-")+8 {
		t.Fatalf("unexpected account key shape: %q", a1)
	}
	if strings.ContainsAny(a1, "@/.\\ ") {
		t.Fatalf("account key leaked forbidden characters: %q", a1)
	}

	// Interleaved or malformed log text must be rejected.
	for _, bad := range []string{
		"",
		"not-an-email",
		"user@gmai1128 08:38:39",
		"user@@gmail.com",
		"user@localhost",
		"user@domain..com",
		"user@domain.123",
	} {
		if got := hashGoogleAccountEmail(bad); got != "" {
			t.Errorf("hashGoogleAccountEmail(%q) = %q, want empty", bad, got)
		}
	}
}

func TestAccountTimelineSwitchesAndFallback(t *testing.T) {
	home := t.TempDir()
	cliDir := filepath.Join(home, ".gemini", "antigravity-cli")
	logDir := filepath.Join(cliDir, "log")
	convDir := filepath.Join(cliDir, "conversations")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(convDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Corrupted interleaved log should be skipped cleanly.
	if err := os.WriteFile(filepath.Join(logDir, "cli-20261125_080000.log"), []byte(
		"I1125 08:00:01.000 100 server_oauth.go:221] applyAuthResult: email=corrupt@gmaiI1125 08:00:01 keyring.go:64]\n",
	), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(logDir, "cli-20261125_090000.log"), []byte(
		"I1125 09:00:01.000 100 server_oauth.go:221] applyAuthResult: email=primary@example.com, authMethod=consumer, quotaProject=\n",
	), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(logDir, "cli-20261126_003000.log"), []byte(
		"I1126 00:30:01.000 100 server_oauth.go:221] applyAuthResult: email=secondary@example.com, authMethod=consumer, quotaProject=\n",
	), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(logDir, "cli-20261126_130000.log"), []byte(
		"I1126 13:00:01.000 100 server_oauth.go:221] applyAuthResult: email=primary@example.com, authMethod=consumer, quotaProject=\n",
	), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cliDir, "antigravity-oauth-token"), []byte(
		`{"token":"secret-token","auth_method":"consumer","id_token_email":"primary@example.com"}`,
	), 0o600); err != nil {
		t.Fatal(err)
	}

	tPrimary := time.Date(2026, 11, 25, 10, 0, 0, 0, time.Local).UTC()
	tSecondary := time.Date(2026, 11, 26, 4, 0, 0, 0, time.Local).UTC()
	tBack := time.Date(2026, 11, 26, 15, 0, 0, 0, time.Local).UTC()

	dbPath := filepath.Join(convDir, "conv-acct-switch.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE gen_metadata (idx INTEGER PRIMARY KEY, data BLOB, size INTEGER NOT NULL DEFAULT 0);
CREATE TABLE trajectory_metadata_blob (id TEXT PRIMARY KEY, data BLOB);`); err != nil {
		t.Fatal(err)
	}
	makeRec := func(model string, inTok, outTok uint64, ts time.Time) []byte {
		stats := message(varintField(1, inTok), varintField(2, outTok))
		timestamp := message(varintField(1, uint64(ts.Unix())), varintField(2, 0))
		gen := message(bytesField(4, stats), bytesField(9, bytesField(4, timestamp)), bytesField(19, []byte(model)))
		return message(bytesField(1, gen))
	}
	records := [][]byte{
		makeRec("gemini-4-carbon", 100, 50, tPrimary),
		makeRec("gemini-4-carbon", 200, 80, tSecondary),
		makeRec("gemini-4-carbon", 300, 90, tBack),
		makeRec("claude-opus-5-5", 100, 40, tSecondary),
	}
	for i, rec := range records {
		if _, err := db.Exec(`INSERT INTO gen_metadata(idx, data, size) VALUES(?, ?, ?)`, i, rec, len(rec)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`INSERT INTO trajectory_metadata_blob(id, data) VALUES('main', ?)`, fixtureTrajectoryMetadata()); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	adapter := New(home)
	res, err := adapter.Parse(context.Background(), adapters.Source{Path: dbPath}, adapters.ParseRequest{MachineID: "m1"})
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	if len(res.Events) != 4 {
		t.Fatalf("events = %d, want 4", len(res.Events))
	}

	wantPrimary := hashGoogleAccountEmail("primary@example.com")
	wantSecondary := hashGoogleAccountEmail("secondary@example.com")
	if res.Events[0].AccountKey != wantPrimary {
		t.Errorf("event 0 AccountKey = %q, want %q", res.Events[0].AccountKey, wantPrimary)
	}
	if res.Events[1].AccountKey != wantSecondary {
		t.Errorf("event 1 AccountKey = %q, want %q", res.Events[1].AccountKey, wantSecondary)
	}
	if res.Events[2].AccountKey != wantPrimary {
		t.Errorf("event 2 AccountKey = %q, want %q", res.Events[2].AccountKey, wantPrimary)
	}
	if res.Events[3].AccountKey != "" {
		t.Errorf("non-google event AccountKey = %q, want empty", res.Events[3].AccountKey)
	}
	for _, ev := range res.Events {
		if err := usage.ValidateOutbound(ev); err != nil {
			t.Errorf("ValidateOutbound failed for %+v: %v", ev, err)
		}
		if strings.Contains(ev.AccountKey, "@") || strings.Contains(ev.AccountKey, "example.com") {
			t.Errorf("raw email leaked in AccountKey: %q", ev.AccountKey)
		}
	}
}
