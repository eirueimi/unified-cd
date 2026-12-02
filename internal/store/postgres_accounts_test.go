package store

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func accountByName(t *testing.T, pg *Postgres, name string) Account {
	t.Helper()
	all, err := pg.ListAccounts(context.Background())
	require.NoError(t, err)
	for _, a := range all {
		if a.Kind == AccountKindService && a.Name == name {
			return a
		}
	}
	t.Fatalf("service account %q not found", name)
	return Account{}
}

func TestSyncServiceAccounts(t *testing.T) {
	pg := NewTestPostgres(t)
	ctx := context.Background()

	require.NoError(t, pg.SyncServiceAccounts(ctx, []string{"a", "b"}))
	a1 := accountByName(t, pg, "a")
	assert.Nil(t, a1.DisabledAt)

	require.NoError(t, pg.SyncServiceAccounts(ctx, []string{"b"}))
	assert.NotNil(t, accountByName(t, pg, "a").DisabledAt)
	assert.Nil(t, accountByName(t, pg, "b").DisabledAt)
	assert.Nil(t, accountByName(t, pg, "admin").DisabledAt)

	require.NoError(t, pg.SyncServiceAccounts(ctx, []string{"a", "b"}))
	a2 := accountByName(t, pg, "a")
	assert.Nil(t, a2.DisabledAt)
	assert.Equal(t, a1.ID, a2.ID)

	require.NoError(t, pg.SyncServiceAccounts(ctx, nil))
	assert.NotNil(t, accountByName(t, pg, "a").DisabledAt)
	assert.NotNil(t, accountByName(t, pg, "b").DisabledAt)
	assert.Nil(t, accountByName(t, pg, "admin").DisabledAt)
}

func TestInitialTokenClaimAndConsume(t *testing.T) {
	pg := NewTestPostgres(t)
	ctx := context.Background()

	st, err := pg.GetBootstrapState(ctx)
	require.NoError(t, err)
	assert.False(t, st.Done)
	assert.Equal(t, "", st.InitialTokenHash)

	var wg sync.WaitGroup
	results := make([]bool, 2)
	for i, h := range []string{"hash-a", "hash-b"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok, err := pg.ClaimInitialToken(ctx, h)
			assert.NoError(t, err)
			results[i] = ok
		}()
	}
	wg.Wait()
	assert.NotEqual(t, results[0], results[1], "exactly one claim wins")
	st, err = pg.GetBootstrapState(ctx)
	require.NoError(t, err)
	winner := st.InitialTokenHash
	require.NotEmpty(t, winner)

	ok, err := pg.ConsumeInitialToken(ctx, "wrong")
	require.NoError(t, err)
	assert.False(t, ok)

	consumed := make([]bool, 2)
	for i := range consumed {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok, err := pg.ConsumeInitialToken(ctx, winner)
			assert.NoError(t, err)
			consumed[i] = ok
		}()
	}
	wg.Wait()
	assert.NotEqual(t, consumed[0], consumed[1], "exactly one consume wins")

	st, err = pg.GetBootstrapState(ctx)
	require.NoError(t, err)
	assert.True(t, st.Done)
	assert.Equal(t, "", st.InitialTokenHash)

	ok, err = pg.ClaimInitialToken(ctx, "hash-c")
	require.NoError(t, err)
	assert.False(t, ok)
}

func TestSetAdminEnabledUntil(t *testing.T) {
	pg := NewTestPostgres(t)
	ctx := context.Background()
	until := time.Now().Add(time.Hour).UTC().Truncate(time.Millisecond)
	require.NoError(t, pg.SetAdminEnabledUntil(ctx, until))
	st, err := pg.GetBootstrapState(ctx)
	require.NoError(t, err)
	require.NotNil(t, st.AdminEnabledUntil)
	assert.True(t, st.AdminEnabledUntil.Equal(until))
}

