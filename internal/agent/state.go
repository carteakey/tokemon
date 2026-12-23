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
    held_sync TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (machine_id, adapter, source_path)
);

CREATE TABLE IF NOT EXISTS delivery_state (
    machine_id TEXT PRIMARY KEY,
    delivered_at TEXT NOT NULL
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

// migrateStateSchema adds columns that post-date the initial release. An empty
// cursor_state makes the next parse a full re-parse; an empty held_sync means
// the source is current as of the machine's last delivery.
func migrateStateSchema(ctx context.Context, db *sql.DB) error {
	for _, column := range []string{"cursor_state", "held_sync"} {
		var present bool
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) > 0 FROM pragma_table_info('source_state') WHERE name = ?`, column).Scan(&present); err != nil {
			return fmt.Errorf("inspect agent state schema: %w", err)
		}
		if present {
			continue
		}
		if _, err := db.ExecContext(ctx, `ALTER TABLE source_state ADD COLUMN `+column+` TEXT NOT NULL DEFAULT ''`); err != nil {
			return fmt.Errorf("add source_state.%s: %w", column, err)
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

// LastSuccessfulSyncs returns the last confirmed delivery time of every
// committed source of the machine, keyed like cursors (adapter, path). Sources
// that never committed are absent.
func (s *StateStore) LastSuccessfulSyncs(ctx context.Context, machineID string) (map[string]time.Time, error) {
	sources, err := s.sourceSyncs(ctx, machineID)
	if err != nil {
		return nil, err
	}
	syncs := make(map[string]time.Time, len(sources))
	for key, source := range sources {
		if !source.at.IsZero() {
			syncs[SourceKey(key.adapter, key.path)] = source.at
		}
	}
	return syncs, nil
}

type sourceID struct{ adapter, path string }

type sourceSync struct {
	at   time.Time
	held bool
}

// sourceSyncs resolves each committed source's confirmed delivery time. A
// healthy source is current as of the machine's last delivery, so idle polls
// write one delivery row instead of every cursor. A source that dropped out of
// a delivery is held at the time it was last part of one.
func (s *StateStore) sourceSyncs(ctx context.Context, machineID string) (map[sourceID]sourceSync, error) {
	var deliveredAt string
	err := s.db.QueryRowContext(ctx, `SELECT delivered_at FROM delivery_state WHERE machine_id = ?`, machineID).Scan(&deliveredAt)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("read agent delivery state: %w", err)
	}
	delivered, _ := time.Parse(time.RFC3339Nano, deliveredAt)
	rows, err := s.db.QueryContext(ctx, `
SELECT adapter, source_path, last_successful_sync, held_sync
FROM source_state
WHERE machine_id = ?`, machineID)
	if err != nil {
		return nil, fmt.Errorf("read agent source syncs: %w", err)
	}
	defer rows.Close()
	sources := make(map[sourceID]sourceSync)
	for rows.Next() {
		var key sourceID
		var committedAt, heldAt string
		if err := rows.Scan(&key.adapter, &key.path, &committedAt, &heldAt); err != nil {
			return nil, fmt.Errorf("scan agent source sync: %w", err)
		}
		source := sourceSync{held: heldAt != ""}
		if source.held {
			source.at, _ = time.Parse(time.RFC3339Nano, heldAt)
		} else {
			source.at, _ = time.Parse(time.RFC3339Nano, committedAt)
			if delivered.After(source.at) {
				source.at = delivered
			}
		}
		sources[key] = source
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read agent source syncs: %w", err)
	}
	return sources, nil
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

// Commit records a delivery: it advances successful source cursors, records
// uploaded event fingerprints and the delivery time, and holds the sync time of
// failed sources, atomically. Call it only after the server accepts the batch,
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
		identity := reportIdentity(report)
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
	// Read before the transaction: the store has a single connection.
	sources, err := s.sourceSyncs(ctx, machineID)
	if err != nil {
		return err
	}
	holds := holdChanges(sources, reports)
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
	for key, heldAt := range holds {
		if _, err := tx.ExecContext(ctx, `UPDATE source_state SET held_sync = ? WHERE machine_id = ? AND adapter = ? AND source_path = ?`,
			heldAt, machineID, key.adapter, key.path); err != nil {
			return rollback(fmt.Errorf("save source sync state: %w", err))
		}
	}
	if _, err := tx.ExecContext(ctx, `
INSERT INTO delivery_state (machine_id, delivered_at) VALUES (?, ?)
ON CONFLICT(machine_id) DO UPDATE SET delivered_at = excluded.delivered_at`, machineID, synced); err != nil {
		return rollback(fmt.Errorf("save delivery time: %w", err))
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

// holdChanges returns the held_sync values a delivery must write: a time for
// each source that just stopped being readable, empty for each that recovered.
// A failed discovery (no path) covers all of that adapter's sources.
func holdChanges(sources map[sourceID]sourceSync, reports []adapters.SourceReport) map[sourceID]string {
	changes := make(map[sourceID]string)
	hold := func(key sourceID) {
		if source, ok := sources[key]; ok && !source.held && !source.at.IsZero() {
			changes[key] = source.at.UTC().Format(time.RFC3339Nano)
		}
	}
	for _, report := range reports {
		key := sourceID{report.Adapter, report.Path}
		switch {
		case report.Err == nil:
			if sources[key].held {
				changes[key] = ""
			}
		case report.Path != "":
			hold(key)
		default:
			for known := range sources {
				if known.adapter == report.Adapter {
					hold(known)
				}
			}
		}
	}
	return changes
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
