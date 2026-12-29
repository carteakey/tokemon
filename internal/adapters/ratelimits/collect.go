// Package ratelimits reads local rate-limit metadata from supported coding
// harnesses (Codex rollout rate_limits snapshots and Claude Code synthetic
// rate_limit transcript hits), plus the opt-in live Claude limits and Mistral
// plan allowance.
//
// Strict metadata-only guardrails:
//   - Never transmits prompt content, response content, raw error banners,
//     emails, tokens, or local paths.
//   - Only emits numeric percentages, window lengths, reset timestamps,
//     hit enums, and opaque hashed account keys.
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
	"sort"
	"strings"
	"sync"
	"time"
	_ "time/tzdata"

	"github.com/klauspost/compress/zstd"
	"github.com/tokemon/tokemon/internal/adapters"
	"github.com/tokemon/tokemon/internal/adapters/accounts"
	"github.com/tokemon/tokemon/internal/usage"
)

const (
	maxCodexLineBytes  = 64 << 20
	maxClaudeLineBytes = 4 << 20
	spentPercentCutoff = 99.0
)

type fileSig struct {
	Size    int64 `json:"size"`
	ModTime int64 `json:"mod_time"`
}

// Collector incrementally scans local Codex, Claude Code, and Antigravity logs
// (plus throttled `agy usage --json` snapshots) for rate-limit telemetry,
// skipping unchanged files across ticks.
type Collector struct {
	home          string
	accountKeys   *accounts.KeyCache
	codexTimeline *accounts.Timeline
	statePath     string
	mu            sync.Mutex
	seenSigs      map[string]fileSig
	lastAgyPoll   time.Time
	lastAgyState  map[string]agyLiveState
	agyProbe      func(ctx context.Context) ([]byte, error)
	nowFunc       func() time.Time
	localLoc      *time.Location

	claudeProbe    func(ctx context.Context) ([]byte, error)
	lastClaudePoll time.Time

	mistralProbe     func(ctx context.Context) ([]byte, error)
	lastMistralPoll  time.Time
	lastMistralState map[string]mistralBudgetState
}

// CollectCommit holds incremental state produced by Collect that should be
// passed to Commit after samples are successfully uploaded.
type CollectCommit struct {
	fileSigs     map[string]fileSig
	agyState     map[string]agyLiveState
	mistralState map[string]mistralBudgetState
}

func NewCollector(home string) *Collector {
	return &Collector{
		home:             strings.TrimSpace(home),
		accountKeys:      accounts.NewKeyCache(),
		seenSigs:         make(map[string]fileSig),
		lastAgyState:     make(map[string]agyLiveState),
		lastMistralState: make(map[string]mistralBudgetState),
	}
}

// SetCodexAccountTimeline attaches an observed account-switch timeline so
// Codex rollout rate-limit samples are attributed to the account active at
// each sample's observation timestamp.
func (c *Collector) SetCodexAccountTimeline(timeline *accounts.Timeline) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.codexTimeline = timeline
	c.mu.Unlock()
}

// SetStatePath loads previously committed file signatures from path (when
// present) and persists future Commit updates atomically so agent restarts do
// not re-scan unchanged historical rollout logs.
func (c *Collector) SetStatePath(path string) error {
	if c == nil {
		return nil
	}
	trimmed := strings.TrimSpace(path)
	c.mu.Lock()
	c.statePath = trimmed
	c.mu.Unlock()
	if trimmed == "" {
		return nil
	}
	data, err := os.ReadFile(trimmed)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read ratelimits state: %w", err)
	}
	var saved map[string]fileSig
	if err := json.Unmarshal(data, &saved); err != nil {
		return fmt.Errorf("parse ratelimits state: %w", err)
	}
	c.mu.Lock()
	for k, v := range saved {
		c.seenSigs[k] = v
	}
	c.mu.Unlock()
	return nil
}

