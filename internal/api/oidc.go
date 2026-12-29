package api

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	oidcTxCookieName      = "tokemon_oidc_tx"
	oidcCallbackPath      = "/auth/oidc/callback"
	oidcTxTTL             = 10 * time.Minute
	oidcCacheTTL          = 15 * time.Minute
	oidcJWKSRefreshWindow = 30 * time.Second
	oidcMaxResponseBytes  = 1 << 20
	oidcClockSkewSeconds  = 60
)

var (
	errOIDCDiscovery    = errors.New("oidc discovery failed")
	errOIDCVerification = errors.New("oidc verification failed")
	errOIDCUnauthorized = errors.New("oidc identity not authorized")
)

func (c Config) oidcEnabled() bool {
	return strings.TrimSpace(c.OIDCIssuerURL) != "" && strings.TrimSpace(c.OIDCClientID) != ""
}

func (c Config) validateOIDCConfig() error {
	issuer := strings.TrimSpace(c.OIDCIssuerURL)
	clientID := strings.TrimSpace(c.OIDCClientID)
	hasExtra := strings.TrimSpace(c.OIDCClientSecret) != "" ||
		strings.TrimSpace(c.OIDCRedirectURL) != "" ||
		len(c.OIDCAllowedEmails) > 0 ||
		len(c.OIDCAllowedGroups) > 0

	if issuer == "" && clientID == "" {
		if hasExtra {
			return errors.New("TOKEMON_OIDC_ISSUER_URL and TOKEMON_OIDC_CLIENT_ID must be set together to enable OIDC authentication")
		}
		return nil
	}
	if issuer == "" || clientID == "" {
		return errors.New("TOKEMON_OIDC_ISSUER_URL and TOKEMON_OIDC_CLIENT_ID must be set together")
	}
	if err := validateAlertURL("TOKEMON_OIDC_ISSUER_URL", issuer); err != nil {
		return err
	}
	if redirect := strings.TrimSpace(c.OIDCRedirectURL); redirect != "" {
		if err := validateAlertURL("TOKEMON_OIDC_REDIRECT_URL", redirect); err != nil {
			return err
		}
	}
	return nil
}

func normalizeOIDCScopes(scopes []string, allowedGroups []string) []string {
	var raw []string
	if len(scopes) == 0 {
		raw = []string{"openid", "profile", "email"}
	} else {
		raw = make([]string, 0, len(scopes)+2)
		raw = append(raw, scopes...)
	}
	out := make([]string, 0, len(raw)+2)
	add := func(scope string) {
		scope = strings.TrimSpace(scope)
		if scope == "" || slices.Contains(out, scope) {
			return
		}
		out = append(out, scope)
	}
	add("openid")
	for _, scope := range raw {
		add(scope)
	}
	if len(allowedGroups) > 0 {
		add("groups")
	}
	return out
}

func normalizeLowerList(values []string) []string {
	out := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.ToLower(strings.TrimSpace(value))
		if value == "" || slices.Contains(out, value) {
			continue
		}
		out = append(out, value)
	}
	return out
}

func normalizeTrimmedList(values []string) []string {
	out := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" || slices.Contains(out, value) {
			continue
		}
		out = append(out, value)
	}
	return out
}

// oidcSessionFingerprint binds an OIDC session cookie to the active OIDC
// provider, client, and allowlists so changing any of them invalidates
// outstanding OIDC sessions.
func oidcSessionFingerprint(issuer, clientID string, allowedEmails, allowedGroups []string) []byte {
	emails := append([]string(nil), allowedEmails...)
	groups := append([]string(nil), allowedGroups...)
	sort.Strings(emails)
	sort.Strings(groups)

	digest := sha256.New()
	_, _ = digest.Write([]byte("tokemon/oidc-fingerprint/v1"))
	_, _ = digest.Write([]byte{0})
	_, _ = digest.Write([]byte(strings.TrimRight(strings.TrimSpace(issuer), "/")))
	_, _ = digest.Write([]byte{0})
	_, _ = digest.Write([]byte(strings.TrimSpace(clientID)))
	_, _ = digest.Write([]byte{0})
	_, _ = digest.Write([]byte(strings.Join(emails, "\x1f")))
	_, _ = digest.Write([]byte{0})
	_, _ = digest.Write([]byte(strings.Join(groups, "\x1f")))
	return digest.Sum(nil)[:sessionFingerprintBytes]
}

