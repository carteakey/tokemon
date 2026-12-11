package transcripts

import (
	"strings"
	"testing"
)

func TestRedactScrubsSecretShapes(t *testing.T) {
	cases := []struct {
		name   string
		input  string
		secret string
	}{
		{"bearer", "Authorization: Bearer abc123def456ghi789", "abc123def456ghi789"},
		{"bearer bare", "token is Bearer xyz987uvw654", "xyz987uvw654"},
		{"openai key", "key sk-proj-AbCdEfGhIjKlMnOpQrStUv", "sk-proj-AbCdEfGhIjKlMnOpQrStUv"},
		{"openai short prefix", "sk-1234567890abcdef", "sk-1234567890abcdef"},
		{"github ghp", "ghp_1234567890abcdefghij", "ghp_1234567890abcdefghij"},
		{"github pat", "github_pat_11ABCDEFG0aBcDeFgHiJkL", "github_pat_11ABCDEFG0aBcDeFgHiJkL"},
		{"slack xoxb", "xoxb-123456789012-abcdefghij", "xoxb-123456789012-abcdefghij"},
		{"env api key", "OPENAI_API_KEY=supersecretvalue123", "supersecretvalue123"},
		{"env password quoted", `DB_PASSWORD="hunter2secret"`, "hunter2secret"},
		{"env secret single quoted", "MY_SECRET='s3cr3tvalue'", "s3cr3tvalue"},
		{"json password", `{"password": "p4ssw0rdvalue"}`, "p4ssw0rdvalue"},
		{"json api_key", `{"api_key":"keyvalue123456"}`, "keyvalue123456"},
		{"aws access key", "AKIAIOSFODNN7EXAMPLE", "AKIAIOSFODNN7EXAMPLE"},
		{"jwt", "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.SflKxwRJSMeKKF2QT4fwpMeJf36POk6yJV_adQssw5c", "SflKxwRJSMeKKF2QT4fwpMeJf36POk6yJV_adQssw5c"},
		{"query token", "https://example.com/?token=abc123secret&ok=1", "abc123secret"},
		{"pem block", "before\n-----BEGIN RSA PRIVATE KEY-----\nMIIEowIBAAKCAQEAsecret\n-----END RSA PRIVATE KEY-----\nafter", "MIIEowIBAAKCAQEAsecret"},
		{"pem openssh", "-----BEGIN OPENSSH PRIVATE KEY-----\nb3BlbnNzaC1rZXktdjEAAAAAsecret\n-----END OPENSSH PRIVATE KEY-----", "b3BlbnNzaC1rZXktdjEAAAAAsecret"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := Redact(tc.input)
			if strings.Contains(got, tc.secret) {
				t.Fatalf("secret %q survived redaction: %q", tc.secret, got)
			}
			if !strings.Contains(got, Redacted) {
				t.Fatalf("redaction marker missing in %q", got)
			}
		})
	}
}

func TestRedactPreservesOrdinaryText(t *testing.T) {
	input := "The quick brown fox jumps over the lazy dog. TOKEMON_DATABASE=tokemon.db is not a secret name."
	if got := Redact(input); got != input {
		t.Fatalf("ordinary text changed:\n got %q\nwant %q", got, input)
	}
	if got := Redact(""); got != "" {
		t.Fatalf("empty text = %q, want empty", got)
	}
	if got := Redact("secret words without a value are fine"); got != "secret words without a value are fine" {
		t.Fatalf("prose mentioning secret changed: %q", got)
	}
}
