// Package codex reads metadata-only token counters from Codex session logs.
package codex

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/tokemon/tokemon/internal/adapters"
	"github.com/tokemon/tokemon/internal/adapters/accounts"
	"github.com/tokemon/tokemon/internal/usage"
)

// maxCodexRecordBytes bounds one JSONL record, matching the previous scanner
// limit so a pathological line cannot grow without bound.
const maxCodexRecordBytes = 64 << 20

const (
	adapterID = "codex"
	Version   = "0.6.0"
)

type Adapter struct {
	home           string
	root           string
	cache          *adapters.SnapshotCache
	directories    *adapters.DirectoryCache
	handles        *adapters.SQLiteHandles
	accountKeys    *accounts.KeyCache
	codexTimeline  *accounts.Timeline
	sessionFiles   map[string]string
	metadataByPath map[string]sessionMetadata
	// metadataSigs remembers the file signature each indexed session log had
	// when its metadata was read, so refreshSessionIndex can skip unchanged
	// files instead of re-reading every log on every poll.
	metadataSigs map[string]adapters.FileSignature
	// readMetadata is injectable for tests; nil uses readSessionMetadata.
	readMetadata func(ctx context.Context, path string) (sessionMetadata, bool, error)
}

func New(home string) *Adapter {
	return &Adapter{
		home:        home,
		root:        filepath.Join(home, ".codex"),
		cache:       adapters.NewSnapshotCache(),
		directories: adapters.NewDirectoryCache(),
		handles:     adapters.NewSQLiteHandles(8),
		accountKeys: accounts.NewKeyCache(),
	}
}

// WithAccountTimeline attaches an observed account-switch timeline so events
// are attributed to the account active at each event's timestamp.
func (a *Adapter) WithAccountTimeline(timeline *accounts.Timeline) *Adapter {
	a.codexTimeline = timeline
	return a
}

func (a *Adapter) metadataReader() func(ctx context.Context, path string) (sessionMetadata, bool, error) {
	if a.readMetadata != nil {
		return a.readMetadata
	}
	return readSessionMetadata
}

func (a *Adapter) ID() string { return adapterID }

func (a *Adapter) NormalizeModel(raw string) string { return strings.TrimSpace(raw) }

func (a *Adapter) Capabilities() adapters.Capabilities {
	return adapters.Capabilities{InputTokens: true, OutputTokens: true, CacheTokens: true, ReasoningTokens: true, SessionID: true, Duration: true}
}

func (a *Adapter) Discover(ctx context.Context) ([]adapters.Source, error) {
	logs, err := a.discoverLogs(ctx)
	if err != nil {
		return nil, err
	}
	if err := a.refreshSessionIndex(ctx, logs); err != nil {
		return nil, err
	}

	// Thread snapshots are always discovered, even when rollout logs exist:
	// rollouts can be archived or deleted before their full usage was parsed.
	// The server keeps the snapshot as the residual between tokens_used and
	// the detailed events, so both sources together stay exact.
	paths, err := filepath.Glob(filepath.Join(a.root, "state_*.sqlite"))
	if err != nil {
		return nil, err
	}
	sort.Strings(paths)
	sources := make([]adapters.Source, 0, len(logs)+len(paths))
	sources = append(sources, logs...)
	for _, path := range paths {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		sources = append(sources, adapters.Source{Path: path})
	}
	seen := make(map[string]struct{}, len(sources))
	for _, source := range sources {
		seen[source.Path] = struct{}{}
	}
	a.cache.Prune(seen)
	return sources, nil
}

func isZstdLog(path string) bool {
	return strings.HasSuffix(strings.ToLower(path), ".jsonl.zst")
}

func isLogSource(path string) bool {
	return strings.EqualFold(filepath.Ext(path), ".jsonl") || isZstdLog(path)
}

type zstdReadCloser struct {
	dec  *zstd.Decoder
	file *os.File
}

func (r zstdReadCloser) Read(p []byte) (int, error) {
	return r.dec.Read(p)
}

func (r zstdReadCloser) Close() error {
	r.dec.Close()
	return r.file.Close()
}

func openLogReader(path string) (io.ReadCloser, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	if !isZstdLog(path) {
		return file, nil
	}
	dec, err := zstd.NewReader(file, zstd.WithDecoderConcurrency(1))
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	return zstdReadCloser{dec: dec, file: file}, nil
}

func (a *Adapter) discoverLogs(ctx context.Context) ([]adapters.Source, error) {
	var sources []adapters.Source
	for _, root := range []string{filepath.Join(a.root, "sessions"), filepath.Join(a.root, "archived_sessions")} {
		paths, err := a.directories.Paths(ctx, root, ".jsonl", ".jsonl.zst")
		if err != nil && !os.IsNotExist(err) {
			return nil, err
		}
		for _, path := range paths {
			sources = append(sources, adapters.Source{Path: path, Identity: adapters.HashIdentity(path)})
		}
	}
	sort.Slice(sources, func(i, j int) bool { return sources[i].Path < sources[j].Path })
	return sources, nil
}

