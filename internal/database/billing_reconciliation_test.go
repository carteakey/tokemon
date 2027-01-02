package database

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/tokemon/tokemon/internal/usage"
)

func billingTestMoney(value float64) *float64 { return &value }

func billingTestEvent(id, machine, tool string, at time.Time, currency string, cost *float64, totalTokens *int64) usage.Event {
	model := "claude-sonnet-4-5"
	if cost == nil {
		// An unknown model keeps Ingest from catalog-pricing the event, which is
		// how a real agent reports usage the catalog cannot price.
		model = "unpriced-experimental-model"
	}
	return usage.Event{
		SchemaVersion: usage.SchemaVersion,
		EventID:       id,
		Timestamp:     at,
		MachineID:     machine,
		Provider:      "mistral",
		Model:         model,
		Tool:          tool,
		TotalTokens:   totalTokens,
		Cost:          cost,
		Currency:      currency,
		TokenAccuracy: usage.AccuracyReported,
		Source:        usage.Source{Adapter: tool, AdapterVersion: "test"},
	}
}

func billingTestIngestEvents(t *testing.T, store *Store, events ...usage.Event) {
	t.Helper()
	result, err := store.Ingest(context.Background(), events)
	if err != nil {
		t.Fatal(err)
	}
	if result.Rejected > 0 {
		t.Fatalf("rejected events: %+v", result.Errors)
	}
}

func billingTestMeter(t *testing.T, store *Store, sample usage.RateLimitSample) {
	t.Helper()
	if _, err := store.IngestRateLimits(context.Background(), []usage.RateLimitSample{sample}); err != nil {
		t.Fatal(err)
	}
}

// billingTestVibeSample is one Mistral vibe_budget reading: a $30 monthly
// allowance, 40% used, resetting on 2026-12-25.
func billingTestVibeSample(observedAt time.Time) usage.RateLimitSample {
	resets := time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC).Unix()
	return usage.RateLimitSample{
		SampleID:             usage.DeterministicRateLimitID("m1", "mistral-billing", "mistral", "mistral-9c0d1e2f", "vibe", observedAt.Format(time.RFC3339), "40:30"),
		ObservedAt:           observedAt,
		MachineID:            "m1",
		Provider:             "mistral",
		AccountKey:           "mistral-9c0d1e2f",
		Tool:                 "vibe",
		LimitID:              "vibe",
		PrimaryWindowMinutes: 43200,
		PrimaryUsedPercent:   billingTestMoney(40),
		PrimaryResetsAt:      &resets,
		LimitAmount:          billingTestMoney(30),
		Currency:             "USD",
		Source:               "mistral-billing",
	}
}

func billingTestPool(t *testing.T, pools []BillingPoolComparison, limitID string) BillingPoolComparison {
	t.Helper()
	for _, pool := range pools {
		if pool.Pool == limitID {
			return pool
		}
	}
	t.Fatalf("no %q pool in %+v", limitID, pools)
	return BillingPoolComparison{}
}

