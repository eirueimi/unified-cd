package controller

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/eirueimi/unified-cd/internal/secrets"
	"github.com/eirueimi/unified-cd/internal/store"
	"golang.org/x/oauth2"
)

// hostRewriteTransport rewrites HTTP requests inside the master container from
// the external issuer URL (e.g. http://localhost:5556) to the internal Docker
// service URL (e.g. http://dex:5556). Redirect URLs sent to the browser are not
// modified (server-side only).
type hostRewriteTransport struct {
	from string
	to   string
	next http.RoundTripper // Uses http.DefaultTransport when nil (can be replaced in tests).
}

func (t *hostRewriteTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	reqURL := req.URL.String()
	if strings.HasPrefix(reqURL, t.from) {
		newReq := req.Clone(req.Context())
		// Replace the from prefix (e.g. http://localhost:8080/dex) with the to prefix
		// (e.g. http://dex:5556/dex). Both include the issuer path /dex, so paths like
		// /dex/.well-known/... and /dex/token are preserved as-is.
		parsed, err := url.Parse(t.to + reqURL[len(t.from):])
		if err != nil {
			return nil, err
		}
		newReq.URL = parsed
		req = newReq
	}
	next := t.next
	if next == nil {
		next = http.DefaultTransport
	}
	return next.RoundTrip(req)
}

const (
	// hostSessionCookieName is the session cookie name when cookies are Secure.
	// The __Host- prefix makes the browser refuse a cookie set over plain HTTP
	// or by a sibling subdomain.
	hostSessionCookieName = "__Host-ucd_session"
	// legacySessionCookieName is the pre-prefix name. It is still what is used
	// with insecureCookies (the prefix requires Secure) and still read so that
	// sessions issued before the upgrade survive it. Remove the legacy read
	// after v0.24.
	legacySessionCookieName = "ucd_session"
)

// sessionCookieName is the name the controller writes the session cookie under.
func (s *Server) sessionCookieName() string {
	if s.cfg.InsecureCookies {
		return legacySessionCookieName
	}
	return hostSessionCookieName
}

// legacySessionAccepted reports whether a session found under the legacy
// cookie name may be used. Every session this code issues with Secure cookies
// is recorded with host_cookie = true and is only ever handed out as
// __Host-ucd_session, so a legacy-named cookie for it was planted (a sibling
// subdomain can set ucd_session, never __Host-ucd_session) and is refused.
// Sessions of earlier releases (host_cookie = false, including those created
// by not yet upgraded replicas during a rolling upgrade) are accepted. With
// insecureCookies the legacy name is the primary name. Remove together with the
// legacy read after v0.24.
func (s *Server) legacySessionAccepted(sess *store.Session) bool {
	return s.cfg.InsecureCookies || !sess.HostCookie
}

// requestSessionCookie returns the session cookie of a request: the prefixed
// name first, then the legacy name (remove the legacy read after v0.24).
func requestSessionCookie(r *http.Request) (*http.Cookie, error) {
	if c, err := r.Cookie(hostSessionCookieName); err == nil && c.Value != "" {
		return c, nil
	}
	return r.Cookie(legacySessionCookieName)
}

// sessionDuration is the idle window of a web session (see session_lifecycle.go).
const sessionDuration = 24 * time.Hour
const stateTTL = 10 * time.Minute

const (
	// webLoginCookie binds a web login to the browser that started it. It is
	// named and scoped like the CLI login cookies (cliCookieName, cliCookiePath).
	webLoginCookie = "ucd_login"
	webLoginPath   = "/api/v1/auth/oidc-callback"

	// errWebLoginBrowserMismatch is the 403 body when the callback does not
	// carry the cookie of the browser that started the login. Operators grep
	// for it; docs/troubleshooting quotes it verbatim.
	errWebLoginBrowserMismatch = "sign-in was not started in this browser: open the web UI and sign in again in the same browser"
)

// Fixed web-login error bodies. The detail goes to the server log only.
const (
	msgOIDCProviderUnavailable   = "identity provider is unavailable"
	msgTokenExchangeFailed       = "token exchange failed"
	msgIDTokenVerificationFailed = "id_token verification failed"
	msgClaimsParseFailed         = "id_token claims could not be read"
	msgIdPRefusedSignIn          = "sign-in was refused by the identity provider"
)

// idpErrCodeRE matches an OAuth error code (RFC 6749 section 4.1.2.1) that is
// safe to echo back to the browser.
var idpErrCodeRE = regexp.MustCompile(`^[a-z_]{1,64}$`)

// sanitizeLogValue truncates a caller-supplied string to max runes and replaces
// control characters, so it cannot forge log lines.
func sanitizeLogValue(v string, max int) string {
	var b strings.Builder
	n := 0
	for _, r := range v {
		if n >= max {
			b.WriteString("...")
			break
		}
		if unicode.IsControl(r) {
			r = ' '
		}
		b.WriteRune(r)
		n++
	}
	return b.String()
}

