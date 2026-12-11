package ratelimits

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/tokemon/tokemon/internal/usage"
)

func TestParseClaudeStatuslineInputVariantsAndPrivacy(t *testing.T) {
	now := time.Date(2026, 12, 8, 17, 43, 41, 0, time.UTC)

	// 1. Unix seconds + RFC3339 + object model + sensitive fields that MUST be ignored.
	payload1 := []byte(`{
		"cwd": "/Users/secret/private-repo",
		"workspace": {"current_dir": "/Users/secret/private-repo"},
		"transcript_path": "/Users/secret/.claude/projects/secret.jsonl",
		"session_id": "sess-secret-1234",
		"cost": {"total_cost_usd": 1.23},
		"context_window": {"used_percentage": 55},
		"email": "private.user@example.com",
		"model": {"id": "claude-opus-4-6", "display_name": "Opus 4.6 Secret"},
		"rate_limits": {
			"five_hour": {"used_percentage": 24.4, "resets_at": 1796766000},
			"seven_day": {"used_percentage": 41.2, "resets_at": "2026-12-12T04:00:00Z"}
		}
	}`)
	rec1, ok := ParseClaudeStatuslineInput(payload1, now)
	if !ok {
		t.Fatal("expected ParseClaudeStatuslineInput to succeed")
	}
	if rec1.Model != "claude-opus-4-6" {
		t.Fatalf("Model = %q, want claude-opus-4-6", rec1.Model)
	}
	if rec1.FiveHourPct == nil || *rec1.FiveHourPct != 24.4 {
		t.Fatalf("FiveHourPct = %v, want 24.4", rec1.FiveHourPct)
	}
	if rec1.FiveHourResetsAt == nil || *rec1.FiveHourResetsAt != 1796766000 {
		t.Fatalf("FiveHourResetsAt = %v, want 1796766000", rec1.FiveHourResetsAt)
	}
	if rec1.SevenDayPct == nil || *rec1.SevenDayPct != 41.2 {
		t.Fatalf("SevenDayPct = %v, want 41.2", rec1.SevenDayPct)
	}
	wantSevenReset := time.Date(2026, 12, 12, 4, 0, 0, 0, time.UTC).Unix()
	if rec1.SevenDayResetsAt == nil || *rec1.SevenDayResetsAt != wantSevenReset {
		t.Fatalf("SevenDayResetsAt = %v, want %d", rec1.SevenDayResetsAt, wantSevenReset)
	}
	raw1, _ := json.Marshal(rec1)
	for _, forbidden := range []string{"private-repo", "transcript_path", "sess-secret", "private.user", "@", "Opus 4.6 Secret", "total_cost_usd"} {
		if strings.Contains(string(raw1), forbidden) {
			t.Fatalf("privacy leak %q in record %s", forbidden, raw1)
		}
	}

	// 2. Unix milliseconds, float seconds, plain string model, remaining_percentage & remaining_fraction fallbacks.
	payload2 := []byte(`{
		"model": "claude-sonnet-4-6",
		"rate_limits": {
			"five_hour": {"remaining_percentage": 35.0, "resets_at": 1796766000123},
			"seven_day": {"remaining_fraction": 0.25, "resets_at": 1797200000.5}
		}
	}`)
	rec2, ok := ParseClaudeStatuslineInput(payload2, now)
	if !ok {
		t.Fatal("expected ParseClaudeStatuslineInput fallback parse to succeed")
	}
	if rec2.Model != "claude-sonnet-4-6" {
		t.Fatalf("Model = %q, want claude-sonnet-4-6", rec2.Model)
	}
	if rec2.FiveHourPct == nil || *rec2.FiveHourPct != 65.0 {
		t.Fatalf("FiveHourPct = %v, want 65.0", rec2.FiveHourPct)
	}
	if rec2.FiveHourResetsAt == nil || *rec2.FiveHourResetsAt != 1796766000 {
		t.Fatalf("FiveHourResetsAt = %v, want 1796766000", rec2.FiveHourResetsAt)
	}
	if rec2.SevenDayPct == nil || *rec2.SevenDayPct != 75.0 {
		t.Fatalf("SevenDayPct = %v, want 75.0", rec2.SevenDayPct)
	}
	if rec2.SevenDayResetsAt == nil || *rec2.SevenDayResetsAt != 1797200000 {
		t.Fatalf("SevenDayResetsAt = %v, want 1797200000", rec2.SevenDayResetsAt)
	}

	// 3. used_percent / remaining_percent aliases + clamping + sensitive model rejection.
	payload3 := []byte(`{
		"model": {"id": "sk-secret-key-should-be-dropped"},
		"rate_limits": {
			"five_hour": {"used_percent": 120.0},
			"seven_day": {"remaining_percent": 115.0}
		}
	}`)
	rec3, ok := ParseClaudeStatuslineInput(payload3, now)
	if !ok {
		t.Fatal("expected clamped parse to succeed")
	}
	if rec3.Model != "" {
		t.Fatalf("sensitive model was not sanitized: %q", rec3.Model)
	}
	if rec3.FiveHourPct == nil || *rec3.FiveHourPct != 100.0 {
		t.Fatalf("FiveHourPct = %v, want 100.0", rec3.FiveHourPct)
	}
	if rec3.SevenDayPct == nil || *rec3.SevenDayPct != 0.0 {
		t.Fatalf("SevenDayPct = %v, want 0.0", rec3.SevenDayPct)
	}

	// 4. Missing rate_limits, malformed JSON, or >512KiB payload returns false.
	for name, bad := range map[string][]byte{
		"empty":         nil,
		"malformed":     []byte(`{"rate_limits":`),
		"no-ratelimits": []byte(`{"model":{"id":"claude-opus-4-6"}}`),
		"empty-windows": []byte(`{"rate_limits":{"five_hour":{}}}`),
		"oversized":     bytes.Repeat([]byte(" "), MaxClaudeStatuslineInputBytes+1),
	} {
		if _, ok := ParseClaudeStatuslineInput(bad, now); ok {
			t.Fatalf("case %s unexpectedly succeeded", name)
		}
	}
}

