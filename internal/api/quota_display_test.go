package api

import (
	"strings"
	"testing"

	"github.com/tokemon/tokemon/internal/database"
)

func TestQuotaViewsCombinedBudgetUsesMoreUsedDimension(t *testing.T) {
	tokensBudget, costBudget := int64(100_000), 100.0
	tests := []struct {
		name       string
		tokensUsed int64
		costUsed   *float64
		wantUsed   string
		wantBudget string
		wantDetail string
	}{
		{
			name:       "tokens are primary",
			tokensUsed: 80_000,
			costUsed:   new(20.0),
			wantUsed:   "80,000 tokens",
			wantBudget: "100,000 tokens",
			wantDetail: "Estimated cost $20.00 / $100.00",
		},
		{
			name:       "cost is primary",
			tokensUsed: 20_000,
			costUsed:   new(80.0),
			wantUsed:   "$80.00",
			wantBudget: "$100.00",
			wantDetail: "20,000 / 100,000 tokens",
		},
		{
			name:       "unknown cost remains unknown",
			tokensUsed: 80_000,
			costUsed:   nil,
			wantUsed:   "80,000 tokens",
			wantBudget: "100,000 tokens",
			wantDetail: "Estimated cost Unknown / $100.00",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			view := quotaViews([]database.QuotaStatus{{
				TokensUsed: tt.tokensUsed, TokensBudget: &tokensBudget,
				CostUsed: tt.costUsed, CostBudget: &costBudget,
			}})[0]
			if view.UsedLabel != tt.wantUsed || view.BudgetLabel != tt.wantBudget {
				t.Fatalf("labels = %q / %q, want %q / %q", view.UsedLabel, view.BudgetLabel, tt.wantUsed, tt.wantBudget)
			}
			if !strings.Contains(view.Detail, tt.wantDetail) {
				t.Fatalf("detail = %q, want it to contain %q", view.Detail, tt.wantDetail)
			}
		})
	}
}
