package database

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/tokemon/tokemon/internal/usage"
)

// RateLimitIngestResult summarizes one rate-limit batch upload.
type RateLimitIngestResult struct {
	Accepted   int `json:"accepted"`
	Duplicates int `json:"duplicates"`
}

// IngestRateLimits validates and idempotently persists a batch of metadata-only
// rate-limit observations. Duplicate sample_ids are ignored cleanly.
func (s *Store) IngestRateLimits(ctx context.Context, samples []usage.RateLimitSample) (RateLimitIngestResult, error) {
	if len(samples) == 0 {
		return RateLimitIngestResult{}, nil
	}
	if len(samples) > usage.MaxRateLimitBatch {
		return RateLimitIngestResult{}, fmt.Errorf("rate limit batch exceeds max %d", usage.MaxRateLimitBatch)
	}
	for i, sample := range samples {
		if err := sample.Validate(); err != nil {
			return RateLimitIngestResult{}, fmt.Errorf("sample %d: %w", i+1, err)
		}
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return RateLimitIngestResult{}, err
	}
	defer func() { _ = tx.Rollback() }()

	stmt, err := tx.PrepareContext(ctx, `INSERT OR IGNORE INTO rate_limit_samples (
sample_id, observed_at, machine_id, provider, account_key, tool, model, limit_id, plan_type,
primary_window_minutes, primary_used_percent, primary_resets_at,
secondary_window_minutes, secondary_used_percent, secondary_resets_at,
is_hit, hit_window, source, data_confidence, limit_amount, currency
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return RateLimitIngestResult{}, err
	}
	defer stmt.Close()

	var result RateLimitIngestResult
	for _, sample := range samples {
		prov := usage.NormalizeAccountProvider(sample.Provider)
		if prov == "" {
			prov = strings.ToLower(strings.TrimSpace(sample.Provider))
		}
		isHit := 0
		if sample.IsHit {
			isHit = 1
		}
		var pPct, sPct any
		if sample.PrimaryUsedPercent != nil {
			pPct = *sample.PrimaryUsedPercent
		}
		if sample.SecondaryUsedPercent != nil {
			sPct = *sample.SecondaryUsedPercent
		}
		var pRes, sRes any
		if sample.PrimaryResetsAt != nil {
			pRes = *sample.PrimaryResetsAt
		}
		if sample.SecondaryResetsAt != nil {
			sRes = *sample.SecondaryResetsAt
		}
		res, err := stmt.ExecContext(ctx,
			sample.SampleID,
			sample.ObservedAt.UTC().Format(time.RFC3339Nano),
			sample.MachineID,
			prov,
			strings.TrimSpace(sample.AccountKey),
			strings.ToLower(strings.TrimSpace(sample.Tool)),
			strings.TrimSpace(sample.Model),
			strings.ToLower(strings.TrimSpace(sample.LimitID)),
			strings.ToLower(strings.TrimSpace(sample.PlanType)),
			sample.PrimaryWindowMinutes, pPct, pRes,
			sample.SecondaryWindowMinutes, sPct, sRes,
			isHit,
			strings.ToLower(strings.TrimSpace(sample.HitWindow)),
			strings.TrimSpace(sample.Source),
			normalizeDataConfidence(sample.DataConfidence),
			sample.LimitAmount, sample.Currency,
		)
		if err != nil {
			return RateLimitIngestResult{}, fmt.Errorf("insert rate_limit_sample: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return RateLimitIngestResult{}, err
		}
		if n > 0 {
			result.Accepted++
		} else {
			result.Duplicates++
		}
	}
	if err := tx.Commit(); err != nil {
		return RateLimitIngestResult{}, err
	}
	return result, nil
}

// RateLimitSampleCount returns the total persisted rate_limit_samples count.
func (s *Store) RateLimitSampleCount(ctx context.Context) (int64, error) {
	if s == nil {
		return 0, errors.New("store is nil")
	}
	var count int64
	err := s.readHandle().QueryRowContext(ctx, `SELECT COUNT(*) FROM rate_limit_samples`).Scan(&count)
	return count, err
}
