// Package vibe reads metadata-only token usage from Mistral Vibe CLI session
// recovery journals (Vibe 3.x "unified" session layout).
package vibe

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/tokemon/tokemon/internal/adapters"
	"github.com/tokemon/tokemon/internal/adapters/accounts"
	"github.com/tokemon/tokemon/internal/usage"
)

const (
	adapterID = "vibe"
	Version   = "0.3.0"
	// Raising cursorVersion re-reads every journal once, so events uploaded by
	// an older version gain what it missed (2: account keys, 3: projects and
	// helper sessions' models). It must stay out of the event ID.
	cursorVersion = "3"
	// Every model Vibe serves, including third-party publishers such as
	// DeepSeek, is hosted and billed by Mistral against the Vibe plan.
	provider     = "mistral"
	maxLineBytes = 16 << 20
)

// Adapter reads ~/.vibe/logs/session/unified/<session>/journal/*.jsonl.
// Only completion usage counters and their deterministic timestamps are read,
// plus the active model, parent session and working directory from the
// session's runtime state; only the project name leaves the machine. Messages,
// system instructions and tool calls are ignored.
type Adapter struct {
	home        string
	roots       []string
	cache       *adapters.SnapshotCache
	accountKeys *accounts.KeyCache
}

func New(home string) *Adapter {
	roots := []string{filepath.Join(home, ".vibe", "logs", "session", "unified")}
	if vibeHome := strings.TrimSpace(os.Getenv("VIBE_HOME")); vibeHome != "" && filepath.IsAbs(vibeHome) {
		if real, err := os.UserHomeDir(); err == nil && filepath.Clean(real) == filepath.Clean(home) {
			roots = append([]string{filepath.Join(vibeHome, "logs", "session", "unified")}, roots...)
		}
	}
	return &Adapter{
		home:        home,
		roots:       dedupe(roots),
		cache:       adapters.NewSnapshotCache(),
		accountKeys: accounts.NewKeyCache(),
	}
}

func (a *Adapter) ID() string { return adapterID }

func (a *Adapter) NormalizeModel(raw string) string {
	if model := strings.TrimSpace(raw); model != "" {
		return model
	}
	return "unknown"
}

func (a *Adapter) Capabilities() adapters.Capabilities {
	return adapters.Capabilities{
		InputTokens: true, OutputTokens: true, CacheTokens: true,
		ReasoningTokens: true, SessionID: true,
	}
}

func (a *Adapter) Discover(ctx context.Context) ([]adapters.Source, error) {
	var sources []adapters.Source
	seen := make(map[string]struct{})
	for _, root := range a.roots {
		paths, err := filepath.Glob(filepath.Join(root, "*", "journal", "*.jsonl"))
		if err != nil {
			return nil, err
		}
		for _, path := range paths {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if _, ok := seen[path]; ok {
				continue
			}
			info, err := os.Stat(path)
			if err != nil || info.IsDir() {
				continue
			}
			seen[path] = struct{}{}
			sources = append(sources, adapters.Source{Path: path, Identity: sourceIdentity(path)})
		}
	}
	sort.Slice(sources, func(i, j int) bool { return sources[i].Path < sources[j].Path })
	a.cache.Prune(seen)
	return sources, nil
}

func (a *Adapter) Parse(ctx context.Context, source adapters.Source, request adapters.ParseRequest) (adapters.ParseResult, error) {
	if strings.TrimSpace(request.MachineID) == "" {
		return adapters.ParseResult{}, errors.New("machine ID is required")
	}
	signature, err := adapters.Signature(source.Path)
	if err != nil {
		return adapters.ParseResult{}, err
	}
	identity := source.Identity
	if identity == "" {
		identity = sourceIdentity(source.Path)
	}
	if cached, err, ok := a.cache.Lookup(source.Path, signature, identity, request.Cursor); ok {
		return cached, err
	}
	result, err := a.parse(ctx, source, request, identity)
	a.cache.Store(source.Path, signature, identity, request.Cursor, result, err)
	return result, err
}

type journalRecord struct {
	Type    string `json:"type"`
	Payload struct {
		Input struct {
			Determinism struct {
				TimeUnixMS int64 `json:"time_unix_ms"`
			} `json:"determinism"`
			Command struct {
				Type   string `json:"type"`
				Result struct {
					Usage *struct {
						InputTokens       *int64 `json:"input_tokens"`
						CachedInputTokens *int64 `json:"cached_input_tokens"`
						CacheWriteTokens  *int64 `json:"cache_write_tokens"`
						OutputTokens      *int64 `json:"output_tokens"`
						ReasoningTokens   *int64 `json:"reasoning_tokens"`
						TotalTokens       *int64 `json:"total_tokens"`
					} `json:"usage"`
				} `json:"result"`
			} `json:"command"`
		} `json:"input"`
	} `json:"payload"`
}

