package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/tokemon/tokemon/internal/catalog"
	"github.com/tokemon/tokemon/internal/database"
	"github.com/tokemon/tokemon/internal/usage"
)

// seedBillingMeters writes one Mistral money meter that still describes its
// current cycle plus the local Vibe usage inside that cycle.
func seedBillingMeters(t *testing.T, store *database.Store) time.Time {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Second)
	resets := now.Add(10 * 24 * time.Hour).Unix()
	used, limit := 40.0, 30.0
	sample := usage.RateLimitSample{
		SampleID:             usage.DeterministicRateLimitID("m1", "mistral-billing", "mistral", "mistral-9c0d1e2f", "vibe", now.Format(time.RFC3339), "40:30"),
		ObservedAt:           now,
		MachineID:            "m1",
		Provider:             "mistral",
		AccountKey:           "mistral-9c0d1e2f",
		Tool:                 "vibe",
		LimitID:              "vibe",
		PrimaryWindowMinutes: 43200,
		PrimaryUsedPercent:   &used,
		PrimaryResetsAt:      &resets,
		LimitAmount:          &limit,
		Currency:             "USD",
		Source:               "mistral-billing",
	}
	if _, err := store.IngestRateLimits(context.Background(), []usage.RateLimitSample{sample}); err != nil {
		t.Fatal(err)
	}
	event := usage.Event{
		SchemaVersion: usage.SchemaVersion,
		EventID:       "billing-local-1",
		Timestamp:     now.Add(-48 * time.Hour),
		MachineID:     "m1",
		Provider:      "mistral",
		Model:         "mistral-large-latest",
		Tool:          "vibe",
		TotalTokens:   usage.Int64(1000),
		Cost:          usage.Float64(4),
		TokenAccuracy: usage.AccuracyReported,
		Source:        usage.Source{Adapter: "vibe", AdapterVersion: "test"},
	}
	if _, err := store.Ingest(context.Background(), []usage.Event{event}); err != nil {
		t.Fatal(err)
	}
	return now
}

func TestBillingReconcileAPIReportsAlignedCycle(t *testing.T) {
	store, err := database.Open(t.TempDir()+"/billing.db", catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	server, err := newTestServer(store, "secret")
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	seedBillingMeters(t, store)

	rec := httptest.NewRecorder()
	testHandler(server).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/billing/reconcile", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/billing/reconcile = %d: %s", rec.Code, rec.Body.String())
	}
	var result database.BillingReconciliation
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatalf("unmarshal billing reconcile: %v", err)
	}
	if len(result.Pools) != 1 {
		t.Fatalf("pools = %+v, want one metered pool", result.Pools)
	}
	pool := result.Pools[0]
	if pool.Provider != "mistral" || pool.Pool != "vibe" || pool.AccountKey != "mistral-9c0d1e2f" {
		t.Fatalf("pool identity = %+v", pool)
	}
	if pool.Status != database.BillingStatusOK || pool.Currency != "USD" {
		t.Fatalf("pool status = %q currency = %q, want ok/USD", pool.Status, pool.Currency)
	}
	if pool.CycleStart == "" || pool.ObservedAt == "" || pool.ResetAt == "" {
		t.Fatalf("pool window = %+v, want cycle_start, observed_at and reset_at", pool)
	}
	if pool.ProviderSpentUSD == nil || *pool.ProviderSpentUSD != 12 {
		t.Fatalf("provider_spent_usd = %v, want 12", pool.ProviderSpentUSD)
	}
	if pool.LocalEstimatedUSD == nil || *pool.LocalEstimatedUSD != 4 {
		t.Fatalf("local_estimated_usd = %v, want 4", pool.LocalEstimatedUSD)
	}
	if pool.GapUSD == nil || *pool.GapUSD != 8 || pool.GapPct == nil || *pool.GapPct != 200 {
		t.Fatalf("gap = %v / %v, want 8 / 200%%", pool.GapUSD, pool.GapPct)
	}
	if len(pool.PossibleCauses) != 3 {
		t.Fatalf("possible_causes = %v, want the three neutral causes", pool.PossibleCauses)
	}
	if result.Totals == nil || result.Totals.ComparablePools != 1 || result.Totals.GapUSD != 8 {
		t.Fatalf("totals = %+v", result.Totals)
	}
}