type oidcDiscovery struct {
	Issuer                            string   `json:"issuer"`
	AuthorizationEndpoint             string   `json:"authorization_endpoint"`
	TokenEndpoint                     string   `json:"token_endpoint"`
	UserInfoEndpoint                  string   `json:"userinfo_endpoint"`
	JWKSURI                           string   `json:"jwks_uri"`
	TokenEndpointAuthMethodsSupported []string `json:"token_endpoint_auth_methods_supported"`
}

type oidcJWK struct {
	Kty string `json:"kty"`
	Use string `json:"use"`
	Alg string `json:"alg"`
	Kid string `json:"kid"`
	Crv string `json:"crv"`
	N   string `json:"n"`
	E   string `json:"e"`
	X   string `json:"x"`
	Y   string `json:"y"`
}

type oidcJWKS struct {
	Keys []oidcJWK `json:"keys"`
}

type oidcClient struct {
	issuerURL     string
	clientID      string
	clientSecret  string
	redirectURL   string
	providerName  string
	scopes        []string
	allowedEmails []string
	allowedGroups []string
	httpClient    *http.Client
	txSecret      []byte
	fingerprint   []byte
	now           func() time.Time

	mu              sync.Mutex
	discovery       *oidcDiscovery
	discoveryExpiry time.Time
	jwks            []oidcJWK
	jwksExpiry      time.Time
	jwksLastFetch   time.Time
}

func newOIDCClient(cfg Config, sessionSecret []byte) *oidcClient {
	mac := hmac.New(sha256.New, sessionSecret)
	_, _ = mac.Write([]byte("tokemon/oidc-tx/v1"))
	txSecret := mac.Sum(nil)

	client := cfg.OIDCHTTPClient
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	providerName := strings.TrimSpace(cfg.OIDCProviderName)
	if providerName == "" {
		providerName = "SSO"
	}
	return &oidcClient{
		issuerURL:     strings.TrimSpace(cfg.OIDCIssuerURL),
		clientID:      strings.TrimSpace(cfg.OIDCClientID),
		clientSecret:  cfg.OIDCClientSecret,
		redirectURL:   strings.TrimSpace(cfg.OIDCRedirectURL),
		providerName:  providerName,
		scopes:        normalizeOIDCScopes(cfg.OIDCScopes, cfg.OIDCAllowedGroups),
		allowedEmails: normalizeLowerList(cfg.OIDCAllowedEmails),
		allowedGroups: normalizeTrimmedList(cfg.OIDCAllowedGroups),
		httpClient:    client,
		txSecret:      txSecret,
		fingerprint:   oidcSessionFingerprint(cfg.OIDCIssuerURL, cfg.OIDCClientID, cfg.OIDCAllowedEmails, cfg.OIDCAllowedGroups),
		now:           time.Now,
	}
}

type oidcTxPayload struct {
	State        string `json:"state"`
	Nonce        string `json:"nonce"`
	CodeVerifier string `json:"code_verifier"`
	RedirectURI  string `json:"redirect_uri"`
	Next         string `json:"next"`
	Exp          int64  `json:"exp"`
}

func randomURLToken(numBytes int) (string, error) {
	buf := make([]byte, numBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func pkceS256Challenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func (c *oidcClient) signTx(payload oidcTxPayload) (string, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	encoded := base64.RawURLEncoding.EncodeToString(raw)
	mac := hmac.New(sha256.New, c.txSecret)
	_, _ = mac.Write([]byte(encoded))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return encoded + "." + sig, nil
}

func (c *oidcClient) verifyTx(value string) (oidcTxPayload, bool) {
	parts := strings.Split(value, ".")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return oidcTxPayload{}, false
	}
	mac := hmac.New(sha256.New, c.txSecret)
	_, _ = mac.Write([]byte(parts[0]))
	expectedSig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	if subtle.ConstantTimeCompare([]byte(parts[1]), []byte(expectedSig)) != 1 {
		return oidcTxPayload{}, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return oidcTxPayload{}, false
	}
	var payload oidcTxPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return oidcTxPayload{}, false
	}
	if payload.State == "" || payload.Nonce == "" || payload.CodeVerifier == "" || payload.RedirectURI == "" {
		return oidcTxPayload{}, false
	}
	if time.Unix(payload.Exp, 0).Before(c.now()) {
		return oidcTxPayload{}, false
	}
	return payload, true
}

func oidcTxCookie(value string, maxAge int, secure bool) *http.Cookie {
	return &http.Cookie{
		Name:     oidcTxCookieName,
		Value:    value,
		Path:     oidcCallbackPath,
		MaxAge:   maxAge,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   secure,
	}
}

