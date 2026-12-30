// Package accounts reads non-secret local harness metadata (read-only,
// bounded reads) to derive opaque hashed account keys ("<provider>-<8hex>")
// and locally verifiable subscription/plan metadata.
//
// Strict privacy guardrails:
//   - Never transmit, persist, or log raw emails, usernames, OAuth tokens,
//     raw JWT strings, API keys, encrypted credential blobs, or local paths.
//   - Never make external network/API/RPC calls.
package accounts

import (
	"bufio"
	"encoding/base64"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/tokemon/tokemon/internal/usage"
	"gopkg.in/yaml.v3"
)

const (
	maxClaudeJSONBytes       = 4 << 20 // ~/.claude.json can contain local project metadata
	maxClaudeCredBytes       = 64 << 10
	maxCodexAuthBytes        = 64 << 10
	maxAntigravityTokenBytes = 16 << 10
	maxAntigravityLogBytes   = 32 << 10
	maxAntigravityLogFiles   = 256
	maxVibeCacheBytes        = 64 << 10
	maxZCodeSettingBytes     = 2 << 20
	maxGHHostsBytes          = 32 << 10
	maxOpenCodeAuthBytes     = 64 << 10
)

type fileSig struct {
	exists  bool
	size    int64
	modTime int64
}

func statSig(path string) fileSig {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return fileSig{}
	}
	return fileSig{exists: true, size: info.Size(), modTime: info.ModTime().UnixNano()}
}

type keyCacheEntry struct {
	sig fileSig
	key string
}

// KeyCache caches lightweight account-key lookups keyed by source file
// size+mtime so adapters do not re-read local auth metadata on every file parse.
type KeyCache struct {
	mu      sync.Mutex
	entries map[string]keyCacheEntry
}

func NewKeyCache() *KeyCache {
	return &KeyCache{entries: make(map[string]keyCacheEntry)}
}

func (c *KeyCache) getOrResolve(cacheKey, path string, resolve func() string) string {
	sig := statSig(path)
	c.mu.Lock()
	if entry, ok := c.entries[cacheKey]; ok && entry.sig == sig {
		c.mu.Unlock()
		return entry.key
	}
	c.mu.Unlock()

	key := resolve()

	c.mu.Lock()
	if c.entries == nil {
		c.entries = make(map[string]keyCacheEntry)
	}
	c.entries[cacheKey] = keyCacheEntry{sig: sig, key: key}
	c.mu.Unlock()
	return key
}

// ResolveClaudeKey resolves the opaque Anthropic account key with mtime caching.
func (c *KeyCache) ResolveClaudeKey(home string) string {
	if c == nil {
		return ResolveClaudeAccountKey(home)
	}
	path := filepath.Join(home, ".claude.json")
	return c.getOrResolve("claude:"+path, path, func() string {
		return ResolveClaudeAccountKey(home)
	})
}

// ResolveCodexKey resolves the opaque OpenAI account key with mtime caching.
func (c *KeyCache) ResolveCodexKey(home string) string {
	if c == nil {
		return ResolveCodexAccountKey(home)
	}
	path := filepath.Join(home, ".codex", "auth.json")
	return c.getOrResolve("codex:"+path, path, func() string {
		return ResolveCodexAccountKey(home)
	})
}

// ResolveCodexPlanTier resolves the normalized Codex plan tier ("free",
// "plus", "pro", etc.) from ~/.codex/auth.json with mtime caching, or "" if
// unavailable.
func (c *KeyCache) ResolveCodexPlanTier(home string) string {
	resolve := func() string {
		acct, ok := DetectCodexAccount(home)
		if !ok {
			return ""
		}
		return strings.ToLower(strings.TrimSpace(acct.PlanTier))
	}
	if c == nil {
		return resolve()
	}
	path := filepath.Join(home, ".codex", "auth.json")
	return c.getOrResolve("codex-plan:"+path, path, resolve)
}

// ResolveMistralKey resolves the opaque Mistral account key with mtime caching.
func (c *KeyCache) ResolveMistralKey(home string) string {
	if c == nil {
		return ResolveMistralAccountKey(home)
	}
	path := filepath.Join(home, ".vibe", "whoami_cache.json")
	return c.getOrResolve("mistral:"+path, path, func() string {
		return ResolveMistralAccountKey(home)
	})
}

// ResolveGitHubKey resolves the opaque GitHub account key with mtime caching.
func (c *KeyCache) ResolveGitHubKey(home string) string {
	if c == nil {
		return ResolveGitHubAccountKey(home)
	}
	path := filepath.Join(home, ".config", "gh", "hosts.yml")
	return c.getOrResolve("github:"+path, path, func() string {
		return ResolveGitHubAccountKey(home)
	})
}

// ResolveGoogleKey resolves the opaque Google/Antigravity account key.
func (c *KeyCache) ResolveGoogleKey(home string) string {
	return ResolveGoogleAccountKey(home)
}