func TestUpsertHumanAccountKeepsDisabled(t *testing.T) {
	pg := NewTestPostgres(t)
	ctx := context.Background()

	a, err := pg.UpsertHumanAccount(ctx, "sub1", "https://issuer.example.com", nil, "a@example.com", false, []string{"g1"})
	require.NoError(t, err)
	assert.Equal(t, AccountKindHuman, a.Kind)
	require.NoError(t, pg.SetAccountDisabled(ctx, a.ID, true))

	b, err := pg.UpsertHumanAccount(ctx, "sub1", "https://issuer.example.com", nil, "b@example.com", false, []string{"g2"})
	require.NoError(t, err)
	assert.Equal(t, a.ID, b.ID)
	assert.NotNil(t, b.DisabledAt)
	assert.Equal(t, []string{"g2"}, b.Claims)
	assert.Equal(t, "b@example.com", b.Email)
	assert.NotNil(t, b.LastSeenAt)

	got, err := pg.GetAccount(ctx, a.ID)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.NotNil(t, got.DisabledAt)
	missing, err := pg.GetAccount(ctx, "00000000-0000-0000-0000-000000000000")
	require.NoError(t, err)
	assert.Nil(t, missing)
}

func TestAccountPATsAndSessions(t *testing.T) {
	pg := NewTestPostgres(t)
	ctx := context.Background()
	acc, err := pg.UpsertHumanAccount(ctx, "sub1", "", nil, "a@example.com", false, nil)
	require.NoError(t, err)

	pat, err := pg.CreatePAT(ctx, NewPAT{Name: "p", TokenHash: "h", AccountID: acc.ID, Permissions: []string{"job.read"}, CreatedBy: "oidc:sub1"})
	require.NoError(t, err)
	assert.Equal(t, acc.ID, pat.AccountID)
	list, err := pg.ListPATsByAccount(ctx, acc.ID)
	require.NoError(t, err)
	require.Len(t, list, 1)

	ok, err := pg.DeleteAccountPAT(ctx, pat.ID, "00000000-0000-0000-0000-000000000000")
	require.NoError(t, err)
	assert.False(t, ok)
	ok, err = pg.DeleteAccountPAT(ctx, pat.ID, acc.ID)
	require.NoError(t, err)
	assert.True(t, ok)

	s, err := pg.CreateSession(ctx, acc.ID, "th", "sub1", "a@example.com", "", []string{"g"}, []byte("d"), []byte("c"), time.Now().Add(time.Hour), time.Now().Add(2*time.Hour), time.Now(), false)
	require.NoError(t, err)
	assert.Equal(t, acc.ID, s.AccountID)
	got, err := pg.GetSessionByHash(ctx, "th")
	require.NoError(t, err)
	assert.Equal(t, acc.ID, got.AccountID)
}

func TestRefreshHumanAccountClaims(t *testing.T) {
	pg := NewTestPostgres(t)
	ctx := context.Background()

	// An identity that was never admitted has no row, and none is created.
	got, err := pg.RefreshHumanAccountClaims(ctx, "ghost", "", nil, "ghost@example.com", false, []string{"g"})
	require.NoError(t, err)
	assert.Nil(t, got)
	none, err := pg.GetHumanAccountBySub(ctx, "ghost")
	require.NoError(t, err)
	assert.Nil(t, none)

	acct, err := pg.UpsertHumanAccount(ctx, "u1", "https://issuer.example", nil, "old@example.com", false, []string{"admins"})
	require.NoError(t, err)
	require.NoError(t, pg.SetAccountDisabled(ctx, acct.ID, true))

	got, err = pg.RefreshHumanAccountClaims(ctx, "u1", "", nil, "new@example.com", false, []string{})
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "new@example.com", got.Email)
	assert.Empty(t, got.Claims)
	assert.NotNil(t, got.DisabledAt, "refresh must not clear disabled_at")
	assert.Equal(t, "https://issuer.example", got.OIDCIssuer)
	assert.True(t, got.LastSeenAt.Equal(*acct.LastSeenAt), "refresh must not touch last_seen_at")
}

