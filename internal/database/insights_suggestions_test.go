package database

import (
	"context"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/tokemon/tokemon/internal/catalog"
	"github.com/tokemon/tokemon/internal/usage"
)

func newSuggestionsTestStore(t *testing.T) *Store {
	t.Helper()
	store, err := Open(filepath.Join(t.TempDir(), "suggestions.db"), catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	return store
}

// suggestionEvent builds one usage event. Nil token pointers stay NULL in
// usage_events so tests can exercise unknown-component handling.
func suggestionEvent(id string, at time.Time, machine, tool, adapter, session string, input, cacheRead, cacheWrite *int64) usage.Event {
	event := usage.Event{
		SchemaVersion:    usage.SchemaVersion,
		EventID:          id,
		Timestamp:        at,
		MachineID:        machine,
		SessionID:        session,
		Provider:         "anthropic",
		Model:            "claude-sonnet-4-5",
		Tool:             tool,
		InputTokens:      input,
		OutputTokens:     usage.Int64(1_000),
		CacheReadTokens:  cacheRead,
		CacheWriteTokens: cacheWrite,
		TokenAccuracy:    usage.AccuracyReported,
		Source:           usage.Source{Adapter: adapter, AdapterVersion: "test"},
	}
	var total int64 = 1_000
	for _, component := range []*int64{input, cacheRead, cacheWrite} {
		if component != nil {
			total += *component
		}
	}
	event.TotalTokens = usage.Int64(total)
	return event
}

func runSuggestions(t *testing.T, store *Store, now time.Time) []UsageSuggestion {
	t.Helper()
	ins, err := store.InsightsWithOptions(context.Background(), AnalyticsQuery{Period: "7d", Now: now}, InsightsOptions{IncludeSuggestions: true})
	if err != nil {
		t.Fatal(err)
	}
	if ins.Forensics == nil {
		t.Fatal("IncludeSuggestions must compute forensics")
	}
	return ins.Forensics.Suggestions
}

func assertSuggestionWording(t *testing.T, suggestions []UsageSuggestion) {
	t.Helper()
	for _, suggestion := range suggestions {
		if !strings.Contains(suggestion.Evidence, "tokens involved") {
			t.Errorf("rule %s evidence missing \"tokens involved\": %q", suggestion.Rule, suggestion.Evidence)
		}
		combined := strings.ToLower(suggestion.Title + " " + suggestion.Evidence)
		if strings.Contains(combined, "you will save") || strings.Contains(combined, "you'll save") {
			t.Errorf("rule %s uses savings promise wording: %q / %q", suggestion.Rule, suggestion.Title, suggestion.Evidence)
		}
		if suggestion.TokensInvolved <= 0 {
			t.Errorf("rule %s has non-positive tokens involved: %d", suggestion.Rule, suggestion.TokensInvolved)
		}
	}
}

func findSuggestion(suggestions []UsageSuggestion, rule string) *UsageSuggestion {
	for i := range suggestions {
		if suggestions[i].Rule == rule {
			return &suggestions[i]
		}
	}
	return nil
}

func TestUsageSuggestionsStartFreshSooner(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	store := newSuggestionsTestStore(t)

	var events []usage.Event
	// Four oversized requests (250K prompt each) in one session.
	for i := 0; i < 4; i++ {
		events = append(events, suggestionEvent(
			"large-"+string(rune('a'+i)), now.Add(-time.Hour).Add(time.Duration(i)*time.Minute),
			"machine-a", "claude-code", "claude-code", "sess-large",
			usage.Int64(250_000), usage.Int64(0), usage.Int64(0)))
	}
	// Six small requests keep the large share well above the threshold.
	for i := 0; i < 6; i++ {
		events = append(events, suggestionEvent(
			"small-"+string(rune('a'+i)), now.Add(-30*time.Minute).Add(time.Duration(i)*time.Minute),
			"machine-a", "claude-code", "claude-code", "sess-small",
			usage.Int64(10_000), usage.Int64(0), usage.Int64(0)))
	}
	if _, err := store.Ingest(ctx, events); err != nil {
		t.Fatal(err)
	}

	suggestions := runSuggestions(t, store, now)
	assertSuggestionWording(t, suggestions)
	if len(suggestions) != 1 {
		t.Fatalf("suggestions = %d, want exactly 1 (start-fresh-sooner): %+v", len(suggestions), suggestions)
	}
	got := suggestions[0]
	if got.Rule != "start-fresh-sooner" || got.Title != "Start fresh sooner" {
		t.Errorf("rule/title = %q/%q, want start-fresh-sooner/Start fresh sooner", got.Rule, got.Title)
	}
	if got.TokensInvolved != 1_000_000 {
		t.Errorf("tokens involved = %d, want 1000000 (4 x 250K prompt)", got.TokensInvolved)
	}
	if got.Tool != "claude-code" {
		t.Errorf("tool = %q, want claude-code (dominant large-event tool)", got.Tool)
	}

	// Thin evidence: two oversized requests must not fire the rule.
	thin := newSuggestionsTestStore(t)
	if _, err := thin.Ingest(ctx, events[:2]); err != nil {
		t.Fatal(err)
	}
	if got := runSuggestions(t, thin, now); len(got) != 0 {
		t.Errorf("thin evidence produced %d suggestions, want 0: %+v", len(got), got)
	}
}

func TestUsageSuggestionsTrimStartupContext(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	store := newSuggestionsTestStore(t)

	// Three sessions whose 100K opening prompt is re-sent by 9 follow-ups.
	var events []usage.Event
	for s := 0; s < 3; s++ {
		session := "sess-startup-" + string(rune('a'+s))
		base := now.Add(-2 * time.Hour).Add(time.Duration(s) * 10 * time.Minute)
		events = append(events, suggestionEvent(
			session+"-0", base, "machine-a", "claude-code", "claude-code", session,
			usage.Int64(100_000), usage.Int64(0), usage.Int64(0)))
		for i := 1; i <= 9; i++ {
			events = append(events, suggestionEvent(
				session+"-"+string(rune('a'+i)), base.Add(time.Duration(i)*5*time.Minute),
				"machine-a", "claude-code", "claude-code", session,
				usage.Int64(10_000), usage.Int64(0), usage.Int64(0)))
		}
	}
	if _, err := store.Ingest(ctx, events); err != nil {
		t.Fatal(err)
	}

	suggestions := runSuggestions(t, store, now)
	assertSuggestionWording(t, suggestions)
	if len(suggestions) != 1 {
		t.Fatalf("suggestions = %d, want exactly 1 (trim-startup-context): %+v", len(suggestions), suggestions)
	}
	got := suggestions[0]
	if got.Rule != "trim-startup-context" || got.Title != "Trim what loads at startup" {
		t.Errorf("rule/title = %q/%q", got.Rule, got.Title)
	}
	if got.TokensInvolved != 2_700_000 {
		t.Errorf("tokens involved = %d, want 2700000 (3 sessions x 100K x 9 follow-ups)", got.TokensInvolved)
	}

	// Thin evidence: two sessions, or three sessions with tiny openings.
	thin := newSuggestionsTestStore(t)
	if _, err := thin.Ingest(ctx, events[:20]); err != nil {
		t.Fatal(err)
	}
	if got := runSuggestions(t, thin, now); len(got) != 0 {
		t.Errorf("two sessions produced %d suggestions, want 0: %+v", len(got), got)
	}
}

func TestUsageSuggestionsCompareMachines(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	store := newSuggestionsTestStore(t)

	// The same tool opens sessions with 120K on machine-a vs 40K on machine-b.
	var events []usage.Event
	for i := 0; i < 3; i++ {
		events = append(events, suggestionEvent(
			"ma-"+string(rune('a'+i)), now.Add(-time.Hour).Add(time.Duration(i)*time.Minute),
			"machine-a", "vibe", "vibe", "sess-ma-"+string(rune('a'+i)),
			usage.Int64(120_000), usage.Int64(0), usage.Int64(0)))
		events = append(events, suggestionEvent(
			"mb-"+string(rune('a'+i)), now.Add(-time.Hour).Add(time.Duration(i)*time.Minute),
			"machine-b", "vibe", "vibe", "sess-mb-"+string(rune('a'+i)),
			usage.Int64(40_000), usage.Int64(0), usage.Int64(0)))
	}
	if _, err := store.Ingest(ctx, events); err != nil {
		t.Fatal(err)
	}

	suggestions := runSuggestions(t, store, now)
	assertSuggestionWording(t, suggestions)
	if len(suggestions) != 1 {
		t.Fatalf("suggestions = %d, want exactly 1 (compare-machines): %+v", len(suggestions), suggestions)
	}
	got := suggestions[0]
	if got.Rule != "compare-machines" || got.Title != "Compare machines" {
		t.Errorf("rule/title = %q/%q", got.Rule, got.Title)
	}
	if got.TokensInvolved != 240_000 {
		t.Errorf("tokens involved = %d, want 240000 ((120K-40K) x 3 sessions)", got.TokensInvolved)
	}
	if got.Tool != "vibe" || got.Machine != "machine-a" {
		t.Errorf("tool/machine = %q/%q, want vibe/machine-a", got.Tool, got.Machine)
	}
	if !strings.Contains(got.Evidence, "machine-a") || !strings.Contains(got.Evidence, "machine-b") {
		t.Errorf("evidence should name both machines: %q", got.Evidence)
	}

	// Thin evidence: a single machine, or a ratio below 2x, emits nothing.
	single := newSuggestionsTestStore(t)
	if _, err := single.Ingest(ctx, events[:3]); err != nil {
		t.Fatal(err)
	}
	if got := runSuggestions(t, single, now); len(got) != 0 {
		t.Errorf("single machine produced %d suggestions, want 0: %+v", len(got), got)
	}
	close := newSuggestionsTestStore(t)
	var closeEvents []usage.Event
	for i := 0; i < 3; i++ {
		closeEvents = append(closeEvents, suggestionEvent(
			"ca-"+string(rune('a'+i)), now.Add(-time.Hour).Add(time.Duration(i)*time.Minute),
			"machine-a", "vibe", "vibe", "sess-ca-"+string(rune('a'+i)),
			usage.Int64(120_000), usage.Int64(0), usage.Int64(0)))
		closeEvents = append(closeEvents, suggestionEvent(
			"cb-"+string(rune('a'+i)), now.Add(-time.Hour).Add(time.Duration(i)*time.Minute),
			"machine-b", "vibe", "vibe", "sess-cb-"+string(rune('a'+i)),
			usage.Int64(100_000), usage.Int64(0), usage.Int64(0)))
	}
	if _, err := close.Ingest(ctx, closeEvents); err != nil {
		t.Fatal(err)
	}
	if got := runSuggestions(t, close, now); len(got) != 0 {
		t.Errorf("1.2x ratio produced %d suggestions, want 0: %+v", len(got), got)
	}
}

func TestUsageSuggestionsAvoidColdResumes(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	store := newSuggestionsTestStore(t)

	// One session resumed after 2h gaps three times; each resume re-pays
	// 100K uncached input plus 50K of cache writes.
	var events []usage.Event
	base := now.Add(-8 * time.Hour)
	for i := 0; i < 4; i++ {
		events = append(events, suggestionEvent(
			"cold-"+string(rune('a'+i)), base.Add(time.Duration(i)*2*time.Hour),
			"machine-a", "claude-code", "claude-code", "sess-cold",
			usage.Int64(100_000), usage.Int64(0), usage.Int64(50_000)))
	}
	if _, err := store.Ingest(ctx, events); err != nil {
		t.Fatal(err)
	}

	suggestions := runSuggestions(t, store, now)
	assertSuggestionWording(t, suggestions)
	if len(suggestions) != 1 {
		t.Fatalf("suggestions = %d, want exactly 1 (avoid-cold-resumes): %+v", len(suggestions), suggestions)
	}
	got := suggestions[0]
	if got.Rule != "avoid-cold-resumes" || got.Title != "Don't resume cold sessions" {
		t.Errorf("rule/title = %q/%q", got.Rule, got.Title)
	}
	if got.TokensInvolved != 450_000 {
		t.Errorf("tokens involved = %d, want 450000 (3 resumes x (100K input + 50K cache write))", got.TokensInvolved)
	}

	// Thin evidence: short gaps, or only two cold resumes, emit nothing.
	short := newSuggestionsTestStore(t)
	var shortEvents []usage.Event
	for i := 0; i < 4; i++ {
		shortEvents = append(shortEvents, suggestionEvent(
			"short-"+string(rune('a'+i)), base.Add(time.Duration(i)*30*time.Minute),
			"machine-a", "claude-code", "claude-code", "sess-short",
			usage.Int64(100_000), usage.Int64(0), usage.Int64(50_000)))
	}
	if _, err := short.Ingest(ctx, shortEvents); err != nil {
		t.Fatal(err)
	}
	if got := runSuggestions(t, short, now); len(got) != 0 {
		t.Errorf("30m gaps produced %d suggestions, want 0: %+v", len(got), got)
	}
	two := newSuggestionsTestStore(t)
	if _, err := two.Ingest(ctx, events[:3]); err != nil {
		t.Fatal(err)
	}
	if got := runSuggestions(t, two, now); len(got) != 0 {
		t.Errorf("two cold resumes produced %d suggestions, want 0: %+v", len(got), got)
	}
}

// TestUsageSuggestionsAggregateAdaptersExcluded is the synthetic failing
// input from the brief: aggregate-only rows with huge token counts must never
// produce per-request suggestions, while genuine per-request events are still
// evaluated.
func TestUsageSuggestionsAggregateAdaptersExcluded(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	store := newSuggestionsTestStore(t)

	aggregates := []usage.Event{
		suggestionEvent("agg-copilot", now.Add(-time.Hour), "machine-a", "copilot-cli", "copilot-cli", "sess-copilot", usage.Int64(350_000), usage.Int64(0), usage.Int64(0)),
		suggestionEvent("agg-copilot-short", now.Add(-time.Hour), "machine-a", "copilot", "copilot", "sess-copilot-short", usage.Int64(350_000), usage.Int64(0), usage.Int64(0)),
		suggestionEvent("agg-zcode", now.Add(-time.Hour), "machine-a", "zcode", "zcode", "sess-zcode", usage.Int64(350_000), usage.Int64(0), usage.Int64(0)),
		suggestionEvent("agg-opencode", now.Add(-time.Hour), "machine-a", "opencode", "opencode", "sess-opencode", usage.Int64(350_000), usage.Int64(0), usage.Int64(0)),
		suggestionEvent("agg-hermes", now.Add(-time.Hour), "machine-a", "hermes-agent", "hermes-agent", "sess-hermes", usage.Int64(350_000), usage.Int64(0), usage.Int64(0)),
		suggestionEvent("agg-hermes-short", now.Add(-time.Hour), "machine-a", "hermes", "hermes", "sess-hermes-short", usage.Int64(350_000), usage.Int64(0), usage.Int64(0)),
	}
	// Codex thread-snapshot residual row: total only, no per-request breakdown.
	residual := usage.Event{
		SchemaVersion: usage.SchemaVersion,
		EventID:       "agg-codex-residual",
		Timestamp:     now.Add(-time.Hour),
		MachineID:     "machine-a",
		SessionID:     "sess-codex-residual",
		Provider:      "openai",
		Model:         "gpt-5.6",
		Tool:          "codex",
		TotalTokens:   usage.Int64(500_000),
		TokenAccuracy: usage.AccuracyReported,
		Source:        usage.Source{Adapter: "codex", AdapterVersion: "test"},
	}
	aggregates = append(aggregates, residual)
	// Two genuine small sessions so the window is not empty.
	for i := 0; i < 2; i++ {
		aggregates = append(aggregates, suggestionEvent(
			"small-"+string(rune('a'+i)), now.Add(-time.Minute).Add(time.Duration(i)*time.Minute),
			"machine-a", "claude-code", "claude-code", "sess-small-"+string(rune('a'+i)),
			usage.Int64(10_000), usage.Int64(0), usage.Int64(0)))
	}
	if _, err := store.Ingest(ctx, aggregates); err != nil {
		t.Fatal(err)
	}

	if got := runSuggestions(t, store, now); len(got) != 0 {
		t.Errorf("aggregate-only rows produced %d suggestions, want 0: %+v", len(got), got)
	}
}

// TestUsageSuggestionsPerRequestAdaptersEvaluated proves the genuine
// per-request adapters (claude-code, codex rollout rows, antigravity, vibe,
// muse) all feed the rules.
func TestUsageSuggestionsPerRequestAdaptersEvaluated(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	store := newSuggestionsTestStore(t)

	type producer struct {
		tool, adapter string
		input         int64
		cacheRead     *int64
		cacheWrite    *int64
	}
	producers := []producer{
		{"claude-code", "claude-code", 250_000, usage.Int64(0), usage.Int64(0)},
		{"codex", "codex", 250_000, usage.Int64(0), usage.Int64(0)},
		{"antigravity", "antigravity", 250_000, usage.Int64(10_000), nil},
		{"vibe", "vibe", 250_000, usage.Int64(0), usage.Int64(0)},
		{"muse", "muse", 250_000, usage.Int64(0), usage.Int64(0)},
	}
	var events []usage.Event
	for i, p := range producers {
		events = append(events, suggestionEvent(
			"large-"+p.adapter, now.Add(-time.Hour).Add(time.Duration(i)*time.Minute),
			"machine-a", p.tool, p.adapter, "sess-"+p.adapter,
			usage.Int64(p.input), p.cacheRead, p.cacheWrite))
	}
	for i := 0; i < 5; i++ {
		events = append(events, suggestionEvent(
			"small-"+string(rune('a'+i)), now.Add(-30*time.Minute).Add(time.Duration(i)*time.Minute),
			"machine-a", "claude-code", "claude-code", "sess-small-"+string(rune('a'+i)),
			usage.Int64(10_000), usage.Int64(0), usage.Int64(0)))
	}
	if _, err := store.Ingest(ctx, events); err != nil {
		t.Fatal(err)
	}

	suggestions := runSuggestions(t, store, now)
	got := findSuggestion(suggestions, "start-fresh-sooner")
	if got == nil {
		t.Fatalf("no start-fresh-sooner suggestion from genuine per-request events: %+v", suggestions)
	}
	// 4 x 250K + (250K input + 10K cache read) = 1.26M; every producer must
	// contribute, so the exact total proves none was wrongly excluded.
	if got.TokensInvolved != 1_260_000 {
		t.Errorf("tokens involved = %d, want 1260000 (all five per-request producers counted)", got.TokensInvolved)
	}
}

func TestUsageSuggestionsNullHandling(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)

	// Unknown input stays unknown: cache-only rows must not trigger rules.
	t.Run("unknown input never coerced", func(t *testing.T) {
		store := newSuggestionsTestStore(t)
		var events []usage.Event
		for i := 0; i < 4; i++ {
			events = append(events, suggestionEvent(
				"cacheonly-"+string(rune('a'+i)), now.Add(-time.Hour).Add(time.Duration(i)*time.Minute),
				"machine-a", "antigravity", "antigravity", "sess-cacheonly",
				nil, usage.Int64(300_000), nil))
		}
		if _, err := store.Ingest(ctx, events); err != nil {
			t.Fatal(err)
		}
		if got := runSuggestions(t, store, now); len(got) != 0 {
			t.Errorf("NULL input rows produced %d suggestions, want 0: %+v", len(got), got)
		}
	})

	// Known input with unreported cache components evaluates on the lower
	// bound: NULL cache components contribute zero, never fabricated tokens.
	t.Run("null cache components lower bound", func(t *testing.T) {
		store := newSuggestionsTestStore(t)
		var events []usage.Event
		for i := 0; i < 3; i++ {
			events = append(events, suggestionEvent(
				"large-"+string(rune('a'+i)), now.Add(-time.Hour).Add(time.Duration(i)*time.Minute),
				"machine-a", "antigravity", "antigravity", "sess-large-"+string(rune('a'+i)),
				usage.Int64(250_000), nil, nil))
		}
		for i := 0; i < 6; i++ {
			events = append(events, suggestionEvent(
				"small-"+string(rune('a'+i)), now.Add(-30*time.Minute).Add(time.Duration(i)*time.Minute),
				"machine-a", "antigravity", "antigravity", "sess-small-"+string(rune('a'+i)),
				usage.Int64(10_000), nil, nil))
		}
		if _, err := store.Ingest(ctx, events); err != nil {
			t.Fatal(err)
		}
		suggestions := runSuggestions(t, store, now)
		got := findSuggestion(suggestions, "start-fresh-sooner")
		if got == nil {
			t.Fatalf("no suggestion for known-input rows: %+v", suggestions)
		}
		if got.TokensInvolved != 750_000 {
			t.Errorf("tokens involved = %d, want 750000 (3 x 250K; NULL cache adds nothing)", got.TokensInvolved)
		}
	})

	// Total-only rows (no per-request breakdown at all) are excluded even
	// when their adapter label is a per-request one.
	t.Run("total-only rows excluded", func(t *testing.T) {
		store := newSuggestionsTestStore(t)
		event := usage.Event{
			SchemaVersion: usage.SchemaVersion,
			EventID:       "total-only",
			Timestamp:     now.Add(-time.Hour),
			MachineID:     "machine-a",
			SessionID:     "sess-total-only",
			Provider:      "anthropic",
			Model:         "claude-sonnet-4-5",
			Tool:          "vibe",
			TotalTokens:   usage.Int64(900_000),
			TokenAccuracy: usage.AccuracyReported,
			Source:        usage.Source{Adapter: "vibe", AdapterVersion: "test"},
		}
		if _, err := store.Ingest(ctx, []usage.Event{event}); err != nil {
			t.Fatal(err)
		}
		if got := runSuggestions(t, store, now); len(got) != 0 {
			t.Errorf("total-only row produced %d suggestions, want 0: %+v", len(got), got)
		}
	})
}

