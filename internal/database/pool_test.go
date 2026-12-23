package database

import (
	"context"
	"testing"
	"time"

	"github.com/tokemon/tokemon/internal/usage"
)

// Page loads must never need a second connection while holding an open result
// set: with a bounded pool, enough concurrent renders then wait on each other
// until the request deadline. One connection makes that mistake deterministic.
func TestReadsNeverNestPoolConnections(t *testing.T) {
	store := openCompletionTestStore(t)
	if store.readDB == nil {
		t.Fatal("test store has no read pool")
	}
	now := time.Now().UTC()
	if _, err := store.Ingest(context.Background(), []usage.Event{{
		SchemaVersion: usage.SchemaVersion, EventID: "pool-1", Timestamp: now, MachineID: "m1", Provider: "openai", Model: "gpt", Tool: "codex",
		SessionID: "s1", AccountKey: "openai-1", TotalTokens: usage.Int64(10), TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: "test", AdapterVersion: "1"},
	}}); err != nil {
		t.Fatal(err)
	}
	used := 20.0
	if _, err := store.IngestRateLimits(context.Background(), []usage.RateLimitSample{{
		SampleID: "pool-rl", ObservedAt: now, MachineID: "m1", Provider: "openai", AccountKey: "openai-1", Tool: "codex", LimitID: "codex",
		PrimaryWindowMinutes: 300, PrimaryUsedPercent: &used, Source: "test",
	}}); err != nil {
		t.Fatal(err)
	}
	store.readDB.SetMaxOpenConns(1)
	query := AnalyticsQuery{Period: "30d"}
	for name, read := range map[string]func(context.Context) error{
		"overview":          func(ctx context.Context) error { _, err := store.Overview(ctx); return err },
		"analytics":         func(ctx context.Context) error { _, err := store.Analytics(ctx, query); return err },
		"insights":          func(ctx context.Context) error { _, err := store.Insights(ctx, query); return err },
		"available limits":  func(ctx context.Context) error { _, err := store.AvailableLimits(ctx, now); return err },
		"detected accounts": func(ctx context.Context) error { _, err := store.ListDetectedAccounts(ctx); return err },
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := read(ctx); err != nil {
				t.Fatal(err)
			}
			if ctx.Err() != nil {
				t.Fatal("read outlived its deadline")
			}
		})
	}
}