func (c *oidcClient) fetchJSON(ctx context.Context, rawURL string, target any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, oidcMaxResponseBytes+1))
	if err != nil {
		return err
	}
	if len(body) > oidcMaxResponseBytes {
		return errors.New("oidc response too large")
	}
	return json.Unmarshal(body, target)
}

func (c *oidcClient) discover(ctx context.Context) (*oidcDiscovery, error) {
	c.mu.Lock()
	if c.discovery != nil && c.now().Before(c.discoveryExpiry) {
		doc := c.discovery
		c.mu.Unlock()
		return doc, nil
	}
	c.mu.Unlock()

	wellKnown := strings.TrimRight(c.issuerURL, "/") + "/.well-known/openid-configuration"
	var doc oidcDiscovery
	if err := c.fetchJSON(ctx, wellKnown, &doc); err != nil {
		return nil, fmt.Errorf("%w: %v", errOIDCDiscovery, err)
	}
	if strings.TrimRight(strings.TrimSpace(doc.Issuer), "/") != strings.TrimRight(c.issuerURL, "/") {
		return nil, fmt.Errorf("%w: issuer mismatch", errOIDCDiscovery)
	}
	if err := validateAlertURL("authorization_endpoint", doc.AuthorizationEndpoint); err != nil {
		return nil, fmt.Errorf("%w: %v", errOIDCDiscovery, err)
	}
	if err := validateAlertURL("token_endpoint", doc.TokenEndpoint); err != nil {
		return nil, fmt.Errorf("%w: %v", errOIDCDiscovery, err)
	}
	if err := validateAlertURL("jwks_uri", doc.JWKSURI); err != nil {
		return nil, fmt.Errorf("%w: %v", errOIDCDiscovery, err)
	}
	if doc.UserInfoEndpoint != "" {
		if err := validateAlertURL("userinfo_endpoint", doc.UserInfoEndpoint); err != nil {
			return nil, fmt.Errorf("%w: %v", errOIDCDiscovery, err)
		}
	}

	c.mu.Lock()
	c.discovery = &doc
	c.discoveryExpiry = c.now().Add(oidcCacheTTL)
	c.mu.Unlock()
	return &doc, nil
}

func (c *oidcClient) getJWKS(ctx context.Context, jwksURI string, forceRefresh bool) ([]oidcJWK, error) {
	now := c.now()
	c.mu.Lock()
	if len(c.jwks) > 0 && now.Before(c.jwksExpiry) {
		if !forceRefresh || now.Sub(c.jwksLastFetch) < oidcJWKSRefreshWindow {
			keys := append([]oidcJWK(nil), c.jwks...)
			c.mu.Unlock()
			return keys, nil
		}
	}
	c.mu.Unlock()

	var set oidcJWKS
	if err := c.fetchJSON(ctx, jwksURI, &set); err != nil {
		return nil, fmt.Errorf("%w: jwks fetch: %v", errOIDCVerification, err)
	}

	c.mu.Lock()
	c.jwks = set.Keys
	c.jwksLastFetch = c.now()
	c.jwksExpiry = c.jwksLastFetch.Add(oidcCacheTTL)
	keys := append([]oidcJWK(nil), c.jwks...)
	c.mu.Unlock()
	return keys, nil
}

type oidcTokenResponse struct {
	AccessToken string `json:"access_token"`
	IDToken     string `json:"id_token"`
	TokenType   string `json:"token_type"`
	Error       string `json:"error"`
}

func (c *oidcClient) exchangeCode(ctx context.Context, doc *oidcDiscovery, code, redirectURI, codeVerifier string) (oidcTokenResponse, error) {
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {redirectURI},
		"code_verifier": {codeVerifier},
	}

	useBasicAuth := false
	if c.clientSecret != "" {
		hasBasic := slices.Contains(doc.TokenEndpointAuthMethodsSupported, "client_secret_basic")
		hasPost := slices.Contains(doc.TokenEndpointAuthMethodsSupported, "client_secret_post")
		if hasBasic && !hasPost {
			useBasicAuth = true
		} else {
			form.Set("client_id", c.clientID)
			form.Set("client_secret", c.clientSecret)
		}
	} else {
		form.Set("client_id", c.clientID)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, doc.TokenEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return oidcTokenResponse{}, fmt.Errorf("%w: %v", errOIDCVerification, err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	if useBasicAuth {
		req.SetBasicAuth(c.clientID, c.clientSecret)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return oidcTokenResponse{}, fmt.Errorf("%w: token request: %v", errOIDCVerification, err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, oidcMaxResponseBytes+1))
	if err != nil {
		return oidcTokenResponse{}, fmt.Errorf("%w: token read: %v", errOIDCVerification, err)
	}
	if len(body) > oidcMaxResponseBytes {
		return oidcTokenResponse{}, fmt.Errorf("%w: token response too large", errOIDCVerification)
	}

	var tokenResp oidcTokenResponse
	if err := json.Unmarshal(body, &tokenResp); err != nil {
		return oidcTokenResponse{}, fmt.Errorf("%w: invalid token JSON", errOIDCVerification)
	}
	if resp.StatusCode != http.StatusOK || tokenResp.Error != "" || tokenResp.IDToken == "" {
		return oidcTokenResponse{}, fmt.Errorf("%w: token exchange rejected", errOIDCVerification)
	}
	return tokenResp, nil
}

type stringOrSlice []string

func (s *stringOrSlice) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" || trimmed == "null" {
		*s = nil
		return nil
	}
	if strings.HasPrefix(trimmed, "[") {
		var list []string
		if err := json.Unmarshal(data, &list); err != nil {
			return err
		}
		*s = list
		return nil
	}
	var single string
	if err := json.Unmarshal(data, &single); err != nil {
		return err
	}
	if single == "" {
		*s = nil
		return nil
	}
	*s = []string{single}
	return nil
}

