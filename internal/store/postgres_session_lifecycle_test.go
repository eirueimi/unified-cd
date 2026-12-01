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

func newLifecycleSession(t *testing.T, pg *Postgres, hash string, expires, absolute time.Time) *Session {
	t.Helper()
	s, err := pg.CreateSession(context.Background(), testPATAccountID(t, pg), hash, "sub-"+hash, hash+"@example.com", "viewer",
		[]string{"g"}, []byte("dek"), []byte("ct"), expires, absolute)
	require.NoError(t, err)
	return s
}

func TestSessionAbsoluteExpiryRoundTrip(t *testing.T) {
	pg := NewTestPostgres(t)
	ctx := context.Background()
	abs := time.Now().Add(7 * 24 * time.Hour).Truncate(time.Millisecond)
	s := newLifecycleSession(t, pg, "h-abs", time.Now().Add(24*time.Hour), abs)
	assert.WithinDuration(t, abs, s.AbsoluteExpiresAt, time.Millisecond)
	got, err := pg.GetSessionByHash(ctx, "h-abs")
	require.NoError(t, err)
	assert.WithinDuration(t, abs, got.AbsoluteExpiresAt, time.Millisecond)
}

func TestClaimSessionRefresh(t *testing.T) {
	pg := NewTestPostgres(t)
	ctx := context.Background()
	soon := time.Now().Add(time.Hour)
	far := time.Now().Add(7 * 24 * time.Hour)
	s := newLifecycleSession(t, pg, "h-claim", soon, far)
	threshold := time.Now().Add(12 * time.Hour)

	got, ok, err := pg.ClaimSessionRefresh(ctx, s.ID, threshold, time.Minute)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, s.ID, got.ID)
	assert.Equal(t, []byte("ct"), got.RefreshTokenCT)

	_, ok, err = pg.ClaimSessionRefresh(ctx, s.ID, threshold, time.Minute)
	require.NoError(t, err)
	assert.False(t, ok, "a fresh claim blocks the next claimer")

	// A claim older than retryAfter is stale (the claimer crashed or failed).
	_, err = pg.pool.Exec(ctx, `UPDATE sessions SET refresh_claimed_at = now() - interval '2 minutes' WHERE id = $1`, s.ID)
	require.NoError(t, err)
	_, ok, err = pg.ClaimSessionRefresh(ctx, s.ID, threshold, time.Minute)
	require.NoError(t, err)
	assert.True(t, ok)

	// Completing releases the claim and extends the idle expiry, capped at the absolute deadline.
	require.NoError(t, pg.CompleteSessionRefresh(ctx, s.ID, []byte("dek2"), []byte("ct2"), far.Add(48*time.Hour)))
	after, err := pg.GetSessionByHash(ctx, "h-claim")
	require.NoError(t, err)
	assert.WithinDuration(t, far, after.ExpiresAt, time.Millisecond, "capped at absolute_expires_at")
	assert.Equal(t, []byte("ct2"), after.RefreshTokenCT)
	var claimed *time.Time
	require.NoError(t, pg.pool.QueryRow(ctx, `SELECT refresh_claimed_at FROM sessions WHERE id = $1`, s.ID).Scan(&claimed))
	assert.Nil(t, claimed)

	// Nothing to claim once the idle expiry is past the threshold.
	_, ok, err = pg.ClaimSessionRefresh(ctx, s.ID, threshold, time.Minute)
	require.NoError(t, err)
	assert.False(t, ok)
}

func TestClaimSessionRefresh_RefusesExpiredSessions(t *testing.T) {
	pg := NewTestPostgres(t)
	ctx := context.Background()
	threshold := time.Now().Add(12 * time.Hour)
	idle := newLifecycleSession(t, pg, "h-idle", time.Now().Add(-time.Minute), time.Now().Add(time.Hour))
	_, ok, err := pg.ClaimSessionRefresh(ctx, idle.ID, threshold, time.Minute)
	require.NoError(t, err)
	assert.False(t, ok, "idle-expired")
	abs := newLifecycleSession(t, pg, "h-absx", time.Now().Add(time.Hour), time.Now().Add(-time.Minute))
	_, ok, err = pg.ClaimSessionRefresh(ctx, abs.ID, threshold, time.Minute)
	require.NoError(t, err)
	assert.False(t, ok, "absolute deadline passed")
}

func TestClaimSessionRefresh_ConcurrentClaimersExactlyOneWins(t *testing.T) {
	pg := NewTestPostgres(t)
	s := newLifecycleSession(t, pg, "h-race", time.Now().Add(time.Hour), time.Now().Add(48*time.Hour))
	var wins atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, ok, err := pg.ClaimSessionRefresh(context.Background(), s.ID, time.Now().Add(12*time.Hour), time.Minute)
			if err == nil && ok {
				wins.Add(1)
			}
		}()
	}
	wg.Wait()
	assert.EqualValues(t, 1, wins.Load())
}

func TestDeleteExpiredSessions(t *testing.T) {
	pg := NewTestPostgres(t)
	ctx := context.Background()
	live := time.Now().Add(time.Hour)
	newLifecycleSession(t, pg, "h-live", live, live.Add(time.Hour))
	newLifecycleSession(t, pg, "h-idle", time.Now().Add(-time.Second), live)
	newLifecycleSession(t, pg, "h-abs", live, time.Now().Add(-time.Second))
	n, err := pg.DeleteExpiredSessions(ctx)
	require.NoError(t, err)
	assert.EqualValues(t, 2, n)
	for hash, want := range map[string]bool{"h-live": true, "h-idle": false, "h-abs": false} {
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
		VALUES ('t-old', 's', 'e@example.com', '', ''::bytea, ''::bytea, now() + interval '1 hour', '2026-01-01T00:00:00Z', $1::uuid)`, acct)
	require.NoError(t, err)

	up, err := migrationsFS.ReadFile("migrations/039_session_lifecycle.up.sql")
	require.NoError(t, err)
	down, err := migrationsFS.ReadFile("migrations/039_session_lifecycle.down.sql")
	require.NoError(t, err)
	cols := func() (n int) {
		require.NoError(t, pg.pool.QueryRow(ctx, `SELECT count(*) FROM information_schema.columns
			WHERE table_name = 'sessions' AND column_name IN ('absolute_expires_at','refresh_claimed_at')`).Scan(&n))
		return
	}
	require.Equal(t, 0, cols())
	_, err = pg.pool.Exec(ctx, string(up))
	require.NoError(t, err)
	require.Equal(t, 2, cols())

	var abs time.Time
	require.NoError(t, pg.pool.QueryRow(ctx, `SELECT absolute_expires_at FROM sessions WHERE token_hash = 't-old'`).Scan(&abs))
	assert.True(t, abs.Equal(time.Date(2026, 1, 8, 0, 0, 0, 0, time.UTC)), "backfilled to created_at + 7 days, got %s", abs)
	// A replica that predates the migration inserts no absolute_expires_at: the default applies.
	_, err = pg.pool.Exec(ctx, `INSERT INTO sessions(token_hash, sub, email, role, refresh_token_dek, refresh_token_ct, expires_at, account_id)
		VALUES ('t-oldrepl', 's', 'e@example.com', '', ''::bytea, ''::bytea, now(), $1::uuid)`, acct)
	require.NoError(t, err)
	require.NoError(t, pg.pool.QueryRow(ctx, `SELECT absolute_expires_at FROM sessions WHERE token_hash = 't-oldrepl'`).Scan(&abs))
	assert.WithinDuration(t, time.Now().Add(7*24*time.Hour), abs, time.Minute)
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
	require.Equal(t, 2, cols())
}
