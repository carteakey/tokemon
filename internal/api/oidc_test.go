package api

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tokemon/tokemon/internal/database"
	"golang.org/x/crypto/bcrypt"
)

type mockOIDCProvider struct {
	server *httptest.Server

	mu              sync.Mutex
	alg             string
	kid             string
	rsaKey          *rsa.PrivateKey
	ecKey           *ecdsa.PrivateKey
	edPriv          ed25519.PrivateKey
	edPub           ed25519.PublicKey
	jwksKeys        []oidcJWK
	authMethods     []string
	requireSecret   string
	expectedClient  string
	omitEmailInJWT  bool
	omitGroupsInJWT bool
	claimsOverride  func(claims map[string]any)
	userInfoPayload map[string]any
	jwksRequests    int

	lastAuthQuery url.Values
	pendingCodes  map[string]mockAuthCode
}

type mockAuthCode struct {
	Challenge   string
	Method      string
	Nonce       string
	RedirectURI string
	Scope       string
}

func newMockOIDCProvider(t *testing.T, alg string) *mockOIDCProvider {
	t.Helper()
	p := &mockOIDCProvider{
		alg:            alg,
		kid:            "key-1",
		expectedClient: "tokemon-client",
		pendingCodes:   make(map[string]mockAuthCode),
	}
	p.setSigningKey(t, alg, "key-1")
	p.server = httptest.NewServer(http.HandlerFunc(p.handle))
	t.Cleanup(p.server.Close)
	return p
}

func (p *mockOIDCProvider) setSigningKey(t *testing.T, alg, kid string) {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	p.alg = alg
	p.kid = kid
	switch alg {
	case "RS256":
		key, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			t.Fatal(err)
		}
		p.rsaKey = key
		p.jwksKeys = []oidcJWK{{
			Kty: "RSA",
			Use: "sig",
			Alg: "RS256",
			Kid: kid,
			N:   base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
			E:   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes()),
		}}
	case "ES256":
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		p.ecKey = key
		p.jwksKeys = []oidcJWK{{
			Kty: "EC",
			Use: "sig",
			Alg: "ES256",
			Kid: kid,
			Crv: "P-256",
			X:   padCoord(key.X.Bytes(), 32),
			Y:   padCoord(key.Y.Bytes(), 32),
		}}
	case "EdDSA":
		pub, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		p.edPriv = priv
		p.edPub = pub
		p.jwksKeys = []oidcJWK{{
			Kty: "OKP",
			Use: "sig",
			Alg: "EdDSA",
			Kid: kid,
			Crv: "Ed25519",
			X:   base64.RawURLEncoding.EncodeToString(pub),
		}}
	default:
		t.Fatalf("unsupported test alg %q", alg)
	}
}

func padCoord(b []byte, size int) string {
	buf := make([]byte, size)
	copy(buf[size-len(b):], b)
	return base64.RawURLEncoding.EncodeToString(buf)
}

