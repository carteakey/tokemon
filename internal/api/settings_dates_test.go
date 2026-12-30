package api

import (
	"testing"

	"github.com/tokemon/tokemon/internal/database"
)

func TestSettingsDetectedUntrackedRowsKeepUnknownBillingInputsUnknown(t *testing.T) {
	rows := settingsDetectedUntrackedRows([]database.DetectedAccountSummary{
		{
			Provider:     "anthropic",
			AccountKey:   "acct-1",
			DisplayLabel: "Claude account",
			FirstSeenAt:  "2026-12-01T14:30:00Z",
		},
	}, "2026-12-29")
	if len(rows) != 1 {
		t.Fatalf("got %d rows, want 1", len(rows))
	}
	row := rows[0]
	if row.DefaultMode != "" || row.DefaultUSD != 0 || row.DefaultStart != "" {
		t.Fatalf("unknown provider metadata was guessed: %+v", row)
	}
	if row.EstimatedStart != "" {
		t.Fatalf("EstimatedStart should remain empty without usage-history join: %q", row.EstimatedStart)
	}
}

func TestSettingsDetectedUntrackedRowsPreserveProviderHints(t *testing.T) {
	rows := settingsDetectedUntrackedRows([]database.DetectedAccountSummary{
		{
			Provider:     "zai",
			AccountKey:   "acct-1",
			DisplayLabel: "Z.ai",
			BillingMode:  database.BillingModeSubscription,
			SuggestedUSD: 25,
			ActiveStart:  "2026-11-03",
			ActiveUntil:  "2026-12-20",
		},
	}, "2026-12-29")
	row := rows[0]
	if row.DefaultMode != database.BillingModeSubscription || row.DefaultUSD != 25 || row.DefaultStart != "2026-11-03" {
		t.Fatalf("provider hints not preserved: %+v", row)
	}
	if !row.IsEnded {
		t.Fatal("expired provider hint should be marked ended")
	}
}

func TestSettingsSubscriptionRowsUsePlainCostLabels(t *testing.T) {
	rows, _ := settingsSubscriptionRows([]database.Subscription{
		{Provider: "anthropic", Label: "Claude", BillingMode: database.BillingModeSubscription, MonthlyUSD: 20, StartDate: "2026-01-01"},
		{Provider: "openai", Label: "API", BillingMode: database.BillingModeAPI, StartDate: "2026-01-01"},
	}, "2026-12-29", nil)
	if rows[0].ModeBadge != "Monthly plan" || rows[0].CostLabel != "$20 per month" {
		t.Fatalf("monthly labels = %q / %q", rows[0].ModeBadge, rows[0].CostLabel)
	}
	if rows[1].ModeBadge != "Pay as you go" || rows[1].CostLabel != "Usage-based pricing" {
		t.Fatalf("API labels = %q / %q", rows[1].ModeBadge, rows[1].CostLabel)
	}
}

func TestDefaultSubscriptionRedirectTargetsInsightsValue(t *testing.T) {
	want := "/insights?tab=value&sub_saved=ended#subscriptions"
	if got := defaultSubscriptionRedirect("ended"); got != want {
		t.Fatalf("defaultSubscriptionRedirect = %q, want %q", got, want)
	}
	if got := safeSubscriptionRedirect("/settings?tab=plans", defaultSubscriptionRedirect("1")); got != "/settings?tab=plans" {
		t.Fatalf("redirect override was not preserved: %q", got)
	}
}
