package ratelimits

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/tokemon/tokemon/internal/usage"
)

const (
	mistralBudgetURL        = "https://api.mistral.ai/v1/billing/budget"
	mistralPollInterval     = 5 * time.Minute
	mistralHeartbeatGap     = 20 * time.Minute // below the hub's 30m stale cutoff
	mistralProbeTimeout     = 10 * time.Second
	maxMistralResponseBytes = 64 << 10
	monthlyWindowMinutes    = 30 * 24 * 60
)

// mistralBudget is one plan allowance: a currency amount plus how much of it
// has been used. Nothing else in the response is read.
type mistralBudget struct {
	UsagePercentage *float64 `json:"usage_percentage"`
	InitialBudget   float64  `json:"initial_budget"`
	Currency        string   `json:"currency"`
	ResetAt         string   `json:"reset_at"`
	PaygEnabled     bool     `json:"payg_enabled"`
}

type mistralBudgetState struct {
	usedPct float64
	limit   float64
	reset   int64
	emitted time.Time
}

// EnableMistralBudget opts in to polling Mistral's billing API for the Vibe
// and API plan allowances. The key is only ever sent to Mistral.
func (c *Collector) EnableMistralBudget(apiKey string) {
	apiKey = strings.TrimSpace(apiKey)
	if apiKey == "" {
		return
	}
	c.mistralProbe = func(ctx context.Context) ([]byte, error) {
		return fetchMistralBudget(ctx, mistralBudgetURL, apiKey)
	}
}

func fetchMistralBudget(ctx context.Context, url, apiKey string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, mistralProbeTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Accept", "application/json")
	request.Header.Set("x-api-key", apiKey)
	// Go forwards custom headers across redirects, so never follow one.
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Do(request)
	if err != nil {
		return nil, errors.New("request failed")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("status %d", response.StatusCode)
	}
	return io.ReadAll(io.LimitReader(response.Body, maxMistralResponseBytes))
}

func (c *Collector) collectMistralBudget(ctx context.Context, machineID string, now time.Time) ([]usage.RateLimitSample, map[string]mistralBudgetState) {
	if c.mistralProbe == nil || (!c.lastMistralPoll.IsZero() && now.Sub(c.lastMistralPoll) < mistralPollInterval) {
		return nil, nil
	}
	c.lastMistralPoll = now
	raw, err := c.mistralProbe(ctx)
	if err != nil {
		slog.Default().Warn("mistral_budget_error", "error", err.Error())
		return nil, nil
	}
	// Budgets decode independently so one malformed allowance keeps the other.
	var response map[string]json.RawMessage
	if json.Unmarshal(raw, &response) != nil {
		slog.Default().Warn("mistral_budget_error", "error", "unreadable response")
		return nil, nil
	}

	accountKey := c.accountKeys.ResolveMistralKey(c.home)
	var samples []usage.RateLimitSample
	states := make(map[string]mistralBudgetState)
	for _, pool := range []struct{ field, limitID, tool string }{
		{"vibe_budget", "vibe", "vibe"},
		{"api_budget", "mistral-api", "mistral-api"},
	} {
		var budget mistralBudget
		if json.Unmarshal(response[pool.field], &budget) != nil || budget.UsagePercentage == nil || budget.InitialBudget <= 0 {
			continue
		}
		used := clampPct(*budget.UsagePercentage)
		state := mistralBudgetState{usedPct: used, limit: budget.InitialBudget, emitted: now}
		var resetsAt *int64
		if reset, err := time.Parse(time.RFC3339, strings.TrimSpace(budget.ResetAt)); err == nil {
			state.reset = reset.Unix()
			resetsAt = &state.reset
		}
		c.mu.Lock()
		previous, seen := c.lastMistralState[pool.limitID]
		c.mu.Unlock()
		if seen && math.Abs(used-previous.usedPct) < 0.1 && state.limit == previous.limit &&
			state.reset == previous.reset && now.Sub(previous.emitted) < mistralHeartbeatGap {
			continue
		}
		sample := usage.RateLimitSample{
			SampleID: usage.DeterministicRateLimitID(machineID, "mistral-billing", "mistral", accountKey, pool.limitID,
				now.Format(time.RFC3339), fmt.Sprintf("%.2f:%.2f:%d", used, budget.InitialBudget, state.reset)),
			ObservedAt:           now,
			MachineID:            machineID,
			Provider:             "mistral",
			AccountKey:           accountKey,
			Tool:                 pool.tool,
			LimitID:              pool.limitID,
			PrimaryWindowMinutes: monthlyWindowMinutes,
			PrimaryUsedPercent:   &used,
			PrimaryResetsAt:      resetsAt,
			LimitAmount:          &budget.InitialBudget,
			Currency:             strings.ToUpper(strings.TrimSpace(budget.Currency)),
			Source:               "mistral-billing",
		}
		// Pay-as-you-go keeps working past the allowance, so it is not a hit.
		if used >= spentPercentCutoff && !budget.PaygEnabled {
			sample.IsHit = true
			sample.HitWindow = "unknown"
		}
		if sample.Validate() == nil {
			samples = append(samples, sample)
			states[pool.limitID] = state
		}
	}
	return samples, states
}
