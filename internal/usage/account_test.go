package usage

import (
	"errors"
	"math"
	"testing"
)

func TestHashAccountIDAndEmail(t *testing.T) {
	// Must match existing Antigravity hash format byte-for-byte.
	got := HashAccountEmail("google", "  Alice.Example+dev@Gmail.COM ")
	want := HashAccountID("google", "alice.example+dev@gmail.com")
	if got == "" || got != want {
		t.Fatalf("HashAccountEmail=%q want %q", got, want)
	}
	if len(got) != len("google-")+8 {
		t.Fatalf("unexpected key format %q", got)
	}

	// Provider alias normalization.
	if got := HashAccountID("openai-codex", "acct-123"); got != HashAccountID("openai", "acct-123") {
		t.Fatalf("openai-codex normalization mismatch: %q", got)
	}
	if got := HashAccountID("z.ai", "u1"); got != HashAccountID("zai", "u1") {
		t.Fatalf("z.ai normalization mismatch: %q", got)
	}
	if got := HashAccountID("zhipu", "u1"); got != HashAccountID("zai", "u1") {
		t.Fatalf("zhipu normalization mismatch: %q", got)
	}

	// Corrupted or malformed emails must be rejected.
	for _, bad := range []string{
		"",
		"not-an-email",
		"alice@localhost",
		"alice@bad..domain.com",
		"alice@example.c",
		"alice@example.123",
		"alice@example.com interleaved log",
		"alice@foo@bar.com",
		"alice@/etc/passwd.com",
	} {
		if email, ok := NormalizeValidEmail(bad); ok || HashAccountEmail("google", bad) != "" {
			t.Fatalf("expected invalid email %q to fail, got %q", bad, email)
		}
	}
}

func TestDetectedAccountValidate(t *testing.T) {
	valid := DetectedAccount{
		Provider:      "anthropic",
		Tool:          "claude-code",
		AccountKey:    "anthropic-1234abcd",
		PlanName:      "Claude Pro",
		PlanTier:      "pro",
		BillingMode:   "subscription",
		SuggestedUSD:  20,
		ActiveStart:   "2026-02-13",
		ActiveUntil:   "2026-08-16",
		RateLimitTier: "default_claude_ai",
		Source:        "claude-auth",
	}
	if err := valid.Validate(); err != nil {
		t.Fatalf("expected valid DetectedAccount, got %v", err)
	}

	cases := []struct {
		name   string
		mutate func(*DetectedAccount)
		priv   bool
	}{
		{"missing provider", func(d *DetectedAccount) { d.Provider = "" }, false},
		{"missing account_key", func(d *DetectedAccount) { d.AccountKey = "" }, false},
		{"email in account_key", func(d *DetectedAccount) { d.AccountKey = "user@example.com" }, true},
		{"email in plan_name", func(d *DetectedAccount) { d.PlanName = "Plan user@example.com" }, true},
		{"unix path in source", func(d *DetectedAccount) { d.Source = "/Users/kchauhan/.claude.json" }, true},
		{"windows path in tool", func(d *DetectedAccount) { d.Tool = `C:\Users\me` }, true},
		{"api key in plan_tier", func(d *DetectedAccount) { d.PlanTier = "sk-live-secret123" }, true},
		{"jwt in account_key", func(d *DetectedAccount) { d.AccountKey = "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxIn0.sig" }, true},
		{"invalid billing mode", func(d *DetectedAccount) { d.BillingMode = "prepaid" }, false},
		{"negative usd", func(d *DetectedAccount) { d.SuggestedUSD = -1 }, false},
		{"nan usd", func(d *DetectedAccount) { d.SuggestedUSD = math.NaN() }, false},
		{"bad active_start", func(d *DetectedAccount) { d.ActiveStart = "2026/02/13" }, false},
		{"bad active_until", func(d *DetectedAccount) { d.ActiveUntil = "2026-02-30" }, false},
		{"end before start", func(d *DetectedAccount) { d.ActiveStart = "2026-09-01"; d.ActiveUntil = "2026-08-01" }, false},
		{"space in account_key", func(d *DetectedAccount) { d.AccountKey = "anthropic 1234" }, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cand := valid
			tc.mutate(&cand)
			err := cand.Validate()
			if err == nil {
				t.Fatalf("expected validation error for %s", tc.name)
			}
			if tc.priv && !errors.Is(err, ErrSensitiveContent) {
				t.Fatalf("expected ErrSensitiveContent for %s, got %v", tc.name, err)
			}
		})
	}
}

func TestAccountKeyShape(t *testing.T) {
	cases := []struct {
		provider, key string
		bare, keyed   bool
	}{
		{"openai", "openai", true, false},
		{"OpenAI", " OpenAI ", true, false},
		{"openai-codex", "openai", true, false},
		{"openai", "openai-652982ec", false, true},
		{"anthropic", "anthropic-1111aaaa", false, true},
		{"openai", "openai-", false, false},
		{"openai", "", false, false},
		{"openai", "openai-652982ec-extra", false, true},
		{"zai", "zai", true, false},
		{"opencode-go", "opencode-go", true, false},
		{"zai", "openai-652982ec", false, false},
	}
	for _, tc := range cases {
		if got := BareProviderAccountKey(tc.provider, tc.key); got != tc.bare {
			t.Fatalf("BareProviderAccountKey(%q,%q)=%v want %v", tc.provider, tc.key, got, tc.bare)
		}
		if got := KeyedAccountKey(tc.provider, tc.key); got != tc.keyed {
			t.Fatalf("KeyedAccountKey(%q,%q)=%v want %v", tc.provider, tc.key, got, tc.keyed)
		}
	}
}
