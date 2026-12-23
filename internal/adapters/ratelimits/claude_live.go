package ratelimits

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

const (
	claudeUsageURL = "https://api.anthropic.com/api/oauth/usage"
	// With the spool's 15m dedup window, an unchanged reading is re-recorded
	// every 20m, below the hub's 30m stale cutoff.
	claudePollInterval = 10 * time.Minute
)

// EnableClaudeLimits opts in to asking Anthropic for the current 5h and 7d
// usage with Claude Code's local sign-in. The token is read again for every
// poll, is only ever sent to Anthropic, and is never refreshed here: Claude
// Code owns it.
func (c *Collector) EnableClaudeLimits() {
	c.claudeProbe = func(ctx context.Context) ([]byte, error) {
		token, err := claudeAccessToken(c.home, time.Now())
		if err != nil {
			return nil, err
		}
		return fetchClaudeUsage(ctx, claudeUsageURL, token)
	}
}

func claudeAccessToken(home string, now time.Time) (string, error) {
	raw, err := os.ReadFile(filepath.Join(home, ".claude", ".credentials.json"))
	if err != nil {
		return "", errors.New("no Claude Code credentials file")
	}
	var file struct {
		OAuth struct {
			AccessToken string `json:"accessToken"`
			ExpiresAt   int64  `json:"expiresAt"` // milliseconds
		} `json:"claudeAiOauth"`
	}
	if json.Unmarshal(raw, &file) != nil || file.OAuth.AccessToken == "" {
		return "", errors.New("no Claude subscription sign-in")
	}
	if file.OAuth.ExpiresAt <= now.UnixMilli() {
		return "", errors.New("the Claude Code sign-in expired; it renews the next time Claude Code runs")
	}
	return file.OAuth.AccessToken, nil
}

func fetchClaudeUsage(ctx context.Context, url, token string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, providerProbeTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Accept", "application/json")
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("anthropic-beta", "oauth-2025-04-20")
	request.Header.Set("User-Agent", "tokemon-agent")
	return doProviderRequest(request, MaxClaudeStatuslineInputBytes)
}

// pollClaudeLimits records a live reading in the status line spool, so both
// sources share its deduplication, upload, and retry.
func (c *Collector) pollClaudeLimits(ctx context.Context, now time.Time) {
	if c.claudeProbe == nil || (!c.lastClaudePoll.IsZero() && now.Sub(c.lastClaudePoll) < claudePollInterval) {
		return
	}
	c.lastClaudePoll = now
	raw, err := c.claudeProbe(ctx)
	if err == nil {
		var limits claudeStatuslineRateLimits
		if json.Unmarshal(raw, &limits) != nil {
			err = errors.New("unreadable response")
		} else if record, ok := newClaudeStatuslineRecord(limits, now); !ok {
			err = errors.New("response has no 5h or 7d usage")
		} else {
			_, err = AppendClaudeStatuslineRecord(ClaudeStatuslineLogPath(c.home), record)
		}
	}
	if err != nil {
		slog.Default().Warn("claude_limits_error", "error", err.Error())
	}
}