func TestAccountEmailVerifiedIsStoredAndRefreshed(t *testing.T) {
	pg := NewTestPostgres(t)
	ctx := context.Background()

	a, err := pg.UpsertHumanAccount(ctx, "sub1", "https://issuer.example.com", nil, "a@example.com", true, nil)
	require.NoError(t, err)
	assert.True(t, a.EmailVerified)

	// The next login without a verified e-mail clears the flag.
	b, err := pg.UpsertHumanAccount(ctx, "sub1", "https://issuer.example.com", nil, "a@example.com", false, nil)
	require.NoError(t, err)
	assert.False(t, b.EmailVerified)

	got, err := pg.RefreshHumanAccountClaims(ctx, "sub1", "", nil, "a@example.com", true, []string{"g"})
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.True(t, got.EmailVerified)
	again, err := pg.GetHumanAccountBySub(ctx, "sub1")
	require.NoError(t, err)
	assert.True(t, again.EmailVerified)
}

func TestUpsertHumanAccountIssuerBinding(t *testing.T) {
	const old, cur = "https://old.example.com", "https://new.example.com"
	ctx := context.Background()

	t.Run("matching issuer updates", func(t *testing.T) {
		pg := NewTestPostgres(t)
		a, err := pg.UpsertHumanAccount(ctx, "s", cur, nil, "a@example.com", false, nil)
		require.NoError(t, err)
		b, err := pg.UpsertHumanAccount(ctx, "s", cur, nil, "b@example.com", false, nil)
		require.NoError(t, err)
		assert.Equal(t, a.ID, b.ID)
		assert.Equal(t, "b@example.com", b.Email)
		assert.Empty(t, b.AdoptedFrom)
	})

	t.Run("empty stored issuer is refused unless adopt lists the empty string", func(t *testing.T) {
		pg := NewTestPostgres(t)
		_, err := pg.UpsertHumanAccount(ctx, "s", "", nil, "a@example.com", false, nil)
		require.NoError(t, err)
		_, err = pg.UpsertHumanAccount(ctx, "s", cur, nil, "a@example.com", false, nil)
		var mm *ErrAccountIssuerMismatch
		require.True(t, errors.As(err, &mm), "got %v", err)
		b, err := pg.UpsertHumanAccount(ctx, "s", cur, []string{""}, "a@example.com", false, nil)
		require.NoError(t, err)
		assert.Equal(t, cur, b.OIDCIssuer)
		assert.Empty(t, b.AdoptedFrom, "an empty stored issuer is not reported as an adoption")
	})

	t.Run("adopt-listed issuer is rewritten", func(t *testing.T) {
		pg := NewTestPostgres(t)
		a, err := pg.UpsertHumanAccount(ctx, "s", old, nil, "a@example.com", false, nil)
		require.NoError(t, err)
		b, err := pg.UpsertHumanAccount(ctx, "s", cur, []string{"https://other", old}, "a@example.com", false, nil)
		require.NoError(t, err)
		assert.Equal(t, a.ID, b.ID)
		assert.Equal(t, cur, b.OIDCIssuer)
		assert.Equal(t, old, b.AdoptedFrom)
		again, err := pg.UpsertHumanAccount(ctx, "s", cur, []string{old}, "a@example.com", false, nil)
		require.NoError(t, err)
		assert.Empty(t, again.AdoptedFrom, "adoption is reported once")
	})

	t.Run("foreign issuer is refused and the row is untouched", func(t *testing.T) {
		pg := NewTestPostgres(t)
		a, err := pg.UpsertHumanAccount(ctx, "s", old, nil, "a@example.com", false, []string{"g1"})
		require.NoError(t, err)
		_, err = pg.UpsertHumanAccount(ctx, "s", cur, nil, "evil@example.com", true, []string{"g2"})
		var mm *ErrAccountIssuerMismatch
		require.True(t, errors.As(err, &mm), "got %v", err)
		assert.Equal(t, a.ID, mm.AccountID)
		assert.Equal(t, old, mm.StoredIssuer)
		got, err := pg.GetHumanAccountBySub(ctx, "s")
		require.NoError(t, err)
		assert.Equal(t, old, got.OIDCIssuer)
		assert.Equal(t, "a@example.com", got.Email)
		assert.Equal(t, []string{"g1"}, got.Claims)
		assert.True(t, got.LastSeenAt.Equal(*a.LastSeenAt), "last_seen_at must not move")
	})

	t.Run("refresh of a foreign issuer account is a no-op", func(t *testing.T) {
		pg := NewTestPostgres(t)
		_, err := pg.UpsertHumanAccount(ctx, "s", old, nil, "a@example.com", false, []string{"g1"})
		require.NoError(t, err)
		got, err := pg.RefreshHumanAccountClaims(ctx, "s", cur, nil, "evil@example.com", true, []string{"g2"})
		require.NoError(t, err)
		assert.Nil(t, got)
		stored, err := pg.GetHumanAccountBySub(ctx, "s")
		require.NoError(t, err)
		assert.Equal(t, "a@example.com", stored.Email)
		got, err = pg.RefreshHumanAccountClaims(ctx, "s", cur, []string{old}, "b@example.com", false, []string{"g3"})
		require.NoError(t, err)
		require.NotNil(t, got)
		assert.Equal(t, old, got.OIDCIssuer, "refresh never rewrites the issuer")
	})

	t.Run("concurrent logins from two issuers: exactly one wins", func(t *testing.T) {
		pg := NewTestPostgres(t)
		_, err := pg.UpsertHumanAccount(ctx, "s", "", nil, "a@example.com", false, nil)
		require.NoError(t, err)
		const n = 16
		var wg sync.WaitGroup
		results := make([]error, n)
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				iss := old
				if i%2 == 1 {
					iss = cur
				}
				_, results[i] = pg.UpsertHumanAccount(ctx, "s", iss, []string{""}, "a@example.com", false, nil)
			}(i)
		}
		wg.Wait()
		got, err := pg.GetHumanAccountBySub(ctx, "s")
		require.NoError(t, err)
		winner := got.OIDCIssuer
		require.Contains(t, []string{old, cur}, winner)
		for i, e := range results {
			iss := old
			if i%2 == 1 {
				iss = cur
			}
			if iss == winner {
				assert.NoError(t, e, "login %d from the winning issuer", i)
			} else {
				var mm *ErrAccountIssuerMismatch
				assert.True(t, errors.As(e, &mm), "login %d from the losing issuer: %v", i, e)
			}
		}
	})
}

