package database

import (
	"context"
	"math"
	"path/filepath"
	"testing"
	"time"

	"github.com/tokemon/tokemon/internal/catalog"
	"github.com/tokemon/tokemon/internal/usage"
)

// An agent that re-reads old transcripts re-sends events the hub already has,
// now with their one-hour cache writes.
func TestRereadClaudeEventIsRepricedAndKeepsItsAccount(t *testing.T) {
	ctx := context.Background()
	cat := catalog.MustNew(map[string]catalog.Model{"opus": {
		Provider: "anthropic", DisplayName: "Opus", Aliases: []string{"opus"},
		Pricing: catalog.Pricing{Currency: "USD", Mode: "standard", VerifiedAt: "2026-12-29", Source: "https://example.com/pricing",
			InputPricePerMillion: usage.Float64(4), OutputPricePerMillion: usage.Float64(20), CacheReadPricePerMillion: usage.Float64(0.2),
			CacheWritePricePerMillion: usage.Float64(5), CacheWrite1hPricePerMillion: usage.Float64(8)},
	}})
	path := filepath.Join(t.TempDir(), "hub.db")
	store, err := Open(path, cat)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	event := usage.Event{
		SchemaVersion: usage.SchemaVersion, EventID: usage.DeterministicID("m", "claude-code", "x", 1, at.Format(time.RFC3339Nano), "s"),
		Timestamp: at, MachineID: "m", SessionID: "s", AccountKey: "anthropic-old", Provider: "anthropic", Model: "opus", Tool: "claude-code",
		InputTokens: usage.Int64(0), OutputTokens: usage.Int64(0), CacheReadTokens: usage.Int64(0),
		CacheWriteTokens: usage.Int64(1_000_000), TotalTokens: usage.Int64(1_000_000), Currency: "USD",
		TokenAccuracy: usage.AccuracyDerived, Source: usage.Source{Adapter: "claude-code", AdapterVersion: "0.3.0"},
	}
	if _, err := store.Ingest(ctx, []usage.Event{event}); err != nil {
		t.Fatal(err)
	}
	// Take the database back to v14, before the column existed.
	for _, statement := range []string{`ALTER TABLE usage_events DROP COLUMN cache_write_1h_tokens`, `PRAGMA user_version = 14`} {
		if _, err := store.db.ExecContext(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = Open(path, cat)
	if err != nil {
		t.Fatalf("migrate v14: %v", err)
	}
	defer store.Close()

	check := func(when string, wantCost float64, want1h *int64) {
		t.Helper()
		events, err := store.Events(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(events) != 1 {
			t.Fatalf("%s: events = %d, want 1", when, len(events))
		}
		got := events[0]
		if got.Cost == nil || math.Abs(*got.Cost-wantCost) > 1e-9 {
			t.Errorf("%s: cost = %v, want %v", when, got.Cost, wantCost)
		}
		if (got.CacheWrite1hTokens == nil) != (want1h == nil) || want1h != nil && *got.CacheWrite1hTokens != *want1h {
			t.Errorf("%s: one-hour writes = %v, want %v", when, got.CacheWrite1hTokens, want1h)
		}
		if got.AccountKey != "anthropic-old" {
			t.Errorf("%s: account = %q, want the one recorded at the time", when, got.AccountKey)
		}
	}
	check("before", 5, nil)

	event.CacheWrite1hTokens = usage.Int64(1_000_000)
	event.AccountKey = "anthropic-new"
	if _, err := store.Ingest(ctx, []usage.Event{event}); err != nil {
		t.Fatal(err)
	}
	check("after", 8, usage.Int64(1_000_000))
}
