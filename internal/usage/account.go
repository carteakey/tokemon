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
	// MaxDetectedAccounts bounds the number of locally detected accounts an
	// agent may attach to one heartbeat.
	MaxDetectedAccounts = 64

	maxDetectedProviderLen      = 64
	maxDetectedToolLen          = 64
	maxDetectedPlanNameLen      = 80
	maxDetectedPlanTierLen      = 64
	maxDetectedRateLimitTierLen = 80
	maxDetectedSourceLen        = 64
	maxDetectedMonthlyUSD       = 100_000.0
)

// DetectedAccount describes a single locally detected harness account and its
// non-secret plan metadata. Raw emails, usernames, OAuth tokens, JWTs, API
// keys, and filesystem paths must never populate any field.
type DetectedAccount struct {
	Provider      string  `json:"provider"`
	Tool          string  `json:"tool,omitempty"`
	AccountKey    string  `json:"account_key"`
	PlanName      string  `json:"plan_name,omitempty"`
	PlanTier      string  `json:"plan_tier,omitempty"`
	BillingMode   string  `json:"billing_mode,omitempty"`
	SuggestedUSD  float64 `json:"suggested_usd,omitempty"`
	ActiveStart   string  `json:"active_start,omitempty"`
	ActiveUntil   string  `json:"active_until,omitempty"`
	RateLimitTier string  `json:"rate_limit_tier,omitempty"`
	Source        string  `json:"source,omitempty"`
}

// NormalizeAccountProvider maps common provider aliases onto canonical account
// provider names while keeping distinct plans like opencode-go separate.
func NormalizeAccountProvider(provider string) string {
	p := strings.ToLower(strings.TrimSpace(provider))
	if p == "" {
		return ""
	}
	if strings.HasPrefix(p, "account:") {
		rest := strings.TrimPrefix(p, "account:")
		switch {
		case strings.Contains(rest, "zai") || strings.Contains(rest, "zhipu"):
			return "zai"
		case strings.Contains(rest, "anthropic") || strings.Contains(rest, "claude"):
			return "anthropic"
		case strings.Contains(rest, "openai") || strings.Contains(rest, "codex"):
			return "openai"
		case strings.Contains(rest, "google") || strings.Contains(rest, "gemini"):
			return "google"
		case strings.Contains(rest, "mistral"):
			return "mistral"
		case strings.Contains(rest, "github"):
			return "github"
		}
	}
	switch p {
	case "openai-codex":
		return "openai"
	case "z.ai", "zhipu", "zai":
		return "zai"
	case "opencode-go":
		return "opencode-go"
	default:
		return p
	}
}

// HashAccountID derives a deterministic, privacy-safe opaque key
// ("<provider>-<8hex>") from a canonical provider and raw stable account ID.
// Returns "" when provider or rawID is empty or invalid.
func HashAccountID(provider, rawID string) string {
	normProv := NormalizeAccountProvider(provider)
	normID := strings.ToLower(strings.TrimSpace(rawID))
	if normProv == "" || normID == "" {
		return ""
	}
	if strings.ContainsAny(normProv, "@/\\ \t\r\n") {
		return ""
	}
	sum := sha256.Sum256([]byte(normID))
	return normProv + "-" + hex.EncodeToString(sum[:4])
}

// BareProviderAccountKey reports whether accountKey names only the provider
// ("openai") instead of the opaque account form HashAccountID produces
// ("openai-652982ec"). Provider-keyed sources such as OpenCode's auth.json
// report these: they know which provider has a login, not which account.
func BareProviderAccountKey(provider, accountKey string) bool {
	key := strings.ToLower(strings.TrimSpace(accountKey))
	if key == "" {
		return false
	}
	if key == strings.ToLower(strings.TrimSpace(provider)) {
		return true
	}
	normProv := NormalizeAccountProvider(provider)
	return normProv != "" && key == normProv
}

// KeyedAccountKey reports whether accountKey identifies an account rather than
// a provider, i.e. it carries a non-empty suffix ("openai-652982ec").
func KeyedAccountKey(provider, accountKey string) bool {
	key := strings.ToLower(strings.TrimSpace(accountKey))
	if key == "" {
		return false
	}
	for _, prefix := range []string{strings.ToLower(strings.TrimSpace(provider)), NormalizeAccountProvider(provider)} {
		if prefix != "" && len(key) > len(prefix)+1 && strings.HasPrefix(key, prefix+"-") {
			return true
		}
	}
	return false
}

