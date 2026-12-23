package ratelimits

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/tokemon/tokemon/internal/adapters"
	"github.com/tokemon/tokemon/internal/usage"
)

const (
	// MaxClaudeStatuslineInputBytes bounds stdin / JSON reads for Claude Code statusLine payloads.
	MaxClaudeStatuslineInputBytes = 512 << 10 // 512 KiB

	claudeStatuslineTailReadBytes = 16 << 10 // 16 KiB
	claudeStatuslineMaxFileBytes  = 4 << 20  // 4 MiB
	claudeStatuslineKeepBytes     = 2 << 20  // 2 MiB
	claudeStatuslineDedupWindow   = 15 * time.Minute
	claudeStatuslineResetSlackSec = int64(120)
	maxRateLimitResetUnix         = int64(4_102_444_800)
)

// ClaudeStatuslineRecord is a strictly metadata-only record written to the local
// Claude Code rate-limit spool (~/.local/share/tokemon/claude-ratelimits.jsonl).
type ClaudeStatuslineRecord struct {
	ObservedAt       string   `json:"observed_at"`
	Model            string   `json:"model,omitempty"`
	FiveHourPct      *float64 `json:"five_hour_pct,omitempty"`
	FiveHourResetsAt *int64   `json:"five_hour_resets_at,omitempty"`
	SevenDayPct      *float64 `json:"seven_day_pct,omitempty"`
	SevenDayResetsAt *int64   `json:"seven_day_resets_at,omitempty"`
}

// ClaudeStatuslineLogPath returns the default local spool path for captured
// Claude Code statusLine rate-limit metadata.
func ClaudeStatuslineLogPath(home string) string {
	return filepath.Join(home, ".local", "share", "tokemon", "claude-ratelimits.jsonl")
}

type claudeStatuslineInput struct {
	Model      json.RawMessage             `json:"model"`
	RateLimits *claudeStatuslineRateLimits `json:"rate_limits"`
}

type claudeStatuslineRateLimits struct {
	FiveHour *claudeStatuslineWindow `json:"five_hour"`
	SevenDay *claudeStatuslineWindow `json:"seven_day"`
}

type claudeStatuslineWindow struct {
	UsedPercentage      *float64        `json:"used_percentage"`
	UsedPercent         *float64        `json:"used_percent"`
	Utilization         *float64        `json:"utilization"` // Anthropic usage API
	RemainingPercentage *float64        `json:"remaining_percentage"`
	RemainingPercent    *float64        `json:"remaining_percent"`
	RemainingFraction   *float64        `json:"remaining_fraction"`
	ResetsAt            json.RawMessage `json:"resets_at"`
}

// ParseClaudeStatuslineInput extracts ONLY rate_limits.five_hour,
// rate_limits.seven_day, and sanitized model.id from Claude Code's statusLine
// JSON payload. All other fields (cwd, workspace, transcript_path, session_id,
// cost, context_window, etc.) are completely ignored.
func ParseClaudeStatuslineInput(raw []byte, now time.Time) (ClaudeStatuslineRecord, bool) {
	if len(raw) > MaxClaudeStatuslineInputBytes {
		return ClaudeStatuslineRecord{}, false
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return ClaudeStatuslineRecord{}, false
	}

	var in claudeStatuslineInput
	if err := json.Unmarshal(trimmed, &in); err != nil {
		return ClaudeStatuslineRecord{}, false
	}
	if in.RateLimits == nil {
		return ClaudeStatuslineRecord{}, false
	}

	record, ok := newClaudeStatuslineRecord(*in.RateLimits, now)
	record.Model = extractClaudeStatuslineModel(in.Model)
	return record, ok
}

func newClaudeStatuslineRecord(limits claudeStatuslineRateLimits, now time.Time) (ClaudeStatuslineRecord, bool) {
	fivePct, fiveReset := parseClaudeStatuslineWindow(limits.FiveHour)
	sevenPct, sevenReset := parseClaudeStatuslineWindow(limits.SevenDay)
	if fivePct == nil && sevenPct == nil {
		return ClaudeStatuslineRecord{}, false
	}

	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}

	return ClaudeStatuslineRecord{
		ObservedAt:       now.Format(time.RFC3339Nano),
		FiveHourPct:      fivePct,
		FiveHourResetsAt: fiveReset,
		SevenDayPct:      sevenPct,
		SevenDayResetsAt: sevenReset,
	}, true
}

