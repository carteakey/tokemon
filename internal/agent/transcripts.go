package agent

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/tokemon/tokemon/internal/transcripts"
)

// Opt-in transcript capture. The agent is metadata-only by default and
// never reads or uploads chat bodies unless TOKEMON_CAPTURE_TRANSCRIPTS=true
// says so explicitly. Even then, sessions are filtered by the
// allow/deny lists and every message is redacted locally BEFORE upload;
// the hub redacts again as defense in depth. See docs/transcripts-vault.md.
const (
	envCaptureTranscripts      = "TOKEMON_CAPTURE_TRANSCRIPTS"
	envTranscriptAllowProjects = "TOKEMON_TRANSCRIPT_ALLOW_PROJECTS"
	envTranscriptDenyProjects  = "TOKEMON_TRANSCRIPT_DENY_PROJECTS"
	envTranscriptAllowPaths    = "TOKEMON_TRANSCRIPT_ALLOW_PATHS"
	envTranscriptDenyPaths     = "TOKEMON_TRANSCRIPT_DENY_PATHS"
)

// TranscriptConfig is the agent-side capture gate plus filter lists.
type TranscriptConfig struct {
	Enabled bool
	Filter  transcripts.Filter
}

// TranscriptConfigFromEnv builds the capture config from the process
// environment. Capture defaults to false.
func TranscriptConfigFromEnv() TranscriptConfig {
	return TranscriptConfigFromLookup(os.Getenv)
}

// TranscriptConfigFromLookup is TranscriptConfigFromEnv with an injectable
// lookup, for tests.
func TranscriptConfigFromLookup(getenv func(string) string) TranscriptConfig {
	return TranscriptConfig{
		Enabled: parseLooseBool(getenv(envCaptureTranscripts)),
		Filter: transcripts.Filter{
			AllowProjects: splitTranscriptList(getenv(envTranscriptAllowProjects)),
			DenyProjects:  splitTranscriptList(getenv(envTranscriptDenyProjects)),
			AllowPaths:    splitTranscriptList(getenv(envTranscriptAllowPaths)),
			DenyPaths:     splitTranscriptList(getenv(envTranscriptDenyPaths)),
		},
	}
}

func parseLooseBool(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "1", "t", "true", "yes", "on", "y":
		return true
	case "", "0", "f", "false", "no", "off", "n":
		return false
	}
	parsed, err := strconv.ParseBool(strings.TrimSpace(value))
	return err == nil && parsed
}

func splitTranscriptList(value string) []string {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	var out []string
	for _, item := range strings.Split(value, ",") {
		if item = strings.TrimSpace(item); item != "" {
			out = append(out, item)
		}
	}
	return out
}

// PrepareTranscriptBatch applies the capture filter and local redaction to a
// batch, returning a copy safe to upload: denied sessions and their messages
// are dropped, and every kept message body is scrubbed. The caller's batch
// is not modified.
func PrepareTranscriptBatch(batch transcripts.Batch, config TranscriptConfig) transcripts.Batch {
	prepared := transcripts.Batch{
		Sessions: []transcripts.Session{},
		Messages: []transcripts.Message{},
	}
	allowed := make(map[string]bool, len(batch.Sessions))
	for _, session := range batch.Sessions {
		if !config.Filter.AllowedSession(session) {
			continue
		}
		allowed[session.SessionID] = true
		prepared.Sessions = append(prepared.Sessions, session)
	}
	for _, message := range batch.Messages {
		if !allowed[message.SessionID] {
			continue
		}
		message.Content = transcripts.Redact(message.Content)
		prepared.Messages = append(prepared.Messages, message)
	}
	return prepared
}

// UploadTranscripts uploads a prepared transcript batch to the hub vault.
// When capture is disabled it is a strict no-op: no filtering work product
// is sent and no HTTP request is made. When enabled but nothing survives
// filtering, it also makes no request.
func (c Client) UploadTranscripts(ctx context.Context, batch transcripts.Batch, config TranscriptConfig) (transcripts.IngestResult, error) {
	var result transcripts.IngestResult
	if !config.Enabled {
		return result, nil
	}
	prepared := PrepareTranscriptBatch(batch, config)
	if len(prepared.Sessions) == 0 && len(prepared.Messages) == 0 {
		return result, nil
	}
	if strings.TrimSpace(c.ServerURL) == "" {
		return result, fmt.Errorf("server URL is required")
	}
	if err := c.postJSON(ctx, "/api/v1/transcripts/batch", prepared, &result); err != nil {
		return transcripts.IngestResult{}, err
	}
	return result, nil
}
