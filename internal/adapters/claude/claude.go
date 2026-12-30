// Package claude reads Claude Code session transcript usage metadata.
package claude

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
	"strings"
	"time"

	"github.com/tokemon/tokemon/internal/adapters"
	"github.com/tokemon/tokemon/internal/adapters/accounts"
	"github.com/tokemon/tokemon/internal/usage"
)

const (
	adapterID      = "claude-code"
	Version        = "0.4.0"
	maxRecordBytes = 4 << 20
)

type Adapter struct {
	home        string
	root        string
	directories *adapters.DirectoryCache
	accountKeys *accounts.KeyCache
}

func New(home string) *Adapter {
	return &Adapter{
		home:        home,
		root:        filepath.Join(home, ".claude", "projects"),
		directories: adapters.NewDirectoryCache(),
		accountKeys: accounts.NewKeyCache(),
	}
}

func (a *Adapter) ID() string { return adapterID }

func (a *Adapter) NormalizeModel(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "unknown"
	}
	return raw
}

func (a *Adapter) Capabilities() adapters.Capabilities {
	return adapters.Capabilities{
		InputTokens: true, OutputTokens: true, CacheTokens: true,
		SessionID: true,
	}
}

// claudeProjectLabel returns the project label for one event: the transcript
// record's cwd resolved like every other adapter. Transcripts that never carry
// a cwd fall back to extracting the project from the encoded ~/.claude/projects
// folder — recognizing encoded worktree container patterns and ephemeral labels
// before falling back to the last dash-segment, a privacy-safe hint that never
// exposes the full encoded path — or to empty, which the dashboard buckets as
// Unknown project.
func claudeProjectLabel(cwd, sourcePath string) string {
	if strings.TrimSpace(cwd) != "" {
		return usage.ResolveProject(cwd)
	}
	return claudeEncodedFolderProject(filepath.Base(filepath.Dir(sourcePath)))
}

func claudeEncodedFolderProject(rawFolder string) string {
	folder := strings.TrimLeft(strings.TrimSpace(rawFolder), "-")
	if folder == "" {
		return ""
	}
	lower := strings.ToLower(folder)

	for _, marker := range []string{"--codex-worktrees-", "-codex-worktrees-"} {
		if idx := strings.Index(lower, marker); idx >= 0 {
			rest := strings.TrimLeft(folder[idx+len(marker):], "-")
			if dash := strings.Index(rest, "-"); dash >= 0 {
				return usage.NormalizeProject(rest[dash+1:])
			}
			return ""
		}
	}

	for _, marker := range []string{"--orcherd-worktrees-", "-orcherd-worktrees-"} {
		if idx := strings.Index(lower, marker); idx >= 0 {
			rest := strings.TrimLeft(folder[idx+len(marker):], "-")
			if dash := strings.Index(rest, "-"); dash >= 0 {
				rest = rest[:dash]
			}
			return usage.NormalizeProject(rest)
		}
	}

	for _, marker := range []string{"--git-worktrees-", "--worktrees-", "-worktrees-", "-worktree-", "-wt-", "_worktrees-", "_worktree-", "_wt-"} {
		if idx := strings.Index(lower, marker); idx > 0 {
			before := strings.TrimRight(folder[:idx], "-")
			if dash := strings.LastIndex(before, "-"); dash >= 0 {
				before = before[dash+1:]
			}
			if label := usage.NormalizeProject(before); label != "" {
				return label
			}
		}
	}

	for _, prefix := range []string{"draft-", "scratch-", "https-", "http-"} {
		if strings.HasPrefix(lower, prefix) && usage.NormalizeProject(folder) == "" {
			return ""
		}
		if idx := strings.LastIndex(lower, "-"+prefix); idx >= 0 {
			if usage.NormalizeProject(folder[idx+1:]) == "" {
				return ""
			}
		}
	}

	if dash := strings.LastIndex(folder, "-"); dash >= 0 {
		folder = folder[dash+1:]
	}
	return usage.NormalizeProject(folder)
}

