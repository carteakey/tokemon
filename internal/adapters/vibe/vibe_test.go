package vibe

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tokemon/tokemon/internal/adapters"
	"github.com/tokemon/tokemon/internal/usage"
)

const sessionUUID = "6ae6a314-afda-f4c1-fac9-e5899edd917c"

// Shapes mirror real Vibe 3.1.5 recovery journals; text values are placeholders.
const coreInput = `{"payload":{"checkpoint_settings":null,"input":{"command":{"action_id":"a1","result":{"finish_reason":"tool_call","parts":[{"text":"SECRET"}],"usage":{"cache_write_tokens":0,"cached_input_tokens":135424,"input_tokens":135518,"output_tokens":529,"reasoning_tokens":371,"total_tokens":136047}},"type":"completion_succeeded"},"determinism":{"random_seed":1,"time_unix_ms":1795715810738},"input_id":7,"protocol_version":1}},"previous_record_sha256":"x","record_sha256":"y","recovery_journal_record_version":1,"sequence":1186,"type":"core_input"}` + "\n"
const actionResult = `{"payload":{"action_id":"a1","result":{"action_id":"a1","result":{"finish_reason":"tool_call","parts":"SECRET","usage":{"cache_write_tokens":0,"cached_input_tokens":135424,"input_tokens":135518,"output_tokens":529,"reasoning_tokens":371,"total_tokens":136047}},"type":"completion_succeeded"},"state":"completed"},"sequence":1187,"type":"action_result"}` + "\n"
const toolInput = `{"payload":{"input":{"command":{"type":"tool_succeeded","result":{"output":"input_tokens SECRET"}},"determinism":{"time_unix_ms":1795715810999}}},"sequence":1188,"type":"core_input"}` + "\n"