type oidcIDClaims struct {
	Issuer          string        `json:"iss"`
	Subject         string        `json:"sub"`
	Audience        stringOrSlice `json:"aud"`
	AuthorizedParty string        `json:"azp"`
	ExpiresAt       *int64        `json:"exp"`
	NotBefore       *int64        `json:"nbf"`
	Nonce           string        `json:"nonce"`
	Email           string        `json:"email"`
	EmailVerified   *bool         `json:"email_verified"`
	Groups          stringOrSlice `json:"groups"`
}

type oidcJWTHeader struct {
	Alg string `json:"alg"`
	Kid string `json:"kid"`
}

func (c *oidcClient) verifyIDToken(ctx context.Context, doc *oidcDiscovery, rawToken, expectedNonce string) (oidcIDClaims, error) {
	parts := strings.Split(rawToken, ".")
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return oidcIDClaims{}, fmt.Errorf("%w: malformed jwt", errOIDCVerification)
	}
	headerBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return oidcIDClaims{}, fmt.Errorf("%w: malformed jwt header", errOIDCVerification)
	}
	var header oidcJWTHeader
	if err := json.Unmarshal(headerBytes, &header); err != nil {
		return oidcIDClaims{}, fmt.Errorf("%w: invalid jwt header", errOIDCVerification)
	}
	if !supportedJWTAlg(header.Alg) {
		return oidcIDClaims{}, fmt.Errorf("%w: unsupported jwt alg", errOIDCVerification)
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return oidcIDClaims{}, fmt.Errorf("%w: malformed jwt signature", errOIDCVerification)
	}
	signingInput := []byte(parts[0] + "." + parts[1])

	keys, err := c.getJWKS(ctx, doc.JWKSURI, false)
	if err != nil {
		return oidcIDClaims{}, err
	}
	verified := verifyWithMatchingKeys(keys, header, signingInput, sig)
	if !verified && header.Kid != "" && !hasKeyID(keys, header.Kid) {
		if refreshed, err := c.getJWKS(ctx, doc.JWKSURI, true); err == nil {
			verified = verifyWithMatchingKeys(refreshed, header, signingInput, sig)
		}
	}
	if !verified {
		return oidcIDClaims{}, fmt.Errorf("%w: signature verification failed", errOIDCVerification)
	}

	payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return oidcIDClaims{}, fmt.Errorf("%w: malformed jwt claims", errOIDCVerification)
	}
	var claims oidcIDClaims
	if err := json.Unmarshal(payloadBytes, &claims); err != nil {
		return oidcIDClaims{}, fmt.Errorf("%w: invalid jwt claims", errOIDCVerification)
	}

	if strings.TrimRight(strings.TrimSpace(claims.Issuer), "/") != strings.TrimRight(strings.TrimSpace(doc.Issuer), "/") {
		return oidcIDClaims{}, fmt.Errorf("%w: iss mismatch", errOIDCVerification)
	}
	if strings.TrimSpace(claims.Subject) == "" {
		return oidcIDClaims{}, fmt.Errorf("%w: missing sub", errOIDCVerification)
	}
	if !slices.Contains(claims.Audience, c.clientID) {
		return oidcIDClaims{}, fmt.Errorf("%w: aud mismatch", errOIDCVerification)
	}
	if len(claims.Audience) > 1 && claims.AuthorizedParty != c.clientID {
		return oidcIDClaims{}, fmt.Errorf("%w: azp mismatch", errOIDCVerification)
	}
	nowUnix := c.now().Unix()
	if claims.ExpiresAt == nil || nowUnix > *claims.ExpiresAt+oidcClockSkewSeconds {
		return oidcIDClaims{}, fmt.Errorf("%w: token expired", errOIDCVerification)
	}
	if claims.NotBefore != nil && nowUnix+oidcClockSkewSeconds < *claims.NotBefore {
		return oidcIDClaims{}, fmt.Errorf("%w: token not yet valid", errOIDCVerification)
	}
	if !constantTimeEqual(claims.Nonce, expectedNonce) {
		return oidcIDClaims{}, fmt.Errorf("%w: nonce mismatch", errOIDCVerification)
	}
	return claims, nil
}

