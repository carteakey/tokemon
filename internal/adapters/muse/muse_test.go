package muse

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tokemon/tokemon/internal/adapters"
)

const sessionUUID = "01a2606e-b001-7311-8ed2-b17e967538de"

// Shapes mirror real Muse Code 1.4.28 journals; text values are placeholders.
const completed = `{"schema_version":1,"id":"r1","stream":{"kind":"session","id":"` + sessionUUID + `"},"sequence":75,"recorded_at":1796914702306652,"record_type":"event","durability":"durable","causation_id":null,"payload_type":"runtime.session","payload_schema_version":1,"payload":{"event":{"duration_ms":4980,"estimated_prompt_tokens":44362,"kind":"model_completed","model":"muse-ember-1.1","usage":{"cache_read_tokens":44020,"cache_write_tokens":0,"cached_tokens":44020,"input_tokens":44085,"output_tokens":46,"reasoning_tokens":24}},"kind":"run","run_id":"run-1"}}` + "\n"
const assistant = `{"schema_version":1,"id":"r2","stream":{"kind":"session","id":"` + sessionUUID + `"},"recorded_at":1796914702306999,"record_type":"event","payload":{"event":{"kind":"assistant_message_committed","text":"SECRET RESPONSE model_completed"}}}` + "\n"
const attribution = `{"schema_version":1,"id":"r3","stream":{"kind":"session","id":"` + sessionUUID + `"},"recorded_at":1796914702307000,"record_type":"event","payload":{"event":{"kind":"goal_usage_attribution","record":{"quantity":{"input_tokens":5,"output_tokens":5}}}}}` + "\n"

func writeSession(t *testing.T, home, body string) string {
	t.Helper()
	dir := filepath.Join(home, ".local", "share", "muse", "sessions", "2026", "12", "10", sessionUUID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "session.jsonl")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestParsesModelCompletedUsageOnly(t *testing.T) {
	home := t.TempDir()
	writeSession(t, home, completed+assistant+attribution)
	adapter := New(home)
	sources, err := adapter.Discover(context.Background())
	if err != nil || len(sources) != 1 {
		t.Fatalf("discover = %v, %v", sources, err)
	}
	result, err := adapter.Parse(context.Background(), sources[0], adapters.ParseRequest{MachineID: "m"})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Events) != 1 {
		t.Fatalf("events = %d, want 1", len(result.Events))
	}
	e := result.Events[0]
	if err := e.Validate(); err != nil {
		t.Fatal(err)
	}
	if e.Provider != "meta" || e.Tool != "muse" || e.Model != "muse-ember-1.1" || e.SessionID != sessionUUID {
		t.Fatalf("identity fields = %+v", e)
	}
	if *e.InputTokens != 65 || *e.CacheReadTokens != 44020 || *e.OutputTokens != 46 || *e.ReasoningTokens != 24 || *e.TotalTokens != 44131 {
		t.Fatalf("tokens in=%d cr=%d out=%d rs=%d tot=%d", *e.InputTokens, *e.CacheReadTokens, *e.OutputTokens, *e.ReasoningTokens, *e.TotalTokens)
	}
	if e.Timestamp.UnixMicro() != 1796914702306652 || *e.DurationMS != 4980 {
		t.Fatalf("timestamp/duration = %v %v", e.Timestamp, *e.DurationMS)
	}
	if strings.Contains(e.Project+e.Model, "SECRET") {
		t.Fatal("content leaked")
	}
}

func TestResumesFromCursorAndHoldsPartialLine(t *testing.T) {
	home := t.TempDir()
	path := writeSession(t, home, completed+completed[:40])
	adapter := New(home)
	src := adapters.Source{Path: path, Identity: sourceIdentity(path)}
	first, err := adapter.Parse(context.Background(), src, adapters.ParseRequest{MachineID: "m"})
	if err != nil || len(first.Events) != 1 {
		t.Fatalf("first = %d events, %v", len(first.Events), err)
	}
	if first.Cursor.Offset != int64(len(completed)) {
		t.Fatalf("cursor %d, want %d (partial line held back)", first.Cursor.Offset, len(completed))
	}
	if err := os.WriteFile(path, []byte(completed+completed), 0o600); err != nil {
		t.Fatal(err)
	}
	second, err := adapter.Parse(context.Background(), src, adapters.ParseRequest{MachineID: "m", Cursor: first.Cursor})
	if err != nil || len(second.Events) != 1 {
		t.Fatalf("second = %d events, %v", len(second.Events), err)
	}
	if second.Events[0].EventID == first.Events[0].EventID {
		t.Fatal("distinct records must have distinct IDs")
	}
}

func TestSkipsOversizedLines(t *testing.T) {
	home := t.TempDir()
	huge := `{"x":"` + strings.Repeat("a", maxLineBytes+10) + `"}` + "\n"
	writeSession(t, home, huge+completed)
	adapter := New(home)
	sources, _ := adapter.Discover(context.Background())
	result, err := adapter.Parse(context.Background(), sources[0], adapters.ParseRequest{MachineID: "m"})
	if err != nil || len(result.Events) != 1 {
		t.Fatalf("events = %d, err %v", len(result.Events), err)
	}
}
