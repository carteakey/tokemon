package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/tokemon/tokemon/internal/catalog"
	"github.com/tokemon/tokemon/internal/database"
	"github.com/tokemon/tokemon/internal/usage"
)

func TestAvailableLimitsAPI(t *testing.T) {
	cat, err := catalog.Load(filepath.Join("..", "..", "catalog", "models.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	store, err := database.Open(t.TempDir()+"/tokemon.db", cat)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	now := time.Now().UTC().Truncate(time.Second)
	reset5h := now.Add(2 * time.Hour).Unix()
	reset7d := now.Add(72 * time.Hour).Unix()
	used := 35.0
	weeklyUsed := 60.0
	sample := usage.RateLimitSample{
		SampleID:               usage.DeterministicRateLimitID("m1", "codex-rollout", "openai", "openai-a96f03a9", "codex", now.Format(time.RFC3339Nano), "1"),
		ObservedAt:             now,
		MachineID:              "m1",
		Provider:               "openai",
		AccountKey:             "openai-a96f03a9",
		Tool:                   "codex",
		LimitID:                "codex",
		PrimaryWindowMinutes:   300,
		PrimaryUsedPercent:     &used,
		PrimaryResetsAt:        &reset5h,
		SecondaryWindowMinutes: 10080,
		SecondaryUsedPercent:   &weeklyUsed,
		SecondaryResetsAt:      &reset7d,
		Source:                 "codex-rollout",
		DataConfidence:         usage.DataConfidenceEstimated,
	}
	if _, err := store.IngestRateLimits(context.Background(), []usage.RateLimitSample{sample}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertDetectedAccounts(context.Background(), "m1", []usage.DetectedAccount{
		{Provider: "github", Tool: "copilot", AccountKey: "github-1234abcd", PlanName: "GitHub Copilot"},
	}); err != nil {
		t.Fatal(err)
	}

	srv, err := NewWithConfig(store, Config{DashboardToken: testDashboardToken})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	handler := srv.Handler()

	// Unauthenticated requests are rejected by the dashboard wrapper, the
	// same as /api/v1/quotas.
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/limits/available", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status = %d, want 401: %s", rec.Code, rec.Body.String())
	}

	req := httptest.NewRequest(http.MethodGet, "/api/v1/limits/available", nil)
	req.Header.Set("Authorization", "Bearer "+testDashboardToken)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}

	var accounts []database.AvailableLimitAccount
	if err := json.Unmarshal(rec.Body.Bytes(), &accounts); err != nil {
		t.Fatalf("decode: %v (%s)", err, rec.Body.String())
	}
	if len(accounts) != 2 {
		t.Fatalf("accounts = %d, want 2 (sampled + detected hint): %+v", len(accounts), accounts)
	}
	var openai, github *database.AvailableLimitAccount
	for i := range accounts {
		switch accounts[i].Provider {
		case "openai":
			openai = &accounts[i]
		case "github":
			github = &accounts[i]
		}
	}
	if openai == nil || github == nil {
		t.Fatalf("missing openai/github account in %+v", accounts)
	}
	if !openai.HasSample || len(openai.Windows) != 2 {
		t.Fatalf("openai account = %+v, want sampled with 2 windows", *openai)
	}
	w5h := openai.Windows[0]
	if w5h.Window != "5h" || w5h.UsedPct == nil || *w5h.UsedPct != 35 || w5h.RemainingPct == nil || *w5h.RemainingPct != 65 {
		t.Fatalf("5h window = %+v, want 5h used 35 remaining 65", w5h)
	}
	if w5h.DataConfidence != "estimated" || w5h.ResetsAt == nil || *w5h.ResetsAt != reset5h || w5h.Source != "codex-rollout" || w5h.Stale || w5h.ResetDue {
		t.Fatalf("5h window metadata = %+v, want estimated/reset/source, not stale/reset-due", w5h)
	}
	if openai.Windows[1].Window != "7d" || openai.Windows[1].RemainingPct == nil || *openai.Windows[1].RemainingPct != 40 {
		t.Fatalf("7d window = %+v, want 7d remaining 40", openai.Windows[1])
	}
	if github.HasSample || len(github.Windows) != 0 || github.PlanName != "GitHub Copilot" {
		t.Fatalf("detected-only hint = %+v, want has_sample=false with plan", *github)
	}

	// The existing quotas endpoint remains untouched and functional.
	req = httptest.NewRequest(http.MethodGet, "/api/v1/quotas", nil)
	req.Header.Set("Authorization", "Bearer "+testDashboardToken)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("/api/v1/quotas status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
}
