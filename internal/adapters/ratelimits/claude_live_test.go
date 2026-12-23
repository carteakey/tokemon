package ratelimits

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const claudeUsageResponse = `{"five_hour":{"utilization":70.0,"resets_at":"2026-12-23T22:00:00+00:00"},"seven_day":{"utilization":75.0,"resets_at":"2026-12-24T04:00:00+00:00"},"seven_day_opus":null,"extra_usage":{"utilization":null}}`

func TestLiveClaudeLimitsAreCollectedAndKeptFresh(t *testing.T) {
	now := time.Date(2026, 12, 23, 19, 0, 0, 0, time.UTC)
	collector := NewCollector(t.TempDir())
	collector.agyProbe = func(context.Context) ([]byte, error) { return nil, nil }
	collector.nowFunc = func() time.Time { return now }
	polls := 0
	collector.claudeProbe = func(context.Context) ([]byte, error) { polls++; return []byte(claudeUsageResponse), nil }

	samples, commit, err := collector.Collect(context.Background(), "m1")
	if err != nil || len(samples) != 1 {
		t.Fatalf("samples = %+v, %v; want one", samples, err)
	}
	got := samples[0]
	if got.Provider != "anthropic" || *got.PrimaryUsedPercent != 70 || *got.SecondaryUsedPercent != 75 ||
		*got.PrimaryResetsAt != 1798063200 || got.IsHit {
		t.Fatalf("sample = %+v", got)
	}
	collector.Commit(commit)

	now = now.Add(time.Minute)
	if samples, _, _ = collector.Collect(context.Background(), "m1"); len(samples) != 0 || polls != 1 {
		t.Fatalf("after 1m: %d samples, %d polls; want no new poll", len(samples), polls)
	}
	// An unchanged reading must be repeated before the hub's 30m stale cutoff.
	latest := got.ObservedAt
	for range 29 {
		now = now.Add(time.Minute)
		samples, commit, _ = collector.Collect(context.Background(), "m1")
		collector.Commit(commit)
		for _, sample := range samples {
			latest = sample.ObservedAt
		}
		if now.Sub(latest) >= 30*time.Minute {
			t.Fatalf("reading went stale at %s", now)
		}
	}
}

func TestLiveClaudeFailureRecordsNothing(t *testing.T) {
	for name, probe := range map[string]func(context.Context) ([]byte, error){
		"error":    func(context.Context) ([]byte, error) { return nil, errors.New("status 429") },
		"no usage": func(context.Context) ([]byte, error) { return []byte(`{"five_hour":null,"seven_day":null}`), nil },
		"not json": func(context.Context) ([]byte, error) { return []byte(`<html>`), nil },
	} {
		collector := NewCollector(t.TempDir())
		collector.claudeProbe = probe
		collector.pollClaudeLimits(context.Background(), time.Now())
		if _, err := os.Stat(ClaudeStatuslineLogPath(collector.home)); err == nil {
			t.Errorf("%s: wrote a reading", name)
		}
	}
}

func TestClaudeAccessToken(t *testing.T) {
	now := time.UnixMilli(1_798_000_000_000)
	for name, tc := range map[string]struct {
		file, want string
	}{
		"valid":    {`{"claudeAiOauth":{"accessToken":"secret-value","expiresAt":1798000000001}}`, "secret-value"},
		"expired":  {`{"claudeAiOauth":{"accessToken":"secret-value","expiresAt":1798000000000}}`, ""},
		"mcp only": {`{"mcpOAuth":{}}`, ""},
	} {
		home := t.TempDir()
		if err := os.Mkdir(filepath.Join(home, ".claude"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(home, ".claude", ".credentials.json"), []byte(tc.file), 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := claudeAccessToken(home, now)
		if got != tc.want || (err == nil) != (tc.want != "") || (err != nil && strings.Contains(err.Error(), "secret-value")) {
			t.Errorf("%s: token = %q, err = %v", name, got, err)
		}
	}
}

func TestClaudeTokenIsNotForwardedOnRedirect(t *testing.T) {
	leaked := false
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { leaked = true }))
	defer other.Close()
	server := httptest.NewServer(http.RedirectHandler(other.URL, http.StatusFound))
	defer server.Close()
	_, err := fetchClaudeUsage(context.Background(), server.URL, "secret-value")
	if err == nil || leaked || strings.Contains(err.Error(), "secret-value") {
		t.Fatalf("err = %v leaked = %v", err, leaked)
	}
}
