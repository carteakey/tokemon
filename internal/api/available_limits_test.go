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
	weekly60 := 60.0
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
			SampleID:               usage.DeterministicRateLimitID("mac-studio", "codex-rollout", "openai", "openai-acct-2", "codex", now.Add(-3*time.Minute).Format(time.RFC3339Nano), "1"),
			ObservedAt:             now.Add(-3 * time.Minute),
			MachineID:              "mac-studio",
			Provider:               "openai",
			AccountKey:             "openai-acct-2",
			Tool:                   "codex",
			LimitID:                "codex",
			PlanType:               "pro",
			PrimaryWindowMinutes:   300,
			PrimaryResetsAt:        &pastReset,
			SecondaryWindowMinutes: 10080,
			SecondaryUsedPercent:   &weekly60,
			SecondaryResetsAt:      &futureReset,
			Source:                 "codex-rollout",
			DataConfidence:         usage.DataConfidenceEstimated,
		},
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

	// Unfiltered Overview (/): Available now renders one row per live pool and
	// folds reset-due and unsampled accounts into the no-live-data list.
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / status = %d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		`Lifetime tokens <span class="power-scope">across all machines</span>`,
		`data-view-id="ov.hero"`,
		`data-view-id="ov.stats"`,
		`data-view-id="ov.limits"`,
		`id="quota-title">Available now</h2>`,
		`href="/plans">History &rarr;</a>`,
		`data-avail-limits`,
		`2 ready`,
		`Unknown`,
		`<strong>65%</strong> left`,
		`estimated`,
		`No live data (2)`,
		`Last seen 2h ago`,
		`data-resets-at=`,
		`Resets in 2h`,
		`GitHub Copilot`,
		`No quota reported`,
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
		`Today <span class="stat-scope">across all machines</span>`,
		`This week <span class="stat-scope">across all machines</span>`,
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
	if got := availableWindowResetLabelAt(database.AvailableLimitWindow{}, now); got != "" {
		t.Errorf("missing reset label = %q", got)
	}
}