func writeSession(t *testing.T, home, journal string) string {
	t.Helper()
	dir := filepath.Join(home, ".vibe", "logs", "session", "unified", sessionUUID)
	for gen, model := range map[string]string{"0000000000001181": "deepseek-v4-1-flash-1017", "0000000000001300": "devstral-2"} {
		gdir := filepath.Join(dir, "generations", gen)
		if err := os.MkdirAll(gdir, 0o700); err != nil {
			t.Fatal(err)
		}
		state := `{"core_system_instructions":"SECRET","session_metadata":{"active_model":"` + model + `","cwd":"/home/someone/repos/webapp"}}`
		if err := os.WriteFile(filepath.Join(gdir, "runtime-state.json"), []byte(state), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	jdir := filepath.Join(dir, "journal")
	if err := os.MkdirAll(jdir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(jdir, "0000000000001182.jsonl")
	if err := os.WriteFile(path, []byte(journal), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestParsesCompletionUsageOncePerCall(t *testing.T) {
	home := t.TempDir()
	writeSession(t, home, coreInput+actionResult+toolInput)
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
		t.Fatalf("events = %d, want 1 (action_result duplicates must be ignored)", len(result.Events))
	}
	e := result.Events[0]
	if err := e.Validate(); err != nil {
		t.Fatal(err)
	}
	if e.Provider != "mistral" || e.Tool != "vibe" || e.SessionID != sessionUUID {
		t.Fatalf("identity = %+v", e)
	}
	if e.Model != "deepseek-v4-1-flash-1017" {
		t.Fatalf("model = %q, want generation <= journal start", e.Model)
	}
	if *e.InputTokens != 94 || *e.CacheReadTokens != 135424 || *e.OutputTokens != 529 || *e.ReasoningTokens != 371 || *e.TotalTokens != 136047 {
		t.Fatalf("tokens in=%d cr=%d out=%d rs=%d tot=%d", *e.InputTokens, *e.CacheReadTokens, *e.OutputTokens, *e.ReasoningTokens, *e.TotalTokens)
	}
	if e.Timestamp.UnixMilli() != 1795715810738 {
		t.Fatalf("timestamp = %v", e.Timestamp)
	}
	if e.Project != "webapp" {
		t.Fatalf("project = %q, want only the folder name", e.Project)
	}
	if strings.Contains(e.Project+e.Model+e.SessionID, "SECRET") {
		t.Fatal("content leaked")
	}
}

func TestHoldsBackPartialTail(t *testing.T) {
	home := t.TempDir()
	path := writeSession(t, home, coreInput+coreInput[:30])
	adapter := New(home)
	res, err := adapter.Parse(context.Background(), adapters.Source{Path: path, Identity: sourceIdentity(path)}, adapters.ParseRequest{MachineID: "m"})
	if err != nil || len(res.Events) != 1 || res.Cursor.Offset != int64(len(coreInput)) {
		t.Fatalf("events=%d offset=%d err=%v", len(res.Events), res.Cursor.Offset, err)
	}
}

// A helper session records no model of its own because it runs on its parent's.
func TestHelperSessionsUseTheirParentsModel(t *testing.T) {
	const helperUUID = "0b1c2d3e-0000-4000-8000-000000000001"
	for name, tc := range map[string]struct{ metadata, want string }{
		"inherits":             {`"parent_session_id":"` + sessionUUID + `"`, "devstral-2"},
		"named agent may pin":  {`"parent_session_id":"` + sessionUUID + `","agent_name":"reviewer"`, "unknown"},
		"parent gone":          {`"parent_session_id":"0b1c2d3e-0000-4000-8000-00000000dead"`, "unknown"},
		"parent outside store": {`"parent_session_id":"../` + sessionUUID + `"`, "unknown"},
		"own parent":           {`"parent_session_id":"` + helperUUID + `"`, "unknown"},
	} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			writeSession(t, home, coreInput)
			dir := filepath.Join(home, ".vibe", "logs", "session", "unified", helperUUID)
			for file, body := range map[string]string{
				"generations/0000000000000001/runtime-state.json": `{"session_metadata":{"active_model":null,"cwd":"/home/someone/repos/webapp",` + tc.metadata + `}}`,
				"journal/0000000000000002.jsonl":                  coreInput,
			} {
				path := filepath.Join(dir, file)
				if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			path := filepath.Join(dir, "journal", "0000000000000002.jsonl")
			res, err := New(home).Parse(context.Background(), adapters.Source{Path: path, Identity: sourceIdentity(path)}, adapters.ParseRequest{MachineID: "m"})
			if err != nil || len(res.Events) != 1 {
				t.Fatalf("events = %d, err = %v", len(res.Events), err)
			}
			if e := res.Events[0]; e.Model != tc.want || e.Project != "webapp" {
				t.Fatalf("model = %q, project = %q; want %q, webapp", e.Model, e.Project, tc.want)
			}
		})
	}
}

// Journals read before account keys existed are re-read once, and the event ID
// stays the same so the hub updates those events instead of adding copies.
func TestAttachesAccountToEventsReadByOlderVersions(t *testing.T) {
	home := t.TempDir()
	path := writeSession(t, home, coreInput)
	source := adapters.Source{Path: path, Identity: sourceIdentity(path)}
	old := adapters.Cursor{Identity: source.Identity, Offset: int64(len(coreInput))}

	parse := func(cursor adapters.Cursor) adapters.ParseResult {
		t.Helper()
		res, err := New(home).Parse(context.Background(), source, adapters.ParseRequest{MachineID: "m", Cursor: cursor})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	before := parse(old)
	if len(before.Events) != 1 || before.Events[0].AccountKey != "" {
		t.Fatalf("signed out: events = %+v, want one without an account", before.Events)
	}

	whoami := `{"a":{"format":1,"stored_at_timestamp":1,"payload":{"plan_name":"EDU","customer_id":"cust-1"}}}`
	if err := os.WriteFile(filepath.Join(home, ".vibe", "whoami_cache.json"), []byte(whoami), 0o600); err != nil {
		t.Fatal(err)
	}
	after := parse(old)
	if len(after.Events) != 1 || after.Events[0].AccountKey != usage.HashAccountID("mistral", "cust-1") {
		t.Fatalf("signed in: events = %+v, want the Mistral account key", after.Events)
	}
	if after.Events[0].EventID != before.Events[0].EventID {
		t.Fatal("event ID changed, so the hub would count this usage twice")
	}
	if again := parse(after.Cursor); len(again.Events) != 0 {
		t.Fatalf("journal re-read %d events after the one-time pass", len(again.Events))
	}
}
