package ratelimits

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestCollectCodexAndClaudeRateLimitsPrivacyAndIncrementalSkip(t *testing.T) {
	home := t.TempDir()
	// Account configs with secrets that must NEVER appear in samples.
	writeFile(t, filepath.Join(home, ".codex", "auth.json"), `{
		"auth_mode": "chatgpt",
		"tokens": {"account_id": "secret-codex-org-1", "refresh_token": "rt_NEVER_LEAK"}
	}`)
	writeFile(t, filepath.Join(home, ".claude.json"), `{
		"oauthAccount": {"accountUuid": "secret-claude-uuid-1", "emailAddress": "secret.user@example.com"}
	}`)

	// Codex rollout with 5h + 7d progression, model switch, and 100% hit.
	codexLines := strings.Join([]string{
		`{"type":"session_meta","timestamp":"2026-11-20T10:00:00Z","payload":{"id":"s1","model_provider":"openai"}}`,
		`{"type":"turn_context","timestamp":"2026-11-20T10:00:01Z","payload":{"model":"gpt-6.1-sol"}}`,
		`{"type":"event_msg","timestamp":"2026-11-20T10:01:00Z","payload":{"type":"token_count","rate_limits":{"limit_id":"codex","plan_type":"plus","primary":{"used_percent":10,"window_minutes":300,"resets_at":1795186800},"secondary":{"used_percent":20,"window_minutes":10080,"resets_at":1795705200}}}}`,
		`{"type":"event_msg","timestamp":"2026-11-20T10:01:05Z","payload":{"type":"token_count","rate_limits":{"limit_id":"codex","plan_type":"plus","primary":{"used_percent":10,"window_minutes":300,"resets_at":1795186800},"secondary":{"used_percent":20,"window_minutes":10080,"resets_at":1795705200}}}}`,
		`{"type":"event_msg","timestamp":"2026-11-20T10:30:00Z","payload":{"type":"token_count","rate_limits":{"limit_id":"codex","plan_type":"plus","primary":{"used_percent":100,"window_minutes":300,"resets_at":1795186800},"secondary":{"used_percent":35,"window_minutes":10080,"resets_at":1795705200}}}}`,
	}, "\n") + "\n"
	writeFile(t, filepath.Join(home, ".codex", "sessions", "2026", "11", "20", "rollout-1.jsonl"), codexLines)

	// Claude transcript with 5h hit (repeated twice -> deduped), sidechain hit (ignored), and weekly hit.
	claudeLines := strings.Join([]string{
		`{"type":"assistant","timestamp":"2026-11-28T16:03:30Z","isApiErrorMessage":true,"error":"rate_limit","isSidechain":false,"message":{"model":"<synthetic>","content":[{"type":"text","text":"You've hit your 5-hour limit · resets 1:30pm (America/Toronto)"}]}}`,
		`{"type":"assistant","timestamp":"2026-11-28T16:03:38Z","isApiErrorMessage":true,"error":"rate_limit","isSidechain":false,"message":{"model":"<synthetic>","content":[{"type":"text","text":"You've hit your 5-hour limit · resets 1:30pm (America/Toronto)"}]}}`,
		`{"type":"assistant","timestamp":"2026-11-28T16:03:39Z","isApiErrorMessage":true,"error":"rate_limit","isSidechain":true,"message":{"model":"<synthetic>","content":[{"type":"text","text":"You've hit your 5-hour limit · resets 1:30pm (America/Toronto)"}]}}`,
		`{"type":"assistant","timestamp":"2026-11-26T00:57:10Z","isApiErrorMessage":true,"error":"rate_limit","isSidechain":false,"message":{"model":"<synthetic>","content":[{"type":"text","text":"You've hit your weekly limit · resets Dec 2, 11pm (America/Toronto)"}]}}`,
	}, "\n") + "\n"
	writeFile(t, filepath.Join(home, ".claude", "projects", "-tmp-demo", "sess.jsonl"), claudeLines)

	collector := NewCollector(home)
	samples, sigs, err := collector.Collect(context.Background(), "m1")
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if len(samples) != 4 {
		t.Fatalf("expected 4 samples (2 Codex + 2 Claude), got %d: %+v", len(samples), samples)
	}

	rawJSON, _ := json.Marshal(samples)
	serialized := string(rawJSON)
	for _, forbidden := range []string{
		"secret-codex-org-1", "rt_NEVER_LEAK", "secret-claude-uuid-1", "secret.user@example.com",
		"You've hit your", "America/Toronto", home, "@",
	} {
		if strings.Contains(serialized, forbidden) {
			t.Fatalf("privacy leak: %q appeared in %s", forbidden, serialized)
		}
	}

	// Verify Codex hit + Claude 5h & weekly reset timestamps parsed accurately.
	var codexHits, claude5h, claudeWeekly int
	for _, s := range samples {
		if s.Provider == "openai" && s.IsHit && s.HitWindow == "5h" && s.Model == "gpt-6.1-sol" {
			codexHits++
		}
		if s.Provider == "anthropic" && s.IsHit && s.HitWindow == "5h" {
			claude5h++
			if s.PrimaryResetsAt == nil {
				t.Fatalf("expected Claude 5h PrimaryResetsAt parsed: %+v", s)
			}
			// 2026-11-28 16:03:30 UTC is 11:03:30 EST; resets 1:30pm EST = 18:30:00 UTC.
			want := time.Date(2026, 11, 28, 18, 30, 0, 0, time.UTC).Unix()
			if *s.PrimaryResetsAt != want {
				t.Fatalf("Claude 5h resets_at = %d (%s), want %d (%s)", *s.PrimaryResetsAt, time.Unix(*s.PrimaryResetsAt, 0).UTC(), want, time.Unix(want, 0).UTC())
			}
		}
		if s.Provider == "anthropic" && s.IsHit && s.HitWindow == "weekly" {
			claudeWeekly++
			if s.SecondaryResetsAt == nil {
				t.Fatalf("expected Claude weekly SecondaryResetsAt parsed: %+v", s)
			}
			// Dec 2, 11pm EST = 2026-12-03 04:00:00 UTC.
			want := time.Date(2026, 12, 3, 4, 0, 0, 0, time.UTC).Unix()
			if *s.SecondaryResetsAt != want {
				t.Fatalf("Claude weekly resets_at = %d (%s), want %d", *s.SecondaryResetsAt, time.Unix(*s.SecondaryResetsAt, 0).UTC(), want)
			}
		}
	}
	if codexHits != 1 || claude5h != 1 || claudeWeekly != 1 {
		t.Fatalf("unexpected hit counts: codex=%d claude5h=%d claudeWeekly=%d", codexHits, claude5h, claudeWeekly)
	}

	// After Commit, unchanged files yield 0 samples.
	collector.Commit(sigs)
	again, _, err := collector.Collect(context.Background(), "m1")
	if err != nil || len(again) != 0 {
		t.Fatalf("expected 0 samples after Commit, got %d, err=%v", len(again), err)
	}
}