func TestBuildLimitsPanel(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	seen := func(ago time.Duration) string { return now.Add(-ago).Format(time.RFC3339Nano) }
	at := func(in time.Duration) *int64 { v := now.Add(in).Unix(); return &v }
	pct := func(v float64) *float64 { return &v }
	accounts := []database.AvailableLimitAccount{
		{Provider: "google", DisplayLabel: "Google", Windows: []database.AvailableLimitWindow{
			// A spent week makes the untouched 5h window irrelevant.
			{Window: "5h", WindowMinutes: 300, LimitID: "gemini", RemainingPct: pct(100), ObservedAt: seen(time.Minute)},
			{Window: "7d", LimitID: "gemini", RemainingPct: pct(0), ResetsAt: at(48 * time.Hour), ObservedAt: seen(time.Minute)},
			{Window: "5h", WindowMinutes: 300, LimitID: "antigravity-third-party", RemainingPct: pct(100), ObservedAt: seen(time.Minute)},
			{Window: "7d", WindowMinutes: 10080, LimitID: "antigravity-third-party", RemainingPct: pct(98), ObservedAt: seen(time.Minute)},
			// Older than the window itself, with no reset time: not live.
			{Window: "5h", WindowMinutes: 300, LimitID: "expired", RemainingPct: pct(100), ObservedAt: seen(24 * time.Hour)},
		}},
		{Provider: "openai", DisplayLabel: "OpenAI", Windows: []database.AvailableLimitWindow{
			{Window: "5h", LimitID: "codex", ResetDue: true, ObservedAt: seen(3 * time.Hour)},
			{Window: "7d", WindowMinutes: 10080, LimitID: "codex", RemainingPct: pct(30), ObservedAt: seen(3 * time.Hour), Stale: true},
			{Window: "30d", LimitID: "codex", ResetDue: true, ObservedAt: seen(40 * 24 * time.Hour)},
		}},
		{Provider: "mistral", AccountKey: "mistral-9c0d1e2f", DisplayLabel: "Mistral", Windows: []database.AvailableLimitWindow{
			{Window: "30d", LimitID: "vibe", RemainingPct: pct(62), LimitAmount: pct(30), RemainingAmount: pct(18.6), Currency: "USD", ResetsAt: at(8 * 24 * time.Hour), ObservedAt: seen(time.Minute)},
		}},
		{Provider: "mistral", AccountKey: "mistral-22222222", DisplayLabel: "Other Mistral"},
		{Provider: "anthropic", DisplayLabel: "anthropic", Windows: []database.AvailableLimitWindow{
			{Window: "5h", LimitID: "claude", ResetDue: true, ObservedAt: seen(13 * 24 * time.Hour)},
		}},
	}
	panel := buildLimitsPanel(accounts, nil, now)
	if panel.Ready != 3 || panel.Spent != 1 || len(panel.Rows) != 4 {
		t.Fatalf("panel = %+v, want 3 ready and 1 spent", panel)
	}
	if row := panel.Rows[0]; row.Pool != "Claude & GPT models" || row.Window != "Week" || row.Value != "98%" || row.Others != "5h 100%" || len(row.Bars) != 2 || row.Bars[0].Window != "5h" || row.Bars[0].Value != "100%" || row.Bars[1].Window != "Week" || row.Bars[1].Value != "98%" {
		t.Errorf("third-party pool = %+v", row)
	}
	if row := panel.Rows[1]; row.Window != "Week" || row.Level != "mid" || row.Others != "5h —" || row.Note != "seen 3h ago" || len(row.Bars) != 2 || row.Bars[0].Window != "5h" || row.Bars[0].Known || row.Bars[0].Value != "Unknown" || row.Bars[0].Reset != "Reset passed · awaiting sample" || row.Bars[1].Window != "Week" {
		t.Errorf("codex row = %+v, want stable 5h + Week with unknown reset-due 5h", row)
	}
	if row := panel.Rows[2]; row.Pool != "Vibe Code" || row.Window != "Month" || row.Value != "$18.60" || row.Of != "$30.00" || row.Reset != "Resets in 8d 0h" || len(row.Bars) != 1 || row.Bars[0].Window != "Month" {
		t.Errorf("vibe credits row = %+v", row)
	}
	if row := panel.Rows[3]; !row.Spent || row.Window != "Week" || row.Others != "" || row.Level != "low" || len(row.Bars) != 2 || row.Bars[0].Window != "5h" || !row.Bars[0].Known || row.Bars[0].Value != "100%" || row.Bars[1].Window != "Week" || !row.Bars[1].Known {
		t.Errorf("spent gemini row = %+v, want paired 5h + Week readings", row)
	}
	if len(panel.Waiting) == 2 && (panel.Waiting[1].Label != "Anthropic" || !strings.Contains(panel.Waiting[1].Note, "TOKEMON_CLAUDE_LIMITS") || !strings.Contains(panel.Waiting[1].Note, "13d")) {
		t.Errorf("anthropic waiting = %+v", panel.Waiting[1])
	}
	if len(panel.Waiting) != 2 || !strings.Contains(panel.Waiting[0].Note, "TOKEMON_MISTRAL_API_KEY") {
		t.Errorf("waiting = %+v", panel.Waiting)
	}
}

func TestLimitBarsStablePairAndStandaloneWindow(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	pct := func(v float64) *float64 { return &v }
	at := func(in time.Duration) *int64 { v := now.Add(in).Unix(); return &v }
	seen := now.Add(-time.Minute).Format(time.RFC3339Nano)

	ready, ok := limitRowFor([]database.AvailableLimitWindow{
		{Window: "5h", WindowMinutes: 300, RemainingPct: pct(72), ObservedAt: seen},
		{Window: "7d", WindowMinutes: 10080, RemainingPct: pct(41), ResetsAt: at(24 * time.Hour), ObservedAt: seen},
	}, now)
	if !ok || len(ready.Bars) != 2 || ready.Bars[0].Window != "5h" || ready.Bars[0].Value != "72%" || ready.Bars[1].Window != "Week" || ready.Bars[1].Value != "41%" {
		t.Fatalf("ready pair = %+v, want 5h then Week", ready)
	}

	monthly, ok := limitRowFor([]database.AvailableLimitWindow{
		{Window: "30d", WindowMinutes: 43200, RemainingPct: pct(62), LimitAmount: pct(30), RemainingAmount: pct(18.6), Currency: "USD", ResetsAt: at(8 * 24 * time.Hour), ObservedAt: seen},
	}, now)
	if !ok || len(monthly.Bars) != 1 || monthly.Bars[0].Window != "Month" || monthly.Bars[0].Value != "$18.60" || !monthly.Bars[0].Known {
		t.Fatalf("monthly standalone = %+v, want one known Month bar", monthly)
	}
}

func TestCurrencyAmount(t *testing.T) {
	for currency, want := range map[string]string{"USD": "$18.60", "EUR": "€18.60", "CHF": "18.60 CHF"} {
		if got := currencyAmount(18.6, currency); got != want {
			t.Errorf("currencyAmount(%s) = %q, want %q", currency, got, want)
		}
	}
}

