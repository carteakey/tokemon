package database

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"sort"
	"strings"
	"time"
)

// Cycle-aligned billing reconciliation compares a provider's own dollar meter
// with the usage this hub logged for the same account over the same interval.
//
// The meter reports what the account had spent by the moment it was read, so
// the local ledger is summed over exactly [cycle_start, observed_at]. Summing a
// calendar month instead would compare a partial local month against a partial
// provider month and report the difference as a gap that no usage explains.

// Billing meter statuses. A pool is comparable only while its reading still
// describes the cycle it is aligned to.
const (
	BillingStatusOK          = "ok"
	BillingStatusStale       = "stale"
	BillingStatusUnavailable = "unavailable"
)

// billingPossibleCauses are the neutral explanations attached to a gap. The
// comparison reports that the meters disagree, never which cause explains it.
var billingPossibleCauses = []string{
	"web or IDE usage",
	"machines not reporting",
	"list-price vs billed-rate differences",
}

// BillingLocalScope records which local usage events a comparison counted, so
// an empty local total is never mistaken for a broken query.
type BillingLocalScope struct {
	Provider   string `json:"provider"`
	AccountKey string `json:"account_key,omitempty"`
	Tool       string `json:"tool,omitempty"`
	// IncludesUnattributed is set when local events without an account_key were
	// counted. Harnesses usually do not record the provider account they used,
	// so a meter tied to one account still matches those events.
	IncludesUnattributed bool `json:"includes_unattributed,omitempty"`
}

// BillingPoolComparison aligns one provider dollar meter with the local ledger
// over the same billing cycle.
//
// Spend fields are nil when the value is unknown: a stale or missing reading,
// a meter in a currency with no stored USD rate, or local events without a
// price all report nil rather than a fabricated zero.
type BillingPoolComparison struct {
	Provider   string `json:"provider"`
	AccountKey string `json:"account_key,omitempty"`
	// Pool is the provider's own limit_id for this allowance (for example the
	// Mistral "vibe" and "mistral-api" budgets).
	Pool     string `json:"pool"`
	Currency string `json:"currency,omitempty"`
	// CycleStart and ResetAt bound the compared interval; ObservedAt is the
	// moment the provider meter was read and therefore the last instant the
	// local ledger is summed over.
	CycleStart string `json:"cycle_start,omitempty"`
	ResetAt    string `json:"reset_at,omitempty"`
	ObservedAt string `json:"observed_at,omitempty"`

	LimitAmount     *float64 `json:"limit_amount,omitempty"`
	ProviderUsedPct *float64 `json:"provider_used_pct,omitempty"`
	// ProviderSpentAmount is the meter's spend in Currency. ProviderSpentUSD is
	// set only for a USD meter.
	ProviderSpentAmount *float64 `json:"provider_spent_amount,omitempty"`
	ProviderSpentUSD    *float64 `json:"provider_spent_usd,omitempty"`

	// LocalEstimatedUSD is the list-price estimate of local usage in the same
	// interval, nil when it cannot be stated in USD. LocalUnpricedEvents and
	// LocalUnpricedTokens are the matched local events the estimate omits, and
	// LocalNonUSDEvents those it excludes because they are billed otherwise.
	LocalEstimatedUSD   *float64 `json:"local_estimated_usd,omitempty"`
	LocalEvents         int      `json:"local_events"`
	LocalUnpricedEvents int      `json:"local_unpriced_events,omitempty"`
	LocalUnpricedTokens int64    `json:"local_unpriced_tokens,omitempty"`
	LocalNonUSDEvents   int      `json:"local_non_usd_events,omitempty"`

	GapUSD *float64 `json:"gap_usd,omitempty"`
	GapPct *float64 `json:"gap_pct,omitempty"`

	Status         string            `json:"status"`
	LocalScope     BillingLocalScope `json:"local_scope"`
	PossibleCauses []string          `json:"possible_causes,omitempty"`
	Notes          []string          `json:"notes,omitempty"`
}