func (a *Adapter) Parse(ctx context.Context, source adapters.Source, request adapters.ParseRequest) (adapters.ParseResult, error) {
	if strings.TrimSpace(request.MachineID) == "" {
		return adapters.ParseResult{}, fmt.Errorf("machine ID is required")
	}
	if isLogSource(source.Path) {
		return a.parseLog(ctx, source, request)
	}
	return a.parseThreadSnapshots(ctx, source, request)
}

type logRecord struct {
	Type      string          `json:"type"`
	Timestamp string          `json:"timestamp"`
	Payload   json.RawMessage `json:"payload"`
}

type sessionMetadata struct {
	ID                 string `json:"id"`
	SessionID          string `json:"session_id"`
	ModelProvider      string `json:"model_provider"`
	CWD                string `json:"cwd"`
	ForkedFromID       string `json:"forked_from_id"`
	ForkedFromIDAlt    string `json:"forkedFromId"`
	ParentSessionID    string `json:"parent_session_id"`
	ParentSessionIDAlt string `json:"parentSessionId"`
	Timestamp          string `json:"timestamp"`
}

type turnContext struct {
	Model string `json:"model"`
	CWD   string `json:"cwd"`
}

type eventPayload struct {
	Type string     `json:"type"`
	Info *tokenInfo `json:"info"`
}

type tokenInfo struct {
	Model           string      `json:"model"`
	ModelName       string      `json:"model_name"`
	LastTokenUsage  *tokenUsage `json:"last_token_usage"`
	TotalTokenUsage *tokenUsage `json:"total_token_usage"`
}

type tokenUsage struct {
	InputTokens           int64 `json:"input_tokens"`
	CachedInputTokens     int64 `json:"cached_input_tokens"`
	CacheReadInputTokens  int64 `json:"cache_read_input_tokens"`
	CacheWriteInputTokens int64 `json:"cache_write_input_tokens"`
	OutputTokens          int64 `json:"output_tokens"`
	ReasoningTokens       int64 `json:"reasoning_output_tokens"`
	TotalTokens           int64 `json:"total_tokens"`
}

type normalizedTokenUsage struct {
	InputTokens       int64
	CachedInputTokens int64
	CacheWriteTokens  int64
	OutputTokens      int64
	ReasoningTokens   int64
	TotalTokens       int64
}

func normalizeTokenUsage(tokens *tokenUsage) normalizedTokenUsage {
	if tokens == nil {
		return normalizedTokenUsage{}
	}
	input := max(0, tokens.InputTokens)
	cached := max(0, tokens.CachedInputTokens)
	if cached == 0 {
		cached = max(0, tokens.CacheReadInputTokens)
	}
	cached = min(cached, input)
	cacheWrite := max(0, tokens.CacheWriteInputTokens)
	output := max(0, tokens.OutputTokens)
	reasoning := min(max(0, tokens.ReasoningTokens), output)
	total := max(0, tokens.TotalTokens)
	if total == 0 && (input > 0 || output > 0) {
		total = input + output
	}
	return normalizedTokenUsage{
		InputTokens:       input,
		CachedInputTokens: cached,
		CacheWriteTokens:  cacheWrite,
		OutputTokens:      output,
		ReasoningTokens:   reasoning,
		TotalTokens:       total,
	}
}

func (value normalizedTokenUsage) delta(previous normalizedTokenUsage) normalizedTokenUsage {
	input := max(0, value.InputTokens-previous.InputTokens)
	cached := min(input, max(0, value.CachedInputTokens-previous.CachedInputTokens))
	output := max(0, value.OutputTokens-previous.OutputTokens)
	reasoning := min(output, max(0, value.ReasoningTokens-previous.ReasoningTokens))
	return normalizedTokenUsage{
		InputTokens:       input - cached,
		CachedInputTokens: cached,
		CacheWriteTokens:  max(0, value.CacheWriteTokens-previous.CacheWriteTokens),
		OutputTokens:      output,
		ReasoningTokens:   reasoning,
		TotalTokens:       max(0, value.TotalTokens-previous.TotalTokens),
	}
}

func (value normalizedTokenUsage) isZero() bool {
	return value.InputTokens == 0 && value.CachedInputTokens == 0 && value.CacheWriteTokens == 0 && value.OutputTokens == 0 && value.ReasoningTokens == 0 && value.TotalTokens == 0
}

func (metadata sessionMetadata) forkParentID() string {
	return firstNonEmpty(metadata.ForkedFromID, metadata.ForkedFromIDAlt, metadata.ParentSessionID, metadata.ParentSessionIDAlt)
}

func (metadata sessionMetadata) forkTimestamp(fallback string) string {
	return firstNonEmpty(metadata.Timestamp, fallback)
}