// sessionCookie builds the session cookie with the shared attributes.
// maxAge < 0 deletes the cookie (logout); maxAge == 0 omits Max-Age (login,
// which uses Expires instead).
func (s *Server) sessionCookie(value string, expires time.Time, maxAge int) *http.Cookie {
	return &http.Cookie{
		Name:     s.sessionCookieName(),
		Value:    value,
		Path:     "/",
		Expires:  expires,
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   !s.cfg.InsecureCookies,
		SameSite: http.SameSiteLaxMode,
	}
}

// generateState generates a random state string for CSRF protection.
func generateState() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// oidcScopes returns the scopes both the browser login and the CLI device flow
// request. When override (oidc.scopes) is non-empty it is used as-is, with
// openid prepended if missing and duplicates dropped; the rolesClaim scope is
// then not added. Otherwise, when the roles claim (default "groups" when unset) is a bare scope-like token
// (e.g. "groups" for Dex) it is requested as a scope too, so the IdP emits it.
// Namespaced or `:`-bearing claim names (Auth0/Entra app-roles) are emitted
// without an extra scope and are skipped.
func oidcScopes(rolesClaim string, override []string) []string {
	if len(override) > 0 {
		scopes := []string{oidc.ScopeOpenID}
		seen := map[string]bool{oidc.ScopeOpenID: true}
		for _, sc := range override {
			if !seen[sc] {
				seen[sc] = true
				scopes = append(scopes, sc)
			}
		}
		return scopes
	}
	scopes := []string{oidc.ScopeOpenID, "email", "profile"}
	rolesClaim = effectiveRolesClaim(rolesClaim)
	if !strings.ContainsAny(rolesClaim, "/:.") {
		scopes = append(scopes, rolesClaim)
	}
	return scopes
}

// oidcProvider builds a provider and oauth2.Config from OIDCConfig.
// When IssuerInternal is set, it injects a hostRewriteTransport into the context so that
// server-side discovery, token exchange, and JWKS fetches all go through the internal URL.
// The auth URL sent to the browser remains the external Issuer URL.
// The returned ctx has the transport injected and can be passed directly to Exchange / Verify.
func (s *Server) oidcProvider(ctx context.Context, host string) (context.Context, *oidc.Provider, *oauth2.Config, error) {
	ctx = s.oidcHTTPContext(ctx)
	provider, err := oidc.NewProvider(ctx, s.oidcCfg.Issuer)
	if err != nil {
		return ctx, nil, nil, fmt.Errorf("OIDC provider discovery: %w", err)
	}
	return ctx, provider, s.oauth2Config(provider, host), nil
}

// oidcHTTPContext injects the IssuerInternal rewriting HTTP client into ctx
// when one is configured.
func (s *Server) oidcHTTPContext(ctx context.Context) context.Context {
	if s.oidcCfg.IssuerInternal != "" {
		ctx = context.WithValue(ctx, oauth2.HTTPClient, &http.Client{
			Transport: &hostRewriteTransport{
				from: s.oidcCfg.Issuer,
				to:   s.oidcCfg.IssuerInternal,
			},
		})
	}
	return ctx
}

// oauth2Config builds the per-request OAuth client config for a discovered
// provider. The redirect URL depends on the request host, so it is never cached.
func (s *Server) oauth2Config(provider *oidc.Provider, host string) *oauth2.Config {
	redirectBase := "http://" + host
	if s.oidcCfg.ExternalURL != "" {
		redirectBase = strings.TrimRight(s.oidcCfg.ExternalURL, "/")
	}
	redirectURL := redirectBase + "/api/v1/auth/oidc-callback"
	scopes := oidcScopes(s.oidcCfg.RolesClaim, s.oidcCfg.Scopes)
	return &oauth2.Config{
		ClientID:     s.oidcCfg.ClientID,
		ClientSecret: s.oidcCfg.ClientSecret,
		RedirectURL:  redirectURL,
		Scopes:       scopes,
		Endpoint:     provider.Endpoint(),
	}
}

// relayDiscoveryTTL is how long a successful IdP discovery is reused by the
// CLI relay and the CLI browser-login endpoints; relayDiscoveryTimeout bounds
// one discovery request.
const (
	relayDiscoveryTTL     = 10 * time.Minute
	relayDiscoveryTimeout = 10 * time.Second
)

// discoveryFlight is one in-progress discovery shared by all waiting callers.
type discoveryFlight struct {
	key      string
	done     chan struct{}
	provider *oidc.Provider
	err      error
}

// relayDiscoveryCache holds the last successful discovery. It is keyed by the
// issuer pair, so a config swap never serves a stale provider. Failures are
// never stored. Cache hits take only a read lock; the lock is never held
// during I/O. The zero value is ready to use; now and timeout are replaceable
// in tests.
type relayDiscoveryCache struct {
	mu       sync.RWMutex
	now      func() time.Time
	timeout  time.Duration
	key      string
	provider *oidc.Provider
	at       time.Time
	flight   *discoveryFlight
}

func (c *relayDiscoveryCache) clock() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