func TestLimitBarSampleAgeVisibility(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	seen := func(ago time.Duration) string { return now.Add(-ago).Format(time.RFC3339Nano) }
	at := func(in time.Duration) *int64 { v := now.Add(in).Unix(); return &v }
	pct := func(v float64) *float64 { return &v }

	cases := []struct {
		name      string
		window    database.AvailableLimitWindow
		wantNote  string
		wantTitle string
	}{
		{
			// Recharging rows stay put until resets_at, so the sample age is
			// hover-only there; other caveats stay inline.
			name: "spent with a future reset moves the age to the tooltip",
			window: database.AvailableLimitWindow{Window: "5h", WindowMinutes: 300, RemainingPct: pct(0),
				ResetsAt: at(2 * time.Hour), ObservedAt: seen(2 * 24 * time.Hour), Stale: true,
				DataConfidence: usage.DataConfidenceEstimated},
			wantNote:  "estimated",
			wantTitle: "Observed 2d ago",
		},
		{
			name: "usable stale bar keeps the age inline",
			window: database.AvailableLimitWindow{Window: "7d", WindowMinutes: 10080, RemainingPct: pct(40),
				ResetsAt: at(48 * time.Hour), ObservedAt: seen(15 * 24 * time.Hour), Stale: true,
				DataConfidence: usage.DataConfidenceExact},
			wantNote: "seen 15d ago",
		},
		{
			name: "spent with a passed reset keeps the age inline",
			window: database.AvailableLimitWindow{Window: "5h", WindowMinutes: 300, RemainingPct: pct(0),
				ResetsAt: at(-time.Hour), ResetDue: true, ObservedAt: seen(3 * time.Hour), Stale: true,
				DataConfidence: usage.DataConfidenceExact},
			wantNote: "seen 3h ago",
		},
		{
			name: "spent without a reset time keeps the age inline",
			window: database.AvailableLimitWindow{Window: "5h", WindowMinutes: 300, RemainingPct: pct(0),
				ObservedAt: seen(3 * time.Hour), Stale: true, DataConfidence: usage.DataConfidenceExact},
			wantNote: "seen 3h ago",
		},
	}
	for _, tc := range cases {
		bar := limitBarFor(tc.window, now)
		if bar.Note != tc.wantNote || bar.Title != tc.wantTitle {
			t.Errorf("%s: note = %q, title = %q, want note %q and title %q", tc.name, bar.Note, bar.Title, tc.wantNote, tc.wantTitle)
		}
	}
}

func TestOverviewRechargingMovesStaleSampleAgeToHover(t *testing.T) {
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
	exhausted := 100.0
	weeklyUsed := 60.0
	spentReset := now.Add(3 * time.Hour).Unix()
	weeklyReset := now.Add(70 * time.Hour).Unix()
	spentObserved := now.Add(-2 * 24 * time.Hour)
	weeklyObserved := now.Add(-15 * 24 * time.Hour)
	if _, err := store.IngestRateLimits(context.Background(), []usage.RateLimitSample{
		{
			SampleID:             usage.DeterministicRateLimitID("m1", "codex-rollout", "openai", "openai-spent-1", "codex", spentObserved.Format(time.RFC3339Nano), "1"),
			ObservedAt:           spentObserved,
			MachineID:            "m1",
			Provider:             "openai",
			AccountKey:           "openai-spent-1",
			Tool:                 "codex",
			LimitID:              "codex",
			PrimaryWindowMinutes: 300,
			PrimaryUsedPercent:   &exhausted,
			PrimaryResetsAt:      &spentReset,
			Source:               "codex-rollout",
			DataConfidence:       usage.DataConfidenceExact,
		},
		{
			SampleID:             usage.DeterministicRateLimitID("m1", "antigravity-status", "google", "google-live-1", "antigravity", weeklyObserved.Format(time.RFC3339Nano), "1"),
			ObservedAt:           weeklyObserved,
			MachineID:            "m1",
			Provider:             "google",
			AccountKey:           "google-live-1",
			Tool:                 "antigravity",
			LimitID:              "gemini",
			PrimaryWindowMinutes: 10080,
			PrimaryUsedPercent:   &weeklyUsed,
			PrimaryResetsAt:      &weeklyReset,
			Source:               "antigravity-status",
			DataConfidence:       usage.DataConfidenceExact,
		},
	}); err != nil {
		t.Fatal(err)
	}

	srv, err := NewWithConfig(store, Config{DashboardToken: testDashboardToken})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	rec := httptest.NewRecorder()
	testHandler(srv).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / status = %d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		`<summary>Recharging (1)</summary>`,
		`title="Observed 2d ago"`,
		`data-resets-at=`,
		`>seen 15d ago<`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("GET / missing %q", want)
		}
	}
	if strings.Contains(body, "seen 2d ago") {
		t.Errorf("GET / renders the spent bar's sample age inline, want it only in the title tooltip")
	}
}