func writeSeenSigsFile(path string, sigs map[string]fileSig) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	data, err := json.Marshal(sigs)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".ratelimits-state-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

// Collect returns validated rate-limit samples from any newly discovered or
// modified Codex/Claude/Antigravity log files (and throttled live `agy usage`
// snapshots) under c.home. Unchanged files since the previous successful Collect
// call are skipped; callers should call Commit only after samples have been
// uploaded successfully.
func (c *Collector) Collect(ctx context.Context, machineID string) ([]usage.RateLimitSample, CollectCommit, error) {
	if c == nil || c.home == "" || strings.TrimSpace(machineID) == "" {
		return nil, CollectCommit{}, nil
	}
	now := time.Now().UTC()
	if c.nowFunc != nil {
		now = c.nowFunc().UTC()
	}
	c.pollClaudeLimits(ctx, now)

	var paths []struct {
		kind string
		path string
	}

	for _, root := range []string{
		filepath.Join(c.home, ".codex", "sessions"),
		filepath.Join(c.home, ".codex", "archived_sessions"),
	} {
		for _, p := range walkMatchingFiles(ctx, root, ".jsonl", ".jsonl.zst") {
			paths = append(paths, struct{ kind, path string }{"codex", p})
		}
	}
	for _, p := range walkMatchingFiles(ctx, filepath.Join(c.home, ".claude", "projects"), ".jsonl") {
		paths = append(paths, struct{ kind, path string }{"claude", p})
	}
	if statuslinePath := ClaudeStatuslineLogPath(c.home); statuslinePath != "" {
		paths = append(paths, struct{ kind, path string }{"claude-statusline", statuslinePath})
	}
	for _, p := range c.antigravityLogPaths(ctx) {
		paths = append(paths, struct{ kind, path string }{"antigravity-log", p})
	}

	c.mu.Lock()
	prevSigs := make(map[string]fileSig, len(c.seenSigs))
	for k, v := range c.seenSigs {
		prevSigs[k] = v
	}
	c.mu.Unlock()

	updatedSigs := make(map[string]fileSig)
	var all []usage.RateLimitSample
	for _, item := range paths {
		if err := ctx.Err(); err != nil {
			return nil, CollectCommit{}, err
		}
		info, err := os.Stat(item.path)
		if err != nil || info.IsDir() {
			continue
		}
		sig := fileSig{Size: info.Size(), ModTime: info.ModTime().UnixNano()}
		if prev, ok := prevSigs[item.path]; ok && prev == sig {
			continue
		}
		var samples []usage.RateLimitSample
		switch item.kind {
		case "codex":
			samples = c.scanCodexFile(ctx, item.path, machineID)
		case "claude":
			samples = c.scanClaudeFile(ctx, item.path, machineID)
		case "claude-statusline":
			samples = c.scanClaudeStatuslineFile(ctx, item.path, machineID)
		case "antigravity-log":
			samples = c.scanAntigravityLogFile(ctx, item.path, machineID)
		}
		for _, s := range samples {
			if err := s.Validate(); err == nil {
				all = append(all, s)
			}
		}
		updatedSigs[item.path] = sig
	}

	liveSamples, nextAgyState := c.collectAntigravityLive(ctx, machineID, now)
	all = append(all, liveSamples...)
	mistralSamples, nextMistralState := c.collectMistralBudget(ctx, machineID, now)
	all = append(all, mistralSamples...)

	sort.Slice(all, func(i, j int) bool {
		if !all[i].ObservedAt.Equal(all[j].ObservedAt) {
			return all[i].ObservedAt.Before(all[j].ObservedAt)
		}
		return all[i].SampleID < all[j].SampleID
	})
	return all, CollectCommit{fileSigs: updatedSigs, agyState: nextAgyState, mistralState: nextMistralState}, nil
}

