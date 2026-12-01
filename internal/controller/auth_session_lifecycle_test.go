package controller

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eirueimi/unified-cd/internal/secrets"
	"github.com/eirueimi/unified-cd/internal/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// lifecycleLogin signs in through the real login and callback handlers and
// returns the ucd_session cookie and the stored session.
func (f *browserFixture) lifecycleLogin(t *testing.T) (*http.Cookie, *store.Session) {
	t.Helper()
	loc, bind := f.webLoginStart(t, f.s)
	rec := f.webCallback(f.s, loc.Query().Get("state"), bind, "&code=idp-code")
	require.Equal(t, http.StatusFound, rec.Code, rec.Body.String())
	for _, c := range rec.Result().Cookies() {
		if isSessionCookieName(c.Name) && c.Value != "" {
			return c, f.session(t, c)
		}
	}
	t.Fatal("no session cookie")
	return nil, nil
}

func (f *browserFixture) session(t *testing.T, c *http.Cookie) *store.Session {
	t.Helper()
	sess, err := f.st.GetSessionByHash(context.Background(), HashToken(c.Value))
	require.NoError(t, err)
	return sess
}

// clockAt makes the given servers read base+d as the current time. The fake
// IdP and the id_token verifier keep using the real clock.
func clockAt(base time.Time, d time.Duration, servers ...*Server) {
	for _, s := range servers {
		s.clock = func() time.Time { return base.Add(d) }
	}
}

// requestAt sends one request d after base and, when the request is accepted,
// waits for the asynchronous last-use write of that request to land.
func (f *browserFixture) requestAt(t *testing.T, base time.Time, d time.Duration, c *http.Cookie) int {
	t.Helper()
	clockAt(base, d, f.s)
	code := requestWith(t, f.s, c)
	if code == http.StatusOK {
		require.Eventually(t, func() bool {
			s := f.session(t, c)
			return s != nil && s.LastUsedAt != nil && s.LastUsedAt.Equal(base.Add(d).Truncate(time.Microsecond))
		}, 5*time.Second, 10*time.Millisecond)
	}
	return code
}

func (f *browserFixture) refreshForms() []url.Values {
	f.idp.mu.Lock()
	defer f.idp.mu.Unlock()
	var out []url.Values
	for _, form := range f.idp.tokenForms {
		if form.Get("grant_type") == "refresh_token" {
			out = append(out, form)
		}
	}
	return out
}

func (f *browserFixture) refreshCalls() int { return len(f.refreshForms()) }

// requestWith sends one authenticated request on s with the session cookie.
func requestWith(t *testing.T, s *Server, c *http.Cookie) int {
	t.Helper()
	_, rec := authenticate(t, s, "", c.Value)
	return rec.Code
}

// refreshIDToken signs an id_token as the fake IdP returns it from a refresh.
// A nil value in extra removes the claim.
func (f *browserFixture) refreshIDToken(extra map[string]any) string {
	claims := map[string]any{"aud": "web", "sub": "u1", "email": "u1@example.com", "exp": time.Now().Add(time.Hour).Unix(), "groups": []string{"admins"}}
	for k, v := range extra {
		if v == nil {
			delete(claims, k)
			continue
		}
		claims[k] = v
	}
	return f.idp.Sign(claims)
}

// refreshingIdP makes the fake IdP answer refresh grants with refresh and the
// initial login with the fixture's default response.
func (f *browserFixture) refreshingIdP(refresh func(form url.Values) (int, any)) {
	login := f.idp.tokenFn
	f.idp.tokenFn = func(form url.Values) (int, any) {
		if form.Get("grant_type") == "refresh_token" {
			return refresh(form)
		}
		return login(form)
	}
}

func okRefresh(f *browserFixture, rt string, idClaims map[string]any) func(url.Values) (int, any) {
	return func(url.Values) (int, any) {
		return 200, map[string]any{"id_token": f.refreshIDToken(idClaims), "refresh_token": rt, "access_token": "at2"}
	}
}