func TestBindLegacyHumanAccounts(t *testing.T) {
	pg := NewTestPostgres(t)
	ctx := context.Background()
	_, err := pg.UpsertHumanAccount(ctx, "legacy1", "", nil, "a@example.com", false, nil)
	require.NoError(t, err)
	_, err = pg.UpsertHumanAccount(ctx, "legacy2", "", nil, "b@example.com", false, nil)
	require.NoError(t, err)
	_, err = pg.UpsertHumanAccount(ctx, "bound", "https://old.example.com", nil, "c@example.com", false, nil)
	require.NoError(t, err)

	n, err := pg.BindLegacyHumanAccounts(ctx, "https://idp.example.com")
	require.NoError(t, err)
	assert.EqualValues(t, 2, n)
	n, err = pg.BindLegacyHumanAccounts(ctx, "https://other.example.com")
	require.NoError(t, err)
	assert.EqualValues(t, 0, n, "idempotent: nothing left to bind")
	for sub, want := range map[string]string{"legacy1": "https://idp.example.com", "legacy2": "https://idp.example.com", "bound": "https://old.example.com"} {
		a, err := pg.GetHumanAccountBySub(ctx, sub)
		require.NoError(t, err)
		assert.Equal(t, want, a.OIDCIssuer, sub)
	}
	// With an empty issuer nothing is bound.
	_, err = pg.UpsertHumanAccount(ctx, "late", "", nil, "d@example.com", false, nil)
	require.NoError(t, err)
	n, err = pg.BindLegacyHumanAccounts(ctx, "")
	require.NoError(t, err)
	assert.EqualValues(t, 0, n)
}