// Commit marks the file signatures and live poll state scanned by a previous
// Collect call as uploaded so subsequent ticks skip unchanged files.
func (c *Collector) Commit(commit CollectCommit) {
	if c == nil {
		return
	}
	c.mu.Lock()
	for k, v := range commit.fileSigs {
		c.seenSigs[k] = v
	}
	for k, v := range commit.agyState {
		c.lastAgyState[k] = v
	}
	for k, v := range commit.mistralState {
		c.lastMistralState[k] = v
	}
	var snapshot map[string]fileSig
	statePath := c.statePath
	if statePath != "" && len(commit.fileSigs) > 0 {
		snapshot = make(map[string]fileSig, len(c.seenSigs))
		for k, v := range c.seenSigs {
			snapshot[k] = v
		}
	}
	c.mu.Unlock()
	if statePath != "" && len(snapshot) > 0 {
		_ = writeSeenSigsFile(statePath, snapshot)
	}
}

func walkMatchingFiles(ctx context.Context, root string, exts ...string) []string {
	if _, err := os.Stat(root); err != nil {
		return nil
	}
	var out []string
	_ = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || ctx.Err() != nil {
			return nil
		}
		if d.IsDir() {
			return nil
		}
		lower := strings.ToLower(d.Name())
		for _, ext := range exts {
			if strings.HasSuffix(lower, ext) {
				out = append(out, path)
				break
			}
		}
		return nil
	})
	sort.Strings(out)
	return out
}

// --- Codex rollout scanner ---

type codexEnvelope struct {
	Type      string          `json:"type"`
	Timestamp string          `json:"timestamp"`
	Payload   json.RawMessage `json:"payload"`
}

type codexSessionMeta struct {
	ModelProvider string `json:"model_provider"`
}

type codexTurnContext struct {
	Model string `json:"model"`
}

type codexEventPayload struct {
	Type       string           `json:"type"`
	Info       *codexTokenInfo  `json:"info"`
	RateLimits *codexRateLimits `json:"rate_limits"`
}

type codexTokenInfo struct {
	Model     string `json:"model"`
	ModelName string `json:"model_name"`
}

type codexRateLimits struct {
	LimitID              string           `json:"limit_id"`
	PlanType             string           `json:"plan_type"`
	Primary              *codexWindowMeta `json:"primary"`
	Secondary            *codexWindowMeta `json:"secondary"`
	RateLimitReachedType string           `json:"rate_limit_reached_type"`
}

type codexWindowMeta struct {
	UsedPercent     *float64 `json:"used_percent"`
	WindowMinutes   int      `json:"window_minutes"`
	ResetsAt        *int64   `json:"resets_at"`
	ResetsInSeconds *int64   `json:"resets_in_seconds"`
}

type codexStateKey struct {
	model        string
	pWin         int
	pPctTenths   int
	pResetBucket int64
	sWin         int
	sPctTenths   int
	sResetBucket int64
	isHit        bool
	hitWindow    string
}

type codexBucketTracker struct {
	hasKey   bool
	key      codexStateKey
	emitted  time.Time
	lastSeen *usage.RateLimitSample
}

type zstdCloser struct {
	dec  *zstd.Decoder
	file *os.File
}

func (z zstdCloser) Read(p []byte) (int, error) { return z.dec.Read(p) }
func (z zstdCloser) Close() error {
	z.dec.Close()
	return z.file.Close()
}

func openRollout(path string) (io.ReadCloser, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	if !strings.HasSuffix(strings.ToLower(path), ".jsonl.zst") {
		return f, nil
	}
	dec, err := zstd.NewReader(f, zstd.WithDecoderConcurrency(1))
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return zstdCloser{dec: dec, file: f}, nil
}

