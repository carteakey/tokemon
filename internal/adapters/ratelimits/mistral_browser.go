package ratelimits

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	mistralSubscriptionURL  = "https://admin.mistral.ai/subscription"
	mistralSessionPrefix    = "ory_session_"
	maxMistralPageBytes     = 8 << 20
	maxPlausibleUnixSeconds = 100_000_000_000 // larger expiries are milliseconds
)

var errMistralSignedOut = errors.New("no signed-in session; sign in at admin.mistral.ai in the configured browser")

// EnableMistralBrowser opts in to reading the same plan allowances with the
// Mistral sign-in of a local browser. Ardia is asked to load the page itself.
// For Zen and Firefox, the session cookie is read again for every poll and is
// only ever sent to admin.mistral.ai.
func (c *Collector) EnableMistralBrowser(browser string) error {
	if strings.EqualFold(strings.TrimSpace(browser), "ardia") {
		c.mistralProbe = c.probeMistralArdia
		return nil
	}
	roots, err := browserProfileRoots(c.home, runtime.GOOS, browser)
	if err != nil || len(roots) == 0 {
		return err
	}
	c.mistralProbe = func(ctx context.Context) ([]byte, error) {
		cookie, err := mistralSessionCookie(ctx, roots, time.Now())
		if err != nil {
			return nil, err
		}
		return fetchMistralSubscription(ctx, mistralSubscriptionURL, cookie)
	}
	return nil
}

func browserProfileRoots(home, goos, browser string) ([]string, error) {
	browser = strings.ToLower(strings.TrimSpace(browser))
	switch {
	case browser == "":
		return nil, nil
	case browser == "zen" && goos == "darwin":
		return []string{filepath.Join(home, "Library", "Application Support", "zen", "Profiles")}, nil
	case browser == "zen":
		return []string{filepath.Join(home, ".zen"), filepath.Join(home, ".config", "zen")}, nil
	case browser == "firefox" && goos == "darwin":
		return []string{filepath.Join(home, "Library", "Application Support", "Firefox", "Profiles")}, nil
	case browser == "firefox":
		return []string{filepath.Join(home, ".mozilla", "firefox"), filepath.Join(home, ".config", "mozilla", "firefox")}, nil
	default:
		return nil, fmt.Errorf("TOKEMON_MISTRAL_BROWSER must be ardia, zen, or firefox, not %q", browser)
	}
}

// mistralSessionCookie returns the most recently used, unexpired Mistral
// session across all profiles. No other cookie is read.
func mistralSessionCookie(ctx context.Context, roots []string, now time.Time) (*http.Cookie, error) {
	var newest *http.Cookie
	var newestUsed int64
	var readErr error
	for _, root := range roots {
		paths, _ := filepath.Glob(filepath.Join(root, "*", "cookies.sqlite"))
		for _, path := range paths {
			cookie, used, err := readMistralSession(ctx, path, "mode=ro", now)
			if err != nil {
				// A running browser can hold the database exclusively. Its main
				// file is still readable, without the latest unmerged changes.
				cookie, used, err = readMistralSession(ctx, path, "immutable=1", now)
			}
			if err != nil {
				readErr = errors.New("browser cookies are unreadable")
				continue
			}
			if cookie != nil && (newest == nil || used > newestUsed) {
				newest, newestUsed = cookie, used
			}
		}
	}
	if newest != nil {
		return newest, nil
	}
	if readErr != nil {
		return nil, readErr
	}
	return nil, errMistralSignedOut
}