func hasKeyID(keys []oidcJWK, kid string) bool {
	for _, key := range keys {
		if key.Kid == kid {
			return true
		}
	}
	return false
}

func supportedJWTAlg(alg string) bool {
	switch alg {
	case "RS256", "RS384", "RS512", "ES256", "ES384", "ES512", "EdDSA":
		return true
	default:
		return false
	}
}

func verifyWithMatchingKeys(keys []oidcJWK, header oidcJWTHeader, signingInput, sig []byte) bool {
	for _, key := range keys {
		if header.Kid != "" && key.Kid != header.Kid {
			continue
		}
		if key.Use != "" && key.Use != "sig" {
			continue
		}
		if key.Alg != "" && key.Alg != header.Alg {
			continue
		}
		if verifyJWKSignature(key, header.Alg, signingInput, sig) {
			return true
		}
	}
	return false
}

func verifyJWKSignature(key oidcJWK, alg string, signingInput, sig []byte) bool {
	switch alg {
	case "RS256", "RS384", "RS512":
		if key.Kty != "RSA" {
			return false
		}
		pub, err := parseRSAPublicKey(key)
		if err != nil {
			return false
		}
		hashAlg, newHash := rsaHash(alg)
		h := newHash()
		_, _ = h.Write(signingInput)
		return rsa.VerifyPKCS1v15(pub, hashAlg, h.Sum(nil), sig) == nil
	case "ES256", "ES384", "ES512":
		if key.Kty != "EC" {
			return false
		}
		pub, coordLen, newHash, err := parseECPublicKey(key, alg)
		if err != nil || len(sig) != 2*coordLen {
			return false
		}
		h := newHash()
		_, _ = h.Write(signingInput)
		r := new(big.Int).SetBytes(sig[:coordLen])
		s := new(big.Int).SetBytes(sig[coordLen:])
		return ecdsa.Verify(pub, h.Sum(nil), r, s)
	case "EdDSA":
		if key.Kty != "OKP" || key.Crv != "Ed25519" {
			return false
		}
		raw, err := base64.RawURLEncoding.DecodeString(key.X)
		if err != nil || len(raw) != ed25519.PublicKeySize {
			return false
		}
		return ed25519.Verify(ed25519.PublicKey(raw), signingInput, sig)
	default:
		return false
	}
}

func rsaHash(alg string) (crypto.Hash, func() hash.Hash) {
	switch alg {
	case "RS384":
		return crypto.SHA384, sha512.New384
	case "RS512":
		return crypto.SHA512, sha512.New
	default:
		return crypto.SHA256, sha256.New
	}
}

func parseRSAPublicKey(key oidcJWK) (*rsa.PublicKey, error) {
	nBytes, err := base64.RawURLEncoding.DecodeString(key.N)
	if err != nil || len(nBytes) == 0 {
		return nil, errors.New("invalid rsa n")
	}
	eBytes, err := base64.RawURLEncoding.DecodeString(key.E)
	if err != nil || len(eBytes) == 0 || len(eBytes) > 8 {
		return nil, errors.New("invalid rsa e")
	}
	n := new(big.Int).SetBytes(nBytes)
	e := new(big.Int).SetBytes(eBytes)
	if n.Sign() <= 0 || !e.IsInt64() || e.Int64() < 3 {
		return nil, errors.New("invalid rsa parameters")
	}
	return &rsa.PublicKey{N: n, E: int(e.Int64())}, nil
}

