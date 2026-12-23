package api

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/tokemon/tokemon/internal/catalog"
	"github.com/tokemon/tokemon/internal/database"
	"github.com/tokemon/tokemon/internal/usage"
)

// dashboardFixture seeds a temporary database with 60k events in 3k sessions
// spread over the last 30 days.
func dashboardFixture(b *testing.B) (*database.Store, *Server) {
	b.Helper()
	store, err := database.Open(b.TempDir()+"/tokemon.db", catalog.Empty())
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = store.Close() })
	now := time.Now().UTC()
	events := make([]usage.Event, 0, 1000)
	for i := 0; i < 60_000; i++ {
		event := dashboardEvent(fmt.Sprintf("bench-%d", i), fmt.Sprintf("machine-%d", i%3), int64(100+i%900))
		event.Timestamp = now.Add(-time.Duration(i) * 40 * time.Second)
		event.SessionID = fmt.Sprintf("session-%d", i/20)
		event.Project = fmt.Sprintf("project-%d", i%12)
		events = append(events, event)
		if len(events) == cap(events) {
			if _, err := store.Ingest(context.Background(), events); err != nil {
				b.Fatal(err)
			}
			events = events[:0]
		}
	}
	server, err := newTestServer(store, "")
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = server.Close() })
	server.logger = slog.New(slog.DiscardHandler)
	return store, server
}

func dropReadCaches(server *Server) {
	server.analyticsMu.Lock()
	server.analyticsCache = nil
	server.analyticsMu.Unlock()
	server.sessionsMu.Lock()
	server.sessionsCache = nil
	server.sessionsMu.Unlock()
}

func BenchmarkDashboardPath(b *testing.B) {
	store, server := dashboardFixture(b)
	ctx := context.Background()
	query := database.AnalyticsQuery{Period: "30d", Dimension: "projects"}
	stage := func(name string, read func() error) {
		b.Run("stage="+name, func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				if err := read(); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
	stage("overview", func() error { _, err := store.Overview(ctx); return err })
	stage("analytics", func() error { _, err := store.Analytics(ctx, query); return err })
	stage("sessions-limit5", func() error { _, err := store.SessionsWithLimit(ctx, query, "when", "desc", 5); return err })
	stage("sessions-page5", func() error { _, err := store.SessionsPage(ctx, query, "when", "desc", 1, 5); return err })
	get := func(b *testing.B, target string) {
		response := httptest.NewRecorder()
		testHandler(server).ServeHTTP(response, httptest.NewRequest(http.MethodGet, target, nil))
		if response.Code != http.StatusOK {
			b.Fatalf("%s status = %d", target, response.Code)
		}
	}
	build := func(b *testing.B) {
		overview, err := store.Overview(ctx)
		if err != nil {
			b.Fatal(err)
		}
		if _, _, err := server.renderDashboardHTML(ctx, overview); err != nil {
			b.Fatal(err)
		}
	}
	b.Run("cold-build", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			dropReadCaches(server)
			build(b)
		}
	})
	// The work one ingest causes: recompute the overview, Analytics and page.
	b.Run("post-ingest-refresh", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			b.StopTimer()
			event := dashboardEvent(fmt.Sprintf("refresh-%d-%d", b.N, i), "machine-0", 10)
			event.Timestamp = time.Now().UTC()
			if _, err := store.Ingest(ctx, []usage.Event{event}); err != nil {
				b.Fatal(err)
			}
			dropReadCaches(server)
			b.StartTimer()
			build(b)
		}
	})
	b.Run("filtered-cold", func(b *testing.B) {
		get(b, "/?period=7d")
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			dropReadCaches(server)
			get(b, "/?period=7d")
		}
	})
	b.Run("filtered-warm", func(b *testing.B) {
		get(b, "/?period=7d")
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			get(b, "/?period=7d")
		}
	})
	b.Run("cold-build-sessions-hidden", func(b *testing.B) {
		server.setCachedViewPreferences(database.ViewPreferences{Disabled: map[string]bool{"ov.recent-sessions": true}})
		defer server.setCachedViewPreferences(database.ViewPreferences{})
		for i := 0; i < b.N; i++ {
			dropReadCaches(server)
			build(b)
		}
	})
}
