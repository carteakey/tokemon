package database

import (
	"context"
	"encoding/json"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	appSettingViewsDisabled = "views.disabled_json"
	appSettingViewsShowIDs  = "views.show_ids"
)

// ViewPreferences stores operator overrides for dashboard views and the
// on-page view ID inspector. Future views default to enabled because only
// disabled IDs are persisted.
type ViewPreferences struct {
	Disabled map[string]bool
	ShowIDs  bool
}

func normalizeDisabledViews(disabled []string) []string {
	out := make([]string, 0, len(disabled))
	for _, id := range disabled {
		id = strings.TrimSpace(id)
		if id == "" || slices.Contains(out, id) {
			continue
		}
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

func (s *Store) GetViewPreferences(ctx context.Context) (ViewPreferences, error) {
	prefs := ViewPreferences{Disabled: make(map[string]bool)}
	rows, err := s.readHandle().QueryContext(ctx, `SELECT key, value FROM app_settings WHERE key IN (?, ?)`,
		appSettingViewsDisabled, appSettingViewsShowIDs)
	if err != nil {
		return prefs, err
	}
	defer rows.Close()

	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return ViewPreferences{Disabled: make(map[string]bool)}, err
		}
		switch k {
		case appSettingViewsDisabled:
			v = strings.TrimSpace(v)
			if v != "" {
				var ids []string
				if err := json.Unmarshal([]byte(v), &ids); err != nil {
					return ViewPreferences{Disabled: make(map[string]bool)}, err
				}
				for _, id := range normalizeDisabledViews(ids) {
					prefs.Disabled[id] = true
				}
			}
		case appSettingViewsShowIDs:
			if parsed, err := strconv.ParseBool(strings.TrimSpace(v)); err == nil {
				prefs.ShowIDs = parsed
			}
		}
	}
	if err := rows.Err(); err != nil {
		return ViewPreferences{Disabled: make(map[string]bool)}, err
	}
	return prefs, nil
}

func (s *Store) SaveViewPreferences(ctx context.Context, disabled []string, showIDs bool) (ViewPreferences, error) {
	cleaned := normalizeDisabledViews(disabled)
	encoded, err := json.Marshal(cleaned)
	if err != nil {
		return ViewPreferences{}, err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return ViewPreferences{}, err
	}
	defer func() { _ = tx.Rollback() }()

	pairs := map[string]string{
		appSettingViewsDisabled: string(encoded),
		appSettingViewsShowIDs:  strconv.FormatBool(showIDs),
	}
	for k, v := range pairs {
		if _, err := tx.ExecContext(ctx, `INSERT INTO app_settings (key, value, updated_at) VALUES (?, ?, ?)
ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`, k, v, now); err != nil {
			return ViewPreferences{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return ViewPreferences{}, err
	}

	result := ViewPreferences{
		Disabled: make(map[string]bool, len(cleaned)),
		ShowIDs:  showIDs,
	}
	for _, id := range cleaned {
		result.Disabled[id] = true
	}
	return result, nil
}

func (s *Store) SetShowViewIDs(ctx context.Context, showIDs bool) (bool, error) {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err := s.db.ExecContext(ctx, `INSERT INTO app_settings (key, value, updated_at) VALUES (?, ?, ?)
ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
		appSettingViewsShowIDs, strconv.FormatBool(showIDs), now)
	if err != nil {
		return false, err
	}
	return showIDs, nil
}
