package usage

import (
	"errors"
	"math"
	"testing"
	"time"
)

func TestRateLimitSampleValidate(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	pct := 42.0
	resets := now.Add(3 * time.Hour).Unix()
	valid := RateLimitSample{
		SampleID:             DeterministicRateLimitID("m1", "codex-rollout", "openai", "openai-a96f03a9", "codex", now.Format(time.RFC3339Nano), "42"),
		ObservedAt:           now,
		MachineID:            "m1",
		Provider:             "openai",
		AccountKey:           "openai-a96f03a9",
		Tool:                 "codex",
		Model:                "gpt-6.1-sol",
		LimitID:              "codex",
		PlanType:             "plus",
		PrimaryWindowMinutes: 300,
		PrimaryUsedPercent:   &pct,
		PrimaryResetsAt:      &resets,
		Source:               "codex-rollout",
	}
	if err := valid.validateAt(now); err != nil {
		t.Fatalf("expected valid sample, got %v", err)
	}
	estimated := valid
	estimated.DataConfidence = DataConfidenceEstimated
	if err := estimated.validateAt(now); err != nil {
		t.Fatalf("expected estimated-confidence sample to validate, got %v", err)
	}

	over := 105.0
	nanVal := math.NaN()
	cases := []struct {
		name   string
		mutate func(*RateLimitSample)
		priv   bool
	}{
		{"missing sample_id", func(s *RateLimitSample) { s.SampleID = "" }, false},
		{"bad sha256 sample_id", func(s *RateLimitSample) { s.SampleID = "sha256:short" }, false},
		{"email in account_key", func(s *RateLimitSample) { s.AccountKey = "u@example.com" }, true},
		{"path in source", func(s *RateLimitSample) { s.Source = "/Users/me/.codex" }, true},
		{"secret in model", func(s *RateLimitSample) { s.Model = "sk-secret-123" }, true},
		{"percent > 100", func(s *RateLimitSample) { s.PrimaryUsedPercent = &over }, false},
		{"percent NaN", func(s *RateLimitSample) { s.PrimaryUsedPercent = &nanVal }, false},
		{"bad hit_window", func(s *RateLimitSample) { s.HitWindow = "daily" }, false},
		{"bad data_confidence", func(s *RateLimitSample) { s.DataConfidence = "guessed" }, false},
		{"empty signal", func(s *RateLimitSample) {
			s.PrimaryUsedPercent = nil
			s.SecondaryUsedPercent = nil
			s.IsHit = false
		}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cand := valid
			tc.mutate(&cand)
			err := cand.validateAt(now)
			if err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
			if tc.priv && !errors.Is(err, ErrSensitiveContent) {
				t.Fatalf("expected ErrSensitiveContent for %s, got %v", tc.name, err)
			}
		})
	}
}
