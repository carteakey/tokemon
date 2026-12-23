package usage

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
	"unicode"
)

const (
	// MaxRateLimitBatch bounds one agent -> hub rate-limit batch upload.
	MaxRateLimitBatch = 1000

	maxRateLimitIDLen    = 128
	maxRateLimitLabelLen = 64
	maxWindowMinutes     = 525_600 // 1 year
)

// RateLimitSample is a strictly metadata-only observation of a provider's
// rolling quota state (e.g., Codex 5-hour/weekly percentages or Claude Code
// synthetic limit-hit boundaries). It never carries prompt text, response
// text, raw error banners, emails, credentials, or filesystem paths.
type RateLimitSample struct {
	SampleID             string    `json:"sample_id"`
	ObservedAt           time.Time `json:"observed_at"`
	MachineID            string    `json:"machine_id"`
	Provider             string    `json:"provider"`
	AccountKey           string    `json:"account_key,omitempty"`
	Tool                 string    `json:"tool"`
	Model                string    `json:"model,omitempty"`
	LimitID              string    `json:"limit_id,omitempty"`
	PlanType             string    `json:"plan_type,omitempty"`
	PrimaryWindowMinutes int       `json:"primary_window_minutes,omitempty"`
	PrimaryUsedPercent   *float64  `json:"primary_used_percent,omitempty"`
	PrimaryResetsAt      *int64    `json:"primary_resets_at,omitempty"`
	// LimitAmount and Currency describe a primary window metered in money (a
	// credit allowance) rather than an opaque percentage.
	LimitAmount            *float64 `json:"limit_amount,omitempty"`
	Currency               string   `json:"currency,omitempty"`
	SecondaryWindowMinutes int      `json:"secondary_window_minutes,omitempty"`
	SecondaryUsedPercent   *float64 `json:"secondary_used_percent,omitempty"`
	SecondaryResetsAt      *int64   `json:"secondary_resets_at,omitempty"`
	IsHit                  bool     `json:"is_hit,omitempty"`
	HitWindow              string   `json:"hit_window,omitempty"` // "", "5h", "weekly", "unknown"
	Source                 string   `json:"source,omitempty"`
	// DataConfidence is "exact" (provider-reported) or "estimated" (locally
	// inferred). Empty means "exact" for backwards compatibility with agents
	// that predate the field.
	DataConfidence string `json:"data_confidence,omitempty"`
}

// DataConfidence values persisted on rate_limit_samples rows.
const (
	DataConfidenceExact     = "exact"
	DataConfidenceEstimated = "estimated"
)