func eventTokenUsage(value normalizedTokenUsage) normalizedTokenUsage {
	cached := min(max(0, value.CachedInputTokens), max(0, value.InputTokens))
	return normalizedTokenUsage{
		InputTokens:       max(0, value.InputTokens) - cached,
		CachedInputTokens: cached,
		CacheWriteTokens:  max(0, value.CacheWriteTokens),
		OutputTokens:      max(0, value.OutputTokens),
		ReasoningTokens:   min(max(0, value.ReasoningTokens), max(0, value.OutputTokens)),
		TotalTokens:       max(0, value.TotalTokens),
	}
}

func subtractInheritedPrefix(value normalizedTokenUsage, remaining *normalizedTokenUsage) normalizedTokenUsage {
	adjusted := normalizedTokenUsage{
		InputTokens:       max(0, value.InputTokens-remaining.InputTokens),
		CachedInputTokens: max(0, value.CachedInputTokens-remaining.CachedInputTokens),
		CacheWriteTokens:  max(0, value.CacheWriteTokens-remaining.CacheWriteTokens),
		OutputTokens:      max(0, value.OutputTokens-remaining.OutputTokens),
		ReasoningTokens:   max(0, value.ReasoningTokens-remaining.ReasoningTokens),
		TotalTokens:       max(0, value.TotalTokens-remaining.TotalTokens),
	}
	remaining.InputTokens = max(0, remaining.InputTokens-value.InputTokens)
	remaining.CachedInputTokens = max(0, remaining.CachedInputTokens-value.CachedInputTokens)
	remaining.CacheWriteTokens = max(0, remaining.CacheWriteTokens-value.CacheWriteTokens)
	remaining.OutputTokens = max(0, remaining.OutputTokens-value.OutputTokens)
	remaining.ReasoningTokens = max(0, remaining.ReasoningTokens-value.ReasoningTokens)
	remaining.TotalTokens = max(0, remaining.TotalTokens-value.TotalTokens)
	return adjusted
}

func readSessionMetadata(ctx context.Context, path string) (sessionMetadata, bool, error) {
	file, err := openLogReader(path)
	if err != nil {
		return sessionMetadata{}, false, err
	}
	defer file.Close()

	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 64*1024), 64*1024*1024)
	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return sessionMetadata{}, false, err
		}
		line := scanner.Bytes()
		if !bytes.Contains(line, []byte(`"session_meta"`)) {
			continue
		}
		var record logRecord
		if err := json.Unmarshal(line, &record); err != nil || record.Type != "session_meta" {
			continue
		}
		var metadata sessionMetadata
		if err := json.Unmarshal(record.Payload, &metadata); err != nil {
			continue
		}
		metadata.Timestamp = metadata.forkTimestamp(record.Timestamp)
		return metadata, true, nil
	}
	return sessionMetadata{}, false, scanner.Err()
}

func (a *Adapter) refreshSessionIndex(ctx context.Context, sources []adapters.Source) error {
	// Re-reading every session log on every poll made Discover cost O(total
	// log bytes) per cycle. A session_meta line is written once at the top of
	// the log and never moves, so the index is kept across cycles keyed by
	// file signature: unchanged files reuse their cached metadata and only
	// new or changed files are read.
	read := a.metadataReader()
	files := make(map[string]string, len(sources))
	metadataByPath := make(map[string]sessionMetadata, len(sources))
	metadataSigs := make(map[string]adapters.FileSignature, len(sources))
	for _, source := range sources {
		if err := ctx.Err(); err != nil {
			return err
		}
		signature, err := adapters.Signature(source.Path)
		if err != nil {
			continue
		}
		metadata, cached := a.metadataByPath[source.Path]
		if !cached || a.metadataSigs[source.Path] != signature {
			read, ok, err := read(ctx, source.Path)
			if err != nil || !ok {
				continue
			}
			metadata = read
		}
		metadataByPath[source.Path] = metadata
		metadataSigs[source.Path] = signature
		if id := firstNonEmpty(metadata.ID, metadata.SessionID); id != "" {
			if _, exists := files[id]; !exists {
				files[id] = source.Path
			}
		}
	}
	a.sessionFiles = files
	a.metadataByPath = metadataByPath
	a.metadataSigs = metadataSigs
	return nil
}

func (a *Adapter) sourceMetadata(ctx context.Context, path string) (sessionMetadata, bool) {
	if metadata, ok := a.metadataByPath[path]; ok {
		return metadata, true
	}
	metadata, ok, err := readSessionMetadata(ctx, path)
	return metadata, ok && err == nil
}

