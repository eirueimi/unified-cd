package controller

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/eirueimi/unified-cd/internal/authz"
	"github.com/eirueimi/unified-cd/internal/store/storetest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// captureRoundTripper is a mock that records the final URL passed to RoundTrip.
type captureRoundTripper struct{ gotURL string }

func (c *captureRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	c.gotURL = req.URL.String()
	return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Header: make(http.Header)}, nil
}

func TestHostRewriteTransport_PreservesIssuerPath(t *testing.T) {
	// Dex uses the issuer path (/dex) as a prefix for all routes.
	// hostRewriteTransport must preserve this path when rewriting the external URL to the internal URL.
	cap := &captureRoundTripper{}
	tr := &hostRewriteTransport{
		from: "http://localhost:8080/dex",
		to:   "http://dex:5556/dex",
		next: cap,
	}

	cases := []struct {
		name string
		url  string
		want string
	}{
		{"discovery", "http://localhost:8080/dex/.well-known/openid-configuration", "http://dex:5556/dex/.well-known/openid-configuration"},
		{"token", "http://localhost:8080/dex/token", "http://dex:5556/dex/token"},
		{"deviceCode", "http://localhost:8080/dex/device/code", "http://dex:5556/dex/device/code"},
		{"jwks", "http://localhost:8080/dex/keys", "http://dex:5556/dex/keys"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodGet, tc.url, nil)
			require.NoError(t, err)
			_, err = tr.RoundTrip(req)
			require.NoError(t, err)
			assert.Equal(t, tc.want, cap.gotURL, "issuer path /dex must be preserved")
		})
	}
}

func TestHostRewriteTransport_NonMatchingURLUnchanged(t *testing.T) {
	// URLs that do not match the from prefix are forwarded unchanged.
	cap := &captureRoundTripper{}
	tr := &hostRewriteTransport{from: "http://localhost:8080/dex", to: "http://dex:5556/dex", next: cap}
	req, err := http.NewRequest(http.MethodGet, "http://example.com/other", nil)
	require.NoError(t, err)
	_, err = tr.RoundTrip(req)
	require.NoError(t, err)
	assert.Equal(t, "http://example.com/other", cap.gotURL, "non-matching URL must not be rewritten")
}

func TestGenerateState(t *testing.T) {
	s1, err := generateState()
	require.NoError(t, err)
	s2, err := generateState()
	require.NoError(t, err)
	assert.NotEqual(t, s1, s2, "each state must be unique")
	assert.Len(t, s1, 32, "state must be a 32-character hex string (16 bytes)")
}

func TestHandleMe_NoCookie(t *testing.T) {
	pg := storetest.NewTestPostgres(t)
	srv := NewServer(Config{}, pg)
	httpSrv := httptest.NewServer(srv.Router())
	defer httpSrv.Close()

	resp, err := http.Get(httpSrv.URL + "/api/v1/auth/me")
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
}

func TestHandleMe_InvalidCookie(t *testing.T) {
	pg := storetest.NewTestPostgres(t)
	srv := NewServer(Config{}, pg)
	httpSrv := httptest.NewServer(srv.Router())
	defer httpSrv.Close()

	req, _ := http.NewRequest(http.MethodGet, httpSrv.URL+"/api/v1/auth/me", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: "invalid-token"})
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
}

func TestHandleMe_ValidSession(t *testing.T) {
	srv, pg := newAuthzTestServer(t, authz.Legacy{UserMap: map[string]string{"test@example.com": "admin"}}, "")
	httpSrv := httptest.NewServer(srv.Router())
	defer httpSrv.Close()

	// Create a session directly in the DB.
	sessionToken := "exc_testtoken1234567890abcdef12345678"
	addSession(t, pg, sessionToken, "sub123", "test@example.com", "admin", []string{})

	req, _ := http.NewRequest(http.MethodGet, httpSrv.URL+"/api/v1/auth/me", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: sessionToken})
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
}

func TestHandleLogout_ClearsSession(t *testing.T) {
	srv, pg := newAuthzTestServer(t, authz.Legacy{UserMap: map[string]string{"logout@example.com": "admin"}}, "")
	httpSrv := httptest.NewServer(srv.Router())
	defer httpSrv.Close()

	sessionToken := "exc_logouttoken1234567890abcdef1234"
	addSession(t, pg, sessionToken, "sub456", "logout@example.com", "admin", []string{})

	req, _ := http.NewRequest(http.MethodPost, httpSrv.URL+"/api/v1/auth/logout", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: sessionToken})
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusNoContent, resp.StatusCode)

	// Verify that /me returns 401 after logout.
	req2, _ := http.NewRequest(http.MethodGet, httpSrv.URL+"/api/v1/auth/me", nil)
	req2.AddCookie(&http.Cookie{Name: sessionCookieName, Value: sessionToken})
	resp2, err := http.DefaultClient.Do(req2)
	require.NoError(t, err)
	defer resp2.Body.Close()
	assert.Equal(t, http.StatusUnauthorized, resp2.StatusCode)
}

func TestHandleOIDCLogin_NotConfigured(t *testing.T) {
	pg := storetest.NewTestPostgres(t)
	srv := NewServer(Config{}, pg)
	// OIDCConfig is not configured.
	httpSrv := httptest.NewServer(srv.Router())
	defer httpSrv.Close()

	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	resp, err := client.Get(httpSrv.URL + "/api/v1/auth/oidc-login")
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
}

