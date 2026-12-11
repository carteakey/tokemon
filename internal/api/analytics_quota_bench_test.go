package api

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/tokemon/tokemon/internal/catalog"
	"github.com/tokemon/tokemon/internal/database"
	"github.com/tokemon/tokemon/internal/quota"
	"github.com/tokemon/tokemon/internal/usage"
)

const apiQuotaBenchEventCount = 120_000

func seedAPIQuotaBenchDB(b *testing.B, dbPath string, now time.Time) {
	b.Helper()
	store, err := database.OpenWithLocation(dbPath, catalog.Empty(), time.UTC)
	if err != nil {
		b.Fatalf("init api bench db: %v", err)
	}
	if err := store.Close(); err != nil {
		b.Fatalf("close init api bench db: %v", err)
	}

	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		b.Fatalf("open api bench sqlite: %v", err)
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
		b.Fatalf("begin seed tx: %v", err)
	}
	defer tx.Rollback()

	nowStr := now.UTC().Format(time.RFC3339)
	for _, m := range []string{"bench-mac-1", "bench-mac-2", "bench-mac-3"} {
		if _, err := tx.Exec(`INSERT OR IGNORE INTO machines (id, name, first_seen_at, last_seen_at) VALUES (?, ?, ?, ?)`, m, m, nowStr, nowStr); err != nil {
			b.Fatalf("seed machine %s: %v", m, err)
		}
	}

	stmt, err := tx.Prepare(`INSERT INTO usage_events (
event_id, timestamp, machine_id, project, account_key, provider, raw_model, canonical_model, tool,
input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, reasoning_tokens,
total_tokens, cost, cost_estimated, currency, session_id, duration_ms, token_accuracy,
adapter, adapter_version
) VALUES (?, ?, ?, ?, '', ?, ?, ?, ?, ?, ?, 0, 0, 0, ?, ?, 0, 'USD', ?, 1200, 'reported', ?, '1')`)
	if err != nil {
		b.Fatalf("prepare seed insert: %v", err)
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

	for i := 0; i < apiQuotaBenchEventCount; i++ {
		ts := start.Add(time.Duration(i) * span / apiQuotaBenchEventCount)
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
			b.Fatalf("insert bench event %d: %v", i, err)
		}
	}

	if err := tx.Commit(); err != nil {
		b.Fatalf("commit seed tx: %v", err)
	}
}

func apiBenchQuotaSets() (one []quota.Quota, three []quota.Quota) {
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
			Budget:   quota.Budget{TokensPerMonth: usage.Int64(200_000_000)},
		},
		{
			Provider: "anthropic",
			Label:    "Anthropic",
			ResetDay: 1,
			Budget:   quota.Budget{CostPerMonth: usage.Float64(300)},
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

// BenchmarkAnalyticsWithQuotas measures warm /analytics renders across 0, 1,
// and 3 configured quotas on a 120k-event current-period fixture.
func BenchmarkAnalyticsWithQuotas(b *testing.B) {
	now := time.Now().UTC()
	dbPath := filepath.Join(b.TempDir(), "analytics-quota-bench.db")
	seedAPIQuotaBenchDB(b, dbPath, now)

	oneQuota, threeQuotas := apiBenchQuotaSets()
	cases := []struct {
		name   string
		quotas []quota.Quota
	}{
		{name: "0-quotas", quotas: nil},
		{name: "1-quota", quotas: oneQuota},
		{name: "3-quotas", quotas: threeQuotas},
	}

	for _, tc := range cases {
		b.Run(tc.name+"/warm", func(b *testing.B) {
			store, err := database.OpenWithLocation(dbPath, catalog.Empty(), time.UTC, tc.quotas...)
			if err != nil {
				b.Fatalf("open bench store: %v", err)
			}
			defer store.Close()

			server, err := newTestServer(store, "")
			if err != nil {
				b.Fatalf("new test server: %v", err)
			}
			server.logger = slog.New(slog.NewTextHandler(io.Discard, nil))
			defer server.Close()
			handler := testHandler(server)

			warm := httptest.NewRecorder()
			handler.ServeHTTP(warm, httptest.NewRequest(http.MethodGet, "/analytics", nil))
			if warm.Code != http.StatusOK {
				b.Fatalf("warm /analytics status = %d", warm.Code)
			}

			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/analytics", nil))
				if rec.Code != http.StatusOK {
					b.Fatalf("/analytics status = %d", rec.Code)
				}
			}
		})
	}
}

// BenchmarkQuotasAPI measures cold vs warm /api/v1/quotas responses on a
// 120k-event current-period fixture for 1 and 3 quotas.
func BenchmarkQuotasAPI(b *testing.B) {
	now := time.Now().UTC()
	dbPath := filepath.Join(b.TempDir(), "quotas-api-bench.db")
	seedAPIQuotaBenchDB(b, dbPath, now)

	oneQuota, threeQuotas := apiBenchQuotaSets()
	cases := []struct {
		name   string
		quotas []quota.Quota
	}{
		{name: "1-quota", quotas: oneQuota},
		{name: "3-quotas", quotas: threeQuotas},
	}

	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			store, err := database.OpenWithLocation(dbPath, catalog.Empty(), time.UTC, tc.quotas...)
			if err != nil {
				b.Fatalf("open bench store: %v", err)
			}
			defer store.Close()

			server, err := newTestServer(store, "")
			if err != nil {
				b.Fatalf("new test server: %v", err)
			}
			server.logger = slog.New(slog.NewTextHandler(io.Discard, nil))
			defer server.Close()
			handler := testHandler(server)

			b.Run("warm", func(b *testing.B) {
				warm := httptest.NewRecorder()
				handler.ServeHTTP(warm, httptest.NewRequest(http.MethodGet, "/api/v1/quotas", nil))
				if warm.Code != http.StatusOK {
					b.Fatalf("warm /api/v1/quotas status = %d", warm.Code)
				}
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					rec := httptest.NewRecorder()
					handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/quotas", nil))
					if rec.Code != http.StatusOK {
						b.Fatalf("/api/v1/quotas status = %d", rec.Code)
					}
				}
			})

			b.Run("cold", func(b *testing.B) {
				resetTarget := quota.Quota{
					Provider: tc.quotas[0].Provider,
					Model:    tc.quotas[0].Model,
					Label:    tc.quotas[0].Label,
					ResetDay: tc.quotas[0].ResetDay,
					Budget:   tc.quotas[0].Budget,
				}
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					b.StopTimer()
					if err := store.UpsertQuota(context.Background(), resetTarget); err != nil {
						b.Fatalf("reset quota cache: %v", err)
					}
					b.StartTimer()

					rec := httptest.NewRecorder()
					handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/quotas", nil))
					if rec.Code != http.StatusOK {
						b.Fatalf("/api/v1/quotas cold status = %d", rec.Code)
					}
				}
			})
		})
	}
}
