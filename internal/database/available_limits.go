package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/tokemon/tokemon/internal/usage"
)

// availableLimitStaleAfter is the freshness bound for a projected window: a
// sample observed strictly more than this long before `now` is stale.
const availableLimitStaleAfter = 30 * time.Minute

// AvailableLimitWindow is one projected quota window for an account: the
// latest observation of that window across every reporting machine.
//
// UsedPct/RemainingPct are nil when the value is unknown (missing sample
// percentage, or the window's reset time has already passed) — unknown is
// never presented as 0. ResetsAt is Unix seconds (matching LiveQuotaWindow)
// and nil when the source sample carried no reset time.
type AvailableLimitWindow struct {
	Window        string   `json:"window"`
	WindowMinutes int      `json:"window_minutes"`
	LimitID       string   `json:"limit_id,omitempty"`
	UsedPct       *float64 `json:"used_pct"`
	RemainingPct  *float64 `json:"remaining_pct"`
	ResetsAt      *int64   `json:"resets_at"`
	// LimitAmount and RemainingAmount are set for windows metered in money,
	// such as the Mistral Vibe monthly allowance.
	LimitAmount     *float64 `json:"limit_amount,omitempty"`
	RemainingAmount *float64 `json:"remaining_amount,omitempty"`
	Currency        string   `json:"currency,omitempty"`
	Source          string   `json:"source,omitempty"`
	ObservedAt      string   `json:"observed_at,omitempty"`
	DataConfidence  string   `json:"data_confidence"`
	Stale           bool     `json:"stale"`
	ResetDue        bool     `json:"reset_due"`
	IsHit           bool     `json:"is_hit,omitempty"`
}

// AvailableLimitAccount is one account in the "available now" projection:
// provider + account_key (empty account_key groups are per-machine, see
// AvailableLimits) with its projected windows. Accounts known from
// detected_accounts but without any classifiable sample are returned as hint
// entries with HasSample=false and no windows so the UI can coach the user
// to enable reporting instead of silently omitting the account.
type AvailableLimitAccount struct {
	Provider     string                 `json:"provider"`
	AccountKey   string                 `json:"account_key,omitempty"`
	DisplayLabel string                 `json:"display_label,omitempty"`
	PlanName     string                 `json:"plan_name,omitempty"`
	Machines     []string               `json:"machines,omitempty"`
	HasSample    bool                   `json:"has_sample"`
	Windows      []AvailableLimitWindow `json:"windows"`
}

// normalizeDataConfidence maps a stored or ingested confidence value onto the
// two supported values. Empty (agents predating the field) and any legacy
// unexpected value fall back to "exact", matching the column default that
// backfills pre-existing rows.
func normalizeDataConfidence(value string) string {
	if strings.ToLower(strings.TrimSpace(value)) == usage.DataConfidenceEstimated {
		return usage.DataConfidenceEstimated
	}
	return usage.DataConfidenceExact
}

// classifyAvailableWindow maps a raw window length onto its canonical label:
// ~5h (280–320m, covering the 299m Codex variant) is "5h", ~7d (10000–10200m,
// mirroring the forensic weekly range) is "7d", and anything else is labelled
// by its own length (multiples of a day first, then hours, then minutes). A
// zero-length window can only be classified when the sample is an attributed
// hit, using the conventional 300m/10080m lengths.
func classifyAvailableWindow(windowMinutes int, hitSide bool, hitWindow string) (label string, minutes int, ok bool) {
	if windowMinutes > 0 {
		switch {
		case windowMinutes >= 280 && windowMinutes <= 320:
			return "5h", windowMinutes, true
		case windowMinutes >= 10000 && windowMinutes <= 10200:
			return "7d", windowMinutes, true
		default:
			return availableWindowLabel(windowMinutes), windowMinutes, true
		}
	}
	if hitSide {
		switch hitWindow {
		case "5h":
			return "5h", 300, true
		case "weekly":
			return "7d", 10080, true
		}
	}
	return "", 0, false
}

// hitMatchesAvailableWindow reports whether a sample-level hit_window label
// attributes the hit to a window classified with the given label. Attribution
// follows the window each side actually classifies as — not its primary /
// secondary position — so a weekly-only sample whose 7d window rides in the
// primary columns still claims the "weekly" hit.
func hitMatchesAvailableWindow(hitWindow, label string) bool {
	return (hitWindow == "5h" && label == "5h") || (hitWindow == "weekly" && label == "7d")
}