func (c *Collector) scanCodexFile(ctx context.Context, path, machineID string) []usage.RateLimitSample {
	rc, err := openRollout(path)
	if err != nil {
		return nil
	}
	defer rc.Close()

	reader := bufio.NewReaderSize(rc, 64*1024)
	provider := "openai"
	model := ""
	trackers := make(map[string]*codexBucketTracker)
	var out []usage.RateLimitSample

	flushLast := func(tr *codexBucketTracker) {
		if tr == nil || tr.lastSeen == nil {
			return
		}
		if tr.lastSeen.ObservedAt.Sub(tr.emitted) >= 30*time.Second {
			out = append(out, *tr.lastSeen)
		}
		tr.lastSeen = nil
	}

	for {
		if ctx.Err() != nil {
			break
		}
		line, readErr := adapters.ReadRecordLimit(reader, maxCodexLineBytes)
		if len(line) == 0 && errors.Is(readErr, io.EOF) {
			break
		}
		if bytes.Contains(line, []byte(`"session_meta"`)) || bytes.Contains(line, []byte(`"turn_context"`)) || bytes.Contains(line, []byte(`"rate_limits"`)) {
			var env codexEnvelope
			if json.Unmarshal(line, &env) == nil {
				switch env.Type {
				case "session_meta":
					var meta codexSessionMeta
					if json.Unmarshal(env.Payload, &meta) == nil && strings.TrimSpace(meta.ModelProvider) != "" {
						provider = usage.NormalizeAccountProvider(meta.ModelProvider)
					}
				case "turn_context":
					var tc codexTurnContext
					if json.Unmarshal(env.Payload, &tc) == nil && strings.TrimSpace(tc.Model) != "" {
						model = strings.TrimSpace(tc.Model)
					}
				case "event_msg":
					var pl codexEventPayload
					if json.Unmarshal(env.Payload, &pl) == nil && pl.Type == "token_count" && pl.RateLimits != nil {
						obsAt, err := time.Parse(time.RFC3339Nano, env.Timestamp)
						if err != nil {
							break
						}
						curModel := model
						if pl.Info != nil {
							if m := strings.TrimSpace(pl.Info.Model); m != "" {
								curModel = m
							} else if m := strings.TrimSpace(pl.Info.ModelName); m != "" {
								curModel = m
							}
						}
						sample, key, ok := c.buildCodexSample(machineID, provider, curModel, obsAt.UTC(), pl.RateLimits)
						if !ok {
							break
						}
						tr := trackers[sample.LimitID]
						if tr == nil {
							tr = &codexBucketTracker{}
							trackers[sample.LimitID] = tr
						}
						if !tr.hasKey || tr.key != key {
							flushLast(tr)
							out = append(out, sample)
							tr.hasKey = true
							tr.key = key
							tr.emitted = sample.ObservedAt
							tr.lastSeen = nil
						} else {
							cp := sample
							tr.lastSeen = &cp
						}
					}
				}
			}
		}
		if readErr != nil {
			break
		}
	}
	for _, tr := range trackers {
		flushLast(tr)
	}
	return out
}