func TestSessionLogin_CookieExpiresAtAbsoluteDeadline(t *testing.T) {
	f := newBrowserFixture(t, true)
	cookie, sess := f.lifecycleLogin(t)
	now := time.Now()
	assert.WithinDuration(t, now.Add(168*time.Hour), sess.AbsoluteExpiresAt, time.Minute, "default sessionMaxLifetime is 168h")
	assert.WithinDuration(t, now.Add(24*time.Hour), sess.ExpiresAt, time.Minute, "idle window is 24h")
	assert.WithinDuration(t, now, sess.LastVerifiedAt, time.Minute, "login is a verification")
	assert.False(t, cookie.Expires.IsZero())
	assert.Equal(t, sess.AbsoluteExpiresAt.Truncate(time.Second).UTC(), cookie.Expires.UTC(), "cookie Expires is the absolute deadline")
}

func TestSessionLogin_ConfiguredMaxLifetime(t *testing.T) {
	f := newBrowserFixture(t, true)
	f.s.oidcCfg.SessionMaxLifetime = 2 * time.Hour
	cookie, sess := f.lifecycleLogin(t)
	assert.WithinDuration(t, time.Now().Add(2*time.Hour), sess.AbsoluteExpiresAt, time.Minute)
	assert.WithinDuration(t, sess.AbsoluteExpiresAt, sess.ExpiresAt, time.Second, "idle expiry never exceeds the absolute deadline")
	assert.Equal(t, sess.AbsoluteExpiresAt.Truncate(time.Second).UTC(), cookie.Expires.UTC())
}

func TestSessionRefresh_NotDueWithinTheHour(t *testing.T) {
	f := newBrowserFixture(t, true)
	cookie, sess := f.lifecycleLogin(t)
	assert.Equal(t, http.StatusOK, f.requestAt(t, sess.LastVerifiedAt, 59*time.Minute, cookie))
	assert.Equal(t, 0, f.refreshCalls())
}

func TestSessionRefresh_DueAnHourAfterTheLastVerification(t *testing.T) {
	f := newBrowserFixture(t, true)
	cookie, sess := f.lifecycleLogin(t)
	base := sess.LastVerifiedAt
	f.refreshingIdP(okRefresh(f, "rt-2", nil))
	assert.Equal(t, http.StatusOK, f.requestAt(t, base, 61*time.Minute, cookie))
	require.Equal(t, 1, f.refreshCalls())
	assert.Equal(t, "rt-browser", f.refreshForms()[0].Get("refresh_token"))
	after := f.session(t, cookie)
	assert.WithinDuration(t, base.Add(61*time.Minute), after.LastVerifiedAt, time.Second, "the refresh is a verification")
	assert.WithinDuration(t, base.Add(61*time.Minute+24*time.Hour), after.ExpiresAt, time.Second)
	assert.Equal(t, sess.AbsoluteExpiresAt, after.AbsoluteExpiresAt)
}

// A user who works 09:00-18:00 and comes back at 08:00 the next day is still
// signed in; one who is idle for 24h is not.
func TestSession_OfficeHoursUserStaysSignedIn(t *testing.T) {
	f := newBrowserFixture(t, true)
	cookie, sess := f.lifecycleLogin(t)
	base := sess.LastVerifiedAt // 09:00
	f.refreshingIdP(okRefresh(f, "rt-2", nil))
	for h := 1; h <= 9; h++ { // hourly until 18:00
		require.Equal(t, http.StatusOK, f.requestAt(t, base, time.Duration(h)*time.Hour+time.Minute, cookie), "hour %d", h)
	}
	assert.Equal(t, http.StatusOK, f.requestAt(t, base, 23*time.Hour, cookie), "next day 08:00")
	assert.Equal(t, http.StatusOK, f.requestAt(t, base, 46*time.Hour, cookie), "and the day after that")
}