// fresh returns the cached provider for key when it is still valid. The caller
// holds mu.
func (c *relayDiscoveryCache) fresh(key string) *oidc.Provider {
	if c.provider != nil && c.key == key && c.clock().Sub(c.at) < relayDiscoveryTTL {
		return c.provider
	}
	return nil
}

// get returns the cached provider or runs discover once for all concurrent
// callers. The shared discovery runs on its own context (see discover), so a
// caller that gives up only stops waiting: it returns ctx.Err() and the
// discovery carries on for the others.
func (c *relayDiscoveryCache) get(ctx context.Context, key string, discover func(context.Context) (*oidc.Provider, error)) (*oidc.Provider, error) {
	c.mu.RLock()
	p := c.fresh(key)
	c.mu.RUnlock()
	if p != nil {
		return p, nil
	}

	c.mu.Lock()
	if p := c.fresh(key); p != nil {
		c.mu.Unlock()
		return p, nil
	}
	f := c.flight
	if f == nil || f.key != key {
		f = &discoveryFlight{key: key, done: make(chan struct{})}
		c.flight = f
		timeout := c.timeout
		if timeout <= 0 {
			timeout = relayDiscoveryTimeout
		}
		go func() {
			dctx, cancel := context.WithTimeout(context.Background(), timeout)
			defer cancel()
			provider, err := func() (p *oidc.Provider, err error) {
				// A panic in discover must not leave the flight open: every
				// waiter would block until its own context ended.
				defer func() {
					if r := recover(); r != nil {
						p, err = nil, fmt.Errorf("OIDC discovery panic: %v", r)
					}
				}()
				return discover(dctx)
			}()
			c.mu.Lock()
			if err == nil {
				c.provider, c.key, c.at = provider, key, c.clock()
			}
			if c.flight == f {
				c.flight = nil
			}
			c.mu.Unlock()
			f.provider, f.err = provider, err
			close(f.done)
		}()
	}
	c.mu.Unlock()

	select {
	case <-f.done:
		return f.provider, f.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// relayProvider is oidcProvider backed by a 10-minute cache of successful
// discovery. Concurrent callers share one discovery request, bounded by its own
// 10 s timeout and independent of any caller's request context. The
// oauth2.Config is rebuilt per call because its RedirectURL depends on host.
func (s *Server) relayProvider(ctx context.Context, host string) (context.Context, *oidc.Provider, *oauth2.Config, error) {
	ctx = s.oidcHTTPContext(ctx)
	issuer := s.oidcCfg.Issuer
	key := issuer + "\x00" + s.oidcCfg.IssuerInternal
	provider, err := s.relayDisc.get(ctx, key, func(dctx context.Context) (*oidc.Provider, error) {
		return oidc.NewProvider(s.oidcHTTPContext(dctx), issuer)
	})
	if err != nil {
		return ctx, nil, nil, fmt.Errorf("OIDC provider discovery: %w", err)
	}
	return ctx, provider, s.oauth2Config(provider, host), nil
}

// verifierProvider returns the lazily initialised, cached provider used to
// verify id_tokens outside the login redirect flow (JWKS is cached by go-oidc).
//
// Only a successful discovery is cached. A failure is returned to the caller
// and retried by a later call, but no more often than oidcVerifierRetryInterval,
// so an IdP outage is neither cached forever nor hit on every request.
func (s *Server) verifierProvider() (*oidc.Provider, error) {
	s.oidcVerifyMu.Lock()
	defer s.oidcVerifyMu.Unlock()
	if s.oidcProviderV != nil {
		return s.oidcProviderV, nil
	}
	now := s.now()
	if s.oidcProviderVErr != nil && now.Sub(s.oidcProviderVAt) < oidcVerifierRetryInterval {
		return nil, s.oidcProviderVErr
	}
	// The context outlives this call (go-oidc reuses it for JWKS fetches), so
	// bound the discovery with a client timeout, not a context deadline: the
	// lock is held while it runs.
	client := &http.Client{Timeout: relayDiscoveryTimeout}
	if s.oidcCfg.IssuerInternal != "" {
		client.Transport = &hostRewriteTransport{
			from: s.oidcCfg.Issuer,
			to:   s.oidcCfg.IssuerInternal,
		}
	}
	pctx := context.WithValue(context.Background(), oauth2.HTTPClient, client)
	provider, err := oidc.NewProvider(pctx, s.oidcCfg.Issuer)
	if err != nil {
		slog.Warn("OIDC discovery for token verification failed; will retry",
			"issuer", s.oidcCfg.Issuer, "retryAfter", oidcVerifierRetryInterval, "error", err)
		s.oidcProviderVErr = err
		s.oidcProviderVAt = now
		return nil, err
	}
	s.oidcProviderV, s.oidcProviderVErr = provider, nil
	return provider, nil
}

// oidcVerifierRetryInterval is the minimum time between failed discovery
// attempts made for token verification. A variable so tests can shorten it.
var oidcVerifierRetryInterval = 15 * time.Second

// verifyOIDCBearer verifies a Bearer token as an IdP-issued id_token.
// Used to accept id_tokens obtained via the CLI login flows for API authentication.
// The audience must be one of bearerAudiences(); signature, issuer and expiry
// are verified on every attempt (SkipClientIDCheck is never used).
func (s *Server) verifyOIDCBearer(ctx context.Context, rawToken string) (*oidc.IDToken, error) {
	provider, err := s.verifierProvider()
	if err != nil {
		return nil, err
	}
	var firstErr error
	for _, aud := range s.bearerAudiences() {
		idToken, err := provider.Verifier(&oidc.Config{ClientID: aud}).Verify(ctx, rawToken)
		if err == nil {
			return idToken, nil
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	return nil, firstErr
}

// bearerAudiences is the allow-list of audiences CLI id_tokens may carry: the
// device client (when set) followed by the browser client, without duplicates
// or empty entries.
func (s *Server) bearerAudiences() []string {
	var out []string
	for _, aud := range []string{s.oidcCfg.DeviceClientID, s.oidcCfg.ClientID} {
		if aud == "" || slices.Contains(out, aud) {
			continue
		}
		out = append(out, aud)
	}
	return out
}

// authCodeOptions returns the extra authorization-request parameters configured
// through oidc.authParams, in a stable order.
func (s *Server) authCodeOptions() []oauth2.AuthCodeOption {
	keys := make([]string, 0, len(s.oidcCfg.AuthParams))
	for k := range s.oidcCfg.AuthParams {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var opts []oauth2.AuthCodeOption
	for _, k := range keys {
		opts = append(opts, oauth2.SetAuthURLParam(k, s.oidcCfg.AuthParams[k]))
	}
	return opts
}

// verifyIDTokenClaims verifies a raw id_token for the given audience and
// returns its claims. The verifyIDTokenHook, when set, replaces the real
// go-oidc verification (used by tests).
func (s *Server) verifyIDTokenClaims(ctx context.Context, raw, audience string) (map[string]any, error) {
	if s.verifyIDTokenHook != nil {
		return s.verifyIDTokenHook(ctx, raw, audience)
	}
	provider, err := s.verifierProvider()
	if err != nil {
		return nil, err
	}
	idToken, err := provider.Verifier(&oidc.Config{ClientID: audience}).Verify(ctx, raw)
	if err != nil {
		return nil, err
	}
	var claims map[string]any
	if err := idToken.Claims(&claims); err != nil {
		return nil, err
	}
	return claims, nil
}

// verifyBearerClaims verifies a Bearer id_token (CLI login flows) against the
// audience allow-list and returns its claims.
func (s *Server) verifyBearerClaims(ctx context.Context, raw string) (map[string]any, error) {
	var firstErr error
	for _, aud := range s.bearerAudiences() {
		claims, err := s.verifyIDTokenClaims(ctx, raw, aud)
		if err == nil {
			return claims, nil
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	return nil, firstErr
}

// handleOIDCLogin initiates the OIDC Authorization Code Flow.
// Saves the state to the DB and redirects to the IdP's authentication page.
func (s *Server) handleOIDCLogin(w http.ResponseWriter, r *http.Request) {
	if s.oidcCfg == nil || s.oidcCfg.ClientSecret == "" {
		http.NotFound(w, r)
		return
	}

	_, _, oauth2Cfg, err := s.oidcProvider(r.Context(), r.Host)
	if err != nil {
		slog.Error("oidc login: provider discovery failed", "error", err)
		http.Error(w, msgOIDCProviderUnavailable, http.StatusInternalServerError)
		return
	}

	state, err := generateState()
	if err != nil {
		http.Error(w, "state generation error", http.StatusInternalServerError)
		return
	}
	// Bind the login to this browser: a random nonce goes into a cookie and only
	// its hash is stored with the state, so a callback from any other browser
	// (login CSRF) is refused. The PKCE verifier stays server side with the
	// state; only its S256 challenge goes to the IdP.
	nonce := make([]byte, 32)
	if _, err := rand.Read(nonce); err != nil {
		http.Error(w, "state generation error", http.StatusInternalServerError)
		return
	}
	nonceStr := base64.RawURLEncoding.EncodeToString(nonce)
	verifier := oauth2.GenerateVerifier()
	expiresAt := time.Now().Add(stateTTL)
	if _, err := s.store.CreateOIDCState(r.Context(), state, "/ui/", hashCLICode(nonceStr), verifier, expiresAt); err != nil {
		http.Error(w, "store error", http.StatusInternalServerError)
		return
	}

	opts := append(s.authCodeOptions(), oauth2.S256ChallengeOption(verifier))
	http.SetCookie(w, s.webLoginCookieFor(state, nonceStr, int(stateTTL.Seconds())))
	http.Redirect(w, r, oauth2Cfg.AuthCodeURL(state, opts...), http.StatusFound)
}

// webLoginCookieName is the cookie name of one login: the base name plus a
// short suffix derived from the state, so several logins started in one browser
// (two tabs sent to the login together) each keep their own cookie. The cookies
// expire with the state (stateTTL) and the matching one is cleared on use.
func (s *Server) webLoginCookieName(state string) string {
	sum := sha256.Sum256([]byte(state))
	return s.cliCookieName(webLoginCookie + "_" + hex.EncodeToString(sum[:4]))
}

// webLoginCookieFor builds the cookie that binds the web login of state to the
// browser that started it. It is SameSite=Lax because the IdP-to-callback hop
// is a cross-site top-level GET, which Strict would not carry. maxAge < 0
// deletes it.
func (s *Server) webLoginCookieFor(state, value string, maxAge int) *http.Cookie {
	return &http.Cookie{
		Name:     s.webLoginCookieName(state),
		Value:    value,
		Path:     s.cliCookiePath(webLoginPath),
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   !s.cfg.InsecureCookies,
		SameSite: http.SameSiteLaxMode,
	}
}

// handleOIDCCallback handles the callback from the IdP.
// Validates code+state → exchanges token → verifies ID token → creates session → sets Cookie → redirects to /ui/
func (s *Server) handleOIDCCallback(w http.ResponseWriter, r *http.Request) {
	if s.oidcCfg == nil || s.oidcCfg.ClientSecret == "" {
		http.NotFound(w, r)
		return
	}

	stateParam := r.URL.Query().Get("state")
	if stateParam == "" {
		http.Error(w, "missing state", http.StatusBadRequest)
		return
	}
	savedState, err := s.store.GetAndDeleteOIDCState(r.Context(), stateParam)
	if err != nil || savedState == nil {
		http.Error(w, "invalid or expired state", http.StatusBadRequest)
		return
	}

	// A CLI login is only completed in the browser that confirmed it: the
	// callback cookie set by /cli/browser/continue must match the hash stored on
	// the state. This runs before the IdP-error branch and the token exchange so
	// a refused request never reaches the loopback and never spends the IdP code.
	if savedState.CLIRedirect != "" {
		c, cerr := r.Cookie(s.cliCookieName(cliCallbackCookie))
		if cerr != nil || c.Value == "" || savedState.CLICallbackHash == "" ||
			subtle.ConstantTimeCompare([]byte(hashCLICode(c.Value)), []byte(savedState.CLICallbackHash)) != 1 {
			http.SetCookie(w, s.cliCallbackCookieFor("", -1))
			cliPageError(w, errCLIConfirmRequired, http.StatusForbidden)
			return
		}
		http.SetCookie(w, s.cliCallbackCookieFor("", -1))
	}

	// A web login is only completed in the browser that started it: the cookie
	// set by /oidc-login must match the hash stored on the state. Like the CLI
	// check above it runs before the IdP-error branch and the token exchange. A
	// state written without a hash (by a controller that predates this check)
	// is refused as well.
	if savedState.CLIRedirect == "" {
		c, cerr := r.Cookie(s.webLoginCookieName(stateParam))
		http.SetCookie(w, s.webLoginCookieFor(stateParam, "", -1))
		if cerr != nil || c.Value == "" || savedState.WebBindingHash == "" ||
			subtle.ConstantTimeCompare([]byte(hashCLICode(c.Value)), []byte(savedState.WebBindingHash)) != 1 {
			reportAuthFailure(s.store, r, "oidc-callback", "login_binding_mismatch")
			http.Error(w, errWebLoginBrowserMismatch, http.StatusForbidden)
			return
		}
	}

	// The IdP reported an error (for example access_denied): a CLI login hands
	// it to the loopback so the CLI stops waiting; the web login keeps its page.
	if idpErr := r.URL.Query().Get("error"); idpErr != "" && savedState.CLIRedirect != "" {
		if redirectCLIBrowserError(w, savedState, idpErr) {
			return
		}
	}

	code := r.URL.Query().Get("code")
	if code == "" {
		if idpErr := r.URL.Query().Get("error"); idpErr != "" {
			slog.Warn("oidc callback: the identity provider refused the sign-in",
				"error", sanitizeLogValue(idpErr, 64),
				"error_description", sanitizeLogValue(r.URL.Query().Get("error_description"), 256))
			msg := msgIdPRefusedSignIn
			if idpErrCodeRE.MatchString(idpErr) {
				msg += " (" + idpErr + ")"
			}
			http.Error(w, msg, http.StatusBadRequest)
			return
		}
		http.Error(w, "missing code", http.StatusBadRequest)
		return
	}

	ctx, provider, oauth2Cfg, err := s.oidcProvider(r.Context(), r.Host)
	if err != nil {
		slog.Error("oidc callback: provider discovery failed", "error", err)
		http.Error(w, msgOIDCProviderUnavailable, http.StatusInternalServerError)
		return
	}

	var exchangeOpts []oauth2.AuthCodeOption
	if savedState.PKCEVerifier != "" {
		exchangeOpts = append(exchangeOpts, oauth2.VerifierOption(savedState.PKCEVerifier))
	}
	oauthToken, err := oauth2Cfg.Exchange(ctx, code, exchangeOpts...)
	if err != nil {
		slog.Warn("oidc callback: token exchange failed", "error", err)
		http.Error(w, msgTokenExchangeFailed, http.StatusBadRequest)
		return
	}

	rawIDToken, ok := oauthToken.Extra("id_token").(string)
	if !ok {
		http.Error(w, "missing id_token", http.StatusBadRequest)
		return
	}
	var claims map[string]any
	if s.verifyIDTokenHook != nil {
		claims, err = s.verifyIDTokenHook(ctx, rawIDToken, s.oidcCfg.ClientID)
		if err != nil {
			reportAuthFailure(s.store, r, "oidc-callback", "id_token_verification_failed")
			slog.Warn("oidc callback: id_token verification failed", "error", err)
			http.Error(w, msgIDTokenVerificationFailed, http.StatusUnauthorized)
			return
		}
	} else {
		verifier := provider.Verifier(&oidc.Config{ClientID: s.oidcCfg.ClientID})
		idToken, err := verifier.Verify(ctx, rawIDToken)
		if err != nil {
			reportAuthFailure(s.store, r, "oidc-callback", "id_token_verification_failed")
			slog.Warn("oidc callback: id_token verification failed", "error", err)
			http.Error(w, msgIDTokenVerificationFailed, http.StatusUnauthorized)
			return
		}
		if err := idToken.Claims(&claims); err != nil {
			slog.Error("oidc callback: id_token claims could not be parsed", "error", err)
			http.Error(w, msgClaimsParseFailed, http.StatusInternalServerError)
			return
		}
	}

	if savedState.CLIRedirect != "" {
		s.completeCLIBrowserLogin(w, r, savedState, claims, oauthToken.RefreshToken, rawIDToken)
		return
	}

	sessionToken, expiresAt, status, msg := s.completeOIDCLogin(r.Context(), claims, oauthToken.RefreshToken)
	if status != 0 {
		http.Error(w, msg, status)
		return
	}

	http.SetCookie(w, s.sessionCookie(sessionToken, expiresAt, 0))
	http.Redirect(w, r, savedState.RedirectTo, http.StatusFound)
}

// groupsOverageMessage is the warning logged when the IdP replaced the groups
// claim with an overage marker (Entra ID). It is a fixed string so operators can
// grep for it; docs/operator-manual/identity-providers.md quotes it verbatim.
const groupsOverageMessage = `oidc: the identity provider reported a groups overage; group-based roles and permissions are not applied for this login (see identity-providers.md "Entra ID")`

// overageWarnInterval is the minimum gap between two overage warnings for the
// same subject on the bearer path, which evaluates claims on every request.
const overageWarnInterval = 10 * time.Minute

// verifiedEmail returns the id_token e-mail, or "" when it is absent or the IdP
// reports it as unverified (email_verified is the JSON boolean false or the
// string "false"). Any other type of email_verified counts as absent. Every
// path that matches on e-mail must use this instead of reading claims["email"].
func verifiedEmail(claims map[string]any) string {
	email, _ := claims["email"].(string)
	switch v := claims["email_verified"].(type) {
	case bool:
		if !v {
			return ""
		}
	case string:
		if strings.EqualFold(v, "false") {
			return ""
		}
	}
	return email
}

// emailFolds reports whether the id_token e-mail may be matched
// case-insensitively against userMap and permissions users keys: the IdP must
// have reported email_verified as present and true (the JSON boolean true or
// the string "true"). An absent claim, or any other value, leaves the e-mail
// usable (see verifiedEmail) but matched exactly: an IdP that never says the
// address is verified gives no basis for treating a case variant as the same
// person.
func emailFolds(claims map[string]any) bool {
	if verifiedEmail(claims) == "" {
		return false
	}
	switch v := claims["email_verified"].(type) {
	case bool:
		return v
	case string:
		return strings.EqualFold(v, "true")
	}
	return false
}

// hasGroupsOverage reports whether the claims carry an Entra ID overage marker
// for the configured roles claim: its name (default "groups") as a key of
// _claim_names, or, only when the roles claim is "groups", hasgroups set to true.
func hasGroupsOverage(claims map[string]any, rolesClaim string) bool {
	if rolesClaim == "" {
		rolesClaim = "groups"
	}
	if names, ok := claims["_claim_names"].(map[string]any); ok {
		if _, ok := names[rolesClaim]; ok {
			return true
		}
	}
	if rolesClaim != "groups" {
		return false
	}
	switch v := claims["hasgroups"].(type) {
	case bool:
		return v
	case string:
		return strings.EqualFold(v, "true")
	}
	return false
}

// warnGroupsOverage logs groupsOverageMessage when the token has no roles-claim
// values but carries an overage marker. It logs only the subject and the claim
// name, never the e-mail or any token. With limited set, a subject is warned
// about at most once per overageWarnInterval.
func (s *Server) warnGroupsOverage(claims map[string]any, values []string, limited bool) {
	if len(values) > 0 || !hasGroupsOverage(claims, s.oidcCfg.RolesClaim) {
		return
	}
	sub, _ := claims["sub"].(string)
	if limited && !s.overageWarn.allow(sub, time.Now()) {
		return
	}
	rolesClaim := s.oidcCfg.RolesClaim
	if rolesClaim == "" {
		rolesClaim = "groups"
	}
	slog.Warn(groupsOverageMessage, "sub", sub, "rolesClaim", rolesClaim)
}

// overageLimiterMax bounds the number of subjects the limiter remembers.
const overageLimiterMax = 4096

// overageLimiter allows one event per key per overageWarnInterval.
type overageLimiter struct {
	mu   sync.Mutex
	last map[string]time.Time
}

func (l *overageLimiter) allow(key string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if t, ok := l.last[key]; ok && now.Sub(t) < overageWarnInterval {
		return false
	}
	if l.last == nil {
		l.last = map[string]time.Time{}
	}
	if len(l.last) >= overageLimiterMax { // drop expired entries first
		for k, t := range l.last {
			if now.Sub(t) >= overageWarnInterval {
				delete(l.last, k)
			}
		}
	}
	// Strictly bounded: when the map is still full of live entries, new subjects
	// are not recorded. They are allowed (logged) on every call instead, so no
	// warning is ever lost; only the rate limit is relaxed under that load.
	if len(l.last) < overageLimiterMax {
		l.last[key] = now
	}
	return true
}

// oidcIdentity extracts the subject, e-mail (falling back to the subject) and
// roles-claim values from verified id_token claims. An e-mail the IdP reports as
// unverified is treated as empty, so matching falls back to the subject. A
// groups overage is logged here (once per call).
func oidcIdentity(s *Server, claims map[string]any) (sub, email string, fold bool, values []string) {
	sub, email, fold, values = oidcIdentityQuiet(s, claims)
	s.warnGroupsOverage(claims, values, false)
	return sub, email, fold, values
}

// oidcIdentityQuiet is oidcIdentity without the overage warning, for callers
// that already evaluated the same claims.
func oidcIdentityQuiet(s *Server, claims map[string]any) (sub, email string, fold bool, values []string) {
	sub, _ = claims["sub"].(string)
	email = verifiedEmail(claims)
	fold = emailFolds(claims)
	if email == "" {
		email = sub
	}
	return sub, email, fold, nonNilClaims(extractRoleValues(claims, s.oidcCfg.RolesClaim))
}

// admitOIDCClaims decides whether verified id_token claims may log in, for both
// the web login and the CLI browser login. The admission check runs first; only
// an admitted identity is written to the accounts table (a refused person
// leaves no row, but an existing account's email and groups snapshot is still
// refreshed), and a disabled account is refused. On failure it returns the
// HTTP status and message to send; status is 0 when the user is admitted.
func (s *Server) admitOIDCClaims(ctx context.Context, claims map[string]any) (status int, msg string) {
	_, status, msg = s.admitOIDCAccount(ctx, claims)
	return status, msg
}

// admitOIDCAccount is admitOIDCClaims that also returns the human account of
// an admitted login.
func (s *Server) admitOIDCAccount(ctx context.Context, claims map[string]any) (acct *store.Account, status int, msg string) {
	sub, email, fold, values := oidcIdentity(s, claims)
	if _, _, admitted := s.identityGrants(values, email, sub, fold); !admitted {
		// Refused, but the person may already have an account (and PATs) whose
		// grants come from the stored groups: refresh that snapshot so they
		// lose what the IdP no longer gives them. Never creates an account.
		s.refreshRefusedHuman(ctx, sub, email, fold, values)
		return nil, http.StatusForbidden, "forbidden: no role assigned"
	}
	acct, err := s.upsertHuman(ctx, sub, email, fold, values)
	if isIssuerMismatch(err) {
		return nil, http.StatusForbidden, msgAccountIssuerMismatch
	}
	if err != nil {
		return nil, http.StatusInternalServerError, "session store error"
	}
	if acct.DisabledAt != nil {
		return nil, http.StatusForbidden, msgAccountDisabled
	}
	return acct, 0, ""
}

// completeOIDCLogin turns verified id_token claims into a stored session. It
// admits the user when the legacy role resolution succeeds or an
// oidc.permissions entry matches, stores the claim values on the session, and
// records the account. On failure it
// returns the HTTP status and message to send; status is 0 on success.
func (s *Server) completeOIDCLogin(ctx context.Context, claims map[string]any, refreshToken string) (sessionToken string, expiresAt time.Time, status int, msg string) {
	// Admission (and the account upsert) runs before the session exists, so a
	// failure leaves no orphaned session row.
	acct, status, msg := s.admitOIDCAccount(ctx, claims)
	if status != 0 {
		return "", time.Time{}, status, msg
	}
	// admitOIDCClaims already evaluated (and warned about) these claims.
	sub, email, fold, values := oidcIdentityQuiet(s, claims)
	role, _, _ := s.identityGrants(values, email, sub, fold)

	if s.km == nil {
		return "", time.Time{}, http.StatusInternalServerError, "key manager not configured"
	}

	sessionToken, err := generatePAT()
	if err != nil {
		return "", time.Time{}, http.StatusInternalServerError, "session token generation error"
	}
	tokenHash := HashToken(sessionToken)
	now := s.now()
	idle, absolute := s.newSessionDeadlines(now, refreshToken != "")

	if _, err := s.createSessionWithRefreshToken(ctx, acct.ID, tokenHash, sub, email, role, values, refreshToken, idle, absolute, now); err != nil {
		return "", time.Time{}, http.StatusInternalServerError, "session store error"
	}
	// The cookie lives as long as the session can: it is only a carrier, and
	// the server decides validity.
	return sessionToken, absolute, 0, ""
}

// createSessionWithRefreshToken stores a session with its OIDC refresh token
// envelope-encrypted and bound to the session's own ID.
//
// The binding needs the ID, which Postgres assigns on insert, so the row is
// created with a placeholder and immediately re-encrypted under the real ID.
// This costs one extra UPDATE per login and keeps every stored blob bound.
//
// With no refresh token (the IdP issued none) nothing is encrypted and both
// refresh-token columns stay empty, which marks the session as one that is
// never refreshed.
func (s *Server) createSessionWithRefreshToken(ctx context.Context, accountID, tokenHash, sub, email, role string, claims []string, refreshToken string, expiresAt, absoluteExpiresAt, lastVerifiedAt time.Time) (*store.Session, error) {
	// Empty slices, not nil: pgx encodes a nil []byte as SQL NULL, and both
	// refresh-token columns are NOT NULL. `''::bytea` is a valid non-null value.
	sess, err := s.store.CreateSession(ctx, accountID, tokenHash, sub, email, role, claims, []byte{}, []byte{}, expiresAt, absoluteExpiresAt, lastVerifiedAt, !s.cfg.InsecureCookies)
	if err != nil {
		return nil, fmt.Errorf("create session: %w", err)
	}
	if refreshToken == "" {
		return sess, nil
	}
	dek, ct, err := secrets.Encrypt(ctx, s.km, []byte(refreshToken), secrets.SessionRefreshBinding(sess.ID))
	if err != nil {
		return nil, fmt.Errorf("encrypt refresh token: %w", err)
	}
	if err := s.store.UpdateSessionExpiry(ctx, sess.ID, dek, ct, expiresAt); err != nil {
		return nil, fmt.Errorf("store refresh token: %w", err)
	}
	sess.RefreshTokenDEK, sess.RefreshTokenCT = dek, ct
	return sess, nil
}

// handleLogout deletes the session and clears the Cookie.
func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	// Delete the session behind every session cookie the browser sent (the
	// prefixed one and the legacy one), then clear both names.
	for _, name := range []string{hostSessionCookieName, legacySessionCookieName} {
		if cookie, err := r.Cookie(name); err == nil && cookie.Value != "" {
			hash := HashToken(cookie.Value)
			if sess, _ := s.store.GetSessionByHash(r.Context(), hash); sess != nil {
				_ = s.store.DeleteSession(r.Context(), sess.ID)
			}
		}
	}
	for _, name := range []string{hostSessionCookieName, legacySessionCookieName} {
		c := s.sessionCookie("", time.Time{}, -1)
		c.Name = name
		// The __Host- prefix requires Secure; the legacy name follows the setting.
		c.Secure = name == hostSessionCookieName || !s.cfg.InsecureCookies
		http.SetCookie(w, c)
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleMe returns the caller's identity and effective grants. It runs behind
// ServerAuth, so every authenticated principal kind (PAT, OIDC bearer, session)
// is served and an unauthenticated caller gets 401 from the middleware.
func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	p, ok := principalFromContext(r.Context())
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	out := map[string]any{
		"name":        p.Name,
		"kind":        p.Kind,
		"role":        p.Role,
		"permissions": p.Grants.View(),
	}
	if p.Sub != "" {
		out["sub"] = p.Sub
	}
	if p.Email != "" {
		out["email"] = p.Email
	}
	if p.AccountID != "" {
		// Lets the Web UI recognise the caller's own row in the account list.
		out["accountId"] = p.AccountID
	}
	writeJSON(w, http.StatusOK, out)
}

// refreshedClaims verifies the id_token returned by a refresh (browser client
// audience) and returns its roles-claim values. ok is false when the token is
// absent or unverifiable, or when it carries no roles-claim values but a groups
// overage marker (the IdP withheld the groups rather than the user having
// none); the stored claims are kept then. A verified token without the roles
// claim and without an overage marker means the user has no groups: ok is true
// with an empty list, so a removed membership does not live on in the session.
func (s *Server) refreshedClaims(ctx context.Context, rawIDToken string) ([]string, bool) {
	if rawIDToken == "" {
		return nil, false
	}
	claims, err := s.verifyIDTokenClaims(ctx, rawIDToken, s.oidcCfg.ClientID)
	if err != nil {
		return nil, false
	}
	values := extractRoleValues(claims, s.oidcCfg.RolesClaim)
	s.warnGroupsOverage(claims, values, false)
	if len(values) == 0 && hasGroupsOverage(claims, s.oidcCfg.RolesClaim) {
		return nil, false
	}
	return nonNilClaims(values), true
}