// (a) Both Mistral money pools are aligned to their own cycle and compared with
// local events over exactly that interval.
func TestBillingReconciliationAlignsMistralBudgetsWithLocalUsage(t *testing.T) {
	store := openCompletionTestStore(t)
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)

	billingTestMeter(t, store, billingTestVibeSample(now))

	apiResets := time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC).Unix()
	billingTestMeter(t, store, usage.RateLimitSample{
		SampleID:             usage.DeterministicRateLimitID("m1", "mistral-billing", "mistral", "mistral-9c0d1e2f", "mistral-api", now.Format(time.RFC3339), "12.5:100"),
		ObservedAt:           now,
		MachineID:            "m1",
		Provider:             "mistral",
		AccountKey:           "mistral-9c0d1e2f",
		Tool:                 "mistral-api",
		LimitID:              "mistral-api",
		PrimaryWindowMinutes: 43200,
		PrimaryUsedPercent:   billingTestMoney(12.5),
		PrimaryResetsAt:      &apiResets,
		LimitAmount:          billingTestMoney(100),
		Currency:             "USD",
		Source:               "mistral-billing",
	})

	// Local Vibe usage inside the cycle. Event account keys stay empty, which is
	// what the harness actually reports.
	billingTestIngestEvents(t, store,
		billingTestEvent("evt-in-1", "m1", "vibe", time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC), "USD", billingTestMoney(8), usage.Int64(1200)),
		billingTestEvent("evt-in-2", "m1", "vibe", time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC), "USD", billingTestMoney(2), usage.Int64(800)),
	)

	result, err := store.BillingReconciliation(context.Background(), now)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Pools) != 2 {
		t.Fatalf("pools = %+v, want the two Mistral money pools", result.Pools)
	}

	vibePool := billingTestPool(t, result.Pools, "vibe")
	if vibePool.Status != BillingStatusOK || vibePool.Currency != "USD" {
		t.Fatalf("vibe pool = %+v, want an ok USD pool", vibePool)
	}
	wantCycleStart := time.Date(2026, 11, 25, 0, 0, 0, 0, time.UTC).Format(time.RFC3339)
	if vibePool.CycleStart != wantCycleStart {
		t.Fatalf("vibe cycle_start = %q, want %q", vibePool.CycleStart, wantCycleStart)
	}
	if vibePool.ObservedAt != now.Format(time.RFC3339) {
		t.Fatalf("vibe observed_at = %q, want %q", vibePool.ObservedAt, now.Format(time.RFC3339))
	}
	if vibePool.ProviderSpentUSD == nil || *vibePool.ProviderSpentUSD != 12 {
		t.Fatalf("vibe provider_spent_usd = %v, want 12", vibePool.ProviderSpentUSD)
	}
	if vibePool.ProviderSpentAmount == nil || *vibePool.ProviderSpentAmount != 12 {
		t.Fatalf("vibe provider_spent_amount = %v, want 12", vibePool.ProviderSpentAmount)
	}
	if vibePool.LocalEstimatedUSD == nil || *vibePool.LocalEstimatedUSD != 10 || vibePool.LocalEvents != 2 {
		t.Fatalf("vibe local = %v over %d events, want 10 over 2", vibePool.LocalEstimatedUSD, vibePool.LocalEvents)
	}
	if vibePool.GapUSD == nil || *vibePool.GapUSD != 2 {
		t.Fatalf("vibe gap_usd = %v, want 2", vibePool.GapUSD)
	}
	if vibePool.GapPct == nil || *vibePool.GapPct != 20 {
		t.Fatalf("vibe gap_pct = %v, want 20", vibePool.GapPct)
	}
	if len(vibePool.PossibleCauses) != 3 {
		t.Fatalf("vibe possible causes = %v, want the three neutral causes", vibePool.PossibleCauses)
	}
	for _, cause := range []string{"web or IDE usage", "machines not reporting", "list-price vs billed-rate differences"} {
		if !strings.Contains(strings.Join(vibePool.PossibleCauses, "|"), cause) {
			t.Fatalf("possible causes %v missing %q", vibePool.PossibleCauses, cause)
		}
	}
	if vibePool.LocalScope.Provider != "mistral" || vibePool.LocalScope.Tool != "vibe" || !vibePool.LocalScope.IncludesUnattributed {
		t.Fatalf("vibe local scope = %+v", vibePool.LocalScope)
	}

	// The API budget is metered against a pool nothing local reports, so zero
	// local events is a real total, not a missing comparison.
	apiPool := billingTestPool(t, result.Pools, "mistral-api")
	if apiPool.Status != BillingStatusOK || apiPool.LocalEvents != 0 {
		t.Fatalf("api pool = %+v, want ok with no local events", apiPool)
	}
	if apiPool.LocalEstimatedUSD == nil || *apiPool.LocalEstimatedUSD != 0 {
		t.Fatalf("api local estimate = %v, want 0", apiPool.LocalEstimatedUSD)
	}
	if apiPool.ProviderSpentUSD == nil || *apiPool.ProviderSpentUSD != 12.5 {
		t.Fatalf("api provider_spent_usd = %v, want 12.5", apiPool.ProviderSpentUSD)
	}
	if apiPool.GapUSD == nil || *apiPool.GapUSD != 12.5 {
		t.Fatalf("api gap_usd = %v, want 12.5", apiPool.GapUSD)
	}
	if apiPool.GapPct != nil {
		t.Fatalf("api gap_pct = %v, want nil with no local spend", *apiPool.GapPct)
	}

	if result.Totals == nil {
		t.Fatal("totals missing with two comparable pools")
	}
	if result.Totals.ComparablePools != 2 || result.Totals.ProviderSpentUSD != 24.5 || result.Totals.LocalEstimatedUSD != 10 || result.Totals.GapUSD != 14.5 {
		t.Fatalf("totals = %+v", result.Totals)
	}
}

