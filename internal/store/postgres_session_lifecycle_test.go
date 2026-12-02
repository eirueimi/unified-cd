package store

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testWindow  = 24 * time.Hour
	testRecheck = time.Hour
)

func newLifecycleSession(t *testing.T, pg *Postgres, hash string, expires, absolute, verified time.Time) *Session {
	t.Helper()
	s, err := pg.CreateSession(context.Background(), testPATAccountID(t, pg), hash, "sub-"+hash, hash+"@example.com", "viewer",
		[]string{"g"}, []byte("dek"), []byte("ct"), expires, absolute, verified, false)
	require.NoError(t, err)
	return s
}

func TestSessionDeadlinesRoundTrip(t *testing.T) {
	pg := NewTestPostgres(t)
	ctx := context.Background()
	abs := time.Now().Add(7 * 24 * time.Hour).Truncate(time.Millisecond)
	ver := time.Now().Add(-time.Hour).Truncate(time.Millisecond)
	s := newLifecycleSession(t, pg, "h-abs", time.Now().Add(24*time.Hour), abs, ver)
	assert.WithinDuration(t, abs, s.AbsoluteExpiresAt, time.Millisecond)
	assert.WithinDuration(t, ver, s.LastVerifiedAt, time.Millisecond)
	got, err := pg.GetSessionByHash(ctx, "h-abs")
	require.NoError(t, err)
	assert.WithinDuration(t, abs, got.AbsoluteExpiresAt, time.Millisecond)
	assert.WithinDuration(t, ver, got.LastVerifiedAt, time.Millisecond)
}

func TestClaimSessionRefresh(t *testing.T) {
	pg := NewTestPostgres(t)
	ctx := context.Background()
	now := time.Now()
	s := newLifecycleSession(t, pg, "h-claim", now.Add(10*time.Hour), now.Add(7*24*time.Hour), now.Add(-2*time.Hour))

	got, ok, err := pg.ClaimSessionRefresh(ctx, s.ID, now, testRecheck, testWindow, time.Minute)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, s.ID, got.ID)
	assert.Equal(t, []byte("ct"), got.RefreshTokenCT)

	_, ok, err = pg.ClaimSessionRefresh(ctx, s.ID, now, testRecheck, testWindow, time.Minute)
	require.NoError(t, err)
	assert.False(t, ok, "a fresh claim blocks the next claimer")

	// A claim older than retryAfter is stale (the claimer crashed or failed).
	_, ok, err = pg.ClaimSessionRefresh(ctx, s.ID, now.Add(2*time.Minute), testRecheck, testWindow, time.Minute)
	require.NoError(t, err)
	assert.True(t, ok)

	// Completing releases the claim, records the verification and slides the
	// idle expiry, capped at the absolute deadline.
	later := now.Add(3 * time.Minute)
	require.NoError(t, pg.CompleteSessionRefresh(ctx, s.ID, []byte("dek2"), []byte("ct2"), later, testWindow))
	after, err := pg.GetSessionByHash(ctx, "h-claim")
	require.NoError(t, err)
	assert.WithinDuration(t, later, after.LastVerifiedAt, time.Millisecond)
	assert.WithinDuration(t, later.Add(testWindow), after.ExpiresAt, time.Millisecond)
	assert.Equal(t, []byte("ct2"), after.RefreshTokenCT)
	var claimed *time.Time
	require.NoError(t, pg.pool.QueryRow(ctx, `SELECT refresh_claimed_at FROM sessions WHERE id = $1`, s.ID).Scan(&claimed))
	assert.Nil(t, claimed)

	// Nothing to claim again until an hour after the verification.
	_, ok, err = pg.ClaimSessionRefresh(ctx, s.ID, later.Add(59*time.Minute), testRecheck, testWindow, time.Minute)
	require.NoError(t, err)
	assert.False(t, ok)
	_, ok, err = pg.ClaimSessionRefresh(ctx, s.ID, later.Add(61*time.Minute), testRecheck, testWindow, time.Minute)
	require.NoError(t, err)
	assert.True(t, ok)
}

