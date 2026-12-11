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
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/tokemon/tokemon/internal/adapters"
	"github.com/tokemon/tokemon/internal/usage"
)

const (
	maxAntigravityLogLineBytes = 2 << 20
	minAgyPollInterval         = 5 * time.Minute
	agyMaxHeartbeatGap         = 30 * time.Minute
	agyProbeTimeout            = 10 * time.Second
)

var (
	agyLogFilenameDateRe = regexp.MustCompile(`(\d{4})(\d{2})(\d{2})_`)
	agyGlogTimestampRe   = regexp.MustCompile(`^[IWEF](\d{2})(\d{2}) (\d{2}):(\d{2}):(\d{2})(?:\.(\d+))?`)
	agyResetClauseRe     = regexp.MustCompile(`(?i)(?:resets|refreshes)\s+in\s+([^.\r\n]+)`)
	agyCompactDurRe      = regexp.MustCompile(`(?i)(\d+)\s*(days?|d|hours?|hrs?|h|minutes?|mins?|m|seconds?|secs?|s)\b`)
)

type agyLiveState struct {
	pPct    float64
	sPct    float64
	pReset  int64
	sReset  int64
	emitted time.Time
}

type agyUsageResponse struct {
	Status  string `json:"status"`
	Command *struct {
		Name string `json:"name"`
		Data *struct {
			Groups []struct {
				Name    string `json:"name"`
				Buckets []struct {
					ID                string   `json:"id"`
					Window            string   `json:"window"`
					RemainingFraction *float64 `json:"remaining_fraction"`
					ResetTime         string   `json:"reset_time"`
				} `json:"buckets"`
			} `json:"groups"`
		} `json:"data"`
	} `json:"command"`
}

func (c *Collector) antigravityLogPaths(ctx context.Context) []string {
	var out []string
	for _, root := range []string{
		filepath.Join(c.home, ".gemini", "antigravity-cli", "log"),
		filepath.Join(c.home, ".gemini", "antigravity", "log"),
		filepath.Join(c.home, ".gemini", "antigravity-ide", "log"),
	} {
		entries, err := os.ReadDir(root)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if ctx.Err() != nil {
				break
			}
			if e.IsDir() {
				continue
			}
			name := e.Name()
			if strings.HasSuffix(name, ".log") && (strings.HasPrefix(name, "cli-") || strings.HasPrefix(name, "acp-server-")) {
				out = append(out, filepath.Join(root, name))
			}
		}
	}
	sort.Strings(out)
	return out
}

func (c *Collector) scanAntigravityLogFile(ctx context.Context, path, machineID string) []usage.RateLimitSample {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return nil
	}
	fileYear, fileMonth := agyLogStartYearMonth(filepath.Base(path), info.ModTime())
	loc := c.localLoc
	if loc == nil {
		loc = time.Local
	}

	fallbackAcct := c.accountKeys.ResolveProviderKey(c.home, "google")
	acctKey := fallbackAcct
	planType := ""

	type hitDedupKey struct {
		acct        string
		hitWindow   string
		resetBucket int64
	}
	seenHits := make(map[hitDedupKey]usage.RateLimitSample)
	reader := bufio.NewReaderSize(f, 64*1024)

	for {
		if ctx.Err() != nil {
			break
		}
		line, readErr := adapters.ReadRecordLimit(reader, maxAntigravityLogLineBytes)
		if len(line) == 0 && errors.Is(readErr, io.EOF) {
			break
		}
		if bytes.Contains(line, []byte("applyAuthResult:")) {
			if k, m, ok := parseAgyAuthLine(string(line)); ok {
				acctKey = k
				if m != "" {
					planType = m
				}
			}
		} else if isAntigravityQuotaExhaustionLine(line) {
			text := string(line)
			obsAt, ok := parseGlogTimestamp(text, fileYear, fileMonth, loc)
			if !ok {
				if readErr != nil {
					break
				}
				continue
			}
			dur, ok := parseAntigravityResetDuration(text)
			if !ok || dur <= 0 {
				if readErr != nil {
					break
				}
				continue
			}
			resetSec := obsAt.Add(dur).Unix()
			p100 := 100.0
			hitWin := "5h"
			var pWin, sWin int
			var pPct, sPct *float64
			var pRes, sRes *int64
			if dur > 5*time.Hour+5*time.Minute {
				hitWin = "weekly"
				sWin = 10080
				sPct = &p100
				sRes = &resetSec
			} else {
				pWin = 300
				pPct = &p100
				pRes = &resetSec
			}
			key := hitDedupKey{acct: acctKey, hitWindow: hitWin, resetBucket: resetSec / 120}
			extra := fmt.Sprintf("hit=%s|r=%d", hitWin, resetSec/120)
			sample := usage.RateLimitSample{
				SampleID:               usage.DeterministicRateLimitID(machineID, "antigravity-log", "google", acctKey, "gemini", obsAt.UTC().Format(time.RFC3339Nano), extra),
				ObservedAt:             obsAt.UTC(),
				MachineID:              machineID,
				Provider:               "google",
				AccountKey:             acctKey,
				Tool:                   "antigravity",
				LimitID:                "gemini",
				PlanType:               planType,
				PrimaryWindowMinutes:   pWin,
				PrimaryUsedPercent:     pPct,
				PrimaryResetsAt:        pRes,
				SecondaryWindowMinutes: sWin,
				SecondaryUsedPercent:   sPct,
				SecondaryResetsAt:      sRes,
				IsHit:                  true,
				HitWindow:              hitWin,
				Source:                 "antigravity-log",
			}
			if prev, exists := seenHits[key]; !exists || sample.ObservedAt.Before(prev.ObservedAt) {
				seenHits[key] = sample
			}
		}
		if readErr != nil {
			break
		}
	}

	if len(seenHits) == 0 {
		return nil
	}
	out := make([]usage.RateLimitSample, 0, len(seenHits))
	for _, s := range seenHits {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ObservedAt.Before(out[j].ObservedAt) })
	return out
}

