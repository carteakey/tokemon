package transcripts

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	_ "modernc.org/sqlite"
)

// ErrNotFound is returned when a requested transcript session does not exist.
var ErrNotFound = errors.New("transcript session not found")

// ErrValidation marks caller-fixable input problems (as opposed to storage
// failures), so HTTP handlers can answer 400 without echoing payloads.
var ErrValidation = errors.New("invalid transcript batch")

const (
	maxSessionIDLength = 256
	maxMessageIDLength = 256
	maxRoleLength      = 32
)

// Session is one chat session's metadata. It intentionally carries no title
// or free-text summary: bodies live only in Message rows.
type Session struct {
	SessionID   string    `json:"session_id"`
	MachineID   string    `json:"machine_id,omitempty"`
	Provider    string    `json:"provider,omitempty"`
	Model       string    `json:"model,omitempty"`
	Tool        string    `json:"tool,omitempty"`
	Project     string    `json:"project,omitempty"`
	ProjectPath string    `json:"project_path,omitempty"`
	StartedAt   time.Time `json:"started_at,omitempty"`
	EndedAt     time.Time `json:"ended_at,omitempty"`
}

// Message is one chat message. MessageID is caller-assigned and unique per
// session; re-uploading the same (session_id, message_id) is a duplicate.
type Message struct {
	MessageID string    `json:"message_id"`
	SessionID string    `json:"session_id"`
	Role      string    `json:"role,omitempty"`
	Content   string    `json:"content"`
	Seq       int64     `json:"seq,omitempty"`
	CreatedAt time.Time `json:"created_at,omitempty"`
}

// Batch is one upload unit: sessions plus their messages.
type Batch struct {
	Sessions []Session `json:"sessions"`
	Messages []Message `json:"messages"`
}

// IngestResult summarizes a stored batch. Redactions counts messages whose
// content was changed by hub-side redaction.
type IngestResult struct {
	AcceptedSessions int `json:"accepted_sessions"`
	AcceptedMessages int `json:"accepted_messages"`
	Duplicates       int `json:"duplicates"`
	Redactions       int `json:"redactions"`
}

// SessionDetail is a session with its messages in conversation order.
type SessionDetail struct {
	Session
	Messages []Message `json:"messages"`
}

// SearchHit is one full-text match. Content is an FTS snippet when FTS5 is
// available, otherwise a truncated excerpt.
type SearchHit struct {
	SessionID string    `json:"session_id"`
	MessageID string    `json:"message_id"`
	Role      string    `json:"role,omitempty"`
	Content   string    `json:"content"`
	Seq       int64     `json:"seq,omitempty"`
	CreatedAt time.Time `json:"created_at,omitempty"`
	Rank      float64   `json:"rank,omitempty"`
}

// Store is a standalone SQLite database for transcript bodies. It never
// shares a file (or connection) with the telemetry store.
type Store struct {
	db     *sql.DB
	path   string
	fts    bool
	closed atomic.Bool
	once   sync.Once
}

// Open creates or opens the transcript vault at path (WAL mode, like the
// telemetry store). Callers must only call it when transcripts are
// explicitly enabled with a path distinct from tokemon.db; see
// ValidateDistinctPaths.
func Open(path string) (*Store, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil, fmt.Errorf("%w: database path is required", ErrValidation)
	}
	fileBacked := !strings.HasPrefix(path, ":") && !strings.HasPrefix(path, "file:")
	resolved := path
	if fileBacked {
		absolute, err := filepath.Abs(path)
		if err != nil {
			return nil, fmt.Errorf("resolve transcripts database path: %w", err)
		}
		resolved = absolute
		if directory := filepath.Dir(resolved); directory != "." {
			if err := os.MkdirAll(directory, 0o755); err != nil {
				return nil, fmt.Errorf("create transcripts database directory: %w", err)
			}
		}
	}
	dsn := resolved
	if fileBacked {
		dsn = sqliteFileDSN(resolved)
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	store := &Store{db: db, path: resolved}
	if fileBacked {
		var journalMode string
		if err := db.QueryRow("PRAGMA journal_mode = WAL").Scan(&journalMode); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("enable transcripts WAL mode: %w", err)
		}
		if !strings.EqualFold(journalMode, "wal") {
			_ = db.Close()
			return nil, fmt.Errorf("enable transcripts WAL mode: got %q", journalMode)
		}
	}
	if err := store.migrate(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return store, nil
}