func TestSession_IdleForADayIsExpired(t *testing.T) {
	f := newBrowserFixture(t, true)
	cookie, sess := f.lifecycleLogin(t)
	base := sess.LastVerifiedAt
	f.refreshingIdP(okRefresh(f, "rt-2", nil))
	require.Equal(t, http.StatusOK, f.requestAt(t, base, 20*time.Hour, cookie))
	clockAt(base, 45*time.Hour, f.s) // 25h after the last request
	assert.Equal(t, http.StatusUnauthorized, requestWith(t, f.s, cookie))
	gone, err := f.st.GetSessionByHash(context.Background(), HashToken(cookie.Value))
	require.NoError(t, err)
	assert.Nil(t, gone)
}

func TestSessionRefresh_RecheckHappensOncePerHourUnderLoad(t *testing.T) {
	f := newBrowserFixture(t, true)
	cookie, sess := f.lifecycleLogin(t)
	base := sess.LastVerifiedAt
	f.rotatingIdP(50 * time.Millisecond)
	burst := func(d time.Duration) {
		clockAt(base, d, f.s)
		var wg sync.WaitGroup
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				assert.Equal(t, http.StatusOK, requestWith(t, f.s, cookie))
			}()
		}
		wg.Wait()
	}
	burst(30 * time.Minute)
	assert.Equal(t, 0, f.refreshCalls())
	burst(61 * time.Minute)
	assert.Equal(t, 1, f.refreshCalls())
	burst(90 * time.Minute)
	assert.Equal(t, 1, f.refreshCalls(), "verified 29 minutes ago")
	burst(122 * time.Minute)
	assert.Equal(t, 2, f.refreshCalls())
	require.NotNil(t, f.session(t, cookie))
}

func TestSession_IdPDownFor24hEndsActiveSessions(t *testing.T) {
	f := newBrowserFixture(t, true)
	cookie, sess := f.lifecycleLogin(t)
	base := sess.LastVerifiedAt
	f.refreshingIdP(func(url.Values) (int, any) { return 503, map[string]any{} })
	for h := 1; h <= 23; h++ { // active every hour; every refresh fails
		require.Equal(t, http.StatusOK, f.requestAt(t, base, time.Duration(h)*time.Hour+time.Minute, cookie), "hour %d", h)
	}
	assert.Greater(t, f.refreshCalls(), 0)
	after := f.session(t, cookie)
	assert.True(t, after.LastVerifiedAt.Equal(sess.LastVerifiedAt), "a failed refresh is not a verification")
	assert.False(t, after.ExpiresAt.After(base.Add(24*time.Hour)), "activity never extends trust past 24h since the last verification")

	clockAt(base, 24*time.Hour+time.Minute, f.s)
	assert.Equal(t, http.StatusUnauthorized, requestWith(t, f.s, cookie))
	gone, err := f.st.GetSessionByHash(context.Background(), HashToken(cookie.Value))
	require.NoError(t, err)
	assert.Nil(t, gone)
}

func TestSessionRefresh_ExtensionIsCappedAtAbsoluteDeadline(t *testing.T) {
	f := newBrowserFixture(t, true)
	f.s.oidcCfg.SessionMaxLifetime = 20 * time.Hour
	cookie, sess := f.lifecycleLogin(t)
	f.refreshingIdP(okRefresh(f, "rt-2", nil))
	assert.Equal(t, http.StatusOK, f.requestAt(t, sess.LastVerifiedAt, 2*time.Hour, cookie))
	require.Equal(t, 1, f.refreshCalls())
	after := f.session(t, cookie)
	assert.WithinDuration(t, sess.AbsoluteExpiresAt, after.ExpiresAt, time.Second, "now+24h is past the 20h deadline")
}

