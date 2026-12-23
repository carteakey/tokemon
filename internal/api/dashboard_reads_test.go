package api

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/tokemon/tokemon/internal/catalog"
	"github.com/tokemon/tokemon/internal/database"
	"github.com/tokemon/tokemon/internal/usage"
)

// One dashboard render reads Analytics once and the session list once, and a
// hidden Recent sessions panel reads no sessions at all.
func TestDashboardRenderRunsEachReadOnce(t *testing.T) {
	for _, target := range []string{"/", "/?period=7d"} {
		for _, hidden := range []bool{false, true} {
			name := target
			if hidden {
				name += " without recent sessions"
			}
			t.Run(name, func(t *testing.T) {
				store, err := database.Open(t.TempDir()+"/tokemon.db", catalog.Empty())
				if err != nil {
					t.Fatal(err)
				}
				defer store.Close()
				event := dashboardEvent("reads", "machine-a", 42)
				event.SessionID = "reads-session"
				if _, err := store.Ingest(context.Background(), []usage.Event{event}); err != nil {
					t.Fatal(err)
				}
				var mu sync.Mutex
				reads := map[string]int{}
				store.SetReadObserverForTest(func(name string) {
					mu.Lock()
					defer mu.Unlock()
					reads[name]++
				})
				server, err := newTestServer(store, "")
				if err != nil {
					t.Fatal(err)
				}
				defer server.Close()
				want := map[string]int{"analytics": 1, "sessions": 1}
				if hidden {
					server.setCachedViewPreferences(database.ViewPreferences{Disabled: map[string]bool{"ov.recent-sessions": true}})
					delete(want, "sessions")
				}

				response := httptest.NewRecorder()
				testHandler(server).ServeHTTP(response, httptest.NewRequest(http.MethodGet, target, nil))
				if response.Code != http.StatusOK {
					t.Fatalf("status = %d: %s", response.Code, response.Body.String())
				}
				mu.Lock()
				defer mu.Unlock()
				if !maps.Equal(reads, want) {
					t.Fatalf("reads = %v, want %v", reads, want)
				}
				if got := strings.Contains(response.Body.String(), "reads-session"); got == hidden {
					t.Fatalf("session listed = %v with panel hidden = %v", got, hidden)
				}
			})
		}
	}
}

// The cache leaves the session list out, so the JSON responses must add it back,
// including after a dashboard render has warmed the entry.
func TestAnalyticsJSONKeepsRecentSessions(t *testing.T) {
	store, err := database.Open(t.TempDir()+"/tokemon.db", catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	event := dashboardEvent("json", "machine-a", 42)
	event.SessionID = "json-session"
	if _, err := store.Ingest(context.Background(), []usage.Event{event}); err != nil {
		t.Fatal(err)
	}
	server, err := newTestServer(store, "")
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	for _, target := range []string{"/", "/api/v1/analytics", "/api/v1/analytics/export"} {
		response := httptest.NewRecorder()
		testHandler(server).ServeHTTP(response, httptest.NewRequest(http.MethodGet, target, nil))
		if response.Code != http.StatusOK {
			t.Fatalf("%s status = %d: %s", target, response.Code, response.Body.String())
		}
		if target == "/" {
			continue
		}
		var result database.Analytics
		if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		if len(result.Sessions) != 1 || result.Sessions[0].SessionID != "json-session" {
			t.Fatalf("%s recent_sessions = %+v", target, result.Sessions)
		}
	}
}
