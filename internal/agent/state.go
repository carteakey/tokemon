package agent

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tokemon/tokemon/internal/adapters"
	"github.com/tokemon/tokemon/internal/usage"
	_ "modernc.org/sqlite"
)

const stateSchema = `
CREATE TABLE IF NOT EXISTS source_state (
    machine_id TEXT NOT NULL,
    adapter TEXT NOT NULL,
    source_path TEXT NOT NULL,
    source_identity TEXT NOT NULL,
    cursor_identity TEXT NOT NULL,
    cursor_offset INTEGER NOT NULL,
    cursor_line INTEGER NOT NULL DEFAULT 0,
    cursor_state TEXT NOT NULL DEFAULT '',
    last_successful_sync TEXT NOT NULL,
    PRIMARY KEY (machine_id, adapter, source_path)
);

CREATE TABLE IF NOT EXISTS event_state (
    machine_id TEXT NOT NULL,
    event_id TEXT NOT NULL,
    fingerprint BLOB NOT NULL,
    last_successful_sync TEXT NOT NULL,
    PRIMARY KEY (machine_id, event_id)
);
`

// StateStore persists source cursors and event fingerprints for one agent.
// The server database remains a separate store of normalized usage events.
type StateStore struct {
	db *sql.DB
}

// StateSnapshot is the committed view used for one polling pass.
type StateSnapshot struct {
	Cursors map[string]adapters.Cursor
}

// OpenState opens or creates a local agent state database.
func OpenState(path string) (*StateStore, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("agent state path is required")
	}
	if directory := filepath.Dir(path); directory != "." {
		if err := os.MkdirAll(directory, 0o700); err != nil {
			return nil, fmt.Errorf("create agent state directory: %w", err)
		}
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("open agent state: %w", err)
	}
	db.SetMaxOpenConns(1)
	for _, pragma := range []string{
		"PRAGMA busy_timeout = 5000",
		"PRAGMA journal_mode = WAL",
		"PRAGMA synchronous = NORMAL",
		"PRAGMA temp_store = MEMORY",
		"PRAGMA cache_size = -16000",
	} {
		if _, err := db.Exec(pragma); err != nil {
			db.Close()
			return nil, fmt.Errorf("configure agent state (%s): %w", pragma, err)
		}
	}
	if _, err := db.Exec(stateSchema); err != nil {
		db.Close()
		return nil, fmt.Errorf("initialize agent state: %w", err)
	}
	if err := migrateStateSchema(context.Background(), db); err != nil {
		db.Close()
		return nil, err
	}
	if !strings.HasPrefix(path, ":") && !strings.HasPrefix(path, "file:") {
		if err := os.Chmod(path, 0o600); err != nil {
			db.Close()
			return nil, fmt.Errorf("protect agent state: %w", err)
		}
	}
	return &StateStore{db: db}, nil
}