func (c *Collector) buildCodexSample(machineID, provider, model string, obsAt time.Time, rl *codexRateLimits) (usage.RateLimitSample, codexStateKey, bool) {
	if rl == nil {
		return usage.RateLimitSample{}, codexStateKey{}, false
	}
	normProv := usage.NormalizeAccountProvider(provider)
	if normProv == "" {
		normProv = "openai"
	}
	limitID := strings.ToLower(strings.TrimSpace(rl.LimitID))
	if limitID == "" {
		limitID = "codex"
	}
	planType := strings.ToLower(strings.TrimSpace(rl.PlanType))
	cleanModel := strings.TrimSpace(model)
	if strings.ContainsAny(cleanModel, `@/\ `) {
		cleanModel = ""
	}

	var pWin, sWin int
	var pPct, sPct *float64
	var pRes, sRes *int64
	if rl.Primary != nil && rl.Primary.UsedPercent != nil {
		v := clampPct(*rl.Primary.UsedPercent)
		pPct = &v
		pWin = max(0, rl.Primary.WindowMinutes)
		if rl.Primary.ResetsAt != nil && *rl.Primary.ResetsAt > 0 {
			r := normalizeEpochSec(*rl.Primary.ResetsAt)
			pRes = &r
		} else if rl.Primary.ResetsInSeconds != nil && *rl.Primary.ResetsInSeconds > 0 {
			r := obsAt.Unix() + *rl.Primary.ResetsInSeconds
			pRes = &r
		}
	}
	if rl.Secondary != nil && rl.Secondary.UsedPercent != nil {
		v := clampPct(*rl.Secondary.UsedPercent)
		sPct = &v
		sWin = max(0, rl.Secondary.WindowMinutes)
		if rl.Secondary.ResetsAt != nil && *rl.Secondary.ResetsAt > 0 {
			r := normalizeEpochSec(*rl.Secondary.ResetsAt)
			sRes = &r
		} else if rl.Secondary.ResetsInSeconds != nil && *rl.Secondary.ResetsInSeconds > 0 {
			r := obsAt.Unix() + *rl.Secondary.ResetsInSeconds
			sRes = &r
		}
	}

	reached := strings.TrimSpace(rl.RateLimitReachedType)
	isHit := reached != "" || (pPct != nil && *pPct >= spentPercentCutoff) || (sPct != nil && *sPct >= spentPercentCutoff)
	if pPct == nil && sPct == nil && !isHit {
		return usage.RateLimitSample{}, codexStateKey{}, false
	}

	hitWindow := ""
	if isHit {
		hitWindow = classifyCodexHitWindow(pWin, pPct, sWin, sPct)
	}
	var acctKey string
	if normProv == "openai" && c.codexTimeline != nil {
		acctKey = c.codexTimeline.ResolveAt(obsAt)
	}
	if acctKey == "" {
		if normProv == "openai" && planType != "" {
			if activeTier := c.accountKeys.ResolveCodexPlanTier(c.home); activeTier != "" && activeTier != planType {
				// Pre-timeline rollout belongs to a different-tier account than
				// the currently active ~/.codex/auth.json; skip to avoid
				// misattributing historical limits across switched accounts.
				return usage.RateLimitSample{}, codexStateKey{}, false
			}
		}
		acctKey = c.accountKeys.ResolveProviderKey(c.home, normProv)
	}

	extra := fmt.Sprintf("p=%d:%.1f:%d|s=%d:%.1f:%d|m=%s|h=%t:%s",
		pWin, derefFloat(pPct), derefInt64(pRes)/60,
		sWin, derefFloat(sPct), derefInt64(sRes)/60,
		cleanModel, isHit, hitWindow)
	sample := usage.RateLimitSample{
		SampleID:               usage.DeterministicRateLimitID(machineID, "codex-rollout", normProv, acctKey, limitID, obsAt.Format(time.RFC3339Nano), extra),
		ObservedAt:             obsAt,
		MachineID:              machineID,
		Provider:               normProv,
		AccountKey:             acctKey,
		Tool:                   "codex",
		Model:                  cleanModel,
		LimitID:                limitID,
		PlanType:               planType,
		PrimaryWindowMinutes:   pWin,
		PrimaryUsedPercent:     pPct,
		PrimaryResetsAt:        pRes,
		SecondaryWindowMinutes: sWin,
		SecondaryUsedPercent:   sPct,
		SecondaryResetsAt:      sRes,
		IsHit:                  isHit,
		HitWindow:              hitWindow,
		Source:                 "codex-rollout",
	}
	key := codexStateKey{
		model:        cleanModel,
		pWin:         pWin,
		pPctTenths:   int(math.Round(derefFloat(pPct) * 10)),
		pResetBucket: derefInt64(pRes) / 60,
		sWin:         sWin,
		sPctTenths:   int(math.Round(derefFloat(sPct) * 10)),
		sResetBucket: derefInt64(sRes) / 60,
		isHit:        isHit,
		hitWindow:    hitWindow,
	}
	return sample, key, true
}