func sqliteFileDSN(absPath string) string {
	q := url.Values{}
	q.Add("_pragma", "busy_timeout(5000)")
	q.Add("_pragma", "synchronous(NORMAL)")
	q.Add("_pragma", "cache_size(-64000)")
	q.Add("_pragma", "temp_store(MEMORY)")
	u := url.URL{
		Scheme:   "file",
		Path:     filepath.ToSlash(absPath),
		RawQuery: q.Encode(),
	}
	return u.String()
}

func (s *Store) migrate() error {
	statements := []string{
		`CREATE TABLE IF NOT EXISTS transcript_sessions (
			session_id TEXT PRIMARY KEY,
			machine_id TEXT NOT NULL DEFAULT '',
			provider TEXT NOT NULL DEFAULT '',
			model TEXT NOT NULL DEFAULT '',
			tool TEXT NOT NULL DEFAULT '',
			project TEXT NOT NULL DEFAULT '',
			project_path TEXT NOT NULL DEFAULT '',
			started_at TEXT NOT NULL DEFAULT '',
			ended_at TEXT NOT NULL DEFAULT '',
			message_count INTEGER NOT NULL DEFAULT 0,
			created_at TEXT NOT NULL DEFAULT '',
			updated_at TEXT NOT NULL DEFAULT ''
		)`,
		`CREATE TABLE IF NOT EXISTS transcript_messages (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			session_id TEXT NOT NULL REFERENCES transcript_sessions(session_id),
			message_id TEXT NOT NULL,
			seq INTEGER NOT NULL DEFAULT 0,
			role TEXT NOT NULL DEFAULT 'unknown',
			content TEXT NOT NULL,
			created_at TEXT NOT NULL DEFAULT '',
			UNIQUE (session_id, message_id)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_transcript_messages_session_seq
			ON transcript_messages (session_id, seq, id)`,
	}
	for _, statement := range statements {
		if _, err := s.db.Exec(statement); err != nil {
			return fmt.Errorf("create transcripts schema: %w", err)
		}
	}
	// FTS5 is enabled by modernc.org/sqlite in current builds; if a future
	// driver build lacks it, Search transparently falls back to LIKE.
	if _, err := s.db.Exec(`CREATE VIRTUAL TABLE IF NOT EXISTS transcript_messages_fts
		USING fts5(content, session_id UNINDEXED, message_id UNINDEXED, role UNINDEXED)`); err == nil {
		s.fts = true
	}
	return nil
}

// Path returns the resolved database path the store was opened with.
func (s *Store) Path() string { return s.path }

// HasFTS reports whether the FTS5 index is available.
func (s *Store) HasFTS() bool { return s.fts }

// Close releases the database handle. It is safe to call more than once.
func (s *Store) Close() error {
	if s == nil {
		return nil
	}
	var err error
	s.once.Do(func() {
		s.closed.Store(true)
		err = s.db.Close()
	})
	return err
}

