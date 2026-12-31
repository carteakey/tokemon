package api

import (
	"fmt"
	"math"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/tokemon/tokemon/internal/database"
	"github.com/tokemon/tokemon/internal/usage"
)

// availableLimitsAPI serves the "available now" projection: normalized
// accounts, each with its latest per-window headroom. It is deliberately
// independent of /api/v1/quotas (operator-configured monthly budgets) and of
// the forensic endpoints.
func (s *Server) availableLimitsAPI(w http.ResponseWriter, r *http.Request) {
	started := time.Now()
	accounts, err := s.store.AvailableLimits(r.Context(), time.Now())
	s.metrics.observeDB(started)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if accounts == nil {
		accounts = []database.AvailableLimitAccount{}
	}
	writeJSON(w, http.StatusOK, accounts)
}

// limitsPanel is the "Available now" view: one row per usable quota pool, with
// everything that has no live number folded into Waiting.
type limitsPanel struct {
	Rows    []limitRow
	Waiting []limitWaiting
	Ready   int
	Spent   int
}

// limitBar is a single live window bar rendered inside a pool row (for example
// 5h and Week side by side).
type limitBar struct {
	Window   string
	Value    string
	Known    bool
	Of       string
	Fill     float64
	Level    string // "", "mid", "low"
	Spent    bool
	Reset    string
	ResetsAt int64
	Note     string // inline sample caveats: age when stale, "estimated"
	// Title carries the sample age on hover when Note drops it. A spent bar
	// whose reset is still ahead stays put until that reset, so a repeated
	// "seen Nd ago" there is noise the operator only needs on demand.
	Title string
}

// limitRow describes a pool by its tightest window, since that is the one that
// decides whether the account can be used right now, and carries Bars for every
// live window so multi-window pools render side by side.
type limitRow struct {
	Provider string
	Label    string
	Pool     string
	Plan     string
	Machines string
	Window   string
	Value    string
	Of       string
	Fill     float64
	Level    string // "", "mid", "low"
	Spent    bool
	Reset    string
	ResetsAt int64
	Bars     []limitBar
	Others   string // the pool's remaining windows, e.g. "5h 98%"
	Note     string // sample caveats: age when stale, "estimated"
}

type limitWaiting struct {
	Provider string
	Label    string
	Plan     string
	Note     string
}

func buildLimitsPanel(accounts []database.AvailableLimitAccount, machineAliases map[string]string, now time.Time) limitsPanel {
	var panel limitsPanel
	for _, account := range accounts {
		label := account.DisplayLabel
		if label == "" || strings.EqualFold(label, account.Provider) {
			label = providerDisplayLabel(account.Provider)
		}
		var order []string
		pools := make(map[string][]database.AvailableLimitWindow)
		for _, window := range account.Windows {
			if _, seen := pools[window.LimitID]; !seen {
				order = append(order, window.LimitID)
			}
			pools[window.LimitID] = append(pools[window.LimitID], window)
		}
		before := len(panel.Rows)
		for _, limitID := range order {
			row, ok := limitRowFor(pools[limitID], now)
			if !ok {
				continue
			}
			row.Provider, row.Label, row.Plan = account.Provider, label, account.PlanName
			row.Machines = availableMachineNames(machineAliases, account.Machines)
			if len(order) > 1 || row.Of != "" {
				row.Pool = database.LimitPoolLabel(limitID)
			}
			panel.Rows = append(panel.Rows, row)
			if row.Spent {
				panel.Spent++
			} else {
				panel.Ready++
			}
		}
		if len(panel.Rows) == before {
			panel.Waiting = append(panel.Waiting, limitWaiting{
				Provider: account.Provider, Label: label, Plan: account.PlanName, Note: limitWaitingNote(account, now),
			})
		}
	}
	// Usable pools first; used-up pools in the order they come back.
	sort.SliceStable(panel.Rows, func(i, j int) bool {
		a, b := panel.Rows[i], panel.Rows[j]
		if a.Spent != b.Spent {
			return !a.Spent
		}
		return a.Spent && a.ResetsAt != 0 && (b.ResetsAt == 0 || a.ResetsAt < b.ResetsAt)
	})
	return panel
}