func (a *Adapter) logCacheIdentity(ctx context.Context, source adapters.Source, identity string) string {
	metadata, ok := a.sourceMetadata(ctx, source.Path)
	if !ok {
		return identity
	}
	parentID := metadata.forkParentID()
	if parentID == "" {
		return identity
	}
	parentPath := a.sessionFiles[parentID]
	if parentPath == "" || parentPath == source.Path {
		return adapters.HashIdentity(identity + "\x00fork\x00" + parentID + "\x00unresolved")
	}
	parentSignature, err := adapters.Signature(parentPath)
	if err != nil {
		return adapters.HashIdentity(identity + "\x00fork\x00" + parentID + "\x00" + parentPath + "\x00unavailable")
	}
	return adapters.HashIdentity(fmt.Sprintf(
		"%s\x00fork\x00%s\x00%s\x00%d\x00%d\x00%d\x00%d\x00%t",
		identity,
		parentID,
		parentPath,
		parentSignature.Size,
		parentSignature.ModTime,
		parentSignature.SidecarSize,
		parentSignature.SidecarTime,
		parentSignature.Sidecar,
	))
}

func (a *Adapter) inheritedCumulativeUsage(ctx context.Context, path, forkTimestamp string) (normalizedTokenUsage, bool, error) {
	forkAt, err := time.Parse(time.RFC3339Nano, forkTimestamp)
	if err != nil {
		return normalizedTokenUsage{}, false, nil
	}
	file, err := openLogReader(path)
	if err != nil {
		return normalizedTokenUsage{}, false, err
	}
	defer file.Close()

	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 64*1024), 64*1024*1024)
	var latest normalizedTokenUsage
	found := false
	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return normalizedTokenUsage{}, false, err
		}
		line := scanner.Bytes()
		if !bytes.Contains(line, []byte(`"token_count"`)) {
			continue
		}
		var record logRecord
		if err := json.Unmarshal(line, &record); err != nil || record.Type != "event_msg" {
			continue
		}
		var payload eventPayload
		if err := json.Unmarshal(record.Payload, &payload); err != nil || payload.Type != "token_count" || payload.Info == nil || payload.Info.TotalTokenUsage == nil {
			continue
		}
		timestamp, err := time.Parse(time.RFC3339Nano, record.Timestamp)
		if err != nil || timestamp.After(forkAt) {
			continue
		}
		latest = normalizeTokenUsage(payload.Info.TotalTokenUsage)
		found = true
	}
	if err := scanner.Err(); err != nil {
		return normalizedTokenUsage{}, false, err
	}
	return latest, found, nil
}

func (a *Adapter) resolveForkBaseline(ctx context.Context, sourcePath string, metadata sessionMetadata) (normalizedTokenUsage, bool) {
	parentID := metadata.forkParentID()
	forkTimestamp := metadata.forkTimestamp("")
	if parentID == "" || forkTimestamp == "" {
		return normalizedTokenUsage{}, false
	}
	parentPath := a.sessionFiles[parentID]
	if parentPath == "" && len(a.sessionFiles) == 0 {
		if sources, err := a.discoverLogs(ctx); err == nil {
			_ = a.refreshSessionIndex(ctx, sources)
			parentPath = a.sessionFiles[parentID]
		}
	}
	if parentPath == "" || parentPath == sourcePath {
		return normalizedTokenUsage{}, false
	}
	baseline, found, err := a.inheritedCumulativeUsage(ctx, parentPath, forkTimestamp)
	if err != nil || !found {
		return normalizedTokenUsage{}, false
	}
	return baseline, true
}

func (a *Adapter) parseLog(ctx context.Context, source adapters.Source, request adapters.ParseRequest) (adapters.ParseResult, error) {
	signature, err := adapters.Signature(source.Path)
	if err != nil {
		return adapters.ParseResult{}, err
	}
	identity := source.Identity
	if identity == "" {
		identity = adapters.HashIdentity(source.Path)
	}
	cacheIdentity := a.logCacheIdentity(ctx, source, identity)
	if cached, err, ok := a.cache.Lookup(source.Path, signature, cacheIdentity, request.Cursor); ok {
		return cached, err
	}
	result, err := a.parseLogUncached(ctx, source, request, cacheIdentity)
	a.cache.Store(source.Path, signature, cacheIdentity, request.Cursor, result, err)
	return result, err
}

// codexParseStateVersion guards the resume blob: a state written by a
// different version is discarded in favor of a full re-parse.
const codexParseStateVersion = 1

// codexParseState is the adapter-private state a resumed parse needs to
// produce events identical to a full re-parse: the session context gathered
// from earlier lines (session_meta / turn_context), the cumulative-delta
// baseline, and the fork-prefix suppression state.
type codexParseState struct {
	Version int `json:"version"`
	// CacheIdentity pins the fork-relevant environment (own identity, fork
	// parent, parent signature). A changed value means already-parsed lines
	// may now interpret differently, so the state must not be reused.
	CacheIdentity         string                `json:"cache_identity,omitempty"`
	SessionID             string                `json:"session_id,omitempty"`
	SourceSessionID       string                `json:"source_session_id,omitempty"`
	Provider              string                `json:"provider,omitempty"`
	Model                 string                `json:"model,omitempty"`
	Project               string                `json:"project,omitempty"`
	PreviousCumulative    *normalizedTokenUsage `json:"previous_cumulative,omitempty"`
	HasPreviousCumulative bool                  `json:"has_previous_cumulative,omitempty"`
	ForkBaseline          *normalizedTokenUsage `json:"fork_baseline,omitempty"`
	ForkResolved          bool                  `json:"fork_resolved,omitempty"`
	ForkPrefixPending     bool                  `json:"fork_prefix_pending,omitempty"`
	RemainingForkPrefix   *normalizedTokenUsage `json:"remaining_fork_prefix,omitempty"`
	PendingUserTurns      int                   `json:"pending_user_turns,omitempty"`
	PendingToolCalls      int                   `json:"pending_tool_calls,omitempty"`
	SawTaskStarted        bool                  `json:"saw_task_started,omitempty"`
	CompressedSize        int64                 `json:"compressed_size,omitempty"`
	CompressedModTime     int64                 `json:"compressed_mod_time,omitempty"`
}