func TestCompleteSessionRefresh_CapsAtAbsoluteDeadline(t *testing.T) {
	pg := NewTestPostgres(t)
	ctx := context.Background()
	now := time.Now()
	abs := now.Add(5 * time.Hour)
	s := newLifecycleSession(t, pg, "h-cap", now.Add(time.Hour), abs, now.Add(-2*time.Hour))
	require.NoError(t, pg.CompleteSessionRefresh(ctx, s.ID, []byte("d"), []byte("c"), now, testWindow))
	got, err := pg.GetSessionByHash(ctx, "h-cap")
	require.NoError(t, err)
	assert.WithinDuration(t, abs, got.ExpiresAt, time.Millisecond)
}

func TestClaimSessionRefresh_RefusesInvalidSessions(t *testing.T) {
	pg := NewTestPostgres(t)
	ctx := context.Background()
	now := time.Now()
	cases := map[string]*Session{
		"idle-expired":      newLifecycleSession(t, pg, "h-idle", now.Add(-time.Minute), now.Add(time.Hour), now.Add(-2*time.Hour)),
		"absolute-passed":   newLifecycleSession(t, pg, "h-absx", now.Add(time.Hour), now.Add(-time.Minute), now.Add(-2*time.Hour)),
		"verified-too-old":  newLifecycleSession(t, pg, "h-old", now.Add(time.Hour), now.Add(time.Hour), now.Add(-25*time.Hour)),
		"verified-recently": newLifecycleSession(t, pg, "h-fresh", now.Add(time.Hour), now.Add(time.Hour), now.Add(-time.Minute)),
	}
	for name, s := range cases {
		_, ok, err := pg.ClaimSessionRefresh(ctx, s.ID, now, testRecheck, testWindow, time.Minute)
		require.NoError(t, err, name)
		assert.False(t, ok, name)
	}
}

func TestClaimSessionRefresh_ConcurrentClaimersExactlyOneWins(t *testing.T) {
	pg := NewTestPostgres(t)
	now := time.Now()
	s := newLifecycleSession(t, pg, "h-race", now.Add(time.Hour), now.Add(48*time.Hour), now.Add(-2*time.Hour))
	var wins atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, ok, err := pg.ClaimSessionRefresh(context.Background(), s.ID, now, testRecheck, testWindow, time.Minute)
			if err == nil && ok {
				wins.Add(1)
			}
		}()
	}
	wg.Wait()
	assert.EqualValues(t, 1, wins.Load())
}

func TestTouchSession(t *testing.T) {
	pg := NewTestPostgres(t)
	ctx := context.Background()
	t0 := time.Now().Truncate(time.Millisecond)
	s := newLifecycleSession(t, pg, "h-touch", t0.Add(15*time.Hour), t0.Add(7*24*time.Hour), t0)
	get := func() *Session {
		got, err := pg.GetSessionByHash(ctx, "h-touch")
		require.NoError(t, err)
		return got
	}

	// First touch slides the idle expiry to now+24h, capped at last_verified_at+24h.
	require.NoError(t, pg.TouchSession(ctx, s.ID, t0.Add(9*time.Hour), testWindow))
	assert.WithinDuration(t, t0.Add(24*time.Hour), get().ExpiresAt, time.Millisecond, "capped at last_verified_at + 24h")
	assert.WithinDuration(t, t0.Add(9*time.Hour), *get().LastUsedAt, time.Millisecond)

	// Throttled: a touch less than a minute later writes nothing.
	require.NoError(t, pg.TouchSession(ctx, s.ID, t0.Add(9*time.Hour+30*time.Second), testWindow))
	assert.WithinDuration(t, t0.Add(9*time.Hour), *get().LastUsedAt, time.Millisecond)
	require.NoError(t, pg.TouchSession(ctx, s.ID, t0.Add(9*time.Hour+61*time.Second), testWindow))
	assert.WithinDuration(t, t0.Add(9*time.Hour+61*time.Second), *get().LastUsedAt, time.Millisecond)

	// After a verification the window moves with it; the absolute deadline caps.
	require.NoError(t, pg.CompleteSessionRefresh(ctx, s.ID, []byte("d"), []byte("c"), t0.Add(10*time.Hour), testWindow))
	require.NoError(t, pg.TouchSession(ctx, s.ID, t0.Add(20*time.Hour), testWindow))
	assert.WithinDuration(t, t0.Add(34*time.Hour), get().ExpiresAt, time.Millisecond)
}

