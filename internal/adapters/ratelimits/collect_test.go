package ratelimits

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tokemon/tokemon/internal/adapters/accounts"
	"github.com/tokemon/tokemon/internal/usage"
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

func TestCollectAntigravityLogBackfillAndLiveUsageJSON(t *testing.T) {
	home := t.TempDir()
	logDir := filepath.Join(home, ".gemini", "antigravity-cli", "log")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		t.Fatal(err)
	}
	logBody := strings.Join([]string{
		`I1125 23:15:51.100000 100 server_oauth.go:221] applyAuthResult: email=dev.user@example.com, authMethod=consumer, quotaProject=`,
		// 503 overload must be ignored (not a personal quota limit).
		`E1125 23:16:10.000000 101 errorreport.go:282] transport error (HTTP 503): MODEL_CAPACITY_EXHAUSTED. Resets in 30s.`,
		// Weekly hit (>5h countdown: 111h45m53s).
		`E1125 23:17:39.585992 102 errorreport.go:282] agent executor error: transport error (ResourceExhausted, HTTP 429): Individual quota reached. Resets in 111h45m53s.: RESOURCE_EXHAUSTED (code 429): Individual quota reached. Resets in 111h45m53s.`,
		// Duplicate 1ms later must dedup into 1 weekly hit.
		`E1125 23:17:39.586756 102 errorreport.go:282] generating and executing: transport error (ResourceExhausted, HTTP 429): Individual quota reached. Resets in 111h45m53s.`,
		// 5h hit (2h6m32s countdown) on Dec 2 in same long-running log.
		`E1202 17:32:38.322284 103 errorreport.go:282] agent executor error: transport error (ResourceExhausted, HTTP 429): Individual quota reached. Resets in 2h6m32s.`,
		// Duplicate 3m36s later with matching reset must dedup to earliest timestamp.
		`E1202 17:36:14.119443 104 errorreport.go:282] agent executor error: transport error (ResourceExhausted, HTTP 429): Individual quota reached. Resets in 2h2m56s.`,
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(logDir, "cli-20261125_231551.log"), []byte(logBody), 0o600); err != nil {
		t.Fatal(err)
	}

	c := NewCollector(home)
	c.localLoc = time.UTC
	now := time.Date(2026, 12, 3, 7, 15, 0, 0, time.UTC)
	c.nowFunc = func() time.Time { return now }
	c.agyProbe = func(ctx context.Context) ([]byte, error) {
		return []byte(`{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[` +
			`{"name":"Gemini Models","buckets":[` +
			`{"id":"gemini-weekly","window":"weekly","remaining_fraction":0.2616,"reset_time":"2026-12-08T06:04:37Z"},` +
			`{"id":"gemini-5h","window":"5h","remaining_fraction":0.5156,"reset_time":"2026-12-03T08:52:35Z"}]},` +
			`{"name":"Claude and GPT models","buckets":[` +
			`{"id":"claude-weekly","window":"weekly","remaining_fraction":1.0,"reset_time":"1970-01-01T00:00:00Z"},` +
			`{"id":"claude-5h","window":"5h","remaining_fraction":1.0,"reset_time":"1970-01-01T00:00:00Z"}]},` +
			`{"name":"External Agents","buckets":[` +
			`{"id":"ext-weekly","window":"weekly","remaining_fraction":1},` +
			`{"id":"ext-5h","window":"5h","remaining_fraction":0.9}]}` +
			`]}}}`), nil
	}

	samples, commit, err := c.Collect(context.Background(), "m1")
	if err != nil {
		t.Fatal(err)
	}
	wantAcct := usage.HashAccountEmail("google", "dev.user@example.com")
	var log5h, logWeekly, liveCLI int
	liveGroups := map[string]usage.RateLimitSample{}
	for _, s := range samples {
		if strings.Contains(s.AccountKey, "@") || strings.Contains(s.SampleID, "dev.user") {
			t.Fatalf("privacy leak in sample: %+v", s)
		}
		if s.AccountKey != wantAcct {
			t.Fatalf("AccountKey = %q, want %q", s.AccountKey, wantAcct)
		}
		if s.Provider != "google" || s.Tool != "antigravity" {
			t.Fatalf("unexpected provider/tool: %+v", s)
		}
		switch s.Source {
		case "antigravity-log":
			if s.HitWindow == "5h" && s.PrimaryResetsAt != nil {
				log5h++
			} else if s.HitWindow == "weekly" && s.SecondaryResetsAt != nil {
				logWeekly++
			}
		case "antigravity-cli":
			liveCLI++
			liveGroups[s.LimitID] = s
			if s.LimitID != "gemini" {
				continue
			}
			if s.PrimaryUsedPercent == nil || *s.PrimaryUsedPercent < 48.0 || *s.PrimaryUsedPercent > 49.0 {
				t.Fatalf("unexpected 5h used pct: %v", s.PrimaryUsedPercent)
			}
			if s.SecondaryUsedPercent == nil || *s.SecondaryUsedPercent < 73.5 || *s.SecondaryUsedPercent > 74.2 {
				t.Fatalf("unexpected weekly used pct: %v", s.SecondaryUsedPercent)
			}
		}
	}
	if log5h != 1 || logWeekly != 1 || liveCLI != 3 {
		t.Fatalf("counts: log5h=%d logWeekly=%d liveCLI=%d (samples=%+v)", log5h, logWeekly, liveCLI, samples)
	}
	// Untouched pools are kept as 0%-used samples so every quota is visible.
	third, ok := liveGroups["antigravity-third-party"]
	if !ok || third.PrimaryUsedPercent == nil || *third.PrimaryUsedPercent != 0 || third.SecondaryUsedPercent == nil || *third.SecondaryUsedPercent != 0 || third.IsHit {
		t.Fatalf("unused third-party group = %+v, want 0%% used and not hit", third)
	}
	ext, ok := liveGroups["antigravity-external-agents"]
	if !ok || ext.PrimaryUsedPercent == nil || *ext.PrimaryUsedPercent < 9.9 || *ext.PrimaryUsedPercent > 10.1 || ext.PrimaryResetsAt != nil {
		t.Fatalf("external agents group = %+v, want ~10%% 5h used with unknown reset", ext)
	}

	// Commit + repeat within 5 minutes must yield 0 samples (file unchanged + CLI throttled).
	c.Commit(commit)
	again, _, err := c.Collect(context.Background(), "m1")
	if err != nil || len(again) != 0 {
		t.Fatalf("expected 0 samples after Commit within poll interval, got %d, err=%v", len(again), err)
	}
}

