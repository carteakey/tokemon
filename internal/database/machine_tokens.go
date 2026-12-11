package database

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
)

// MachineTokenPrefix marks every per-machine ingest token. The prefix is
// routing metadata, not a secret: it lets authentication reject foreign
// credential shapes before any database work.
const MachineTokenPrefix = "tkm_"

// ErrMachineTokenNotFound is returned when a token id does not exist.
var ErrMachineTokenNotFound = errors.New("machine token not found")

const (
	machineTokenLabelMaxLength     = 80
	machineTokenMachineIDMaxLength = 128
	machineTokenRandomBytes        = 32
	machineTokenIDRandomBytes      = 16
	// machineTokenPrefixLength is tkm_ plus the first 8 hex characters: long
	// enough to tell tokens apart in the settings list, far too short to
	// recover any secret material.
	machineTokenPrefixLength = 12
	// machineTokenLastUsedThrottle bounds last_used_at writes: agents ingest
	// and heartbeat every minute or so, and the timestamp only needs to show
	// recent activity, not every request.
	machineTokenLastUsedThrottle = time.Minute
)

// MachineToken is the stored, non-secret view of a per-machine ingest token.
// It deliberately has no hash or plaintext field, so values of this type are
// safe to serialize to the dashboard and its APIs.
type MachineToken struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	MachineID   string `json:"machine_id"`
	TokenPrefix string `json:"token_prefix"`
	CreatedAt   string `json:"created_at"`
	LastUsedAt  string `json:"last_used_at,omitempty"`
	RevokedAt   string `json:"revoked_at,omitempty"`
}

// Revoked reports whether the token has been revoked.
func (t MachineToken) Revoked() bool { return t.RevokedAt != "" }

// HashMachineToken returns the stored representation of a plaintext machine
// token: the hex SHA-256 digest. Only this digest is ever persisted.
func HashMachineToken(plaintext string) string {
	sum := sha256.Sum256([]byte(plaintext))
	return hex.EncodeToString(sum[:])
}

// CreateMachineToken mints a new per-machine token, stores only its SHA-256
// hash, and returns the metadata plus the plaintext token exactly once. The
// caller must show the plaintext to the operator immediately; it cannot be
// recovered afterwards.
func (s *Store) CreateMachineToken(ctx context.Context, label, machineID string) (MachineToken, string, error) {
	label = strings.TrimSpace(label)
	machineID = strings.TrimSpace(machineID)
	if len([]rune(label)) > machineTokenLabelMaxLength {
		return MachineToken{}, "", fmt.Errorf("machine token label must be %d characters or fewer", machineTokenLabelMaxLength)
	}
	if len([]rune(machineID)) > machineTokenMachineIDMaxLength {
		return MachineToken{}, "", fmt.Errorf("machine token machine_id must be %d characters or fewer", machineTokenMachineIDMaxLength)
	}
	if strings.ContainsAny(machineID, " \t\r\n\x00") {
		return MachineToken{}, "", errors.New("machine token machine_id must not contain whitespace")
	}
	if strings.ContainsAny(label, "\r\n\x00") {
		return MachineToken{}, "", errors.New("machine token label must not contain control characters")
	}
	if label == "" {
		label = machineID
	}
	if label == "" {
		label = "New machine"
	}
	// A collision on the id or the unique hash index retries with fresh
	// randomness; with 256-bit tokens this is a formality, but it keeps the
	// loop honest instead of surfacing a raw constraint error.
	for attempt := 0; attempt < 5; attempt++ {
		raw := make([]byte, machineTokenRandomBytes)
		if _, err := rand.Read(raw); err != nil {
			return MachineToken{}, "", fmt.Errorf("generate machine token: %w", err)
		}
		idRaw := make([]byte, machineTokenIDRandomBytes)
		if _, err := rand.Read(idRaw); err != nil {
			return MachineToken{}, "", fmt.Errorf("generate machine token id: %w", err)
		}
		plaintext := MachineTokenPrefix + hex.EncodeToString(raw)
		token := MachineToken{
			ID:          hex.EncodeToString(idRaw),
			Label:       label,
			MachineID:   machineID,
			TokenPrefix: plaintext[:machineTokenPrefixLength],
			CreatedAt:   time.Now().UTC().Format(time.RFC3339Nano),
		}
		_, err := s.db.ExecContext(ctx, `
INSERT INTO machine_tokens (id, label, machine_id, token_hash, token_prefix, created_at, last_used_at, revoked_at)
VALUES (?, ?, ?, ?, ?, ?, '', '')`,
			token.ID, token.Label, token.MachineID, HashMachineToken(plaintext), token.TokenPrefix, token.CreatedAt)
		if err == nil {
			return token, plaintext, nil
		}
		if !strings.Contains(err.Error(), "UNIQUE constraint failed") {
			return MachineToken{}, "", fmt.Errorf("create machine token: %w", err)
		}
	}
	return MachineToken{}, "", errors.New("could not allocate a unique machine token")
}

