package database

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/tokemon/tokemon/internal/catalog"
	"github.com/tokemon/tokemon/internal/usage"
)

func TestDailySummaryFixtureAndTimezoneBucketing(t *testing.T) {
	loc, err := time.LoadLocation("America/Toronto")
	if err != nil {
		t.Fatalf("load timezone: %v", err)
	}
	store, err := OpenWithLocation(t.TempDir()+"/tokemon.db", catalog.Empty(), loc)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	events := []usage.Event{
		// Outside 7-day window (2026-11-30 local) -> must be excluded from 7d avg.
		{
			SchemaVersion: usage.SchemaVersion,
			EventID:       "outside-window",
			Timestamp:     time.Date(2026, 11, 30, 12, 0, 0, 0, loc).UTC(),
			MachineID:     "m1",
			Project:       "old",
			Provider:      "anthropic",
			Model:         "claude-sonnet-4-5",
			Tool:          "claude-code",
			SessionID:     "s-old",
			TotalTokens:   usage.Int64(9999),
			TokenAccuracy: usage.AccuracyReported,
			Source:        usage.Source{Adapter: "claude-code", AdapterVersion: "1"},
		},
		// 3 days prior (2026-12-07 local): 700 tokens.
		{
			SchemaVersion: usage.SchemaVersion,
			EventID:       "d-3",
			Timestamp:     time.Date(2026, 12, 7, 15, 0, 0, 0, loc).UTC(),
			MachineID:     "m1",
			Project:       "tokemon",
			Provider:      "anthropic",
			Model:         "claude-sonnet-4-5",
			Tool:          "claude-code",
			SessionID:     "s-prev3",
			TotalTokens:   usage.Int64(700),
			TokenAccuracy: usage.AccuracyReported,
			Source:        usage.Source{Adapter: "claude-code", AdapterVersion: "1"},
		},
		// Yesterday (2026-12-09 local): 700 tokens (7d total = 1400 -> 200/day avg).
		{
			SchemaVersion: usage.SchemaVersion,
			EventID:       "d-1",
			Timestamp:     time.Date(2026, 12, 9, 20, 0, 0, 0, loc).UTC(),
			MachineID:     "m1",
			Project:       "tokemon",
			Provider:      "openai",
			Model:         "gpt-5",
			Tool:          "codex",
			SessionID:     "s-yest",
			TotalTokens:   usage.Int64(700),
			TokenAccuracy: usage.AccuracyReported,
			Source:        usage.Source{Adapter: "codex", AdapterVersion: "1"},
		},
		// Target day (2026-12-10 local) — 2026-12-10 23:30 EST is 2026-12-11 04:30 UTC!
		// Must still bucket into 2026-12-10 in America/Toronto.
		{
			SchemaVersion:    usage.SchemaVersion,
			EventID:          "d0-s1-a",
			Timestamp:        time.Date(2026, 12, 10, 9, 15, 0, 0, loc).UTC(),
			MachineID:        "m1",
			Project:          "tokemon",
			Provider:         "anthropic",
			Model:            "claude-sonnet-4-5",
			Tool:             "claude-code",
			SessionID:        "sess-big",
			InputTokens:      usage.Int64(100),
			OutputTokens:     usage.Int64(50),
			CacheReadTokens:  usage.Int64(400),
			CacheWriteTokens: usage.Int64(50),
			TotalTokens:      usage.Int64(600),
			Cost:             usage.Float64(0.42),
			TokenAccuracy:    usage.AccuracyReported,
			Source:           usage.Source{Adapter: "claude-code", AdapterVersion: "1"},
		},
		{
			SchemaVersion:   usage.SchemaVersion,
			EventID:         "d0-s1-b",
			Timestamp:       time.Date(2026, 12, 10, 14, 0, 0, 0, loc).UTC(),
			MachineID:       "m1",
			Project:         "tokemon",
			Provider:        "anthropic",
			Model:           "claude-sonnet-4-5",
			Tool:            "claude-code",
			SessionID:       "sess-big",
			InputTokens:     usage.Int64(50),
			OutputTokens:    usage.Int64(50),
			CacheReadTokens: usage.Int64(100),
			TotalTokens:     usage.Int64(200),
			Cost:            usage.Float64(0.18),
			TokenAccuracy:   usage.AccuracyReported,
			Source:          usage.Source{Adapter: "claude-code", AdapterVersion: "1"},
		},
		{
			SchemaVersion: usage.SchemaVersion,
			EventID:       "d0-s2",
			Timestamp:     time.Date(2026, 12, 10, 23, 30, 0, 0, loc).UTC(),
			MachineID:     "m2",
			Project:       "herdr",
			Provider:      "openai",
			Model:         "gpt-5",
			Tool:          "codex",
			SessionID:     "sess-small",
			InputTokens:   usage.Int64(120),
			OutputTokens:  usage.Int64(80),
			TotalTokens:   usage.Int64(200),
			TokenAccuracy: usage.AccuracyReported,
			Source:        usage.Source{Adapter: "codex", AdapterVersion: "1"},
		},
		// Unknown-total event on target day should count in events, not tokens.
		{
			SchemaVersion: usage.SchemaVersion,
			EventID:       "d0-unknown",
			Timestamp:     time.Date(2026, 12, 10, 18, 0, 0, 0, loc).UTC(),
			MachineID:     "m2",
			Project:       "herdr",
			Provider:      "openai",
			Model:         "gpt-5",
			Tool:          "codex",
			SessionID:     "sess-small",
			TokenAccuracy: usage.AccuracyUnknown,
			Source:        usage.Source{Adapter: "codex", AdapterVersion: "1"},
		},
		// Tomorrow (2026-12-11 local): must be excluded.
		{
			SchemaVersion: usage.SchemaVersion,
			EventID:       "d+1",
			Timestamp:     time.Date(2026, 12, 11, 0, 15, 0, 0, loc).UTC(),
			MachineID:     "m1",
			Project:       "tokemon",
			Provider:      "anthropic",
			Model:         "claude-sonnet-4-5",
			Tool:          "claude-code",
			SessionID:     "sess-tomorrow",
			TotalTokens:   usage.Int64(5000),
			TokenAccuracy: usage.AccuracyReported,
			Source:        usage.Source{Adapter: "claude-code", AdapterVersion: "1"},
		},
	}

	if _, err := store.Ingest(ctx, events); err != nil {
		t.Fatalf("ingest: %v", err)
	}

	now := time.Date(2026, 12, 10, 23, 45, 0, 0, loc)
	got, err := store.DailySummaryAt(ctx, "", now)
	if err != nil {
		t.Fatalf("DailySummaryAt: %v", err)
	}

	if got.Date != "2026-12-10" || got.Timezone != "America/Toronto" {
		t.Fatalf("unexpected date/tz: %s / %s", got.Date, got.Timezone)
	}
	if got.Tokens != 1000 || got.InputTokens != 270 || got.OutputTokens != 180 || got.CacheTokens != 550 {
		t.Fatalf("unexpected token totals: %+v", got)
	}
	if got.Events != 4 || got.UnknownEvents != 1 || got.Sessions != 2 {
		t.Fatalf("unexpected event/session counts: events=%d unknown=%d sessions=%d", got.Events, got.UnknownEvents, got.Sessions)
	}
	if math.Abs(got.EstimatedCost.Amount-0.60) > 1e-6 {
		t.Fatalf("unexpected cost: %+v", got.EstimatedCost)
	}
	if !strings.HasPrefix(got.FirstActivity, "2026-12-10T09:15:00") || !strings.HasPrefix(got.LastActivity, "2026-12-10T23:30:00") {
		t.Fatalf("unexpected activity span: %s .. %s", got.FirstActivity, got.LastActivity)
	}

	if len(got.Projects) != 2 || got.Projects[0].Name != "tokemon" || got.Projects[0].Tokens != 800 || got.Projects[0].Sessions != 1 {
		t.Fatalf("unexpected projects breakdown: %+v", got.Projects)
	}
	if len(got.Harnesses) != 2 || got.Harnesses[0].Name != "claude-code" || got.Harnesses[0].Tokens != 800 {
		t.Fatalf("unexpected harnesses breakdown: %+v", got.Harnesses)
	}
	if len(got.Models) != 2 || got.Models[0].Name != "claude-sonnet-4-5" || got.Models[0].Tokens != 800 {
		t.Fatalf("unexpected models breakdown: %+v", got.Models)
	}
	if len(got.Machines) != 2 || got.Machines[0].Name != "m1" || got.Machines[0].Tokens != 800 {
		t.Fatalf("unexpected machines breakdown: %+v", got.Machines)
	}

	if got.LargestSession == nil || got.LargestSession.SessionID != "sess-big" || got.LargestSession.Tokens != 800 || got.LargestSession.Events != 2 {
		t.Fatalf("unexpected largest session: %+v", got.LargestSession)
	}

	if got.Deltas.PreviousDate != "2026-12-09" || got.Deltas.PreviousTokens != 700 || !got.Deltas.HasPreviousDayData {
		t.Fatalf("unexpected previous-day delta: %+v", got.Deltas)
	}
	if got.Deltas.TokenDelta != 300 || got.Deltas.TokenDeltaPct == nil || math.Abs(*got.Deltas.TokenDeltaPct-(300.0*100/700.0)) > 0.01 {
		t.Fatalf("unexpected token delta pct: %+v", got.Deltas)
	}
	if got.Deltas.SevenDayTotalTokens != 1400 || got.Deltas.SevenDayActiveDays != 2 || math.Abs(got.Deltas.SevenDayAvgTokens-200) > 0.01 {
		t.Fatalf("unexpected 7-day baseline: %+v", got.Deltas)
	}
	if got.Deltas.SevenDayDeltaPct == nil || math.Abs(*got.Deltas.SevenDayDeltaPct-400.0) > 0.01 {
		t.Fatalf("unexpected 7-day delta pct: %+v", got.Deltas)
	}

	bullets := BuildDailyBullets(got)
	if len(bullets) < 3 || len(bullets) > 5 {
		t.Fatalf("expected 3-5 bullets, got %d: %v", len(bullets), bullets)
	}
	joined := strings.Join(bullets, "\n")
	for _, want := range []string{"1K tokens", "tokemon", "claude-code", "09:15–23:30", "sess"[:0] + "800 tokens"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("bullets missing %q:\n%s", want, joined)
		}
	}

	rawJSON, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{`"prompt"`, `"response"`, `"title"`, `"source_code"`} {
		if strings.Contains(strings.ToLower(string(rawJSON)), forbidden) {
			t.Fatalf("digest JSON contains forbidden field %s: %s", forbidden, rawJSON)
		}
	}
}