// ResolveProviderKey maps a multi-provider harness event's provider string to
// an opaque local account key when a matching local harness account exists, or
// to a normalized provider key for keyless/provider-scoped plans (zai,
// opencode-go, nvidia).
func (c *KeyCache) ResolveProviderKey(home, provider string) string {
	norm := usage.NormalizeAccountProvider(provider)
	switch norm {
	case "anthropic":
		return c.ResolveClaudeKey(home)
	case "openai":
		return c.ResolveCodexKey(home)
	case "google":
		return c.ResolveGoogleKey(home)
	case "mistral":
		return c.ResolveMistralKey(home)
	case "github":
		return c.ResolveGitHubKey(home)
	case "zai", "opencode-go", "nvidia":
		return norm
	default:
		return ""
	}
}

func readBounded(path string, maxBytes int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, maxBytes))
}

func parseISODateYMD(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if len(raw) >= 10 {
		prefix := raw[:10]
		if parsed, err := time.Parse("2006-01-02", prefix); err == nil && parsed.Format("2006-01-02") == prefix {
			return prefix
		}
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if parsed, err := time.Parse(layout, raw); err == nil {
			return parsed.UTC().Format("2006-01-02")
		}
	}
	return ""
}

// decodeJWTPayload base64url-decodes ONLY segment 1 (the claims payload) of a
// JWT into dst, ignoring the header and signature completely.
func decodeJWTPayload(jwt string, dst any) bool {
	jwt = strings.TrimSpace(jwt)
	firstDot := strings.IndexByte(jwt, '.')
	if firstDot <= 0 {
		return false
	}
	rest := jwt[firstDot+1:]
	secondDot := strings.IndexByte(rest, '.')
	var segment string
	if secondDot >= 0 {
		segment = rest[:secondDot]
	} else {
		segment = rest
	}
	segment = strings.TrimRight(segment, "=")
	if segment == "" {
		return false
	}
	decoded, err := base64.RawURLEncoding.DecodeString(segment)
	if err != nil {
		return false
	}
	return json.Unmarshal(decoded, dst) == nil
}

// DetectLocalAccounts inspects every supported harness under home, validates
// each detected account against strict privacy boundaries, deduplicates by
// (provider, account_key), sorts deterministically, and caps at
// usage.MaxDetectedAccounts.
func DetectLocalAccounts(home string) []usage.DetectedAccount {
	home = strings.TrimSpace(home)
	if home == "" {
		return nil
	}

	var raw []usage.DetectedAccount
	if acct, ok := DetectClaudeAccount(home); ok {
		raw = append(raw, acct)
	}
	if acct, ok := DetectCodexAccount(home); ok {
		raw = append(raw, acct)
	}
	raw = append(raw, DetectAntigravityAccounts(home)...)
	if acct, ok := DetectMistralVibeAccount(home); ok {
		raw = append(raw, acct)
	}
	if acct, ok := DetectZCodeAccount(home); ok {
		raw = append(raw, acct)
	}
	if acct, ok := DetectGitHubCopilotAccount(home); ok {
		raw = append(raw, acct)
	}
	raw = append(raw, DetectOpenCodeAccounts(home)...)

	byKey := make(map[string]usage.DetectedAccount, len(raw))
	for _, acct := range raw {
		acct.Provider = usage.NormalizeAccountProvider(acct.Provider)
		acct.Tool = strings.ToLower(strings.TrimSpace(acct.Tool))
		acct.AccountKey = strings.TrimSpace(acct.AccountKey)
		acct.PlanName = strings.TrimSpace(acct.PlanName)
		acct.PlanTier = strings.TrimSpace(acct.PlanTier)
		acct.BillingMode = strings.ToLower(strings.TrimSpace(acct.BillingMode))
		acct.RateLimitTier = strings.TrimSpace(acct.RateLimitTier)
		acct.Source = strings.TrimSpace(acct.Source)
		if acct.ActiveStart != "" && acct.ActiveUntil != "" && acct.ActiveUntil < acct.ActiveStart {
			acct.ActiveUntil = ""
		}
		if err := acct.Validate(); err != nil {
			continue
		}
		mapKey := acct.Provider + "\x00" + strings.ToLower(acct.AccountKey)
		if prev, exists := byKey[mapKey]; exists {
			byKey[mapKey] = mergeDetectedAccount(prev, acct)
		} else {
			byKey[mapKey] = acct
		}
	}

	if len(byKey) == 0 {
		return nil
	}
	out := make([]usage.DetectedAccount, 0, len(byKey))
	for _, acct := range byKey {
		out = append(out, acct)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Provider != out[j].Provider {
			return out[i].Provider < out[j].Provider
		}
		return out[i].AccountKey < out[j].AccountKey
	})
	out = foldBareProviderHints(out)
	if len(out) > usage.MaxDetectedAccounts {
		out = out[:usage.MaxDetectedAccounts]
	}
	return out
}