func TestTouchSession_NeverSlidesWithoutRefreshToken(t *testing.T) {
	pg := NewTestPostgres(t)
	ctx := context.Background()
	t0 := time.Now().Truncate(time.Millisecond)
	s, err := pg.CreateSession(ctx, testPATAccountID(t, pg), "h-norefresh", "s", "e@example.com", "viewer", nil,
		[]byte{}, []byte{}, t0.Add(24*time.Hour), t0.Add(24*time.Hour), t0, false)
	require.NoError(t, err)
	require.NoError(t, pg.TouchSession(ctx, s.ID, t0.Add(10*time.Hour), testWindow))
	got, err := pg.GetSessionByHash(ctx, "h-norefresh")
	require.NoError(t, err)
	assert.WithinDuration(t, t0.Add(24*time.Hour), got.ExpiresAt, time.Millisecond)
}

func TestDeleteExpiredSessions(t *testing.T) {
	pg := NewTestPostgres(t)
	ctx := context.Background()
	now := time.Now()
	live := now.Add(time.Hour)
	newLifecycleSession(t, pg, "h-live", live, live.Add(time.Hour), now)
	newLifecycleSession(t, pg, "h-idle", now.Add(-time.Second), live, now)
	newLifecycleSession(t, pg, "h-abs", live, now.Add(-time.Second), now)
	newLifecycleSession(t, pg, "h-unverified", live, live, now.Add(-25*time.Hour))
	n, err := pg.DeleteExpiredSessions(ctx, now, testWindow)
	require.NoError(t, err)
	assert.EqualValues(t, 3, n)
	for hash, want := range map[string]bool{"h-live": true, "h-idle": false, "h-abs": false, "h-unverified": false} {
		got, err := pg.GetSessionByHash(ctx, hash)
		require.NoError(t, err)
		assert.Equal(t, want, got != nil, hash)
	}
}

