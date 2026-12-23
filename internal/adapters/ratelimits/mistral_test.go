package ratelimits

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestMistralBudgetSamples(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	body := `{"vibe_budget":{"usage_percentage":38,"initial_budget":30,"currency":"usd","reset_at":"2027-01-01T00:00:00Z"},` +
		`"api_budget":{"usage_percentage":"broken","initial_budget":10,"currency":"USD"}}`
	collector := NewCollector(t.TempDir())
	collector.nowFunc = func() time.Time { return now }
	collector.mistralProbe = func(context.Context) ([]byte, error) { return []byte(body), nil }
	collect := func() int {
		t.Helper()
		samples, commit, err := collector.Collect(context.Background(), "m1")
		if err != nil {
			t.Fatal(err)
		}
		collector.Commit(commit)
		if len(samples) > 0 {
			s := samples[0]
			if s.LimitID != "vibe" || s.PrimaryWindowMinutes != 43200 || s.LimitAmount == nil || *s.LimitAmount != 30 || s.Currency != "USD" || s.PrimaryResetsAt == nil {
				t.Fatalf("vibe sample = %+v", s)
			}
		}
		return len(samples)
	}
	if got := collect(); got != 1 {
		t.Fatalf("samples = %d, want the vibe budget despite a malformed api budget", got)
	}
	now = now.Add(mistralPollInterval)
	if got := collect(); got != 0 {
		t.Fatalf("unchanged budget re-emitted %d samples", got)
	}
	now = now.Add(mistralHeartbeatGap)
	if got := collect(); got != 1 {
		t.Fatalf("heartbeat samples = %d, want 1", got)
	}
}

func TestMistralBudgetHitRespectsPayg(t *testing.T) {
	for _, tc := range []struct {
		payg string
		hit  bool
	}{{"false", true}, {"true", false}} {
		collector := NewCollector(t.TempDir())
		collector.mistralProbe = func(context.Context) ([]byte, error) {
			return []byte(`{"vibe_budget":{"usage_percentage":140,"initial_budget":30,"currency":"EUR","payg_enabled":` + tc.payg + `}}`), nil
		}
		samples, _ := collector.collectMistralBudget(context.Background(), "m1", time.Now().UTC())
		if len(samples) != 1 || samples[0].IsHit != tc.hit || *samples[0].PrimaryUsedPercent != 100 {
			t.Errorf("payg=%s samples = %+v", tc.payg, samples)
		}
	}
}

func TestMistralBudgetFailureIsNotZero(t *testing.T) {
	collector := NewCollector(t.TempDir())
	collector.mistralProbe = func(context.Context) ([]byte, error) { return nil, errors.New("status 403") }
	if samples, _ := collector.collectMistralBudget(context.Background(), "m1", time.Now()); samples != nil {
		t.Fatalf("failed probe produced samples: %+v", samples)
	}
}

func TestFetchMistralBudgetNeverForwardsKeyOnRedirect(t *testing.T) {
	leaked := false
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { leaked = true }))
	defer other.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") != "test-key" {
			t.Errorf("missing api key header")
		}
		http.Redirect(w, r, other.URL, http.StatusFound)
	}))
	defer server.Close()
	if _, err := fetchMistralBudget(context.Background(), server.URL, "test-key"); err == nil || leaked {
		t.Fatalf("err = %v leaked = %v, want an error and no redirect", err, leaked)
	}
}

func TestCodexMonthlyHitIsNotWeekly(t *testing.T) {
	spent := 100.0
	if got := classifyCodexHitWindow(43200, &spent, 0, nil); got != "unknown" {
		t.Fatalf("30-day hit classified as %q", got)
	}
}
