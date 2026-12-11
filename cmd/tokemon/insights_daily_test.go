package main

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tokemon/tokemon/internal/api"
	"github.com/tokemon/tokemon/internal/catalog"
	"github.com/tokemon/tokemon/internal/database"
	"github.com/tokemon/tokemon/internal/usage"
)

func TestInsightsDailyLocalDatabaseTextAndJSON(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "tokemon.db")
	store, err := database.Open(dbPath, catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Ingest(context.Background(), []usage.Event{
		{
			SchemaVersion: usage.SchemaVersion,
			EventID:       "cli-daily-1",
			Timestamp:     time.Date(2026, 12, 10, 14, 0, 0, 0, time.UTC),
			MachineID:     "m1",
			Project:       "tokemon",
			Provider:      "anthropic",
			Model:         "claude-sonnet-4-5",
			Tool:          "claude-code",
			SessionID:     "sess-1",
			TotalTokens:   usage.Int64(1200),
			TokenAccuracy: usage.AccuracyReported,
			Source:        usage.Source{Adapter: "claude-code", AdapterVersion: "1"},
		},
	}); err != nil {
		store.Close()
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	catPath := filepath.Join(dir, "models.yaml")
	target := insightsTarget{
		dbPath:      dbPath,
		catalogPath: catPath,
		timezone:    "UTC",
	}

	var textBuf bytes.Buffer
	if err := writeInsightsDaily(context.Background(), target, "2026-12-10", false, &textBuf); err != nil {
		t.Fatalf("writeInsightsDaily text: %v", err)
	}
	text := textBuf.String()
	for _, want := range []string{"Daily summary · 2026-12-10 (UTC)", "1.2K tokens", "tokemon", "claude-code"} {
		if !strings.Contains(text, want) {
			t.Fatalf("CLI text missing %q:\n%s", want, text)
		}
	}

	var jsonBuf bytes.Buffer
	if err := writeInsightsDaily(context.Background(), target, "2026-12-10", true, &jsonBuf); err != nil {
		t.Fatalf("writeInsightsDaily json: %v", err)
	}
	var parsed api.DailySummaryResponse
	if err := json.Unmarshal(jsonBuf.Bytes(), &parsed); err != nil {
		t.Fatalf("decode CLI json: %v", err)
	}
	if parsed.Digest.Tokens != 1200 || parsed.NarrativeStatus != api.InsightsRecapDisabled {
		t.Fatalf("unexpected CLI json output: %+v", parsed)
	}
}