func (p *mockOIDCProvider) handle(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/.well-known/openid-configuration":
		p.mu.Lock()
		authMethods := p.authMethods
		p.mu.Unlock()
		writeJSON(w, http.StatusOK, oidcDiscovery{
			Issuer:                            p.server.URL,
			AuthorizationEndpoint:             p.server.URL + "/authorize",
			TokenEndpoint:                     p.server.URL + "/token",
			UserInfoEndpoint:                  p.server.URL + "/userinfo",
			JWKSURI:                           p.server.URL + "/jwks",
			TokenEndpointAuthMethodsSupported: authMethods,
		})
	case "/jwks":
		p.mu.Lock()
		p.jwksRequests++
		keys := append([]oidcJWK(nil), p.jwksKeys...)
		p.mu.Unlock()
		writeJSON(w, http.StatusOK, oidcJWKS{Keys: keys})
	case "/token":
		if err := r.ParseForm(); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_request"})
			return
		}
		p.mu.Lock()
		requireSecret := p.requireSecret
		expectedClient := p.expectedClient
		p.mu.Unlock()

		clientID := r.Form.Get("client_id")
		clientSecret := r.Form.Get("client_secret")
		if basicID, basicSecret, ok := r.BasicAuth(); ok {
			clientID = basicID
			clientSecret = basicSecret
		}
		if clientID != expectedClient {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid_client"})
			return
		}
		if requireSecret != "" && clientSecret != requireSecret {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid_client"})
			return
		}
		code := r.Form.Get("code")
		p.mu.Lock()
		entry, ok := p.pendingCodes[code]
		if ok {
			delete(p.pendingCodes, code)
		}
		p.mu.Unlock()
		if !ok {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant"})
			return
		}
		if r.Form.Get("redirect_uri") != entry.RedirectURI {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant"})
			return
		}
		if entry.Method != "S256" || pkceS256Challenge(r.Form.Get("code_verifier")) != entry.Challenge {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant"})
			return
		}
		idToken := p.signIDToken(entry.Nonce)
		writeJSON(w, http.StatusOK, map[string]any{
			"access_token": "mock-access-token",
			"token_type":   "Bearer",
			"id_token":     idToken,
		})
	case "/userinfo":
		if r.Header.Get("Authorization") != "Bearer mock-access-token" {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid_token"})
			return
		}
		p.mu.Lock()
		payload := map[string]any{
			"sub":            "user-123",
			"email":          "User@Example.com",
			"email_verified": true,
			"groups":         []string{"ops", "dev"},
		}
		for k, v := range p.userInfoPayload {
			payload[k] = v
		}
		p.mu.Unlock()
		writeJSON(w, http.StatusOK, payload)
	default:
		http.NotFound(w, r)
	}
}

func (p *mockOIDCProvider) issueCode(authRedirectLocation string) (code, state string) {
	parsed, err := url.Parse(authRedirectLocation)
	if err != nil {
		panic(err)
	}
	q := parsed.Query()
	p.mu.Lock()
	defer p.mu.Unlock()
	p.lastAuthQuery = q
	code = "code-" + q.Get("state")
	p.pendingCodes[code] = mockAuthCode{
		Challenge:   q.Get("code_challenge"),
		Method:      q.Get("code_challenge_method"),
		Nonce:       q.Get("nonce"),
		RedirectURI: q.Get("redirect_uri"),
		Scope:       q.Get("scope"),
	}
	return code, q.Get("state")
}

func (p *mockOIDCProvider) signIDToken(nonce string) string {
	p.mu.Lock()
	alg := p.alg
	kid := p.kid
	omitEmail := p.omitEmailInJWT
	omitGroups := p.omitGroupsInJWT
	override := p.claimsOverride
	rsaKey := p.rsaKey
	ecKey := p.ecKey
	edPriv := p.edPriv
	clientID := p.expectedClient
	p.mu.Unlock()

	header := map[string]any{
		"alg": alg,
		"typ": "JWT",
	}
	if kid != "" {
		header["kid"] = kid
	}
	now := time.Now().Unix()
	claims := map[string]any{
		"iss":   p.server.URL,
		"sub":   "user-123",
		"aud":   clientID,
		"exp":   now + 300,
		"iat":   now,
		"nonce": nonce,
	}
	if !omitEmail {
		claims["email"] = "User@Example.com"
		claims["email_verified"] = true
	}
	if !omitGroups {
		claims["groups"] = []string{"ops", "dev"}
	}
	if override != nil {
		override(claims)
	}
	return encodeJWT(header, claims, alg, rsaKey, ecKey, edPriv)
}