// limitRowFor reports ok=false when no window in the pool has a live number.
func limitRowFor(windows []database.AvailableLimitWindow, now time.Time) (limitRow, bool) {
	tightest := -1
	for i, window := range windows {
		// Windows are ordered shortest first, so ties go to the longer one.
		if limitWindowLive(window, now) && (tightest < 0 || *window.RemainingPct <= *windows[tightest].RemainingPct) {
			tightest = i
		}
	}
	if tightest < 0 {
		return limitRow{}, false
	}
	row := limitRowFromWindow(windows[tightest], now)
	observed := observedTime(windows[tightest].ObservedAt)
	if !row.Spent {
		var others []string
		for i, other := range windows {
			switch {
			case i == tightest:
			case limitWindowLive(other, now):
				others = append(others, fmt.Sprintf("%s %.0f%%", limitWindowName(other.Window), *other.RemainingPct))
			case observed.Sub(observedTime(other.ObservedAt)) < 24*time.Hour:
				// Keep a recently reset window visible as unknown; older ones
				// belong to a plan or window shape that no longer reports.
				others = append(others, limitWindowName(other.Window)+" —")
			}
		}
		row.Others = strings.Join(others, " · ")
	}
	row.Bars = limitBarsFor(windows, now)
	return row, true
}

// limitBarsFor keeps the common 5h/7d pair stable. A pool that has either
// live short window gets both slots, with an expired or missing counterpart
// rendered as unknown. Other window shapes retain the older standalone layout.
func limitBarsFor(windows []database.AvailableLimitWindow, now time.Time) []limitBar {
	byName := make(map[string]database.AvailableLimitWindow, len(windows))
	hasLivePair := false
	for _, window := range windows {
		if _, exists := byName[window.Window]; !exists {
			byName[window.Window] = window
		}
		if (window.Window == "5h" || window.Window == "7d") && limitWindowLive(window, now) {
			hasLivePair = true
		}
	}
	if !hasLivePair {
		bars := make([]limitBar, 0, len(windows))
		for _, window := range windows {
			if limitWindowLive(window, now) {
				bars = append(bars, limitBarFor(window, now))
			}
		}
		return bars
	}

	bars := make([]limitBar, 0, len(windows))
	for _, name := range []string{"5h", "7d"} {
		window, ok := byName[name]
		if ok && limitWindowLive(window, now) {
			bars = append(bars, limitBarFor(window, now))
			continue
		}
		bar := limitBar{Window: limitWindowName(name), Value: "Unknown"}
		if ok {
			bar.Reset = availableWindowResetLabelAt(window, now)
		}
		bars = append(bars, bar)
	}
	for _, window := range windows {
		if window.Window == "5h" || window.Window == "7d" || !limitWindowLive(window, now) {
			continue
		}
		bars = append(bars, limitBarFor(window, now))
	}
	return bars
}

func limitRowFromWindow(window database.AvailableLimitWindow, now time.Time) limitRow {
	bar := limitBarFor(window, now)
	return limitRow{
		Window:   bar.Window,
		Value:    bar.Value,
		Of:       bar.Of,
		Fill:     bar.Fill,
		Level:    bar.Level,
		Spent:    bar.Spent,
		Reset:    bar.Reset,
		ResetsAt: bar.ResetsAt,
		Note:     bar.Note,
	}
}

func limitBarFor(window database.AvailableLimitWindow, now time.Time) limitBar {
	remaining := *window.RemainingPct
	bar := limitBar{
		Window: limitWindowName(window.Window),
		Value:  fmt.Sprintf("%.0f%%", remaining),
		Known:  true,
		Fill:   remaining,
		Spent:  window.IsHit || remaining < 1,
		Reset:  availableWindowResetLabelAt(window, now),
	}
	if window.ResetsAt != nil {
		bar.ResetsAt = *window.ResetsAt
	}
	if window.LimitAmount != nil && window.RemainingAmount != nil {
		bar.Value = currencyAmount(*window.RemainingAmount, window.Currency)
		bar.Of = currencyAmount(*window.LimitAmount, window.Currency)
	}
	switch {
	case bar.Spent || remaining <= 15:
		bar.Level = "low"
	case remaining <= 35:
		bar.Level = "mid"
	}
	var notes []string
	if window.Stale {
		age := coarseAge(now.Sub(observedTime(window.ObservedAt))) + " ago"
		if bar.Spent && bar.ResetsAt > now.Unix() {
			bar.Title = "Observed " + age
		} else {
			notes = append(notes, "seen "+age)
		}
	}
	if window.DataConfidence == usage.DataConfidenceEstimated {
		notes = append(notes, "estimated")
	}
	bar.Note = strings.Join(notes, " · ")
	return bar
}

