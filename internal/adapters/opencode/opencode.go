// Package opencode reads OpenCode's local session aggregates.
package opencode

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/tokemon/tokemon/internal/adapters"
	"github.com/tokemon/tokemon/internal/adapters/accounts"
	"github.com/tokemon/tokemon/internal/usage"
)

const (
	adapterID      = "opencode"
	adapterVersion = "0.2.0"
)

type Adapter struct {
	home        string
	paths       []string
	cache       *adapters.SnapshotCache
	accountKeys *accounts.KeyCache
}

func New(home string) *Adapter {
	return &Adapter{
		home: home,
		paths: []string{
			filepath.Join(home, ".local", "share", "opencode", "opencode.db"),
			filepath.Join(home, "Library", "Application Support", "opencode", "opencode.db"),
		},
		cache:       adapters.NewSnapshotCache(),
		accountKeys: accounts.NewKeyCache(),
	}
}

func (a *Adapter) ID() string { return adapterID }

func (a *Adapter) NormalizeModel(raw string) string {
	model, _ := modelMetadata(raw)
	if model == "" {
		return "unknown"
	}
	return model
}

func (a *Adapter) Capabilities() adapters.Capabilities {
	return adapters.Capabilities{
		InputTokens: true, OutputTokens: true, CacheTokens: true,
		ReasoningTokens: true, Cost: true, SessionID: true, Duration: true,
	}
}

