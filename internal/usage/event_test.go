package usage

import (
	"math"
	"strings"
	"testing"
	"time"
)

func TestDeterministicID(t *testing.T) {
	left := DeterministicID("machine", "adapter", "file", 42, "2026-07-11T18:42:00Z", "session")
	right := DeterministicID("machine", "adapter", "file", 42, "2026-07-11T18:42:00Z", "session")
	if left != right {
		t.Fatalf("IDs differ: %q != %q", left, right)
	}
	if left[:7] != "sha256:" {
		t.Fatalf("ID lacks sha256 prefix: %q", left)
	}
}

func validEventForTest() Event {
	return Event{
		SchemaVersion: SchemaVersion,
		EventID:       "event-1",
		Timestamp:     time.Now().UTC(),
		MachineID:     "machine",
		Provider:      "provider",
		Model:         "model",
		Tool:          "tool",
		TokenAccuracy: AccuracyUnknown,
		Source:        Source{Adapter: "adapter", AdapterVersion: "1"},
	}
}

func TestValidatePreservesLegitimateUnknowns(t *testing.T) {
	event := validEventForTest()
	if err := event.Validate(); err != nil {
		t.Fatalf("unknown optional values should remain valid: %v", err)
	}
}

func TestValidateRejectsUnsafeValues(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*Event)
	}{
		{"future timestamp", func(event *Event) { event.Timestamp = time.Now().Add(48 * time.Hour) }},
		{"pre-epoch timestamp", func(event *Event) { event.Timestamp = time.Unix(0, 0).Add(-time.Second) }},
		{"path project", func(event *Event) { event.Project = "/Users/alice/project" }},
		{"currency", func(event *Event) { event.Currency = "usd" }},
		{"infinite cost", func(event *Event) { event.Cost = Float64(math.Inf(1)) }},
		{"inconsistent totals", func(event *Event) {
			event.InputTokens = Int64(3)
			event.TotalTokens = Int64(2)
		}},
		{"sensitive metadata", func(event *Event) { event.Metadata = map[string]any{"prompt": "do not store"} }},
		{"oversized metadata", func(event *Event) {
			event.Metadata = map[string]any{"note": string(make([]byte, MaxMetadataStringSize+1))}
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			event := validEventForTest()
			test.mutate(&event)
			if err := event.Validate(); err == nil {
				t.Fatal("Validate accepted an unsafe value")
			}
		})
	}
}

func TestNormalizeProjectDropsPathAndCase(t *testing.T) {
	for input, want := range map[string]string{
		"/Users/alice/repos/Carteakey.dev":       `carteakey.dev`,
		`C:\\Users\\alice\\repos\\TOKEMON`:       `tokemon`,
		"project-name":                           `project-name`,
		"/":                                      ``,
		"/home/kchauhan/repos/l3ms-wt/builder-a": `l3ms`,
		"/Users/kchauhan/.codex/worktrees/9f8a/tokemon": `tokemon`,
		"draft-1f04e47d-073b-43d1-af53-5a6accb97a25":    ``,
		"scratch-2026-10-13-2ab3cc":                     ``,
		"https-luna-amazon-ca-claims-home":              ``,
	} {
		if got := NormalizeProject(input); got != want {
			t.Errorf("NormalizeProject(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestNormalizeSessionIDHashesUnsafeValuesDeterministically(t *testing.T) {
	if got := NormalizeSessionID("session-123"); got != "session-123" {
		t.Fatalf("safe session id = %q", got)
	}
	for _, value := range []string{"../private title", "/private/repo/session.jsonl", "sk-secret-token"} {
		first := NormalizeSessionID(value)
		if first == value || !strings.HasPrefix(first, "sha256:") || first != NormalizeSessionID(value) {
			t.Fatalf("NormalizeSessionID(%q) = %q, want stable opaque hash", value, first)
		}
	}
}

func TestValidateRejectsUnknownAccuracy(t *testing.T) {
	event := Event{
		SchemaVersion: SchemaVersion,
		EventID:       "event-1",
		Timestamp:     time.Now(),
		MachineID:     "machine",
		Provider:      "provider",
		Model:         "model",
		Tool:          "tool",
		TokenAccuracy: "not-valid",
	}
	if err := event.Validate(); err == nil {
		t.Fatal("Validate accepted an unknown accuracy")
	}
}

func TestSanitizeOutboundPreservesComponentsAndDropsImpossibleTotal(t *testing.T) {
	event := validEventForTest()
	event.InputTokens = Int64(3)
	event.CacheReadTokens = Int64(10)
	event.TotalTokens = Int64(5)
	event.TokenAccuracy = AccuracyReported

	sanitized := SanitizeOutbound(event)
	if sanitized.TotalTokens != nil {
		t.Fatalf("total_tokens = %d, want unknown", *sanitized.TotalTokens)
	}
	if sanitized.InputTokens == nil || *sanitized.InputTokens != 3 || sanitized.CacheReadTokens == nil || *sanitized.CacheReadTokens != 10 {
		t.Fatalf("reported components changed: %+v", sanitized)
	}
	if sanitized.TokenAccuracy != AccuracyUnknown {
		t.Fatalf("token_accuracy = %q, want %q", sanitized.TokenAccuracy, AccuracyUnknown)
	}
	if err := sanitized.Validate(); err != nil {
		t.Fatalf("sanitized event remains invalid: %v", err)
	}
	if event.TotalTokens == nil || *event.TotalTokens != 5 {
		t.Fatal("SanitizeOutbound mutated its input")
	}
}

// Ported from the production-hardening line: deterministic event IDs must
// carry a full hex digest, and every length-bounded field must be enforced.
func TestValidateRejectsBadEventIDFormats(t *testing.T) {
	for _, eventID := range []string{"", "with space", "sha256:short", "sha256:" + strings.Repeat("x", 64), strings.Repeat("a", MaxEventIDLength+1)} {
		event := validEventForTest()
		event.EventID = eventID
		if err := event.Validate(); err == nil {
			t.Errorf("Validate accepted event_id %q", eventID)
		}
	}
}

func TestValidateRejectsOversizedFields(t *testing.T) {
	event := validEventForTest()
	event.MachineID = strings.Repeat("m", MaxMachineIDLength+1)
	if err := event.Validate(); err == nil {
		t.Fatal("Validate accepted an oversized machine_id")
	}
	event = validEventForTest()
	event.Provider = strings.Repeat("p", MaxProviderLength+1)
	if err := event.Validate(); err == nil {
		t.Fatal("Validate accepted an oversized provider")
	}
	event = validEventForTest()
	event.Model = strings.Repeat("m", MaxModelLength+1)
	if err := event.Validate(); err == nil {
		t.Fatal("Validate accepted an oversized model")
	}
	event = validEventForTest()
	event.SessionID = strings.Repeat("s", MaxSessionIDLength+1)
	if err := event.Validate(); err == nil {
		t.Fatal("Validate accepted an oversized session_id")
	}
}