func encodeCodexParseState(state codexParseState) string {
	state.Version = codexParseStateVersion
	encoded, err := json.Marshal(state)
	if err != nil {
		// A state that cannot be encoded simply forces a full parse next time.
		return ""
	}
	return string(encoded)
}

func decodeCodexParseState(raw string) (codexParseState, bool) {
	if strings.TrimSpace(raw) == "" {
		return codexParseState{}, false
	}
	var state codexParseState
	if err := json.Unmarshal([]byte(raw), &state); err != nil || state.Version != codexParseStateVersion {
		return codexParseState{}, false
	}
	return state, true
}

func derefTokenUsage(value *normalizedTokenUsage) normalizedTokenUsage {
	if value == nil {
		return normalizedTokenUsage{}
	}
	return *value
}

func (a *Adapter) parseLogUncached(ctx context.Context, source adapters.Source, request adapters.ParseRequest, cacheIdentity string) (adapters.ParseResult, error) {
	info, err := os.Stat(source.Path)
	if err != nil {
		return adapters.ParseResult{}, err
	}
	compressed := isZstdLog(source.Path)
	expectedIdentity := adapters.HashIdentity(source.Path)
	// Resume from the parse state stored in the cursor so an append-only
	// session log is read incrementally. The full parse stays the correctness
	// baseline: missing or undecodable state, truncation, or an identity
	// change all reset to it.
	state, resume := decodeCodexParseState(request.Cursor.State)
	if compressed {
		// Zstd streams do not support arbitrary uncompressed byte-offset
		// seeking. Skip unchanged archived files using compressed size + mtime
		// (even across cold-cache restarts); re-parse from byte 0 if changed.
		if resume &&
			request.Cursor.Identity == expectedIdentity &&
			state.CacheIdentity == cacheIdentity &&
			state.CompressedSize == info.Size() &&
			state.CompressedModTime == info.ModTime().UnixNano() {
			return adapters.ParseResult{Cursor: request.Cursor}, nil
		}
		resume = false
		state = codexParseState{}
	} else {
		if resume && (request.Cursor.Offset <= 0 || request.Cursor.Line <= 0 || request.Cursor.Offset > info.Size()) {
			resume = false
		}
		if resume && state.CacheIdentity != cacheIdentity {
			// The fork-relevant environment changed since the state was written
			// (for example a fork parent appearing late); already-parsed lines may
			// now interpret differently, so re-parse from the beginning.
			resume = false
		}
		if resume && request.Cursor.Identity != "" && request.Cursor.Identity != expectedIdentity {
			resume = false
		}
		if !resume {
			state = codexParseState{}
		}
	}

	logReader, err := openLogReader(source.Path)
	if err != nil {
		return adapters.ParseResult{}, err
	}
	defer logReader.Close()

	offset, lineNumber := request.Cursor.Offset, request.Cursor.Line
	if !resume {
		offset, lineNumber = 0, 0
	}
	if !compressed && offset > 0 {
		seeker, ok := logReader.(io.Seeker)
		if !ok {
			return adapters.ParseResult{}, fmt.Errorf("log reader for %q is not seekable", source.Path)
		}
		if _, err := seeker.Seek(offset, io.SeekStart); err != nil {
			return adapters.ParseResult{}, err
		}
	}
	reader := bufio.NewReaderSize(logReader, 64*1024)
	position := offset

	provider, model, project := "openai", "unknown", ""
	var sessionID, sourceSessionID string
	var events []usage.Event
	// seenUsage deduplicates repeated non-cumulative snapshots within a single
	// parse pass. Duplicates that straddle an incremental boundary keep their
	// deterministic per-line event ID and are absorbed by the server's Codex
	// deduplication index, so account totals are unaffected.
	seenUsage := make(map[string]struct{})
	metadata, _ := a.sourceMetadata(ctx, source.Path)
	var forkBaseline, remainingForkPrefix, previousCumulative normalizedTokenUsage
	var hasPreviousCumulative, forkResolved, forkPrefixPending bool
	var pendingUserTurns, pendingToolCalls int
	var sawTaskStarted bool
	if resume {
		sessionID, sourceSessionID = state.SessionID, state.SourceSessionID
		provider, model, project = state.Provider, state.Model, state.Project
		previousCumulative = derefTokenUsage(state.PreviousCumulative)
		hasPreviousCumulative = state.HasPreviousCumulative
		forkBaseline = derefTokenUsage(state.ForkBaseline)
		forkResolved = state.ForkResolved
		forkPrefixPending = state.ForkPrefixPending
		remainingForkPrefix = derefTokenUsage(state.RemainingForkPrefix)
		pendingUserTurns = state.PendingUserTurns
		pendingToolCalls = state.PendingToolCalls
		sawTaskStarted = state.SawTaskStarted
	} else {
		forkBaseline, forkResolved = a.resolveForkBaseline(ctx, source.Path, metadata)
		remainingForkPrefix = forkBaseline
		forkPrefixPending = forkResolved
	}
	for {
		if err := ctx.Err(); err != nil {
			return adapters.ParseResult{}, err
		}
		line, readErr := adapters.ReadRecordLimit(reader, maxCodexRecordBytes)
		if len(line) == 0 && errors.Is(readErr, io.EOF) {
			break
		}
		lineStart := position
		position += int64(len(line))
		lineNumber++
		if !compressed && errors.Is(readErr, io.EOF) && !bytes.HasSuffix(line, []byte{'\n'}) {
			// The file ends mid-record. Rewind in both full and resume modes so
			// the cursor never advances past a partially written record: once
			// the record is complete, the next poll re-reads it whole with its
			// stable line number. Advancing here would strand the first bytes
			// of the record behind the cursor and lose the event forever.
			position = lineStart
			lineNumber--
			break
		}
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return adapters.ParseResult{}, readErr
		}
		if !bytes.Contains(line, []byte(`"session_meta"`)) &&
			!bytes.Contains(line, []byte(`"turn_context"`)) &&
			!bytes.Contains(line, []byte(`"token_count"`)) &&
			!bytes.Contains(line, []byte(`"task_started"`)) &&
			!bytes.Contains(line, []byte(`"user_message"`)) &&
			!bytes.Contains(line, []byte(`"function_call"`)) &&
			!bytes.Contains(line, []byte(`"custom_tool_call"`)) {
			continue
		}
		var record logRecord
		if err := json.Unmarshal(line, &record); err != nil {
			continue
		}
		switch record.Type {
		case "session_meta":
			var metadata sessionMetadata
			if json.Unmarshal(record.Payload, &metadata) != nil {
				continue
			}
			metadata.Timestamp = metadata.forkTimestamp(record.Timestamp)
			if !forkResolved {
				if baseline, resolved := a.resolveForkBaseline(ctx, source.Path, metadata); resolved {
					forkBaseline = baseline
					remainingForkPrefix = baseline
					previousCumulative = normalizedTokenUsage{}
					hasPreviousCumulative = false
					forkPrefixPending = true
					forkResolved = true
				}
			}
			// Forked logs expose the child thread in id and the original thread
			// in session_id. Count the child as its own chat, while retaining the
			// old parent-based identity for event IDs during the migration.
			sessionID = firstNonEmpty(sessionID, usage.NormalizeSessionID(metadata.ID), usage.NormalizeSessionID(metadata.SessionID))
			sourceSessionID = firstNonEmpty(sourceSessionID, usage.NormalizeSessionID(metadata.SessionID), usage.NormalizeSessionID(metadata.ID))
			provider = firstNonEmpty(metadata.ModelProvider, provider)
			project = firstNonEmpty(usage.ResolveProject(metadata.CWD), project)
		case "turn_context":
			var turn turnContext
			if json.Unmarshal(record.Payload, &turn) != nil {
				continue
			}
			model = firstNonEmpty(a.NormalizeModel(turn.Model), model)
			project = firstNonEmpty(usage.ResolveProject(turn.CWD), project)
		case "response_item":
			var item struct {
				Type string `json:"type"`
			}
			if json.Unmarshal(record.Payload, &item) != nil {
				continue
			}
			if item.Type == "function_call" || item.Type == "custom_tool_call" {
				pendingToolCalls++
			}
		case "event_msg":
			var header struct {
				Type string `json:"type"`
			}
			if json.Unmarshal(record.Payload, &header) != nil {
				continue
			}
			switch header.Type {
			case "task_started":
				pendingUserTurns++
				sawTaskStarted = true
				continue
			case "user_message":
				if !sawTaskStarted {
					pendingUserTurns++
				}
				continue
			case "token_count":
			default:
				continue
			}
			var payload eventPayload
			if json.Unmarshal(record.Payload, &payload) != nil || payload.Info == nil || (payload.Info.LastTokenUsage == nil && payload.Info.TotalTokenUsage == nil) {
				continue
			}
			var tokenValues normalizedTokenUsage
			usingCumulative := payload.Info.TotalTokenUsage != nil
			if usingCumulative {
				current := normalizeTokenUsage(payload.Info.TotalTokenUsage)
				copiedCumulativePrefix := false
				if forkPrefixPending {
					// Codex fork logs can replay the parent from its beginning. Keep
					// suppressing copied cumulative snapshots until the child passes
					// the parent's fork-time baseline.
					if current.TotalTokens <= forkBaseline.TotalTokens {
						tokenValues = normalizedTokenUsage{}
						copiedCumulativePrefix = true
					} else {
						previousCumulative = forkBaseline
						hasPreviousCumulative = true
						forkPrefixPending = false
					}
				}
				if !copiedCumulativePrefix {
					if hasPreviousCumulative && current.TotalTokens < previousCumulative.TotalTokens {
						// A reset starts a new cumulative sequence. Count the first
						// snapshot in the new sequence instead of producing a negative
						// delta or silently losing the reset segment.
						previousCumulative = normalizedTokenUsage{}
					}
					hadPreviousCumulative := hasPreviousCumulative
					tokenValues = current.delta(previousCumulative)
					previousCumulative = current
					hasPreviousCumulative = true
					if tokenValues.isZero() && !hadPreviousCumulative {
						continue
					}
				}
			} else {
				raw := normalizeTokenUsage(payload.Info.LastTokenUsage)
				if raw.isZero() {
					continue
				}
				if forkResolved {
					raw = subtractInheritedPrefix(raw, &remainingForkPrefix)
				}
				tokenValues = eventTokenUsage(raw)
				if tokenValues.isZero() && !forkResolved {
					continue
				}
			}
			timestamp, err := time.Parse(time.RFC3339Nano, record.Timestamp)
			if err != nil {
				continue
			}
			currentModel := firstNonEmpty(a.NormalizeModel(payload.Info.Model), a.NormalizeModel(payload.Info.ModelName), model, "unknown")
			stableSessionID := firstNonEmpty(sessionID, usage.HashSessionID(source.Path))
			eventSessionID := firstNonEmpty(sourceSessionID, stableSessionID)
			identity := adapters.HashIdentity(adapterID + ":session:" + eventSessionID)
			if !usingCumulative {
				raw := normalizeTokenUsage(payload.Info.LastTokenUsage)
				usageKey := codexUsageKey(stableSessionID, timestamp.UTC().Format(time.RFC3339Nano), provider, currentModel, raw.InputTokens, raw.CachedInputTokens, raw.OutputTokens, raw.ReasoningTokens, raw.TotalTokens)
				if _, exists := seenUsage[usageKey]; exists {
					continue
				}
				seenUsage[usageKey] = struct{}{}
			}
			var accountKey string
			if a.home != "" {
				accountKey = a.accountKeys.ResolveProviderKeyAt(a.home, provider, timestamp, a.codexTimeline)
			}
			event := usage.Event{
				SchemaVersion:    usage.SchemaVersion,
				EventID:          usage.DeterministicID(request.MachineID, adapterID, identity, lineNumber, record.Timestamp, eventSessionID),
				Timestamp:        timestamp,
				MachineID:        request.MachineID,
				SessionID:        stableSessionID,
				Project:          project,
				AccountKey:       accountKey,
				Provider:         provider,
				Model:            currentModel,
				Tool:             "codex",
				InputTokens:      usage.Int64(tokenValues.InputTokens),
				OutputTokens:     usage.Int64(tokenValues.OutputTokens),
				CacheReadTokens:  usage.Int64(tokenValues.CachedInputTokens),
				CacheWriteTokens: usage.Int64(tokenValues.CacheWriteTokens),
				ReasoningTokens:  usage.Int64(tokenValues.ReasoningTokens),
				TotalTokens:      usage.Int64(tokenValues.TotalTokens),
				Currency:         "USD",
				TokenAccuracy:    usage.AccuracyReported,
				Source:           usage.Source{Adapter: adapterID, AdapterVersion: Version, Identity: identity, Offset: lineNumber},
			}
			if metadata := structuralMetadata(pendingUserTurns, pendingToolCalls); metadata != nil {
				event.Metadata = metadata
				pendingUserTurns = 0
				pendingToolCalls = 0
			}
			events = append(events, event)
		}
	}
	cursorOffset := position
	var compressedSize, compressedModTime int64
	if compressed {
		cursorOffset = info.Size()
		compressedSize = info.Size()
		compressedModTime = info.ModTime().UnixNano()
	}
	return adapters.ParseResult{Events: events, Cursor: adapters.Cursor{
		Identity: expectedIdentity,
		Offset:   cursorOffset,
		Line:     lineNumber,
		State: encodeCodexParseState(codexParseState{
			CacheIdentity:         cacheIdentity,
			SessionID:             sessionID,
			SourceSessionID:       sourceSessionID,
			Provider:              provider,
			Model:                 model,
			Project:               project,
			PreviousCumulative:    &previousCumulative,
			HasPreviousCumulative: hasPreviousCumulative,
			ForkBaseline:          &forkBaseline,
			ForkResolved:          forkResolved,
			ForkPrefixPending:     forkPrefixPending,
			RemainingForkPrefix:   &remainingForkPrefix,
			PendingUserTurns:      pendingUserTurns,
			PendingToolCalls:      pendingToolCalls,
			SawTaskStarted:        sawTaskStarted,
			CompressedSize:        compressedSize,
			CompressedModTime:     compressedModTime,
		}),
	}}, nil
}

