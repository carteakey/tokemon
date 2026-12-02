package antigravity

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	maxAccountLogBytes   = 32 * 1024
	maxAccountTokenBytes = 16 * 1024
)

type accountTimelineEntry struct {
	at  time.Time
	key string
}

type accountTimeline struct {
	entries     []accountTimelineEntry
	fallbackKey string
}

type accountCacheEntry struct {
	logDirSig fileSignature
	tokenSig  fileSignature
	timeline  accountTimeline
}

// lookup returns the opaque hashed account key active at ts, or "" if unknown.
func (t accountTimeline) lookup(ts time.Time) string {
	if len(t.entries) == 0 {
		return t.fallbackKey
	}
	if ts.IsZero() {
		if t.fallbackKey != "" {
			return t.fallbackKey
		}
		return t.entries[len(t.entries)-1].key
	}
	// Find the latest entry with at <= ts.
	idx := sort.Search(len(t.entries), func(i int) bool {
		return t.entries[i].at.After(ts)
	})
	if idx > 0 {
		return t.entries[idx-1].key
	}
	// Event predates retained CLI logs: fall back to the earliest observed
	// account on this machine (or the active OAuth token account).
	if t.entries[0].key != "" {
		return t.entries[0].key
	}
	return t.fallbackKey
}

// hashGoogleAccountEmail derives a deterministic, privacy-safe opaque key
// ("google-<8hex>") from a validated email address. Raw email addresses never
// leave the adapter.
func hashGoogleAccountEmail(raw string) string {
	email, ok := normalizeValidEmail(raw)
	if !ok {
		return ""
	}
	sum := sha256.Sum256([]byte(email))
	return "google-" + hex.EncodeToString(sum[:4])
}

func normalizeValidEmail(raw string) (string, bool) {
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

func (a *Adapter) accountTimelineForSource(sourcePath string) accountTimeline {
	dataDir := filepath.Dir(filepath.Dir(sourcePath))
	if timeline := a.cachedAccountTimeline(dataDir); len(timeline.entries) > 0 || timeline.fallbackKey != "" {
		return timeline
	}
	// If conversations live under ~/.gemini/antigravity/conversations or
	// ~/.gemini/antigravity-ide/conversations without their own CLI logs,
	// check the sibling antigravity-cli directory under ~/.gemini.
	sibling := filepath.Join(filepath.Dir(dataDir), "antigravity-cli")
	if sibling != dataDir {
		return a.cachedAccountTimeline(sibling)
	}
	return accountTimeline{}
}

func (a *Adapter) cachedAccountTimeline(dataDir string) accountTimeline {
	logDir := filepath.Join(dataDir, "log")
	tokenPath := filepath.Join(dataDir, "antigravity-oauth-token")

	var logSig, tokenSig fileSignature
	if info, err := os.Stat(logDir); err == nil && info.IsDir() {
		logSig = signatureFromInfo(info)
	}
	if info, err := os.Stat(tokenPath); err == nil && !info.IsDir() {
		tokenSig = signatureFromInfo(info)
	}
	if !logSig.exists && !tokenSig.exists {
		return accountTimeline{}
	}

	a.mu.Lock()
	if a.accounts != nil {
		if cached, ok := a.accounts[dataDir]; ok && cached.logDirSig == logSig && cached.tokenSig == tokenSig {
			a.mu.Unlock()
			return cached.timeline
		}
	}
	a.mu.Unlock()

	timeline := loadAccountTimeline(logDir, tokenPath, logSig.exists, tokenSig.exists)

	a.mu.Lock()
	if a.accounts == nil {
		a.accounts = make(map[string]accountCacheEntry)
	}
	a.accounts[dataDir] = accountCacheEntry{
		logDirSig: logSig,
		tokenSig:  tokenSig,
		timeline:  timeline,
	}
	a.mu.Unlock()
	return timeline
}

func loadAccountTimeline(logDir, tokenPath string, hasLogDir, hasToken bool) accountTimeline {
	var timeline accountTimeline
	if hasToken {
		timeline.fallbackKey = accountKeyFromOAuthTokenFile(tokenPath)
	}
	if !hasLogDir {
		return timeline
	}
	entries, err := os.ReadDir(logDir)
	if err != nil {
		return timeline
	}
	var raw []accountTimelineEntry
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasPrefix(name, "cli-") || !strings.HasSuffix(name, ".log") {
			continue
		}
		fullPath := filepath.Join(logDir, name)
		key, ok := accountKeyFromCLILog(fullPath)
		if !ok {
			continue
		}
		at, ok := parseCLILogFilenameTime(name)
		if !ok {
			if info, statErr := entry.Info(); statErr == nil {
				at = info.ModTime().UTC()
			} else {
				continue
			}
		}
		raw = append(raw, accountTimelineEntry{at: at.UTC(), key: key})
	}
	if len(raw) == 0 {
		return timeline
	}
	sort.Slice(raw, func(i, j int) bool {
		if !raw[i].at.Equal(raw[j].at) {
			return raw[i].at.Before(raw[j].at)
		}
		return raw[i].key < raw[j].key
	})
	// Collapse adjacent duplicate keys so lookup stays compact.
	compact := make([]accountTimelineEntry, 0, len(raw))
	for _, item := range raw {
		if len(compact) > 0 && compact[len(compact)-1].key == item.key {
			continue
		}
		compact = append(compact, item)
	}
	timeline.entries = compact
	return timeline
}

func parseCLILogFilenameTime(name string) (time.Time, bool) {
	// Expected format: cli-20261202_143625.log (local wall-clock time).
	trimmed := strings.TrimSuffix(strings.TrimPrefix(name, "cli-"), ".log")
	if len(trimmed) < 15 {
		return time.Time{}, false
	}
	t, err := time.ParseInLocation("20060102_150405", trimmed[:15], time.Local)
	if err != nil {
		return time.Time{}, false
	}
	return t.UTC(), true
}

func accountKeyFromCLILog(path string) (string, bool) {
	f, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer f.Close()

	// Strict match: "applyAuthResult: email=<email>, authMethod=" avoids
	// corrupted interleaved lines from concurrent log writes.
	scanner := bufio.NewScanner(io.LimitReader(f, maxAccountLogBytes))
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
		if key := hashGoogleAccountEmail(afterEmail[:methodIdx]); key != "" {
			return key, true
		}
	}
	return "", false
}

func accountKeyFromOAuthTokenFile(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxAccountTokenBytes))
	if err != nil {
		return ""
	}
	var payload struct {
		IDTokenEmail string `json:"id_token_email"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return ""
	}
	return hashGoogleAccountEmail(payload.IDTokenEmail)
}