func isAntigravityQuotaExhaustionLine(line []byte) bool {
	if bytes.Contains(line, []byte("llm_monitor.go")) || bytes.Contains(line, []byte("runner.go")) {
		return false
	}
	if bytes.Contains(line, []byte("MODEL_CAPACITY_EXHAUSTED")) || bytes.Contains(line, []byte("HTTP 503")) || bytes.Contains(line, []byte("code 503")) {
		return false
	}
	return bytes.Contains(line, []byte("Individual quota reached")) ||
		bytes.Contains(line, []byte("Model quota limit exceeded")) ||
		(bytes.Contains(line, []byte("RESOURCE_EXHAUSTED")) && (bytes.Contains(line, []byte("Resets in")) || bytes.Contains(line, []byte("Refreshes in")))) ||
		(bytes.Contains(line, []byte("ResourceExhausted")) && (bytes.Contains(line, []byte("Resets in")) || bytes.Contains(line, []byte("Refreshes in"))))
}

func parseAgyAuthLine(line string) (string, string, bool) {
	idx := strings.Index(line, "applyAuthResult:")
	if idx < 0 {
		return "", "", false
	}
	rest := line[idx:]
	emailIdx := strings.Index(rest, "email=")
	if emailIdx < 0 {
		return "", "", false
	}
	afterEmail := rest[emailIdx+len("email="):]
	methodIdx := strings.Index(afterEmail, ", authMethod=")
	if methodIdx <= 0 {
		return "", "", false
	}
	key := usage.HashAccountEmail("google", afterEmail[:methodIdx])
	if key == "" {
		return "", "", false
	}
	afterMethod := afterEmail[methodIdx+len(", authMethod="):]
	if end := strings.IndexAny(afterMethod, ", \t\r\n"); end >= 0 {
		afterMethod = afterMethod[:end]
	}
	method := strings.ToLower(strings.TrimSpace(afterMethod))
	if method != "consumer" && method != "enterprise" {
		method = ""
	}
	return key, method, true
}

func agyLogStartYearMonth(base string, fallback time.Time) (int, int) {
	if m := agyLogFilenameDateRe.FindStringSubmatch(base); len(m) == 4 {
		y, err1 := strconv.Atoi(m[1])
		mo, err2 := strconv.Atoi(m[2])
		if err1 == nil && err2 == nil && y >= 2020 && mo >= 1 && mo <= 12 {
			return y, mo
		}
	}
	return fallback.Year(), int(fallback.Month())
}

func parseGlogTimestamp(line string, fileYear, fileMonth int, loc *time.Location) (time.Time, bool) {
	m := agyGlogTimestampRe.FindStringSubmatch(line)
	if len(m) < 6 {
		return time.Time{}, false
	}
	mo, err1 := strconv.Atoi(m[1])
	day, err2 := strconv.Atoi(m[2])
	hr, err3 := strconv.Atoi(m[3])
	min, err4 := strconv.Atoi(m[4])
	sec, err5 := strconv.Atoi(m[5])
	if err1 != nil || err2 != nil || err3 != nil || err4 != nil || err5 != nil {
		return time.Time{}, false
	}
	year := fileYear
	if fileMonth == 12 && mo == 1 {
		year++
	}
	nsec := 0
	if len(m) >= 7 && m[6] != "" {
		frac := m[6]
		for len(frac) < 9 {
			frac += "0"
		}
		if len(frac) > 9 {
			frac = frac[:9]
		}
		nsec, _ = strconv.Atoi(frac)
	}
	return time.Date(year, time.Month(mo), day, hr, min, sec, nsec, loc), true
}