// TestAvailableLimitsPayloadDropsStaleCodexMonthlyWindow proves both public
// surfaces of the projection — the REST route and the get_available_limits MCP
// tool — stop reporting a Codex 30d window that a newer 7d window superseded.
func TestAvailableLimitsPayloadDropsStaleCodexMonthlyWindow(t *testing.T) {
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
	reset7d := now.Add(72 * time.Hour).Unix()
	reset30d := now.Add(11 * 24 * time.Hour).Unix()
	stalePct, freshPct := 60.0, 45.0

	staleMonthly := usage.RateLimitSample{
		SampleID:             usage.DeterministicRateLimitID("m1", "codex-rollout", "openai", "openai-cda42fcc", "codex", now.Add(-13*24*time.Hour).Format(time.RFC3339Nano), "stale-30d"),
		ObservedAt:           now.Add(-13 * 24 * time.Hour),
		MachineID:            "m1",
		Provider:             "openai",
		AccountKey:           "openai-cda42fcc",
		Tool:                 "codex",
		LimitID:              "codex",
		PlanType:             "free",
		PrimaryWindowMinutes: 43200,
		PrimaryUsedPercent:   &stalePct,
		PrimaryResetsAt:      &reset30d,
		Source:               "codex-rollout",
	}
	freshWeekly := usage.RateLimitSample{
		SampleID:             usage.DeterministicRateLimitID("m1", "codex-rollout", "openai", "openai-cda42fcc", "codex", now.Add(-3*time.Minute).Format(time.RFC3339Nano), "fresh-7d"),
		ObservedAt:           now.Add(-3 * time.Minute),
		MachineID:            "m1",
		Provider:             "openai",
		AccountKey:           "openai-cda42fcc",
		Tool:                 "codex",
		LimitID:              "codex",
		PlanType:             "plus",
		PrimaryWindowMinutes: 10080,
		PrimaryUsedPercent:   &freshPct,
		PrimaryResetsAt:      &reset7d,
		Source:               "codex-rollout",
	}
	if _, err := store.IngestRateLimits(context.Background(), []usage.RateLimitSample{staleMonthly, freshWeekly}); err != nil {
		t.Fatal(err)
	}

	server := newMCPTestServer(t, store, true)

	req := httptest.NewRequest(http.MethodGet, "/api/v1/limits/available", nil)
	req.Header.Set("Authorization", "Bearer "+testDashboardToken)
	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	var accounts []database.AvailableLimitAccount
	if err := json.Unmarshal(rec.Body.Bytes(), &accounts); err != nil {
		t.Fatalf("decode: %v (%s)", err, rec.Body.String())
	}
	if len(accounts) != 1 {
		t.Fatalf("accounts = %d, want the single openai account: %+v", len(accounts), accounts)
	}
	if got := accounts[0].Windows; len(got) != 1 || got[0].Window != "7d" {
		t.Fatalf("/api/v1/limits/available windows = %+v, want only the newer 7d", got)
	}
	if strings.Contains(rec.Body.String(), `"window":"30d"`) {
		t.Fatalf("stale 30d window leaked into the REST payload: %s", rec.Body.String())
	}

	if rec := postMCP(t, server, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"test","version":"0"}}}`, true); rec.Code != http.StatusOK {
		t.Fatalf("initialize status = %d: %s", rec.Code, rec.Body.String())
	}
	postMCP(t, server, `{"jsonrpc":"2.0","method":"notifications/initialized"}`, true)
	structured, text := callMCPTool(t, server, 2, "get_available_limits", `{}`)
	rows, _ := structured["accounts"].([]any)
	if len(rows) != 1 {
		t.Fatalf("get_available_limits accounts = %v, want the single openai account", structured["accounts"])
	}
	row, _ := rows[0].(map[string]any)
	windows, _ := row["windows"].([]any)
	if len(windows) != 1 {
		t.Fatalf("get_available_limits windows = %v, want only the newer 7d", row["windows"])
	}
	if window, _ := windows[0].(map[string]any); window["window"] != "7d" {
		t.Fatalf("get_available_limits window = %v, want 7d", windows[0])
	}
	if strings.Contains(text, `"window":"30d"`) {
		t.Fatalf("stale 30d window leaked into the MCP payload: %s", text)
	}
}
