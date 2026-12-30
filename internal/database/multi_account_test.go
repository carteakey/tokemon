package database

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/tokemon/tokemon/internal/catalog"
	"github.com/tokemon/tokemon/internal/usage"
	_ "modernc.org/sqlite"
)

func TestChangeSubscriptionSplitProratedROIAndExpiry(t *testing.T) {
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
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)

	// Configure account display alias for an opaque Anthropic key.
	acctKey := usage.HashAccountID("anthropic", "uuid-personal-01")
	if err := store.SetDisplayAlias(ctx, AliasKindAccount, acctKey, "Claude Personal"); err != nil {
		t.Fatalf("SetDisplayAlias(account): %v", err)
	}
	if err := store.SetDisplayAlias(ctx, AliasKindAccount, acctKey, "bad@email.com"); err == nil {
		t.Fatal("expected email in account alias to be rejected")
	}

	// Start on Claude Pro $20 on Nov 1, then upgrade mid-month to Claude Max $100 on Nov 16.
	// Bind the subscription using the friendly alias name to verify alias matching.
	pro, err := store.UpsertSubscription(ctx, Subscription{
		Label:        "Claude Pro",
		Provider:     "anthropic",
		AccountLabel: "Claude Personal",
		BillingMode:  BillingModeSubscription,
		MonthlyUSD:   20,
		BillingDay:   1,
		StartDate:    "2026-11-01",
	})
	if err != nil {
		t.Fatal(err)
	}
	prev, upgraded, err := store.ChangeSubscription(ctx, pro.ID, "2026-11-16", Subscription{
		Label:       "Claude Max 5x",
		BillingMode: BillingModeSubscription,
		MonthlyUSD:  100,
	})
	if err != nil {
		t.Fatalf("ChangeSubscription: %v", err)
	}
	if prev.EndDate != "2026-11-15" {
		t.Fatalf("prev.EndDate = %q, want 2026-11-15", prev.EndDate)
	}
	if upgraded.ID == prev.ID || upgraded.StartDate != "2026-11-16" || upgraded.AccountLabel != "Claude Personal" || upgraded.Provider != "anthropic" {
		t.Fatalf("unexpected upgraded sub: %+v", upgraded)
	}

	// Add a trial plan expiring in 10 days and a local rig plan.
	_, err = store.UpsertSubscription(ctx, Subscription{
		Label:       "Codex Promo Trial",
		Provider:    "openai",
		BillingMode: BillingModeTrial,
		MonthlyUSD:  0,
		StartDate:   "2026-11-20",
		EndDate:     "2026-12-12",
	})
	if err != nil {
		t.Fatalf("trial sub: %v", err)
	}
	_, err = store.UpsertSubscription(ctx, Subscription{
		Label:       "Yeti Local Rig",
		Provider:    "local",
		BillingMode: BillingModeLocal,
		MonthlyUSD:  50, // must be zeroed by validation
		StartDate:   "2026-11-01",
	})
	if err != nil {
		t.Fatalf("local sub: %v", err)
	}

	// Report detected accounts from two machines: one covered (Anthropic) and one untracked (Google).
	googleKey := usage.HashAccountEmail("google", "work@example.com")
	if err := store.UpsertDetectedAccounts(ctx, "m2", []usage.DetectedAccount{
		{
			Provider:      "anthropic",
			Tool:          "claude-code",
			AccountKey:    acctKey,
			PlanName:      "Claude Max 5x",
			PlanTier:      "max_5x",
			BillingMode:   "subscription",
			SuggestedUSD:  100,
			ActiveStart:   "2026-02-13",
			RateLimitTier: "default_claude_max_5x",
			Source:        "claude-auth",
		},
		{
			Provider:     "google",
			Tool:         "antigravity",
			AccountKey:   googleKey,
			PlanName:     "Google AI (Consumer)",
			PlanTier:     "consumer",
			SuggestedUSD: 25,
			Source:       "antigravity-oauth",
		},
	}); err != nil {
		t.Fatalf("UpsertDetectedAccounts(m2): %v", err)
	}
	if err := store.UpsertDetectedAccounts(ctx, "kpc", []usage.DetectedAccount{
		{
			Provider:   "anthropic",
			Tool:       "claude-code",
			AccountKey: acctKey,
			PlanName:   "Claude Max 5x",
			Source:     "claude-auth",
		},
	}); err != nil {
		t.Fatalf("UpsertDetectedAccounts(kpc): %v", err)
	}

	detected, err := store.ListDetectedAccounts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(detected) != 2 {
		t.Fatalf("detected len = %d, want 2: %+v", len(detected), detected)
	}
	byKey := map[string]DetectedAccountSummary{}
	for _, d := range detected {
		byKey[d.AccountKey] = d
	}
	if !byKey[acctKey].Tracked || byKey[acctKey].DisplayLabel != "Claude Personal" || len(byKey[acctKey].Machines) != 2 {
		t.Fatalf("unexpected merged Anthropic detected summary: %+v", byKey[acctKey])
	}
	if byKey[googleKey].Tracked {
		t.Fatalf("expected Google detected account to be untracked: %+v", byKey[googleKey])
	}

	// Ingest events before and after upgrade date, plus an untracked Google event.
	events := []usage.Event{
		{
			SchemaVersion: usage.SchemaVersion, EventID: "chg-ev-pro",
			Timestamp: time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC),
			MachineID: "m2", SessionID: "s1", AccountKey: acctKey,
			Provider: "anthropic", Model: "claude-sonnet-4-6", Tool: "claude-code",
			InputTokens: usage.Int64(50_000), OutputTokens: usage.Int64(10_000), TotalTokens: usage.Int64(60_000),
			Cost: usage.Float64(80.0), TokenAccuracy: usage.AccuracyReported,
			Source: usage.Source{Adapter: "claude-code", AdapterVersion: "0.2.0"},
		},
		{
			SchemaVersion: usage.SchemaVersion, EventID: "chg-ev-max",
			Timestamp: time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC),
			MachineID: "m2", SessionID: "s2", AccountKey: acctKey,
			Provider: "anthropic", Model: "claude-opus-4-6", Tool: "claude-code",
			InputTokens: usage.Int64(80_000), OutputTokens: usage.Int64(20_000), TotalTokens: usage.Int64(100_000),
			Cost: usage.Float64(300.0), TokenAccuracy: usage.AccuracyReported,
			Source: usage.Source{Adapter: "claude-code", AdapterVersion: "0.2.0"},
		},
		{
			SchemaVersion: usage.SchemaVersion, EventID: "chg-ev-google-untracked",
			Timestamp: time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC),
			MachineID: "m2", SessionID: "s3", AccountKey: googleKey,
			Provider: "google", Model: "gemini-4-neon", Tool: "antigravity",
			InputTokens: usage.Int64(60_000), OutputTokens: usage.Int64(15_000), TotalTokens: usage.Int64(75_000),
			Cost: usage.Float64(55.0), TokenAccuracy: usage.AccuracyReported,
			Source: usage.Source{Adapter: "antigravity", AdapterVersion: "0.3.0"},
		},
	}
	if _, err := store.Ingest(ctx, events); err != nil {
		t.Fatal(err)
	}

	ins, err := store.Insights(ctx, AnalyticsQuery{Period: "90d", Now: now})
	if err != nil {
		t.Fatal(err)
	}
	roiByLabel := map[string]SubscriptionROI{}
	for _, r := range ins.Forensics.Subscriptions {
		roiByLabel[r.Label] = r
	}
	if roiByLabel["Claude Pro"].APICostUSD != 80.0 || roiByLabel["Claude Pro"].ActiveNow {
		t.Fatalf("unexpected Claude Pro ROI: %+v", roiByLabel["Claude Pro"])
	}
	if roiByLabel["Claude Max 5x"].APICostUSD != 300.0 || !roiByLabel["Claude Max 5x"].ActiveNow {
		t.Fatalf("unexpected Claude Max 5x ROI: %+v", roiByLabel["Claude Max 5x"])
	}
	trialROI := roiByLabel["Codex Promo Trial"]
	if !trialROI.HasExpiry || trialROI.DaysRemaining != 10 || trialROI.BillingMode != BillingModeTrial {
		t.Fatalf("unexpected trial ROI expiry: %+v", trialROI)
	}
	if roiByLabel["Yeti Local Rig"].MonthlyUSD != 0 || roiByLabel["Yeti Local Rig"].BillingMode != BillingModeLocal {
		t.Fatalf("unexpected local ROI: %+v", roiByLabel["Yeti Local Rig"])
	}

	// Verify AccountEconomicRow enrichment: alias label, detected plan, SuggestedPlanUSD, CoveredBySubscription.
	acctByKey := map[string]AccountEconomicRow{}
	for _, row := range ins.Forensics.AccountEconomics {
		acctByKey[row.AccountKey] = row
	}
	antRow := acctByKey[acctKey]
	if antRow.Label != "Claude Personal" || !antRow.CoveredBySubscription || antRow.DetectedPlanName != "Claude Max 5x" || antRow.SuggestedPlanUSD != 100 {
		t.Fatalf("unexpected Anthropic AccountEconomicRow: %+v", antRow)
	}
	googRow := acctByKey[googleKey]
	if googRow.CoveredBySubscription || googRow.DetectedPlanName != "Google AI (Consumer)" || googRow.SuggestedPlanUSD != 25 {
		t.Fatalf("unexpected Google AccountEconomicRow: %+v", googRow)
	}

	// ObservedAccounts returns both keys with merged machine chips.
	observed, err := store.ObservedAccounts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(observed) != 2 {
		t.Fatalf("ObservedAccounts = %+v, want 2", observed)
	}
	observedByKey := map[string]ObservedAccount{}
	for _, item := range observed {
		observedByKey[item.AccountKey] = item
	}
	if got := observedByKey[acctKey].FirstUsedAt; got != "2026-11-10T12:00:00Z" {
		t.Fatalf("FirstUsedAt = %q, want earliest usage timestamp", got)
	}
	if got := observedByKey[acctKey].LastUsedAt; got != "2026-11-25T12:00:00Z" {
		t.Fatalf("LastUsedAt = %q, want latest usage timestamp", got)
	}
}