func (a *Adapter) Discover(ctx context.Context) ([]adapters.Source, error) {
	paths, err := a.directories.Paths(ctx, a.root, ".jsonl")
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	if len(paths) == 0 {
		return nil, nil
	}
	sources := make([]adapters.Source, 0, len(paths))
	for _, path := range paths {
		sources = append(sources, adapters.Source{Path: path})
	}
	return sources, nil
}

func (a *Adapter) Parse(ctx context.Context, source adapters.Source, request adapters.ParseRequest) (adapters.ParseResult, error) {
	machineID := request.MachineID
	if strings.TrimSpace(machineID) == "" {
		return adapters.ParseResult{}, fmt.Errorf("machine ID is required")
	}
	file, err := os.Open(source.Path)
	if err != nil {
		return adapters.ParseResult{}, err
	}
	defer file.Close()

	identity := a.sourceIdentity(source.Path)
	var accountKey string
	if a.home != "" {
		accountKey = a.accountKeys.ResolveClaudeKey(a.home)
	}
	var lastCWD string
	info, err := file.Stat()
	if err != nil {
		return adapters.ParseResult{}, err
	}
	cursorID := cursorIdentity(source.Path, info)
	offset := request.Cursor.Offset
	lineNumber := request.Cursor.Line
	var state claudeParseState
	if (request.Cursor.Identity != "" && request.Cursor.Identity != cursorID) || offset < 0 || offset > info.Size() {
		offset = 0
		lineNumber = 0
	} else if offset > 0 {
		var ok bool
		if state, ok = decodeClaudeParseState(request.Cursor.State); !ok {
			offset = 0
			lineNumber = 0
		}
	}
	pendingUserTurns := state.PendingUserTurns
	lastLine := state.LastLine
	lastUserTurns := state.LastUserTurns
	open := state.Open
	if _, err := file.Seek(offset, io.SeekStart); err != nil {
		return adapters.ParseResult{}, err
	}
	if offset > 0 && lineNumber > 0 {
		replay, err := nextLineIsDuration(file, offset)
		if err != nil {
			return adapters.ParseResult{}, err
		}
		if replay {
			if start, err := previousLineStart(file, offset); err != nil {
				return adapters.ParseResult{}, err
			} else if start < offset {
				offset = start
				lineNumber--
				if lastLine == lineNumber+1 {
					if open.ID != "" {
						open.ToolCalls -= open.LastToolCalls
					} else {
						pendingUserTurns = lastUserTurns
					}
				}
				if _, err := file.Seek(offset, io.SeekStart); err != nil {
					return adapters.ParseResult{}, err
				}
			}
		}
	}
	reader := bufio.NewReaderSize(file, 64*1024)
	position := offset
	var events []usage.Event
	for {
		if err := ctx.Err(); err != nil {
			return adapters.ParseResult{}, err
		}
		lineOffset := position
		line, readErr := adapters.ReadRecordLimit(reader, maxRecordBytes)
		if len(line) == 0 && errors.Is(readErr, io.EOF) {
			break
		}
		// Claude Code also logs request blobs far larger than any usage record.
		// Skip them rather than losing every other record in the transcript.
		var tooLarge *adapters.RecordTooLargeError
		if errors.As(readErr, &tooLarge) {
			size, err := tooLarge.Skip(reader)
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return adapters.ParseResult{}, err
			}
			position += size
			lineNumber++
			continue
		}
		position += int64(len(line))
		lineNumber++
		var record transcriptRecord
		if err := json.Unmarshal(line, &record); err != nil {
			// Claude transcripts can contain partially written final records while
			// a session is active. The next poll will see the complete record.
			if errors.Is(readErr, io.EOF) && !bytes.HasSuffix(line, []byte{'\n'}) {
				position = lineOffset
				lineNumber--
				break
			}
			if readErr != nil && !errors.Is(readErr, io.EOF) {
				return adapters.ParseResult{}, readErr
			}
			continue
		}
		if record.Type == "system" && record.Subtype == "turn_duration" && record.DurationMS != nil {
			// Claude Code writes turn duration as a metadata-only system record
			// immediately after the assistant response it describes. Keep it on
			// that usage event instead of emitting a second, tokenless event.
			if len(events) > 0 && (record.SessionID == "" || events[len(events)-1].SessionID == record.SessionID) {
				events[len(events)-1].DurationMS = record.DurationMS
			}
			continue
		}
		if record.Type == "user" && !record.IsSidechain && !record.IsMeta && record.Message != nil {
			if isHumanPromptContent(record.Message.Content) {
				pendingUserTurns++
			}
			continue
		}
		if record.Type != "assistant" || record.Message == nil {
			continue
		}
		rawUsage := record.Message.Usage
		if rawUsage == nil {
			rawUsage = record.Usage
		}
		if rawUsage == nil || !rawUsage.HasTokens() {
			continue
		}
		timestamp, err := parseTimestamp(record.Timestamp)
		if err != nil {
			continue
		}
		sessionID := record.SessionID
		if sessionID == "" {
			sessionID = record.SessionIDAlt
		}
		if sessionID == "" {
			sessionID = usage.HashSessionID(source.Path)
		} else {
			sessionID = usage.NormalizeSessionID(sessionID)
		}
		if record.CWD != "" {
			lastCWD = record.CWD
		}
		eventCWD := record.CWD
		if eventCWD == "" {
			eventCWD = lastCWD
		}
		// Claude Code writes one row per content block and repeats the message's
		// usage on each. Later rows update the first row's event, whose ID
		// therefore stays the same across polls and rescans.
		toolCalls := countAssistantToolCalls(record.Message.Content)
		continued := record.Message.ID != "" && record.Message.ID == open.ID
		if !continued {
			open = claudeOpenMessage{ID: record.Message.ID, Line: lineNumber, Timestamp: timestamp, UserTurns: pendingUserTurns}
			lastUserTurns = pendingUserTurns
			pendingUserTurns = 0
		}
		open.ToolCalls += toolCalls
		open.LastToolCalls = toolCalls
		event := normalize(record, rawUsage, machineID, identity, open.Line, sessionID, open.Timestamp)
		event.Project = claudeProjectLabel(eventCWD, source.Path)
		event.AccountKey = accountKey
		if metadata := structuralMetadata(open.UserTurns, open.ToolCalls); metadata != nil {
			event.Metadata = metadata
		}
		lastLine = lineNumber
		if continued && len(events) > 0 {
			events[len(events)-1] = event
		} else {
			events = append(events, event)
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return adapters.ParseResult{}, readErr
		}
	}
	return adapters.ParseResult{Events: events, Cursor: adapters.Cursor{
		Identity: cursorID,
		Offset:   position,
		Line:     lineNumber,
		State: encodeClaudeParseState(claudeParseState{
			PendingUserTurns: pendingUserTurns,
			LastLine:         lastLine,
			LastUserTurns:    lastUserTurns,
			Open:             open,
		}),
	}}, nil
}

