package api

import (
	"github.com/tokemon/tokemon/internal/database"
)

// suggestionView is one Insights Suggestions card: the structured suggestion
// plus the prebuilt /sessions URL and formatted token label used by the
// server-rendered page. The get_usage_suggestions MCP tool returns the same
// view so both surfaces stay identical for the same query and filters.
type suggestionView struct {
	database.UsageSuggestion
	SessionsURL string `json:"sessions_url"`
	TokensLabel string `json:"tokens_label"`
}

// buildSuggestionsView maps the forensics suggestions onto renderable cards.
// It returns nil when the query produced no suggestions so the page omits the
// section cleanly.
func buildSuggestionsView(result database.Insights) []suggestionView {
	if result.Forensics == nil || len(result.Forensics.Suggestions) == 0 {
		return nil
	}
	views := make([]suggestionView, 0, len(result.Forensics.Suggestions))
	for _, suggestion := range result.Forensics.Suggestions {
		views = append(views, suggestionView{
			UsageSuggestion: suggestion,
			SessionsURL:     suggestionSessionsURL(result.Filter, suggestion),
			TokensLabel:     compact(suggestion.TokensInvolved),
		})
	}
	return views
}

// suggestionSessionsURL opens the sessions behind a suggestion: the active
// Insights filter narrowed by the suggestion's tool and machine when the
// evidence points at one.
func suggestionSessionsURL(filter database.AnalyticsQuery, suggestion database.UsageSuggestion) string {
	values := sessionsFilterValues(filter)
	if suggestion.Tool != "" {
		values.Set("tool", suggestion.Tool)
	}
	if suggestion.Machine != "" {
		values.Set("machine", suggestion.Machine)
	}
	return "/sessions?" + values.Encode()
}