func parseECPublicKey(key oidcJWK, alg string) (*ecdsa.PublicKey, int, func() hash.Hash, error) {
	var curve elliptic.Curve
	var expectedCrv string
	var coordLen int
	var newHash func() hash.Hash

	switch alg {
	case "ES256":
		curve = elliptic.P256()
		expectedCrv = "P-256"
		coordLen = 32
		newHash = sha256.New
	case "ES384":
		curve = elliptic.P384()
		expectedCrv = "P-384"
		coordLen = 48
		newHash = sha512.New384
	case "ES512":
		curve = elliptic.P521()
		expectedCrv = "P-521"
		coordLen = 66
		newHash = sha512.New
	default:
		return nil, 0, nil, errors.New("unsupported ec alg")
	}
	if key.Crv != expectedCrv {
		return nil, 0, nil, errors.New("ec curve mismatch")
	}
	xBytes, err := base64.RawURLEncoding.DecodeString(key.X)
	if err != nil || len(xBytes) == 0 || len(xBytes) > coordLen {
		return nil, 0, nil, errors.New("invalid ec x")
	}
	yBytes, err := base64.RawURLEncoding.DecodeString(key.Y)
	if err != nil || len(yBytes) == 0 || len(yBytes) > coordLen {
		return nil, 0, nil, errors.New("invalid ec y")
	}
	uncompressed := make([]byte, 1+2*coordLen)
	uncompressed[0] = 0x04
	copy(uncompressed[1+coordLen-len(xBytes):1+coordLen], xBytes)
	copy(uncompressed[1+2*coordLen-len(yBytes):], yBytes)
	pub, err := ecdsa.ParseUncompressedPublicKey(curve, uncompressed)
	if err != nil {
		return nil, 0, nil, errors.New("ec point not on curve")
	}
	return pub, coordLen, newHash, nil
}

type oidcUserInfo struct {
	Subject       string        `json:"sub"`
	Email         string        `json:"email"`
	EmailVerified *bool         `json:"email_verified"`
	Groups        stringOrSlice `json:"groups"`
}

func (c *oidcClient) fetchUserInfo(ctx context.Context, userInfoEndpoint, accessToken string) (oidcUserInfo, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, userInfoEndpoint, nil)
	if err != nil {
		return oidcUserInfo{}, err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Accept", "application/json")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return oidcUserInfo{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return oidcUserInfo{}, fmt.Errorf("userinfo status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, oidcMaxResponseBytes+1))
	if err != nil {
		return oidcUserInfo{}, err
	}
	if len(body) > oidcMaxResponseBytes {
		return oidcUserInfo{}, errors.New("userinfo too large")
	}
	var info oidcUserInfo
	if err := json.Unmarshal(body, &info); err != nil {
		return oidcUserInfo{}, err
	}
	return info, nil
}

func (c *oidcClient) authorizeClaims(ctx context.Context, doc *oidcDiscovery, claims oidcIDClaims, accessToken string) error {
	needEmail := len(c.allowedEmails) > 0 && strings.TrimSpace(claims.Email) == ""
	needGroups := len(c.allowedGroups) > 0 && len(claims.Groups) == 0
	if (needEmail || needGroups) && doc.UserInfoEndpoint != "" && accessToken != "" {
		info, err := c.fetchUserInfo(ctx, doc.UserInfoEndpoint, accessToken)
		if err != nil {
			return fmt.Errorf("%w: userinfo fetch failed", errOIDCVerification)
		}
		if info.Subject != claims.Subject {
			return fmt.Errorf("%w: userinfo sub mismatch", errOIDCVerification)
		}
		if claims.Email == "" {
			claims.Email = info.Email
		}
		if claims.EmailVerified == nil {
			claims.EmailVerified = info.EmailVerified
		}
		if len(claims.Groups) == 0 {
			claims.Groups = info.Groups
		}
	}

	if len(c.allowedEmails) > 0 {
		email := strings.ToLower(strings.TrimSpace(claims.Email))
		if email == "" {
			return errOIDCUnauthorized
		}
		if claims.EmailVerified != nil && !*claims.EmailVerified {
			return errOIDCUnauthorized
		}
		if !slices.Contains(c.allowedEmails, email) {
			return errOIDCUnauthorized
		}
	}
	if len(c.allowedGroups) > 0 {
		matched := false
		for _, group := range claims.Groups {
			if slices.Contains(c.allowedGroups, strings.TrimSpace(group)) {
				matched = true
				break
			}
		}
		if !matched {
			return errOIDCUnauthorized
		}
	}
	return nil
}

func (c *oidcClient) buildAuthURL(doc *oidcDiscovery, redirectURI, state, nonce, codeVerifier string) (string, error) {
	parsed, err := url.Parse(doc.AuthorizationEndpoint)
	if err != nil {
		return "", err
	}
	query := parsed.Query()
	query.Set("response_type", "code")
	query.Set("client_id", c.clientID)
	query.Set("redirect_uri", redirectURI)
	query.Set("scope", strings.Join(c.scopes, " "))
	query.Set("state", state)
	query.Set("nonce", nonce)
	query.Set("code_challenge", pkceS256Challenge(codeVerifier))
	query.Set("code_challenge_method", "S256")
	parsed.RawQuery = query.Encode()
	return parsed.String(), nil
}