// foldBareProviderHints drops provider-only hint rows (account_key equal to
// the provider, as OpenCode's provider-keyed auth.json reports them) when this
// machine also reports a keyed account for the same provider. The keyed row
// identifies the account the bare row only gestures at, so reporting both
// leaves a ghost "No live data" entry with no sample source. Providers whose
// plans are provider-scoped (zai, opencode-go, nvidia) never report a keyed
// sibling, so their hint rows stay.
func foldBareProviderHints(accounts []usage.DetectedAccount) []usage.DetectedAccount {
	keyedProviders := make(map[string]struct{}, len(accounts))
	for _, acct := range accounts {
		if usage.KeyedAccountKey(acct.Provider, acct.AccountKey) {
			keyedProviders[acct.Provider] = struct{}{}
		}
	}
	if len(keyedProviders) == 0 {
		return accounts
	}
	kept := make([]usage.DetectedAccount, 0, len(accounts))
	for _, acct := range accounts {
		if _, keyed := keyedProviders[acct.Provider]; keyed && usage.BareProviderAccountKey(acct.Provider, acct.AccountKey) {
			continue
		}
		kept = append(kept, acct)
	}
	return kept
}

func mergeDetectedAccount(base, extra usage.DetectedAccount) usage.DetectedAccount {
	if base.Tool == "" {
		base.Tool = extra.Tool
	}
	if base.PlanName == "" {
		base.PlanName = extra.PlanName
	}
	if base.PlanTier == "" {
		base.PlanTier = extra.PlanTier
	}
	if base.BillingMode == "" {
		base.BillingMode = extra.BillingMode
	}
	if base.SuggestedUSD == 0 && extra.SuggestedUSD > 0 {
		base.SuggestedUSD = extra.SuggestedUSD
	}
	if base.ActiveStart == "" {
		base.ActiveStart = extra.ActiveStart
	}
	if base.ActiveUntil == "" {
		base.ActiveUntil = extra.ActiveUntil
	}
	if base.RateLimitTier == "" {
		base.RateLimitTier = extra.RateLimitTier
	}
	if base.Source == "" {
		base.Source = extra.Source
	}
	return base
}

// --- Anthropic / Claude Code ---

type claudeConfigMeta struct {
	OAuthAccount *claudeOAuthAccountMeta `json:"oauthAccount"`
}

type claudeOAuthAccountMeta struct {
	AccountUUID               string `json:"accountUuid"`
	EmailAddress              string `json:"emailAddress"`
	BillingType               string `json:"billingType"`
	SubscriptionCreatedAt     string `json:"subscriptionCreatedAt"`
	ClaudeCodeTrialEndsAt     string `json:"claudeCodeTrialEndsAt"`
	OrganizationType          string `json:"organizationType"`
	OrganizationRateLimitTier string `json:"organizationRateLimitTier"`
	UserRateLimitTier         string `json:"userRateLimitTier"`
}

type claudeCredentialsMeta struct {
	ClaudeAiOAuth *claudeAiOAuthMeta `json:"claudeAiOauth"`
}

type claudeAiOAuthMeta struct {
	SubscriptionType string `json:"subscriptionType"`
	RateLimitTier    string `json:"rateLimitTier"`
}

// ResolveClaudeAccountKey returns the opaque hashed Anthropic account key
// ("anthropic-<8hex>") from ~/.claude.json, or "" if unavailable.
func ResolveClaudeAccountKey(home string) string {
	data, err := readBounded(filepath.Join(home, ".claude.json"), maxClaudeJSONBytes)
	if err != nil {
		return ""
	}
	var cfg claudeConfigMeta
	if err := json.Unmarshal(data, &cfg); err != nil || cfg.OAuthAccount == nil {
		return ""
	}
	if key := usage.HashAccountID("anthropic", cfg.OAuthAccount.AccountUUID); key != "" {
		return key
	}
	return usage.HashAccountEmail("anthropic", cfg.OAuthAccount.EmailAddress)
}