func TestDeleteHumanAccount(t *testing.T) {
	pg := NewTestPostgres(t)
	ctx := context.Background()
	acc, err := pg.UpsertHumanAccount(ctx, "sub1", "", nil, "a@example.com", false, nil)
	require.NoError(t, err)
	pat, err := pg.CreatePAT(ctx, NewPAT{Name: "p", TokenHash: "h", AccountID: acc.ID, Permissions: []string{"job.read"}, CreatedBy: "x"})
	require.NoError(t, err)
	_, err = pg.CreateSession(ctx, acc.ID, "th", "sub1", "a@example.com", "", []string{"g"}, []byte("d"), []byte("c"), time.Now().Add(time.Hour), time.Now().Add(2*time.Hour), time.Now(), false)
	require.NoError(t, err)

	ok, err := pg.DeleteHumanAccount(ctx, "not-a-uuid")
	require.NoError(t, err)
	assert.False(t, ok)
	require.NoError(t, pg.SyncServiceAccounts(ctx, []string{"svc"}))
	svc := accountByName(t, pg, "svc")
	ok, err = pg.DeleteHumanAccount(ctx, svc.ID)
	require.NoError(t, err)
	assert.False(t, ok, "a service account is never deleted")

	ok, err = pg.DeleteHumanAccount(ctx, acc.ID)
	require.NoError(t, err)
	assert.True(t, ok)
	got, err := pg.GetAccount(ctx, acc.ID)
	require.NoError(t, err)
	assert.Nil(t, got)
	p, err := pg.GetPATByHash(ctx, "h")
	assert.True(t, p == nil || err != nil, "the PAT %v went with the account", pat.ID)
	sess, err := pg.GetSessionByHash(ctx, "th")
	assert.True(t, sess == nil || err != nil, "the session went with the account")
	// The sub is free again.
	_, err = pg.UpsertHumanAccount(ctx, "sub1", "https://idp.example.com", nil, "b@example.com", false, nil)
	require.NoError(t, err)
}

func TestCountAccountSessions(t *testing.T) {
	pg := NewTestPostgres(t)
	ctx := context.Background()
	acc, err := pg.UpsertHumanAccount(ctx, "sub1", "", nil, "a@example.com", false, nil)
	require.NoError(t, err)
	n, err := pg.CountAccountSessions(ctx, acc.ID)
	require.NoError(t, err)
	assert.Equal(t, 0, n)
	for _, h := range []string{"t1", "t2"} {
		_, err = pg.CreateSession(ctx, acc.ID, h, "sub1", "a@example.com", "", []string{"g"}, []byte("d"), []byte("c"), time.Now().Add(time.Hour), time.Now().Add(2*time.Hour), time.Now(), false)
		require.NoError(t, err)
	}
	n, err = pg.CountAccountSessions(ctx, acc.ID)
	require.NoError(t, err)
	assert.Equal(t, 2, n)
	n, err = pg.CountAccountSessions(ctx, "not-a-uuid")
	require.NoError(t, err)
	assert.Equal(t, 0, n)
}

func TestForeignIssuerHumanAccounts(t *testing.T) {
	pg := NewTestPostgres(t)
	ctx := context.Background()
	const cur = "https://idp.example.com"
	for _, a := range []struct{ sub, issuer string }{
		{"cur", cur},
		{"unbound", ""},
		{"slash1", cur + "/"},
		{"slash2", cur + "/"},
		{"case", "https://IDP.example.com"},
		{"adopted", "https://old.example.com"},
		{"other", "https://other.example.com"},
	} {
		_, err := pg.UpsertHumanAccount(ctx, a.sub, a.issuer, nil, a.sub+"@example.com", false, nil)
		require.NoError(t, err)
	}
	require.NoError(t, pg.SyncServiceAccounts(ctx, []string{"svc"}))

	got, err := pg.ForeignIssuerHumanAccounts(ctx, cur, []string{"https://old.example.com"})
	require.NoError(t, err)
	assert.Equal(t, []IssuerAccountCount{
		{Issuer: cur + "/", Count: 2},
		{Issuer: "https://IDP.example.com", Count: 1},
		{Issuer: "https://other.example.com", Count: 1},
	}, got, "the bound, unbound and adopted accounts are not foreign")

	got, err = pg.ForeignIssuerHumanAccounts(ctx, cur, nil)
	require.NoError(t, err)
	assert.Len(t, got, 4)
}