// (b) Events outside [cycle_start, observed_at] are excluded, and the two
// boundaries stay inclusive.
func TestBillingReconciliationExcludesEventsOutsideCycleWindow(t *testing.T) {
	store := openCompletionTestStore(t)
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	cycleStart := time.Date(2026, 11, 25, 0, 0, 0, 0, time.UTC)
	billingTestMeter(t, store, billingTestVibeSample(now))

	billingTestIngestEvents(t, store,
		billingTestEvent("evt-before", "m1", "vibe", cycleStart.Add(-time.Second), "USD", billingTestMoney(50), usage.Int64(100)),
		billingTestEvent("evt-start", "m1", "vibe", cycleStart, "USD", billingTestMoney(5), usage.Int64(100)),
		billingTestEvent("evt-middle", "m1", "vibe", cycleStart.Add(time.Hour), "USD", billingTestMoney(1), usage.Int64(100)),
		billingTestEvent("evt-observed", "m1", "vibe", now, "USD", billingTestMoney(2), usage.Int64(100)),
		billingTestEvent("evt-after", "m1", "vibe", now.Add(time.Second), "USD", billingTestMoney(70), usage.Int64(100)),
	)

	result, err := store.BillingReconciliation(context.Background(), now)
	if err != nil {
		t.Fatal(err)
	}
	pool := billingTestPool(t, result.Pools, "vibe")
	if pool.LocalEvents != 3 {
		t.Fatalf("local events = %d, want the three in-window events", pool.LocalEvents)
	}
	if pool.LocalEstimatedUSD == nil || *pool.LocalEstimatedUSD != 8 {
		t.Fatalf("local estimate = %v, want 8", pool.LocalEstimatedUSD)
	}
	if pool.GapUSD == nil || *pool.GapUSD != 4 {
		t.Fatalf("gap = %v, want 4", pool.GapUSD)
	}
}