// NormalizeValidEmail validates and lowercases an email address strictly so
// interleaved log corruption, whitespace, malformed domains, or invalid TLDs
// are rejected before hashing.
func NormalizeValidEmail(raw string) (string, bool) {
	email := strings.ToLower(strings.TrimSpace(raw))
	if len(email) < 5 || len(email) > 254 {
		return "", false
	}
	at := strings.IndexByte(email, '@')
	if at <= 0 || at != strings.LastIndexByte(email, '@') || at == len(email)-1 {
		return "", false
	}
	local := email[:at]
	domain := email[at+1:]
	if len(local) > 64 || !strings.Contains(domain, ".") || strings.HasPrefix(domain, ".") || strings.HasSuffix(domain, ".") || strings.Contains(domain, "..") {
		return "", false
	}
	for i := 0; i < len(local); i++ {
		c := local[i]
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '%' || c == '+' || c == '-') {
			return "", false
		}
	}
	for i := 0; i < len(domain); i++ {
		c := domain[i]
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '.' || c == '-') {
			return "", false
		}
	}
	tld := domain[strings.LastIndexByte(domain, '.')+1:]
	if len(tld) < 2 {
		return "", false
	}
	for i := 0; i < len(tld); i++ {
		if tld[i] < 'a' || tld[i] > 'z' {
			return "", false
		}
	}
	return email, true
}

// HashAccountEmail validates raw as an email address and returns its
// deterministic opaque key ("<provider>-<8hex>"). Raw emails never leave the
// caller.
func HashAccountEmail(provider, raw string) string {
	email, ok := NormalizeValidEmail(raw)
	if !ok {
		return ""
	}
	return HashAccountID(provider, email)
}

// Validate enforces strict privacy, schema, and length boundaries on a
// DetectedAccount before it may cross the agent -> hub boundary or be persisted.
func (d DetectedAccount) Validate() error {
	if err := validateDetectedField("provider", d.Provider, maxDetectedProviderLen, true, false); err != nil {
		return err
	}
	if err := validateDetectedField("tool", d.Tool, maxDetectedToolLen, false, false); err != nil {
		return err
	}
	if err := validateDetectedField("account_key", d.AccountKey, MaxAccountKeyLength, true, false); err != nil {
		return err
	}
	if err := validateDetectedField("plan_name", d.PlanName, maxDetectedPlanNameLen, false, true); err != nil {
		return err
	}
	if err := validateDetectedField("plan_tier", d.PlanTier, maxDetectedPlanTierLen, false, false); err != nil {
		return err
	}
	if err := validateDetectedField("rate_limit_tier", d.RateLimitTier, maxDetectedRateLimitTierLen, false, false); err != nil {
		return err
	}
	if err := validateDetectedField("source", d.Source, maxDetectedSourceLen, false, false); err != nil {
		return err
	}

	switch d.BillingMode {
	case "", "subscription", "trial", "free", "api", "local":
	default:
		return fmt.Errorf("invalid billing_mode %q", d.BillingMode)
	}

	if math.IsNaN(d.SuggestedUSD) || math.IsInf(d.SuggestedUSD, 0) || d.SuggestedUSD < 0 || d.SuggestedUSD > maxDetectedMonthlyUSD {
		return errors.New("suggested_usd must be finite and non-negative")
	}

	if d.ActiveStart != "" {
		if err := validateStrictDateYMD("active_start", d.ActiveStart); err != nil {
			return err
		}
	}
	if d.ActiveUntil != "" {
		if err := validateStrictDateYMD("active_until", d.ActiveUntil); err != nil {
			return err
		}
	}
	if d.ActiveStart != "" && d.ActiveUntil != "" && d.ActiveUntil < d.ActiveStart {
		return errors.New("active_until cannot be earlier than active_start")
	}

	// Guard against JWTs or credentials accidentally placed in any text field.
	for name, val := range map[string]string{
		"provider":        d.Provider,
		"tool":            d.Tool,
		"account_key":     d.AccountKey,
		"plan_name":       d.PlanName,
		"plan_tier":       d.PlanTier,
		"rate_limit_tier": d.RateLimitTier,
		"source":          d.Source,
	} {
		if val == "" {
			continue
		}
		if identifierContainsSensitiveValue(val) || looksLikeJWT(val) {
			return fmt.Errorf("%w: detected account %s resembles a secret or path", ErrSensitiveContent, name)
		}
	}
	return nil
}

func validateDetectedField(name, value string, maxRunes int, required, allowSpace bool) error {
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
		return fmt.Errorf("%s exceeds maximum length (%d)", name, maxRunes)
	}
	if strings.ContainsAny(value, `@/\`) {
		return fmt.Errorf("%w: %s must not contain emails or paths", ErrSensitiveContent, name)
	}
	for _, r := range value {
		if unicode.IsControl(r) || (!allowSpace && unicode.IsSpace(r)) {
			return fmt.Errorf("%s contains invalid characters", name)
		}
	}
	return nil
}

func validateStrictDateYMD(name, value string) error {
	if len(value) != 10 {
		return fmt.Errorf("%s must be YYYY-MM-DD", name)
	}
	parsed, err := time.Parse("2006-01-02", value)
	if err != nil || parsed.Format("2006-01-02") != value {
		return fmt.Errorf("%s must be YYYY-MM-DD", name)
	}
	return nil
}

func looksLikeJWT(value string) bool {
	if !strings.HasPrefix(value, "eyJ") {
		return false
	}
	return strings.Count(value, ".") >= 2
}