func (s *Server) oidcConfigured() bool {
	return s.oidc != nil && s.config.oidcEnabled()
}

func (s *Server) oidcProviderName() string {
	if s.oidc != nil && s.oidc.providerName != "" {
		return s.oidc.providerName
	}
	name := strings.TrimSpace(s.config.OIDCProviderName)
	if name == "" {
		return "SSO"
	}
	return name
}

func (s *Server) oidcRedirectURI(r *http.Request) string {
	if s.oidc != nil && s.oidc.redirectURL != "" {
		return s.oidc.redirectURL
	}
	scheme := "http"
	if r.TLS != nil || s.trustedProxyHTTPS(r) {
		scheme = "https"
	}
	return scheme + "://" + r.Host + oidcCallbackPath
}

// oidcCanonicalLoginURL returns the canonical /auth/oidc/login URL on the
// configured TOKEMON_OIDC_REDIRECT_URL origin when the request arrived on a
// different host (for example, an operator opened the plain-HTTP ingest IP
// while TOKEMON_OIDC_REDIRECT_URL targets an HTTPS reverse-proxy origin).
// Hopping once to the callback host ensures tokemon_oidc_tx is set on the same
// host that will receive /auth/oidc/callback.
func (s *Server) oidcCanonicalLoginURL(r *http.Request, next string) string {
	if s.oidc == nil || s.oidc.redirectURL == "" || r.URL.Query().Get("canonical") == "1" {
		return ""
	}
	reqHost := strings.TrimSpace(r.Host)
	if reqHost == "" {
		return ""
	}
	cbURL, err := url.Parse(s.oidc.redirectURL)
	if err != nil || cbURL.Scheme == "" || cbURL.Host == "" {
		return ""
	}
	reqScheme := "http"
	if r.TLS != nil || s.trustedProxyHTTPS(r) {
		reqScheme = "https"
	}
	if canonicalOriginHost(cbURL.Scheme, cbURL.Host) == canonicalOriginHost(reqScheme, reqHost) {
		return ""
	}
	target := &url.URL{
		Scheme: cbURL.Scheme,
		Host:   cbURL.Host,
		Path:   "/auth/oidc/login",
	}
	q := url.Values{"canonical": {"1"}}
	if safe := safeRedirectPath(next); safe != "/" {
		q.Set("next", safe)
	}
	target.RawQuery = q.Encode()
	return target.String()
}