// TestUsageSuggestionsNeighboringValidCase is the brief's neighboring valid
// case: a single-machine fleet with two short Claude Code sessions must
// produce zero suggestions while the rest of Insights keeps working.
func TestUsageSuggestionsNeighboringValidCase(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	store := newSuggestionsTestStore(t)

	var events []usage.Event
	for s := 0; s < 2; s++ {
		session := "sess-short-" + string(rune('a'+s))
		base := now.Add(-time.Hour).Add(time.Duration(s) * 20 * time.Minute)
		for i := 0; i < 3; i++ {
			events = append(events, suggestionEvent(
				session+"-"+string(rune('a'+i)), base.Add(time.Duration(i)*10*time.Minute),
				"machine-a", "claude-code", "claude-code", session,
				usage.Int64(40_000), usage.Int64(5_000), usage.Int64(0)))
		}
	}
	if _, err := store.Ingest(ctx, events); err != nil {
		t.Fatal(err)
	}

	// The full public Insights path must also carry (empty) suggestions.
	ins, err := store.Insights(ctx, AnalyticsQuery{Period: "7d", Now: now})
	if err != nil {
		t.Fatal(err)
	}
	if ins.Forensics == nil {
		t.Fatal("full Insights must compute forensics")
	}
	if len(ins.Forensics.Suggestions) != 0 {
		t.Errorf("neighboring valid case produced %d suggestions, want 0: %+v", len(ins.Forensics.Suggestions), ins.Forensics.Suggestions)
	}
	if ins.DataQuality.KnownEvents != 6 {
		t.Errorf("known events = %d, want 6 (existing insights unchanged)", ins.DataQuality.KnownEvents)
	}
}