func encodeJWT(header, claims map[string]any, alg string, rsaKey *rsa.PrivateKey, ecKey *ecdsa.PrivateKey, edPriv ed25519.PrivateKey) string {
	hBytes, _ := json.Marshal(header)
	cBytes, _ := json.Marshal(claims)
	signingInput := base64.RawURLEncoding.EncodeToString(hBytes) + "." + base64.RawURLEncoding.EncodeToString(cBytes)
	var sig []byte
	switch alg {
	case "RS256":
		sum := sha256.Sum256([]byte(signingInput))
		sig, _ = rsa.SignPKCS1v15(rand.Reader, rsaKey, crypto.SHA256, sum[:])
	case "ES256":
		sum := sha256.Sum256([]byte(signingInput))
		r, s, _ := ecdsa.Sign(rand.Reader, ecKey, sum[:])
		sig = make([]byte, 64)
		rBytes := r.Bytes()
		sBytes := s.Bytes()
		copy(sig[32-len(rBytes):32], rBytes)
		copy(sig[64-len(sBytes):64], sBytes)
	case "EdDSA":
		sig = ed25519.Sign(edPriv, []byte(signingInput))
	case "HS256":
		mac := hmac.New(sha256.New, []byte("shared-secret"))
		_, _ = mac.Write([]byte(signingInput))
		sig = mac.Sum(nil)
	case "none":
		sig = nil
	}
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func newOIDCTestServer(t *testing.T, cfg Config) (*Server, *database.Store) {
	t.Helper()
	store, err := database.Open(filepath.Join(t.TempDir(), "tokemon.db"), emptyCatalogForAuth())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	if cfg.IngestToken == "" {
		cfg.IngestToken = "ingest-secret"
	}
	if cfg.DashboardToken == "" {
		cfg.DashboardToken = "dashboard-secret"
	}
	server, err := NewWithConfig(store, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Close() })
	return server, store
}

func runOIDCFlow(t *testing.T, server *Server, provider *mockOIDCProvider, next string) *httptest.ResponseRecorder {
	t.Helper()
	loginURL := "/auth/oidc/login"
	if next != "" {
		loginURL += "?next=" + url.QueryEscape(next)
	}
	loginReq := httptest.NewRequest(http.MethodGet, loginURL, nil)
	loginReq.Host = requestHost()
	loginRec := httptest.NewRecorder()
	server.Handler().ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusFound {
		t.Fatalf("GET %s status = %d, want 302: %s", loginURL, loginRec.Code, loginRec.Body.String())
	}
	txCookie := findCookie(loginRec, oidcTxCookieName)
	if txCookie == nil || !txCookie.HttpOnly || txCookie.SameSite != http.SameSiteLaxMode || txCookie.Path != oidcCallbackPath {
		t.Fatalf("unexpected tx cookie: %+v", txCookie)
	}

	code, state := provider.issueCode(loginRec.Header().Get("Location"))
	cbReq := httptest.NewRequest(http.MethodGet, oidcCallbackPath+"?code="+url.QueryEscape(code)+"&state="+url.QueryEscape(state), nil)
	cbReq.Host = requestHost()
	cbReq.AddCookie(txCookie)
	cbRec := httptest.NewRecorder()
	server.Handler().ServeHTTP(cbRec, cbReq)
	return cbRec
}