func extractClaudeStatuslineModel(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	var plain string
	if json.Unmarshal(trimmed, &plain) == nil {
		return sanitizeClaudeStatuslineModel(plain)
	}
	var obj struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(trimmed, &obj) == nil {
		return sanitizeClaudeStatuslineModel(obj.ID)
	}
	return ""
}

func sanitizeClaudeStatuslineModel(raw string) string {
	m := strings.TrimSpace(raw)
	if m == "" || len([]rune(m)) > usage.MaxModelLength {
		return ""
	}
	if strings.ContainsAny(m, `@/\ `) {
		return ""
	}
	for _, r := range m {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			return ""
		}
	}
	lower := strings.ToLower(m)
	if strings.Contains(lower, "bearer ") ||
		containsCredPrefix(lower, "sk-") ||
		strings.Contains(lower, "ghp_") ||
		containsCredPrefix(lower, "github_pat_") ||
		(strings.HasPrefix(m, "eyJ") && strings.Count(m, ".") >= 2) {
		return ""
	}
	return m
}

func containsCredPrefix(value, prefix string) bool {
	offset := 0
	for {
		idx := strings.Index(value[offset:], prefix)
		if idx < 0 {
			return false
		}
		abs := offset + idx
		if abs == 0 {
			return true
		}
		prev, _ := utf8.DecodeLastRuneInString(value[:abs])
		if !unicode.IsLetter(prev) && !unicode.IsDigit(prev) {
			return true
		}
		offset = abs + len(prefix)
	}
}

func parseClaudeStatuslineWindow(w *claudeStatuslineWindow) (*float64, *int64) {
	if w == nil {
		return nil, nil
	}
	var pct *float64
	switch {
	case w.UsedPercentage != nil:
		v := clampPct(*w.UsedPercentage)
		pct = &v
	case w.UsedPercent != nil:
		v := clampPct(*w.UsedPercent)
		pct = &v
	case w.Utilization != nil:
		v := clampPct(*w.Utilization)
		pct = &v
	case w.RemainingPercentage != nil:
		v := clampPct(100.0 - *w.RemainingPercentage)
		pct = &v
	case w.RemainingPercent != nil:
		v := clampPct(100.0 - *w.RemainingPercent)
		pct = &v
	case w.RemainingFraction != nil:
		v := clampPct((1.0 - *w.RemainingFraction) * 100.0)
		pct = &v
	}
	if pct == nil {
		return nil, nil
	}

	return pct, parseClaudeStatuslineResetsAt(w.ResetsAt)
}

func parseClaudeStatuslineResetsAt(raw json.RawMessage) *int64 {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}

	var num float64
	if json.Unmarshal(trimmed, &num) == nil {
		if math.IsNaN(num) || math.IsInf(num, 0) || num <= 0 {
			return nil
		}
		var sec int64
		if num > 1e12 {
			sec = int64(num / 1000.0)
		} else {
			sec = int64(num)
		}
		if sec <= 0 || sec > maxRateLimitResetUnix {
			return nil
		}
		return &sec
	}

	var str string
	if json.Unmarshal(trimmed, &str) == nil {
		str = strings.TrimSpace(str)
		if str == "" {
			return nil
		}
		if t, err := time.Parse(time.RFC3339Nano, str); err == nil {
			sec := t.UTC().Unix()
			if sec > 0 && sec <= maxRateLimitResetUnix {
				return &sec
			}
		}
	}
	return nil
}

