package ratelimits

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeCookies(t *testing.T, root, profile string, rows ...string) string {
	t.Helper()
	dir := filepath.Join(root, profile)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "cookies.sqlite")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE moz_cookies (host TEXT, name TEXT, value TEXT, expiry INTEGER, lastAccessed INTEGER)`); err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if _, err := db.Exec(`INSERT INTO moz_cookies VALUES ` + row); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

func TestMistralSessionCookiePicksNewestValidSession(t *testing.T) {
	now := time.Unix(1_798_000_000, 0)
	root := t.TempDir()
	writeCookies(t, root, "old", `('.mistral.ai','ory_session_a','older',1799000000,10)`)
	writeCookies(t, root, "new",
		`('.mistral.ai','ory_session_a','newer',1799000000000,20)`, // milliseconds
		`('.mistral.ai','ory_session_a','expired',1797000000,30)`,
		`('auth.mistral.ai','ory_session_a','other-host',1799000000,40)`,
		`('.example.com','ory_session_a','other-site',1799000000,50)`,
		`('.mistral.ai','csrftoken','not-a-session',1799000000,60)`)
	cookie, err := mistralSessionCookie(context.Background(), []string{root}, now)
	if err != nil || cookie.Value != "newer" {
		t.Fatalf("cookie = %v, %v; want the newest valid session", cookie, err)
	}
	if _, err := mistralSessionCookie(context.Background(), []string{t.TempDir()}, now); !errors.Is(err, errMistralSignedOut) {
		t.Fatalf("signed out err = %v", err)
	}
}

func TestMistralSessionCookieReadsLockedDatabase(t *testing.T) {
	root := t.TempDir()
	path := writeCookies(t, root, "p", `('.mistral.ai','ory_session_a','v',4000000000,1)`)
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`BEGIN EXCLUSIVE`); err != nil {
		t.Fatal(err)
	}
	if cookie, err := mistralSessionCookie(context.Background(), []string{root}, time.Now()); err != nil || cookie.Value != "v" {
		t.Fatalf("cookie = %v, %v; want it despite the browser's lock", cookie, err)
	}
}

func subscriptionPage(t *testing.T, chunks ...string) string {
	t.Helper()
	page := `<html><script>(self.__next_f=self.__next_f||[]).push([0])</script>`
	for _, chunk := range chunks {
		raw, err := json.Marshal(chunk)
		if err != nil {
			t.Fatal(err)
		}
		page += `<script>self.__next_f.push([1,` + string(raw) + `])</script>`
	}
	return page + `</html>`
}

const pageBudget = `{"budget":{"api_budget":{"usage_percentage":12,"initial_budget":10,"currency":"EUR","reset_at":"2027-01-01T00:00:00Z"},"vibe_budget":{"usage_percentage":38,"initial_budget":30,"currency":"EUR"}}}`

func TestMistralSubscriptionPageYieldsBothQuotas(t *testing.T) {
	fake := "2:" + strings.Replace(pageBudget, "38", "99", 1) + "\n"
	record := "1a:[\"$\",\"div\",null," + pageBudget + "]\n"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cookie") != "ory_session_a=v" {
			t.Errorf("Cookie = %q", r.Header.Get("Cookie"))
		}
		// The record is split across pushes, after a text row that imitates one.
		fmt.Fprint(w, subscriptionPage(t, fmt.Sprintf("1:T%x,%s", len(fake), fake)+record[:40], record[40:]))
	}))
	defer server.Close()
	collector := NewCollector(t.TempDir())
	collector.mistralProbe = func(ctx context.Context) ([]byte, error) {
		return fetchMistralSubscription(ctx, server.URL, &http.Cookie{Name: "ory_session_a", Value: "v"})
	}
	samples, _ := collector.collectMistralBudget(context.Background(), "m1", time.Now().UTC())
	got := map[string]float64{}
	for _, s := range samples {
		got[s.LimitID] = *s.PrimaryUsedPercent
	}
	if len(got) != 2 || got["vibe"] != 38 || got["mistral-api"] != 12 {
		t.Fatalf("used percent by quota = %v, want vibe 38 and mistral-api 12", got)
	}
}

func TestMistralSubscriptionRejectsUnclearPages(t *testing.T) {
	other := strings.Replace(pageBudget, "38", "40", 1)
	for name, page := range map[string]string{
		"no budget":   subscriptionPage(t, "1:{}\n"),
		"two budgets": subscriptionPage(t, "1:"+pageBudget+"\n2:"+other+"\n"),
		"truncated":   subscriptionPage(t, "1:Tffff,short"),
	} {
		if got, err := parseMistralSubscription([]byte(page)); err == nil {
			t.Errorf("%s: parsed %s, want an error", name, got)
		}
	}
}

func TestExpiredMistralSessionIsNotForwardedToLogin(t *testing.T) {
	leaked := false
	login := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { leaked = true }))
	defer login.Close()
	server := httptest.NewServer(http.RedirectHandler(login.URL, http.StatusSeeOther))
	defer server.Close()
	_, err := fetchMistralSubscription(context.Background(), server.URL, &http.Cookie{Name: "ory_session_a", Value: "secret-value"})
	if err == nil || leaked || strings.Contains(err.Error(), "secret-value") {
		t.Fatalf("err = %v leaked = %v", err, leaked)
	}
}

func TestEnableMistralBrowserRejectsUnknownBrowser(t *testing.T) {
	collector := NewCollector(t.TempDir())
	if err := collector.EnableMistralBrowser("chrome"); err == nil {
		t.Error("chrome accepted, but its cookies are encrypted")
	}
	if err := collector.EnableMistralBrowser(""); err != nil || collector.mistralProbe != nil {
		t.Errorf("unset: err = %v enabled = %v, want off by default", err, collector.mistralProbe != nil)
	}
	if err := collector.EnableMistralBrowser(" Zen "); err != nil || collector.mistralProbe == nil {
		t.Errorf("zen: err = %v enabled = %v", err, collector.mistralProbe != nil)
	}
}

func TestMistralArdiaRunsTheCommandAndReadsBothQuotas(t *testing.T) {
	bin := t.TempDir()
	reply := func(body string) {
		script := "#!/bin/sh\ncat <<'END'\n" + body + "\nEND\n"
		if err := os.WriteFile(filepath.Join(bin, "ardia"), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	collector := NewCollector(t.TempDir())
	if err := collector.EnableMistralBrowser("Ardia"); err != nil {
		t.Fatal(err)
	}

	reply("<page-data nonce=\"a\">\n{\"signed_out\": true}\n</page-data>")
	if _, err := collector.mistralProbe(context.Background()); !errors.Is(err, errMistralSignedOut) {
		t.Fatalf("signed out err = %v", err)
	}
	reply("<page-data nonce=\"a\">\n" + `{"api_budget":{"usage_percentage":12,"initial_budget":10,"currency":"USD"},"vibe_budget":{"usage_percentage":38,"initial_budget":30,"currency":"USD"}}` + "\n</page-data>")
	samples, _ := collector.collectMistralBudget(context.Background(), "m1", time.Now().UTC())
	if len(samples) != 2 || *samples[0].PrimaryUsedPercent != 38 || *samples[1].PrimaryUsedPercent != 12 {
		t.Fatalf("samples = %+v, want vibe 38 and api 12", samples)
	}
	reply("no page data")
	if _, err := collector.mistralProbe(context.Background()); err == nil {
		t.Fatal("unreadable output accepted")
	}
}