func parseAntigravityResetDuration(line string) (time.Duration, bool) {
	m := agyResetClauseRe.FindStringSubmatch(line)
	if len(m) < 2 {
		return 0, false
	}
	raw := strings.TrimSpace(m[1])
	// Trim trailing colon/extra repeated banner clause if present.
	if colonIdx := strings.IndexByte(raw, ':'); colonIdx >= 0 {
		raw = strings.TrimSpace(raw[:colonIdx])
	}
	if d, err := time.ParseDuration(raw); err == nil && d > 0 {
		return d, true
	}
	matches := agyCompactDurRe.FindAllStringSubmatch(raw, -1)
	if len(matches) == 0 {
		return 0, false
	}
	var total time.Duration
	for _, part := range matches {
		val, err := strconv.Atoi(part[1])
		if err != nil || val < 0 {
			continue
		}
		unit := strings.ToLower(part[2])
		switch {
		case strings.HasPrefix(unit, "d"):
			total += time.Duration(val) * 24 * time.Hour
		case strings.HasPrefix(unit, "h"):
			total += time.Duration(val) * time.Hour
		case strings.HasPrefix(unit, "m"):
			total += time.Duration(val) * time.Minute
		case strings.HasPrefix(unit, "s"):
			total += time.Duration(val) * time.Second
		}
	}
	return total, total > 0
}

// --- Live Antigravity CLI polling (`agy usage --json`) ---

func (c *Collector) findAgyBinary() string {
	candidates := []string{
		filepath.Join(c.home, ".local", "bin", "agy"),
		filepath.Join(c.home, ".cargo", "bin", "agy"),
		"/opt/homebrew/bin/agy",
		"/usr/local/bin/agy",
	}
	if p, err := exec.LookPath("agy"); err == nil && p != "" {
		return p
	}
	for _, p := range candidates {
		if info, err := os.Stat(p); err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
			return p
		}
	}
	return ""
}

func (c *Collector) defaultAgyProbe(ctx context.Context) ([]byte, error) {
	realHome, err := os.UserHomeDir()
	if err != nil || filepath.Clean(c.home) != filepath.Clean(realHome) {
		return nil, os.ErrNotExist
	}
	bin := c.findAgyBinary()
	if bin == "" {
		return nil, os.ErrNotExist
	}
	tctx, cancel := context.WithTimeout(ctx, agyProbeTimeout)
	defer cancel()
	cmd := exec.CommandContext(tctx, bin, "usage", "--json")
	return cmd.Output()
}

func (c *Collector) collectAntigravityLive(ctx context.Context, machineID string, now time.Time) ([]usage.RateLimitSample, map[string]agyLiveState) {
	c.mu.Lock()
	lastPoll := c.lastAgyPoll
	prevStates := make(map[string]agyLiveState, len(c.lastAgyState))
	for k, v := range c.lastAgyState {
		prevStates[k] = v
	}
	probe := c.agyProbe
	c.mu.Unlock()

	if !lastPoll.IsZero() && now.Sub(lastPoll) < minAgyPollInterval {
		return nil, nil
	}

	c.mu.Lock()
	c.lastAgyPoll = now
	c.mu.Unlock()

	if probe == nil {
		probe = c.defaultAgyProbe
	}
	raw, err := probe(ctx)
	if err != nil || len(raw) == 0 {
		return nil, nil
	}
	return c.parseAgyUsageJSON(raw, machineID, now.UTC(), prevStates)
}