func TestOIDCEndToEndConfidentialRS256(t *testing.T) {
	provider := newMockOIDCProvider(t, "RS256")
	provider.requireSecret = "client-secret-value"
	provider.authMethods = []string{"client_secret_basic"}

	server, store := newOIDCTestServer(t, Config{
		OIDCIssuerURL:     provider.server.URL,
		OIDCClientID:      "tokemon-client",
		OIDCClientSecret:  "client-secret-value",
		OIDCProviderName:  "Pocket ID",
		OIDCAllowedEmails: []string{"user@example.com"},
	})
	seedOneEvent(t, store)

	// Unauthenticated HTML visit redirects to /login?next=/analytics.
	anonReq := httptest.NewRequest(http.MethodGet, "/analytics", nil)
	anonReq.Header.Set("Accept", "text/html")
	anonRec := httptest.NewRecorder()
	server.Handler().ServeHTTP(anonRec, anonReq)
	if anonRec.Code != http.StatusSeeOther || anonRec.Header().Get("Location") != "/login?next=%2Fanalytics" {
		t.Fatalf("anon redirect = %d %q", anonRec.Code, anonRec.Header().Get("Location"))
	}

	// /login renders Pocket ID button only (no password form).
	loginPageRec := httptest.NewRecorder()
	server.Handler().ServeHTTP(loginPageRec, httptest.NewRequest(http.MethodGet, "/login?next=%2Fanalytics", nil))
	if loginPageRec.Code != http.StatusOK {
		t.Fatalf("/login status = %d", loginPageRec.Code)
	}
	loginBody := loginPageRec.Body.String()
	if !strings.Contains(loginBody, "Sign in with Pocket ID") {
		t.Fatalf("missing Pocket ID button in login page")
	}
	if !strings.Contains(loginBody, `href="/auth/oidc/login?next=%2Fanalytics"`) {
		t.Fatalf("missing OIDC next href in login page")
	}
	if strings.Contains(loginBody, `name="password"`) {
		t.Fatalf("unexpected password form in OIDC-only mode")
	}

	// Complete OIDC flow.
	cbRec := runOIDCFlow(t, server, provider, "/analytics")
	if cbRec.Code != http.StatusSeeOther || cbRec.Header().Get("Location") != "/analytics" {
		t.Fatalf("callback = %d %q: %s", cbRec.Code, cbRec.Header().Get("Location"), cbRec.Body.String())
	}
	clearedTx := findCookie(cbRec, oidcTxCookieName)
	if clearedTx == nil || clearedTx.MaxAge != -1 {
		t.Fatalf("tx cookie not cleared: %+v", clearedTx)
	}
	session := findCookie(cbRec, sessionCookieName)
	if session == nil || session.Value == "" || !session.HttpOnly || session.SameSite != http.SameSiteLaxMode {
		t.Fatalf("missing/invalid session cookie: %+v", session)
	}

	// Session cookie grants dashboard access and /settings reports Pocket ID (OIDC).
	authedReq := httptest.NewRequest(http.MethodGet, "/settings", nil)
	authedReq.AddCookie(session)
	authedRec := httptest.NewRecorder()
	server.Handler().ServeHTTP(authedRec, authedReq)
	if authedRec.Code != http.StatusOK {
		t.Fatalf("authenticated /settings status = %d", authedRec.Code)
	}
	if !strings.Contains(authedRec.Body.String(), "Pocket ID (OIDC)") {
		t.Errorf("settings missing Pocket ID (OIDC) auth mode")
	}

	// Logout clears session cookie.
	logoutReq := httptest.NewRequest(http.MethodPost, "/logout", strings.NewReader("csrf_token="+url.QueryEscape(server.csrfToken())))
	logoutReq.Host = requestHost()
	logoutReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	logoutReq.AddCookie(session)
	sameOriginReferer(logoutReq)
	logoutRec := httptest.NewRecorder()
	server.Handler().ServeHTTP(logoutRec, logoutReq)
	if logoutRec.Code != http.StatusSeeOther || logoutRec.Header().Get("Location") != "/login" {
		t.Fatalf("logout = %d %q", logoutRec.Code, logoutRec.Header().Get("Location"))
	}
	if cleared := findCookie(logoutRec, sessionCookieName); cleared == nil || cleared.MaxAge != -1 {
		t.Fatalf("session cookie not cleared on logout: %+v", cleared)
	}
}

func TestOIDCPublicClientES256AndEdDSA(t *testing.T) {
	for _, alg := range []string{"ES256", "EdDSA"} {
		t.Run(alg, func(t *testing.T) {
			provider := newMockOIDCProvider(t, alg)
			server, _ := newOIDCTestServer(t, Config{
				OIDCIssuerURL: provider.server.URL,
				OIDCClientID:  "tokemon-client",
			})
			cbRec := runOIDCFlow(t, server, provider, "/sessions")
			if cbRec.Code != http.StatusSeeOther || cbRec.Header().Get("Location") != "/sessions" {
				t.Fatalf("%s flow failed: %d %q", alg, cbRec.Code, cbRec.Header().Get("Location"))
			}
			if findCookie(cbRec, sessionCookieName) == nil {
				t.Fatalf("%s missing session cookie", alg)
			}
		})
	}
}