func classifyCodexHitWindow(pWin int, pPct *float64, sWin int, sPct *float64) string {
	windowLabel := func(mins int) string {
		if mins > 10200 {
			return "unknown" // e.g. the 30-day Codex window; never a weekly hit
		}
		if mins >= 10000 {
			return "weekly"
		}
		if mins > 0 {
			return "5h"
		}
		return "unknown"
	}
	if sPct != nil && *sPct >= spentPercentCutoff {
		return windowLabel(sWin)
	}
	if pPct != nil && *pPct >= spentPercentCutoff {
		return windowLabel(pWin)
	}
	if sPct != nil && (pPct == nil || *sPct > *pPct) {
		return windowLabel(sWin)
	}
	if pPct != nil {
		return windowLabel(pWin)
	}
	return "unknown"
}

// --- Claude Code synthetic rate-limit hit scanner ---

type claudeTranscriptLine struct {
	Timestamp         string `json:"timestamp"`
	IsAPIErrorMessage bool   `json:"isApiErrorMessage"`
	Error             string `json:"error"`
	IsSidechain       bool   `json:"isSidechain"`
	Entrypoint        string `json:"entrypoint"`
	Message           *struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	} `json:"message"`
}

func (c *Collector) scanClaudeFile(ctx context.Context, path, machineID string) []usage.RateLimitSample {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()

	reader := bufio.NewReaderSize(f, 64*1024)
	acctKey := c.accountKeys.ResolveClaudeKey(c.home)
	seenWindows := make(map[string]struct{})
	var out []usage.RateLimitSample

	for {
		if ctx.Err() != nil {
			break
		}
		line, readErr := adapters.ReadRecordLimit(reader, maxClaudeLineBytes)
		if len(line) == 0 && errors.Is(readErr, io.EOF) {
			break
		}
		if bytes.Contains(line, []byte(`"isApiErrorMessage"`)) && bytes.Contains(line, []byte(`"rate_limit"`)) {
			var rec claudeTranscriptLine
			if json.Unmarshal(line, &rec) == nil && rec.IsAPIErrorMessage && rec.Error == "rate_limit" && !rec.IsSidechain {
				obsAt, err := time.Parse(time.RFC3339Nano, rec.Timestamp)
				if err != nil {
					goto nextLine
				}
				obsAt = obsAt.UTC()
				banner := ""
				if rec.Message != nil {
					for _, block := range rec.Message.Content {
						if block.Type == "text" && strings.TrimSpace(block.Text) != "" {
							banner = block.Text
							break
						}
					}
				}
				hitWin, resetsAt := parseClaudeRateLimitBanner(banner, obsAt)
				dedupKey := fmt.Sprintf("%s:%d", hitWin, derefInt64(resetsAt)/60)
				if _, dup := seenWindows[dedupKey]; dup {
					goto nextLine
				}
				seenWindows[dedupKey] = struct{}{}

				tool := "claude-code"
				if strings.EqualFold(strings.TrimSpace(rec.Entrypoint), "claude-desktop") {
					tool = "claude-desktop"
				}
				pct100 := 100.0
				sample := usage.RateLimitSample{
					SampleID:   usage.DeterministicRateLimitID(machineID, "claude-transcript", "anthropic", acctKey, "claude", obsAt.Format(time.RFC3339Nano), dedupKey),
					ObservedAt: obsAt,
					MachineID:  machineID,
					Provider:   "anthropic",
					AccountKey: acctKey,
					Tool:       tool,
					LimitID:    "claude",
					IsHit:      true,
					HitWindow:  hitWin,
					Source:     "claude-transcript",
				}
				switch hitWin {
				case "weekly":
					sample.SecondaryWindowMinutes = 10080
					sample.SecondaryUsedPercent = &pct100
					sample.SecondaryResetsAt = resetsAt
				case "5h":
					sample.PrimaryWindowMinutes = 300
					sample.PrimaryUsedPercent = &pct100
					sample.PrimaryResetsAt = resetsAt
				}
				out = append(out, sample)
			}
		}
	nextLine:
		if readErr != nil {
			break
		}
	}
	return out
}

