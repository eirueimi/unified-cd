package controller

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// webLoginStart runs /oidc-login on server s and returns the IdP redirect and
// the binding cookie the browser would store.
func (f *browserFixture) webLoginStart(t *testing.T, s *Server) (loc *url.URL, cookie *http.Cookie) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/oidc-login", nil)
	req.RemoteAddr = "192.0.2.10:4444"
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	require.Equal(t, http.StatusFound, rec.Code, rec.Body.String())
	loc, err := url.Parse(rec.Header().Get("Location"))
	require.NoError(t, err)
	for _, c := range rec.Result().Cookies() {
		if strings.Contains(c.Name, webLoginCookie) {
			cookie = c
		}
	}
	return loc, cookie
}

func (f *browserFixture) webCallback(s *Server, state string, cookie *http.Cookie, extra string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/oidc-callback?state="+url.QueryEscape(state)+extra, nil)
	req.RemoteAddr = "192.0.2.10:4444"
	if cookie != nil {
		req.AddCookie(&http.Cookie{Name: cookie.Name, Value: cookie.Value})
	}
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	return rec
}

func hasSessionCookie(rec *httptest.ResponseRecorder) bool {
	for _, c := range rec.Result().Cookies() {
		if isSessionCookieName(c.Name) && c.Value != "" {
			return true
		}
	}
	return false
}

func TestWebLogin_SetsBindingCookieAndPKCEChallenge(t *testing.T) {
	f := newBrowserFixture(t, true)
	loc, cookie := f.webLoginStart(t, f.s)

	require.NotNil(t, cookie, "login must set the browser-binding cookie")
	assert.True(t, strings.HasPrefix(cookie.Name, "__Host-ucd_login"), cookie.Name)
	assert.NotEmpty(t, cookie.Value)
	assert.True(t, cookie.HttpOnly)
	assert.True(t, cookie.Secure)
	assert.Equal(t, http.SameSiteLaxMode, cookie.SameSite, "the IdP redirect back is a cross-site top-level GET")
	assert.Equal(t, "/", cookie.Path)
	assert.Positive(t, cookie.MaxAge)

	assert.Equal(t, "S256", loc.Query().Get("code_challenge_method"))
	assert.Len(t, loc.Query().Get("code_challenge"), 43)
	assert.NotContains(t, loc.String(), cookie.Value, "the nonce never goes to the IdP")
}

func TestWebLogin_InsecureCookiesUsePlainNameAndNarrowPath(t *testing.T) {
	f := newBrowserFixture(t, true)
	f.s.cfg.InsecureCookies = true
	_, cookie := f.webLoginStart(t, f.s)
	require.NotNil(t, cookie)
	assert.True(t, strings.HasPrefix(cookie.Name, "ucd_login"), cookie.Name)
	assert.False(t, cookie.Secure)
	assert.Equal(t, "/api/v1/auth/oidc-callback", cookie.Path)
}

func TestWebLogin_CallbackRefusedWithoutOrWithWrongCookie(t *testing.T) {
	for name, mutate := range map[string]func(*http.Cookie) *http.Cookie{
		"missing": func(*http.Cookie) *http.Cookie { return nil },
		"wrong": func(c *http.Cookie) *http.Cookie {
			return &http.Cookie{Name: c.Name, Value: c.Value + "x"}
		},
		"empty": func(c *http.Cookie) *http.Cookie { return &http.Cookie{Name: c.Name, Value: ""} },
		"plain name when Secure": func(c *http.Cookie) *http.Cookie {
			return &http.Cookie{Name: strings.TrimPrefix(c.Name, "__Host-"), Value: c.Value}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newBrowserFixture(t, true)
			loc, cookie := f.webLoginStart(t, f.s)
			rec := f.webCallback(f.s, loc.Query().Get("state"), mutate(cookie), "&code=idp-code")
			assert.Equal(t, http.StatusForbidden, rec.Code)
			assert.Contains(t, rec.Body.String(), errWebLoginBrowserMismatch)
			assert.Equal(t, 0, f.idpTokenCalls(), "no token exchange without the binding cookie")
			assert.False(t, hasSessionCookie(rec))
			acct, err := f.st.GetHumanAccountBySub(t.Context(), "u1")
			require.NoError(t, err)
			assert.Nil(t, acct, "no account is written")
		})
	}
}