// IngestBatch validates, redacts, and stores a batch in one transaction.
// Messages must reference a session in the batch or already in the vault.
// Redaction runs here (hub side) regardless of what the uploader did, so no
// client can store unscrubbed secret shapes through this API.
func (s *Store) IngestBatch(ctx context.Context, batch Batch) (IngestResult, error) {
	var result IngestResult
	if s.closed.Load() {
		return result, errors.New("transcripts store is closed")
	}
	sessions, messages, err := validateBatch(batch)
	if err != nil {
		return result, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return result, err
	}
	defer func() { _ = tx.Rollback() }()

	now := formatTime(time.Now().UTC())
	known := make(map[string]bool, len(sessions))
	for _, session := range sessions {
		known[session.SessionID] = true
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO transcript_sessions
				(session_id, machine_id, provider, model, tool, project, project_path, started_at, ended_at, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(session_id) DO UPDATE SET
				machine_id   = CASE WHEN excluded.machine_id   <> '' THEN excluded.machine_id   ELSE transcript_sessions.machine_id END,
				provider     = CASE WHEN excluded.provider     <> '' THEN excluded.provider     ELSE transcript_sessions.provider END,
				model        = CASE WHEN excluded.model        <> '' THEN excluded.model        ELSE transcript_sessions.model END,
				tool         = CASE WHEN excluded.tool         <> '' THEN excluded.tool         ELSE transcript_sessions.tool END,
				project      = CASE WHEN excluded.project      <> '' THEN excluded.project      ELSE transcript_sessions.project END,
				project_path = CASE WHEN excluded.project_path <> '' THEN excluded.project_path ELSE transcript_sessions.project_path END,
				started_at   = CASE WHEN excluded.started_at   <> '' THEN excluded.started_at   ELSE transcript_sessions.started_at END,
				ended_at     = CASE WHEN excluded.ended_at     <> '' THEN excluded.ended_at     ELSE transcript_sessions.ended_at END,
				updated_at   = excluded.updated_at`,
			session.SessionID, session.MachineID, session.Provider, session.Model, session.Tool,
			session.Project, session.ProjectPath, formatTime(session.StartedAt), formatTime(session.EndedAt), now, now,
		); err != nil {
			return result, fmt.Errorf("store transcript session: %w", err)
		}
		result.AcceptedSessions++
	}

	checked := make(map[string]bool)
	for _, message := range messages {
		if !known[message.SessionID] {
			if checked[message.SessionID] {
				// Already verified present below.
			} else {
				var exists int
				err := tx.QueryRowContext(ctx, `SELECT 1 FROM transcript_sessions WHERE session_id = ?`, message.SessionID).Scan(&exists)
				if errors.Is(err, sql.ErrNoRows) {
					return result, fmt.Errorf("%w: message references unknown session %q", ErrValidation, message.SessionID)
				} else if err != nil {
					return result, err
				}
				checked[message.SessionID] = true
			}
		}
		content := Redact(message.Content)
		if content != message.Content {
			result.Redactions++
		}
		res, err := tx.ExecContext(ctx, `
			INSERT OR IGNORE INTO transcript_messages (session_id, message_id, seq, role, content, created_at)
			VALUES (?, ?, ?, ?, ?, ?)`,
			message.SessionID, message.MessageID, message.Seq, message.Role, content, formatTime(message.CreatedAt),
		)
		if err != nil {
			return result, fmt.Errorf("store transcript message: %w", err)
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return result, err
		}
		if affected == 0 {
			result.Duplicates++
			continue
		}
		result.AcceptedMessages++
		if s.fts {
			id, err := res.LastInsertId()
			if err != nil {
				return result, err
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO transcript_messages_fts (rowid, content, session_id, message_id, role)
				VALUES (?, ?, ?, ?, ?)`,
				id, content, message.SessionID, message.MessageID, message.Role,
			); err != nil {
				return result, fmt.Errorf("index transcript message: %w", err)
			}
		}
	}

	touched := make(map[string]bool, len(sessions))
	for _, session := range sessions {
		touched[session.SessionID] = true
	}
	for _, message := range messages {
		touched[message.SessionID] = true
	}
	for sessionID := range touched {
		if _, err := tx.ExecContext(ctx, `
			UPDATE transcript_sessions
			SET message_count = (SELECT COUNT(*) FROM transcript_messages WHERE session_id = ?),
			    updated_at = ?
			WHERE session_id = ?`, sessionID, now, sessionID,
		); err != nil {
			return result, err
		}
	}
	if err := tx.Commit(); err != nil {
		return result, err
	}
	return result, nil
}

