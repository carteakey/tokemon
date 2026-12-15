package api

import (
	"net/http"
	"time"

	"github.com/tokemon/tokemon/internal/database"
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