// (c) A stale or missing meter reading is reported as stale/unavailable with no
// spend, never as a fabricated $0.00.
func TestBillingReconciliationStaleAndMissingMetersStayUnknown(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)

	t.Run("reading older than the freshness bound", func(t *testing.T) {
		store := openCompletionTestStore(t)
		billingTestMeter(t, store, billingTestVibeSample(now.Add(-2*time.Hour)))
		billingTestIngestEvents(t, store,
			billingTestEvent("evt-fresh-window", "m1", "vibe", now.Add(-3*time.Hour), "USD", billingTestMoney(4), usage.Int64(100)),
		)
		result, err := store.BillingReconciliation(context.Background(), now)
		if err != nil {
			t.Fatal(err)
		}
		pool := billingTestPool(t, result.Pools, "vibe")
		if pool.Status != BillingStatusStale {
			t.Fatalf("status = %q, want stale", pool.Status)
		}
		if pool.ProviderSpentUSD != nil || pool.ProviderSpentAmount != nil || pool.GapUSD != nil || pool.GapPct != nil {
			t.Fatalf("stale pool reported spend: %+v", pool)
		}
		if len(pool.PossibleCauses) != 0 {
			t.Fatalf("stale pool asserted causes: %v", pool.PossibleCauses)
		}
		if result.Totals != nil {
			t.Fatalf("totals counted a stale pool: %+v", result.Totals)
		}
	})

	t.Run("cycle already reset", func(t *testing.T) {
		store := openCompletionTestStore(t)
		resets := now.Add(-time.Hour).Unix()
		observed := now
		billingTestMeter(t, store, usage.RateLimitSample{
			SampleID:             usage.DeterministicRateLimitID("m1", "mistral-billing", "mistral", "mistral-9c0d1e2f", "vibe", observed.Format(time.RFC3339), "past-reset"),
			ObservedAt:           observed,
			MachineID:            "m1",
			Provider:             "mistral",
			AccountKey:           "mistral-9c0d1e2f",
			Tool:                 "vibe",
			LimitID:              "vibe",
			PrimaryWindowMinutes: 43200,
			PrimaryUsedPercent:   billingTestMoney(90),
			PrimaryResetsAt:      &resets,
			LimitAmount:          billingTestMoney(30),
			Currency:             "USD",
			Source:               "mistral-billing",
		})
		result, err := store.BillingReconciliation(context.Background(), now)
		if err != nil {
			t.Fatal(err)
		}
		pool := billingTestPool(t, result.Pools, "vibe")
		if pool.Status != BillingStatusStale {
			t.Fatalf("status = %q, want stale after the reset", pool.Status)
		}
		if pool.ProviderSpentUSD != nil || pool.GapUSD != nil {
			t.Fatalf("post-reset pool reported spend: %+v", pool)
		}
	})

	t.Run("meter without a reset time", func(t *testing.T) {
		store := openCompletionTestStore(t)
		sample := billingTestVibeSample(now)
		sample.PrimaryResetsAt = nil
		billingTestMeter(t, store, sample)
		result, err := store.BillingReconciliation(context.Background(), now)
		if err != nil {
			t.Fatal(err)
		}
		pool := billingTestPool(t, result.Pools, "vibe")
		if pool.Status != BillingStatusUnavailable || pool.CycleStart != "" {
			t.Fatalf("pool = %+v, want unavailable without a cycle start", pool)
		}
		if pool.ProviderSpentUSD != nil || pool.GapUSD != nil || pool.LocalEstimatedUSD != nil {
			t.Fatalf("unalignable pool reported figures: %+v", pool)
		}
	})

	t.Run("interval that closes before it opens", func(t *testing.T) {
		store := openCompletionTestStore(t)
		sample := billingTestVibeSample(now)
		// A 30-day window resetting 30 days out puts cycle_start exactly on the
		// observation, so the interval is empty and must not be summed.
		resets := now.Add(30 * 24 * time.Hour).Unix()
		sample.PrimaryResetsAt = &resets
		billingTestMeter(t, store, sample)
		billingTestIngestEvents(t, store,
			billingTestEvent("evt-degenerate", "m1", "vibe", now.Add(-time.Hour), "USD", billingTestMoney(6), usage.Int64(100)),
		)
		result, err := store.BillingReconciliation(context.Background(), now)
		if err != nil {
			t.Fatal(err)
		}
		pool := billingTestPool(t, result.Pools, "vibe")
		if pool.Status != BillingStatusUnavailable {
			t.Fatalf("status = %q, want unavailable for an empty interval", pool.Status)
		}
		if pool.LocalEstimatedUSD != nil || pool.LocalEvents != 0 {
			t.Fatalf("degenerate interval summed local usage: %+v", pool)
		}
		notes := strings.Join(pool.Notes, " ")
		if !strings.Contains(notes, "at or before its own cycle start") {
			t.Fatalf("notes = %q, want the degenerate-interval explanation", notes)
		}
		if strings.Contains(notes, "No local usage events fall in this interval.") {
			t.Fatalf("notes = %q, want no empty-window claim", notes)
		}
	})

	t.Run("no meters at all", func(t *testing.T) {
		store := openCompletionTestStore(t)
		result, err := store.BillingReconciliation(context.Background(), now)
		if err != nil {
			t.Fatal(err)
		}
		if result.Pools == nil || len(result.Pools) != 0 {
			t.Fatalf("pools = %+v, want a non-nil empty list", result.Pools)
		}
		if result.Totals != nil {
			t.Fatalf("totals = %+v, want nothing comparable", result.Totals)
		}
	})
}