func validateBatch(batch Batch) ([]Session, []Message, error) {
	sessions := make([]Session, 0, len(batch.Sessions))
	seenSessions := make(map[string]int)
	for _, session := range batch.Sessions {
		session.SessionID = strings.TrimSpace(session.SessionID)
		if session.SessionID == "" {
			return nil, nil, fmt.Errorf("%w: session_id is required", ErrValidation)
		}
		if len(session.SessionID) > maxSessionIDLength {
			return nil, nil, fmt.Errorf("%w: session_id is too long", ErrValidation)
		}
		session.MachineID = strings.TrimSpace(session.MachineID)
		session.Provider = strings.TrimSpace(session.Provider)
		session.Model = strings.TrimSpace(session.Model)
		session.Tool = strings.TrimSpace(session.Tool)
		session.Project = strings.TrimSpace(session.Project)
		session.ProjectPath = strings.TrimSpace(session.ProjectPath)
		if index, ok := seenSessions[session.SessionID]; ok {
			sessions[index] = session
			continue
		}
		seenSessions[session.SessionID] = len(sessions)
		sessions = append(sessions, session)
	}
	messages := make([]Message, 0, len(batch.Messages))
	for _, message := range batch.Messages {
		message.MessageID = strings.TrimSpace(message.MessageID)
		message.SessionID = strings.TrimSpace(message.SessionID)
		message.Role = strings.ToLower(strings.TrimSpace(message.Role))
		if message.MessageID == "" {
			return nil, nil, fmt.Errorf("%w: message_id is required", ErrValidation)
		}
		if len(message.MessageID) > maxMessageIDLength {
			return nil, nil, fmt.Errorf("%w: message_id is too long", ErrValidation)
		}
		if message.SessionID == "" {
			return nil, nil, fmt.Errorf("%w: message session_id is required", ErrValidation)
		}
		if len(message.Role) > maxRoleLength {
			return nil, nil, fmt.Errorf("%w: message role is too long", ErrValidation)
		}
		if message.Role == "" {
			message.Role = "unknown"
		}
		messages = append(messages, message)
	}
	return sessions, messages, nil
}

// GetSession returns one session with its messages in conversation order.
func (s *Store) GetSession(ctx context.Context, sessionID string) (SessionDetail, error) {
	var detail SessionDetail
	if s.closed.Load() {
		return detail, errors.New("transcripts store is closed")
	}
	var startedAt, endedAt string
	err := s.db.QueryRowContext(ctx, `
		SELECT session_id, machine_id, provider, model, tool, project, project_path, started_at, ended_at
		FROM transcript_sessions WHERE session_id = ?`, sessionID,
	).Scan(
		&detail.SessionID, &detail.MachineID, &detail.Provider, &detail.Model, &detail.Tool,
		&detail.Project, &detail.ProjectPath, &startedAt, &endedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return detail, ErrNotFound
	}
	if err != nil {
		return detail, err
	}
	detail.StartedAt = parseTime(startedAt)
	detail.EndedAt = parseTime(endedAt)
	rows, err := s.db.QueryContext(ctx, `
		SELECT message_id, session_id, role, content, seq, created_at
		FROM transcript_messages WHERE session_id = ? ORDER BY seq, id`, sessionID,
	)
	if err != nil {
		return detail, err
	}
	defer rows.Close()
	detail.Messages = []Message{}
	for rows.Next() {
		var message Message
		var createdAt string
		if err := rows.Scan(&message.MessageID, &message.SessionID, &message.Role, &message.Content, &message.Seq, &createdAt); err != nil {
			return detail, err
		}
		message.CreatedAt = parseTime(createdAt)
		detail.Messages = append(detail.Messages, message)
	}
	if err := rows.Err(); err != nil {
		return detail, err
	}
	return detail, nil
}

// Search runs a full-text query over message bodies. With FTS5 available it
// uses MATCH with bm25 ranking and snippets; otherwise it falls back to a
// LIKE substring scan.
func (s *Store) Search(ctx context.Context, query string, limit int) ([]SearchHit, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, fmt.Errorf("%w: search query is required", ErrValidation)
	}
	if limit <= 0 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}
	if s.closed.Load() {
		return nil, errors.New("transcripts store is closed")
	}
	if s.fts {
		hits, err := s.searchFTS(ctx, query, limit)
		if err == nil {
			return hits, nil
		}
		// Fall through to LIKE on any FTS failure (e.g. query syntax the
		// builder could not neutralize).
	}
	return s.searchLike(ctx, query, limit)
}

