package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tokemon/tokemon/internal/catalog"
	"github.com/tokemon/tokemon/internal/database"
	"github.com/tokemon/tokemon/internal/quota"
	"github.com/tokemon/tokemon/internal/usage"
)

// TestAnalyticsWarmRenderWithQuotasNeedsNoDatabaseAndMeetsBudget verifies that
// once /analytics and /api/v1/quotas are warmed with 3 quotas enabled, five
// consecutive warm requests hit zero usage_events/SQLite queries (proven by
// closing the store) and stay comfortably within the render latency budget.
func TestAnalyticsWarmRenderWithQuotasNeedsNoDatabaseAndMeetsBudget(t *testing.T) {
	quotas := []quota.Quota{
		{
			Provider: "openai",
			Model:    "gpt-5.4",
			Label:    "GPT-5.4 Cap",
			ResetDay: 1,
			Budget:   quota.Budget{TokensPerMonth: usage.Int64(100_000)},
		},
		{
			Provider: "anthropic",
			Label:    "Anthropic Cap",
			ResetDay: 1,
			Budget:   quota.Budget{CostPerMonth: usage.Float64(50)},
		},
		{
			Label:    "Overall Cap",
			ResetDay: 1,
			Budget:   quota.Budget{TokensPerMonth: usage.Int64(500_000)},
		},
	}
	store, err := database.OpenWithLocation(
		filepath.Join(t.TempDir(), "warm-quota-budget.db"),
		catalog.Empty(),
		time.UTC,
		quotas...,
	)
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	start, _ := quota.PeriodFor(now, 1, time.UTC)
	events := []usage.Event{
		{
			SchemaVersion: usage.SchemaVersion,
			EventID:       "wb-1",
			Timestamp:     start.Add(time.Hour),
			MachineID:     "mac-1",
			Provider:      "openai",
			Model:         "gpt-5.4",
			Tool:          "codex",
			TotalTokens:   usage.Int64(25_000),
			Cost:          usage.Float64(1.25),
			TokenAccuracy: usage.AccuracyReported,
			Source:        usage.Source{Adapter: "codex", AdapterVersion: "1"},
		},
		{
			SchemaVersion: usage.SchemaVersion,
			EventID:       "wb-2",
			Timestamp:     start.Add(2 * time.Hour),
			MachineID:     "mac-1",
			Provider:      "anthropic",
			Model:         "claude-sonnet-4-6",
			Tool:          "claude-code",
			TotalTokens:   usage.Int64(15_000),
			Cost:          usage.Float64(2.50),
			TokenAccuracy: usage.AccuracyReported,
			Source:        usage.Source{Adapter: "claude", AdapterVersion: "1"},
		},
		{
			SchemaVersion: usage.SchemaVersion,
			EventID:       "wb-3",
			Timestamp:     start.Add(3 * time.Hour),
			MachineID:     "mac-1",
			Provider:      "google",
			Model:         "gemini-2.5-pro",
			Tool:          "antigravity",
			TotalTokens:   usage.Int64(10_000),
			Cost:          usage.Float64(0.50),
			TokenAccuracy: usage.AccuracyReported,
			Source:        usage.Source{Adapter: "antigravity", AdapterVersion: "1"},
		},
	}
	if _, err := store.Ingest(context.Background(), events); err != nil {
		t.Fatal(err)
	}

	server, err := newTestServer(store, "")
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	handler := testHandler(server)

	// Cold requests warm analyticsCache, aliasesCache, mergedConfigCache, and quotaCache.
	coldPage := httptest.NewRecorder()
	handler.ServeHTTP(coldPage, httptest.NewRequest(http.MethodGet, "/analytics", nil))
	if coldPage.Code != http.StatusOK {
		t.Fatalf("cold /analytics status = %d: %s", coldPage.Code, coldPage.Body.String())
	}
	for _, label := range []string{"GPT-5.4 Cap", "Anthropic Cap", "Overall Cap"} {
		if !strings.Contains(coldPage.Body.String(), label) {
			t.Fatalf("cold /analytics missing quota label %q", label)
		}
	}

	coldAPI := httptest.NewRecorder()
	handler.ServeHTTP(coldAPI, httptest.NewRequest(http.MethodGet, "/api/v1/quotas", nil))
	if coldAPI.Code != http.StatusOK {
		t.Fatalf("cold /api/v1/quotas status = %d", coldAPI.Code)
	}

	// Closing the SQLite store makes any DB query fail, proving the warm path
	// performs zero usage_events scans or quota config queries.
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	const warmBudget = 50 * time.Millisecond
	for i := 0; i < 5; i++ {
		started := time.Now()
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/analytics", nil))
		elapsed := time.Since(started)
		if rec.Code != http.StatusOK {
			t.Fatalf("warm /analytics #%d status = %d after store closed: %s", i+1, rec.Code, rec.Body.String())
		}
		for _, label := range []string{"GPT-5.4 Cap", "Anthropic Cap", "Overall Cap"} {
			if !strings.Contains(rec.Body.String(), label) {
				t.Fatalf("warm /analytics #%d missing quota label %q", i+1, label)
			}
		}
		if elapsed >= warmBudget {
			t.Fatalf("warm /analytics #%d took %v, exceeds %v budget", i+1, elapsed, warmBudget)
		}

		apiStarted := time.Now()
		apiRec := httptest.NewRecorder()
		handler.ServeHTTP(apiRec, httptest.NewRequest(http.MethodGet, "/api/v1/quotas", nil))
		apiElapsed := time.Since(apiStarted)
		if apiRec.Code != http.StatusOK {
			t.Fatalf("warm /api/v1/quotas #%d status = %d after store closed", i+1, apiRec.Code)
		}
		var statuses []database.QuotaStatus
		if err := json.Unmarshal(apiRec.Body.Bytes(), &statuses); err != nil {
			t.Fatalf("warm /api/v1/quotas #%d decode: %v", i+1, err)
		}
		if len(statuses) != 3 {
			t.Fatalf("warm /api/v1/quotas #%d len = %d, want 3", i+1, len(statuses))
		}
		if apiElapsed >= warmBudget {
			t.Fatalf("warm /api/v1/quotas #%d took %v, exceeds %v budget", i+1, apiElapsed, warmBudget)
		}
	}
}