// DetectClaudeAccount reads non-secret Claude Code subscription metadata from
// ~/.claude.json and ~/.claude/.credentials.json.
func DetectClaudeAccount(home string) (usage.DetectedAccount, bool) {
	var cfg claudeConfigMeta
	if data, err := readBounded(filepath.Join(home, ".claude.json"), maxClaudeJSONBytes); err == nil {
		_ = json.Unmarshal(data, &cfg)
	}
	var creds claudeCredentialsMeta
	if data, err := readBounded(filepath.Join(home, ".claude", ".credentials.json"), maxClaudeCredBytes); err == nil {
		_ = json.Unmarshal(data, &creds)
	}

	var key string
	if cfg.OAuthAccount != nil {
		key = usage.HashAccountID("anthropic", cfg.OAuthAccount.AccountUUID)
		if key == "" {
			key = usage.HashAccountEmail("anthropic", cfg.OAuthAccount.EmailAddress)
		}
	}
	if key == "" {
		return usage.DetectedAccount{}, false
	}

	var subType, orgType, rateTier, activeStart, activeUntil string
	if cfg.OAuthAccount != nil {
		orgType = strings.TrimSpace(cfg.OAuthAccount.OrganizationType)
		activeStart = parseISODateYMD(cfg.OAuthAccount.SubscriptionCreatedAt)
		activeUntil = parseISODateYMD(cfg.OAuthAccount.ClaudeCodeTrialEndsAt)
		rateTier = firstNonEmpty(
			cfg.OAuthAccount.UserRateLimitTier,
			cfg.OAuthAccount.OrganizationRateLimitTier,
		)
	}
	if creds.ClaudeAiOAuth != nil {
		subType = strings.TrimSpace(creds.ClaudeAiOAuth.SubscriptionType)
		if rateTier == "" {
			rateTier = strings.TrimSpace(creds.ClaudeAiOAuth.RateLimitTier)
		}
	}
	rateTier = sanitizeTierToken(rateTier)

	planTier, planName, billingMode, suggestedUSD := classifyClaudePlan(subType, orgType, rateTier, activeUntil)
	acct := usage.DetectedAccount{
		Provider:      "anthropic",
		Tool:          "claude-code",
		AccountKey:    key,
		PlanName:      planName,
		PlanTier:      planTier,
		BillingMode:   billingMode,
		SuggestedUSD:  suggestedUSD,
		ActiveStart:   activeStart,
		ActiveUntil:   activeUntil,
		RateLimitTier: rateTier,
		Source:        "claude-auth",
	}
	if err := acct.Validate(); err != nil {
		return usage.DetectedAccount{}, false
	}
	return acct, true
}

func classifyClaudePlan(subType, orgType, rateTier, trialEnd string) (tier, name, mode string, usd float64) {
	combined := strings.ToLower(subType + " " + orgType + " " + rateTier)
	switch {
	case strings.Contains(combined, "20x"):
		tier, name, mode, usd = "max_20x", "Claude Max 20x", "subscription", 200
	case strings.Contains(combined, "5x"):
		tier, name, mode, usd = "max_5x", "Claude Max 5x", "subscription", 100
	case strings.Contains(combined, "max"):
		tier, name, mode, usd = "max_5x", "Claude Max", "subscription", 100
	case strings.Contains(combined, "enterprise"):
		tier, name, mode, usd = "enterprise", "Claude Enterprise", "subscription", 0
	case strings.Contains(combined, "team"):
		tier, name, mode, usd = "team", "Claude Team", "subscription", 30
	case strings.Contains(combined, "pro"):
		tier, name, mode, usd = "pro", "Claude Pro", "subscription", 20
	case strings.Contains(combined, "free"):
		tier, name, mode, usd = "free", "Claude Free", "free", 0
	}
	if trialEnd != "" {
		mode = "trial"
		if name == "" {
			name = "Claude Trial"
		}
	}
	return tier, name, mode, usd
}

// --- OpenAI / Codex ---

type codexAuthFile struct {
	AuthMode string           `json:"auth_mode"`
	Tokens   *codexTokensMeta `json:"tokens"`
}

type codexTokensMeta struct {
	AccountID   string `json:"account_id"`
	IDToken     string `json:"id_token"`
	AccessToken string `json:"access_token"`
}

type codexJWTClaims struct {
	Auth *codexOpenAIAuthClaim `json:"https://api.openai.com/auth"`
}

type codexOpenAIAuthClaim struct {
	AccountID               string `json:"chatgpt_account_id"`
	PlanType                string `json:"chatgpt_plan_type"`
	SubscriptionActiveStart string `json:"chatgpt_subscription_active_start"`
	SubscriptionActiveUntil string `json:"chatgpt_subscription_active_until"`
}

func readCodexAuthMeta(home string) (codexAuthFile, codexOpenAIAuthClaim, bool) {
	data, err := readBounded(filepath.Join(home, ".codex", "auth.json"), maxCodexAuthBytes)
	if err != nil {
		return codexAuthFile{}, codexOpenAIAuthClaim{}, false
	}
	var auth codexAuthFile
	if err := json.Unmarshal(data, &auth); err != nil {
		return codexAuthFile{}, codexOpenAIAuthClaim{}, false
	}
	var claim codexOpenAIAuthClaim
	if auth.Tokens != nil {
		var idClaims codexJWTClaims
		if decodeJWTPayload(auth.Tokens.IDToken, &idClaims) && idClaims.Auth != nil {
			claim = *idClaims.Auth
		}
		var accessClaims codexJWTClaims
		if decodeJWTPayload(auth.Tokens.AccessToken, &accessClaims) && accessClaims.Auth != nil {
			if claim.AccountID == "" {
				claim.AccountID = accessClaims.Auth.AccountID
			}
			if claim.PlanType == "" {
				claim.PlanType = accessClaims.Auth.PlanType
			}
			if claim.SubscriptionActiveStart == "" {
				claim.SubscriptionActiveStart = accessClaims.Auth.SubscriptionActiveStart
			}
			if claim.SubscriptionActiveUntil == "" {
				claim.SubscriptionActiveUntil = accessClaims.Auth.SubscriptionActiveUntil
			}
		}
	}
	return auth, claim, true
}