func structuralMetadata(userTurns, toolCalls int) map[string]any {
	if userTurns <= 0 && toolCalls <= 0 {
		return nil
	}
	metadata := make(map[string]any, 2)
	if userTurns > 0 {
		metadata["tokemon_user_turns"] = userTurns
	}
	if toolCalls > 0 {
		metadata["tokemon_tool_calls"] = toolCalls
	}
	return metadata
}

func codexUsageKey(sessionID, timestamp, provider, model string, input, cached, output, reasoning, total int64) string {
	return fmt.Sprintf("%s\x00%s\x00%s\x00%s\x00%d\x00%d\x00%d\x00%d\x00%d\x00%d", sessionID, timestamp, provider, model, input, cached, 0, output, reasoning, total)
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			return value
		}
	}
	return ""
}

func (a *Adapter) parseThreadSnapshots(ctx context.Context, source adapters.Source, request adapters.ParseRequest) (adapters.ParseResult, error) {
	signature, err := adapters.Signature(source.Path)
	if err != nil {
		return adapters.ParseResult{}, err
	}
	sourceIdentity := adapterID + ":" + filepath.Base(source.Path) + ":threads"
	if cached, err, ok := a.cache.Lookup(source.Path, signature, sourceIdentity, request.Cursor); ok {
		return cached, err
	}
	result, err := a.parseThreadSnapshotsUncached(ctx, source, request, sourceIdentity)
	a.cache.Store(source.Path, signature, sourceIdentity, request.Cursor, result, err)
	return result, err
}