// DeterministicRateLimitID creates an idempotent content-addressed ID for one
// rate-limit observation so rescans never duplicate stored rows.
func DeterministicRateLimitID(machineID, source, provider, accountKey, limitID, observedAt, extra string) string {
	input := fmt.Sprintf("%s\x00%s\x00%s\x00%s\x00%s\x00%s\x00%s",
		machineID, source, provider, accountKey, limitID, observedAt, extra)
	sum := sha256.Sum256([]byte(input))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// Validate enforces strict schema, numeric, and privacy boundaries on a
// RateLimitSample before it leaves an agent or is persisted by the hub.
func (s RateLimitSample) Validate() error {
	return s.validateAt(time.Now().UTC())
}

func (s RateLimitSample) validateAt(now time.Time) error {
	if err := validateRateLimitField("sample_id", s.SampleID, maxRateLimitIDLen, true); err != nil {
		return err
	}
	if err := validateEventIDDigest(s.SampleID); err != nil {
		return err
	}
	if s.ObservedAt.IsZero() {
		return errors.New("observed_at is required")
	}
	if s.ObservedAt.Before(time.Unix(0, 0)) {
		return errors.New("observed_at cannot be before the Unix epoch")
	}
	if s.ObservedAt.After(now.Add(24 * time.Hour)) {
		return errors.New("observed_at is too far in the future")
	}
	if err := validateRateLimitField("machine_id", s.MachineID, MaxMachineIDLength, true); err != nil {
		return err
	}
	if err := validateRateLimitField("provider", s.Provider, maxRateLimitLabelLen, true); err != nil {
		return err
	}
	if err := validateRateLimitField("account_key", s.AccountKey, MaxAccountKeyLength, false); err != nil {
		return err
	}
	if err := validateRateLimitField("tool", s.Tool, maxRateLimitLabelLen, true); err != nil {
		return err
	}
	if err := validateRateLimitField("model", s.Model, MaxModelLength, false); err != nil {
		return err
	}
	if err := validateRateLimitField("limit_id", s.LimitID, maxRateLimitLabelLen, false); err != nil {
		return err
	}
	if err := validateRateLimitField("plan_type", s.PlanType, maxRateLimitLabelLen, false); err != nil {
		return err
	}
	if err := validateRateLimitField("source", s.Source, maxRateLimitLabelLen, false); err != nil {
		return err
	}
	switch s.DataConfidence {
	case "", DataConfidenceExact, DataConfidenceEstimated:
	default:
		return fmt.Errorf("invalid data_confidence %q", s.DataConfidence)
	}

	if s.PrimaryWindowMinutes < 0 || s.PrimaryWindowMinutes > maxWindowMinutes {
		return errors.New("primary_window_minutes out of range")
	}
	if s.SecondaryWindowMinutes < 0 || s.SecondaryWindowMinutes > maxWindowMinutes {
		return errors.New("secondary_window_minutes out of range")
	}
	if err := validatePercentPtr("primary_used_percent", s.PrimaryUsedPercent); err != nil {
		return err
	}
	if err := validatePercentPtr("secondary_used_percent", s.SecondaryUsedPercent); err != nil {
		return err
	}
	if s.LimitAmount != nil && (math.IsNaN(*s.LimitAmount) || *s.LimitAmount <= 0 || *s.LimitAmount > 1e9 || s.PrimaryUsedPercent == nil) {
		return errors.New("limit_amount must be positive and accompany primary_used_percent")
	}
	if s.LimitAmount == nil && s.Currency != "" {
		return errors.New("currency requires limit_amount")
	}
	if s.LimitAmount != nil && !isCurrencyCode(s.Currency) {
		return errors.New("limit_amount requires a three-letter currency code")
	}
	if s.PrimaryResetsAt != nil && (*s.PrimaryResetsAt < 0 || *s.PrimaryResetsAt > 4_102_444_800) {
		return errors.New("primary_resets_at out of range")
	}
	if s.SecondaryResetsAt != nil && (*s.SecondaryResetsAt < 0 || *s.SecondaryResetsAt > 4_102_444_800) {
		return errors.New("secondary_resets_at out of range")
	}
	switch s.HitWindow {
	case "", "5h", "weekly", "unknown":
	default:
		return fmt.Errorf("invalid hit_window %q", s.HitWindow)
	}
	if s.PrimaryUsedPercent == nil && s.SecondaryUsedPercent == nil && !s.IsHit {
		return errors.New("rate limit sample must carry primary/secondary percentage or hit flag")
	}
	return nil
}

func isCurrencyCode(value string) bool {
	if len(value) != 3 {
		return false
	}
	for _, r := range value {
		if r < 'A' || r > 'Z' {
			return false
		}
	}
	return true
}

func validateRateLimitField(name, value string, maxRunes int, required bool) error {
	if value == "" {
		if required {
			return fmt.Errorf("%s is required", name)
		}
		return nil
	}
	if strings.TrimSpace(value) != value {
		return fmt.Errorf("%s cannot have leading or trailing whitespace", name)
	}
	if len([]rune(value)) > maxRunes {
		return fmt.Errorf("%s exceeds maximum length", name)
	}
	if strings.ContainsAny(value, `@/\`) {
		return fmt.Errorf("%w: %s must not contain emails or paths", ErrSensitiveContent, name)
	}
	for _, r := range value {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			return fmt.Errorf("%s contains invalid characters", name)
		}
	}
	if identifierContainsSensitiveValue(value) || looksLikeJWT(value) {
		return fmt.Errorf("%w: %s resembles a secret or path", ErrSensitiveContent, name)
	}
	return nil
}

func validatePercentPtr(name string, ptr *float64) error {
	if ptr == nil {
		return nil
	}
	v := *ptr
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v > 100 {
		return fmt.Errorf("%s must be between 0 and 100", name)
	}
	return nil
}