// ResolveCodexAccountKey returns the opaque hashed OpenAI account key
// ("openai-<8hex>") from ~/.codex/auth.json, or "" if unavailable.
func ResolveCodexAccountKey(home string) string {
	auth, claim, ok := readCodexAuthMeta(home)
	if !ok {
		return ""
	}
	var rawID string
	if auth.Tokens != nil {
		rawID = strings.TrimSpace(auth.Tokens.AccountID)
	}
	if rawID == "" {
		rawID = strings.TrimSpace(claim.AccountID)
	}
	return usage.HashAccountID("openai", rawID)
}

// DetectCodexAccount reads non-secret OpenAI/ChatGPT subscription metadata from
// ~/.codex/auth.json (including non-secret JWT payload claims only).
func DetectCodexAccount(home string) (usage.DetectedAccount, bool) {
	auth, claim, ok := readCodexAuthMeta(home)
	if !ok {
		return usage.DetectedAccount{}, false
	}
	var rawID string
	if auth.Tokens != nil {
		rawID = strings.TrimSpace(auth.Tokens.AccountID)
	}
	if rawID == "" {
		rawID = strings.TrimSpace(claim.AccountID)
	}
	key := usage.HashAccountID("openai", rawID)
	if key == "" {
		return usage.DetectedAccount{}, false
	}

	planTier, planName, billingMode, suggestedUSD := classifyCodexPlan(claim.PlanType, auth.AuthMode)
	activeStart := parseISODateYMD(claim.SubscriptionActiveStart)
	activeUntil := parseISODateYMD(claim.SubscriptionActiveUntil)
	if planTier == "free" {
		// Reverted free accounts retain historical active_start/active_until
		// dates in id_token; omit expired paid dates on an active free plan.
		activeStart = ""
		activeUntil = ""
	}
	if activeStart != "" && activeUntil != "" && activeUntil < activeStart {
		activeUntil = ""
	}
	acct := usage.DetectedAccount{
		Provider:     "openai",
		Tool:         "codex",
		AccountKey:   key,
		PlanName:     planName,
		PlanTier:     planTier,
		BillingMode:  billingMode,
		SuggestedUSD: suggestedUSD,
		ActiveStart:  activeStart,
		ActiveUntil:  activeUntil,
		Source:       "codex-auth",
	}
	if err := acct.Validate(); err != nil {
		return usage.DetectedAccount{}, false
	}
	return acct, true
}

func classifyCodexPlan(planType, authMode string) (tier, name, mode string, usd float64) {
	switch strings.ToLower(strings.TrimSpace(planType)) {
	case "pro":
		return "pro", "ChatGPT Pro", "subscription", 200
	case "plus":
		return "plus", "ChatGPT Plus", "subscription", 20
	case "go":
		return "go", "ChatGPT Go", "subscription", 8
	case "team":
		return "team", "ChatGPT Team", "subscription", 30
	case "enterprise":
		return "enterprise", "ChatGPT Enterprise", "subscription", 0
	case "edu":
		return "edu", "ChatGPT Edu", "subscription", 0
	case "free":
		return "free", "ChatGPT Free", "free", 0
	default:
		if strings.EqualFold(strings.TrimSpace(authMode), "api_key") {
			return "api", "OpenAI API", "api", 0
		}
		return "", "", "", 0
	}
}

// --- Google / Antigravity ---

type antigravityOAuthTokenMeta struct {
	IDTokenEmail string `json:"id_token_email"`
	AuthMethod   string `json:"auth_method"`
}

