package database

import (
	"context"
	"math"
	"path/filepath"
	"testing"
	"time"

	"github.com/tokemon/tokemon/internal/catalog"
	insightai "github.com/tokemon/tokemon/internal/insights"
	"github.com/tokemon/tokemon/internal/usage"
)

func TestDateBoundedSubscriptionsProrationAndAccountAttribution(t *testing.T) {
	cat, err := catalog.Load(filepath.Join("..", "..", "catalog", "models.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	store, err := Open(t.TempDir()+"/tokemon.db", cat)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	now := time.Date(2026, 11, 27, 15, 0, 0, 0, time.UTC)

	// Two sequential Anthropic subscriptions (plan downgrade over time),
	// plus an API billing rule for OpenCode and an account-scoped Google plan.
	_, err = store.UpsertSubscription(ctx, Subscription{
		Label:       "Claude Max 20x",
		Provider:    "anthropic",
		Tool:        "claude-code",
		BillingMode: BillingModeSubscription,
		MonthlyUSD:  200,
		BillingDay:  1,
		StartDate:   "2026-10-01",
		EndDate:     "2026-10-31",
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = store.UpsertSubscription(ctx, Subscription{
		Label:       "Claude Pro",
		Provider:    "anthropic",
		Tool:        "claude-code",
		BillingMode: BillingModeSubscription,
		MonthlyUSD:  20,
		BillingDay:  1,
		StartDate:   "2026-11-01",
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = store.UpsertSubscription(ctx, Subscription{
		Label:       "Anthropic Direct API",
		Provider:    "anthropic",
		Tool:        "opencode",
		BillingMode: BillingModeAPI,
		StartDate:   "2026-01-01",
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = store.UpsertSubscription(ctx, Subscription{
		Label:        "Google AI Personal",
		Provider:     "google",
		AccountLabel: "acct-personal",
		BillingMode:  BillingModeSubscription,
		MonthlyUSD:   20,
		BillingDay:   15,
		StartDate:    "2026-11-01",
	})
	if err != nil {
		t.Fatal(err)
	}

	events := []usage.Event{
		{
			SchemaVersion: usage.SchemaVersion,
			EventID:       "sub-ev-oct-max",
			Timestamp:     time.Date(2026, 10, 15, 12, 0, 0, 0, time.UTC),
			MachineID:     "mac",
			SessionID:     "s1",
			Provider:      "anthropic",
			Model:         "claude-opus-4-6",
			Tool:          "claude-code",
			InputTokens:   usage.Int64(100_000),
			OutputTokens:  usage.Int64(50_000),
			TotalTokens:   usage.Int64(150_000),
			Cost:          usage.Float64(400.0),
			TokenAccuracy: usage.AccuracyReported,
			Source:        usage.Source{Adapter: "claude-code", AdapterVersion: "1.0"},
		},
		{
			SchemaVersion: usage.SchemaVersion,
			EventID:       "sub-ev-nov-pro",
			Timestamp:     time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC),
			MachineID:     "mac",
			SessionID:     "s2",
			Provider:      "anthropic",
			Model:         "claude-sonnet-4-6",
			Tool:          "claude-code",
			InputTokens:   usage.Int64(100_000),
			OutputTokens:  usage.Int64(50_000),
			TotalTokens:   usage.Int64(150_000),
			Cost:          usage.Float64(90.0),
			TokenAccuracy: usage.AccuracyReported,
			Source:        usage.Source{Adapter: "claude-code", AdapterVersion: "1.0"},
		},
		{
			SchemaVersion: usage.SchemaVersion,
			EventID:       "sub-ev-nov-api",
			Timestamp:     time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC),
			MachineID:     "mac",
			SessionID:     "s3",
			Provider:      "anthropic",
			Model:         "claude-sonnet-4-6",
			Tool:          "opencode",
			InputTokens:   usage.Int64(50_000),
			OutputTokens:  usage.Int64(10_000),
			TotalTokens:   usage.Int64(60_000),
			Cost:          usage.Float64(15.0),
			TokenAccuracy: usage.AccuracyReported,
			Source:        usage.Source{Adapter: "opencode", AdapterVersion: "1.0"},
		},
		{
			SchemaVersion: usage.SchemaVersion,
			EventID:       "sub-ev-google-personal",
			Timestamp:     time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC),
			MachineID:     "mac",
			SessionID:     "s4",
			AccountKey:    "acct-personal",
			Provider:      "google",
			Model:         "gemini-4-neon",
			Tool:          "antigravity",
			InputTokens:   usage.Int64(100_000),
			OutputTokens:  usage.Int64(20_000),
			TotalTokens:   usage.Int64(120_000),
			Cost:          usage.Float64(120.0),
			TokenAccuracy: usage.AccuracyReported,
			Source:        usage.Source{Adapter: "antigravity", AdapterVersion: "0.3.0"},
		},
	}
	if _, err := store.Ingest(ctx, events); err != nil {
		t.Fatal(err)
	}

	ins, err := store.Insights(ctx, AnalyticsQuery{Period: "90d", Now: now})
	if err != nil {
		t.Fatal(err)
	}
	if ins.Forensics == nil || len(ins.Forensics.Subscriptions) != 4 {
		t.Fatalf("expected 4 subscription ROI rows, got %+v", ins.Forensics)
	}
	byLabel := make(map[string]SubscriptionROI)
	for _, row := range ins.Forensics.Subscriptions {
		byLabel[row.Label] = row
	}
	octMax := byLabel["Claude Max 20x"]
	if octMax.ActiveNow || octMax.APICostUSD != 400.0 || octMax.OverlapDays != 31 {
		t.Fatalf("unexpected Oct Max row: %+v", octMax)
	}
	novPro := byLabel["Claude Pro"]
	if !novPro.ActiveNow || novPro.APICostUSD != 90.0 || !novPro.HasCycleData || novPro.CycleAPICostUSD != 90.0 {
		t.Fatalf("unexpected Nov Pro row: %+v", novPro)
	}
	directAPI := byLabel["Anthropic Direct API"]
	if directAPI.BillingMode != BillingModeAPI || directAPI.APICostUSD != 15.0 || directAPI.ValueMultiplier != 1.0 {
		t.Fatalf("unexpected API row: %+v", directAPI)
	}
	googleSub := byLabel["Google AI Personal"]
	if googleSub.APICostUSD != 120.0 || !googleSub.HasMultiplier {
		t.Fatalf("expected account_key-matched Google sub, got %+v", googleSub)
	}
}

func TestPinnedReportsSavedViewsAndAISettingsPersistence(t *testing.T) {
	store, err := Open(t.TempDir()+"/tokemon.db", catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()

	mkSpec := func(title string) insightai.ReportSpec {
		return insightai.ReportSpec{
			SchemaVersion:    insightai.ReportSchemaVersion,
			Title:            title,
			Headline:         "Headline",
			ExecutiveSummary: "Summary.",
			Sections:         []insightai.ReportSection{{ID: "s1", Title: "Sec", Narrative: "Text."}},
		}
	}
	first, err := store.SaveInsightReport(ctx, "antigravity", "gemini-4-neon", mkSpec("First Report"))
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Millisecond)
	_, err = store.SaveInsightReport(ctx, "ai-agent-api", "inkling-2-mini", mkSpec("Second Report"))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetInsightReportPinned(ctx, first.ID, true, "keep"); err != nil {
		t.Fatal(err)
	}
	list, err := store.ListInsightReports(ctx, 10)
	if err != nil || len(list) != 2 {
		t.Fatalf("ListInsightReports = %v, %v", list, err)
	}
	if list[0].ID != first.ID || !list[0].Pinned {
		t.Fatalf("expected pinned report first, got %+v", list)
	}

	view, err := store.SaveInsightView(ctx, SavedInsightView{
		Name: "Anthropic 30d", ViewMode: "live", Period: "30d", Provider: "anthropic",
	})
	if err != nil {
		t.Fatal(err)
	}
	views, err := store.ListSavedInsightViews(ctx)
	if err != nil || len(views) != 1 || views[0].ID != view.ID {
		t.Fatalf("ListSavedInsightViews = %+v, %v", views, err)
	}
	if err := store.DeleteSavedInsightView(ctx, view.ID); err != nil {
		t.Fatal(err)
	}

	savedAI, err := store.SaveInsightsAISettings(ctx, "http://yeti-cachy.llama-alnair.ts.net:8080/v1", "inkling-2-mini", "chat_completions", "secret-key", true, false)
	if err != nil || !savedAI.Configured || !savedAI.HasAPIKey || savedAI.APIKey != "secret-key" {
		t.Fatalf("SaveInsightsAISettings = %+v, %v", savedAI, err)
	}
	// Updating model while leaving key blank preserves existing key.
	savedAI, err = store.SaveInsightsAISettings(ctx, "http://yeti-cachy.llama-alnair.ts.net:8080/v1", "inkling-3", "auto", "", true, false)
	if err != nil || savedAI.Model != "inkling-3" || savedAI.APIKey != "secret-key" {
		t.Fatalf("expected key preserved: %+v, %v", savedAI, err)
	}
	// Clearing key works for keyless local endpoints.
	savedAI, err = store.SaveInsightsAISettings(ctx, "http://localhost:11434/v1", "llama3", "auto", "", true, true)
	if err != nil || savedAI.HasAPIKey || savedAI.APIKey != "" {
		t.Fatalf("expected key cleared: %+v, %v", savedAI, err)
	}
	if err := store.ResetInsightsAISettings(ctx); err != nil {
		t.Fatal(err)
	}
	afterReset, err := store.GetInsightsAISettings(ctx)
	if err != nil || afterReset.Configured {
		t.Fatalf("expected reset unconfigured: %+v, %v", afterReset, err)
	}
}

func TestMatchSubscriptionAccountFallbackProviderNormalizationAndHarnessRollup(t *testing.T) {
	cat, err := catalog.Load(filepath.Join("..", "..", "catalog", "models.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	store, err := Open(t.TempDir()+"/tokemon.db", cat)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	now := time.Date(2026, 11, 27, 15, 0, 0, 0, time.UTC)

	// 1. Named Anthropic subscription with AccountLabel="Personal" and empty Tool:
	// real adapters emit account_key="" across multiple harnesses.
	_, err = store.UpsertSubscription(ctx, Subscription{
		Label:        "Claude Max Personal",
		Provider:     "anthropic",
		AccountLabel: "Personal",
		BillingMode:  BillingModeSubscription,
		MonthlyUSD:   200,
		BillingDay:   1,
		StartDate:    "2026-11-01",
	})
	if err != nil {
		t.Fatal(err)
	}
	// 2. OpenAI subscription should match openai-codex events.
	_, err = store.UpsertSubscription(ctx, Subscription{
		Label:       "ChatGPT Pro",
		Provider:    "openai",
		BillingMode: BillingModeSubscription,
		MonthlyUSD:  200,
		BillingDay:  1,
		StartDate:   "2026-11-01",
	})
	if err != nil {
		t.Fatal(err)
	}
	// 3. Z.ai subscription should match account:zai-start-plan, zhipu, and z.ai events.
	_, err = store.UpsertSubscription(ctx, Subscription{
		Label:       "Z.ai Starter",
		Provider:    "zai",
		BillingMode: BillingModeSubscription,
		MonthlyUSD:  10,
		BillingDay:  1,
		StartDate:   "2026-11-01",
	})
	if err != nil {
		t.Fatal(err)
	}
	// 4. Unit-level check on matchSubscription strict isolation & unlabeled precedence.
	subs := []Subscription{
		{ID: "s-labeled", Provider: "google", AccountLabel: "Personal", StartDate: "2026-11-01"},
		{ID: "s-unlabeled", Provider: "google", AccountLabel: "", StartDate: "2026-11-01"},
	}
	if idx := matchSubscription(subs, "2026-11-20", "google", "antigravity", "mac", ""); idx != 1 {
		t.Fatalf("empty account_key should prefer unlabeled sub when one exists, got idx=%d", idx)
	}
	if idx := matchSubscription(subs, "2026-11-20", "google", "antigravity", "mac", "Personal"); idx != 0 {
		t.Fatalf("explicit matching account_key should pick labeled sub, got idx=%d", idx)
	}
	onlyLabeled := subs[:1]
	if idx := matchSubscription(onlyLabeled, "2026-11-20", "google", "antigravity", "mac", ""); idx != 0 {
		t.Fatalf("empty account_key should fall back to labeled sub when no unlabeled sub exists, got idx=%d", idx)
	}
	if idx := matchSubscription(onlyLabeled, "2026-11-20", "google", "antigravity", "mac", "Work"); idx != -1 {
		t.Fatalf("mismatched explicit account_key must remain strictly isolated, got idx=%d", idx)
	}

	events := []usage.Event{
		{
			SchemaVersion: usage.SchemaVersion, EventID: "m-ant-1",
			Timestamp: time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC),
			MachineID: "mac", SessionID: "s1", Provider: "anthropic", Model: "claude-opus-4-6", Tool: "claude-code",
			InputTokens: usage.Int64(50_000), OutputTokens: usage.Int64(10_000), TotalTokens: usage.Int64(60_000),
			Cost: usage.Float64(100.0), TokenAccuracy: usage.AccuracyReported,
			Source: usage.Source{Adapter: "claude-code", AdapterVersion: "1.0"},
		},
		{
			SchemaVersion: usage.SchemaVersion, EventID: "m-ant-2",
			Timestamp: time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC),
			MachineID: "mac", SessionID: "s2", Provider: "anthropic", Model: "claude-sonnet-4-6", Tool: "antigravity",
			InputTokens: usage.Int64(50_000), OutputTokens: usage.Int64(10_000), TotalTokens: usage.Int64(60_000),
			Cost: usage.Float64(60.0), TokenAccuracy: usage.AccuracyReported,
			Source: usage.Source{Adapter: "antigravity", AdapterVersion: "1.0"},
		},
		{
			// Explicit mismatched account_key must NOT fall back into "Personal".
			SchemaVersion: usage.SchemaVersion, EventID: "m-ant-other",
			Timestamp: time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC),
			MachineID: "mac", SessionID: "s3", AccountKey: "Work", Provider: "anthropic", Model: "claude-sonnet-4-6", Tool: "claude-code",
			InputTokens: usage.Int64(20_000), OutputTokens: usage.Int64(5_000), TotalTokens: usage.Int64(25_000),
			Cost: usage.Float64(25.0), TokenAccuracy: usage.AccuracyReported,
			Source: usage.Source{Adapter: "claude-code", AdapterVersion: "1.0"},
		},
		{
			SchemaVersion: usage.SchemaVersion, EventID: "m-oai-1",
			Timestamp: time.Date(2026, 11, 22, 14, 0, 0, 0, time.UTC),
			MachineID: "mac", SessionID: "s4", Provider: "openai-codex", Model: "gpt-5", Tool: "codex",
			InputTokens: usage.Int64(80_000), OutputTokens: usage.Int64(20_000), TotalTokens: usage.Int64(100_000),
			Cost: usage.Float64(85.0), TokenAccuracy: usage.AccuracyReported,
			Source: usage.Source{Adapter: "codex", AdapterVersion: "1.0"},
		},
		{
			SchemaVersion: usage.SchemaVersion, EventID: "m-zai-1",
			Timestamp: time.Date(2026, 11, 23, 14, 0, 0, 0, time.UTC),
			MachineID: "mac", SessionID: "s5", Provider: "account:zai-start-plan", Model: "glm-5", Tool: "opencode",
			InputTokens: usage.Int64(40_000), OutputTokens: usage.Int64(10_000), TotalTokens: usage.Int64(50_000),
			Cost: usage.Float64(12.0), TokenAccuracy: usage.AccuracyReported,
			Source: usage.Source{Adapter: "opencode", AdapterVersion: "1.0"},
		},
	}
	if _, err := store.Ingest(ctx, events); err != nil {
		t.Fatal(err)
	}

	ins, err := store.Insights(ctx, AnalyticsQuery{Period: "30d", Now: now})
	if err != nil {
		t.Fatal(err)
	}
	byLabel := make(map[string]SubscriptionROI)
	for _, row := range ins.Forensics.Subscriptions {
		byLabel[row.Label] = row
	}
	claudeSub := byLabel["Claude Max Personal"]
	if claudeSub.APICostUSD != 160.0 {
		t.Fatalf("Claude Max Personal APICostUSD = %.2f, want 160.00 (untagged events attributed, Work isolated)", claudeSub.APICostUSD)
	}
	if len(claudeSub.Harnesses) != 2 || claudeSub.Harnesses[0] != "antigravity" || claudeSub.Harnesses[1] != "claude-code" {
		t.Fatalf("Claude Max Personal Harnesses = %v, want [antigravity claude-code]", claudeSub.Harnesses)
	}
	if ins.Forensics.UnattributedAPICostUSD != 25.0 {
		t.Fatalf("UnattributedAPICostUSD = %.2f, want 25.00 from isolated Work event", ins.Forensics.UnattributedAPICostUSD)
	}
	if byLabel["ChatGPT Pro"].APICostUSD != 85.0 {
		t.Fatalf("ChatGPT Pro APICostUSD = %.2f, want 85.00 (openai-codex normalized)", byLabel["ChatGPT Pro"].APICostUSD)
	}
	if byLabel["Z.ai Starter"].APICostUSD != 12.0 {
		t.Fatalf("Z.ai Starter APICostUSD = %.2f, want 12.00 (account:zai-start-plan normalized)", byLabel["Z.ai Starter"].APICostUSD)
	}
}

func TestSubscriptionWeeklyBudgetsValidationPersistenceAndChange(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "tokemon.db"), catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()

	// ValidateSubscription bounds for WeeklyBudgetUSD and WeeklyBudgetTokens.
	base := Subscription{
		Label:       "Z.ai Coding Plan",
		Provider:    "zai",
		BillingMode: BillingModeSubscription,
		MonthlyUSD:  30,
		StartDate:   "2026-11-01",
	}
	if _, err := ValidateSubscription(base); err != nil {
		t.Fatalf("zero weekly budgets should be valid: %v", err)
	}
	maxValid := base
	maxValid.WeeklyBudgetUSD = 1_000_000
	maxValid.WeeklyBudgetTokens = 1_000_000_000_000
	if _, err := ValidateSubscription(maxValid); err != nil {
		t.Fatalf("max weekly budgets should be valid: %v", err)
	}
	for _, tc := range []struct {
		name   string
		mutate func(*Subscription)
	}{
		{"nan-usd", func(s *Subscription) { s.WeeklyBudgetUSD = math.NaN() }},
		{"pos-inf-usd", func(s *Subscription) { s.WeeklyBudgetUSD = math.Inf(1) }},
		{"neg-inf-usd", func(s *Subscription) { s.WeeklyBudgetUSD = math.Inf(-1) }},
		{"neg-usd", func(s *Subscription) { s.WeeklyBudgetUSD = -0.01 }},
		{"over-usd", func(s *Subscription) { s.WeeklyBudgetUSD = 1_000_000.01 }},
		{"neg-tokens", func(s *Subscription) { s.WeeklyBudgetTokens = -1 }},
		{"over-tokens", func(s *Subscription) { s.WeeklyBudgetTokens = 1_000_000_000_001 }},
	} {
		sub := base
		tc.mutate(&sub)
		if _, err := ValidateSubscription(sub); err == nil {
			t.Errorf("%s: expected validation error", tc.name)
		}
	}

	// Upsert + List persistence and ON CONFLICT DO UPDATE.
	sub := base
	sub.WeeklyBudgetUSD = 50.25
	sub.WeeklyBudgetTokens = 2_500_000
	saved, err := store.UpsertSubscription(ctx, sub)
	if err != nil {
		t.Fatal(err)
	}
	list, err := store.ListSubscriptions(ctx)
	if err != nil || len(list) != 1 {
		t.Fatalf("ListSubscriptions = %+v, err=%v", list, err)
	}
	if list[0].WeeklyBudgetUSD != 50.25 || list[0].WeeklyBudgetTokens != 2_500_000 {
		t.Fatalf("unexpected persisted weekly budgets: %+v", list[0])
	}

	saved.WeeklyBudgetUSD = 75.5
	saved.WeeklyBudgetTokens = 5_000_000
	if _, err := store.UpsertSubscription(ctx, saved); err != nil {
		t.Fatal(err)
	}
	list, err = store.ListSubscriptions(ctx)
	if err != nil || len(list) != 1 {
		t.Fatalf("ListSubscriptions after update = %+v, err=%v", list, err)
	}
	if list[0].WeeklyBudgetUSD != 75.5 || list[0].WeeklyBudgetTokens != 5_000_000 {
		t.Fatalf("unexpected updated weekly budgets: %+v", list[0])
	}

	// ChangeSubscription preserves prev budgets and does NOT inherit them onto next.
	prev, nextWithCap, err := store.ChangeSubscription(ctx, saved.ID, "2026-11-15", Subscription{
		Label:              "Z.ai Max",
		BillingMode:        BillingModeSubscription,
		MonthlyUSD:         60,
		WeeklyBudgetUSD:    120,
		WeeklyBudgetTokens: 8_000_000,
	})
	if err != nil {
		t.Fatal(err)
	}
	if prev.WeeklyBudgetUSD != 75.5 || prev.WeeklyBudgetTokens != 5_000_000 || prev.EndDate != "2026-11-14" {
		t.Fatalf("unexpected closed prev: %+v", prev)
	}
	if nextWithCap.WeeklyBudgetUSD != 120 || nextWithCap.WeeklyBudgetTokens != 8_000_000 {
		t.Fatalf("unexpected nextWithCap: %+v", nextWithCap)
	}

	_, nextNoCap, err := store.ChangeSubscription(ctx, nextWithCap.ID, "2026-12-01", Subscription{
		Label:       "Z.ai Uncapped",
		BillingMode: BillingModeSubscription,
		MonthlyUSD:  80,
	})
	if err != nil {
		t.Fatal(err)
	}
	if nextNoCap.WeeklyBudgetUSD != 0 || nextNoCap.WeeklyBudgetTokens != 0 {
		t.Fatalf("ChangeSubscription must not inherit weekly budgets from prev, got %+v", nextNoCap)
	}

	list, err = store.ListSubscriptions(ctx)
	if err != nil || len(list) != 3 {
		t.Fatalf("expected 3 historical/active subscriptions, got %+v, err=%v", list, err)
	}
	byLabel := make(map[string]Subscription)
	for _, item := range list {
		byLabel[item.Label] = item
	}
	if byLabel["Z.ai Coding Plan"].WeeklyBudgetUSD != 75.5 || byLabel["Z.ai Max"].WeeklyBudgetTokens != 8_000_000 || byLabel["Z.ai Uncapped"].WeeklyBudgetUSD != 0 || byLabel["Z.ai Uncapped"].WeeklyBudgetTokens != 0 {
		t.Fatalf("unexpected subscription history after changes: %+v", byLabel)
	}
}

func TestSubscriptionDollarWindowFieldsAndValidation(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "tokemon.db"), catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()

	if _, err := store.UpsertSubscription(ctx, Subscription{
		Label:             "Bad 5h",
		Provider:          "opencode",
		BillingMode:       BillingModeSubscription,
		MonthlyUSD:        10,
		FiveHourBudgetUSD: -1,
		StartDate:         "2026-12-01",
	}); err == nil {
		t.Fatal("expected error for negative five_hour_budget_usd")
	}
	if _, err := store.UpsertSubscription(ctx, Subscription{
		Label:            "Bad Monthly",
		Provider:         "opencode",
		BillingMode:      BillingModeSubscription,
		MonthlyUSD:       10,
		MonthlyBudgetUSD: -5,
		StartDate:        "2026-12-01",
	}); err == nil {
		t.Fatal("expected error for negative monthly_budget_usd")
	}
	if _, err := store.UpsertSubscription(ctx, Subscription{
		Label:        "Bad Window",
		Provider:     "opencode",
		BillingMode:  BillingModeSubscription,
		MonthlyUSD:   10,
		WeeklyWindow: "daily",
		StartDate:    "2026-12-01",
	}); err == nil {
		t.Fatal("expected error for invalid weekly_window")
	}

	saved, err := store.UpsertSubscription(ctx, Subscription{
		Label:             "OpenCode Go",
		Provider:          "opencode",
		BillingMode:       BillingModeSubscription,
		MonthlyUSD:        10,
		FiveHourBudgetUSD: 3,
		WeeklyBudgetUSD:   7.5,
		WeeklyWindow:      WeeklyWindowRolling,
		MonthlyBudgetUSD:  15,
		BillingDay:        15,
		StartDate:         "2026-12-01",
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := store.GetSubscription(ctx, saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.FiveHourBudgetUSD != 3 || got.WeeklyBudgetUSD != 7.5 || got.WeeklyWindow != WeeklyWindowRolling || got.MonthlyBudgetUSD != 15 {
		t.Fatalf("GetSubscription = %+v", got)
	}

	// ChangeSubscription inherits WeeklyWindow when omitted, but not dollar caps.
	_, next, err := store.ChangeSubscription(ctx, saved.ID, "2026-12-10", Subscription{
		Label:       "OpenCode Go Plus",
		BillingMode: BillingModeSubscription,
		MonthlyUSD:  40,
	})
	if err != nil {
		t.Fatal(err)
	}
	if next.WeeklyWindow != WeeklyWindowRolling || next.FiveHourBudgetUSD != 0 || next.MonthlyBudgetUSD != 0 {
		t.Fatalf("unexpected next after ChangeSubscription: %+v", next)
	}
}