func TestOIDCJWKSKeyRotationRefreshesOnUnknownKid(t *testing.T) {
	provider := newMockOIDCProvider(t, "RS256")
	server, _ := newOIDCTestServer(t, Config{
		OIDCIssuerURL: provider.server.URL,
		OIDCClientID:  "tokemon-client",
	})
	// Prime discovery + initial JWKS (kid="key-1").
	if cb := runOIDCFlow(t, server, provider, "/"); cb.Code != http.StatusSeeOther {
		t.Fatalf("initial flow failed: %d", cb.Code)
	}
	// Backdate last fetch past cooldown and rotate provider key to "key-2".
	server.oidc.mu.Lock()
	server.oidc.jwksLastFetch = time.Now().Add(-time.Minute)
	server.oidc.mu.Unlock()
	provider.setSigningKey(t, "RS256", "key-2")

	cb := runOIDCFlow(t, server, provider, "/")
	if cb.Code != http.StatusSeeOther {
		t.Fatalf("rotated-key flow failed: %d: %s", cb.Code, cb.Body.String())
	}
	provider.mu.Lock()
	fetches := provider.jwksRequests
	provider.mu.Unlock()
	if fetches != 2 {
		t.Fatalf("jwks fetch count = %d, want 2", fetches)
	}
}

func TestOIDCAllowlistsAndUserinfoFallback(t *testing.T) {
	t.Run("groups scope auto-added and userinfo fallback", func(t *testing.T) {
		provider := newMockOIDCProvider(t, "RS256")
		provider.omitGroupsInJWT = true
		provider.omitEmailInJWT = true
		server, _ := newOIDCTestServer(t, Config{
			OIDCIssuerURL:     provider.server.URL,
			OIDCClientID:      "tokemon-client",
			OIDCAllowedEmails: []string{"user@example.com"},
			OIDCAllowedGroups: []string{"ops"},
		})
		cb := runOIDCFlow(t, server, provider, "/")
		if cb.Code != http.StatusSeeOther {
			t.Fatalf("userinfo fallback flow failed: %d: %s", cb.Code, cb.Body.String())
		}
		scopes := strings.Fields(provider.lastAuthQuery.Get("scope"))
		if !slices.Contains(scopes, "groups") {
			t.Fatalf("expected groups scope to be requested automatically, got %v", scopes)
		}
	})

	t.Run("unverified email rejected with 403", func(t *testing.T) {
		provider := newMockOIDCProvider(t, "RS256")
		provider.claimsOverride = func(claims map[string]any) {
			claims["email_verified"] = false
		}
		server, _ := newOIDCTestServer(t, Config{
			OIDCIssuerURL:     provider.server.URL,
			OIDCClientID:      "tokemon-client",
			OIDCAllowedEmails: []string{"user@example.com"},
		})
		cb := runOIDCFlow(t, server, provider, "/")
		if cb.Code != http.StatusForbidden {
			t.Fatalf("unverified email status = %d, want 403", cb.Code)
		}
	})

	t.Run("wrong email rejected with 403", func(t *testing.T) {
		provider := newMockOIDCProvider(t, "RS256")
		server, _ := newOIDCTestServer(t, Config{
			OIDCIssuerURL:     provider.server.URL,
			OIDCClientID:      "tokemon-client",
			OIDCAllowedEmails: []string{"admin@example.com"},
		})
		cb := runOIDCFlow(t, server, provider, "/")
		if cb.Code != http.StatusForbidden {
			t.Fatalf("non-listed email status = %d, want 403", cb.Code)
		}
	})

	t.Run("wrong group rejected with 403", func(t *testing.T) {
		provider := newMockOIDCProvider(t, "RS256")
		server, _ := newOIDCTestServer(t, Config{
			OIDCIssuerURL:     provider.server.URL,
			OIDCClientID:      "tokemon-client",
			OIDCAllowedGroups: []string{"admins"},
		})
		cb := runOIDCFlow(t, server, provider, "/")
		if cb.Code != http.StatusForbidden {
			t.Fatalf("non-listed group status = %d, want 403", cb.Code)
		}
	})
}