// ListMachineTokens returns every machine token, newest first, including
// revoked ones (the settings list shows them with a Revoked badge).
func (s *Store) ListMachineTokens(ctx context.Context) ([]MachineToken, error) {
	rows, err := s.readHandle().QueryContext(ctx, `
SELECT id, label, machine_id, token_prefix, created_at, last_used_at, revoked_at
FROM machine_tokens
ORDER BY created_at DESC, id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	tokens := make([]MachineToken, 0)
	for rows.Next() {
		var token MachineToken
		if err := rows.Scan(&token.ID, &token.Label, &token.MachineID, &token.TokenPrefix,
			&token.CreatedAt, &token.LastUsedAt, &token.RevokedAt); err != nil {
			return nil, err
		}
		tokens = append(tokens, token)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return tokens, nil
}

// AuthenticateMachineToken reports whether plaintext is an active machine
// token. The candidate hash is compared in constant time against the stored
// digest, revoked tokens never authenticate, and a successful check records
// last_used_at (throttled to one write per minute per token).
func (s *Store) AuthenticateMachineToken(ctx context.Context, plaintext string) (MachineToken, bool, error) {
	plaintext = strings.TrimSpace(plaintext)
	if plaintext == "" || !strings.HasPrefix(plaintext, MachineTokenPrefix) {
		return MachineToken{}, false, nil
	}
	candidateHash := HashMachineToken(plaintext)
	var token MachineToken
	var storedHash string
	err := s.db.QueryRowContext(ctx, `
SELECT id, label, machine_id, token_hash, token_prefix, created_at, last_used_at, revoked_at
FROM machine_tokens
WHERE token_hash = ?`, candidateHash).Scan(&token.ID, &token.Label, &token.MachineID, &storedHash,
		&token.TokenPrefix, &token.CreatedAt, &token.LastUsedAt, &token.RevokedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return MachineToken{}, false, nil
	}
	if err != nil {
		return MachineToken{}, false, err
	}
	if subtle.ConstantTimeCompare([]byte(storedHash), []byte(candidateHash)) != 1 {
		return MachineToken{}, false, nil
	}
	if token.Revoked() {
		return MachineToken{}, false, nil
	}
	now := time.Now().UTC()
	if machineTokenLastUsedStale(token.LastUsedAt, now) {
		stamp := now.Format(time.RFC3339Nano)
		if _, err := s.db.ExecContext(ctx, `UPDATE machine_tokens SET last_used_at = ? WHERE id = ?`, stamp, token.ID); err != nil {
			return MachineToken{}, false, fmt.Errorf("record machine token use: %w", err)
		}
		token.LastUsedAt = stamp
	}
	return token, true, nil
}

// RevokeMachineToken marks a token revoked so it stops authenticating.
// Revoking an already-revoked token is idempotent and returns its record.
func (s *Store) RevokeMachineToken(ctx context.Context, id string) (MachineToken, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return MachineToken{}, ErrMachineTokenNotFound
	}
	stamp := time.Now().UTC().Format(time.RFC3339Nano)
	result, err := s.db.ExecContext(ctx,
		`UPDATE machine_tokens SET revoked_at = ? WHERE id = ? AND revoked_at = ''`, stamp, id)
	if err != nil {
		return MachineToken{}, fmt.Errorf("revoke machine token: %w", err)
	}
	if affected, err := result.RowsAffected(); err != nil {
		return MachineToken{}, err
	} else if affected == 1 {
		return s.machineTokenByID(ctx, id)
	}
	return s.machineTokenByID(ctx, id)
}

func (s *Store) machineTokenByID(ctx context.Context, id string) (MachineToken, error) {
	var token MachineToken
	err := s.db.QueryRowContext(ctx, `
SELECT id, label, machine_id, token_prefix, created_at, last_used_at, revoked_at
FROM machine_tokens
WHERE id = ?`, id).Scan(&token.ID, &token.Label, &token.MachineID, &token.TokenPrefix,
		&token.CreatedAt, &token.LastUsedAt, &token.RevokedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return MachineToken{}, ErrMachineTokenNotFound
	}
	if err != nil {
		return MachineToken{}, err
	}
	return token, nil
}

func machineTokenLastUsedStale(lastUsed string, now time.Time) bool {
	if strings.TrimSpace(lastUsed) == "" {
		return true
	}
	parsed, err := time.Parse(time.RFC3339Nano, lastUsed)
	if err != nil {
		parsed, err = time.Parse(time.RFC3339, lastUsed)
		if err != nil {
			return true
		}
	}
	return now.Sub(parsed) >= machineTokenLastUsedThrottle
}