// TestUsageSuggestionsRule1JointToolMachineAttribution is the review round 1
// regression test: Rule 1 must attribute Tool and Machine jointly, so the
// sessions URL never combines a tool and a machine that never co-occur.
func TestUsageSuggestionsRule1JointToolMachineAttribution(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	store := newSuggestionsTestStore(t)

	// claude-code has 6 oversized events split 2+2+2 across three machines;
	// codex has 4 oversized events, all on oci-1. The marginal mode of tool
	// (claude-code, 6 events) and of machine (oci-1, 4 events) never co-occur.
	var events []usage.Event
	for i, machine := range []string{"mac-a", "mac-a", "mac-b", "mac-b", "mac-c", "mac-c"} {
		events = append(events, suggestionEvent(
			fmt.Sprintf("joint-cc-%d", i), now.Add(-time.Hour).Add(time.Duration(i)*time.Minute),
			machine, "claude-code", "claude-code", fmt.Sprintf("sess-joint-cc-%d", i),
			usage.Int64(250_000), usage.Int64(0), usage.Int64(0)))
	}
	for i := 0; i < 4; i++ {
		events = append(events, suggestionEvent(
			fmt.Sprintf("joint-cx-%d", i), now.Add(-time.Hour).Add(time.Duration(i)*time.Minute),
			"oci-1", "codex", "codex", fmt.Sprintf("sess-joint-cx-%d", i),
			usage.Int64(250_000), usage.Int64(0), usage.Int64(0)))
	}
	if _, err := store.Ingest(ctx, events); err != nil {
		t.Fatal(err)
	}

	suggestions := runSuggestions(t, store, now)
	assertSuggestionWording(t, suggestions)
	got := findSuggestion(suggestions, "start-fresh-sooner")
	if got == nil {
		t.Fatalf("no start-fresh-sooner suggestion: %+v", suggestions)
	}
	// The joint pair with the most oversized tokens is (codex, oci-1) at 1M;
	// each (claude-code, mac-*) pair holds 500K. Marginal-mode attribution
	// emitted (claude-code, oci-1), which matches zero sessions.
	if got.Tool != "codex" || got.Machine != "oci-1" {
		t.Errorf("tool/machine = %q/%q, want the co-occurring pair codex/oci-1", got.Tool, got.Machine)
	}
	if got.Tool == "claude-code" && got.Machine == "oci-1" {
		t.Errorf("tool/machine combine a tool and machine that never co-occur: %q/%q", got.Tool, got.Machine)
	}
	// The returned pair must be one that actually produced oversized events.
	coOccurring := map[[2]string]bool{
		{"claude-code", "mac-a"}: true,
		{"claude-code", "mac-b"}: true,
		{"claude-code", "mac-c"}: true,
		{"codex", "oci-1"}:       true,
	}
	if !coOccurring[[2]string{got.Tool, got.Machine}] {
		t.Errorf("tool/machine pair %q/%q never produced oversized events", got.Tool, got.Machine)
	}
}