func TestBillingReconcileAPIKeepsUnavailableMetersBlank(t *testing.T) {
	store, err := database.Open(t.TempDir()+"/billing.db", catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	server, err := newTestServer(store, "secret")
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()

	now := time.Now().UTC().Truncate(time.Second)
	used, limit := 80.0, 30.0
	sample := usage.RateLimitSample{
		SampleID:             usage.DeterministicRateLimitID("m1", "mistral-billing", "mistral", "mistral-9c0d1e2f", "vibe", now.Format(time.RFC3339), "no-reset"),
		ObservedAt:           now,
		MachineID:            "m1",
		Provider:             "mistral",
		AccountKey:           "mistral-9c0d1e2f",
		Tool:                 "vibe",
		LimitID:              "vibe",
		PrimaryWindowMinutes: 43200,
		PrimaryUsedPercent:   &used,
		LimitAmount:          &limit,
		Currency:             "USD",
		Source:               "mistral-billing",
	}
	if _, err := store.IngestRateLimits(context.Background(), []usage.RateLimitSample{sample}); err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	testHandler(server).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/billing/reconcile", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/billing/reconcile = %d: %s", rec.Code, rec.Body.String())
	}
	var result database.BillingReconciliation
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if result.Totals != nil {
		t.Fatalf("totals = %+v, want none without a comparable pool", result.Totals)
	}
	if len(result.Pools) != 1 || result.Pools[0].Status != database.BillingStatusUnavailable {
		t.Fatalf("pools = %+v, want one unavailable pool", result.Pools)
	}
	pool := result.Pools[0]
	if pool.ProviderSpentUSD != nil || pool.ProviderSpentAmount != nil || pool.GapUSD != nil {
		t.Fatalf("unavailable pool reported spend: %+v", pool)
	}
	for _, forbidden := range []string{`"provider_spent_usd":0`, `"gap_usd":0`, `"local_estimated_usd":0`} {
		if strings.Contains(rec.Body.String(), forbidden) {
			t.Fatalf("response fabricated %s: %s", forbidden, rec.Body.String())
		}
	}
}

func TestPlansPageRendersProviderMeterComparison(t *testing.T) {
	store, err := database.Open(t.TempDir()+"/plans.db", catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	server, err := newTestServer(store, "secret")
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	seedBillingMeters(t, store)

	rec := httptest.NewRecorder()
	testHandler(server).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/plans", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /plans = %d: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{
		`Provider meter vs local ledger`,
		`data-meter-pool="vibe"`,
		`Provider meter`,
		`Local ledger`,
		`Gap`,
		`Possible causes: web or IDE usage · machines not reporting · list-price vs billed-rate differences`,
		`>$12.00<`,
		`>$4.00<`,
		`>$8.00<`,
		`<small class="plan-meter-state is-current">Current</small>`,
		`Provider $12.00 · local $4.00 · gap $8.00`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("GET /plans missing %q", want)
		}
	}
	if !strings.Contains(body, `id="plan-meters"`) {
		t.Errorf("GET /plans missing the meter fold")
	}
}

func TestPlansPageOmitsMeterSectionWithoutDollarMeters(t *testing.T) {
	store, err := database.Open(t.TempDir()+"/plans.db", catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	server, err := newTestServer(store, "secret")
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()

	rec := httptest.NewRecorder()
	testHandler(server).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/plans", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /plans = %d: %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), `id="plan-meters"`) {
		t.Fatalf("GET /plans rendered an empty meter section")
	}
}

func TestMCPBillingReconcileTool(t *testing.T) {
	store, err := database.Open(t.TempDir()+"/tokemon.db", catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	server := newMCPTestServer(t, store, true)
	seedBillingMeters(t, store)

	rec := postMCP(t, server, `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`, true)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"name":"get_billing_reconcile"`) {
		t.Fatalf("tools/list missing get_billing_reconcile: %d %s", rec.Code, rec.Body.String())
	}

	structured, _ := callMCPTool(t, server, 2, "get_billing_reconcile", `{}`)
	pools, _ := structured["pools"].([]any)
	if len(pools) != 1 {
		t.Fatalf("pools = %v, want one metered pool", structured["pools"])
	}
	pool, _ := pools[0].(map[string]any)
	if pool["pool"] != "vibe" || pool["status"] != database.BillingStatusOK {
		t.Fatalf("pool = %v", pool)
	}
	if got := pool["gap_usd"]; got != float64(8) {
		t.Fatalf("gap_usd = %v, want 8", got)
	}
}