func (s *Server) oidcLogin(w http.ResponseWriter, r *http.Request) {
	if !s.oidcConfigured() {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	next := safeRedirectPath(r.URL.Query().Get("next"))
	if canonical := s.oidcCanonicalLoginURL(r, next); canonical != "" {
		http.Redirect(w, r, canonical, http.StatusFound)
		return
	}

	doc, err := s.oidc.discover(r.Context())
	if err != nil {
		s.logger.Error("oidc_discovery_failed", "err", err.Error())
		s.renderLoginMessage(w, http.StatusBadGateway, s.csrfToken(), next, "Single sign-on is temporarily unavailable. Try again.")
		return
	}

	state, err := randomURLToken(24)
	if err != nil {
		s.renderLoginMessage(w, http.StatusInternalServerError, s.csrfToken(), next, "Could not start single sign-on. Try again.")
		return
	}
	nonce, err := randomURLToken(24)
	if err != nil {
		s.renderLoginMessage(w, http.StatusInternalServerError, s.csrfToken(), next, "Could not start single sign-on. Try again.")
		return
	}
	codeVerifier, err := randomURLToken(32)
	if err != nil {
		s.renderLoginMessage(w, http.StatusInternalServerError, s.csrfToken(), next, "Could not start single sign-on. Try again.")
		return
	}

	redirectURI := s.oidcRedirectURI(r)
	txValue, err := s.oidc.signTx(oidcTxPayload{
		State:        state,
		Nonce:        nonce,
		CodeVerifier: codeVerifier,
		RedirectURI:  redirectURI,
		Next:         next,
		Exp:          s.oidc.now().Add(oidcTxTTL).Unix(),
	})
	if err != nil {
		s.renderLoginMessage(w, http.StatusInternalServerError, s.csrfToken(), next, "Could not start single sign-on. Try again.")
		return
	}
	authURL, err := s.oidc.buildAuthURL(doc, redirectURI, state, nonce, codeVerifier)
	if err != nil {
		s.logger.Error("oidc_auth_url_failed", "err", err.Error())
		s.renderLoginMessage(w, http.StatusBadGateway, s.csrfToken(), next, "Single sign-on is temporarily unavailable. Try again.")
		return
	}

	http.SetCookie(w, oidcTxCookie(txValue, int(oidcTxTTL/time.Second), s.cookieSecure(r)))
	http.Redirect(w, r, authURL, http.StatusFound)
}

func (s *Server) oidcCallback(w http.ResponseWriter, r *http.Request) {
	if !s.oidcConfigured() {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	http.SetCookie(w, oidcTxCookie("", -1, s.cookieSecure(r)))

	if idpErr := strings.TrimSpace(r.URL.Query().Get("error")); idpErr != "" {
		s.logger.Warn("oidc_idp_error", "error", idpErr)
		s.renderLoginMessage(w, http.StatusUnauthorized, s.csrfToken(), "/", "Sign-in was canceled or denied by the identity provider.")
		return
	}

	txCookie, err := r.Cookie(oidcTxCookieName)
	if err != nil {
		s.logger.Warn("oidc_callback_rejected", "reason", "missing_tx")
		s.renderLoginMessage(w, http.StatusBadRequest, s.csrfToken(), "/", "Sign-in session expired or invalid. Try again.")
		return
	}
	tx, ok := s.oidc.verifyTx(txCookie.Value)
	if !ok {
		s.logger.Warn("oidc_callback_rejected", "reason", "invalid_tx")
		s.renderLoginMessage(w, http.StatusBadRequest, s.csrfToken(), "/", "Sign-in session expired or invalid. Try again.")
		return
	}
	next := safeRedirectPath(tx.Next)

	state := r.URL.Query().Get("state")
	code := strings.TrimSpace(r.URL.Query().Get("code"))
	if !constantTimeEqual(state, tx.State) || code == "" {
		s.logger.Warn("oidc_callback_rejected", "reason", "state_or_code")
		s.renderLoginMessage(w, http.StatusBadRequest, s.csrfToken(), next, "Sign-in session expired or invalid. Try again.")
		return
	}

	doc, err := s.oidc.discover(r.Context())
	if err != nil {
		s.logger.Error("oidc_discovery_failed", "err", err.Error())
		s.renderLoginMessage(w, http.StatusBadGateway, s.csrfToken(), next, "Single sign-on is temporarily unavailable. Try again.")
		return
	}

	tokenResp, err := s.oidc.exchangeCode(r.Context(), doc, code, tx.RedirectURI, tx.CodeVerifier)
	if err != nil {
		s.logger.Warn("oidc_exchange_failed", "err", err.Error())
		s.renderLoginMessage(w, http.StatusUnauthorized, s.csrfToken(), next, "Single sign-on verification failed. Try again.")
		return
	}

	claims, err := s.oidc.verifyIDToken(r.Context(), doc, tokenResp.IDToken, tx.Nonce)
	if err != nil {
		s.logger.Warn("oidc_id_token_rejected", "err", err.Error())
		s.renderLoginMessage(w, http.StatusUnauthorized, s.csrfToken(), next, "Single sign-on verification failed. Try again.")
		return
	}

	if err := s.oidc.authorizeClaims(r.Context(), doc, claims, tokenResp.AccessToken); err != nil {
		if errors.Is(err, errOIDCUnauthorized) {
			s.logger.Warn("oidc_login_denied")
			s.renderLoginMessage(w, http.StatusForbidden, s.csrfToken(), next, "Your account is not authorized to access this dashboard.")
			return
		}
		s.logger.Warn("oidc_claims_failed", "err", err.Error())
		s.renderLoginMessage(w, http.StatusUnauthorized, s.csrfToken(), next, "Single sign-on verification failed. Try again.")
		return
	}

	now := s.oidc.now()
	sessionValue, err := mintSessionCookieValue(s.sessionSecret, now, now.Add(sessionTTL), s.oidc.fingerprint)
	if err != nil {
		s.logger.Error("oidc_session_mint_failed", "err", err.Error())
		s.renderLoginMessage(w, http.StatusInternalServerError, s.csrfToken(), next, "Could not start a session. Try again.")
		return
	}

	s.loginThrottle.recordSuccess(loginLimitKey(r))
	http.SetCookie(w, sessionCookie(sessionValue, int(sessionTTL/time.Second), s.cookieSecure(r)))
	s.logger.Info("oidc_login_succeeded")
	http.Redirect(w, r, next, http.StatusSeeOther)
}