func TestHandleOIDCLogin_NoClientSecret(t *testing.T) {
	pg := storetest.NewTestPostgres(t)
	srv := NewServer(Config{}, pg)
	// No ClientSecret (CLI device flow only configuration).
	srv.SetOIDCConfig(&OIDCConfig{Issuer: "https://example.com", ClientID: "cid"})
	httpSrv := httptest.NewServer(srv.Router())
	defer httpSrv.Close()

	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	resp, err := client.Get(httpSrv.URL + "/api/v1/auth/oidc-login")
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
}

func TestHandleMe_LegacyCookieAcceptedForPreUpgradeSession(t *testing.T) {
	srv, pg := newAuthzTestServer(t, authz.Legacy{UserMap: map[string]string{"legacy@example.com": "admin"}}, "")
	httpSrv := httptest.NewServer(srv.Router())
	defer httpSrv.Close()

	sessionToken := "exc_legacytoken1234567890abcdef12345"
	addSession(t, pg, sessionToken, "sub-legacy", "legacy@example.com", "admin", []string{})
	// The session predates this process: it was issued before the upgrade.
	srv.startedAt = time.Now().Add(time.Hour)

	req, _ := http.NewRequest(http.MethodGet, httpSrv.URL+"/api/v1/auth/me", nil)
	req.AddCookie(&http.Cookie{Name: legacySessionCookieName, Value: sessionToken})
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
}

func TestHandleLogout_ClearsBothCookieNames(t *testing.T) {
	srv, pg := newAuthzTestServer(t, authz.Legacy{UserMap: map[string]string{"both@example.com": "admin"}}, "")
	httpSrv := httptest.NewServer(srv.Router())
	defer httpSrv.Close()

	sessionToken := "exc_bothtoken1234567890abcdef123456"
	addSession(t, pg, sessionToken, "sub-both", "both@example.com", "admin", []string{})

	req, _ := http.NewRequest(http.MethodPost, httpSrv.URL+"/api/v1/auth/logout", nil)
	req.AddCookie(&http.Cookie{Name: legacySessionCookieName, Value: sessionToken})
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusNoContent, resp.StatusCode)

	cleared := map[string]bool{}
	for _, c := range resp.Cookies() {
		if c.MaxAge < 0 {
			cleared[c.Name] = true
		}
	}
	assert.True(t, cleared[hostSessionCookieName], "prefixed cookie must be cleared")
	assert.True(t, cleared[legacySessionCookieName], "legacy cookie must be cleared")

	// The session behind the legacy cookie is gone.
	req2, _ := http.NewRequest(http.MethodGet, httpSrv.URL+"/api/v1/auth/me", nil)
	req2.AddCookie(&http.Cookie{Name: legacySessionCookieName, Value: sessionToken})
	resp2, err := http.DefaultClient.Do(req2)
	require.NoError(t, err)
	defer resp2.Body.Close()
	assert.Equal(t, http.StatusUnauthorized, resp2.StatusCode)
}

func TestSetOIDCConfig_WarnsWhenExternalURLUnsetForBrowserSSO(t *testing.T) {
	for name, tc := range map[string]struct {
		cfg  *OIDCConfig
		warn bool
	}{
		"browser SSO without externalUrl": {&OIDCConfig{Issuer: "http://idp", ClientID: "c", ClientSecret: "s"}, true},
		"browser SSO with externalUrl":    {&OIDCConfig{Issuer: "http://idp", ClientID: "c", ClientSecret: "s", ExternalURL: "https://ucd.example.com"}, false},
		"bearer-only (no client secret)":  {&OIDCConfig{Issuer: "http://idp", ClientID: "c"}, false},
		"nil":                             {nil, false},
	} {
		t.Run(name, func(t *testing.T) {
			buf := captureSlog(t)
			NewServer(Config{}, nil).SetOIDCConfig(tc.cfg)
			assert.Equal(t, tc.warn, strings.Contains(buf.String(), "oidc.externalUrl is not set"), buf.String())
		})
	}
}

func TestHandleMe_LegacyCookieIgnoredForPostUpgradeSession(t *testing.T) {
	srv, pg := newAuthzTestServer(t, authz.Legacy{UserMap: map[string]string{"new@example.com": "admin"}}, "")
	httpSrv := httptest.NewServer(srv.Router())
	defer httpSrv.Close()

	srv.startedAt = time.Now().Add(-time.Hour) // the session below is newer than the process
	sessionToken := "exc_newtoken1234567890abcdef1234567"
	addSession(t, pg, sessionToken, "sub-new", "new@example.com", "admin", []string{})

	get := func(name string) int {
		req, _ := http.NewRequest(http.MethodGet, httpSrv.URL+"/api/v1/auth/me", nil)
		req.AddCookie(&http.Cookie{Name: name, Value: sessionToken})
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		return resp.StatusCode
	}
	assert.Equal(t, http.StatusUnauthorized, get(legacySessionCookieName), "a planted legacy-named cookie must not authenticate")
	assert.Equal(t, http.StatusOK, get(hostSessionCookieName))

	srv.cfg.InsecureCookies = true
	assert.Equal(t, http.StatusOK, get(legacySessionCookieName), "with insecureCookies the legacy name is the primary name")
}