// migrateStateSchema adds columns that post-date the initial release. The
// cursor_state column carries the adapter-private resume blob; older state
// databases simply start with an empty value, which makes the next parse a
// full re-parse before incremental tail-parsing resumes.
func migrateStateSchema(ctx context.Context, db *sql.DB) error {
	rows, err := db.QueryContext(ctx, `PRAGMA table_info(source_state)`)
	if err != nil {
		return fmt.Errorf("inspect agent state schema: %w", err)
	}
	hasCursorState := false
	for rows.Next() {
		var cid int
		var name, kind string
		var notNull, primaryKey int
		var defaultValue any
		if err := rows.Scan(&cid, &name, &kind, &notNull, &defaultValue, &primaryKey); err != nil {
			rows.Close()
			return fmt.Errorf("scan agent state schema: %w", err)
		}
		if name == "cursor_state" {
			hasCursorState = true
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("scan agent state schema: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close agent state schema scan: %w", err)
	}
	if !hasCursorState {
		if _, err := db.ExecContext(ctx, `ALTER TABLE source_state ADD COLUMN cursor_state TEXT NOT NULL DEFAULT ''`); err != nil {
			return fmt.Errorf("add source_state.cursor_state: %w", err)
		}
	}
	return nil
}

func (s *StateStore) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

// Snapshot loads only committed state for the configured machine. A changed
// machine ID intentionally starts with an empty view.
func (s *StateStore) Snapshot(ctx context.Context, machineID string) (StateSnapshot, error) {
	snapshot := StateSnapshot{
		Cursors: make(map[string]adapters.Cursor),
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT adapter, source_path, cursor_identity, cursor_offset, cursor_line, cursor_state
FROM source_state
WHERE machine_id = ?`, machineID)
	if err != nil {
		return StateSnapshot{}, fmt.Errorf("read agent cursors: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var adapter, sourcePath, identity, cursorState string
		var offset, line int64
		if err := rows.Scan(&adapter, &sourcePath, &identity, &offset, &line, &cursorState); err != nil {
			return StateSnapshot{}, fmt.Errorf("scan agent cursor: %w", err)
		}
		snapshot.Cursors[SourceKey(adapter, sourcePath)] = adapters.Cursor{Identity: identity, Offset: offset, Line: line, State: cursorState}
	}
	if err := rows.Err(); err != nil {
		return StateSnapshot{}, fmt.Errorf("read agent cursors: %w", err)
	}

	return snapshot, nil
}

// LastSuccessfulSyncs returns the committed last_successful_sync time for
// every known source of the machine, keyed like cursors (adapter, path). The
// heartbeat uses it to keep reporting a source's previous successful sync
// while the source is currently failing. Sources that never committed are
// simply absent.
func (s *StateStore) LastSuccessfulSyncs(ctx context.Context, machineID string) (map[string]time.Time, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT adapter, source_path, last_successful_sync
FROM source_state
WHERE machine_id = ?`, machineID)
	if err != nil {
		return nil, fmt.Errorf("read agent source syncs: %w", err)
	}
	defer rows.Close()
	syncs := make(map[string]time.Time)
	for rows.Next() {
		var adapter, sourcePath, syncedAt string
		if err := rows.Scan(&adapter, &sourcePath, &syncedAt); err != nil {
			return nil, fmt.Errorf("scan agent source sync: %w", err)
		}
		parsed, err := time.Parse(time.RFC3339Nano, syncedAt)
		if err != nil {
			continue
		}
		syncs[SourceKey(adapter, sourcePath)] = parsed
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read agent source syncs: %w", err)
	}
	return syncs, nil
}

// Pending returns only new or changed events since the last successful sync.
// It loads fingerprints for the current event batch only; historical event
// state stays in SQLite instead of growing an in-memory map each poll.
func (s *StateStore) Pending(ctx context.Context, machineID string, events []usage.Event) ([]usage.Event, error) {
	if len(events) == 0 {
		return nil, nil
	}
	known := make(map[string][sha256.Size]byte, len(events))
	const lookupChunkSize = 500
	for start := 0; start < len(events); start += lookupChunkSize {
		end := min(start+lookupChunkSize, len(events))
		ids := make([]string, 0, end-start)
		seen := make(map[string]struct{}, end-start)
		for _, event := range events[start:end] {
			if _, ok := seen[event.EventID]; ok {
				continue
			}
			seen[event.EventID] = struct{}{}
			ids = append(ids, event.EventID)
		}
		if len(ids) == 0 {
			continue
		}
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
		args := make([]any, 0, len(ids)+1)
		args = append(args, machineID)
		for _, id := range ids {
			args = append(args, id)
		}
		rows, err := s.db.QueryContext(ctx, `SELECT event_id, fingerprint FROM event_state WHERE machine_id = ? AND event_id IN (`+placeholders+`)`, args...)
		if err != nil {
			return nil, fmt.Errorf("read agent event state: %w", err)
		}
		for rows.Next() {
			var eventID string
			var fingerprint []byte
			if err := rows.Scan(&eventID, &fingerprint); err != nil {
				rows.Close()
				return nil, fmt.Errorf("scan agent event state: %w", err)
			}
			if len(fingerprint) != sha256.Size {
				rows.Close()
				return nil, fmt.Errorf("event %q has invalid fingerprint length %d", eventID, len(fingerprint))
			}
			var digest [sha256.Size]byte
			copy(digest[:], fingerprint)
			known[eventID] = digest
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, fmt.Errorf("read agent event state: %w", err)
		}
		if err := rows.Close(); err != nil {
			return nil, fmt.Errorf("close agent event state: %w", err)
		}
	}

	pending := make([]usage.Event, 0, len(events))
	for _, event := range events {
		// Codex thread snapshots carry the source-of-truth total for a thread
		// whose rollout may be partially archived. Send them every pass so the
		// hub can keep the residual (thread total minus detailed events) in
		// step as detailed events stream in.
		if isCodexThreadSnapshot(event) {
			pending = append(pending, event)
			continue
		}
		fingerprint := eventFingerprint(event)
		if previous, ok := known[event.EventID]; ok && previous == fingerprint {
			continue
		}
		pending = append(pending, event)
	}
	return pending, nil
}

// Commit advances successful source cursors and records uploaded event
// fingerprints atomically. Call it only after the server accepts the batch,
// or when a poll produced no pending events. Cursors that already match the
// committed snapshot are skipped: re-writing an unchanged cursor row would
// otherwise churn the state database once per poll cycle for every healthy
// source.
func (s *StateStore) Commit(ctx context.Context, machineID string, committed StateSnapshot, reports []adapters.SourceReport, events []usage.Event, syncedAt time.Time) error {
	if strings.TrimSpace(machineID) == "" {
		return errors.New("machine ID is required")
	}
	type dirtyReport struct {
		adapter  string
		path     string
		identity string
		cursor   adapters.Cursor
	}
	dirtyReports := make([]dirtyReport, 0, len(reports))
	for _, report := range reports {
		if report.Err != nil {
			continue
		}
		identity := report.Cursor.Identity
		if identity == "" {
			identity = report.Source.Identity
		}
		if identity == "" {
			identity = adapters.HashIdentity(report.Adapter + ":" + report.Path)
		}
		cursor := report.Cursor
		cursor.Identity = identity
		if existing, ok := committed.Cursors[SourceKey(report.Adapter, report.Path)]; ok && existing == cursor {
			continue
		}
		dirtyReports = append(dirtyReports, dirtyReport{
			adapter:  report.Adapter,
			path:     report.Path,
			identity: identity,
			cursor:   cursor,
		})
	}
	if len(dirtyReports) == 0 && len(events) == 0 {
		return nil
	}
	synced := syncedAt.UTC().Format(time.RFC3339Nano)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin agent state commit: %w", err)
	}
	rollback := func(commitErr error) error {
		_ = tx.Rollback()
		return commitErr
	}
	for _, r := range dirtyReports {
		_, err := tx.ExecContext(ctx, `
INSERT INTO source_state (
    machine_id, adapter, source_path, source_identity,
    cursor_identity, cursor_offset, cursor_line, cursor_state, last_successful_sync
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(machine_id, adapter, source_path) DO UPDATE SET
    source_identity = excluded.source_identity,
    cursor_identity = excluded.cursor_identity,
    cursor_offset = excluded.cursor_offset,
    cursor_line = excluded.cursor_line,
    cursor_state = excluded.cursor_state,
    last_successful_sync = excluded.last_successful_sync`,
			machineID, r.adapter, r.path, r.identity,
			r.cursor.Identity, r.cursor.Offset, r.cursor.Line, r.cursor.State, synced)
		if err != nil {
			return rollback(fmt.Errorf("save cursor for %s: %w", r.path, err))
		}
	}
	for _, event := range events {
		if strings.TrimSpace(event.EventID) == "" {
			return rollback(errors.New("cannot save agent state for event without an ID"))
		}
		fingerprint := eventFingerprint(event)
		_, err := tx.ExecContext(ctx, `
INSERT INTO event_state (machine_id, event_id, fingerprint, last_successful_sync)
VALUES (?, ?, ?, ?)
ON CONFLICT(machine_id, event_id) DO UPDATE SET
    fingerprint = excluded.fingerprint,
    last_successful_sync = excluded.last_successful_sync
WHERE event_state.fingerprint != excluded.fingerprint`,
			machineID, event.EventID, fingerprint[:], synced)
		if err != nil {
			return rollback(fmt.Errorf("save event state for %s: %w", event.EventID, err))
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit agent state: %w", err)
	}
	return nil
}

// SourceKey is the (adapter, local source path) map key used for cursors and
// committed sync times.
func SourceKey(adapter, path string) string {
	return adapter + "\x00" + path
}

func isCodexThreadSnapshot(event usage.Event) bool {
	return event.Source.Adapter == "codex" && event.SessionID != "" &&
		event.InputTokens == nil && event.OutputTokens == nil &&
		event.CacheReadTokens == nil && event.CacheWriteTokens == nil &&
		event.TotalTokens != nil
}

func eventFingerprint(event usage.Event) [sha256.Size]byte {
	payload, err := json.Marshal(event)
	if err != nil {
		// usage.Event contains only JSON-supported fields. Keep a stable fallback
		// so an unexpected encoder failure causes retries rather than data loss.
		return sha256.Sum256([]byte(event.EventID))
	}
	return sha256.Sum256(payload)
}