// (d) Non-USD meters and unpriced or non-USD local events keep unknown values
// unknown instead of falling back to zero.
func TestBillingReconciliationKeepsCurrencyAndPricingUnknown(t *testing.T) {
	store := openCompletionTestStore(t)
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	resets := time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC).Unix()
	billingTestMeter(t, store, usage.RateLimitSample{
		SampleID:             usage.DeterministicRateLimitID("m1", "mistral-billing", "mistral", "mistral-9c0d1e2f", "vibe", now.Format(time.RFC3339), "eur"),
		ObservedAt:           now,
		MachineID:            "m1",
		Provider:             "mistral",
		AccountKey:           "mistral-9c0d1e2f",
		Tool:                 "vibe",
		LimitID:              "vibe",
		PrimaryWindowMinutes: 43200,
		PrimaryUsedPercent:   billingTestMoney(50),
		PrimaryResetsAt:      &resets,
		LimitAmount:          billingTestMoney(30),
		Currency:             "EUR",
		Source:               "mistral-billing",
	})
	billingTestIngestEvents(t, store,
		billingTestEvent("evt-priced", "m1", "vibe", time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC), "USD", billingTestMoney(4), usage.Int64(500)),
		billingTestEvent("evt-unpriced", "m1", "vibe", time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC), "USD", nil, usage.Int64(700)),
		billingTestEvent("evt-eur-local", "m1", "vibe", time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC), "EUR", billingTestMoney(2), usage.Int64(300)),
	)

	result, err := store.BillingReconciliation(context.Background(), now)
	if err != nil {
		t.Fatal(err)
	}
	pool := billingTestPool(t, result.Pools, "vibe")
	if pool.Currency != "EUR" || pool.ProviderSpentAmount == nil || *pool.ProviderSpentAmount != 15 {
		t.Fatalf("eur pool = %+v, want a 15 EUR meter reading", pool)
	}
	if pool.ProviderSpentUSD != nil || pool.GapUSD != nil || pool.GapPct != nil {
		t.Fatalf("eur pool produced a USD gap: %+v", pool)
	}
	if pool.LocalEstimatedUSD == nil || *pool.LocalEstimatedUSD != 4 {
		t.Fatalf("local estimate = %v, want the one priced USD event", pool.LocalEstimatedUSD)
	}
	if pool.LocalEvents != 2 || pool.LocalUnpricedEvents != 1 || pool.LocalUnpricedTokens != 700 || pool.LocalNonUSDEvents != 1 {
		t.Fatalf("local counters = %+v, want 2 USD events, 1 unpriced, 700 tokens, 1 non-USD", pool)
	}
	notes := strings.Join(pool.Notes, " ")
	for _, want := range []string{"EUR", "unpriced", "another currency"} {
		if !strings.Contains(notes, want) {
			t.Fatalf("notes %q missing %q", notes, want)
		}
	}

	t.Run("only non-USD local events", func(t *testing.T) {
		store := openCompletionTestStore(t)
		billingTestMeter(t, store, billingTestVibeSample(now))
		billingTestIngestEvents(t, store,
			billingTestEvent("evt-only-eur", "m1", "vibe", time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC), "EUR", billingTestMoney(2), usage.Int64(300)),
		)
		result, err := store.BillingReconciliation(context.Background(), now)
		if err != nil {
			t.Fatal(err)
		}
		pool := billingTestPool(t, result.Pools, "vibe")
		if pool.LocalEstimatedUSD != nil || pool.GapUSD != nil || pool.GapPct != nil {
			t.Fatalf("non-USD-only window produced a USD figure: %+v", pool)
		}
		if pool.LocalEvents != 0 || pool.LocalNonUSDEvents != 1 {
			t.Fatalf("local counters = %+v, want one non-USD event and no USD events", pool)
		}
		notes := strings.Join(pool.Notes, " ")
		if strings.Contains(notes, "No local usage events fall in this interval.") {
			t.Fatalf("notes = %q, want no empty-window claim when events exist", notes)
		}
		if strings.Count(strings.ToLower(notes), "another currency") != 1 {
			t.Fatalf("notes = %q, want exactly one non-USD note", notes)
		}
		if result.Totals != nil {
			t.Fatalf("totals counted a pool with no USD local estimate: %+v", result.Totals)
		}
	})

	t.Run("no priced local events", func(t *testing.T) {
		store := openCompletionTestStore(t)
		billingTestMeter(t, store, billingTestVibeSample(now))
		billingTestIngestEvents(t, store,
			billingTestEvent("evt-only-unpriced", "m1", "vibe", time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC), "USD", nil, usage.Int64(900)),
		)
		result, err := store.BillingReconciliation(context.Background(), now)
		if err != nil {
			t.Fatal(err)
		}
		pool := billingTestPool(t, result.Pools, "vibe")
		if pool.LocalEstimatedUSD != nil || pool.GapUSD != nil {
			t.Fatalf("unpriced-only window produced a USD figure: %+v", pool)
		}
		if pool.LocalUnpricedEvents != 1 || pool.LocalUnpricedTokens != 900 {
			t.Fatalf("local counters = %+v", pool)
		}
	})
}