func TestMigration039SessionLifecycle(t *testing.T) {
	dsn := NewEmptyTestDatabase(t)
	require.NoError(t, (&Postgres{}).MigrateTo(dsn, 38))
	pg, err := NewPostgres(context.Background(), dsn)
	require.NoError(t, err)
	t.Cleanup(pg.Close)
	ctx := context.Background()

	var acct string
	require.NoError(t, pg.pool.QueryRow(ctx, `SELECT id::text FROM accounts LIMIT 1`).Scan(&acct))
	_, err = pg.pool.Exec(ctx, `INSERT INTO sessions(token_hash, sub, email, role, refresh_token_dek, refresh_token_ct, expires_at, created_at, account_id)
		VALUES ('t-old', 's', 'e@example.com', '', ''::bytea, ''::bytea, '2026-01-01T20:00:00Z', '2026-01-01T00:00:00Z', $1::uuid)`, acct)
	require.NoError(t, err)

	up, err := migrationsFS.ReadFile("migrations/039_session_lifecycle.up.sql")
	require.NoError(t, err)
	down, err := migrationsFS.ReadFile("migrations/039_session_lifecycle.down.sql")
	require.NoError(t, err)
	cols := func() (n int) {
		require.NoError(t, pg.pool.QueryRow(ctx, `SELECT count(*) FROM information_schema.columns
			WHERE table_name = 'sessions' AND column_name IN ('absolute_expires_at','last_verified_at','refresh_claimed_at')`).Scan(&n))
		return
	}
	require.Equal(t, 0, cols())
	_, err = pg.pool.Exec(ctx, string(up))
	require.NoError(t, err)
	require.Equal(t, 3, cols())

	var abs, ver time.Time
	require.NoError(t, pg.pool.QueryRow(ctx, `SELECT absolute_expires_at, last_verified_at FROM sessions WHERE token_hash = 't-old'`).Scan(&abs, &ver))
	assert.True(t, abs.Equal(time.Date(2026, 1, 8, 0, 0, 0, 0, time.UTC)), "backfilled to created_at + 7 days, got %s", abs)
	assert.True(t, ver.Equal(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)), "backfilled from expires_at - 24h, clamped to created_at, got %s", ver)

	// A replica that predates the migration inserts neither column: the defaults apply.
	_, err = pg.pool.Exec(ctx, `INSERT INTO sessions(token_hash, sub, email, role, refresh_token_dek, refresh_token_ct, expires_at, account_id)
		VALUES ('t-oldrepl', 's', 'e@example.com', '', ''::bytea, ''::bytea, now(), $1::uuid)`, acct)
	require.NoError(t, err)
	require.NoError(t, pg.pool.QueryRow(ctx, `SELECT absolute_expires_at, last_verified_at FROM sessions WHERE token_hash = 't-oldrepl'`).Scan(&abs, &ver))
	assert.WithinDuration(t, time.Now().Add(7*24*time.Hour), abs, time.Minute)
	assert.WithinDuration(t, time.Now(), ver, time.Minute)
	_, err = pg.pool.Exec(ctx, `INSERT INTO sessions(token_hash, sub, email, role, refresh_token_dek, refresh_token_ct, expires_at, absolute_expires_at, account_id)
		VALUES ('t-null', 's', 'e@example.com', '', ''::bytea, ''::bytea, now(), NULL, $1::uuid)`, acct)
	require.Error(t, err, "absolute_expires_at is NOT NULL")
	_, err = pg.pool.Exec(ctx, `DELETE FROM sessions WHERE token_hash = 't-oldrepl'`)
	require.NoError(t, err)

	_, err = pg.pool.Exec(ctx, string(down))
	require.NoError(t, err)
	require.Equal(t, 0, cols())
	_, err = pg.pool.Exec(ctx, string(up))
	require.NoError(t, err)
	require.Equal(t, 3, cols())
}

func TestMigration040SessionHostCookie(t *testing.T) {
	dsn := NewEmptyTestDatabase(t)
	require.NoError(t, (&Postgres{}).MigrateTo(dsn, 39))
	pg, err := NewPostgres(context.Background(), dsn)
	require.NoError(t, err)
	t.Cleanup(pg.Close)
	ctx := context.Background()

	var acct string
	require.NoError(t, pg.pool.QueryRow(ctx, `SELECT id::text FROM accounts LIMIT 1`).Scan(&acct))
	_, err = pg.pool.Exec(ctx, `INSERT INTO sessions(token_hash, sub, email, role, refresh_token_dek, refresh_token_ct, expires_at, account_id)
		VALUES ('t-old', 's', 'e@example.com', '', ''::bytea, ''::bytea, now() + interval '1 hour', $1::uuid)`, acct)
	require.NoError(t, err)

	up, err := migrationsFS.ReadFile("migrations/040_session_host_cookie.up.sql")
	require.NoError(t, err)
	down, err := migrationsFS.ReadFile("migrations/040_session_host_cookie.down.sql")
	require.NoError(t, err)
	has := func() (n int) {
		require.NoError(t, pg.pool.QueryRow(ctx, `SELECT count(*) FROM information_schema.columns
			WHERE table_name = 'sessions' AND column_name = 'host_cookie'`).Scan(&n))
		return
	}
	require.Equal(t, 0, has())
	_, err = pg.pool.Exec(ctx, string(up))
	require.NoError(t, err)
	require.Equal(t, 1, has())

	var host bool
	require.NoError(t, pg.pool.QueryRow(ctx, `SELECT host_cookie FROM sessions WHERE token_hash = 't-old'`).Scan(&host))
	assert.False(t, host, "existing sessions are not host-cookie sessions")

	// A replica that predates the migration names no host_cookie: the default applies.
	_, err = pg.pool.Exec(ctx, `INSERT INTO sessions(token_hash, sub, email, role, refresh_token_dek, refresh_token_ct, expires_at, account_id)
		VALUES ('t-oldrepl', 's', 'e@example.com', '', ''::bytea, ''::bytea, now() + interval '1 hour', $1::uuid)`, acct)
	require.NoError(t, err)
	require.NoError(t, pg.pool.QueryRow(ctx, `SELECT host_cookie FROM sessions WHERE token_hash = 't-oldrepl'`).Scan(&host))
	assert.False(t, host)

	// CreateSession records the flag and reads it back.
	exp := time.Now().Add(time.Hour)
	for hash, want := range map[string]bool{"t-host": true, "t-plain": false} {
		sess, err := pg.CreateSession(ctx, acct, hash, "s", "e@example.com", "viewer", nil, []byte{}, []byte{}, exp, exp, time.Now(), want)
		require.NoError(t, err)
		assert.Equal(t, want, sess.HostCookie)
		got, err := pg.GetSessionByHash(ctx, hash)
		require.NoError(t, err)
		assert.Equal(t, want, got.HostCookie)
	}

	_, err = pg.pool.Exec(ctx, string(down))
	require.NoError(t, err)
	require.Equal(t, 0, has())
	_, err = pg.pool.Exec(ctx, string(up))
	require.NoError(t, err)
	require.Equal(t, 1, has())
}