// BillingReconcileTotals sums the pools that were compared in USD. It is
// absent when no pool is comparable, so a fleet without a current meter never
// reports a confident $0.00 total.
type BillingReconcileTotals struct {
	ComparablePools   int     `json:"comparable_pools"`
	ProviderSpentUSD  float64 `json:"provider_spent_usd"`
	LocalEstimatedUSD float64 `json:"local_estimated_usd"`
	GapUSD            float64 `json:"gap_usd"`
}

// BillingReconciliation is the whole cycle-aligned meter comparison.
type BillingReconciliation struct {
	GeneratedAt string                  `json:"generated_at"`
	Pools       []BillingPoolComparison `json:"pools"`
	Totals      *BillingReconcileTotals `json:"totals,omitempty"`
}

// billingMeterReading is the latest reading of one dollar-metered pool.
type billingMeterReading struct {
	provider      string
	accountKey    string
	machineID     string
	tool          string
	limitID       string
	currency      string
	observedAt    time.Time
	usedPct       *float64
	resetsAt      *int64
	windowMinutes int
	limitAmount   *float64
}

// betterBillingMeter reports whether candidate should replace current for the
// same pool. The latest observation wins; a tie prefers the fuller reading.
func betterBillingMeter(candidate, current billingMeterReading) bool {
	if candidate.observedAt.After(current.observedAt) {
		return true
	}
	if candidate.observedAt.Before(current.observedAt) {
		return false
	}
	candidateFull := candidate.usedPct != nil && candidate.resetsAt != nil
	currentFull := current.usedPct != nil && current.resetsAt != nil
	return candidateFull && !currentFull
}

// billingCycleStart infers the start of the cycle a reading describes. The
// provider-declared window length is preferred because it comes from the same
// response as the reset time; a meter that declares no length falls back to the
// calendar month before the reset, the shape money allowances use today.
func billingCycleStart(reading billingMeterReading) (time.Time, bool) {
	if reading.resetsAt == nil {
		return time.Time{}, false
	}
	resets := time.Unix(*reading.resetsAt, 0).UTC()
	if reading.windowMinutes > 0 {
		return resets.Add(-time.Duration(reading.windowMinutes) * time.Minute).UTC(), true
	}
	return resets.AddDate(0, -1, 0).UTC(), true
}