func TestSchemaV8ToV9MigrationWidensCheckConstraintsAndPreservesRows(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "tokemon.db")

	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	_, err = raw.Exec(`
CREATE TABLE display_aliases (
  kind TEXT NOT NULL CHECK (kind IN ('model', 'machine')),
  identity TEXT NOT NULL,
  alias TEXT NOT NULL,
  updated_at TEXT NOT NULL,
  PRIMARY KEY (kind, identity)
);
CREATE TABLE subscriptions (
  id TEXT PRIMARY KEY,
  label TEXT NOT NULL,
  provider TEXT NOT NULL COLLATE NOCASE,
  tool TEXT NOT NULL DEFAULT '' COLLATE NOCASE,
  machine_id TEXT NOT NULL DEFAULT '',
  account_label TEXT NOT NULL DEFAULT '',
  billing_mode TEXT NOT NULL DEFAULT 'subscription' CHECK (billing_mode IN ('subscription', 'api', 'free')),
  monthly_usd REAL NOT NULL DEFAULT 0 CHECK (monthly_usd >= 0),
  billing_day INTEGER NOT NULL DEFAULT 1 CHECK (billing_day >= 1 AND billing_day <= 31),
  start_date TEXT NOT NULL,
  end_date TEXT NOT NULL DEFAULT '',
  notes TEXT NOT NULL DEFAULT '',
  updated_at TEXT NOT NULL
);
CREATE TABLE usage_events (
  event_id TEXT PRIMARY KEY,
  timestamp TEXT NOT NULL,
  machine_id TEXT NOT NULL,
  project TEXT NOT NULL DEFAULT '',
  account_key TEXT NOT NULL DEFAULT '',
  provider TEXT NOT NULL,
  raw_model TEXT NOT NULL,
  canonical_model TEXT NOT NULL DEFAULT '',
  tool TEXT NOT NULL,
  input_tokens INTEGER,
  output_tokens INTEGER,
  cache_read_tokens INTEGER,
  cache_write_tokens INTEGER,
  reasoning_tokens INTEGER,
  total_tokens INTEGER,
  cost REAL,
  cost_estimated INTEGER NOT NULL DEFAULT 0,
  currency TEXT NOT NULL DEFAULT 'USD',
  session_id TEXT,
  duration_ms INTEGER,
  token_accuracy TEXT NOT NULL,
  adapter TEXT NOT NULL,
  adapter_version TEXT NOT NULL
);
INSERT INTO display_aliases (kind, identity, alias, updated_at) VALUES ('machine', 'm1', 'Mac Primary', '2026-11-01T00:00:00Z');
INSERT INTO subscriptions (id, label, provider, billing_mode, monthly_usd, billing_day, start_date, updated_at)
VALUES ('sub-legacy', 'Claude Pro', 'anthropic', 'subscription', 20, 1, '2026-02-13', '2026-11-01T00:00:00Z');
PRAGMA user_version = 8;
`)
	if err != nil {
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}

	store, err := Open(dbPath, catalog.Empty())
	if err != nil {
		t.Fatalf("Open v8 DB for v9 migration: %v", err)
	}
	defer store.Close()

	ctx := context.Background()
	// Legacy data preserved.
	aliases, err := store.DisplayAliases(ctx)
	if err != nil || len(aliases) != 1 || aliases[0].Alias != "Mac Primary" {
		t.Fatalf("expected legacy alias preserved, got %+v, err=%v", aliases, err)
	}
	subs, err := store.ListSubscriptions(ctx)
	if err != nil || len(subs) != 1 || subs[0].ID != "sub-legacy" {
		t.Fatalf("expected legacy subscription preserved, got %+v, err=%v", subs, err)
	}

	// Widened CHECK constraints accept account aliases and trial/local subscriptions.
	if err := store.SetDisplayAlias(ctx, AliasKindAccount, "google-1a2b3c4d", "Google Ultra"); err != nil {
		t.Fatalf("SetDisplayAlias(account) after v9 migration failed: %v", err)
	}
	if _, err := store.UpsertSubscription(ctx, Subscription{
		Label:       "Trial Plan",
		Provider:    "openai",
		BillingMode: BillingModeTrial,
		MonthlyUSD:  0,
		StartDate:   "2026-12-01",
		EndDate:     "2026-12-15",
	}); err != nil {
		t.Fatalf("trial sub after v9 migration failed: %v", err)
	}
	if _, err := store.UpsertSubscription(ctx, Subscription{
		Label:       "Local Rig",
		Provider:    "local",
		BillingMode: BillingModeLocal,
		StartDate:   "2026-12-01",
	}); err != nil {
		t.Fatalf("local sub after v9 migration failed: %v", err)
	}
	if err := store.UpsertDetectedAccounts(ctx, "m1", []usage.DetectedAccount{{
		Provider: "openai", AccountKey: "openai-11223344", PlanName: "ChatGPT Plus",
	}}); err != nil {
		t.Fatalf("UpsertDetectedAccounts after v9 migration failed: %v", err)
	}
}