func TestSessionRefresh_StillRechecksWhenCappedAtDeadline(t *testing.T) {
	f := newBrowserFixture(t, true)
	f.s.oidcCfg.SessionMaxLifetime = 5 * time.Hour // idle expiry == absolute deadline
	cookie, sess := f.lifecycleLogin(t)
	f.refreshingIdP(okRefresh(f, "rt-2", nil))
	assert.Equal(t, http.StatusOK, f.requestAt(t, sess.LastVerifiedAt, 2*time.Hour, cookie))
	assert.Equal(t, 1, f.refreshCalls(), "revocation and group changes are still picked up in the last stretch")
}

func TestSession_PastAbsoluteDeadlineIsExpiredAndDeleted(t *testing.T) {
	f := newBrowserFixture(t, true)
	cookie, sess := f.lifecycleLogin(t)
	st := f.st.Store
	require.NoError(t, st.DeleteSession(context.Background(), sess.ID))
	_, err := st.CreateSession(context.Background(), sess.AccountID, HashToken(cookie.Value), sess.Sub, sess.Email, sess.Role, sess.Claims,
		sess.RefreshTokenDEK, sess.RefreshTokenCT, time.Now().Add(20*time.Hour), time.Now().Add(-time.Minute), time.Now(), false)
	require.NoError(t, err)

	assert.Equal(t, http.StatusUnauthorized, requestWith(t, f.s, cookie))
	gone, err := st.GetSessionByHash(context.Background(), HashToken(cookie.Value))
	require.NoError(t, err)
	assert.Nil(t, gone, "the expired row is deleted")
	assert.Equal(t, 0, f.refreshCalls())
}

func TestSession_WithoutRefreshTokenIsNeverExtended(t *testing.T) {
	f := newBrowserFixture(t, true)
	login := f.idp.tokenFn
	f.idp.tokenFn = func(form url.Values) (int, any) {
		code, body := login(form)
		delete(body.(map[string]any), "refresh_token")
		return code, body
	}
	cookie, sess := f.lifecycleLogin(t)
	assert.Empty(t, sess.RefreshTokenCT, "nothing to store")
	assert.WithinDuration(t, time.Now().Add(24*time.Hour), sess.AbsoluteExpiresAt, time.Minute, "hard 24h from login")
	assert.Equal(t, sess.AbsoluteExpiresAt, sess.ExpiresAt)
	assert.Equal(t, sess.AbsoluteExpiresAt.Truncate(time.Second).UTC(), cookie.Expires.UTC())

	// Active every few hours, well past the recheck interval: no slide, no IdP call.
	for _, h := range []int{2, 10, 20} {
		assert.Equal(t, http.StatusOK, f.requestAt(t, sess.LastVerifiedAt, time.Duration(h)*time.Hour, cookie))
	}
	assert.Equal(t, 0, f.refreshCalls())
	assert.True(t, f.session(t, cookie).ExpiresAt.Equal(sess.ExpiresAt), "not extended")
	clockAt(sess.LastVerifiedAt, 25*time.Hour, f.s)
	assert.Equal(t, http.StatusUnauthorized, requestWith(t, f.s, cookie), "ends 24h after login")
}