func (a *Adapter) Discover(ctx context.Context) ([]adapters.Source, error) {
	var sources []adapters.Source
	seenPaths := make(map[string]struct{})
	for _, path := range a.paths {
		if _, ok := seenPaths[path]; ok {
			continue
		}
		seenPaths[path] = struct{}{}
		info, err := os.Stat(path)
		if os.IsNotExist(err) || (err == nil && info.IsDir()) {
			continue
		}
		if err != nil {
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

func (a *Adapter) Parse(ctx context.Context, source adapters.Source, request adapters.ParseRequest) (adapters.ParseResult, error) {
	machineID := request.MachineID
	if strings.TrimSpace(machineID) == "" {
		return adapters.ParseResult{}, fmt.Errorf("machine ID is required")
	}
	signature, err := adapters.Signature(source.Path)
	if err != nil {
		return adapters.ParseResult{}, err
	}
	sourceIdentity := adapterID + ":" + filepath.Base(source.Path) + ":session"
	if cached, err, ok := a.cache.Lookup(source.Path, signature, sourceIdentity, request.Cursor); ok {
		return cached, err
	}
	result, err := a.parseUncached(ctx, source, request, machineID, sourceIdentity)
	a.cache.Store(source.Path, signature, sourceIdentity, request.Cursor, result, err)
	return result, err
}

// sessionsTable picks the canonical session table. OpenCode renamed the
// aggregate table to session_v2 as part of its storage migration and left the
// old session table frozen at the migration point, so reading that table alone
// silently misses every session created afterwards. The v2 table is a superset
// of the legacy rows; fall back to session only when v2 is absent or empty.
func sessionsTable(ctx context.Context, db *sql.DB) (string, bool, error) {
	hasV2, err := adapters.HasTable(ctx, db, "session_v2")
	if err != nil {
		return "", false, err
	}
	hasLegacy, err := adapters.HasTable(ctx, db, "session")
	if err != nil {
		return "", false, err
	}
	if hasV2 {
		var populated bool
		if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM session_v2)`).Scan(&populated); err != nil {
			return "", false, err
		}
		if populated || !hasLegacy {
			return "session_v2", true, nil
		}
	}
	return "session", hasLegacy, nil
}

func (a *Adapter) parseUncached(ctx context.Context, source adapters.Source, request adapters.ParseRequest, machineID, sourceIdentity string) (adapters.ParseResult, error) {
	db, err := adapters.OpenReadOnly(ctx, source.Path)
	if err != nil {
		return adapters.ParseResult{}, err
	}
	defer db.Close()
	table, ok, err := sessionsTable(ctx, db)
	if err != nil {
		return adapters.ParseResult{}, err
	}
	if !ok {
		return adapters.ParseResult{Cursor: adapters.Cursor{Identity: sourceIdentity}}, nil
	}
	for _, column := range []string{
		"id", "time_created", "time_updated", "tokens_input", "tokens_output",
		"tokens_reasoning", "tokens_cache_read", "tokens_cache_write", "cost",
	} {
		hasColumn, err := adapters.HasColumn(ctx, db, table, column)
		if err != nil {
			return adapters.ParseResult{}, err
		}
		if !hasColumn {
			// Older OpenCode databases can have session metadata without the
			// token aggregates Tokemon is allowed to consume. Treat them as
			// unsupported rather than retrying a query that cannot succeed.
			return adapters.ParseResult{Cursor: adapters.Cursor{Identity: sourceIdentity}}, nil
		}
	}
	modelExpression := "''"
	if hasModel, err := adapters.HasColumn(ctx, db, table, "model"); err != nil {
		return adapters.ParseResult{}, err
	} else if hasModel {
		modelExpression = "model"
	}
	projectExpression := `''`
	if hasDirectory, err := adapters.HasColumn(ctx, db, table, "directory"); err != nil {
		return adapters.ParseResult{}, err
	} else if hasDirectory {
		projectExpression = "directory"
	}
	rows, err := db.QueryContext(ctx, `
	SELECT id, time_created, time_updated, `+modelExpression+`,
       tokens_input, tokens_output, tokens_reasoning,
       tokens_cache_read, tokens_cache_write, cost, `+projectExpression+`
FROM `+table+`
WHERE tokens_input + tokens_output + tokens_reasoning + tokens_cache_read + tokens_cache_write > 0
ORDER BY time_created, id`)
	if err != nil {
		return adapters.ParseResult{}, fmt.Errorf("read OpenCode sessions: %w", err)
	}
	defer rows.Close()

	var events []usage.Event
	for rows.Next() {
		var (
			sessionID, rawModel, workingDirectory           string
			createdAt, updatedAt                            int64
			input, output, reasoning, cacheRead, cacheWrite int64
			cost                                            float64
		)
		if err := rows.Scan(&sessionID, &createdAt, &updatedAt, &rawModel, &input, &output, &reasoning, &cacheRead, &cacheWrite, &cost, &workingDirectory); err != nil {
			return adapters.ParseResult{}, err
		}
		normalizedSessionID := usage.NormalizeSessionID(sessionID)
		model, provider := modelMetadata(rawModel)
		if model == "" {
			model = "unknown"
		}
		if provider == "" {
			provider = "opencode"
		}
		total := input + output + reasoning + cacheRead + cacheWrite
		timestamp := adapters.UnixTime(updatedAt)
		if updatedAt <= 0 {
			timestamp = adapters.UnixTime(createdAt)
		}
		var accountKey string
		if a.home != "" {
			accountKey = a.accountKeys.ResolveProviderKey(a.home, provider)
		}
		event := usage.Event{
			SchemaVersion:    usage.SchemaVersion,
			EventID:          usage.DeterministicID(machineID, adapterID, sourceIdentity, 0, "snapshot", sessionID),
			Timestamp:        timestamp,
			MachineID:        machineID,
			SessionID:        normalizedSessionID,
			Project:          usage.ResolveProject(workingDirectory),
			AccountKey:       accountKey,
			Provider:         provider,
			Model:            model,
			Tool:             "opencode",
			InputTokens:      usage.Int64(input),
			OutputTokens:     usage.Int64(output),
			ReasoningTokens:  usage.Int64(reasoning),
			CacheReadTokens:  usage.Int64(cacheRead),
			CacheWriteTokens: usage.Int64(cacheWrite),
			TotalTokens:      usage.Int64(total),
			DurationMS:       adapters.DurationMS(createdAt, updatedAt),
			Currency:         "USD",
			TokenAccuracy:    usage.AccuracyDerived,
			Source:           usage.Source{Adapter: adapterID, AdapterVersion: adapterVersion, Identity: sourceIdentity},
		}
		if cost > 0 {
			event.Cost = usage.Float64(cost)
			event.CostEstimated = true
		}
		events = append(events, event)
	}
	return adapters.ParseResult{Events: events, Cursor: adapters.Cursor{Identity: sourceIdentity}}, rows.Err()
}

type modelRef struct {
	ID         string `json:"id"`
	ProviderID string `json:"providerID"`
}

func modelMetadata(raw string) (string, string) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", ""
	}
	var ref modelRef
	if err := json.Unmarshal([]byte(raw), &ref); err == nil {
		return strings.TrimSpace(ref.ID), strings.TrimSpace(ref.ProviderID)
	}
	return raw, ""
}

var _ adapters.Adapter = (*Adapter)(nil)