func TestOIDCSecurityFailureModes(t *testing.T) {
	t.Run("state mismatch and missing tx cookie", func(t *testing.T) {
		provider := newMockOIDCProvider(t, "RS256")
		server, _ := newOIDCTestServer(t, Config{
			OIDCIssuerURL: provider.server.URL,
			OIDCClientID:  "tokemon-client",
		})

		// Missing tx cookie.
		rec := httptest.NewRecorder()
		server.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, oidcCallbackPath+"?code=abc&state=xyz", nil))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("missing tx status = %d, want 400", rec.Code)
		}

		// Bad state.
		loginRec := httptest.NewRecorder()
		loginReq := httptest.NewRequest(http.MethodGet, "/auth/oidc/login", nil)
		loginReq.Host = requestHost()
		server.Handler().ServeHTTP(loginRec, loginReq)
		txCookie := findCookie(loginRec, oidcTxCookieName)
		code, _ := provider.issueCode(loginRec.Header().Get("Location"))

		badStateReq := httptest.NewRequest(http.MethodGet, oidcCallbackPath+"?code="+url.QueryEscape(code)+"&state=wrong", nil)
		badStateReq.AddCookie(txCookie)
		badStateRec := httptest.NewRecorder()
		server.Handler().ServeHTTP(badStateRec, badStateReq)
		if badStateRec.Code != http.StatusBadRequest {
			t.Fatalf("bad state status = %d, want 400", badStateRec.Code)
		}
	})

	t.Run("IdP error and open redirect clamping", func(t *testing.T) {
		provider := newMockOIDCProvider(t, "RS256")
		server, _ := newOIDCTestServer(t, Config{
			OIDCIssuerURL: provider.server.URL,
			OIDCClientID:  "tokemon-client",
		})
		errRec := httptest.NewRecorder()
		server.Handler().ServeHTTP(errRec, httptest.NewRequest(http.MethodGet, oidcCallbackPath+"?error=access_denied", nil))
		if errRec.Code != http.StatusUnauthorized {
			t.Fatalf("idp error status = %d, want 401", errRec.Code)
		}

		cbRec := runOIDCFlow(t, server, provider, "//evil.example/steal")
		if cbRec.Code != http.StatusSeeOther || cbRec.Header().Get("Location") != "/" {
			t.Fatalf("open redirect not clamped: %d %q", cbRec.Code, cbRec.Header().Get("Location"))
		}
	})

	t.Run("rejected JWT claims and algorithms", func(t *testing.T) {
		cases := []struct {
			name     string
			override func(p *mockOIDCProvider, claims map[string]any)
			badAlg   string
		}{
			{name: "wrong iss", override: func(_ *mockOIDCProvider, c map[string]any) { c["iss"] = "https://other.example" }},
			{name: "wrong aud", override: func(_ *mockOIDCProvider, c map[string]any) { c["aud"] = "other-client" }},
			{name: "multi aud wrong azp", override: func(_ *mockOIDCProvider, c map[string]any) {
				c["aud"] = []string{"tokemon-client", "other"}
				c["azp"] = "other"
			}},
			{name: "expired exp", override: func(_ *mockOIDCProvider, c map[string]any) { c["exp"] = time.Now().Add(-5 * time.Minute).Unix() }},
			{name: "future nbf", override: func(_ *mockOIDCProvider, c map[string]any) { c["nbf"] = time.Now().Add(5 * time.Minute).Unix() }},
			{name: "wrong nonce", override: func(_ *mockOIDCProvider, c map[string]any) { c["nonce"] = "tampered" }},
			{name: "alg none", badAlg: "none"},
			{name: "alg HS256", badAlg: "HS256"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				provider := newMockOIDCProvider(t, "RS256")
				if tc.badAlg != "" {
					provider.mu.Lock()
					provider.alg = tc.badAlg
					provider.kid = ""
					provider.mu.Unlock()
				}
				if tc.override != nil {
					provider.claimsOverride = func(c map[string]any) { tc.override(provider, c) }
				}
				server, _ := newOIDCTestServer(t, Config{
					OIDCIssuerURL: provider.server.URL,
					OIDCClientID:  "tokemon-client",
				})
				cb := runOIDCFlow(t, server, provider, "/")
				if cb.Code != http.StatusUnauthorized {
					t.Fatalf("%s status = %d, want 401", tc.name, cb.Code)
				}
				if findCookie(cb, sessionCookieName) != nil {
					t.Fatalf("%s unexpectedly minted session cookie", tc.name)
				}
			})
		}
	})
}