// AppendClaudeStatuslineRecord deduplicates rec against the last stored record
// in path and appends it when changed or after the 15-minute heartbeat window.
// When path grows beyond 4 MiB, it is atomically compacted to the last 2 MiB on
// a newline boundary.
func AppendClaudeStatuslineRecord(path string, rec ClaudeStatuslineRecord) (bool, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return false, errors.New("claude statusline path is required")
	}
	if rec.FiveHourPct == nil && rec.SevenDayPct == nil {
		return false, nil
	}

	rec.Model = sanitizeClaudeStatuslineModel(rec.Model)
	if rec.FiveHourPct != nil {
		v := clampPct(*rec.FiveHourPct)
		rec.FiveHourPct = &v
	}
	if rec.SevenDayPct != nil {
		v := clampPct(*rec.SevenDayPct)
		rec.SevenDayPct = &v
	}
	if strings.TrimSpace(rec.ObservedAt) == "" {
		rec.ObservedAt = time.Now().UTC().Format(time.RFC3339Nano)
	}

	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return false, err
	}

	if prev, ok := readLastClaudeStatuslineRecord(path); ok {
		if isDuplicateClaudeStatuslineRecord(prev, rec) {
			return false, nil
		}
	}

	encoded, err := json.Marshal(rec)
	if err != nil {
		return false, err
	}
	encoded = append(encoded, '\n')

	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return false, err
	}
	_, writeErr := f.Write(encoded)
	info, statErr := f.Stat()
	closeErr := f.Close()
	if writeErr != nil {
		return false, writeErr
	}
	if closeErr != nil {
		return false, closeErr
	}

	if statErr == nil && info.Size() > claudeStatuslineMaxFileBytes {
		if err := compactClaudeStatuslineFile(path, info.Size()); err != nil {
			return true, err
		}
	}
	return true, nil
}

func readLastClaudeStatuslineRecord(path string) (ClaudeStatuslineRecord, bool) {
	f, err := os.Open(path)
	if err != nil {
		return ClaudeStatuslineRecord{}, false
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil || info.Size() == 0 {
		return ClaudeStatuslineRecord{}, false
	}

	offset := info.Size() - claudeStatuslineTailReadBytes
	if offset < 0 {
		offset = 0
	}
	if offset > 0 {
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			return ClaudeStatuslineRecord{}, false
		}
	}

	buf, err := io.ReadAll(io.LimitReader(f, claudeStatuslineTailReadBytes+1))
	if err != nil || len(buf) == 0 {
		return ClaudeStatuslineRecord{}, false
	}
	if offset > 0 {
		if nl := bytes.IndexByte(buf, '\n'); nl >= 0 {
			buf = buf[nl+1:]
		} else {
			return ClaudeStatuslineRecord{}, false
		}
	}

	lines := bytes.Split(buf, []byte{'\n'})
	for i := len(lines) - 1; i >= 0; i-- {
		line := bytes.TrimSpace(lines[i])
		if len(line) == 0 {
			continue
		}
		var rec ClaudeStatuslineRecord
		if err := json.Unmarshal(line, &rec); err != nil {
			return ClaudeStatuslineRecord{}, false
		}
		return rec, true
	}
	return ClaudeStatuslineRecord{}, false
}

func isDuplicateClaudeStatuslineRecord(prev, cur ClaudeStatuslineRecord) bool {
	if !pctWithinDelta(prev.FiveHourPct, cur.FiveHourPct, 0.1) {
		return false
	}
	if !pctWithinDelta(prev.SevenDayPct, cur.SevenDayPct, 0.1) {
		return false
	}
	if !resetWithinDelta(prev.FiveHourResetsAt, cur.FiveHourResetsAt, claudeStatuslineResetSlackSec) {
		return false
	}
	if !resetWithinDelta(prev.SevenDayResetsAt, cur.SevenDayResetsAt, claudeStatuslineResetSlackSec) {
		return false
	}
	prevObs, err1 := time.Parse(time.RFC3339Nano, strings.TrimSpace(prev.ObservedAt))
	curObs, err2 := time.Parse(time.RFC3339Nano, strings.TrimSpace(cur.ObservedAt))
	if err1 != nil || err2 != nil {
		return false
	}
	elapsed := curObs.Sub(prevObs)
	return elapsed >= 0 && elapsed < claudeStatuslineDedupWindow
}

func pctWithinDelta(a, b *float64, delta float64) bool {
	if (a == nil) != (b == nil) {
		return false
	}
	if a == nil {
		return true
	}
	return math.Abs(*a-*b) < delta
}

func resetWithinDelta(a, b *int64, maxDiff int64) bool {
	if (a == nil) != (b == nil) {
		return false
	}
	if a == nil {
		return true
	}
	return absInt64Local(*a-*b) <= maxDiff
}