func TestMigration041AccountEmailVerifiedUpDown(t *testing.T) {
	pg := NewTestPostgres(t)
	ctx := context.Background()
	a, err := pg.UpsertHumanAccount(ctx, "s41", "", nil, "e@example.com", true, nil)
	require.NoError(t, err)
	require.True(t, a.EmailVerified)

	up, err := migrationsFS.ReadFile("migrations/041_account_email_verified.up.sql")
	require.NoError(t, err)
	down, err := migrationsFS.ReadFile("migrations/041_account_email_verified.down.sql")
	require.NoError(t, err)
	has := func() (n int) {
		require.NoError(t, pg.pool.QueryRow(ctx, `SELECT count(*) FROM information_schema.columns
			WHERE table_name = 'accounts' AND column_name = 'email_verified'`).Scan(&n))
		return
	}
	require.Equal(t, 1, has())
	_, err = pg.pool.Exec(ctx, string(down))
	require.NoError(t, err)
	require.Equal(t, 0, has())
	_, err = pg.pool.Exec(ctx, string(up))
	require.NoError(t, err)
	require.Equal(t, 1, has())
	var v bool
	require.NoError(t, pg.pool.QueryRow(ctx, `SELECT email_verified FROM accounts WHERE oidc_sub = 's41'`).Scan(&v))
	require.False(t, v, "existing rows are unverified after a down/up cycle")
}

func TestGetHumanAccountByEmailPrefersEnabledThenRecent(t *testing.T) {
	pg := NewTestPostgres(t)
	ctx := context.Background()
	old, err := pg.UpsertHumanAccount(ctx, "old", "", nil, "same@example.com", false, nil)
	require.NoError(t, err)
	_, err = pg.UpsertHumanAccount(ctx, "new", "", nil, "same@example.com", true, nil)
	require.NoError(t, err)
	got, err := pg.GetHumanAccountByEmail(ctx, "same@example.com")
	require.NoError(t, err)
	require.Equal(t, "new", got.OIDCSub, "most recently seen")
	require.NoError(t, pg.SetAccountDisabled(ctx, old.ID, true))
	_, err = pg.UpsertHumanAccount(ctx, "old", "", nil, "same@example.com", false, nil) // seen last, but disabled
	require.NoError(t, err)
	got, err = pg.GetHumanAccountByEmail(ctx, "same@example.com")
	require.NoError(t, err)
	require.Equal(t, "new", got.OIDCSub, "enabled before disabled")
	none, err := pg.GetHumanAccountByEmail(ctx, "Same@example.com")
	require.NoError(t, err)
	require.Nil(t, none, "exact match only")
}