func availableWindowLabel(windowMinutes int) string {
	switch {
	case windowMinutes == 300:
		return "5h"
	case windowMinutes == 10080:
		return "7d"
	case windowMinutes%1440 == 0:
		return fmt.Sprintf("%dd", windowMinutes/1440)
	case windowMinutes%60 == 0:
		return fmt.Sprintf("%dh", windowMinutes/60)
	default:
		return fmt.Sprintf("%dm", windowMinutes)
	}
}

type availableLimitCandidate struct {
	window     AvailableLimitWindow
	observedAt time.Time
	machineID  string
}

// betterAvailableCandidate reports whether cand should replace the current
// winner for a window. Latest observed_at wins; ties prefer an observed
// percentage over an unknown one, then an attributed hit.
func betterAvailableCandidate(cand, current availableLimitCandidate) bool {
	if cand.observedAt.After(current.observedAt) {
		return true
	}
	if cand.observedAt.Before(current.observedAt) {
		return false
	}
	candPct := cand.window.UsedPct != nil
	curPct := current.window.UsedPct != nil
	if candPct != curPct {
		return candPct
	}
	if cand.window.IsHit != current.window.IsHit {
		return cand.window.IsHit
	}
	return false
}

// AvailableLimits projects the current headroom ("available now") view from
// rate_limit_samples as of now.
//
// Each sample carries up to two windows (primary/secondary); both are
// exploded and the latest observation per (account group, limit_id, window
// label) wins, so the same account reported by several machines merges
// per-window by recency and mixed sample shapes (5h+7d vs weekly-only) keep
// every window actually observed. Accounts with a non-empty account_key
// group by (provider, account_key); empty-key samples group by
// (provider, machine) instead of being merged blindly.
//
// A window whose resets_at is not after now is reset-due: its percentages
// are reported as unknown (null) rather than a fabricated post-reset 0%.
// A hit-only observation (no percentage, attributed hit) reports used=100 /
// remaining=0, which is the observed exhaustion at that moment. Hit
// attribution follows the window each side classifies as (a weekly-only
// primary claims the "weekly" hit); a zero-length fallback window is only
// synthesized when neither side classified as the hit window, and rows with
// no classifiable side at all are skipped. Detected
// accounts without a sample are appended as hint entries (see
// AvailableLimitAccount); detected plan names and user display aliases are
// merged onto sampled accounts too. A bare provider-only hint row (account_key
// equal to the provider, as provider-keyed sources report it) is folded into
// the keyed accounts for its provider when no sample backs it and every
// machine reporting it already reports a keyed account (see
// foldBareProviderHint). An OpenAI account's 30d window is dropped when a newer
// 5h/7d window under the same limit_id supersedes it (see
// dropSupersededCodexMonthlyWindows).
func (s *Store) AvailableLimits(ctx context.Context, now time.Time) ([]AvailableLimitAccount, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("store is nil")
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	now = now.UTC()
	nowUnix := now.Unix()

	type accum struct {
		provider       string
		accountKey     string
		machines       map[string]struct{}
		windows        map[string]availableLimitCandidate
		latestPlanType string
		planObservedAt time.Time
		detectedLabel  string
		detectedPlan   string
		hasDetected    bool
	}
	byGroup := make(map[string]*accum)
	ensure := func(provider, accountKey, machineID string) *accum {
		normProv := normalizeForensicProvider(provider)
		if normProv == "" {
			normProv = strings.ToLower(strings.TrimSpace(provider))
		}
		trimmedKey := strings.TrimSpace(accountKey)
		var groupKey string
		if trimmedKey != "" {
			groupKey = normProv + "\x00acct\x00" + strings.ToLower(trimmedKey)
		} else {
			groupKey = normProv + "\x00machine\x00" + strings.ToLower(strings.TrimSpace(machineID))
		}
		acc, ok := byGroup[groupKey]
		if !ok {
			acc = &accum{
				provider:   normProv,
				accountKey: trimmedKey,
				machines:   make(map[string]struct{}),
				windows:    make(map[string]availableLimitCandidate),
			}
			byGroup[groupKey] = acc
		} else if acc.accountKey == "" && trimmedKey != "" {
			acc.accountKey = trimmedKey
		}
		return acc
	}

	rows, err := s.readHandle().QueryContext(ctx, `SELECT
observed_at, machine_id, provider, account_key, limit_id, plan_type,
primary_window_minutes, primary_used_percent, primary_resets_at,
secondary_window_minutes, secondary_used_percent, secondary_resets_at,
is_hit, hit_window, source, data_confidence, limit_amount, currency
FROM rate_limit_samples
ORDER BY observed_at ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	for rows.Next() {
		var obsRaw, machineID, provider, accountKey, limitID, planType string
		var pWin, sWin int
		var pPct, sPct sql.NullFloat64
		var pResets, sResets sql.NullInt64
		var hitInt int
		var hitWindow, source string
		var confidence sql.NullString
		var limitAmount sql.NullFloat64
		var currency string
		if err := rows.Scan(
			&obsRaw, &machineID, &provider, &accountKey, &limitID, &planType,
			&pWin, &pPct, &pResets,
			&sWin, &sPct, &sResets,
			&hitInt, &hitWindow, &source, &confidence, &limitAmount, &currency,
		); err != nil {
			return nil, err
		}
		observedAt, err := timeParse(obsRaw)
		if err != nil {
			continue
		}
		observedAt = observedAt.UTC()
		hitWindow = strings.ToLower(strings.TrimSpace(hitWindow))
		isHit := hitInt != 0

		type side struct {
			winMin       int
			pct          sql.NullFloat64
			resets       sql.NullInt64
			label        string
			minutes      int
			classifiable bool
			hitSide      bool
		}
		sides := []side{
			{winMin: pWin, pct: pPct, resets: pResets},
			{winMin: sWin, pct: sPct, resets: sResets},
		}
		for i := range sides {
			if label, minutes, ok := classifyAvailableWindow(sides[i].winMin, false, ""); ok {
				sides[i].label, sides[i].minutes, sides[i].classifiable = label, minutes, ok
			}
			if isHit && sides[i].classifiable && hitMatchesAvailableWindow(hitWindow, sides[i].label) {
				sides[i].hitSide = true
			}
		}
		// Zero-length fallback: only synthesize a window for an attributed
		// hit when neither side already classified as the hit window, so a
		// weekly-only primary hit never spawns a duplicate reset-less 7d
		// candidate that clobbers resets_at / reset_due. The positional
		// convention (5h → primary, weekly → secondary) applies only here.
		if isHit && !sides[0].hitSide && !sides[1].hitSide {
			for i := range sides {
				if sides[i].classifiable {
					continue
				}
				wantHit := "weekly"
				if i == 0 {
					wantHit = "5h"
				}
				if hitWindow != wantHit {
					continue
				}
				if label, minutes, ok := classifyAvailableWindow(0, true, hitWindow); ok {
					sides[i].label, sides[i].minutes, sides[i].classifiable, sides[i].hitSide = label, minutes, ok, true
				}
				break
			}
		}
		// Skip rows where no side classifies (e.g. hit_window="unknown"
		// with zero-length windows): they must not create ghost accounts
		// with no windows or machines. Detected accounts for the same
		// account still surface below as clean hint entries.
		if !sides[0].classifiable && !sides[1].classifiable {
			continue
		}
		acc := ensure(provider, accountKey, machineID)
		if planType != "" && !observedAt.Before(acc.planObservedAt) {
			acc.latestPlanType = strings.TrimSpace(planType)
			acc.planObservedAt = observedAt
		}
		for i, sd := range sides {
			if !sd.classifiable {
				continue
			}
			label, minutes := sd.label, sd.minutes
			resetDue := sd.resets.Valid && sd.resets.Int64 > 0 && sd.resets.Int64 <= nowUnix
			var used, remaining *float64
			switch {
			case resetDue:
				// The window already reset; a fresh percentage is unknown,
				// so report unknown rather than a fake 0% used.
			case sd.pct.Valid:
				u := sd.pct.Float64
				if u < 0 {
					u = 0
				} else if u > 100 {
					u = 100
				}
				r := 100 - u
				used, remaining = &u, &r
			case sd.hitSide:
				u, r := 100.0, 0.0
				used, remaining = &u, &r
			}
			var resetsAt *int64
			if sd.resets.Valid && sd.resets.Int64 > 0 {
				v := sd.resets.Int64
				resetsAt = &v
			}
			win := AvailableLimitWindow{
				Window:         label,
				WindowMinutes:  minutes,
				LimitID:        strings.TrimSpace(limitID),
				UsedPct:        used,
				RemainingPct:   remaining,
				ResetsAt:       resetsAt,
				Source:         strings.TrimSpace(source),
				ObservedAt:     observedAt.Format(time.RFC3339Nano),
				DataConfidence: normalizeDataConfidence(confidence.String),
				Stale:          now.Sub(observedAt) > availableLimitStaleAfter,
				ResetDue:       resetDue,
				IsHit:          sd.hitSide,
			}
			if i == 0 && limitAmount.Valid {
				limit := limitAmount.Float64
				win.LimitAmount, win.Currency = &limit, currency
				if remaining != nil {
					left := limit * *remaining / 100
					win.RemainingAmount = &left
				}
			}
			key := win.LimitID + "\x1f" + label
			cand := availableLimitCandidate{window: win, observedAt: observedAt, machineID: strings.TrimSpace(machineID)}
			if existing, exists := acc.windows[key]; !exists || betterAvailableCandidate(cand, existing) {
				acc.windows[key] = cand
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()

	// Left-join detected_accounts: merge plan/alias/machine metadata onto
	// sampled accounts and append hint entries for accounts with no sample.
	detected, err := s.ListDetectedAccounts(ctx)
	if err != nil {
		return nil, err
	}
	for _, det := range detected {
		if strings.TrimSpace(det.AccountKey) == "" {
			continue
		}
		acc := ensure(det.Provider, det.AccountKey, "")
		acc.hasDetected = true
		acc.detectedLabel = det.DisplayLabel
		acc.detectedPlan = det.PlanName
		for _, m := range det.Machines {
			if m != "" {
				acc.machines[m] = struct{}{}
			}
		}
	}

	aliases, _ := s.DisplayAliases(ctx)
	acctAliases := accountAliasLookup(aliases)

	groups := make([]*accum, 0, len(byGroup))
	for _, acc := range byGroup {
		for _, cand := range acc.windows {
			if cand.machineID != "" {
				acc.machines[cand.machineID] = struct{}{}
			}
		}
		// Drop a Codex monthly window that a newer short window supersedes
		// after the machines are collected, so the group still reports every
		// machine that sampled the account.
		dropSupersededCodexMonthlyWindows(acc.provider, acc.windows)
		groups = append(groups, acc)
	}
	// Machines that already report a keyed account for a provider decide
	// whether a bare provider-only hint row for that provider is folded away.
	keyedMachines := make(map[string]map[string]struct{}, len(groups))
	for _, acc := range groups {
		if !usage.KeyedAccountKey(acc.provider, acc.accountKey) {
			continue
		}
		byProvider, ok := keyedMachines[acc.provider]
		if !ok {
			byProvider = make(map[string]struct{}, len(acc.machines))
			keyedMachines[acc.provider] = byProvider
		}
		for machine := range acc.machines {
			byProvider[machine] = struct{}{}
		}
	}

	out := make([]AvailableLimitAccount, 0, len(groups))
	for _, acc := range groups {
		if foldBareProviderHint(acc.provider, acc.accountKey, len(acc.windows) > 0, acc.machines, keyedMachines) {
			continue
		}
		account := AvailableLimitAccount{
			Provider:   acc.provider,
			AccountKey: acc.accountKey,
			PlanName:   acc.detectedPlan,
			Machines:   sortedStringSet(acc.machines),
			Windows:    []AvailableLimitWindow{},
		}
		if account.PlanName == "" {
			account.PlanName = acc.latestPlanType
		}
		switch {
		case acc.detectedLabel != "":
			account.DisplayLabel = acc.detectedLabel
		case acc.accountKey != "":
			account.DisplayLabel = resolveAccountDisplayLabel(acc.provider, acc.accountKey, acctAliases)
		default:
			account.DisplayLabel = resolveAccountDisplayLabel(acc.provider, "", acctAliases)
			if len(account.Machines) == 1 {
				account.DisplayLabel += " · " + account.Machines[0]
			}
		}
		cands := make([]availableLimitCandidate, 0, len(acc.windows))
		for _, cand := range acc.windows {
			cands = append(cands, cand)
		}
		sort.Slice(cands, func(i, j int) bool {
			a, b := cands[i].window, cands[j].window
			if a.WindowMinutes != b.WindowMinutes {
				return a.WindowMinutes < b.WindowMinutes
			}
			if a.LimitID != b.LimitID {
				return a.LimitID < b.LimitID
			}
			return a.Window < b.Window
		})
		for _, cand := range cands {
			account.Windows = append(account.Windows, cand.window)
		}
		account.HasSample = len(account.Windows) > 0
		if strings.EqualFold(acc.provider, "openai") && strings.EqualFold(acc.latestPlanType, "free") && codexMonthlyOnly(account.Windows) {
			// A 30d-only Codex sample with plan_type="free" is authoritative
			// even if another machine still caches a stale paid auth token.
			account.PlanName = "ChatGPT Free"
		}
		out = append(out, account)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Provider != out[j].Provider {
			return out[i].Provider < out[j].Provider
		}
		if out[i].AccountKey != out[j].AccountKey {
			return out[i].AccountKey < out[j].AccountKey
		}
		am, bm := "", ""
		if len(out[i].Machines) > 0 {
			am = out[i].Machines[0]
		}
		if len(out[j].Machines) > 0 {
			bm = out[j].Machines[0]
		}
		return am < bm
	})
	return out, nil
}

// foldBareProviderHint reports whether a group is a bare provider-only hint
// row that keyed accounts already speak for, so emitting it would only repeat
// a provider "No live data" entry next to the accounts it belongs to. The row
// must carry no sample, name the provider as its account key ("openai" rather
// than "openai-652982ec"), and report at least one machine — every one of them
// reporting a keyed account for that provider. A bare row is kept when it has
// a sample (real data, not a hint), when any machine has no keyed sibling (the
// only trace of that provider's login), or when it reports no machine at all.
func foldBareProviderHint(provider, accountKey string, hasSample bool, machines map[string]struct{}, keyedMachines map[string]map[string]struct{}) bool {
	if hasSample || len(machines) == 0 || !usage.BareProviderAccountKey(provider, accountKey) {
		return false
	}
	keyed := keyedMachines[provider]
	if len(keyed) == 0 {
		return false
	}
	for machine := range machines {
		if _, ok := keyed[machine]; !ok {
			return false
		}
	}
	return true
}

// dropSupersededCodexMonthlyWindows deletes, in place, every 30d Codex window
// that a newer 5h or 7d window under the same limit_id supersedes.
//
// Codex reports a 30d window only on the Free plan, and nothing refreshes it
// after an upgrade: the last Free-era sample otherwise lingers in
// rate_limit_samples for months next to the live 5h/7d windows and pollutes the
// raw /api/v1/limits/available and get_available_limits payloads even though
// the dashboard panel already ignores it. Recency alone decides, so a 30d
// window newer than every short window — Codex downgraded back to Free — is
// kept. Only provider openai is touched, so metered monthly windows such as
// Mistral's vibe/api_budget allowance are never affected.
func dropSupersededCodexMonthlyWindows(provider string, windows map[string]availableLimitCandidate) {
	if !strings.EqualFold(strings.TrimSpace(provider), "openai") {
		return
	}
	newestShort := make(map[string]time.Time)
	for _, cand := range windows {
		switch cand.window.Window {
		case "5h", "7d":
			if cand.observedAt.After(newestShort[cand.window.LimitID]) {
				newestShort[cand.window.LimitID] = cand.observedAt
			}
		}
	}
	if len(newestShort) == 0 {
		return
	}
	for key, cand := range windows {
		if cand.window.Window != "30d" {
			continue
		}
		if newest, ok := newestShort[cand.window.LimitID]; ok && cand.observedAt.Before(newest) {
			delete(windows, key)
		}
	}
}

// codexMonthlyOnly reports whether an OpenAI/Codex account has a live 30d
// window and no live 5h or 7d window.
func codexMonthlyOnly(windows []AvailableLimitWindow) bool {
	hasMonthly := false
	for _, w := range windows {
		if w.RemainingPct == nil || w.ResetDue {
			continue
		}
		switch w.Window {
		case "30d":
			hasMonthly = true
		case "5h", "7d":
			return false
		}
	}
	return hasMonthly
}