func TestOIDCConfigValidationCoexistenceAndDisabled404(t *testing.T) {
	store, err := database.Open(filepath.Join(t.TempDir(), "tokemon.db"), emptyCatalogForAuth())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })

	invalidConfigs := []Config{
		{IngestToken: "s", OIDCIssuerURL: "https://id.example"},
		{IngestToken: "s", OIDCClientID: "cid"},
		{IngestToken: "s", OIDCClientSecret: "sec"},
		{IngestToken: "s", OIDCRedirectURL: "https://tokemon.example/auth/oidc/callback"},
		{IngestToken: "s", OIDCAllowedEmails: []string{"a@example.com"}},
		{IngestToken: "s", OIDCAllowedGroups: []string{"ops"}},
		{IngestToken: "s", OIDCIssuerURL: "ftp://id.example", OIDCClientID: "cid"},
		{IngestToken: "s", OIDCIssuerURL: "https://id.example", OIDCClientID: "cid", OIDCRedirectURL: "not-a-url"},
	}
	for i, cfg := range invalidConfigs {
		if _, err := NewWithConfig(store, cfg); err == nil {
			t.Errorf("case %d: expected config validation error, got nil", i)
		}
	}

	// Disabled OIDC routes return 404.
	bare, _ := newOIDCTestServer(t, Config{})
	for _, route := range []string{"/auth/oidc/login", "/auth/oidc/callback"} {
		rec := httptest.NewRecorder()
		bare.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, route, nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s without OIDC status = %d, want 404", route, rec.Code)
		}
	}

	// Coexistence with password account + rotation invalidation.
	provider := newMockOIDCProvider(t, "RS256")
	hash, err := bcrypt.GenerateFromPassword([]byte("hunter2"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	both, _ := newOIDCTestServer(t, Config{
		OIDCIssuerURL:         provider.server.URL,
		OIDCClientID:          "tokemon-client",
		OIDCProviderName:      "Pocket ID",
		DashboardUsername:     "ops",
		DashboardPasswordHash: hash,
	})
	loginRec := httptest.NewRecorder()
	both.Handler().ServeHTTP(loginRec, httptest.NewRequest(http.MethodGet, "/login", nil))
	body := loginRec.Body.String()
	if !strings.Contains(body, "Sign in with Pocket ID") || !strings.Contains(body, `name="password"`) {
		t.Fatalf("expected both SSO button and password form on /login")
	}

	cb := runOIDCFlow(t, both, provider, "/")
	session := findCookie(cb, sessionCookieName)
	if session == nil {
		t.Fatal("missing session cookie")
	}
	settingsReq := httptest.NewRequest(http.MethodGet, "/settings", nil)
	settingsReq.AddCookie(session)
	settingsRec := httptest.NewRecorder()
	both.Handler().ServeHTTP(settingsRec, settingsReq)
	if !strings.Contains(settingsRec.Body.String(), "Password / Pocket ID (OIDC)") {
		t.Errorf("settings missing combined auth mode")
	}

	// Changing OIDC allowlist rotates fingerprint and rejects old session cookie.
	rotated, _ := newOIDCTestServer(t, Config{
		OIDCIssuerURL:         provider.server.URL,
		OIDCClientID:          "tokemon-client",
		OIDCProviderName:      "Pocket ID",
		OIDCAllowedEmails:     []string{"other@example.com"},
		DashboardUsername:     "ops",
		DashboardPasswordHash: hash,
	})
	rotReq := httptest.NewRequest(http.MethodGet, "/analytics", nil)
	rotReq.AddCookie(session)
	rotRec := httptest.NewRecorder()
	rotated.Handler().ServeHTTP(rotRec, rotReq)
	if rotRec.Code == http.StatusOK {
		t.Fatalf("old OIDC session cookie remained valid after allowlist change")
	}
}

func TestOIDCCanonicalRedirectAndTrustedHTTPSProxy(t *testing.T) {
	provider := newMockOIDCProvider(t, "RS256")
	server, _ := newOIDCTestServer(t, Config{
		OIDCIssuerURL:          provider.server.URL,
		OIDCClientID:           "tokemon-client",
		OIDCRedirectURL:        "https://tokemon.example.ts.net:8444/auth/oidc/callback",
		TrustedHTTPSProxyCIDRs: []string{"192.168.172.0/24"},
	})

	// Starting OIDC on an alternate host (e.g. plain-HTTP ingest IP) bounces
	// once to the configured callback origin before setting tokemon_oidc_tx so
	// the cookie is bound to the callback host.
	altReq := httptest.NewRequest(http.MethodGet, "/auth/oidc/login?next=%2Fanalytics", nil)
	altReq.Host = "100.89.197.43:18787"
	altRec := httptest.NewRecorder()
	server.Handler().ServeHTTP(altRec, altReq)
	if altRec.Code != http.StatusFound {
		t.Fatalf("cross-host OIDC start status = %d, want 302", altRec.Code)
	}
	wantHop := "https://tokemon.example.ts.net:8444/auth/oidc/login?canonical=1&next=%2Fanalytics"
	if got := altRec.Header().Get("Location"); got != wantHop {
		t.Fatalf("cross-host OIDC start Location = %q, want %q", got, wantHop)
	}
	if findCookie(altRec, oidcTxCookieName) != nil {
		t.Fatal("cross-host hop unexpectedly set tx cookie on non-callback host")
	}

	// Following the hop on the canonical HTTPS origin behind TrustedHTTPSProxyCIDRs
	// sets a Secure tx cookie and redirects to the IdP without looping.
	canonReq := httptest.NewRequest(http.MethodGet, "/auth/oidc/login?canonical=1&next=%2Fanalytics", nil)
	canonReq.Host = "tokemon.example.ts.net:8444"
	canonReq.RemoteAddr = "192.168.172.1:50000"
	canonReq.Header.Set("X-Forwarded-Proto", "https")
	canonRec := httptest.NewRecorder()
	server.Handler().ServeHTTP(canonRec, canonReq)
	if canonRec.Code != http.StatusFound {
		t.Fatalf("canonical OIDC start status = %d, want 302", canonRec.Code)
	}
	if !strings.HasPrefix(canonRec.Header().Get("Location"), provider.server.URL) {
		t.Fatalf("canonical OIDC start Location = %q, want IdP prefix %q", canonRec.Header().Get("Location"), provider.server.URL)
	}
	txCookie := findCookie(canonRec, oidcTxCookieName)
	if txCookie == nil || !txCookie.Secure {
		t.Fatalf("tx cookie missing or not Secure behind TrustedHTTPSProxyCIDRs: %+v", txCookie)
	}

	// Completing the callback behind TrustedHTTPSProxyCIDRs mints a Secure session cookie.
	code, state := provider.issueCode(canonRec.Header().Get("Location"))
	cbReq := httptest.NewRequest(http.MethodGet, oidcCallbackPath+"?code="+url.QueryEscape(code)+"&state="+url.QueryEscape(state), nil)
	cbReq.Host = "tokemon.example.ts.net:8444"
	cbReq.RemoteAddr = "192.168.172.1:50001"
	cbReq.Header.Set("X-Forwarded-Proto", "https")
	cbReq.AddCookie(txCookie)
	cbRec := httptest.NewRecorder()
	server.Handler().ServeHTTP(cbRec, cbReq)
	if cbRec.Code != http.StatusSeeOther || cbRec.Header().Get("Location") != "/analytics" {
		t.Fatalf("callback = %d %q: %s", cbRec.Code, cbRec.Header().Get("Location"), cbRec.Body.String())
	}
	session := findCookie(cbRec, sessionCookieName)
	if session == nil || !session.Secure {
		t.Fatalf("session cookie missing or not Secure behind TrustedHTTPSProxyCIDRs: %+v", session)
	}

	// Guard against redirect loops even if a proxy rewrites Host.
	loopReq := httptest.NewRequest(http.MethodGet, "/auth/oidc/login?canonical=1", nil)
	loopReq.Host = "127.0.0.1:8080"
	loopRec := httptest.NewRecorder()
	server.Handler().ServeHTTP(loopRec, loopReq)
	if loopRec.Code != http.StatusFound || !strings.HasPrefix(loopRec.Header().Get("Location"), provider.server.URL) {
		t.Fatalf("canonical=1 looped instead of redirecting to IdP: %d %q", loopRec.Code, loopRec.Header().Get("Location"))
	}
}
