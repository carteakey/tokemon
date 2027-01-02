package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
)

var ErrPromotionNotFound = sql.ErrNoRows

// Promotion models a dated provider promotion period (for example a "double
// usage" weekend) during which observed consumption scales by UsageMultiplier
// relative to the standard plan. Start and End are RFC3339 UTC instants; the
// promoted interval is the half-open range [Start, End).
type Promotion struct {
	ID              string  `json:"id"`
	Label           string  `json:"label"`
	Provider        string  `json:"provider"`
	Start           string  `json:"start"`
	End             string  `json:"end"`
	UsageMultiplier float64 `json:"usage_multiplier"`
	SourceURL       string  `json:"source_url,omitempty"`
	Notes           string  `json:"notes,omitempty"`
	UpdatedAt       string  `json:"updated_at,omitempty"`
}

// ValidatePromotion normalizes and validates a dated provider promotion.
// Start/End accept any RFC3339 offset and are stored normalized to UTC.
func ValidatePromotion(p Promotion) (Promotion, error) {
	p.ID = strings.TrimSpace(p.ID)
	p.Label = strings.TrimSpace(p.Label)
	p.Provider = strings.ToLower(strings.TrimSpace(p.Provider))
	p.SourceURL = strings.TrimSpace(p.SourceURL)
	p.Notes = strings.TrimSpace(p.Notes)

	if p.Label == "" {
		return Promotion{}, errors.New("label is required")
	}
	if len([]rune(p.Label)) > 80 {
		return Promotion{}, errors.New("label must be at most 80 characters")
	}
	if p.Provider == "" {
		return Promotion{}, errors.New("provider is required")
	}
	if len([]rune(p.Provider)) > 64 {
		return Promotion{}, errors.New("provider must be at most 64 characters")
	}
	if len([]rune(p.SourceURL)) > 500 {
		return Promotion{}, errors.New("source_url must be at most 500 characters")
	}
	if len([]rune(p.Notes)) > 240 {
		return Promotion{}, errors.New("notes must be at most 240 characters")
	}
	start, err := timeParse(strings.TrimSpace(p.Start))
	if err != nil {
		return Promotion{}, fmt.Errorf("start must be an RFC3339 instant: %w", err)
	}
	end, err := timeParse(strings.TrimSpace(p.End))
	if err != nil {
		return Promotion{}, fmt.Errorf("end must be an RFC3339 instant: %w", err)
	}
	if !end.After(start) {
		return Promotion{}, errors.New("end must be after start")
	}
	p.Start = start.UTC().Format(time.RFC3339Nano)
	p.End = end.UTC().Format(time.RFC3339Nano)
	if math.IsNaN(p.UsageMultiplier) || math.IsInf(p.UsageMultiplier, 0) || p.UsageMultiplier <= 0 || p.UsageMultiplier > 1000 {
		return Promotion{}, errors.New("usage_multiplier must be a finite value in (0, 1000]")
	}
	if p.ID == "" {
		p.ID = randomPrefixedID("promo")
	}
	return p, nil
}

// bounds parses the stored RFC3339 instants into UTC times. ok is false when
// either instant is missing, unparseable, or not strictly ordered (end must be
// after start); such rows are treated as unknown, never guessed.
func (p Promotion) bounds() (start, end time.Time, ok bool) {
	start, err := timeParse(p.Start)
	if err != nil {
		return time.Time{}, time.Time{}, false
	}
	end, err = timeParse(p.End)
	if err != nil {
		return time.Time{}, time.Time{}, false
	}
	start = start.UTC()
	end = end.UTC()
	if !end.After(start) {
		return time.Time{}, time.Time{}, false
	}
	return start, end, true
}

const promotionSelectCols = `id, label, provider, start_at, end_at, usage_multiplier, source_url, notes, updated_at`

func scanPromotion(scanner interface{ Scan(...any) error }) (Promotion, error) {
	var item Promotion
	err := scanner.Scan(
		&item.ID, &item.Label, &item.Provider, &item.Start, &item.End,
		&item.UsageMultiplier, &item.SourceURL, &item.Notes, &item.UpdatedAt,
	)
	return item, err
}

// GetPromotion fetches a single promotion record by ID.
func (s *Store) GetPromotion(ctx context.Context, id string) (Promotion, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return Promotion{}, ErrPromotionNotFound
	}
	return scanPromotion(s.readHandle().QueryRowContext(ctx, `SELECT `+promotionSelectCols+` FROM promotions WHERE id = ?`, id))
}

// ListPromotions returns all configured promotions ordered by start instant.
func (s *Store) ListPromotions(ctx context.Context) ([]Promotion, error) {
	rows, err := s.readHandle().QueryContext(ctx, `SELECT
`+promotionSelectCols+`
FROM promotions
ORDER BY start_at ASC, provider ASC, id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []Promotion
	for rows.Next() {
		item, err := scanPromotion(rows)
		if err != nil {
			return nil, err
		}
		list = append(list, item)
	}
	return list, rows.Err()
}

// UpsertPromotion inserts or updates a validated dated promotion.
func (s *Store) UpsertPromotion(ctx context.Context, p Promotion) (Promotion, error) {
	valid, err := ValidatePromotion(p)
	if err != nil {
		return Promotion{}, err
	}
	valid.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	_, err = s.db.ExecContext(ctx, `INSERT INTO promotions (
`+promotionSelectCols+`
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(id) DO UPDATE SET
label = excluded.label,
provider = excluded.provider,
start_at = excluded.start_at,
end_at = excluded.end_at,
usage_multiplier = excluded.usage_multiplier,
source_url = excluded.source_url,
notes = excluded.notes,
updated_at = excluded.updated_at`,
		valid.ID, valid.Label, valid.Provider, valid.Start, valid.End,
		valid.UsageMultiplier, valid.SourceURL, valid.Notes, valid.UpdatedAt,
	)
	if err != nil {
		return Promotion{}, fmt.Errorf("save promotion: %w", err)
	}
	return valid, nil
}

// DeletePromotion deletes a promotion record by ID.
func (s *Store) DeletePromotion(ctx context.Context, id string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return ErrPromotionNotFound
	}
	res, err := s.db.ExecContext(ctx, `DELETE FROM promotions WHERE id = ?`, id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrPromotionNotFound
	}
	return nil
}