// DetectAntigravityAccounts discovers every Google account referenced by
// Antigravity's local OAuth token metadata and CLI auth logs under ~/.gemini.
func DetectAntigravityAccounts(home string) []usage.DetectedAccount {
	dirs := []string{
		filepath.Join(home, ".gemini", "antigravity-cli"),
		filepath.Join(home, ".gemini", "antigravity"),
		filepath.Join(home, ".gemini", "antigravity-ide"),
	}
	found := make(map[string]usage.DetectedAccount)
	record := func(key, authMethod, source string) {
		if key == "" {
			return
		}
		method := normalizeAntigravityAuthMethod(authMethod)
		planName := "Google AI"
		if method == "consumer" {
			planName = "Google AI (Consumer)"
		} else if method == "enterprise" {
			planName = "Google AI (Enterprise)"
		}
		cand := usage.DetectedAccount{
			Provider:   "google",
			Tool:       "antigravity",
			AccountKey: key,
			PlanName:   planName,
			PlanTier:   method,
			Source:     source,
		}
		if err := cand.Validate(); err != nil {
			return
		}
		if prev, ok := found[key]; ok {
			if prev.PlanTier == "" && cand.PlanTier != "" {
				found[key] = cand
			}
			return
		}
		found[key] = cand
	}

	for _, dir := range dirs {
		if data, err := readBounded(filepath.Join(dir, "antigravity-oauth-token"), maxAntigravityTokenBytes); err == nil {
			var tok antigravityOAuthTokenMeta
			if json.Unmarshal(data, &tok) == nil {
				if key := usage.HashAccountEmail("google", tok.IDTokenEmail); key != "" {
					record(key, tok.AuthMethod, "antigravity-oauth")
				}
			}
		}

		logDir := filepath.Join(dir, "log")
		entries, err := os.ReadDir(logDir)
		if err != nil {
			continue
		}
		var names []string
		for _, entry := range entries {
			if !entry.IsDir() && strings.HasPrefix(entry.Name(), "cli-") && strings.HasSuffix(entry.Name(), ".log") {
				names = append(names, entry.Name())
			}
		}
		sort.Sort(sort.Reverse(sort.StringSlice(names)))
		if len(names) > maxAntigravityLogFiles {
			names = names[:maxAntigravityLogFiles]
		}
		for _, name := range names {
			key, method, ok := parseAntigravityLogAuth(filepath.Join(logDir, name))
			if ok {
				record(key, method, "antigravity-log")
			}
		}
	}

	if len(found) == 0 {
		return nil
	}
	out := make([]usage.DetectedAccount, 0, len(found))
	for _, acct := range found {
		out = append(out, acct)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].AccountKey < out[j].AccountKey })
	return out
}

// ResolveGoogleAccountKey resolves the currently active Google/Antigravity
// opaque account key ("google-<8hex>") from local CLI logs (newest auth event)
// or OAuth token metadata. Raw email addresses never leave this function.
func ResolveGoogleAccountKey(home string) string {
	dirs := []string{
		filepath.Join(home, ".gemini", "antigravity-cli"),
		filepath.Join(home, ".gemini", "antigravity"),
		filepath.Join(home, ".gemini", "antigravity-ide"),
	}
	for _, dir := range dirs {
		logDir := filepath.Join(dir, "log")
		if entries, err := os.ReadDir(logDir); err == nil {
			var names []string
			for _, entry := range entries {
				if !entry.IsDir() && strings.HasPrefix(entry.Name(), "cli-") && strings.HasSuffix(entry.Name(), ".log") {
					names = append(names, entry.Name())
				}
			}
			sort.Sort(sort.Reverse(sort.StringSlice(names)))
			if len(names) > maxAntigravityLogFiles {
				names = names[:maxAntigravityLogFiles]
			}
			for _, name := range names {
				if key, _, ok := parseAntigravityLogAuth(filepath.Join(logDir, name)); ok && key != "" {
					return key
				}
			}
		}
		if data, err := readBounded(filepath.Join(dir, "antigravity-oauth-token"), maxAntigravityTokenBytes); err == nil {
			var tok antigravityOAuthTokenMeta
			if json.Unmarshal(data, &tok) == nil {
				if key := usage.HashAccountEmail("google", tok.IDTokenEmail); key != "" {
					return key
				}
			}
		}
	}
	return ""
}

func normalizeAntigravityAuthMethod(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "consumer":
		return "consumer"
	case "enterprise":
		return "enterprise"
	default:
		return ""
	}
}

func parseAntigravityLogAuth(path string) (string, string, bool) {
	f, err := os.Open(path)
	if err != nil {
		return "", "", false
	}
	defer f.Close()
	scanner := bufio.NewScanner(io.LimitReader(f, maxAntigravityLogBytes))
	for scanner.Scan() {
		line := scanner.Text()
		idx := strings.Index(line, "applyAuthResult:")
		if idx < 0 {
			continue
		}
		rest := line[idx:]
		emailIdx := strings.Index(rest, "email=")
		if emailIdx < 0 {
			continue
		}
		afterEmail := rest[emailIdx+len("email="):]
		methodIdx := strings.Index(afterEmail, ", authMethod=")
		if methodIdx <= 0 {
			continue
		}
		key := usage.HashAccountEmail("google", afterEmail[:methodIdx])
		if key == "" {
			continue
		}
		afterMethod := afterEmail[methodIdx+len(", authMethod="):]
		if end := strings.IndexAny(afterMethod, ", \t\r\n"); end >= 0 {
			afterMethod = afterMethod[:end]
		}
		return key, strings.TrimSpace(afterMethod), true
	}
	return "", "", false
}

// --- Mistral / Vibe ---

type vibeWhoamiEntry struct {
	StoredAtTimestamp float64           `json:"stored_at_timestamp"`
	Payload           *vibeWhoamiFields `json:"payload"`
}

type vibeWhoamiFields struct {
	CustomerID             string `json:"customer_id"`
	PlanName               string `json:"plan_name"`
	PlanType               string `json:"plan_type"`
	HasPaidVibeEntitlement bool   `json:"has_paid_vibe_entitlement"`
}