func (a *Adapter) parseThreadSnapshotsUncached(ctx context.Context, source adapters.Source, request adapters.ParseRequest, sourceIdentity string) (adapters.ParseResult, error) {
	db, err := a.handles.Get(ctx, source.Path)
	if err != nil {
		return adapters.ParseResult{}, err
	}
	// The handle is owned by the adapter's SQLiteHandles cache and stays open
	// across polls; do not close it here.
	hasThreads, err := adapters.HasTable(ctx, db, "threads")
	if err != nil {
		return adapters.ParseResult{}, err
	}
	if !hasThreads {
		return adapters.ParseResult{Cursor: adapters.Cursor{Identity: sourceIdentity}}, nil
	}
	rows, err := db.QueryContext(ctx, `
SELECT id, created_at_ms, updated_at_ms, COALESCE(model_provider, ''), COALESCE(model, ''), COALESCE(cwd, ''), tokens_used
FROM threads
WHERE tokens_used > 0
ORDER BY created_at_ms, id`)
	if err != nil {
		return adapters.ParseResult{}, fmt.Errorf("read Codex threads: %w", err)
	}
	defer rows.Close()

	var events []usage.Event
	for rows.Next() {
		var sessionID, provider, model, cwd string
		var createdAt, updatedAt, tokens int64
		if err := rows.Scan(&sessionID, &createdAt, &updatedAt, &provider, &model, &cwd, &tokens); err != nil {
			return adapters.ParseResult{}, err
		}
		provider = firstNonEmpty(provider, "unknown")
		model = firstNonEmpty(a.NormalizeModel(model), "unknown")
		timestamp := adapters.UnixTime(updatedAt)
		if updatedAt <= 0 {
			timestamp = adapters.UnixTime(createdAt)
		}
		var accountKey string
		if a.home != "" {
			accountKey = a.accountKeys.ResolveProviderKeyAt(a.home, provider, timestamp, a.codexTimeline)
		}
		events = append(events, usage.Event{
			SchemaVersion: usage.SchemaVersion, EventID: usage.DeterministicID(request.MachineID, adapterID, sourceIdentity, 0, "snapshot", sessionID),
			Timestamp: timestamp, MachineID: request.MachineID, SessionID: sessionID, Project: usage.ResolveProject(cwd), AccountKey: accountKey, Provider: provider, Model: model,
			Tool: "codex", TotalTokens: usage.Int64(tokens), DurationMS: adapters.DurationMS(createdAt, updatedAt), Currency: "USD",
			TokenAccuracy: usage.AccuracyReported, Source: usage.Source{Adapter: adapterID, AdapterVersion: "0.2.0", Identity: sourceIdentity},
		})
	}
	return adapters.ParseResult{Events: events, Cursor: adapters.Cursor{Identity: sourceIdentity}}, rows.Err()
}

var _ adapters.Adapter = (*Adapter)(nil)