func TestCollectIncludesClaudeStatuslineSpool(t *testing.T) {
	home := t.TempDir()
	writeFile(t, ClaudeStatuslineLogPath(home), `{"observed_at":"2026-12-08T18:00:00Z","model":"claude-sonnet-4-6","five_hour_pct":18.5,"five_hour_resets_at":1796770000,"seven_day_pct":33.0,"seven_day_resets_at":1797200000}`+"\n")

	c := NewCollector(home)
	samples, commit, err := c.Collect(context.Background(), "m1")
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if len(samples) != 1 {
		t.Fatalf("got %d samples, want 1: %+v", len(samples), samples)
	}
	s := samples[0]
	if s.Source != "claude-statusline" || s.Provider != "anthropic" || s.Tool != "claude-code" || s.LimitID != "claude" {
		t.Fatalf("unexpected sample: %+v", s)
	}
	if s.PrimaryUsedPercent == nil || *s.PrimaryUsedPercent != 18.5 || s.SecondaryUsedPercent == nil || *s.SecondaryUsedPercent != 33.0 {
		t.Fatalf("unexpected percentages: %+v", s)
	}

	c.Commit(commit)
	again, _, err := c.Collect(context.Background(), "m1")
	if err != nil || len(again) != 0 {
		t.Fatalf("expected 0 samples after Commit, got %d, err=%v", len(again), err)
	}
}

func TestAntigravityIdleSlidingResetThrottled(t *testing.T) {
	home := t.TempDir()
	c := NewCollector(home)
	c.localLoc = time.UTC

	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	c.nowFunc = func() time.Time { return now }
	rem := 1.0
	c.agyProbe = func(ctx context.Context) ([]byte, error) {
		pReset := now.Add(5 * time.Hour).Format(time.RFC3339)
		sReset := now.Add(7 * 24 * time.Hour).Format(time.RFC3339)
		payload := fmt.Sprintf(`{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"name":"Gemini Models","buckets":[`+
			`{"id":"gemini-weekly","window":"weekly","remaining_fraction":%.4f,"reset_time":%q},`+
			`{"id":"gemini-5h","window":"5h","remaining_fraction":%.4f,"reset_time":%q}`+
			`]}]}}}`, rem, sReset, rem, pReset)
		return []byte(payload), nil
	}

	// 1. Initial idle 0% poll emits 1 sample.
	s1, c1, err := c.Collect(context.Background(), "m1")
	if err != nil || len(s1) != 1 {
		t.Fatalf("initial Collect = %d samples, err=%v", len(s1), err)
	}
	c.Commit(c1)

	// 2. Five minutes later, still 0% used with reset_time shifted +5m -> throttled (0 samples).
	now = now.Add(5 * time.Minute)
	s2, c2, err := c.Collect(context.Background(), "m1")
	if err != nil || len(s2) != 0 {
		t.Fatalf("5m idle sliding reset Collect = %d samples, want 0 (err=%v)", len(s2), err)
	}
	c.Commit(c2)

	// 3. Past 30m heartbeat gap -> emits 1 heartbeat sample.
	now = now.Add(26 * time.Minute)
	s3, c3, err := c.Collect(context.Background(), "m1")
	if err != nil || len(s3) != 1 {
		t.Fatalf("31m heartbeat Collect = %d samples, want 1 (err=%v)", len(s3), err)
	}
	c.Commit(c3)

	// 4. Five minutes later, usage jumps to 10% (remaining_fraction=0.9) -> emits immediately.
	now = now.Add(5 * time.Minute)
	rem = 0.90
	s4, _, err := c.Collect(context.Background(), "m1")
	if err != nil || len(s4) != 1 {
		t.Fatalf("usage-change Collect = %d samples, want 1 (err=%v)", len(s4), err)
	}
}