func TestSessionRefresh_TransientFailuresKeepTheSession(t *testing.T) {
	cases := map[string]func(f *browserFixture){
		"IdP 500": func(f *browserFixture) {
			f.refreshingIdP(func(url.Values) (int, any) { return 500, map[string]any{"error": "server_error"} })
		},
		"IdP 503 without an OAuth error": func(f *browserFixture) {
			f.refreshingIdP(func(url.Values) (int, any) { return 503, map[string]any{} })
		},
		"discovery failure": func(f *browserFixture) { f.idp.failDiscovery.Store(true) },
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			buf := captureLogs(t)
			f := newBrowserFixture(t, true)
			cookie, sess := f.lifecycleLogin(t)
			base := sess.LastVerifiedAt
			setup(f)

			assert.Equal(t, http.StatusOK, f.requestAt(t, base, 61*time.Minute, cookie), "served with the current session")
			after := f.session(t, cookie)
			require.NotNil(t, after, "the session is kept")
			assert.True(t, after.LastVerifiedAt.Equal(sess.LastVerifiedAt), "not verified")
			assert.Equal(t, sess.RefreshTokenCT, after.RefreshTokenCT)
			assert.Contains(t, buf.String(), sessionRefreshTransientMessage)

			calls, discovery := f.refreshCalls(), f.idp.discoveryCalls.Load()
			clockAt(base, 61*time.Minute+30*time.Second, f.s)
			assert.Equal(t, http.StatusOK, requestWith(t, f.s, cookie))
			assert.Equal(t, calls, f.refreshCalls(), "no retry inside the backoff")
			assert.Equal(t, discovery, f.idp.discoveryCalls.Load(), "the IdP is not contacted again inside the backoff")
		})
	}
}

func TestSessionRefresh_InvalidGrantDeletesTheSession(t *testing.T) {
	f := newBrowserFixture(t, true)
	cookie, sess := f.lifecycleLogin(t)
	f.refreshingIdP(func(url.Values) (int, any) {
		return 400, map[string]any{"error": "invalid_grant", "error_description": "Token is not active"}
	})
	clockAt(sess.LastVerifiedAt, 61*time.Minute, f.s)
	assert.Equal(t, http.StatusUnauthorized, requestWith(t, f.s, cookie))
	gone, err := f.st.GetSessionByHash(context.Background(), HashToken(cookie.Value))
	require.NoError(t, err)
	assert.Nil(t, gone)
}

func TestSessionRefresh_ClientErrorsKeepTheSessionAndLogAtError(t *testing.T) {
	for _, code := range []string{"invalid_client", "unauthorized_client"} {
		t.Run(code, func(t *testing.T) {
			buf := captureLogs(t)
			f := newBrowserFixture(t, true)
			cookie, sess := f.lifecycleLogin(t)
			f.refreshingIdP(func(url.Values) (int, any) { return 401, map[string]any{"error": code} })
			assert.Equal(t, http.StatusOK, f.requestAt(t, sess.LastVerifiedAt, 61*time.Minute, cookie))
			require.NotNil(t, f.session(t, cookie))
			assert.Contains(t, buf.String(), sessionRefreshClientMessage)
			assert.Contains(t, buf.String(), `"level":"ERROR"`)
		})
	}
}

func TestSessionRefresh_CorruptRefreshTokenDeletesTheSession(t *testing.T) {
	f := newBrowserFixture(t, true)
	cookie, sess := f.lifecycleLogin(t)
	// A blob bound to another session: ErrBindingMismatch, not an outage.
	dek, ct, err := secrets.Encrypt(context.Background(), f.s.km, []byte("rt"), secrets.SessionRefreshBinding("another-session"))
	require.NoError(t, err)
	require.NoError(t, f.st.UpdateSessionExpiry(context.Background(), sess.ID, dek, ct, sess.ExpiresAt))
	clockAt(sess.LastVerifiedAt, 61*time.Minute, f.s)
	assert.Equal(t, http.StatusUnauthorized, requestWith(t, f.s, cookie))
	gone, err := f.st.GetSessionByHash(context.Background(), HashToken(cookie.Value))
	require.NoError(t, err)
	assert.Nil(t, gone)
}

// flakyKM fails DecryptKey like an unreachable KMS or Vault.
type flakyKM struct {
	secrets.KeyManager
	down atomic.Bool
}

func (k *flakyKM) DecryptKey(ctx context.Context, ct []byte) ([]byte, error) {
	if k.down.Load() {
		return nil, errors.New("vault: connection refused")
	}
	return k.KeyManager.DecryptKey(ctx, ct)
}