func (c *Collector) parseAgyUsageJSON(raw []byte, machineID string, now time.Time, prevStates map[string]agyLiveState) ([]usage.RateLimitSample, map[string]agyLiveState) {
	// Trim any leading spinner/ANSI prefix before the JSON object.
	startIdx := bytes.IndexByte(raw, '{')
	if startIdx < 0 {
		return nil, nil
	}
	var resp agyUsageResponse
	if err := json.Unmarshal(raw[startIdx:], &resp); err != nil {
		return nil, nil
	}
	if !strings.EqualFold(resp.Status, "SUCCESS") || resp.Command == nil || resp.Command.Data == nil {
		return nil, nil
	}

	acctKey := c.accountKeys.ResolveProviderKey(c.home, "google")
	var out []usage.RateLimitSample
	nextStates := make(map[string]agyLiveState)

	for _, grp := range resp.Command.Data.Groups {
		limitID := normalizeAgyGroupLimitID(grp.Name)
		if limitID == "" {
			continue
		}
		var pWin, sWin int
		var pPct, sPct *float64
		var pRes, sRes *int64

		for _, b := range grp.Buckets {
			if b.RemainingFraction == nil {
				continue
			}
			used := clampPct((1.0 - *b.RemainingFraction) * 100.0)
			var resetPtr *int64
			if t, err := time.Parse(time.RFC3339, strings.TrimSpace(b.ResetTime)); err == nil && t.Year() > 1971 {
				sec := t.Unix()
				resetPtr = &sec
			}
			switch strings.ToLower(strings.TrimSpace(b.Window)) {
			case "5h", "five_hour", "five-hour":
				pWin = 300
				v := used
				pPct = &v
				pRes = resetPtr
			case "weekly", "7d", "week":
				sWin = 10080
				v := used
				sPct = &v
				sRes = resetPtr
			}
		}

		// Keep untouched groups (100% remaining, no or 1970 reset_time) as 0%-used
		// samples so every quota pool the account has (Gemini, Claude/GPT,
		// external agents) is visible; idle 0% windows are already excluded
		// from active-window utilization downstream.
		if pPct == nil && sPct == nil {
			continue
		}

		state := agyLiveState{
			pPct:    derefFloat(pPct),
			sPct:    derefFloat(sPct),
			pReset:  derefInt64(pRes),
			sReset:  derefInt64(sRes),
			emitted: now,
		}
		if prev, ok := prevStates[limitID]; ok {
			pResetSame := absInt64Local(state.pReset-prev.pReset) <= 120 || (state.pPct < 0.05 && prev.pPct < 0.05)
			sResetSame := absInt64Local(state.sReset-prev.sReset) <= 120 || (state.sPct < 0.05 && prev.sPct < 0.05)
			unchanged := math.Abs(state.pPct-prev.pPct) < 0.1 &&
				math.Abs(state.sPct-prev.sPct) < 0.1 &&
				pResetSame &&
				sResetSame &&
				now.Sub(prev.emitted) < agyMaxHeartbeatGap
			if unchanged {
				continue
			}
		}

		isHit := (pPct != nil && *pPct >= spentPercentCutoff) || (sPct != nil && *sPct >= spentPercentCutoff)
		hitWindow := ""
		if isHit {
			hitWindow = classifyCodexHitWindow(pWin, pPct, sWin, sPct)
		}

		extra := fmt.Sprintf("p=%d:%.2f:%d|s=%d:%.2f:%d",
			pWin, derefFloat(pPct), derefInt64(pRes)/60,
			sWin, derefFloat(sPct), derefInt64(sRes)/60)
		sample := usage.RateLimitSample{
			SampleID:               usage.DeterministicRateLimitID(machineID, "antigravity-cli", "google", acctKey, limitID, now.Truncate(time.Second).Format(time.RFC3339), extra),
			ObservedAt:             now,
			MachineID:              machineID,
			Provider:               "google",
			AccountKey:             acctKey,
			Tool:                   "antigravity",
			LimitID:                limitID,
			PrimaryWindowMinutes:   pWin,
			PrimaryUsedPercent:     pPct,
			PrimaryResetsAt:        pRes,
			SecondaryWindowMinutes: sWin,
			SecondaryUsedPercent:   sPct,
			SecondaryResetsAt:      sRes,
			IsHit:                  isHit,
			HitWindow:              hitWindow,
			Source:                 "antigravity-cli",
		}
		if err := sample.Validate(); err == nil {
			out = append(out, sample)
			nextStates[limitID] = state
		}
	}
	return out, nextStates
}

func normalizeAgyGroupLimitID(name string) string {
	low := strings.ToLower(strings.TrimSpace(name))
	if low == "" {
		return "gemini"
	}
	if strings.Contains(low, "gemini") {
		return "gemini"
	}
	if strings.Contains(low, "external") || strings.Contains(low, "agent") {
		return "antigravity-external-agents"
	}
	if strings.Contains(low, "claude") || strings.Contains(low, "gpt") {
		return "antigravity-third-party"
	}
	var b strings.Builder
	for _, r := range low {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else if r == ' ' || r == '-' || r == '_' {
			b.WriteByte('-')
		}
	}
	slug := strings.Trim(b.String(), "-")
	if slug == "" {
		return "antigravity"
	}
	if len(slug) > 48 {
		slug = slug[:48]
	}
	return slug
}

func absInt64Local(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}
