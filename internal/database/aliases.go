package database

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"
)

const (
	AliasKindModel   = "model"
	AliasKindMachine = "machine"
	AliasKindAccount = "account"
)

type DisplayAlias struct {
	Kind     string `json:"kind"`
	Identity string `json:"identity"`
	Alias    string `json:"alias"`
}

// DisplayAliases returns the model and machine display names. The rows are
// tiny, but the read still needs the store's single connection, which a
// background analytics refresh can hold for a long query. Caching them keeps a
// warm page render free of database work, so it never queues behind a refresh.
// SetDisplayAlias is the only writer and drops the cache.
func (s *Store) DisplayAliases(ctx context.Context) ([]DisplayAlias, error) {
	s.aliasesMu.Lock()
	defer s.aliasesMu.Unlock()
	if s.aliasesCached {
		return slices.Clone(s.aliasesCache), nil
	}
	rows, err := s.readHandle().QueryContext(ctx, `SELECT kind, identity, alias FROM display_aliases ORDER BY kind, identity`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var aliases []DisplayAlias
	for rows.Next() {
		var alias DisplayAlias
		if err := rows.Scan(&alias.Kind, &alias.Identity, &alias.Alias); err != nil {
			return nil, err
		}
		aliases = append(aliases, alias)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	s.aliasesCache = slices.Clone(aliases)
	s.aliasesCached = true
	return slices.Clone(aliases), nil
}

func (s *Store) invalidateAliasesCache() {
	s.aliasesMu.Lock()
	s.aliasesCache = nil
	s.aliasesCached = false
	s.aliasesMu.Unlock()
}

func (s *Store) SetDisplayAlias(ctx context.Context, kind, identity, alias string) error {
	return s.SetDisplayAliases(ctx, []DisplayAlias{{Kind: kind, Identity: identity, Alias: alias}})
}

// SetDisplayAliases validates every alias and then applies them in one
// transaction, so a rejected entry leaves all saved names unchanged.
func (s *Store) SetDisplayAliases(ctx context.Context, aliases []DisplayAlias) error {
	normalized := make([]DisplayAlias, 0, len(aliases))
	for _, alias := range aliases {
		alias.Kind = strings.TrimSpace(alias.Kind)
		alias.Identity = strings.TrimSpace(alias.Identity)
		alias.Alias = strings.TrimSpace(alias.Alias)
		if err := validateDisplayAlias(alias); err != nil {
			return err
		}
		normalized = append(normalized, alias)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	updatedAt := time.Now().UTC().Format(time.RFC3339Nano)
	for _, alias := range normalized {
		if alias.Alias == "" {
			_, err = tx.ExecContext(ctx, `DELETE FROM display_aliases WHERE kind = ? AND identity = ?`, alias.Kind, alias.Identity)
		} else {
			_, err = tx.ExecContext(ctx, `
INSERT INTO display_aliases (kind, identity, alias, updated_at)
VALUES (?, ?, ?, ?)
ON CONFLICT(kind, identity) DO UPDATE SET alias = excluded.alias, updated_at = excluded.updated_at
`, alias.Kind, alias.Identity, alias.Alias, updatedAt)
		}
		if err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.invalidateAliasesCache()
	return nil
}

func validateDisplayAlias(alias DisplayAlias) error {
	if alias.Kind != AliasKindModel && alias.Kind != AliasKindMachine && alias.Kind != AliasKindAccount {
		return fmt.Errorf("unsupported alias kind %q", alias.Kind)
	}
	if alias.Identity == "" {
		return fmt.Errorf("alias identity is required")
	}
	if len([]rune(alias.Identity)) > 256 {
		return fmt.Errorf("alias identity is too long")
	}
	if len([]rune(alias.Alias)) > 48 {
		return fmt.Errorf("alias must be 48 characters or fewer")
	}
	if alias.Kind == AliasKindAccount {
		if strings.ContainsAny(alias.Identity, `@/\`) {
			return fmt.Errorf("account identity must be an opaque key, not an email or path")
		}
		if strings.ContainsAny(alias.Alias, `@/\`) {
			return fmt.Errorf("account alias must be a friendly name, not an email or path")
		}
	}
	return nil
}