func TestSessionRefresh_KMSOutageKeepsTheSession(t *testing.T) {
	buf := captureLogs(t)
	f := newBrowserFixture(t, true)
	km := &flakyKM{KeyManager: f.s.km}
	f.s.SetKeyManager(km)
	cookie, sess := f.lifecycleLogin(t)
	km.down.Store(true)

	assert.Equal(t, http.StatusOK, f.requestAt(t, sess.LastVerifiedAt, 61*time.Minute, cookie), "a KMS outage is not the user's fault")
	require.NotNil(t, f.session(t, cookie), "the session is kept")
	assert.Contains(t, buf.String(), sessionRefreshTransientMessage)
	assert.Contains(t, buf.String(), `"reason":"decrypt"`)
	assert.Equal(t, 0, f.refreshCalls())

	// It is still bounded: 24h after the last verification it ends.
	clockAt(sess.LastVerifiedAt, 25*time.Hour, f.s)
	assert.Equal(t, http.StatusUnauthorized, requestWith(t, f.s, cookie))
}

// rotatingIdP accepts each refresh token once and issues the next one, like an
// IdP with refresh token rotation and reuse detection.
func (f *browserFixture) rotatingIdP(delay time.Duration) {
	var mu sync.Mutex
	current := "rt-browser"
	n := 0
	f.refreshingIdP(func(form url.Values) (int, any) {
		time.Sleep(delay) // keep the window open for concurrent callers
		mu.Lock()
		defer mu.Unlock()
		if form.Get("refresh_token") != current {
			return 400, map[string]any{"error": "invalid_grant", "error_description": "refresh token reused"}
		}
		n++
		current = fmt.Sprintf("rt-rotated-%d", n)
		return 200, map[string]any{"id_token": f.refreshIDToken(nil), "refresh_token": current, "access_token": "at"}
	})
}

func TestSessionRefresh_ConcurrentRequestsRefreshOnce(t *testing.T) {
	f := newBrowserFixture(t, true)
	cookie, sess := f.lifecycleLogin(t)
	f.rotatingIdP(150 * time.Millisecond)
	clockAt(sess.LastVerifiedAt, 61*time.Minute, f.s)

	var wg sync.WaitGroup
	var bad atomic.Int32
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, rec := authenticate(t, f.s, "", cookie.Value)
			if rec.Code != http.StatusOK {
				bad.Add(1)
			}
		}()
	}
	wg.Wait()
	assert.Zero(t, bad.Load(), "every request is served")
	assert.Equal(t, 1, f.refreshCalls(), "exactly one IdP token call")
	require.NotNil(t, f.session(t, cookie), "the rotating refresh token did not lose the session")
}

func TestSessionRefresh_TwoReplicasRefreshOnce(t *testing.T) {
	f := newBrowserFixture(t, true)
	cookie, sess := f.lifecycleLogin(t)
	cfg := *f.s.oidcCfg
	s2 := NewServer(Config{}, f.st)
	t.Cleanup(s2.Close)
	s2.SetKeyManager(f.s.km)
	s2.SetOIDCConfig(&cfg)
	f.rotatingIdP(150 * time.Millisecond)
	clockAt(sess.LastVerifiedAt, 61*time.Minute, f.s, s2)

	var wg sync.WaitGroup
	var bad atomic.Int32
	for _, s := range []*Server{f.s, s2, f.s, s2} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, rec := authenticate(t, s, "", cookie.Value)
			if rec.Code != http.StatusOK {
				bad.Add(1)
			}
		}()
	}
	wg.Wait()
	assert.Zero(t, bad.Load())
	assert.Equal(t, 1, f.refreshCalls())
	require.NotNil(t, f.session(t, cookie))
}