func (s *Store) searchFTS(ctx context.Context, query string, limit int) ([]SearchHit, error) {
	match := ftsMatchExpression(query)
	rows, err := s.db.QueryContext(ctx, `
		SELECT m.session_id, m.message_id, m.role,
		       snippet(transcript_messages_fts, 0, '[', ']', '…', 12),
		       m.seq, m.created_at, bm25(transcript_messages_fts)
		FROM transcript_messages_fts
		JOIN transcript_messages m ON m.id = transcript_messages_fts.rowid
		WHERE transcript_messages_fts MATCH ?
		ORDER BY bm25(transcript_messages_fts)
		LIMIT ?`, match, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	hits := []SearchHit{}
	for rows.Next() {
		var hit SearchHit
		var createdAt string
		if err := rows.Scan(&hit.SessionID, &hit.MessageID, &hit.Role, &hit.Content, &hit.Seq, &createdAt, &hit.Rank); err != nil {
			return nil, err
		}
		hit.CreatedAt = parseTime(createdAt)
		hits = append(hits, hit)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return hits, nil
}

func (s *Store) searchLike(ctx context.Context, query string, limit int) ([]SearchHit, error) {
	escaped := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(query)
	rows, err := s.db.QueryContext(ctx, `
		SELECT session_id, message_id, role, content, seq, created_at
		FROM transcript_messages
		WHERE content LIKE ? ESCAPE '\'
		ORDER BY created_at DESC, id DESC
		LIMIT ?`, "%"+escaped+"%", limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	hits := []SearchHit{}
	for rows.Next() {
		var hit SearchHit
		var createdAt string
		if err := rows.Scan(&hit.SessionID, &hit.MessageID, &hit.Role, &hit.Content, &hit.Seq, &createdAt); err != nil {
			return nil, err
		}
		hit.CreatedAt = parseTime(createdAt)
		hit.Content = truncateRunes(hit.Content, 600)
		hits = append(hits, hit)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return hits, nil
}

// ftsMatchExpression turns free-text input into a safe FTS5 MATCH expression:
// every whitespace-separated term becomes a quoted phrase, ANDed together, so
// user input can never inject FTS operators or column filters.
func ftsMatchExpression(query string) string {
	terms := strings.Fields(query)
	quoted := make([]string, 0, len(terms))
	for _, term := range terms {
		term = strings.ReplaceAll(term, `"`, `""`)
		quoted = append(quoted, `"`+term+`"`)
	}
	return strings.Join(quoted, " AND ")
}

func truncateRunes(text string, limit int) string {
	runes := []rune(text)
	if len(runes) <= limit {
		return text
	}
	return string(runes[:limit]) + "…"
}

func formatTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

func parseTime(raw string) time.Time {
	if raw == "" {
		return time.Time{}
	}
	parsed, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return time.Time{}
	}
	return parsed
}

// ValidateDistinctPaths enforces the physical-isolation invariant at
// startup: transcripts must have their own database file, never tokemon.db.
func ValidateDistinctPaths(telemetryPath, transcriptsPath string) error {
	if strings.TrimSpace(transcriptsPath) == "" {
		return fmt.Errorf("%w: transcripts database path is required when transcripts are enabled", ErrValidation)
	}
	if strings.TrimSpace(telemetryPath) != "" && SamePath(telemetryPath, transcriptsPath) {
		return fmt.Errorf("%w: transcripts database must be a separate file from the telemetry database", ErrValidation)
	}
	return nil
}

// SamePath reports whether two database paths resolve to the same file,
// handling relative paths, file: URLs, symlinks, and (on darwin/windows)
// case-insensitive filesystems. Non-file paths (:memory: etc.) never match.
func SamePath(a, b string) bool {
	na, okA := normalizeDBPath(a)
	nb, okB := normalizeDBPath(b)
	if !okA || !okB {
		return false
	}
	if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
		return strings.EqualFold(na, nb)
	}
	return na == nb
}

func normalizeDBPath(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" || strings.HasPrefix(raw, ":") {
		return "", false
	}
	if strings.HasPrefix(strings.ToLower(raw), "file:") {
		parsed, err := url.Parse(raw)
		if err != nil || parsed.Path == "" {
			return "", false
		}
		if unescaped, err := url.PathUnescape(parsed.Path); err == nil {
			raw = unescaped
		} else {
			raw = parsed.Path
		}
	}
	absolute, err := filepath.Abs(raw)
	if err != nil {
		return "", false
	}
	absolute = filepath.Clean(absolute)
	if resolved, err := filepath.EvalSymlinks(absolute); err == nil {
		absolute = resolved
	}
	return absolute, true
}
