package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tokemon/tokemon/internal/catalog"
	"github.com/tokemon/tokemon/internal/database"
	"github.com/tokemon/tokemon/internal/evolution"
	"github.com/tokemon/tokemon/internal/usage"
)

func codexEvent(id string, total int64) usage.Event {
	return usage.Event{
		SchemaVersion: usage.SchemaVersion, EventID: id, Timestamp: time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC),
		MachineID: "m1", SessionID: "thread-1", AccountKey: "openai-a96f03a9", Provider: "openai", Model: "gpt-5", Tool: "codex",
		TotalTokens: usage.Int64(total), TokenAccuracy: usage.AccuracyReported,
		Source: usage.Source{Adapter: "codex", AdapterVersion: "0.7.0"},
	}
}

func codexDetail(id string, total int64) usage.Event {
	event := codexEvent(id, total)
	event.InputTokens, event.OutputTokens = usage.Int64(total), usage.Int64(0)
	event.CacheReadTokens, event.CacheWriteTokens, event.ReasoningTokens = usage.Int64(0), usage.Int64(0), usage.Int64(0)
	return event
}

func writeJSONL(t *testing.T, path string, events ...usage.Event) {
	t.Helper()
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	for _, event := range events {
		if err := json.NewEncoder(file).Encode(event); err != nil {
			t.Fatal(err)
		}
	}
}

func runCLI(t *testing.T, args ...string) {
	t.Helper()
	if err := run(args); err != nil {
		t.Fatalf("tokemon %v: %v", args, err)
	}
}

// assertHub checks lifetime total, the residual row, and that every row kept
// its account key.
func assertHub(t *testing.T, path string, wantTotal, wantResidual int64) {
	t.Helper()
	store, err := database.Open(path, catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	total, err := store.LifetimeTokens(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if total != wantTotal || evolution.Stage(total) != evolution.Stage(wantTotal) {
		t.Fatalf("lifetime = %d, want %d", total, wantTotal)
	}
	events, err := store.Events(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var residual int64
	for _, event := range events {
		if event.AccountKey != "openai-a96f03a9" {
			t.Fatalf("event %s account key = %q", event.EventID, event.AccountKey)
		}
		if event.InputTokens == nil {
			residual += *event.TotalTokens
		}
	}
	if residual != wantResidual {
		t.Fatalf("residual = %d, want %d", residual, wantResidual)
	}
}

func TestExportReplaysIntoAnEmptyHub(t *testing.T) {
	snapshot, detail := codexEvent("thread-snapshot", 1000), codexDetail("det-1", 600)
	for name, tc := range map[string]struct {
		ingest   [][]usage.Event
		total    int64
		residual int64
	}{
		"snapshot then detail": {[][]usage.Event{{snapshot}, {detail}}, 1000, 400},
		"detail then snapshot": {[][]usage.Event{{detail}, {snapshot}}, 1000, 400},
		"snapshot only":        {[][]usage.Event{{snapshot}}, 1000, 1000},
		"fully covered":        {[][]usage.Event{{snapshot}, {codexDetail("det-full", 1000)}}, 1000, 0},
		"detail only":          {[][]usage.Event{{detail}}, 600, 0},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			source, target := filepath.Join(dir, "source.db"), filepath.Join(dir, "target.db")
			input, exported := filepath.Join(dir, "input.jsonl"), filepath.Join(dir, "export.jsonl")
			for _, batch := range tc.ingest {
				writeJSONL(t, input, batch...)
				runCLI(t, "import", "--database", source, input)
			}
			assertHub(t, source, tc.total, tc.residual)
			runCLI(t, "export", "--database", source, exported)
			for range 2 {
				runCLI(t, "import", "--database", target, exported)
				assertHub(t, target, tc.total, tc.residual)
			}
			assertHub(t, source, tc.total, tc.residual)

			if tc.residual != 400 {
				return
			}
			writeJSONL(t, input, codexDetail("det-2", 300))
			runCLI(t, "import", "--database", target, input)
			assertHub(t, target, 1000, 100)
		})
	}
}

// Rows that predate codex_thread_totals, and threads whose detailed rows were
// purged, must not replay as more than the source hub counts.
func TestExportDoesNotInflateTotals(t *testing.T) {
	for name, tc := range map[string]struct {
		damage string
		total  int64
	}{
		"no thread total": {`DELETE FROM codex_thread_totals`, 400},
		"purged detail":   {`DELETE FROM usage_events WHERE event_id = 'det-1'`, 400},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			source, target := filepath.Join(dir, "source.db"), filepath.Join(dir, "target.db")
			input, exported := filepath.Join(dir, "input.jsonl"), filepath.Join(dir, "export.jsonl")
			events := []usage.Event{codexEvent("thread-snapshot", 1000), codexDetail("det-1", 600)}
			if name == "no thread total" {
				events = []usage.Event{codexEvent("thread-snapshot", 400)}
			}
			writeJSONL(t, input, events...)
			runCLI(t, "import", "--database", source, input)
			execSQL(t, source, tc.damage)
			runCLI(t, "export", "--database", source, exported)
			runCLI(t, "import", "--database", target, exported)
			assertHub(t, target, tc.total, 400)
		})
	}
}

func execSQL(t *testing.T, path, statement string) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(statement); err != nil {
		t.Fatal(err)
	}
}
