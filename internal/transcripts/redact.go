// Package transcripts implements the opt-in, physically isolated chat
// transcript vault. It is deliberately separate from the telemetry store in
// internal/database: transcript bodies are never written to tokemon.db, and
// this package is only opened when a deployment explicitly enables it (see
// docs/transcripts-vault.md).
package transcripts

import "regexp"

// Redacted is the replacement text substituted for scrubbed secret material.
const Redacted = "[REDACTED]"

var (
	// PEM private key blocks (any label), across lines.
	pemPrivateKeyPattern = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?-----END [A-Z0-9 ]*PRIVATE KEY-----`)
	// "key": "value" JSON assignments for sensitive keys.
	jsonSecretPattern = regexp.MustCompile(`(?i)("(?:[^"]*(?:api[_-]?key|secret|token|password|passwd|private[_-]?key|access[_-]?key)[^"]*)"\s*:\s*)"[^"]*"`)
	// KEY=value assignments (env files, shell snippets, config dumps) whose
	// key name advertises secret material.
	envSecretPattern = regexp.MustCompile(`(?i)\b([A-Za-z0-9_]*(?:api[_-]?key|secret|token|password|passwd|private[_-]?key|access[_-]?key)[A-Za-z0-9_]*\s*=\s*)("[^"]*"|'[^']*'|[^\s,;]+)`)
	// URL query parameters carrying credentials.
	querySecretPattern = regexp.MustCompile(`(?i)([?&](?:api[_-]?key|secret|token|password|access[_-]?token)=)[^\s&]+`)
	// Authorization: Bearer <token> and bare Bearer tokens.
	bearerPattern = regexp.MustCompile(`(?i)\bBearer\s+[A-Za-z0-9._\-+/=]+`)
	// Well-known token prefixes.
	openAITokenPattern  = regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{8,}`)
	githubTokenPattern  = regexp.MustCompile(`\b(?:ghp|gho|ghu|ghs|ghr)_[A-Za-z0-9]{8,}\b`)
	githubPATPattern    = regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{8,}\b`)
	slackTokenPattern   = regexp.MustCompile(`\bxox[bpras]-[A-Za-z0-9-]{8,}\b`)
	awsAccessKeyPattern = regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`)
	jwtPattern          = regexp.MustCompile(`\beyJ[A-Za-z0-9_-]+\.eyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\b`)
)

// Redact scrubs common secret shapes from text, replacing each match with
// [REDACTED]. It is best-effort defense in depth — applied by the agent
// before upload and again by the hub before storage — not a guarantee that
// arbitrary credential material cannot appear in free text. Non-secret text
// is returned unchanged.
func Redact(text string) string {
	if text == "" {
		return text
	}
	text = pemPrivateKeyPattern.ReplaceAllString(text, Redacted)
	text = jsonSecretPattern.ReplaceAllString(text, `${1}"`+Redacted+`"`)
	text = envSecretPattern.ReplaceAllString(text, `${1}`+Redacted)
	text = querySecretPattern.ReplaceAllString(text, `${1}`+Redacted)
	text = bearerPattern.ReplaceAllString(text, "Bearer "+Redacted)
	text = openAITokenPattern.ReplaceAllString(text, Redacted)
	text = githubTokenPattern.ReplaceAllString(text, Redacted)
	text = githubPATPattern.ReplaceAllString(text, Redacted)
	text = slackTokenPattern.ReplaceAllString(text, Redacted)
	text = awsAccessKeyPattern.ReplaceAllString(text, Redacted)
	text = jwtPattern.ReplaceAllString(text, Redacted)
	return text
}