func TestWebLogin_IdPErrorWithoutCookieIsRefusedToo(t *testing.T) {
	f := newBrowserFixture(t, true)
	loc, _ := f.webLoginStart(t, f.s)
	rec := f.webCallback(f.s, loc.Query().Get("state"), nil, "&error=access_denied")
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Contains(t, rec.Body.String(), errWebLoginBrowserMismatch)
	assert.Equal(t, 0, f.idpTokenCalls())
}

func TestWebLogin_CorrectCookieSucceedsAndIsCleared(t *testing.T) {
	f := newBrowserFixture(t, true)
	loc, cookie := f.webLoginStart(t, f.s)
	rec := f.webCallback(f.s, loc.Query().Get("state"), cookie, "&code=idp-code")
	require.Equal(t, http.StatusFound, rec.Code, rec.Body.String())
	assert.Equal(t, "/ui/", rec.Header().Get("Location"))
	assert.True(t, hasSessionCookie(rec))
	for _, c := range rec.Result().Cookies() {
		if isSessionCookieName(c.Name) && c.Value != "" {
			assert.Equal(t, hostSessionCookieName, c.Name)
			sess, err := f.st.GetSessionByHash(t.Context(), HashToken(c.Value))
			require.NoError(t, err)
			require.NotNil(t, sess)
			assert.True(t, sess.HostCookie, "a session issued under the __Host- name is recorded as such")
		}
	}
	var cleared bool
	for _, c := range rec.Result().Cookies() {
		if c.Name == cookie.Name {
			cleared = c.MaxAge < 0
		}
	}
	assert.True(t, cleared, "the binding cookie is cleared on the callback")

	// The state is single use.
	again := f.webCallback(f.s, loc.Query().Get("state"), cookie, "&code=idp-code")
	assert.Equal(t, http.StatusBadRequest, again.Code)
}

func TestWebLogin_RefusalClearsTheCookie(t *testing.T) {
	f := newBrowserFixture(t, true)
	loc, cookie := f.webLoginStart(t, f.s)
	rec := f.webCallback(f.s, loc.Query().Get("state"), nil, "&code=idp-code")
	require.Equal(t, http.StatusForbidden, rec.Code)
	var cleared bool
	for _, c := range rec.Result().Cookies() {
		if c.Name == cookie.Name {
			cleared = c.MaxAge < 0
		}
	}
	assert.True(t, cleared)
}

func TestWebLogin_PKCEVerifierMatchesChallenge(t *testing.T) {
	f := newBrowserFixture(t, true)
	loc, cookie := f.webLoginStart(t, f.s)
	rec := f.webCallback(f.s, loc.Query().Get("state"), cookie, "&code=idp-code")
	require.Equal(t, http.StatusFound, rec.Code, rec.Body.String())

	f.idp.mu.Lock()
	defer f.idp.mu.Unlock()
	require.Len(t, f.idp.tokenForms, 1)
	verifier := f.idp.tokenForms[0].Get("code_verifier")
	require.NotEmpty(t, verifier, "the code exchange carries the PKCE verifier")
	assert.Equal(t, loc.Query().Get("code_challenge"), pkceChallenge(verifier))
}

func TestWebLogin_StateAndCookieWorkAcrossReplicas(t *testing.T) {
	f := newBrowserFixture(t, true)
	other := NewServer(Config{}, f.st.Store)
	t.Cleanup(other.Close)
	other.SetKeyManager(testKeyManager(t))
	other.SetOIDCConfig(f.s.oidcCfg)

	loc, cookie := f.webLoginStart(t, f.s)
	rec := f.webCallback(other, loc.Query().Get("state"), cookie, "&code=idp-code")
	require.Equal(t, http.StatusFound, rec.Code, rec.Body.String())
	assert.True(t, hasSessionCookie(rec))
	assert.Equal(t, 1, f.idpTokenCalls())
}

func TestWebLogin_StateFromAnotherBrowserIsRefused(t *testing.T) {
	// Login CSRF: the attacker starts a login, the victim's browser finishes it.
	f := newBrowserFixture(t, true)
	attackerLoc, _ := f.webLoginStart(t, f.s)
	_, victimCookie := f.webLoginStart(t, f.s)
	rec := f.webCallback(f.s, attackerLoc.Query().Get("state"), victimCookie, "&code=attacker-code")
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Equal(t, 0, f.idpTokenCalls())
}

// browserJar models the cookies one browser holds: a cookie set under a name
// replaces the earlier one of the same name.
type browserJar map[string]string

func (j browserJar) store(c *http.Cookie) {
	if c != nil {
		j[c.Name] = c.Value
	}
}