// TestUsageSuggestionsRankingAndCap fires all four rules at once and checks
// the top-three cap, the descending tokens-involved order, and determinism.
func TestUsageSuggestionsRankingAndCap(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	store := newSuggestionsTestStore(t)

	var events []usage.Event
	// Rule 2 (largest): three sessions re-sending a 100K opening 9 times.
	for s := 0; s < 3; s++ {
		session := "sess-startup-" + string(rune('a'+s))
		base := now.Add(-3 * time.Hour).Add(time.Duration(s) * 10 * time.Minute)
		events = append(events, suggestionEvent(session+"-0", base, "machine-a", "claude-code", "claude-code", session, usage.Int64(100_000), usage.Int64(0), usage.Int64(0)))
		for i := 1; i <= 9; i++ {
			events = append(events, suggestionEvent(session+"-"+string(rune('a'+i)), base.Add(time.Duration(i)*5*time.Minute), "machine-a", "claude-code", "claude-code", session, usage.Int64(10_000), usage.Int64(0), usage.Int64(0)))
		}
	}
	// Rule 1: three 300K-prompt single-request sessions.
	for i := 0; i < 3; i++ {
		events = append(events, suggestionEvent("large-"+string(rune('a'+i)), now.Add(-2*time.Hour).Add(time.Duration(i)*time.Minute), "machine-a", "claude-code", "claude-code", "sess-large-"+string(rune('a'+i)), usage.Int64(300_000), usage.Int64(0), usage.Int64(0)))
	}
	// Rule 4: one session with three 2h-gap resumes at 150K cold tokens each.
	coldBase := now.Add(-9 * time.Hour)
	for i := 0; i < 4; i++ {
		events = append(events, suggestionEvent("cold-"+string(rune('a'+i)), coldBase.Add(time.Duration(i)*2*time.Hour), "machine-a", "claude-code", "claude-code", "sess-cold", usage.Int64(100_000), usage.Int64(0), usage.Int64(50_000)))
	}
	// Rule 3 (smallest): vibe opens at 190K on machine-x vs 60K on machine-y.
	for i := 0; i < 3; i++ {
		events = append(events, suggestionEvent("mx-"+string(rune('a'+i)), now.Add(-time.Hour).Add(time.Duration(i)*time.Minute), "machine-x", "vibe", "vibe", "sess-mx-"+string(rune('a'+i)), usage.Int64(190_000), usage.Int64(0), usage.Int64(0)))
		events = append(events, suggestionEvent("my-"+string(rune('a'+i)), now.Add(-time.Hour).Add(time.Duration(i)*time.Minute), "machine-y", "vibe", "vibe", "sess-my-"+string(rune('a'+i)), usage.Int64(60_000), usage.Int64(0), usage.Int64(0)))
	}
	if _, err := store.Ingest(ctx, events); err != nil {
		t.Fatal(err)
	}

	suggestions := runSuggestions(t, store, now)
	assertSuggestionWording(t, suggestions)
	if len(suggestions) != 3 {
		t.Fatalf("suggestions = %d, want capped at 3: %+v", len(suggestions), suggestions)
	}
	wantOrder := []struct {
		rule   string
		tokens int64
	}{
		{"trim-startup-context", 3_150_000}, // 3 x 100K x 9 + 150K x 3 (cold session)
		{"start-fresh-sooner", 900_000},     // 3 x 300K
		{"avoid-cold-resumes", 450_000},     // 3 x 150K
	}
	for i, want := range wantOrder {
		if suggestions[i].Rule != want.rule || suggestions[i].TokensInvolved != want.tokens {
			t.Errorf("suggestion %d = %s/%d, want %s/%d", i, suggestions[i].Rule, suggestions[i].TokensInvolved, want.rule, want.tokens)
		}
	}
	if got := findSuggestion(suggestions, "compare-machines"); got != nil {
		t.Errorf("compare-machines (390K) should be capped out by the top three: %+v", got)
	}

	// Deterministic: identical query returns identical suggestions.
	again := runSuggestions(t, store, now)
	if !reflect.DeepEqual(suggestions, again) {
		t.Errorf("suggestions not deterministic:\nfirst:  %+v\nsecond: %+v", suggestions, again)
	}
}