var usageMarker = []byte(`"input_tokens"`)

func (a *Adapter) parse(ctx context.Context, source adapters.Source, request adapters.ParseRequest, identity string) (adapters.ParseResult, error) {
	file, err := os.Open(source.Path)
	if err != nil {
		return adapters.ParseResult{}, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return adapters.ParseResult{}, err
	}
	cursorIdentity := adapterID + ":" + cursorVersion + ":" + identity
	offset := int64(0)
	if request.Cursor.Identity == cursorIdentity && request.Cursor.Offset > 0 && request.Cursor.Offset <= info.Size() {
		offset = request.Cursor.Offset
		if _, err := file.Seek(offset, io.SeekStart); err != nil {
			return adapters.ParseResult{}, err
		}
	}

	sessionDir := filepath.Dir(filepath.Dir(source.Path))
	sessionID := usage.NormalizeSessionID(filepath.Base(sessionDir))
	if sessionID == "" {
		sessionID = usage.HashSessionID(sessionDir)
	}
	metadata := readSessionMetadata(sessionDir, journalGeneration(source.Path))
	model := sessionModel(sessionDir, metadata)
	project := usage.ResolveProject(metadata.CWD)
	accountKey := a.accountKeys.ResolveMistralKey(a.home)

	reader := bufio.NewReaderSize(file, 64*1024)
	position := offset
	var events []usage.Event
	for {
		if err := ctx.Err(); err != nil {
			return adapters.ParseResult{}, err
		}
		lineOffset := position
		line, consumed, tooLong, readErr := readLine(reader, maxLineBytes)
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return adapters.ParseResult{}, readErr
		}
		if errors.Is(readErr, io.EOF) && (tooLong || !bytes.HasSuffix(line, []byte{'\n'})) {
			// Vibe may still be appending this record.
			position = lineOffset
			break
		}
		position += consumed
		if !tooLong && bytes.Contains(line, usageMarker) {
			if event, ok := normalize(line, request.MachineID, identity, sessionID, model, lineOffset); ok {
				event.AccountKey = accountKey
				event.Project = project
				events = append(events, event)
			}
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
	}
	return adapters.ParseResult{Events: events, Cursor: adapters.Cursor{Identity: cursorIdentity, Offset: position}}, nil
}

func normalize(line []byte, machineID, identity, sessionID, model string, offset int64) (usage.Event, bool) {
	var rec journalRecord
	if err := json.Unmarshal(line, &rec); err != nil {
		return usage.Event{}, false
	}
	// The same counters also appear on the matching action_result record;
	// core_input is the one that carries the deterministic call time.
	cmd := rec.Payload.Input.Command
	if rec.Type != "core_input" || cmd.Type != "completion_succeeded" || cmd.Result.Usage == nil {
		return usage.Event{}, false
	}
	ms := rec.Payload.Input.Determinism.TimeUnixMS
	if ms <= 0 {
		return usage.Event{}, false
	}
	u := cmd.Result.Usage
	rawInput := nonNegative(u.InputTokens)
	output := nonNegative(u.OutputTokens)
	if rawInput == nil && output == nil {
		return usage.Event{}, false
	}
	cacheRead := nonNegative(u.CachedInputTokens)
	cacheWrite := nonNegative(u.CacheWriteTokens)
	reasoning := nonNegative(u.ReasoningTokens)
	var input *int64
	if rawInput != nil {
		cached := int64(0)
		if cacheRead != nil {
			cached = min(*cacheRead, *rawInput)
			cacheRead = usage.Int64(cached)
		}
		input = usage.Int64(*rawInput - cached)
	}
	if reasoning != nil && output != nil {
		reasoning = usage.Int64(min(*reasoning, *output))
	}
	total := nonNegative(u.TotalTokens)
	accuracy := usage.AccuracyReported
	if total == nil {
		accuracy = usage.AccuracyUnknown
		if rawInput != nil && output != nil {
			total = usage.Int64(*rawInput + *output)
			accuracy = usage.AccuracyDerived
		}
	}
	timestamp := time.UnixMilli(ms).UTC()
	return usage.Event{
		SchemaVersion:    usage.SchemaVersion,
		EventID:          usage.DeterministicID(machineID, adapterID, identity, offset, timestamp.Format(time.RFC3339Nano), sessionID),
		Timestamp:        timestamp,
		MachineID:        machineID,
		SessionID:        sessionID,
		Provider:         provider,
		Model:            model,
		Tool:             adapterID,
		InputTokens:      input,
		OutputTokens:     output,
		CacheReadTokens:  cacheRead,
		CacheWriteTokens: cacheWrite,
		ReasoningTokens:  reasoning,
		TotalTokens:      total,
		Currency:         "USD",
		TokenAccuracy:    accuracy,
		Source:           usage.Source{Adapter: adapterID, AdapterVersion: Version, Identity: identity, Offset: offset},
	}, true
}

