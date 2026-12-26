package accounts

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/tokemon/tokemon/internal/usage"
)

const (
	// DefaultCodexMonitorInterval is how often the background monitor stats
	// ~/.codex/auth.json to detect account switches between agent polls.
	DefaultCodexMonitorInterval = 2 * time.Second
	maxTimelineEntries          = 500
)

// TimelineEntry records a single opaque account transition observed locally.
// It stores metadata only: a UTC timestamp and an opaque hashed account_key.
type TimelineEntry struct {
	ObservedAt time.Time `json:"observed_at"`
	AccountKey string    `json:"account_key"`
}

// Timeline persists observed local account transitions and resolves which
// account was active at a given event timestamp.
type Timeline struct {
	mu      sync.RWMutex
	path    string
	entries []TimelineEntry
}

// NewTimeline returns an in-memory timeline, optionally persisted to path.
func NewTimeline(path string) *Timeline {
	return &Timeline{path: strings.TrimSpace(path)}
}

// OpenTimeline loads an existing timeline JSON file if present, or returns an
// empty timeline that persists future transitions to path.
func OpenTimeline(path string) (*Timeline, error) {
	t := NewTimeline(path)
	if t.path == "" {
		return t, nil
	}
	data, err := os.ReadFile(t.path)
	if os.IsNotExist(err) {
		return t, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read account timeline: %w", err)
	}
	var entries []TimelineEntry
	if err := json.Unmarshal(data, &entries); err != nil {
		return nil, fmt.Errorf("parse account timeline: %w", err)
	}
	t.entries = normalizeTimelineEntries(entries)
	return t, nil
}

func normalizeTimelineEntries(raw []TimelineEntry) []TimelineEntry {
	cleaned := make([]TimelineEntry, 0, len(raw))
	for _, e := range raw {
		key := strings.TrimSpace(e.AccountKey)
		if key == "" || e.ObservedAt.IsZero() {
			continue
		}
		cleaned = append(cleaned, TimelineEntry{
			ObservedAt: e.ObservedAt.UTC(),
			AccountKey: key,
		})
	}
	sort.Slice(cleaned, func(i, j int) bool {
		return cleaned[i].ObservedAt.Before(cleaned[j].ObservedAt)
	})
	dedup := make([]TimelineEntry, 0, len(cleaned))
	for _, e := range cleaned {
		if len(dedup) > 0 && dedup[len(dedup)-1].AccountKey == e.AccountKey {
			continue
		}
		dedup = append(dedup, e)
	}
	if len(dedup) > maxTimelineEntries {
		dedup = dedup[len(dedup)-maxTimelineEntries:]
	}
	return dedup
}

// Record appends a transition when accountKey is non-empty and differs from the
// most recent entry. It returns true when a new transition was recorded.
func (t *Timeline) Record(observedAt time.Time, accountKey string) bool {
	if t == nil {
		return false
	}
	key := strings.TrimSpace(accountKey)
	if key == "" {
		return false
	}
	if observedAt.IsZero() {
		observedAt = time.Now().UTC()
	} else {
		observedAt = observedAt.UTC()
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	if n := len(t.entries); n > 0 {
		last := t.entries[n-1]
		if last.AccountKey == key {
			return false
		}
		if observedAt.Before(last.ObservedAt) {
			observedAt = last.ObservedAt
		}
	}
	t.entries = append(t.entries, TimelineEntry{
		ObservedAt: observedAt,
		AccountKey: key,
	})
	if len(t.entries) > maxTimelineEntries {
		t.entries = append([]TimelineEntry(nil), t.entries[len(t.entries)-maxTimelineEntries:]...)
	}
	if t.path != "" {
		_ = writeTimelineFile(t.path, t.entries)
	}
	return true
}

// ResolveAt returns the opaque account key active at ts, or "" if no entry
// predates or equals ts.
func (t *Timeline) ResolveAt(ts time.Time) string {
	if t == nil {
		return ""
	}
	t.mu.RLock()
	defer t.mu.RUnlock()

	n := len(t.entries)
	if n == 0 {
		return ""
	}
	if ts.IsZero() {
		return t.entries[n-1].AccountKey
	}
	target := ts.UTC()
	idx := sort.Search(n, func(i int) bool {
		return t.entries[i].ObservedAt.After(target)
	})
	if idx == 0 {
		return ""
	}
	return t.entries[idx-1].AccountKey
}

// Entries returns a snapshot copy of recorded transitions.
func (t *Timeline) Entries() []TimelineEntry {
	if t == nil {
		return nil
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	out := make([]TimelineEntry, len(t.entries))
	copy(out, t.entries)
	return out
}

func writeTimelineFile(path string, entries []TimelineEntry) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	data, err := json.Marshal(entries)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".codex-auth-timeline-*.tmp")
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

// ObserveCodexKey resolves the active Codex account key from ~/.codex/auth.json
// and records it in timeline when it changes.
func ObserveCodexKey(home string, cache *KeyCache, timeline *Timeline, now time.Time) (string, bool) {
	if strings.TrimSpace(home) == "" {
		return "", false
	}
	key := cache.ResolveCodexKey(home)
	if key == "" {
		return "", false
	}
	return key, timeline.Record(now, key)
}

// RunCodexAuthMonitor watches ~/.codex/auth.json via lightweight periodic stat
// checks (via KeyCache) and records account transitions in timeline until ctx
// is cancelled. onSwitch, if non-nil, is invoked when the account changes.
func RunCodexAuthMonitor(ctx context.Context, home string, cache *KeyCache, timeline *Timeline, interval time.Duration, onSwitch func(key string)) {
	if interval <= 0 {
		interval = DefaultCodexMonitorInterval
	}
	if cache == nil {
		cache = NewKeyCache()
	}
	lastKey, _ := ObserveCodexKey(home, cache, timeline, time.Now().UTC())

	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			key, changed := ObserveCodexKey(home, cache, timeline, now.UTC())
			if key == "" {
				continue
			}
			switched := lastKey != "" && key != lastKey
			lastKey = key
			if (changed || switched) && onSwitch != nil {
				onSwitch(key)
			}
		}
	}
}

// ResolveProviderKeyAt resolves the opaque account key for provider at ts,
// consulting codexTimeline for OpenAI/Codex events before falling back to the
// current local auth metadata.
func (c *KeyCache) ResolveProviderKeyAt(home, provider string, ts time.Time, codexTimeline *Timeline) string {
	if codexTimeline != nil && usage.NormalizeAccountProvider(provider) == "openai" {
		if key := codexTimeline.ResolveAt(ts); key != "" {
			return key
		}
	}
	return c.ResolveProviderKey(home, provider)
}
