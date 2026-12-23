// Package muse reads metadata-only token usage from Meta Muse Code CLI
// session journals.
package muse

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/tokemon/tokemon/internal/adapters"
	"github.com/tokemon/tokemon/internal/usage"
)

const (
	adapterID = "muse"
	Version   = "0.2.0"
	// Raising cursorVersion re-reads every journal once, so events uploaded by
	// an older version gain what it missed (2: projects). It must stay out of
	// the event ID.
	cursorVersion = "2"
	provider      = "meta"
	// Muse journals carry model input traces on some lines; observed lines
	// peak around 150 KiB. Oversized records are skipped, not fatal.
	maxLineBytes = 8 << 20
	// The workspace is recorded in the first few records of a journal.
	workspaceLines = 20
)

// Adapter reads Muse Code session journals (sessions/YYYY/MM/DD/<id>/
// session.jsonl). Only model_completed usage counters, the model name, the
// session stream ID, the workspace and the record time are read, and only the
// project name of the workspace leaves the machine. Prompts, responses, tool
// calls and titles are ignored.
type Adapter struct {
	roots []string
	cache *adapters.SnapshotCache
}

func New(home string) *Adapter {
	roots := []string{
		filepath.Join(home, ".local", "share", "muse", "sessions"),
		filepath.Join(home, "Library", "Application Support", "muse", "sessions"),
	}
	if xdg := strings.TrimSpace(os.Getenv("XDG_DATA_HOME")); xdg != "" && filepath.IsAbs(xdg) && home != "" {
		if real, err := os.UserHomeDir(); err == nil && filepath.Clean(real) == filepath.Clean(home) {
			roots = append([]string{filepath.Join(xdg, "muse", "sessions")}, roots...)
		}
	}
	return &Adapter{roots: dedupe(roots), cache: adapters.NewSnapshotCache()}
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
		ReasoningTokens: true, SessionID: true, Duration: true,
	}
}

func (a *Adapter) Discover(ctx context.Context) ([]adapters.Source, error) {
	var sources []adapters.Source
	seen := make(map[string]struct{})
	for _, root := range a.roots {
		err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				if errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrPermission) {
					return nil
				}
				return err
			}
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			if entry.IsDir() || entry.Name() != "session.jsonl" {
				return nil
			}
			if _, ok := seen[path]; ok {
				return nil
			}
			seen[path] = struct{}{}
			sources = append(sources, adapters.Source{Path: path, Identity: sourceIdentity(path)})
			return nil
		})
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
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

type record struct {
	RecordType string `json:"record_type"`
	RecordedAt int64  `json:"recorded_at"`
	Stream     struct {
		Kind string `json:"kind"`
		ID   string `json:"id"`
	} `json:"stream"`
	Payload struct {
		Event struct {
			Kind       string `json:"kind"`
			Model      string `json:"model"`
			DurationMS *int64 `json:"duration_ms"`
			Usage      *struct {
				InputTokens      *int64 `json:"input_tokens"`
				OutputTokens     *int64 `json:"output_tokens"`
				CacheReadTokens  *int64 `json:"cache_read_tokens"`
				CachedTokens     *int64 `json:"cached_tokens"`
				CacheWriteTokens *int64 `json:"cache_write_tokens"`
				ReasoningTokens  *int64 `json:"reasoning_tokens"`
			} `json:"usage"`
		} `json:"event"`
	} `json:"payload"`
}