func TestDailySummaryEmptyDayAndInvalidDate(t *testing.T) {
	store, err := Open(t.TempDir()+"/tokemon.db", catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	empty, err := store.DailySummaryAt(ctx, "2026-12-10", time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("DailySummaryAt empty: %v", err)
	}
	if empty.Events != 0 || empty.Tokens != 0 || empty.Sessions != 0 {
		t.Fatalf("expected zero counts on empty day: %+v", empty)
	}
	if empty.LargestSession != nil || len(empty.Projects) != 0 || empty.Deltas.TokenDeltaPct != nil || empty.Deltas.SevenDayDeltaPct != nil {
		t.Fatalf("expected nil/empty optional fields on empty day: %+v", empty)
	}
	bullets := BuildDailyBullets(empty)
	if len(bullets) == 0 || !strings.Contains(bullets[0], "No usage events recorded on 2026-12-10") {
		t.Fatalf("unexpected empty day bullets: %v", bullets)
	}

	if _, err := store.DailySummaryAt(ctx, "not-a-date", time.Now()); !errors.Is(err, ErrInvalidDailySummaryDate) {
		t.Fatalf("expected ErrInvalidDailySummaryDate, got %v", err)
	}
	if _, err := store.DailySummaryAt(ctx, "2026-02-30", time.Now()); !errors.Is(err, ErrInvalidDailySummaryDate) {
		t.Fatalf("expected ErrInvalidDailySummaryDate for impossible date, got %v", err)
	}
}