func nextLineIsDuration(file *os.File, offset int64) (bool, error) {
	const chunkSize = 64 * 1024
	buffer := make([]byte, chunkSize)
	n, err := file.ReadAt(buffer, offset)
	if err != nil && !errors.Is(err, io.EOF) {
		return false, err
	}
	if n == 0 {
		return false, nil
	}
	line := buffer[:n]
	if end := bytes.IndexByte(line, '\n'); end >= 0 {
		line = line[:end]
	}
	var record transcriptRecord
	if err := json.Unmarshal(line, &record); err != nil {
		return false, nil
	}
	return record.Type == "system" && record.Subtype == "turn_duration" && record.DurationMS != nil, nil
}

func previousLineStart(file *os.File, offset int64) (int64, error) {
	if offset <= 0 {
		return 0, nil
	}
	lastByte := []byte{0}
	if _, err := file.ReadAt(lastByte, offset-1); err != nil {
		return 0, err
	}
	if lastByte[0] != '\n' {
		return offset, nil
	}

	const chunkSize = 64 * 1024
	buffer := make([]byte, chunkSize)
	position := offset
	newlines := 0
	for position > 0 {
		readSize := int64(len(buffer))
		if readSize > position {
			readSize = position
		}
		position -= readSize
		n, err := file.ReadAt(buffer[:readSize], position)
		if err != nil && !errors.Is(err, io.EOF) {
			return 0, err
		}
		for index := n - 1; index >= 0; index-- {
			if buffer[index] != '\n' {
				continue
			}
			newlines++
			if newlines == 2 {
				return position + int64(index) + 1, nil
			}
		}
		if n == 0 {
			break
		}
	}
	return 0, nil
}