func readNewestVibeWhoami(home string) (vibeWhoamiFields, bool) {
	data, err := readBounded(filepath.Join(home, ".vibe", "whoami_cache.json"), maxVibeCacheBytes)
	if err != nil {
		return vibeWhoamiFields{}, false
	}
	var entries map[string]vibeWhoamiEntry
	if err := json.Unmarshal(data, &entries); err != nil || len(entries) == 0 {
		return vibeWhoamiFields{}, false
	}
	keys := make([]string, 0, len(entries))
	for k := range entries {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var best vibeWhoamiFields
	bestTS := -1.0
	found := false
	for _, k := range keys {
		entry := entries[k]
		if entry.Payload == nil {
			continue
		}
		if !found || entry.StoredAtTimestamp > bestTS {
			best = *entry.Payload
			bestTS = entry.StoredAtTimestamp
			found = true
		}
	}
	return best, found
}

// ResolveMistralAccountKey returns the opaque hashed Mistral account key
// ("mistral-<8hex>") from ~/.vibe/whoami_cache.json, or "" if unavailable.
func ResolveMistralAccountKey(home string) string {
	fields, ok := readNewestVibeWhoami(home)
	if !ok {
		return ""
	}
	return usage.HashAccountID("mistral", fields.CustomerID)
}

// DetectMistralVibeAccount reads non-secret Mistral Vibe plan metadata from
// ~/.vibe/whoami_cache.json.
func DetectMistralVibeAccount(home string) (usage.DetectedAccount, bool) {
	fields, ok := readNewestVibeWhoami(home)
	if !ok {
		return usage.DetectedAccount{}, false
	}
	key := usage.HashAccountID("mistral", fields.CustomerID)
	if key == "" {
		return usage.DetectedAccount{}, false
	}
	rawPlan := strings.TrimSpace(fields.PlanName)
	planTier := sanitizeTierToken(strings.ToLower(rawPlan))
	planName := "Mistral"
	if rawPlan != "" {
		planName = "Mistral " + rawPlan
	}
	billingMode := "free"
	var suggestedUSD float64
	switch planTier {
	case "pro":
		billingMode = "subscription"
		suggestedUSD = 15
	case "team":
		billingMode = "subscription"
		suggestedUSD = 25
	case "edu":
		if fields.HasPaidVibeEntitlement {
			billingMode = "subscription"
		} else {
			billingMode = "free"
		}
	case "free":
		billingMode = "free"
	default:
		if fields.HasPaidVibeEntitlement {
			billingMode = "subscription"
		}
	}
	acct := usage.DetectedAccount{
		Provider:     "mistral",
		Tool:         "vibe",
		AccountKey:   key,
		PlanName:     planName,
		PlanTier:     planTier,
		BillingMode:  billingMode,
		SuggestedUSD: suggestedUSD,
		Source:       "vibe-whoami",
	}
	if err := acct.Validate(); err != nil {
		return usage.DetectedAccount{}, false
	}
	return acct, true
}

// --- Z.ai / ZCode ---

type zcodeSettingMeta struct {
	ProviderFamilyConnectionSelections map[string]struct {
		Kind string `json:"kind"`
	} `json:"providerFamilyConnectionSelections"`
}

// DetectZCodeAccount reads non-secret Z.ai plan selection metadata from
// ~/.zcode/v2/setting.json. Never touches credentials.json.
func DetectZCodeAccount(home string) (usage.DetectedAccount, bool) {
	data, err := readBounded(filepath.Join(home, ".zcode", "v2", "setting.json"), maxZCodeSettingBytes)
	if err != nil {
		return usage.DetectedAccount{}, false
	}
	var setting zcodeSettingMeta
	if err := json.Unmarshal(data, &setting); err != nil {
		return usage.DetectedAccount{}, false
	}
	sel, ok := setting.ProviderFamilyConnectionSelections["zai"]
	if !ok {
		return usage.DetectedAccount{}, false
	}
	kind := sanitizeTierToken(strings.ToLower(strings.TrimSpace(sel.Kind)))
	if kind == "" {
		return usage.DetectedAccount{}, false
	}
	planName, billingMode, suggestedUSD := classifyZCodePlan(kind)
	acct := usage.DetectedAccount{
		Provider:     "zai",
		Tool:         "zcode",
		AccountKey:   "zai",
		PlanName:     planName,
		PlanTier:     kind,
		BillingMode:  billingMode,
		SuggestedUSD: suggestedUSD,
		Source:       "zcode-setting",
	}
	if err := acct.Validate(); err != nil {
		return usage.DetectedAccount{}, false
	}
	return acct, true
}

func classifyZCodePlan(kind string) (name, mode string, usd float64) {
	switch kind {
	case "free":
		return "Z.ai Free", "free", 0
	case "start-plan":
		return "Z.ai Start Plan", "subscription", 3
	case "lite-plan":
		return "Z.ai Lite Plan", "subscription", 3
	case "individual-coding-plan":
		return "Z.ai Coding Plan", "subscription", 6
	case "max-plan":
		return "Z.ai Max Plan", "subscription", 30
	default:
		return "Z.ai " + kind, "subscription", 0
	}
}

// --- GitHub / Copilot ---

type ghHostEntry struct {
	User  string                 `yaml:"user"`
	Users map[string]interface{} `yaml:"users"`
}

// ResolveGitHubAccountKey returns the opaque hashed GitHub account key
// ("github-<8hex>") from ~/.config/gh/hosts.yml, or "" if unavailable.
func ResolveGitHubAccountKey(home string) string {
	data, err := readBounded(filepath.Join(home, ".config", "gh", "hosts.yml"), maxGHHostsBytes)
	if err != nil {
		return ""
	}
	var hosts map[string]ghHostEntry
	if err := yaml.Unmarshal(data, &hosts); err != nil {
		return ""
	}
	entry, ok := hosts["github.com"]
	if !ok {
		return ""
	}
	user := strings.TrimSpace(entry.User)
	if user == "" && len(entry.Users) > 0 {
		users := make([]string, 0, len(entry.Users))
		for u := range entry.Users {
			if trimmed := strings.TrimSpace(u); trimmed != "" {
				users = append(users, trimmed)
			}
		}
		sort.Strings(users)
		if len(users) > 0 {
			user = users[0]
		}
	}
	return usage.HashAccountID("github", user)
}

// DetectGitHubCopilotAccount reads the active github.com username from
// ~/.config/gh/hosts.yml and hashes it into an opaque key. Never reads
// oauth_token.
func DetectGitHubCopilotAccount(home string) (usage.DetectedAccount, bool) {
	key := ResolveGitHubAccountKey(home)
	if key == "" {
		return usage.DetectedAccount{}, false
	}
	acct := usage.DetectedAccount{
		Provider:   "github",
		Tool:       "copilot-cli",
		AccountKey: key,
		PlanName:   "GitHub Copilot",
		Source:     "gh-hosts",
	}
	if err := acct.Validate(); err != nil {
		return usage.DetectedAccount{}, false
	}
	return acct, true
}

// --- OpenCode ---

type openCodeAuthEntry struct {
	Type string `json:"type"`
}

// DetectOpenCodeAccounts reads top-level provider keys and auth types ("api" /
// "oauth") from OpenCode's auth.json without ever reading secret keys/tokens.
func DetectOpenCodeAccounts(home string) []usage.DetectedAccount {
	paths := []string{
		filepath.Join(home, ".local", "share", "opencode", "auth.json"),
		filepath.Join(home, "Library", "Application Support", "opencode", "auth.json"),
	}
	seen := make(map[string]usage.DetectedAccount)
	for _, p := range paths {
		data, err := readBounded(p, maxOpenCodeAuthBytes)
		if err != nil {
			continue
		}
		var entries map[string]openCodeAuthEntry
		if err := json.Unmarshal(data, &entries); err != nil {
			continue
		}
		keys := make([]string, 0, len(entries))
		for k := range entries {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, rawKey := range keys {
			normProv := usage.NormalizeAccountProvider(rawKey)
			if normProv == "" || strings.ContainsAny(normProv, "@/\\ \t\r\n") {
				continue
			}
			authType := sanitizeTierToken(strings.ToLower(strings.TrimSpace(entries[rawKey].Type)))
			planName, billingMode, suggestedUSD := classifyOpenCodeProvider(normProv, authType)
			acct := usage.DetectedAccount{
				Provider:     normProv,
				Tool:         "opencode",
				AccountKey:   normProv,
				PlanName:     planName,
				PlanTier:     authType,
				BillingMode:  billingMode,
				SuggestedUSD: suggestedUSD,
				Source:       "opencode-auth",
			}
			if err := acct.Validate(); err != nil {
				continue
			}
			if _, exists := seen[normProv]; !exists {
				seen[normProv] = acct
			}
		}
	}
	if len(seen) == 0 {
		return nil
	}
	out := make([]usage.DetectedAccount, 0, len(seen))
	for _, acct := range seen {
		out = append(out, acct)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Provider < out[j].Provider })
	return out
}

func classifyOpenCodeProvider(provider, authType string) (name, mode string, usd float64) {
	switch provider {
	case "opencode-go":
		return "OpenCode Go", "subscription", 0
	case "nvidia":
		return "NVIDIA NIM Free", "free", 0
	default:
		if authType == "api" {
			return strings.ToUpper(provider[:1]) + provider[1:] + " API", "api", 0
		}
		return strings.ToUpper(provider[:1]) + provider[1:], "", 0
	}
}

func sanitizeTierToken(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || strings.ContainsAny(raw, "@/\\ \t\r\n") {
		return ""
	}
	return raw
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}