// TestQuotasAPIAndAnalyticsInvalidateOnIngestCoalesces verifies that HTTP
// ingest invalidates quotaCache while keeping reads inside the 2s SWR
// coalescing window non-blocking on cached data, and refreshes to the newly
// ingested totals once the coalescing window elapses.
func TestQuotasAPIAndAnalyticsInvalidateOnIngestCoalesces(t *testing.T) {
	store, err := database.OpenWithLocation(
		filepath.Join(t.TempDir(), "ingest-quota-swr.db"),
		catalog.Empty(),
		time.UTC,
		quota.Quota{
			Provider: "openai",
			Label:    "OpenAI Cap",
			ResetDay: 1,
			Budget:   quota.Budget{TokensPerMonth: usage.Int64(10_000)},
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	now := time.Now().UTC()
	start, _ := quota.PeriodFor(now, 1, time.UTC)
	if _, err := store.Ingest(context.Background(), []usage.Event{{
		SchemaVersion: usage.SchemaVersion,
		EventID:       "swr-seed",
		Timestamp:     start.Add(time.Hour),
		MachineID:     "mac-1",
		Provider:      "openai",
		Model:         "gpt-5.4",
		Tool:          "codex",
		TotalTokens:   usage.Int64(500),
		TokenAccuracy: usage.AccuracyReported,
		Source:        usage.Source{Adapter: "codex", AdapterVersion: "1"},
	}}); err != nil {
		t.Fatal(err)
	}

	server, err := newTestServer(store, "secret")
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	handler := testHandler(server)

	warm := httptest.NewRecorder()
	handler.ServeHTTP(warm, httptest.NewRequest(http.MethodGet, "/api/v1/quotas", nil))
	if warm.Code != http.StatusOK {
		t.Fatalf("warm /api/v1/quotas = %d", warm.Code)
	}
	var initial []database.QuotaStatus
	if err := json.Unmarshal(warm.Body.Bytes(), &initial); err != nil {
		t.Fatal(err)
	}
	if len(initial) != 1 || initial[0].TokensUsed != 500 {
		t.Fatalf("initial quotas = %+v, want tokens_used=500", initial)
	}

	// Ingest via HTTP; inside the 2s coalescing window, /api/v1/quotas and
	// /analytics must return the cached 500 immediately without blocking on a scan.
	payload, err := json.Marshal(batchRequest{Events: []usage.Event{{
		SchemaVersion: usage.SchemaVersion,
		EventID:       "swr-add",
		Timestamp:     start.Add(2 * time.Hour),
		MachineID:     "mac-1",
		Provider:      "openai",
		Model:         "gpt-5.4",
		Tool:          "codex",
		TotalTokens:   usage.Int64(400),
		TokenAccuracy: usage.AccuracyReported,
		Source:        usage.Source{Adapter: "codex", AdapterVersion: "1"},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	ingestReq := httptest.NewRequest(http.MethodPost, "/api/v1/events/batch", bytes.NewReader(payload))
	ingestReq.Header.Set("Authorization", "Bearer secret")
	ingestReq.Header.Set("Content-Type", "application/json")
	ingestRec := httptest.NewRecorder()
	handler.ServeHTTP(ingestRec, ingestReq)
	if ingestRec.Code != http.StatusOK {
		t.Fatalf("ingest status = %d: %s", ingestRec.Code, ingestRec.Body.String())
	}

	inside := httptest.NewRecorder()
	handler.ServeHTTP(inside, httptest.NewRequest(http.MethodGet, "/api/v1/quotas", nil))
	if inside.Code != http.StatusOK {
		t.Fatalf("inside-window /api/v1/quotas = %d", inside.Code)
	}
	var insideStatuses []database.QuotaStatus
	if err := json.Unmarshal(inside.Body.Bytes(), &insideStatuses); err != nil {
		t.Fatal(err)
	}
	if len(insideStatuses) != 1 || insideStatuses[0].TokensUsed != 500 {
		t.Fatalf("inside-window quotas = %+v, want coalesced stale 500", insideStatuses)
	}

	analyticsRec := httptest.NewRecorder()
	handler.ServeHTTP(analyticsRec, httptest.NewRequest(http.MethodGet, "/analytics", nil))
	if analyticsRec.Code != http.StatusOK || !strings.Contains(analyticsRec.Body.String(), "OpenAI Cap") {
		t.Fatalf("inside-window /analytics = %d", analyticsRec.Code)
	}

	// Once the 2s coalescing window elapses, polling /api/v1/quotas triggers
	// the SWR refresh and observes the newly ingested 900 tokens. Without
	// Store.Ingest calling invalidateQuotaCache(), quotaCache stays valid for
	// quotaCacheTTL (1m) and this deadline expires at 500.
	deadline := time.Now().Add(5 * time.Second)
	var refreshed bool
	for time.Now().Before(deadline) {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/quotas", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("post-window /api/v1/quotas = %d", rec.Code)
		}
		var statuses []database.QuotaStatus
		if err := json.Unmarshal(rec.Body.Bytes(), &statuses); err != nil {
			t.Fatal(err)
		}
		if len(statuses) == 1 && statuses[0].TokensUsed == 900 {
			refreshed = true
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !refreshed {
		t.Fatal("timed out waiting for /api/v1/quotas to refresh to 900 tokens after ingest")
	}

	refreshedPage := httptest.NewRecorder()
	handler.ServeHTTP(refreshedPage, httptest.NewRequest(http.MethodGet, "/analytics", nil))
	if refreshedPage.Code != http.StatusOK || !strings.Contains(refreshedPage.Body.String(), "900 tokens / 10,000 tokens") {
		t.Fatalf("post-refresh /analytics = %d, missing refreshed 900 tokens", refreshedPage.Code)
	}
}