func (a *Adapter) sourceIdentity(path string) string {
	relative, err := filepath.Rel(a.root, path)
	if err != nil {
		relative = filepath.Base(path)
	}
	return adapters.HashIdentity(adapterID + ":" + filepath.ToSlash(relative))
}

func cursorIdentity(path string, info os.FileInfo) string {
	return fileIdentity(adapterID, path, info)
}

type transcriptRecord struct {
	Type         string         `json:"type"`
	Subtype      string         `json:"subtype"`
	Timestamp    string         `json:"timestamp"`
	SessionID    string         `json:"sessionId"`
	SessionIDAlt string         `json:"session_id"`
	Entrypoint   string         `json:"entrypoint"`
	CWD          string         `json:"cwd"`
	IsSidechain  bool           `json:"isSidechain"`
	IsMeta       bool           `json:"isMeta"`
	DurationMS   *int64         `json:"durationMs"`
	Message      *messageRecord `json:"message"`
	Usage        *tokenUsage    `json:"usage"`
}

type messageRecord struct {
	ID      string          `json:"id"`
	Model   string          `json:"model"`
	Content json.RawMessage `json:"content"`
	Usage   *tokenUsage     `json:"usage"`
}

// claudeParseStateVersion is part of every saved cursor. Raising it makes agents
// re-read the transcripts they still have once; event IDs do not change, so the
// hub updates its rows. Version 2 added one-hour cache writes.
const claudeParseStateVersion = 2

type claudeParseState struct {
	Version          int   `json:"version"`
	PendingUserTurns int   `json:"pending_user_turns,omitempty"`
	LastLine         int64 `json:"last_line,omitempty"`
	LastUserTurns    int   `json:"last_user_turns,omitempty"`

	Open claudeOpenMessage `json:"open,omitzero"`
}

// claudeOpenMessage is the latest assistant message, which more rows may still
// continue. Line and Timestamp are its first row's.
type claudeOpenMessage struct {
	ID            string    `json:"id,omitempty"`
	Line          int64     `json:"line,omitempty"`
	Timestamp     time.Time `json:"timestamp,omitzero"`
	UserTurns     int       `json:"user_turns,omitempty"`
	ToolCalls     int       `json:"tool_calls,omitempty"`
	LastToolCalls int       `json:"last_tool_calls,omitempty"` // on LastLine, which a replay reads again
}

func encodeClaudeParseState(state claudeParseState) string {
	state.Version = claudeParseStateVersion
	encoded, err := json.Marshal(state)
	if err != nil {
		return ""
	}
	return string(encoded)
}

func decodeClaudeParseState(raw string) (claudeParseState, bool) {
	if strings.TrimSpace(raw) == "" {
		return claudeParseState{}, false
	}
	var state claudeParseState
	if err := json.Unmarshal([]byte(raw), &state); err != nil || state.Version != claudeParseStateVersion {
		return claudeParseState{}, false
	}
	return state, true
}

func isHumanPromptContent(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return false
	}
	if trimmed[0] == '"' {
		return true
	}
	if trimmed[0] == '[' {
		var blocks []struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(trimmed, &blocks); err != nil || len(blocks) == 0 {
			return false
		}
		for _, block := range blocks {
			if block.Type != "tool_result" {
				return true
			}
		}
		return false
	}
	return false
}

func countAssistantToolCalls(raw json.RawMessage) int {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return 0
	}
	var blocks []struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(trimmed, &blocks); err != nil {
		return 0
	}
	count := 0
	for _, block := range blocks {
		if block.Type == "tool_use" {
			count++
		}
	}
	return count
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