func (f *browserFixture) jarCallback(s *Server, state string, jar browserJar) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/oidc-callback?state="+url.QueryEscape(state)+"&code=idp-code", nil)
	req.RemoteAddr = "192.0.2.10:4444"
	for n, v := range jar {
		req.AddCookie(&http.Cookie{Name: n, Value: v})
	}
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	for _, c := range rec.Result().Cookies() {
		if c.MaxAge < 0 {
			delete(jar, c.Name)
		}
	}
	return rec
}

// Two tabs sent to the login together (the UI redirects every tab on a 401)
// both complete, whichever callback arrives first.
func TestWebLogin_ConcurrentLoginsInOneBrowserBothSucceed(t *testing.T) {
	for name, order := range map[string][2]int{"A then B": {0, 1}, "B then A": {1, 0}} {
		t.Run(name, func(t *testing.T) {
			f := newBrowserFixture(t, true)
			jar := browserJar{}
			var states [2]string
			for i := range states {
				loc, c := f.webLoginStart(t, f.s)
				require.NotNil(t, c)
				jar.store(c)
				states[i] = loc.Query().Get("state")
			}
			for _, i := range order {
				rec := f.jarCallback(f.s, states[i], jar)
				require.Equal(t, http.StatusFound, rec.Code, rec.Body.String())
				assert.True(t, hasSessionCookie(rec))
			}
		})
	}
}

// A cookie that belongs to another login does not satisfy this one.
func TestWebLogin_CookieOfAnotherLoginIsNotAccepted(t *testing.T) {
	f := newBrowserFixture(t, true)
	locA, _ := f.webLoginStart(t, f.s)
	_, cookieB := f.webLoginStart(t, f.s)
	jar := browserJar{}
	jar.store(cookieB)
	rec := f.jarCallback(f.s, locA.Query().Get("state"), jar)
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Equal(t, 0, f.idpTokenCalls())
}

// A state row without a binding hash (written by a replica that predates the
// check) is refused even when a cookie for it is present.
func TestWebLogin_StateWithoutBindingHashIsRefused(t *testing.T) {
	f := newBrowserFixture(t, true)
	_, err := f.st.CreateOIDCState(t.Context(), "legacy-state", "/ui/", "", "", time.Now().Add(time.Minute))
	require.NoError(t, err)
	cookie := &http.Cookie{Name: f.s.webLoginCookieName("legacy-state"), Value: "anything"}
	rec := f.webCallback(f.s, "legacy-state", cookie, "&code=idp-code")
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Contains(t, rec.Body.String(), errWebLoginBrowserMismatch)
	assert.Equal(t, 0, f.idpTokenCalls())
}

func TestWebLogin_IdPErrorAnswersFixedMessage(t *testing.T) {
	f := newBrowserFixture(t, true)
	loc, cookie := f.webLoginStart(t, f.s)
	rec := f.webCallback(f.s, loc.Query().Get("state"), cookie, "&error=access_denied&error_description="+url.QueryEscape("user said no\nsecret-detail"))
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Contains(t, rec.Body.String(), msgIdPRefusedSignIn)
	assert.Contains(t, rec.Body.String(), "access_denied")
	assert.NotContains(t, rec.Body.String(), "secret-detail", "the description is logged, never echoed")
	assert.Equal(t, 0, f.idpTokenCalls())
}

func TestWebLogin_IdPErrorCodeEchoedOnlyWhenWellFormed(t *testing.T) {
	f := newBrowserFixture(t, true)
	loc, cookie := f.webLoginStart(t, f.s)
	rec := f.webCallback(f.s, loc.Query().Get("state"), cookie, "&error="+url.QueryEscape("<script>alert(1)</script>"))
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Equal(t, msgIdPRefusedSignIn+"\n", rec.Body.String())
}

func TestWebLogin_TokenExchangeFailureHidesDetail(t *testing.T) {
	f := newBrowserFixture(t, true)
	f.idp.tokenFn = func(url.Values) (int, any) {
		return 400, map[string]any{"error": "invalid_grant", "error_description": "internal-idp-detail"}
	}
	loc, cookie := f.webLoginStart(t, f.s)
	rec := f.webCallback(f.s, loc.Query().Get("state"), cookie, "&code=idp-code")
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Equal(t, msgTokenExchangeFailed+"\n", rec.Body.String())
}

func TestSanitizeLogValue(t *testing.T) {
	assert.Equal(t, "a b c", sanitizeLogValue("a\nb\rc", 64))
	assert.Equal(t, "abc...", sanitizeLogValue("abcdef", 3))
}
