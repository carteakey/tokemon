package accounts

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tokemon/tokemon/internal/usage"
)

func makeTestJWT(t *testing.T, claims any) string {
	t.Helper()
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	payloadBytes, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	payload := base64.RawURLEncoding.EncodeToString(payloadBytes)
	return header + "." + payload + ".SUPER_SECRET_JWT_SIGNATURE_BYTES"
}

func writeFixture(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestDetectLocalAccountsAndPrivacy(t *testing.T) {
	home := t.TempDir()

	// 1. Claude Code fixture with secrets that must NEVER leak.
	claudeSecretEmail := "alice.secret@private-domain.example"
	claudeAccessTok := "sk-ant-oat01-NEVER_LEAK_CLAUDE_ACCESS"
	claudeRefreshTok := "sk-ant-ort01-NEVER_LEAK_CLAUDE_REFRESH"
	claudeUUID := "uuid-claude-acct-001"
	writeFixture(t, filepath.Join(home, ".claude.json"), `{
		"oauthAccount": {
			"accountUuid": "`+claudeUUID+`",
			"emailAddress": "`+claudeSecretEmail+`",
			"billingType": "stripe_subscription",
			"subscriptionCreatedAt": "2026-02-13T17:38:38.568816Z",
			"claudeCodeTrialEndsAt": "2026-12-20T00:00:00Z",
			"organizationType": "claude_max",
			"organizationRateLimitTier": "default_claude_max_5x",
			"displayName": "Secret Real Name"
		}
	}`)
	writeFixture(t, filepath.Join(home, ".claude", ".credentials.json"), `{
		"claudeAiOauth": {
			"accessToken": "`+claudeAccessTok+`",
			"refreshToken": "`+claudeRefreshTok+`",
			"subscriptionType": "max",
			"rateLimitTier": "default_claude_max_5x"
		}
	}`)

	// 2. Codex fixture with JWT & API key secrets.
	codexAccountID := "org-chatgpt-acct-999"
	codexAPIKey := "sk-proj-NEVER_LEAK_OPENAI_API_KEY"
	codexRefresh := "rt_NEVER_LEAK_CODEX_REFRESH"
	codexIDToken := makeTestJWT(t, map[string]any{
		"email": "codex.secret@private-domain.example",
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_account_id":                codexAccountID,
			"chatgpt_plan_type":                 "plus",
			"chatgpt_subscription_active_start": "2026-07-16T22:47:48+00:00",
			"chatgpt_subscription_active_until": "2026-08-16T22:47:48+00:00",
		},
	})
	writeFixture(t, filepath.Join(home, ".codex", "auth.json"), `{
		"auth_mode": "chatgpt",
		"OPENAI_API_KEY": "`+codexAPIKey+`",
		"tokens": {
			"account_id": "`+codexAccountID+`",
			"id_token": "`+codexIDToken+`",
			"access_token": "eyJhbGciOiJub25lIn0.e30.NEVER_LEAK_ACCESS_SIG",
			"refresh_token": "`+codexRefresh+`"
		}
	}`)

	// 3. Antigravity OAuth token + CLI log with two distinct accounts.
	agEmail1 := "personal.dev@gmail.com"
	agEmail2 := "work.dev@corp.example"
	writeFixture(t, filepath.Join(home, ".gemini", "antigravity-cli", "antigravity-oauth-token"), `{
		"id_token_email": "`+agEmail1+`",
		"auth_method": "consumer",
		"token": "ya29.NEVER_LEAK_GOOGLE_OAUTH_TOKEN"
	}`)
	writeFixture(t, filepath.Join(home, ".gemini", "antigravity-cli", "log", "cli-20261202_143625.log"),
		"I1202 14:36:25.001 100 server_oauth.go:221] applyAuthResult: email="+agEmail2+", authMethod=enterprise, quotaProject=\n"+
			"I1202 14:36:26.001 100 server_oauth.go:221] applyAuthResult: email=corrupted bad line, authMethod=consumer\n")

	// 4. Mistral Vibe whoami cache (two entries, pick newest stored_at_timestamp).
	vibeOldCust := "cust-old-mistral"
	vibeNewCust := "cust-new-mistral"
	writeFixture(t, filepath.Join(home, ".vibe", "whoami_cache.json"), `{
		"old": {
			"format": 1,
			"stored_at_timestamp": 1700000000,
			"payload": {"customer_id": "`+vibeOldCust+`", "plan_name": "FREE", "plan_type": "chat", "has_paid_vibe_entitlement": false}
		},
		"new": {
			"format": 1,
			"stored_at_timestamp": 1760000000,
			"payload": {"customer_id": "`+vibeNewCust+`", "plan_name": "EDU", "plan_type": "chat", "has_paid_vibe_entitlement": false}
		}
	}`)

	// 5. ZCode setting.json (credentials.json intentionally holds secret that is never read).
	writeFixture(t, filepath.Join(home, ".zcode", "v2", "setting.json"), `{
		"providerFamilyConnectionSelections": {
			"zai": {"kind": "individual-coding-plan"}
		}
	}`)
	writeFixture(t, filepath.Join(home, ".zcode", "v2", "credentials.json"), `{"secret": "enc:v2:os:NEVER_LEAK_ZCODE_BLOB"}`)

	// 6. GitHub CLI hosts.yml with oauth_token that must never leak.
	ghUser := "secret-gh-handle"
	ghOAuth := "gho_NEVER_LEAK_GITHUB_OAUTH"
	writeFixture(t, filepath.Join(home, ".config", "gh", "hosts.yml"), "github.com:\n  git_protocol: https\n  user: "+ghUser+"\n  oauth_token: "+ghOAuth+"\n")

	// 7. OpenCode auth.json with API keys that must never leak.
	ocKey1 := "sk-opencode-NEVER_LEAK_OC_KEY"
	ocKey2 := "nvapi-NEVER_LEAK_NVIDIA_KEY"
	writeFixture(t, filepath.Join(home, ".local", "share", "opencode", "auth.json"), `{
		"opencode-go": {"type": "api", "key": "`+ocKey1+`"},
		"nvidia": {"type": "api", "key": "`+ocKey2+`"}
	}`)

	detected := DetectLocalAccounts(home)
	if len(detected) != 9 {
		t.Fatalf("expected 9 detected accounts, got %d: %+v", len(detected), detected)
	}

	// Verify strict privacy: serialized JSON must contain ZERO secrets, emails, usernames, tokens, or paths.
	rawJSON, err := json.Marshal(detected)
	if err != nil {
		t.Fatal(err)
	}
	serialized := string(rawJSON)
	for _, forbidden := range []string{
		claudeSecretEmail, claudeAccessTok, claudeRefreshTok, claudeUUID, "Secret Real Name",
		codexAccountID, codexAPIKey, codexRefresh, "codex.secret@private-domain.example", "SUPER_SECRET_JWT_SIGNATURE_BYTES", "NEVER_LEAK_ACCESS_SIG",
		agEmail1, agEmail2, "ya29.NEVER_LEAK_GOOGLE_OAUTH_TOKEN",
		vibeOldCust, vibeNewCust,
		"NEVER_LEAK_ZCODE_BLOB",
		ghUser, ghOAuth,
		ocKey1, ocKey2,
		home, "@",
	} {
		if strings.Contains(serialized, forbidden) {
			t.Fatalf("privacy violation: serialized detected accounts leaked %q in %s", forbidden, serialized)
		}
	}

	byKey := make(map[string]usage.DetectedAccount, len(detected))
	for _, acct := range detected {
		if err := acct.Validate(); err != nil {
			t.Fatalf("detected account failed Validate(): %+v: %v", acct, err)
		}
		byKey[acct.AccountKey] = acct
	}

	// Spot check each harness detection.
	claudeKey := usage.HashAccountID("anthropic", claudeUUID)
	claudeAcct, ok := byKey[claudeKey]
	if !ok {
		t.Fatalf("missing Claude account %s in %+v", claudeKey, detected)
	}
	if claudeAcct.PlanName != "Claude Max 5x" || claudeAcct.PlanTier != "max_5x" || claudeAcct.BillingMode != "trial" || claudeAcct.SuggestedUSD != 100 || claudeAcct.ActiveStart != "2026-02-13" || claudeAcct.ActiveUntil != "2026-12-20" || claudeAcct.RateLimitTier != "default_claude_max_5x" {
		t.Fatalf("unexpected Claude metadata: %+v", claudeAcct)
	}

	codexKey := usage.HashAccountID("openai", codexAccountID)
	codexAcct, ok := byKey[codexKey]
	if !ok {
		t.Fatalf("missing Codex account %s", codexKey)
	}
	if codexAcct.PlanName != "ChatGPT Plus" || codexAcct.PlanTier != "plus" || codexAcct.BillingMode != "subscription" || codexAcct.SuggestedUSD != 20 || codexAcct.ActiveStart != "2026-07-16" || codexAcct.ActiveUntil != "2026-08-16" {
		t.Fatalf("unexpected Codex metadata: %+v", codexAcct)
	}

	agKey1 := usage.HashAccountEmail("google", agEmail1)
	agKey2 := usage.HashAccountEmail("google", agEmail2)
	if byKey[agKey1].PlanTier != "consumer" || byKey[agKey2].PlanTier != "enterprise" {
		t.Fatalf("unexpected Antigravity accounts: %+v, %+v", byKey[agKey1], byKey[agKey2])
	}

	vibeKey := usage.HashAccountID("mistral", vibeNewCust)
	if byKey[vibeKey].PlanName != "Mistral EDU" || byKey[vibeKey].BillingMode != "free" {
		t.Fatalf("unexpected Vibe account: %+v", byKey[vibeKey])
	}

	if byKey["zai"].PlanTier != "individual-coding-plan" || byKey["zai"].BillingMode != "subscription" {
		t.Fatalf("unexpected ZCode account: %+v", byKey["zai"])
	}

	ghKey := usage.HashAccountID("github", ghUser)
	if byKey[ghKey].Provider != "github" || byKey[ghKey].Tool != "copilot-cli" {
		t.Fatalf("unexpected GitHub account: %+v", byKey[ghKey])
	}

	if byKey["opencode-go"].PlanName != "OpenCode Go" || byKey["nvidia"].PlanName != "NVIDIA NIM Free" {
		t.Fatalf("unexpected OpenCode accounts: %+v, %+v", byKey["opencode-go"], byKey["nvidia"])
	}

	// Verify KeyCache resolvers match.
	cache := NewKeyCache()
	if got := cache.ResolveClaudeKey(home); got != claudeKey {
		t.Fatalf("ResolveClaudeKey=%q want %q", got, claudeKey)
	}
	if got := cache.ResolveCodexKey(home); got != codexKey {
		t.Fatalf("ResolveCodexKey=%q want %q", got, codexKey)
	}
	if got := cache.ResolveMistralKey(home); got != vibeKey {
		t.Fatalf("ResolveMistralKey=%q want %q", got, vibeKey)
	}
	if got := cache.ResolveGitHubKey(home); got != ghKey {
		t.Fatalf("ResolveGitHubKey=%q want %q", got, ghKey)
	}
	if got := cache.ResolveProviderKey(home, "openai-codex"); got != codexKey {
		t.Fatalf("ResolveProviderKey(openai-codex)=%q want %q", got, codexKey)
	}
	if got := cache.ResolveProviderKey(home, "account:zai-start-plan"); got != "zai" {
		t.Fatalf("ResolveProviderKey(zai)=%q want zai", got)
	}
}