func TestFormatClaudeStatusline(t *testing.T) {
	f24 := 24.4
	f41 := 40.6
	if got := FormatClaudeStatusline(ClaudeStatuslineRecord{FiveHourPct: &f24, SevenDayPct: &f41}); got != "5h 24% · 7d 41%" {
		t.Fatalf("both = %q, want %q", got, "5h 24% · 7d 41%")
	}
	if got := FormatClaudeStatusline(ClaudeStatuslineRecord{FiveHourPct: &f24}); got != "5h 24%" {
		t.Fatalf("5h only = %q, want %q", got, "5h 24%")
	}
	if got := FormatClaudeStatusline(ClaudeStatuslineRecord{SevenDayPct: &f41}); got != "7d 41%" {
		t.Fatalf("7d only = %q, want %q", got, "7d 41%")
	}
	if got := FormatClaudeStatusline(ClaudeStatuslineRecord{}); got != "" {
		t.Fatalf("neither = %q, want empty", got)
	}
}

func TestAppendClaudeStatuslineRecordDedupPermissionsAndCompaction(t *testing.T) {
	home := t.TempDir()
	spoolPath := ClaudeStatuslineLogPath(home)

	base := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	r1 := ClaudeStatuslineRecord{
		ObservedAt:       base.Format(time.RFC3339Nano),
		Model:            "claude-opus-4-6",
		FiveHourPct:      ptrFloat(10.0),
		FiveHourResetsAt: ptrInt64(1796766000),
		SevenDayPct:      ptrFloat(20.0),
		SevenDayResetsAt: ptrInt64(1797200000),
	}
	written, err := AppendClaudeStatuslineRecord(spoolPath, r1)
	if err != nil || !written {
		t.Fatalf("first append: written=%v err=%v", written, err)
	}

	if runtime.GOOS != "windows" {
		dirInfo, err := os.Stat(filepath.Dir(spoolPath))
		if err != nil {
			t.Fatal(err)
		}
		if perm := dirInfo.Mode().Perm(); perm != 0o700 {
			t.Fatalf("parent dir perm = %o, want 0700", perm)
		}
		fileInfo, err := os.Stat(spoolPath)
		if err != nil {
			t.Fatal(err)
		}
		if perm := fileInfo.Mode().Perm(); perm != 0o600 {
			t.Fatalf("spool file perm = %o, want 0600", perm)
		}
	}

	// Within 15m, <0.1% delta, resets within 120s -> deduplicated.
	dup := r1
	dup.ObservedAt = base.Add(5 * time.Minute).Format(time.RFC3339Nano)
	dup.FiveHourPct = ptrFloat(10.05)
	dup.SevenDayPct = ptrFloat(20.04)
	dup.FiveHourResetsAt = ptrInt64(1796766060)
	written, err = AppendClaudeStatuslineRecord(spoolPath, dup)
	if err != nil || written {
		t.Fatalf("expected dedup skip, got written=%v err=%v", written, err)
	}

	// >= 0.1% change -> written.
	pctChanged := dup
	pctChanged.ObservedAt = base.Add(6 * time.Minute).Format(time.RFC3339Nano)
	pctChanged.FiveHourPct = ptrFloat(10.2)
	written, err = AppendClaudeStatuslineRecord(spoolPath, pctChanged)
	if err != nil || !written {
		t.Fatalf("expected pct change write, got written=%v err=%v", written, err)
	}

	// Reset change > 120s -> written.
	resetChanged := pctChanged
	resetChanged.ObservedAt = base.Add(7 * time.Minute).Format(time.RFC3339Nano)
	resetChanged.FiveHourResetsAt = ptrInt64(1796766300)
	written, err = AppendClaudeStatuslineRecord(spoolPath, resetChanged)
	if err != nil || !written {
		t.Fatalf("expected reset change write, got written=%v err=%v", written, err)
	}

	// >= 15m heartbeat -> written.
	heartbeat := resetChanged
	heartbeat.ObservedAt = base.Add(22 * time.Minute).Format(time.RFC3339Nano)
	written, err = AppendClaudeStatuslineRecord(spoolPath, heartbeat)
	if err != nil || !written {
		t.Fatalf("expected 15m heartbeat write, got written=%v err=%v", written, err)
	}

	raw, err := os.ReadFile(spoolPath)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 4 {
		t.Fatalf("expected 4 records in spool, got %d:\n%s", len(lines), raw)
	}

	// Compaction when > 4 MiB: seed > 4 MiB then append one more record.
	compactPath := filepath.Join(home, "compact-test.jsonl")
	seedLine := `{"observed_at":"2026-12-08T12:00:00Z","model":"claude-opus-4-6","five_hour_pct":10,"seven_day_pct":20}` + "\n"
	repeats := (claudeStatuslineMaxFileBytes / len(seedLine)) + 10
	if err := os.WriteFile(compactPath, bytes.Repeat([]byte(seedLine), repeats), 0o600); err != nil {
		t.Fatal(err)
	}
	latest := ClaudeStatuslineRecord{
		ObservedAt:  base.Add(30 * time.Minute).Format(time.RFC3339Nano),
		Model:       "claude-opus-4-6",
		FiveHourPct: ptrFloat(55.0),
		SevenDayPct: ptrFloat(66.0),
	}
	written, err = AppendClaudeStatuslineRecord(compactPath, latest)
	if err != nil || !written {
		t.Fatalf("append triggering compaction failed: written=%v err=%v", written, err)
	}
	info, err := os.Stat(compactPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() > claudeStatuslineKeepBytes+1024 {
		t.Fatalf("compacted size = %d, expected <= ~%d", info.Size(), claudeStatuslineKeepBytes)
	}
	compactedBytes, err := os.ReadFile(compactPath)
	if err != nil {
		t.Fatal(err)
	}
	compactedLines := strings.Split(strings.TrimSpace(string(compactedBytes)), "\n")
	if len(compactedLines) == 0 {
		t.Fatal("compacted file is empty")
	}
	var first, last ClaudeStatuslineRecord
	if err := json.Unmarshal([]byte(compactedLines[0]), &first); err != nil {
		t.Fatalf("first compacted line not newline-aligned valid JSON: %v (%q)", err, compactedLines[0])
	}
	if err := json.Unmarshal([]byte(compactedLines[len(compactedLines)-1]), &last); err != nil {
		t.Fatalf("last compacted line invalid JSON: %v", err)
	}
	if last.FiveHourPct == nil || *last.FiveHourPct != 55.0 {
		t.Fatalf("latest record lost during compaction: %+v", last)
	}
}

func TestCollectorCollectsClaudeStatuslineAndSkipsUnchanged(t *testing.T) {
	home := t.TempDir()
	writeFile(t, filepath.Join(home, ".claude.json"), `{
		"oauthAccount": {"accountUuid": "secret-uuid", "emailAddress": "secret.user@example.com"}
	}`)

	t1 := time.Date(2026, 12, 8, 17, 0, 0, 0, time.UTC)
	rec1, ok := ParseClaudeStatuslineInput([]byte(`{
		"cwd": "/Users/secret/work",
		"transcript_path": "/Users/secret/.claude/projects/a.jsonl",
		"session_id": "secret-session",
		"model": {"id": "claude-opus-4-6"},
		"rate_limits": {
			"five_hour": {"used_percentage": 24.0, "resets_at": 1796766000},
			"seven_day": {"used_percentage": 41.0, "resets_at": "2026-12-12T04:00:00Z"}
		}
	}`), t1)
	if !ok {
		t.Fatal("parse rec1 failed")
	}
	rec2, ok := ParseClaudeStatuslineInput([]byte(`{
		"model": {"id": "claude-opus-4-6"},
		"rate_limits": {
			"five_hour": {"used_percentage": 99.5, "resets_at": 1796766000},
			"seven_day": {"used_percentage": 45.0, "resets_at": 1797134400}
		}
	}`), t1.Add(10*time.Minute))
	if !ok {
		t.Fatal("parse rec2 failed")
	}

	spoolPath := ClaudeStatuslineLogPath(home)
	if written, err := AppendClaudeStatuslineRecord(spoolPath, rec1); err != nil || !written {
		t.Fatalf("append rec1: written=%v err=%v", written, err)
	}
	if written, err := AppendClaudeStatuslineRecord(spoolPath, rec2); err != nil || !written {
		t.Fatalf("append rec2: written=%v err=%v", written, err)
	}

	c := NewCollector(home)
	samples, commit, err := c.Collect(context.Background(), "m1")
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if len(samples) != 2 {
		t.Fatalf("got %d samples, want 2: %+v", len(samples), samples)
	}

	wantAcct := usage.HashAccountID("anthropic", "secret-uuid")
	for _, s := range samples {
		if err := s.Validate(); err != nil {
			t.Fatalf("sample.Validate() failed: %v", err)
		}
		if s.Provider != "anthropic" || s.Tool != "claude-code" || s.LimitID != "claude" || s.Source != "claude-statusline" {
			t.Fatalf("unexpected sample metadata: %+v", s)
		}
		if s.AccountKey != wantAcct {
			t.Fatalf("AccountKey = %q, want %q", s.AccountKey, wantAcct)
		}
		if s.PrimaryWindowMinutes != 300 || s.SecondaryWindowMinutes != 10080 {
			t.Fatalf("unexpected window minutes: p=%d s=%d", s.PrimaryWindowMinutes, s.SecondaryWindowMinutes)
		}
	}
	if samples[0].IsHit {
		t.Fatalf("first sample should not be a hit: %+v", samples[0])
	}
	if !samples[1].IsHit || samples[1].HitWindow != "5h" {
		t.Fatalf("second sample should be 5h hit: %+v", samples[1])
	}

	raw, _ := json.Marshal(samples)
	for _, forbidden := range []string{"secret-uuid", "secret.user@example.com", "secret-session", "/Users/secret", "@"} {
		if strings.Contains(string(raw), forbidden) {
			t.Fatalf("privacy leak %q in %s", forbidden, raw)
		}
	}

	c.Commit(commit)
	again, _, err := c.Collect(context.Background(), "m1")
	if err != nil || len(again) != 0 {
		t.Fatalf("expected 0 samples after Commit, got %d, err=%v", len(again), err)
	}
}

func ptrFloat(v float64) *float64 { return &v }
func ptrInt64(v int64) *int64     { return &v }
