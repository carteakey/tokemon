package api

import (
	"fmt"

	"github.com/tokemon/tokemon/internal/database"
)

const insightFindingsLimit = 3

// patternsView is the Patterns tab's view model. View preferences are applied
// by the template.
type patternsView struct {
	Findings    []database.InsightCard
	SessionsURL string
	Hour, Day   *whenMode
	Sessions    *eventsPerSession
}

// whenMode is one side of the "When you work" panel. Initial is the bar the
// readout describes before any interaction.
type whenMode struct {
	Key     string // "hour" or "day"
	Toggle  string
	Aria    string // histogram label
	Table   string // data table label
	Bars    []whenBar
	Initial whenBar
}

type whenBar struct {
	database.InsightDistribution
	Short    string
	Height   float64
	Peak     bool
	Selected bool
}

type eventsPerSession struct {
	Total       int64
	TopByTokens sessionBucket   // zero Tokens means there is no denominator for token shares
	Buckets     []sessionBucket // non-empty buckets only
	Sentence    string          // set instead of a distribution when one bucket holds everything
}

type sessionBucket struct {
	database.SessionArchetypeRow
	Events string
	Index  int
}

func buildPatternsView(result database.Insights) patternsView {
	view := patternsView{
		Findings:    result.Cards[:min(len(result.Cards), insightFindingsLimit)],
		SessionsURL: "/sessions?" + sessionsFilterValues(result.Filter).Encode(),
	}
	if result.DataQuality.KnownEvents > 0 {
		if len(result.Hourly) > 0 {
			view.Hour = newWhenMode(whenMode{Key: "hour", Toggle: "Hour", Aria: "24-hour token rhythm", Table: "24-hour rhythm data table"}, result.Hourly, result.PeakHour, 0)
		}
		if len(result.Weekdays) > 0 {
			view.Day = newWhenMode(whenMode{Key: "day", Toggle: "Day", Aria: "Weekday token rhythm", Table: "Weekday rhythm data table"}, result.Weekdays, result.PeakWeekday, 3)
		}
	}
	if result.Forensics != nil {
		view.Sessions = buildEventsPerSession(result)
	}
	return view
}

// newWhenMode builds the bars for one mode. shortLen truncates the axis label;
// zero keeps it whole.
func newWhenMode(mode whenMode, buckets []database.InsightDistribution, peak string, shortLen int) *whenMode {
	maximum := insightDistributionMax(buckets)
	selected := 0
	mode.Bars = make([]whenBar, len(buckets))
	for index, bucket := range buckets {
		bar := whenBar{InsightDistribution: bucket, Short: bucket.Label, Height: insightBarPercent(bucket.Tokens, maximum), Peak: bucket.Label == peak}
		if shortLen > 0 {
			bar.Short = bucket.Label[:shortLen]
		}
		if bar.Peak {
			selected = index
		}
		mode.Bars[index] = bar
	}
	mode.Bars[selected].Selected = true
	mode.Initial = mode.Bars[selected]
	return &mode
}

// buildEventsPerSession labels the forensic turn-depth buckets as what they
// count: stored events, one of which can stand for many user turns.
func buildEventsPerSession(result database.Insights) *eventsPerSession {
	rows := result.Forensics.SessionArchetypes
	if len(rows) == 0 {
		return nil
	}
	ranges := [...]string{"1–4", "5–20", "21–60", "61+"}
	view := &eventsPerSession{Total: result.Forensics.ModelSwitches.TotalSessions}
	for index, row := range rows {
		if row.Sessions > 0 {
			bucket := sessionBucket{SessionArchetypeRow: row, Events: ranges[index], Index: index}
			view.Buckets = append(view.Buckets, bucket)
			if row.Tokens > view.TopByTokens.Tokens {
				view.TopByTokens = bucket
			}
		}
	}
	if len(view.Buckets) != 1 {
		return view
	}
	count := view.Buckets[0].Events
	if count == "61+" {
		count = "61 or more"
	}
	// Every session holds at least one event, so equal totals mean one each.
	one := view.Total == result.DataQuality.KnownEvents+result.DataQuality.UnknownEvents
	switch {
	case view.Total == 1 && one:
		view.Sentence = "The 1 session had one recorded event."
	case view.Total == 1:
		view.Sentence = fmt.Sprintf("The 1 session had %s recorded events.", count)
	case one:
		view.Sentence = fmt.Sprintf("All %s sessions had one recorded event each.", commas(view.Total))
	default:
		view.Sentence = fmt.Sprintf("All %s sessions had %s recorded events each.", commas(view.Total), count)
	}
	return view
}