// limitWindowLive reports whether a window still says something about now. A
// sample without a reset time expires once it is older than its own window.
func limitWindowLive(window database.AvailableLimitWindow, now time.Time) bool {
	if window.RemainingPct == nil {
		return false
	}
	return window.ResetsAt != nil || now.Sub(observedTime(window.ObservedAt)) <= time.Duration(window.WindowMinutes)*time.Minute
}

func limitWaitingNote(account database.AvailableLimitAccount, now time.Time) string {
	var latest time.Time
	for _, window := range account.Windows {
		if observed := observedTime(window.ObservedAt); observed.After(latest) {
			latest = observed
		}
	}
	switch {
	case account.Provider == "anthropic" && !latest.IsZero() && now.Sub(latest) > 24*time.Hour:
		// Without a live source, only limit-hit messages are ever seen.
		return "Set TOKEMON_CLAUDE_LIMITS on one agent for live limits · last seen " + coarseAge(now.Sub(latest)) + " ago"
	case !latest.IsZero():
		return "Last seen " + coarseAge(now.Sub(latest)) + " ago"
	case account.Provider == "mistral" && strings.HasPrefix(account.AccountKey, "mistral-"):
		return "Set TOKEMON_MISTRAL_API_KEY or TOKEMON_MISTRAL_BROWSER on one agent to track credits"
	case account.Provider == "anthropic":
		return "Set TOKEMON_CLAUDE_LIMITS on one agent to track limits"
	default:
		return "No quota reported"
	}
}

func limitWindowName(window string) string {
	switch window {
	case "7d":
		return "Week"
	case "30d":
		return "Month"
	default:
		return window
	}
}

func currencyAmount(amount float64, currency string) string {
	switch currency {
	case "USD":
		return money(amount)
	case "EUR":
		return "€" + strings.TrimPrefix(money(amount), "$")
	default:
		return strings.TrimPrefix(money(amount), "$") + " " + currency
	}
}

func observedTime(raw string) time.Time {
	observed, _ := time.Parse(time.RFC3339Nano, raw)
	return observed
}

func coarseAge(age time.Duration) string {
	switch {
	case age >= 24*time.Hour:
		return fmt.Sprintf("%dd", int(age.Hours()/24))
	case age >= time.Hour:
		return fmt.Sprintf("%dh", int(age.Hours()))
	default:
		return fmt.Sprintf("%dm", max(1, int(age.Minutes())))
	}
}

func availableWindowResetLabelAt(w database.AvailableLimitWindow, now time.Time) string {
	if w.ResetDue {
		return "Reset passed · awaiting sample"
	}
	if w.ResetsAt == nil || *w.ResetsAt <= 0 {
		return ""
	}
	rem := time.Unix(*w.ResetsAt, 0).Sub(now)
	if rem <= 0 {
		return "Reset passed · awaiting sample"
	}
	if rem >= 24*time.Hour {
		days := int(rem.Hours() / 24)
		hours := int(rem.Hours()) % 24
		return fmt.Sprintf("Resets in %dd %dh", days, hours)
	}
	if rem >= time.Hour {
		hours := int(rem.Hours())
		mins := int(rem.Minutes()) % 60
		return fmt.Sprintf("Resets in %dh %dm", hours, mins)
	}
	mins := int(math.Ceil(rem.Minutes()))
	if mins < 1 {
		mins = 1
	}
	return fmt.Sprintf("Resets in %dm", mins)
}

func availableMachineNames(aliases map[string]string, machines []string) string {
	if len(machines) == 0 {
		return ""
	}
	names := make([]string, 0, len(machines))
	for _, m := range machines {
		if name := strings.TrimSpace(machineDisplayName(aliases, m)); name != "" {
			names = append(names, name)
		}
	}
	return strings.Join(names, ", ")
}