type tokenUsage struct {
	InputTokens      *int64         `json:"input_tokens"`
	OutputTokens     *int64         `json:"output_tokens"`
	CacheReadTokens  *int64         `json:"cache_read_input_tokens"`
	CacheWriteTokens *int64         `json:"cache_creation_input_tokens"`
	TotalTokens      *int64         `json:"total_tokens"`
	CacheCreation    *cacheCreation `json:"cache_creation"`
}

type cacheCreation struct {
	Ephemeral5mInputTokens *int64 `json:"ephemeral_5m_input_tokens"`
	Ephemeral1hInputTokens *int64 `json:"ephemeral_1h_input_tokens"`
}

func (u *tokenUsage) HasTokens() bool {
	return u.InputTokens != nil || u.OutputTokens != nil || u.CacheReadTokens != nil || u.CacheWriteTokens != nil || u.TotalTokens != nil || u.CacheCreation != nil
}

func normalize(record transcriptRecord, raw *tokenUsage, machineID, identity string, lineNumber int64, sessionID string, timestamp time.Time) usage.Event {
	cacheWrite := raw.CacheWriteTokens
	if cacheWrite == nil && raw.CacheCreation != nil {
		cacheWrite = sumPresentPointers(raw.CacheCreation.Ephemeral5mInputTokens, raw.CacheCreation.Ephemeral1hInputTokens)
	}

	// Claude Code logs which cache writes last an hour. They cost more than the
	// default five-minute ones.
	var cacheWrite1h *int64
	if raw.CacheCreation != nil && raw.CacheCreation.Ephemeral1hInputTokens != nil && cacheWrite != nil {
		cacheWrite1h = usage.Int64(min(*raw.CacheCreation.Ephemeral1hInputTokens, *cacheWrite))
	}

	total := raw.TotalTokens
	accuracy := usage.AccuracyReported
	if total == nil && raw.InputTokens != nil && raw.OutputTokens != nil && raw.CacheReadTokens != nil && cacheWrite != nil {
		total = sumPointers(raw.InputTokens, raw.OutputTokens, raw.CacheReadTokens, cacheWrite)
		accuracy = usage.AccuracyDerived
	}
	if total == nil {
		accuracy = usage.AccuracyUnknown
	}

	model := record.Message.Model
	if model == "" {
		model = "unknown"
	}
	tool := "claude-code"
	if strings.EqualFold(strings.TrimSpace(record.Entrypoint), "claude-desktop") {
		tool = "claude-desktop"
	}
	return usage.Event{
		SchemaVersion:      usage.SchemaVersion,
		EventID:            usage.DeterministicID(machineID, adapterID, identity, lineNumber, timestamp.UTC().Format(time.RFC3339Nano), sessionID),
		Timestamp:          timestamp,
		MachineID:          machineID,
		SessionID:          sessionID,
		Provider:           "anthropic",
		Model:              model,
		Tool:               tool,
		InputTokens:        raw.InputTokens,
		OutputTokens:       raw.OutputTokens,
		CacheReadTokens:    raw.CacheReadTokens,
		CacheWriteTokens:   cacheWrite,
		CacheWrite1hTokens: cacheWrite1h,
		TotalTokens:        total,
		Currency:           "USD",
		TokenAccuracy:      accuracy,
		Source:             usage.Source{Adapter: adapterID, AdapterVersion: Version, Identity: identity, Offset: lineNumber},
	}
}

func sumPointers(values ...*int64) *int64 {
	var total int64
	for _, value := range values {
		if value == nil {
			return nil
		}
		total += *value
	}
	return usage.Int64(total)
}

func sumPresentPointers(values ...*int64) *int64 {
	var total int64
	var anyPresent bool
	for _, value := range values {
		if value == nil {
			continue
		}
		total += *value
		anyPresent = true
	}
	if !anyPresent {
		return nil
	}
	return usage.Int64(total)
}

func parseTimestamp(value string) (time.Time, error) {
	if strings.TrimSpace(value) == "" {
		return time.Time{}, fmt.Errorf("timestamp is required")
	}
	return time.Parse(time.RFC3339Nano, value)
}

var _ adapters.Adapter = (*Adapter)(nil)