// journalGeneration returns the numeric generation a journal file starts at,
// e.g. journal/0000000000001182.jsonl -> 1182, or -1 when unparseable.
func journalGeneration(path string) int64 {
	name := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	n, err := strconv.ParseInt(name, 10, 64)
	if err != nil {
		return -1
	}
	return n
}

// sessionMetadata is the only part of a runtime state checkpoint that is read.
type sessionMetadata struct {
	ActiveModel     string `json:"active_model"`
	AgentName       string `json:"agent_name"`
	CWD             string `json:"cwd"`
	ParentSessionID string `json:"parent_session_id"`
}

// maxParentDepth bounds the walk from a helper session to the one it inherits
// its model from.
const maxParentDepth = 8

// sessionModel returns the model a session ran on. Helper sessions record none
// because they run on their parent's model, unless a named agent profile may
// have pinned another one; that case stays unknown.
func sessionModel(sessionDir string, metadata sessionMetadata) string {
	for range maxParentDepth {
		if model := strings.TrimSpace(metadata.ActiveModel); model != "" {
			return model
		}
		parent := metadata.ParentSessionID
		if metadata.AgentName != "" || parent == "" || parent == ".." || parent != filepath.Base(parent) {
			break
		}
		sessionDir = filepath.Join(filepath.Dir(sessionDir), parent)
		metadata = readSessionMetadata(sessionDir, -1)
	}
	return "unknown"
}

// readSessionMetadata merges the runtime state checkpoints, preferring the
// newest one at or before the journal's generation and falling back to the
// newest overall for whatever that leaves empty.
func readSessionMetadata(sessionDir string, generation int64) sessionMetadata {
	paths, _ := filepath.Glob(filepath.Join(sessionDir, "generations", "*", "runtime-state.json"))
	type checkpoint struct {
		gen  int64
		path string
	}
	var checkpoints []checkpoint
	for _, path := range paths {
		n, err := strconv.ParseInt(filepath.Base(filepath.Dir(path)), 10, 64)
		if err != nil {
			continue
		}
		checkpoints = append(checkpoints, checkpoint{n, path})
	}
	sort.Slice(checkpoints, func(i, j int) bool { return checkpoints[i].gen > checkpoints[j].gen })
	ordered := make([]checkpoint, 0, 2*len(checkpoints))
	for _, c := range checkpoints {
		if generation >= 0 && c.gen <= generation {
			ordered = append(ordered, c)
		}
	}
	ordered = append(ordered, checkpoints...)
	var merged sessionMetadata
	for _, c := range ordered {
		var state struct {
			SessionMetadata sessionMetadata `json:"session_metadata"`
		}
		raw, err := os.ReadFile(c.path)
		if err != nil || json.Unmarshal(raw, &state) != nil {
			continue
		}
		found := state.SessionMetadata
		merged.ActiveModel = cmp.Or(merged.ActiveModel, found.ActiveModel)
		merged.AgentName = cmp.Or(merged.AgentName, found.AgentName)
		merged.CWD = cmp.Or(merged.CWD, found.CWD)
		merged.ParentSessionID = cmp.Or(merged.ParentSessionID, found.ParentSessionID)
		if merged.ActiveModel != "" && merged.CWD != "" {
			break
		}
	}
	return merged
}

// readLine reads one newline-terminated record. Records longer than limit are
// consumed and reported as tooLong without being buffered in memory.
func readLine(reader *bufio.Reader, limit int) (line []byte, consumed int64, tooLong bool, err error) {
	for {
		chunk, readErr := reader.ReadSlice('\n')
		consumed += int64(len(chunk))
		if !tooLong {
			if len(line)+len(chunk) > limit {
				tooLong = true
				line = nil
			} else {
				line = append(line, chunk...)
			}
		}
		if readErr == bufio.ErrBufferFull {
			continue
		}
		return line, consumed, tooLong, readErr
	}
}

func nonNegative(value *int64) *int64 {
	if value == nil || *value < 0 {
		return nil
	}
	return usage.Int64(*value)
}

func sourceIdentity(path string) string {
	return adapters.HashIdentity(adapterID + ":" + filepath.Clean(path))
}

func dedupe(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	out := values[:0]
	for _, value := range values {
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	return out
}

var _ adapters.Adapter = (*Adapter)(nil)
