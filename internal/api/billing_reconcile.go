package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/tokemon/tokemon/internal/database"
)

// billingReconcileAPI serves the cycle-aligned comparison between provider
// dollar meters and the local usage ledger. It is deliberately separate from
// /api/v1/plans: that payload answers "what did my plans cost me", this one
// answers "does the provider's own meter agree with what we recorded".
func (s *Server) billingReconcileAPI(w http.ResponseWriter, r *http.Request) {
	started := time.Now()
	result, err := s.store.BillingReconciliation(r.Context(), time.Now())
	s.metrics.observeDB(started)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if result.Pools == nil {
		result.Pools = []database.BillingPoolComparison{}
	}
	writeJSON(w, http.StatusOK, result)
}

// mcpGetBillingReconcile exposes the same comparison to MCP clients.
func (s *Server) mcpGetBillingReconcile(ctx context.Context, raw json.RawMessage) (any, error) {
	if err := validateMCPEmptyArgs(raw); err != nil {
		return nil, err
	}
	result, err := s.store.BillingReconciliation(ctx, time.Now())
	if err != nil {
		return nil, err
	}
	if result.Pools == nil {
		result.Pools = []database.BillingPoolComparison{}
	}
	return result, nil
}

// planMeterRow is one provider dollar meter rendered on the Plans page.
type planMeterRow struct {
	Pool       string
	Title      string
	Account    string
	State      string
	StateClass string
	Window     string
	Provider   string
	Local      string
	Gap        string
	GapPct     string
	Causes     string
	Notes      []string
}

// planMeterFold is the "Provider meter vs local ledger" section of the Plans
// page. It is nil when no provider publishes a dollar meter.
type planMeterFold struct {
	Count   int
	Rows    []planMeterRow
	Summary string
}

// buildPlanMeters renders the reconciliation for the Plans page. Amounts that
// the store reports as unknown render as an em dash, never as $0.00.
func (s *Server) buildPlanMeters(ctx context.Context, loc *time.Location) (*planMeterFold, error) {
	result, err := s.store.BillingReconciliation(ctx, time.Now())
	if err != nil {
		return nil, err
	}
	if len(result.Pools) == 0 {
		return nil, nil
	}
	if loc == nil {
		loc = time.UTC
	}
	fold := &planMeterFold{Count: len(result.Pools), Rows: make([]planMeterRow, 0, len(result.Pools))}
	for _, pool := range result.Pools {
		row := planMeterRow{
			Pool:       pool.Pool,
			Title:      providerDisplayLabel(pool.Provider) + " " + pool.Pool,
			Account:    pool.AccountKey,
			State:      meterStateLabel(pool.Status),
			StateClass: meterStateClass(pool.Status),
			Window:     meterWindowLabel(pool, loc),
			Provider:   meterAmount(pool.ProviderSpentAmount, pool.Currency),
			Local:      meterAmount(pool.LocalEstimatedUSD, "USD"),
			Gap:        meterAmount(pool.GapUSD, "USD"),
			Notes:      pool.Notes,
		}
		if pool.GapPct != nil {
			row.GapPct = fmt.Sprintf("%+.1f%%", *pool.GapPct)
		}
		if len(pool.PossibleCauses) > 0 {
			row.Causes = strings.Join(pool.PossibleCauses, " · ")
		}
		fold.Rows = append(fold.Rows, row)
	}
	if result.Totals != nil {
		fold.Summary = fmt.Sprintf("Provider %s · local %s · gap %s",
			money(result.Totals.ProviderSpentUSD), money(result.Totals.LocalEstimatedUSD), money(result.Totals.GapUSD))
	}
	return fold, nil
}

func meterStateLabel(status string) string {
	switch status {
	case database.BillingStatusOK:
		return "Current"
	case database.BillingStatusStale:
		return "Stale"
	default:
		return "Unavailable"
	}
}

func meterStateClass(status string) string {
	switch status {
	case database.BillingStatusOK:
		return "is-current"
	case database.BillingStatusStale:
		return "is-stale"
	default:
		return "is-unknown"
	}
}

// meterAmount renders an amount in its own currency and an em dash when the
// value is unknown.
func meterAmount(amount *float64, currency string) string {
	if amount == nil {
		return "—"
	}
	label := money(*amount)
	switch currency {
	case "", "USD":
		return label
	default:
		return strings.TrimPrefix(label, "$") + " " + currency
	}
}

func meterWindowLabel(pool database.BillingPoolComparison, loc *time.Location) string {
	observed := ""
	if at, err := time.Parse(time.RFC3339, pool.ObservedAt); err == nil {
		observed = at.In(loc).Format("Jan 2")
	}
	if pool.CycleStart == "" {
		if observed == "" {
			return "Cycle unknown"
		}
		return "Cycle unknown · read " + observed
	}
	start, err := time.Parse(time.RFC3339, pool.CycleStart)
	if err != nil {
		return "Cycle unknown"
	}
	window := start.In(loc).Format("Jan 2")
	if observed != "" {
		window += " – " + observed
	}
	return window
}