func TestSessionRefresh_RotatedTokenIsUsedNextTime(t *testing.T) {
	f := newBrowserFixture(t, true)
	cookie, sess := f.lifecycleLogin(t)
	base := sess.LastVerifiedAt
	f.rotatingIdP(0)
	require.Equal(t, http.StatusOK, f.requestAt(t, base, 61*time.Minute, cookie))
	require.Equal(t, 1, f.refreshCalls())
	// A later check: the stored token must be the rotated one, or the IdP
	// refuses the reuse and the session would be deleted.
	require.Equal(t, http.StatusOK, f.requestAt(t, base, 125*time.Minute, cookie))
	require.Equal(t, 2, f.refreshCalls())
	assert.NotNil(t, f.session(t, cookie))
}

func TestSessionRefresh_GroupsClaim(t *testing.T) {
	cases := []struct {
		name       string
		idToken    func(f *browserFixture) any // value of the id_token field; nil omits it
		wantClaims []string
		wantStatus int
	}{
		{"claim absent means no groups", func(f *browserFixture) any { return f.refreshIDToken(map[string]any{"groups": nil}) }, []string{}, http.StatusForbidden},
		{"groups replaced", func(f *browserFixture) any { return f.refreshIDToken(map[string]any{"groups": []string{"dev"}}) }, []string{"dev"}, http.StatusForbidden},
		{"overage via _claim_names keeps stored claims", func(f *browserFixture) any {
			return f.refreshIDToken(map[string]any{"groups": nil, "_claim_names": map[string]any{"groups": "src1"}})
		}, []string{"admins"}, http.StatusOK},
		{"overage via hasgroups keeps stored claims", func(f *browserFixture) any {
			return f.refreshIDToken(map[string]any{"groups": nil, "hasgroups": true})
		}, []string{"admins"}, http.StatusOK},
		{"no id_token keeps stored claims", func(f *browserFixture) any { return nil }, []string{"admins"}, http.StatusOK},
		{"unverifiable id_token keeps stored claims", func(f *browserFixture) any { return "not-a-jwt" }, []string{"admins"}, http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newBrowserFixture(t, true)
			cookie, sess := f.lifecycleLogin(t)
			require.Equal(t, []string{"admins"}, sess.Claims)
			f.refreshingIdP(func(url.Values) (int, any) {
				body := map[string]any{"refresh_token": "rt-2", "access_token": "at2"}
				if v := tc.idToken(f); v != nil {
					body["id_token"] = v
				}
				return 200, body
			})
			clockAt(sess.LastVerifiedAt, 61*time.Minute, f.s)
			assert.Equal(t, tc.wantStatus, requestWith(t, f.s, cookie))
			require.Equal(t, 1, f.refreshCalls())
			assert.Equal(t, tc.wantClaims, f.session(t, cookie).Claims)
		})
	}
}

func TestRunSessionSweeper_DeletesExpiredSessionsOnly(t *testing.T) {
	f := newBrowserFixture(t, true)
	cookie, sess := f.lifecycleLogin(t)
	ctx := context.Background()
	mk := func(hash string, idle, abs, verified time.Duration) {
		_, err := f.st.CreateSession(ctx, sess.AccountID, hash, sess.Sub, sess.Email, sess.Role, sess.Claims, []byte{}, []byte{},
			time.Now().Add(idle), time.Now().Add(abs), time.Now().Add(verified), false)
		require.NoError(t, err)
	}
	mk("idle-expired", -time.Minute, time.Hour, 0)
	mk("abs-expired", time.Hour, -time.Minute, 0)
	mk("unverified", time.Hour, time.Hour, -25*time.Hour)

	sweepCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go RunSessionSweeper(sweepCtx, f.st, 20*time.Millisecond)
	require.Eventually(t, func() bool {
		a, _ := f.st.GetSessionByHash(ctx, "idle-expired")
		b, _ := f.st.GetSessionByHash(ctx, "abs-expired")
		c, _ := f.st.GetSessionByHash(ctx, "unverified")
		return a == nil && b == nil && c == nil
	}, 5*time.Second, 20*time.Millisecond)
	assert.NotNil(t, f.session(t, cookie), "a live session stays")
}