func TestCollectCodexLegacyResetsInSeconds(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, ".codex", "sessions", "2025", "10", "13")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	content := `{"timestamp":"2025-10-13T23:31:15Z","type":"event_msg","payload":{"type":"token_count","info":null,"rate_limits":{"primary":{"used_percent":6.0,"window_minutes":299,"resets_in_seconds":15000},"secondary":{"used_percent":56.0,"window_minutes":10079,"resets_in_seconds":365400}}}}` + "\n"
	if err := os.WriteFile(filepath.Join(dir, "rollout-2025-10-13.jsonl"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	c := NewCollector(home)
	samples, _, err := c.Collect(context.Background(), "fx505")
	if err != nil {
		t.Fatal(err)
	}
	if len(samples) != 1 {
		t.Fatalf("got %d samples, want 1", len(samples))
	}
	obs := time.Date(2025, 10, 13, 23, 31, 15, 0, time.UTC).Unix()
	if samples[0].PrimaryResetsAt == nil || *samples[0].PrimaryResetsAt != obs+15000 {
		t.Fatalf("PrimaryResetsAt = %v, want %d", samples[0].PrimaryResetsAt, obs+15000)
	}
	if samples[0].SecondaryResetsAt == nil || *samples[0].SecondaryResetsAt != obs+365400 {
		t.Fatalf("SecondaryResetsAt = %v, want %d", samples[0].SecondaryResetsAt, obs+365400)
	}
}
