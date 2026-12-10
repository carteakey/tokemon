package database

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/tokemon/tokemon/internal/catalog"
	"github.com/tokemon/tokemon/internal/quota"
	"github.com/tokemon/tokemon/internal/usage"
)

const quotaBenchEventCount = 120_000

// seedQuotaBenchDB populates a production-shaped SQLite database with 120k
// usage events spread across the current quota period so QuotaStatus and
// /analytics benchmarks exercise realistic scan and aggregation cost.
func seedQuotaBenchDB(tb testing.TB, dbPath string, now time.Time) {
	tb.Helper()
	store, err := OpenWithLocation(dbPath, catalog.Empty(), time.UTC)
	if err != nil {
		tb.Fatalf("init bench db: %v", err)
	}
	if err := store.Close(); err != nil {
		tb.Fatalf("close init bench db: %v", err)
	}

	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		tb.Fatalf("open bench sqlite: %v", err)
	}
	defer db.Close()

	start, end := quota.PeriodFor(now, 1, time.UTC)
	span := now.Sub(start)
	if span < 24*time.Hour {
		span = 24 * time.Hour
		if start.Add(span).After(end) {
			span = end.Sub(start)
		}
	}

	tx, err := db.Begin()
	if err != nil {
		tb.Fatalf("begin seed tx: %v", err)
	}
	defer tx.Rollback()

	nowStr := now.UTC().Format(time.RFC3339)
	for _, m := range []string{"bench-mac-1", "bench-mac-2", "bench-mac-3"} {
		if _, err := tx.Exec(`INSERT OR IGNORE INTO machines (id, name, first_seen_at, last_seen_at) VALUES (?, ?, ?, ?)`, m, m, nowStr, nowStr); err != nil {
			tb.Fatalf("seed machine %s: %v", m, err)
		}
	}

	stmt, err := tx.Prepare(`INSERT INTO usage_events (
event_id, timestamp, machine_id, project, account_key, provider, raw_model, canonical_model, tool,
input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, reasoning_tokens,
total_tokens, cost, cost_estimated, currency, session_id, duration_ms, token_accuracy,
adapter, adapter_version
) VALUES (?, ?, ?, ?, '', ?, ?, ?, ?, ?, ?, 0, 0, 0, ?, ?, 0, 'USD', ?, 1200, 'reported', ?, '1')`)
	if err != nil {
		tb.Fatalf("prepare seed insert: %v", err)
	}
	defer stmt.Close()

	type modelRow struct {
		provider string
		model    string
		tool     string
		adapter  string
	}
	models := []modelRow{
		{"openai", "gpt-5.4", "codex", "codex"},
		{"openai", "gpt-5", "codex", "codex"},
		{"anthropic", "claude-sonnet-4-6", "claude-code", "claude"},
		{"anthropic", "claude-opus-4-6", "claude-code", "claude"},
		{"google", "gemini-2.5-pro", "antigravity", "antigravity"},
	}
	machines := []string{"bench-mac-1", "bench-mac-2", "bench-mac-3"}
	projects := []string{"tokemon", "aidar", "lytte", "alvidaa"}

	for i := 0; i < quotaBenchEventCount; i++ {
		ts := start.Add(time.Duration(i) * span / quotaBenchEventCount)
		if !ts.Before(end) {
			ts = end.Add(-time.Second)
		}
		m := models[i%len(models)]
		machine := machines[i%len(machines)]
		project := projects[i%len(projects)]
		inputTok := int64(400 + (i%10)*50)
		outputTok := int64(200 + (i%5)*40)
		totalTok := inputTok + outputTok
		cost := float64(totalTok) * 0.000004
		sessionID := fmt.Sprintf("bench-sess-%04d", i%1000)
		if _, err := stmt.Exec(
			fmt.Sprintf("bench-ev-%06d", i),
			ts.UTC().Format("2006-01-02T15:04:05Z"),
			machine,
			project,
			m.provider,
			m.model,
			m.model,
			m.tool,
			inputTok,
			outputTok,
			totalTok,
			cost,
			sessionID,
			m.adapter,
		); err != nil {
			tb.Fatalf("insert bench event %d: %v", i, err)
		}
	}

	if err := tx.Commit(); err != nil {
		tb.Fatalf("commit seed tx: %v", err)
	}
}

func quotaBenchConfigs() (one []quota.Quota, three []quota.Quota) {
	one = []quota.Quota{
		{
			Provider: "openai",
			Label:    "OpenAI monthly",
			ResetDay: 1,
			Budget: quota.Budget{
				TokensPerMonth: usage.Int64(500_000_000),
				CostPerMonth:   usage.Float64(500),
			},
		},
	}
	three = []quota.Quota{
		{
			Provider: "openai",
			Model:    "gpt-5.4",
			Label:    "GPT-5.4",
			ResetDay: 1,
			Budget: quota.Budget{
				TokensPerMonth: usage.Int64(200_000_000),
			},
		},
		{
			Provider: "anthropic",
			Label:    "Anthropic",
			ResetDay: 1,
			Budget: quota.Budget{
				CostPerMonth: usage.Float64(300),
			},
		},
		{
			Label:    "All usage",
			ResetDay: 1,
			Budget: quota.Budget{
				TokensPerMonth: usage.Int64(1_000_000_000),
				CostPerMonth:   usage.Float64(1000),
			},
		},
	}
	return one, three
}

// BenchmarkQuotaStatus measures cold vs warm Store.QuotaStatus across 1 and 3
// configured quotas on a 120k-event current-period fixture.
func BenchmarkQuotaStatus(b *testing.B) {
	now := time.Now().UTC()
	dbPath := filepath.Join(b.TempDir(), "quota-bench.db")
	seedQuotaBenchDB(b, dbPath, now)

	oneQuota, threeQuotas := quotaBenchConfigs()
	cases := []struct {
		name   string
		quotas []quota.Quota
	}{
		{name: "1-quota", quotas: oneQuota},
		{name: "3-quotas", quotas: threeQuotas},
	}

	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			store, err := OpenWithLocation(dbPath, catalog.Empty(), time.UTC, tc.quotas...)
			if err != nil {
				b.Fatalf("open bench store: %v", err)
			}
			defer store.Close()

			ctx := context.Background()
			if _, err := store.Quotas(ctx); err != nil {
				b.Fatalf("load quotas: %v", err)
			}

			b.Run("cold", func(b *testing.B) {
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					b.StopTimer()
					store.quotaMu.Lock()
					store.quotaCache = nil
					store.quotaMu.Unlock()
					b.StartTimer()

					statuses := store.QuotaStatus(ctx, now)
					if len(statuses) != len(tc.quotas) || statuses[0].TokensUsed == 0 {
						b.Fatalf("unexpected cold statuses: %+v", statuses)
					}
				}
			})

			b.Run("warm", func(b *testing.B) {
				warm := store.QuotaStatus(ctx, now)
				if len(warm) != len(tc.quotas) || warm[0].TokensUsed == 0 {
					b.Fatalf("unexpected warmup statuses: %+v", warm)
				}
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					statuses := store.QuotaStatus(ctx, now)
					if len(statuses) != len(tc.quotas) {
						b.Fatalf("unexpected warm statuses len: %d", len(statuses))
					}
				}
			})
		})
	}
}