var (
	completedMarker = []byte(`"model_completed"`)
	workspaceMarker = []byte(`"workspace_root"`)
)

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

	project := usage.ResolveProject(workspaceRoot(file))
	cursorIdentity := adapterID + ":" + cursorVersion + ":" + identity
	offset := int64(0)
	if request.Cursor.Identity == cursorIdentity && request.Cursor.Offset > 0 && request.Cursor.Offset <= info.Size() {
		offset = request.Cursor.Offset
	}
	if _, err := file.Seek(offset, io.SeekStart); err != nil {
		return adapters.ParseResult{}, err
	}

	fallbackSession := usage.HashSessionID(source.Path)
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
		if tooLong {
			if errors.Is(readErr, io.EOF) {
				// An unterminated oversized tail may still be growing.
				position = lineOffset
				break
			}
			position += consumed
			continue
		}
		if errors.Is(readErr, io.EOF) && !bytes.HasSuffix(line, []byte{'\n'}) {
			// Muse may still be writing this record; leave it for the next scan.
			position = lineOffset
			break
		}
		position += int64(len(line))
		if bytes.Contains(line, completedMarker) {
			if event, ok := normalize(line, request.MachineID, identity, fallbackSession, lineOffset); ok {
				event.Project = project
				events = append(events, event)
			}
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
	}
	return adapters.ParseResult{
		Events: events,
		Cursor: adapters.Cursor{Identity: cursorIdentity, Offset: position},
	}, nil
}

// workspaceRoot returns the folder a journal's session was started in.
func workspaceRoot(journal io.Reader) string {
	reader := bufio.NewReaderSize(journal, 64*1024)
	for range workspaceLines {
		line, _, tooLong, err := readLine(reader, maxLineBytes)
		if !tooLong && bytes.Contains(line, workspaceMarker) {
			var rec struct {
				Payload struct {
					Record struct {
						WorkspaceRoot string `json:"workspace_root"`
					} `json:"record"`
				} `json:"payload"`
			}
			if json.Unmarshal(line, &rec) == nil && rec.Payload.Record.WorkspaceRoot != "" {
				return rec.Payload.Record.WorkspaceRoot
			}
		}
		if err != nil {
			break
		}
	}
	return ""
}

func normalize(line []byte, machineID, identity, fallbackSession string, offset int64) (usage.Event, bool) {
	var rec record
	if err := json.Unmarshal(line, &rec); err != nil {
		return usage.Event{}, false
	}
	ev := rec.Payload.Event
	if rec.RecordType != "event" || ev.Kind != "model_completed" || ev.Usage == nil || rec.RecordedAt <= 0 {
		return usage.Event{}, false
	}
	u := ev.Usage
	rawInput := nonNegative(u.InputTokens)
	output := nonNegative(u.OutputTokens)
	if rawInput == nil && output == nil {
		return usage.Event{}, false
	}
	cacheRead := nonNegative(u.CacheReadTokens)
	if cacheRead == nil {
		cacheRead = nonNegative(u.CachedTokens)
	}
	cacheWrite := nonNegative(u.CacheWriteTokens)
	reasoning := nonNegative(u.ReasoningTokens)

	// Muse reports input_tokens inclusive of cache reads (and reasoning inside
	// output), matching the OpenAI convention the Codex adapter normalizes.
	var input, total *int64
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
	accuracy := usage.AccuracyUnknown
	if rawInput != nil && output != nil {
		sum := *rawInput + *output
		if cacheWrite != nil {
			sum += *cacheWrite
		}
		total = usage.Int64(sum)
		accuracy = usage.AccuracyDerived
	}

	sessionID := fallbackSession
	if rec.Stream.Kind == "session" {
		if normalized := usage.NormalizeSessionID(rec.Stream.ID); normalized != "" {
			sessionID = normalized
		}
	}
	timestamp := time.UnixMicro(rec.RecordedAt).UTC()
	model := strings.TrimSpace(ev.Model)
	if model == "" {
		model = "unknown"
	}
	var duration *int64
	if ev.DurationMS != nil && *ev.DurationMS >= 0 {
		duration = usage.Int64(*ev.DurationMS)
	}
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
		DurationMS:       duration,
		Currency:         "USD",
		TokenAccuracy:    accuracy,
		Source:           usage.Source{Adapter: adapterID, AdapterVersion: Version, Identity: identity, Offset: offset},
	}, true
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
