package api

import (
	"fmt"
	"math"
	"net/http"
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

func availableWindowResetLabel(w database.AvailableLimitWindow) string {
	return availableWindowResetLabelAt(w, time.Now().UTC())
}

func availableWindowResetLabelAt(w database.AvailableLimitWindow, now time.Time) string {
	if w.ResetDue {
		return "Reset passed · awaiting sample"
	}
	if w.ResetsAt == nil || *w.ResetsAt <= 0 {
		return "Reset time unavailable"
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

func availableWindowObservedLabel(observedAt string) string {
	return availableWindowObservedLabelAt(observedAt, time.Now().UTC())
}

func availableWindowObservedLabelAt(observedAt string, now time.Time) string {
	raw := strings.TrimSpace(observedAt)
	if raw == "" {
		return ""
	}
	ts, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		ts, err = time.Parse(time.RFC3339, raw)
		if err != nil {
			return ""
		}
	}
	age := now.Sub(ts)
	if age < 0 {
		age = 0
	}
	return "Updated " + durationLabel(age.Milliseconds()) + " ago"
}

func availableWindowBarWidth(rem *float64) float64 {
	if rem == nil {
		return 0
	}
	v := *rem
	if v <= 0 {
		return 0
	}
	if v < 2 {
		return 2
	}
	if v > 100 {
		return 100
	}
	return v
}

func availableWindowLevelClass(w database.AvailableLimitWindow) string {
	if w.ResetDue || w.RemainingPct == nil {
		return "unknown"
	}
	if w.IsHit || *w.RemainingPct <= 15 {
		return "low"
	}
	if *w.RemainingPct <= 35 {
		return "mid"
	}
	return ""
}

func availableWindowAriaLabel(w database.AvailableLimitWindow) string {
	parts := make([]string, 0, 4)
	switch {
	case w.ResetDue:
		parts = append(parts, "reset passed, awaiting sample")
	case w.RemainingPct != nil:
		parts = append(parts, fmt.Sprintf("%.0f percent remaining", *w.RemainingPct))
	default:
		parts = append(parts, "remaining percentage unavailable")
	}
	if !w.ResetDue && w.ResetsAt != nil && *w.ResetsAt > 0 {
		parts = append(parts, strings.ToLower(availableWindowResetLabel(w)))
	}
	if w.Stale {
		parts = append(parts, "stale sample")
	}
	if w.DataConfidence == usage.DataConfidenceEstimated {
		parts = append(parts, "estimated")
	}
	return w.Window + " window: " + strings.Join(parts, ", ")
}

func availableShowLimitID(acct database.AvailableLimitAccount, limitID string) bool {
	trimmed := strings.TrimSpace(limitID)
	if trimmed == "" {
		return false
	}
	first := ""
	for _, w := range acct.Windows {
		id := strings.TrimSpace(w.LimitID)
		if id == "" {
			continue
		}
		if first == "" {
			first = id
		} else if id != first {
			return true
		}
	}
	return false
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

func derefFloat(v *float64) float64 {
	if v == nil {
		return 0
	}
	return *v
}

func derefInt64(v *int64) int64 {
	if v == nil {
		return 0
	}
	return *v
}