// parseClaudeRateLimitBanner extracts ONLY the window enum ("5h", "weekly",
// "unknown") and parsed reset Unix timestamp from Claude Code's synthetic
// limit message. The banner text itself is immediately discarded.
func parseClaudeRateLimitBanner(banner string, observedAt time.Time) (hitWindow string, resetsAt *int64) {
	lower := strings.ToLower(banner)
	switch {
	case strings.Contains(lower, "weekly limit"):
		hitWindow = "weekly"
	case strings.Contains(lower, "5-hour limit") || strings.Contains(lower, "5h limit") || strings.Contains(lower, "session limit"):
		hitWindow = "5h"
	default:
		hitWindow = "unknown"
	}

	resetsIdx := strings.Index(lower, "resets ")
	if resetsIdx < 0 {
		return hitWindow, nil
	}
	clause := strings.TrimSpace(banner[resetsIdx+len("resets "):])
	// Trim trailing line or punctuation.
	if nl := strings.IndexAny(clause, "\r\n"); nl >= 0 {
		clause = strings.TrimSpace(clause[:nl])
	}

	loc := time.Local
	if openParen := strings.LastIndexByte(clause, '('); openParen >= 0 {
		if closeParen := strings.LastIndexByte(clause, ')'); closeParen > openParen {
			tzName := strings.TrimSpace(clause[openParen+1 : closeParen])
			if loaded, err := time.LoadLocation(tzName); err == nil {
				loc = loaded
			}
			clause = strings.TrimSpace(clause[:openParen])
		}
	}
	clause = strings.TrimRight(clause, ". ")
	if clause == "" {
		return hitWindow, nil
	}

	obsLocal := observedAt.In(loc)

	// 1. Time-only forms: "10:40pm", "4pm", "11pm", "15:04"
	for _, layout := range []string{"3:04pm", "3pm", "3:04 pm", "3 pm", "15:04"} {
		if parsed, err := time.ParseInLocation(layout, strings.ToLower(clause), loc); err == nil {
			candidate := time.Date(obsLocal.Year(), obsLocal.Month(), obsLocal.Day(), parsed.Hour(), parsed.Minute(), 0, 0, loc)
			if !candidate.After(obsLocal.Add(-2 * time.Minute)) {
				candidate = candidate.AddDate(0, 0, 1)
			}
			ts := candidate.UTC().Unix()
			return hitWindow, &ts
		}
	}

	// 2. Month + day + time forms: "Dec 2, 11pm", "Nov 18 at 11pm", "Dec 2, 11:30pm"
	normalized := strings.ReplaceAll(strings.ToLower(clause), " at ", " ")
	normalized = strings.ReplaceAll(normalized, ",", "")
	normalized = strings.Join(strings.Fields(normalized), " ")
	for _, layout := range []string{"Jan 2 3:04pm", "Jan 2 3pm", "Jan 2 15:04", "January 2 3:04pm", "January 2 3pm"} {
		if parsed, err := time.ParseInLocation(layout, normalized, loc); err == nil {
			candidate := time.Date(obsLocal.Year(), parsed.Month(), parsed.Day(), parsed.Hour(), parsed.Minute(), 0, 0, loc)
			if candidate.Before(obsLocal.Add(-12 * time.Hour)) {
				candidate = candidate.AddDate(1, 0, 0)
			}
			ts := candidate.UTC().Unix()
			return hitWindow, &ts
		}
	}

	return hitWindow, nil
}

func clampPct(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0
	}
	if v > 100 {
		return 100
	}
	return v
}

func normalizeEpochSec(raw int64) int64 {
	if raw > 1_000_000_000_000 {
		return raw / 1000
	}
	return raw
}

func derefFloat(p *float64) float64 {
	if p == nil {
		return -1
	}
	return *p
}

func derefInt64(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}