func TestCodexFreePlanOmitsExpiredSubscriptionDates(t *testing.T) {
	home := t.TempDir()
	idToken := makeTestJWT(t, map[string]any{
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_account_id":                "free-acct-1",
			"chatgpt_plan_type":                 "free",
			"chatgpt_subscription_active_start": "2026-07-16T22:47:48+00:00",
			"chatgpt_subscription_active_until": "2026-08-16T22:47:48+00:00",
		},
	})
	writeFixture(t, filepath.Join(home, ".codex", "auth.json"), `{
		"auth_mode": "chatgpt",
		"tokens": {"account_id": "free-acct-1", "id_token": "`+idToken+`"}
	}`)
	acct, ok := DetectCodexAccount(home)
	if !ok {
		t.Fatal("expected free Codex account to be detected")
	}
	if acct.PlanTier != "free" || acct.BillingMode != "free" || acct.ActiveStart != "" || acct.ActiveUntil != "" {
		t.Fatalf("unexpected free Codex metadata: %+v", acct)
	}
}

// TestDetectLocalAccountsFoldsBareProviderHint covers the detector half of
// issue #98: OpenCode's auth.json lists providers, so an OpenAI OAuth login
// there was reported as a bare account_key "openai" even though the same
// machine already reports the keyed account from ~/.codex/auth.json.
func TestDetectLocalAccountsFoldsBareProviderHint(t *testing.T) {
	const ocSecret = "sk-NEVER_LEAK_OPENCODE_OAUTH_TOKEN"

	t.Run("bare openai folded next to the keyed codex account", func(t *testing.T) {
		home := t.TempDir()
		codexIDToken := makeTestJWT(t, map[string]any{
			"https://api.openai.com/auth": map[string]any{
				"chatgpt_account_id": "org-chatgpt-acct-777",
				"chatgpt_plan_type":  "plus",
			},
		})
		writeFixture(t, filepath.Join(home, ".codex", "auth.json"), `{
			"auth_mode": "chatgpt",
			"tokens": {
				"account_id": "org-chatgpt-acct-777",
				"id_token": "`+codexIDToken+`",
				"access_token": "eyJhbGciOiJub25lIn0.e30.NEVER_LEAK_ACCESS_SIG"
			}
		}`)
		writeFixture(t, filepath.Join(home, ".local", "share", "opencode", "auth.json"), `{
			"openai": {"type": "oauth", "access": "`+ocSecret+`"}
		}`)

		detected := DetectLocalAccounts(home)
		var openaiKeys []string
		for _, acct := range detected {
			if acct.Provider == "openai" {
				openaiKeys = append(openaiKeys, acct.AccountKey)
			}
		}
		if len(openaiKeys) != 1 {
			t.Fatalf("expected one openai account, got %v (%+v)", openaiKeys, detected)
		}
		if openaiKeys[0] == "openai" {
			t.Fatalf("bare provider-only row must be folded, got %q", openaiKeys[0])
		}
		if !strings.HasPrefix(openaiKeys[0], "openai-") {
			t.Fatalf("expected keyed openai account, got %q", openaiKeys[0])
		}
		for _, acct := range detected {
			blob, err := json.Marshal(acct)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(blob), ocSecret) {
				t.Fatalf("opencode oauth token leaked into detected account: %s", blob)
			}
		}
	})

	t.Run("bare openai preserved without a keyed sibling", func(t *testing.T) {
		home := t.TempDir()
		writeFixture(t, filepath.Join(home, ".local", "share", "opencode", "auth.json"), `{
			"openai": {"type": "oauth", "access": "`+ocSecret+`"}
		}`)

		detected := DetectLocalAccounts(home)
		if len(detected) != 1 {
			t.Fatalf("expected one detected account, got %+v", detected)
		}
		got := detected[0]
		if got.Provider != "openai" || got.AccountKey != "openai" || got.Tool != "opencode" || got.PlanName != "Openai" {
			t.Fatalf("provider-only hint row must survive intact: %+v", got)
		}
	})

	t.Run("provider-scoped rows are never folded", func(t *testing.T) {
		home := t.TempDir()
		codexIDToken := makeTestJWT(t, map[string]any{
			"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": "acct-888"},
		})
		writeFixture(t, filepath.Join(home, ".codex", "auth.json"), `{
			"auth_mode": "chatgpt",
			"tokens": {"account_id": "acct-888", "id_token": "`+codexIDToken+`"}
		}`)
		writeFixture(t, filepath.Join(home, ".local", "share", "opencode", "auth.json"), `{
			"opencode-go": {"type": "api", "key": "`+ocSecret+`"}
		}`)

		detected := DetectLocalAccounts(home)
		keys := make(map[string]string, len(detected))
		for _, acct := range detected {
			keys[acct.Provider] = acct.AccountKey
		}
		if keys["opencode-go"] != "opencode-go" {
			t.Fatalf("provider-scoped opencode-go row must survive, got %+v", detected)
		}
		if !strings.HasPrefix(keys["openai"], "openai-") {
			t.Fatalf("keyed openai account must survive, got %+v", detected)
		}
	})
}