func compactClaudeStatuslineFile(path string, size int64) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	offset := size - claudeStatuslineKeepBytes
	if offset < 0 {
		offset = 0
	}
	if offset > 0 {
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			_ = f.Close()
			return err
		}
	}
	buf, err := io.ReadAll(io.LimitReader(f, claudeStatuslineKeepBytes+1))
	_ = f.Close()
	if err != nil {
		return err
	}
	if offset > 0 {
		if nl := bytes.IndexByte(buf, '\n'); nl >= 0 {
			buf = buf[nl+1:]
		} else {
			buf = nil
		}
	}

	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".claude-ratelimits-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if len(buf) > 0 {
		if _, err := tmp.Write(buf); err != nil {
			_ = tmp.Close()
			return err
		}
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// FormatClaudeStatusline returns compact single-line status text (for example
// "5h 24% · 7d 41%"), or "" when neither percentage is present.
func FormatClaudeStatusline(rec ClaudeStatuslineRecord) string {
	var parts []string
	if rec.FiveHourPct != nil {
		parts = append(parts, fmt.Sprintf("5h %d%%", int(math.Round(clampPct(*rec.FiveHourPct)))))
	}
	if rec.SevenDayPct != nil {
		parts = append(parts, fmt.Sprintf("7d %d%%", int(math.Round(clampPct(*rec.SevenDayPct)))))
	}
	return strings.Join(parts, " · ")
}

func (c *Collector) scanClaudeStatuslineFile(ctx context.Context, path, machineID string) []usage.RateLimitSample {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()

	reader := bufio.NewReaderSize(f, 64*1024)
	acctKey := c.accountKeys.ResolveClaudeKey(c.home)
	var out []usage.RateLimitSample

	for {
		if ctx.Err() != nil {
			break
		}
		line, readErr := adapters.ReadRecordLimit(reader, maxClaudeLineBytes)
		if len(line) == 0 && errors.Is(readErr, io.EOF) {
			break
		}
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			var rec ClaudeStatuslineRecord
			if json.Unmarshal(trimmed, &rec) == nil {
				obsAt, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(rec.ObservedAt))
				if err == nil {
					obsAt = obsAt.UTC()
					cleanModel := sanitizeClaudeStatuslineModel(rec.Model)

					var pWin, sWin int
					var pPct, sPct *float64
					var pRes, sRes *int64

					if rec.FiveHourPct != nil {
						v := clampPct(*rec.FiveHourPct)
						pPct = &v
						pWin = 300
						if rec.FiveHourResetsAt != nil && *rec.FiveHourResetsAt > 0 {
							r := normalizeEpochSec(*rec.FiveHourResetsAt)
							if r > 0 && r <= maxRateLimitResetUnix {
								pRes = &r
							}
						}
					}
					if rec.SevenDayPct != nil {
						v := clampPct(*rec.SevenDayPct)
						sPct = &v
						sWin = 10080
						if rec.SevenDayResetsAt != nil && *rec.SevenDayResetsAt > 0 {
							r := normalizeEpochSec(*rec.SevenDayResetsAt)
							if r > 0 && r <= maxRateLimitResetUnix {
								sRes = &r
							}
						}
					}

					if pPct != nil || sPct != nil {
						isHit := (pPct != nil && *pPct >= spentPercentCutoff) || (sPct != nil && *sPct >= spentPercentCutoff)
						hitWindow := ""
						if isHit {
							hitWindow = classifyCodexHitWindow(pWin, pPct, sWin, sPct)
						}
						extra := fmt.Sprintf("p=%d:%.1f:%d|s=%d:%.1f:%d|m=%s|h=%t:%s",
							pWin, derefFloat(pPct), derefInt64(pRes)/60,
							sWin, derefFloat(sPct), derefInt64(sRes)/60,
							cleanModel, isHit, hitWindow)
						sample := usage.RateLimitSample{
							SampleID:               usage.DeterministicRateLimitID(machineID, "claude-statusline", "anthropic", acctKey, "claude", obsAt.Format(time.RFC3339Nano), extra),
							ObservedAt:             obsAt,
							MachineID:              machineID,
							Provider:               "anthropic",
							AccountKey:             acctKey,
							Tool:                   "claude-code",
							Model:                  cleanModel,
							LimitID:                "claude",
							PrimaryWindowMinutes:   pWin,
							PrimaryUsedPercent:     pPct,
							PrimaryResetsAt:        pRes,
							SecondaryWindowMinutes: sWin,
							SecondaryUsedPercent:   sPct,
							SecondaryResetsAt:      sRes,
							IsHit:                  isHit,
							HitWindow:              hitWindow,
							Source:                 "claude-statusline",
						}
						if err := sample.Validate(); err == nil {
							out = append(out, sample)
						}
					}
				}
			}
		}
		if readErr != nil {
			break
		}
	}
	return out
}