// BillingReconciliation returns the cycle-aligned comparison of every
// dollar-metered provider pool against the local usage ledger. Pools are only
// reported when the provider states a currency amount, so token-count limits
// keep using the available-limits projection.
func (s *Store) BillingReconciliation(ctx context.Context, now time.Time) (BillingReconciliation, error) {
	if s == nil || s.db == nil {
		return BillingReconciliation{}, errors.New("store is nil")
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	now = now.UTC()

	result := BillingReconciliation{GeneratedAt: now.Format(time.RFC3339), Pools: []BillingPoolComparison{}}
	readings, err := s.billingMeterReadings(ctx)
	if err != nil {
		return result, err
	}
	for _, reading := range readings {
		pool, err := s.billingPoolComparison(ctx, reading, now)
		if err != nil {
			return result, err
		}
		result.Pools = append(result.Pools, pool)
		if pool.ProviderSpentUSD == nil || pool.GapUSD == nil {
			continue
		}
		if result.Totals == nil {
			result.Totals = &BillingReconcileTotals{}
		}
		result.Totals.ComparablePools++
		result.Totals.ProviderSpentUSD += *pool.ProviderSpentUSD
		if pool.LocalEstimatedUSD != nil {
			result.Totals.LocalEstimatedUSD += *pool.LocalEstimatedUSD
		}
		result.Totals.GapUSD += *pool.GapUSD
	}
	if result.Totals != nil {
		result.Totals.ProviderSpentUSD = roundMoney(result.Totals.ProviderSpentUSD)
		result.Totals.LocalEstimatedUSD = roundMoney(result.Totals.LocalEstimatedUSD)
		result.Totals.GapUSD = roundMoney(result.Totals.GapUSD)
	}
	sort.SliceStable(result.Pools, func(i, j int) bool {
		left, right := result.Pools[i], result.Pools[j]
		if left.Provider != right.Provider {
			return left.Provider < right.Provider
		}
		if left.AccountKey != right.AccountKey {
			return left.AccountKey < right.AccountKey
		}
		return left.Pool < right.Pool
	})
	return result, nil
}

// billingMeterReadings reads the latest dollar-metered reading per pool.
func (s *Store) billingMeterReadings(ctx context.Context) ([]billingMeterReading, error) {
	rows, err := s.readHandle().QueryContext(ctx, `SELECT
observed_at, machine_id, provider, account_key, tool, limit_id,
primary_window_minutes, primary_used_percent, primary_resets_at,
limit_amount, currency
FROM rate_limit_samples
WHERE limit_amount > 0
ORDER BY observed_at ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	byPool := make(map[string]billingMeterReading)
	for rows.Next() {
		var observedRaw, machineID, provider, accountKey, tool, limitID, currency string
		var windowMinutes int
		var usedPct sql.NullFloat64
		var resetsAt sql.NullInt64
		var limitAmount sql.NullFloat64
		if err := rows.Scan(&observedRaw, &machineID, &provider, &accountKey, &tool, &limitID,
			&windowMinutes, &usedPct, &resetsAt, &limitAmount, &currency); err != nil {
			return nil, err
		}
		observedAt, err := timeParse(observedRaw)
		if err != nil {
			continue
		}
		reading := billingMeterReading{
			provider:      provider,
			accountKey:    strings.TrimSpace(accountKey),
			machineID:     machineID,
			tool:          strings.TrimSpace(tool),
			limitID:       strings.TrimSpace(limitID),
			currency:      strings.ToUpper(strings.TrimSpace(currency)),
			observedAt:    observedAt.UTC(),
			windowMinutes: windowMinutes,
		}
		if usedPct.Valid {
			value := usedPct.Float64
			reading.usedPct = &value
		}
		if resetsAt.Valid {
			value := resetsAt.Int64
			reading.resetsAt = &value
		}
		if limitAmount.Valid {
			value := limitAmount.Float64
			reading.limitAmount = &value
		}
		if reading.limitID == "" || reading.limitAmount == nil {
			continue
		}
		key := billingPoolKey(reading)
		if current, seen := byPool[key]; seen && !betterBillingMeter(reading, current) {
			continue
		}
		byPool[key] = reading
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	readings := make([]billingMeterReading, 0, len(byPool))
	for _, reading := range byPool {
		readings = append(readings, reading)
	}
	sort.Slice(readings, func(i, j int) bool {
		return billingPoolKey(readings[i]) < billingPoolKey(readings[j])
	})
	return readings, nil
}

// billingPoolKey groups readings of one allowance. A sample without an account
// key can only describe the machine that reported it, mirroring AvailableLimits.
func billingPoolKey(reading billingMeterReading) string {
	provider := normalizeForensicProvider(reading.provider)
	if provider == "" {
		provider = strings.ToLower(strings.TrimSpace(reading.provider))
	}
	account := strings.ToLower(strings.TrimSpace(reading.accountKey))
	if account == "" {
		account = "machine:" + strings.ToLower(strings.TrimSpace(reading.machineID))
	}
	return provider + "\x00" + account + "\x00" + strings.ToLower(reading.limitID)
}

// billingPoolComparison classifies one reading and, when it still describes the
// current cycle, sums the local ledger over the same interval.
func (s *Store) billingPoolComparison(ctx context.Context, reading billingMeterReading, now time.Time) (BillingPoolComparison, error) {
	provider := normalizeForensicProvider(reading.provider)
	if provider == "" {
		provider = strings.ToLower(strings.TrimSpace(reading.provider))
	}
	pool := BillingPoolComparison{
		Provider:   provider,
		AccountKey: reading.accountKey,
		Pool:       reading.limitID,
		Currency:   reading.currency,
		LocalScope: BillingLocalScope{
			Provider:             provider,
			AccountKey:           reading.accountKey,
			Tool:                 reading.tool,
			IncludesUnattributed: reading.accountKey != "",
		},
		Status: BillingStatusUnavailable,
	}
	pool.ObservedAt = reading.observedAt.Format(time.RFC3339)
	pool.LimitAmount = reading.limitAmount
	pool.ProviderUsedPct = reading.usedPct

	cycleStart, aligned := billingCycleStart(reading)
	if aligned {
		pool.CycleStart = cycleStart.Format(time.RFC3339)
		if reading.resetsAt != nil {
			pool.ResetAt = time.Unix(*reading.resetsAt, 0).UTC().Format(time.RFC3339)
		}
	}

	switch {
	case reading.usedPct == nil:
		pool.Notes = append(pool.Notes, "Meter reading carries no used percentage.")
	case !aligned:
		pool.Notes = append(pool.Notes, "Meter reading carries no reset time, so its cycle start is unknown and no interval can be aligned.")
	case !reading.observedAt.After(cycleStart):
		pool.Notes = append(pool.Notes, "Meter reading was observed at or before its own cycle start.")
	case reading.resetsAt != nil && !time.Unix(*reading.resetsAt, 0).UTC().After(now):
		pool.Status = BillingStatusStale
		pool.Notes = append(pool.Notes, "The cycle this reading describes has already reset; the provider amount is withheld rather than reported as a current balance.")
	case now.Sub(reading.observedAt) > availableLimitStaleAfter:
		pool.Status = BillingStatusStale
		pool.Notes = append(pool.Notes, "Last meter reading is older than "+availableLimitStaleAfter.String()+"; the provider amount is withheld rather than reported as a current balance.")
	default:
		pool.Status = BillingStatusOK
	}

	if pool.Status == BillingStatusOK {
		spent := *reading.limitAmount * *reading.usedPct / 100.0
		pool.ProviderSpentAmount = moneyPtr(spent)
		if pool.Currency == "USD" {
			pool.ProviderSpentUSD = moneyPtr(spent)
		} else if pool.Currency == "" {
			pool.Notes = append(pool.Notes, "Meter states no currency, so its spend cannot be compared in USD.")
		} else {
			pool.Notes = append(pool.Notes, "Meter is billed in "+pool.Currency+" and no USD rate is stored, so no USD gap is computed.")
		}
	}

	// A cycle whose own bounds are unusable has no interval to sum: the pool
	// stays unavailable and every local figure stays unknown rather than 0.
	if !aligned || !reading.observedAt.After(cycleStart) {
		return pool, nil
	}
	local, err := s.billingLocalUsage(ctx, pool.LocalScope, cycleStart, reading.observedAt)
	if err != nil {
		return pool, err
	}
	pool.LocalEvents = local.events
	pool.LocalUnpricedEvents = local.unpricedEvents
	pool.LocalUnpricedTokens = local.unpricedTokens
	pool.LocalNonUSDEvents = local.nonUSDEvents
	switch {
	case local.pricedEvents > 0:
		pool.LocalEstimatedUSD = moneyPtr(local.usd)
		if local.unpricedEvents > 0 {
			pool.Notes = append(pool.Notes, "Local estimate omits unpriced events, so it is a lower bound.")
		}
		if local.nonUSDEvents > 0 {
			pool.Notes = append(pool.Notes, "Local events billed in another currency are excluded from the USD estimate.")
		}
	case local.unpricedEvents > 0:
		pool.Notes = append(pool.Notes, "Local events in this interval carry no catalog price, so no USD estimate is stated.")
	case local.nonUSDEvents > 0:
		// Nothing locally priced in USD: stating 0 would invent a comparison.
		pool.Notes = append(pool.Notes, "Every local event in this interval is billed in another currency, so no USD estimate is stated.")
	default:
		total := 0.0
		pool.LocalEstimatedUSD = &total
		pool.Notes = append(pool.Notes, "No local usage events fall in this interval.")
	}

	if pool.ProviderSpentUSD != nil && pool.LocalEstimatedUSD != nil {
		gap := *pool.ProviderSpentUSD - *pool.LocalEstimatedUSD
		pool.GapUSD = moneyPtr(gap)
		if *pool.LocalEstimatedUSD > 0 {
			pool.GapPct = percentPtr(gap / *pool.LocalEstimatedUSD * 100.0)
		}
		pool.PossibleCauses = append(pool.PossibleCauses, billingPossibleCauses...)
	}
	return pool, nil
}

// billingLocalTotals aggregates the local ledger over one comparison interval.
type billingLocalTotals struct {
	events         int
	usd            float64
	pricedEvents   int
	unpricedEvents int
	unpricedTokens int64
	nonUSDEvents   int
}

// billingLocalUsage sums local usage for the events a meter's scope covers.
//
// The scan groups by provider, account, tool, and currency so a month of events
// costs a handful of rows; matching then applies the same normalization the rest
// of the store uses. Events with no account key are counted for a meter that has
// one, because harnesses rarely record which provider account they used.
func (s *Store) billingLocalUsage(ctx context.Context, scope BillingLocalScope, from, to time.Time) (billingLocalTotals, error) {
	var totals billingLocalTotals
	if !to.After(from) {
		return totals, nil
	}
	// The meter was read during the second it reports, so the window closes at
	// the end of that second: [cycle_start, observed_at] stays inclusive while
	// the predicate keeps its exclusive upper bound.
	predicate, args := timestampWindowPredicate(from, to.Truncate(time.Second).Add(time.Second))
	rows, err := s.readHandle().QueryContext(ctx, `SELECT
provider, account_key, tool, currency, COUNT(*),
SUM(CASE WHEN cost IS NOT NULL THEN 1 ELSE 0 END),
SUM(CASE WHEN cost IS NULL THEN 1 ELSE 0 END),
SUM(CASE WHEN cost IS NULL THEN COALESCE(total_tokens, 0) ELSE 0 END),
SUM(CASE WHEN cost IS NOT NULL THEN cost ELSE 0 END)
FROM usage_events
WHERE `+predicate+`
GROUP BY provider, account_key, tool, currency`, args...)
	if err != nil {
		return totals, err
	}
	defer rows.Close()

	meterProvider := normalizeForensicProvider(scope.Provider)
	if meterProvider == "" {
		meterProvider = strings.ToLower(strings.TrimSpace(scope.Provider))
	}
	meterAccount := strings.ToLower(strings.TrimSpace(scope.AccountKey))
	meterTool := strings.ToLower(strings.TrimSpace(scope.Tool))
	for rows.Next() {
		var provider, accountKey, tool, currency string
		var events, priced, unpriced int
		var unpricedTokens int64
		var usd float64
		if err := rows.Scan(&provider, &accountKey, &tool, &currency, &events, &priced, &unpriced, &unpricedTokens, &usd); err != nil {
			return totals, err
		}
		rowProvider := normalizeForensicProvider(provider)
		if rowProvider == "" {
			rowProvider = strings.ToLower(strings.TrimSpace(provider))
		}
		if rowProvider != meterProvider {
			continue
		}
		if meterTool != "" && strings.ToLower(strings.TrimSpace(tool)) != meterTool {
			continue
		}
		if rowAccount := strings.ToLower(strings.TrimSpace(accountKey)); meterAccount != "" && rowAccount != "" && rowAccount != meterAccount {
			continue
		}
		rowCurrency := strings.ToUpper(strings.TrimSpace(currency))
		if rowCurrency != "" && rowCurrency != "USD" {
			totals.nonUSDEvents += events
			continue
		}
		totals.events += events
		totals.usd += usd
		totals.pricedEvents += priced
		totals.unpricedEvents += unpriced
		totals.unpricedTokens += unpricedTokens
	}
	if err := rows.Err(); err != nil {
		return totals, err
	}
	return totals, nil
}

// moneyPtr rounds an amount to cents so comparisons and rendering agree.
func moneyPtr(value float64) *float64 {
	rounded := roundMoney(value)
	return &rounded
}

func roundMoney(value float64) float64 {
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return 0
	}
	return math.Round(value*100) / 100
}

// percentPtr keeps a percentage to one decimal, which is all the gap readout
// reports.
func percentPtr(value float64) *float64 {
	rounded := math.Round(value*10) / 10
	return &rounded
}