func makeCodexPlanJWT(t *testing.T, acctID, planType string) string {
	t.Helper()
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	payloadBytes, err := json.Marshal(map[string]any{
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_account_id": acctID,
			"chatgpt_plan_type":  planType,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	payload := base64.RawURLEncoding.EncodeToString(payloadBytes)
	return header + "." + payload + ".sig"
}

func TestCollectorPersistsSeenSigsAcrossRestartsAndGuardsPlanMismatch(t *testing.T) {
	home := t.TempDir()
	statePath := filepath.Join(t.TempDir(), "ratelimits-state.json")

	// Start logged into a ChatGPT Free account and scan a 30d rollout.
	writeFile(t, filepath.Join(home, ".codex", "auth.json"), fmt.Sprintf(`{
		"auth_mode": "chatgpt",
		"tokens": {"account_id": "acct-free", "id_token": %q}
	}`, makeCodexPlanJWT(t, "acct-free", "free")))
	freeRollout := strings.Join([]string{
		`{"type":"session_meta","timestamp":"2026-12-10T05:54:00Z","payload":{"id":"s-free","model_provider":"openai"}}`,
		`{"type":"event_msg","timestamp":"2026-12-10T05:54:33.267Z","payload":{"type":"token_count","rate_limits":{"limit_id":"codex","plan_type":"free","primary":{"used_percent":60,"window_minutes":43200,"resets_at":1799190121}}}}`,
	}, "\n") + "\n"
	writeFile(t, filepath.Join(home, ".codex", "sessions", "2026", "12", "10", "rollout-free.jsonl"), freeRollout)

	c1 := NewCollector(home)
	if err := c1.SetStatePath(statePath); err != nil {
		t.Fatalf("SetStatePath: %v", err)
	}
	s1, commit1, err := c1.Collect(context.Background(), "m1")
	if err != nil || len(s1) != 1 {
		t.Fatalf("first Collect = %d samples, err=%v", len(s1), err)
	}
	if s1[0].AccountKey != usage.HashAccountID("openai", "acct-free") {
		t.Fatalf("first sample account = %q, want acct-free hash", s1[0].AccountKey)
	}
	c1.Commit(commit1)

	// Switch ~/.codex/auth.json to a ChatGPT Plus account and simulate restart.
	writeFile(t, filepath.Join(home, ".codex", "auth.json"), fmt.Sprintf(`{
		"auth_mode": "chatgpt",
		"tokens": {"account_id": "acct-plus", "id_token": %q}
	}`, makeCodexPlanJWT(t, "acct-plus", "plus")))

	c2 := NewCollector(home)
	if err := c2.SetStatePath(statePath); err != nil {
		t.Fatalf("SetStatePath reload: %v", err)
	}
	s2, _, err := c2.Collect(context.Background(), "m1")
	if err != nil || len(s2) != 0 {
		t.Fatalf("restarted Collect with persisted seenSigs = %d samples, want 0 (err=%v)", len(s2), err)
	}

	// Even without persisted seenSigs (fresh state file), a pre-timeline free
	// rollout must NOT be misattributed onto an active Plus account.
	tl := accounts.NewTimeline("")
	tl.Record(time.Date(2026, 12, 26, 5, 37, 16, 0, time.UTC), usage.HashAccountID("openai", "acct-plus"))
	c3 := NewCollector(home)
	c3.SetCodexAccountTimeline(tl)
	s3, _, err := c3.Collect(context.Background(), "m1")
	if err != nil || len(s3) != 0 {
		t.Fatalf("plan-mismatch Collect = %d samples, want 0 (err=%v): %+v", len(s3), err, s3)
	}
}