func readMistralSession(ctx context.Context, path, mode string, now time.Time) (*http.Cookie, int64, error) {
	db, err := sql.Open("sqlite", (&url.URL{Scheme: "file", Path: path, RawQuery: mode}).String())
	if err != nil {
		return nil, 0, err
	}
	defer db.Close()
	// Only hosts whose cookies a browser would send to admin.mistral.ai.
	rows, err := db.QueryContext(ctx, `SELECT name, value, expiry, lastAccessed FROM moz_cookies
WHERE host IN ('.mistral.ai', 'admin.mistral.ai', '.admin.mistral.ai') AND substr(name, 1, ?) = ?
ORDER BY lastAccessed DESC`, len(mistralSessionPrefix), mistralSessionPrefix)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	for rows.Next() {
		var name, value string
		var expiry, used int64
		if err := rows.Scan(&name, &value, &expiry, &used); err != nil {
			return nil, 0, err
		}
		if expiry > maxPlausibleUnixSeconds {
			expiry /= 1000
		}
		if value != "" && expiry > now.Unix() {
			return &http.Cookie{Name: name, Value: value}, used, nil
		}
	}
	return nil, 0, rows.Err()
}

func fetchMistralSubscription(ctx context.Context, url string, session *http.Cookie) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, providerProbeTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Accept", "text/html")
	request.AddCookie(session)
	page, err := doProviderRequest(request, maxMistralPageBytes)
	if err != nil {
		return nil, err
	}
	return parseMistralSubscription(page)
}

// parseMistralSubscription finds the one budget record in the page's Next.js
// data and returns it in the shape of the billing API's response.
func parseMistralSubscription(page []byte) ([]byte, error) {
	marker := []byte("self.__next_f.push(")
	var stream []byte
	for {
		_, rest, found := bytes.Cut(page, marker)
		if !found {
			break
		}
		page = rest
		var push []any
		if json.NewDecoder(bytes.NewReader(rest)).Decode(&push) != nil || len(push) < 2 || push[0] != float64(1) {
			continue
		}
		if chunk, ok := push[1].(string); ok {
			stream = append(stream, chunk...)
		}
	}

	budgets := make(map[string]struct{})
	for len(stream) > 0 {
		line, rest, _ := bytes.Cut(stream, []byte{'\n'})
		id, value, ok := bytes.Cut(line, []byte{':'})
		if _, err := strconv.ParseUint(string(id), 16, 64); !ok || err != nil || len(value) == 0 {
			stream = rest
			continue
		}
		// Text rows are byte-counted and may contain newlines or fake records.
		if size, _, ok := bytes.Cut(value[1:], []byte{','}); ok && value[0] >= 'A' && value[0] <= 'z' {
			if n, err := strconv.ParseUint(string(size), 16, 31); err == nil {
				start := len(id) + 1 + 1 + len(size) + 1
				if start+int(n) > len(stream) {
					return nil, errors.New("subscription page is truncated")
				}
				stream = stream[start+int(n):]
				continue
			}
		}
		var record any
		if json.Unmarshal(value, &record) == nil {
			collectMistralBudgets(record, budgets)
		}
		stream = rest
	}
	if len(budgets) != 1 {
		return nil, fmt.Errorf("subscription page has %d budget records, want 1", len(budgets))
	}
	return []byte(slices.Collect(maps.Keys(budgets))[0]), nil
}

func collectMistralBudgets(value any, found map[string]struct{}) {
	switch value := value.(type) {
	case map[string]any:
		if budget, ok := value["budget"].(map[string]any); ok && (budget["api_budget"] != nil || budget["vibe_budget"] != nil) {
			if raw, err := json.Marshal(map[string]any{"api_budget": budget["api_budget"], "vibe_budget": budget["vibe_budget"]}); err == nil {
				found[string(raw)] = struct{}{}
			}
		}
		for _, child := range value {
			collectMistralBudgets(child, found)
		}
	case []any:
		for _, child := range value {
			collectMistralBudgets(child, found)
		}
	}
}

// doProviderRequest never follows a redirect: Go would forward the credential,
// and providers redirect to a login page when a session is no longer valid.
func doProviderRequest(request *http.Request, limit int64) ([]byte, error) {
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Do(request)
	if err != nil {
		return nil, errors.New("request failed")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("status %d", response.StatusCode)
	}
	return io.ReadAll(io.LimitReader(response.Body, limit))
}
