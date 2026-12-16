package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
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

func TestOverviewAvailableNowTopFoldAndFilterScope(t *testing.T) {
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
	futureReset := now.Add(2*time.Hour + 15*time.Minute).Unix()
	pastReset := now.Add(-10 * time.Minute).Unix()
	used35 := 35.0
	staleUsed80 := 80.0
	if _, err := store.Ingest(context.Background(), []usage.Event{{
		SchemaVersion: usage.SchemaVersion,
		EventID:       "ov-top-fold-1",
		Timestamp:     now.Add(-5 * time.Minute),
		MachineID:     "mac-studio",
		Project:       "tokemon",
		Provider:      "openai",
		Model:         "gpt-5",
		Tool:          "codex",
		SessionID:     "sess-top-1",
		InputTokens:   usage.Int64(600),
		OutputTokens:  usage.Int64(400),
		TotalTokens:   usage.Int64(1000),
		TokenAccuracy: usage.AccuracyReported,
		Source:        usage.Source{Adapter: "codex", AdapterVersion: "1"},
	}}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.IngestRateLimits(context.Background(), []usage.RateLimitSample{
		{
			SampleID:             usage.DeterministicRateLimitID("mac-studio", "codex-rollout", "openai", "openai-acct-1", "codex", now.Add(-3*time.Minute).Format(time.RFC3339Nano), "1"),
			ObservedAt:           now.Add(-3 * time.Minute),
			MachineID:            "mac-studio",
			Provider:             "openai",
			AccountKey:           "openai-acct-1",
			Tool:                 "codex",
			LimitID:              "codex",
			PlanType:             "pro",
			PrimaryWindowMinutes: 300,
			PrimaryUsedPercent:   &used35,
			PrimaryResetsAt:      &futureReset,
			Source:               "codex-rollout",
			DataConfidence:       usage.DataConfidenceEstimated,
		},
		{
			SampleID:             usage.DeterministicRateLimitID("mac-studio", "claude-statusline", "anthropic", "anthropic-acct-1", "claude", now.Add(-2*time.Hour).Format(time.RFC3339Nano), "1"),
			ObservedAt:           now.Add(-2 * time.Hour),
			MachineID:            "mac-studio",
			Provider:             "anthropic",
			AccountKey:           "anthropic-acct-1",
			Tool:                 "claude-code",
			LimitID:              "claude",
			PlanType:             "max",
			PrimaryWindowMinutes: 300,
			PrimaryUsedPercent:   &staleUsed80,
			PrimaryResetsAt:      &pastReset,
			Source:               "claude-statusline",
			DataConfidence:       usage.DataConfidenceExact,
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertDetectedAccounts(context.Background(), "mac-studio", []usage.DetectedAccount{
		{Provider: "github", Tool: "copilot", AccountKey: "github-hint-1", PlanName: "GitHub Copilot"},
	}); err != nil {
		t.Fatal(err)
	}

	srv, err := NewWithConfig(store, Config{DashboardToken: testDashboardToken})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	handler := testHandler(srv)

	// Unfiltered Overview (/): Available now renders sampled accounts, badges,
	// reset countdown, reset-due without fake 100%, and detected-account hint.
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / status = %d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		`Lifetime tokens <span class="power-scope">· all machines</span>`,
		`data-view-id="ov.hero"`,
		`data-view-id="ov.stats"`,
		`data-view-id="ov.limits"`,
		`id="quota-title">Available now</h2>`,
		`href="/plans">History &rarr;</a>`,
		`data-avail-limits`,
		`65%`,
		`Estimated`,
		`Exact`,
		`Stale`,
		`Reset due`,
		`Reset passed · awaiting sample`,
		`data-resets-at=`,
		`Resets in 2h`,
		`GitHub Copilot`,
		`no rate-limit samples yet`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("GET / missing %q", want)
		}
	}
	for _, forbidden := range []string{
		`Filters apply below`,
		`Top machine`,
		`Est. API cost`,
		`Median 5h API equiv`,
		`data-rl-panel`,
		`Reset · 100% avail`,
	} {
		if strings.Contains(body, forbidden) {
			t.Errorf("GET / unexpectedly contains %q", forbidden)
		}
	}
	// ov.stats must contain exactly 2 stat cards: Today and This week.
	if got := strings.Count(body, `class="stat stat-period"`); got != 2 {
		t.Fatalf("ov.stats card count = %d, want 2", got)
	}

	// Filtered Overview (/analytics?machine=mac-studio): scope chip clarifies
	// hero + Today/This week remain all-machines while filters apply below.
	fRec := httptest.NewRecorder()
	handler.ServeHTTP(fRec, httptest.NewRequest(http.MethodGet, "/analytics?machine=mac-studio", nil))
	if fRec.Code != http.StatusOK {
		t.Fatalf("GET /analytics?machine=mac-studio status = %d", fRec.Code)
	}
	fBody := fRec.Body.String()
	for _, want := range []string{
		`Filters apply below`,
		`Today <span class="stat-scope">· all machines</span>`,
		`This week <span class="stat-scope">· all machines</span>`,
		`id="quota-title">Available now</h2>`,
	} {
		if !strings.Contains(fBody, want) {
			t.Errorf("filtered /analytics missing %q", want)
		}
	}
}

func TestAvailableWindowHelpers(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	in2h := now.Add(2*time.Hour + 15*time.Minute).Unix()
	in2d := now.Add(50 * time.Hour).Unix()
	in12m := now.Add(12 * time.Minute).Unix()
	past := now.Add(-5 * time.Minute).Unix()

	if got := availableWindowResetLabelAt(database.AvailableLimitWindow{ResetsAt: &in2h}, now); got != "Resets in 2h 15m" {
		t.Errorf("2h15m reset label = %q", got)
	}
	if got := availableWindowResetLabelAt(database.AvailableLimitWindow{ResetsAt: &in2d}, now); got != "Resets in 2d 2h" {
		t.Errorf("2d2h reset label = %q", got)
	}
	if got := availableWindowResetLabelAt(database.AvailableLimitWindow{ResetsAt: &in12m}, now); got != "Resets in 12m" {
		t.Errorf("12m reset label = %q", got)
	}
	if got := availableWindowResetLabelAt(database.AvailableLimitWindow{ResetsAt: &past, ResetDue: true}, now); got != "Reset passed · awaiting sample" {
		t.Errorf("reset-due label = %q", got)
	}
	if got := availableWindowResetLabelAt(database.AvailableLimitWindow{}, now); got != "Reset time unavailable" {
		t.Errorf("missing reset label = %q", got)
	}

	if got := availableWindowObservedLabelAt(now.Add(-5*time.Minute).Format(time.RFC3339Nano), now); got != "Updated 5m 00s ago" {
		t.Errorf("observed label = %q", got)
	}

	acctSingle := database.AvailableLimitAccount{
		Windows: []database.AvailableLimitWindow{{LimitID: "codex"}, {LimitID: "codex"}},
	}
	if availableShowLimitID(acctSingle, "codex") {
		t.Error("expected single limit_id account to hide duplicate limit_id")
	}
	acctMulti := database.AvailableLimitAccount{
		Windows: []database.AvailableLimitWindow{{LimitID: "codex"}, {LimitID: "codex_spark"}},
	}
	if !availableShowLimitID(acctMulti, "codex_spark") {
		t.Error("expected multi limit_id account to show limit_id")
	}
}
