package controller

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eirueimi/unified-cd/internal/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const oldIssuerForTest = "https://old-idp.example.com/realms/prod"

// seedForeignAccount creates the account of sub "u1" bound to a former issuer,
// as if it had logged in through the previous IdP.
func (f *browserFixture) seedForeignAccount(t *testing.T) {
	t.Helper()
	_, err := f.st.UpsertHumanAccount(t.Context(), "u1", oldIssuerForTest, nil, "old@example.com", true, []string{"old-group"})
	require.NoError(t, err)
}

func (f *browserFixture) webLogin(t *testing.T) (code int, body string) {
	t.Helper()
	loc, cookie := f.webLoginStart(t, f.s)
	rec := f.webCallback(f.s, loc.Query().Get("state"), cookie, "&code=idp-code")
	return rec.Code, rec.Body.String()
}

func TestWebLoginRefusesAccountOfForeignIssuer(t *testing.T) {
	f := newBrowserFixture(t, true)
	f.seedForeignAccount(t)
	before, err := f.st.GetHumanAccountBySub(t.Context(), "u1")
	require.NoError(t, err)

	loc, cookie := f.webLoginStart(t, f.s)
	rec := f.webCallback(f.s, loc.Query().Get("state"), cookie, "&code=idp-code")
	require.Equal(t, http.StatusForbidden, rec.Code)
	assert.Contains(t, rec.Body.String(), msgAccountIssuerMismatch)
	assert.Contains(t, rec.Body.String(), "different identity provider")
	assert.False(t, hasSessionCookie(rec))

	after, err := f.st.GetHumanAccountBySub(t.Context(), "u1")
	require.NoError(t, err)
	assert.Equal(t, oldIssuerForTest, after.OIDCIssuer)
	assert.Equal(t, before.Email, after.Email)
	assert.Equal(t, before.Claims, after.Claims)
	assert.True(t, after.LastSeenAt.Equal(*before.LastSeenAt), "last_seen_at must not move")
}

func TestWebLoginAdoptsListedIssuer(t *testing.T) {
	f := newBrowserFixture(t, true)
	f.s.oidcCfg.AdoptIssuers = []string{"https://unrelated.example.com", oldIssuerForTest}
	f.seedForeignAccount(t)
	before, err := f.st.GetHumanAccountBySub(t.Context(), "u1")
	require.NoError(t, err)

	code, body := f.webLogin(t)
	require.Equal(t, http.StatusFound, code, body)

	after, err := f.st.GetHumanAccountBySub(t.Context(), "u1")
	require.NoError(t, err)
	assert.Equal(t, before.ID, after.ID, "the same account is kept")
	assert.Equal(t, f.idp.URL, after.OIDCIssuer, "the issuer is rewritten to the configured one")
}

func TestWebLoginAdoptsLegacyEmptyIssuer(t *testing.T) {
	f := newBrowserFixture(t, true)
	_, err := f.st.UpsertHumanAccount(t.Context(), "u1", "", nil, "u1@example.com", true, nil)
	require.NoError(t, err)
	code, body := f.webLogin(t)
	require.Equal(t, http.StatusFound, code, body)
	after, err := f.st.GetHumanAccountBySub(t.Context(), "u1")
	require.NoError(t, err)
	assert.Equal(t, f.idp.URL, after.OIDCIssuer)
}

func TestBearerIDTokenRefusesAccountOfForeignIssuer(t *testing.T) {
	f := newBrowserFixture(t, true)
	f.seedForeignAccount(t)

	rec := f.getAs(f.idToken([]string{"admins"}), "/api/v1/jobs")
	require.Equal(t, http.StatusForbidden, rec.Code)
	assert.Equal(t, msgAccountIssuerMismatch+"\n", rec.Body.String())
	after, err := f.st.GetHumanAccountBySub(t.Context(), "u1")
	require.NoError(t, err)
	assert.Equal(t, oldIssuerForTest, after.OIDCIssuer)
	assert.Equal(t, []string{"old-group"}, after.Claims)
}

func TestBearerIDTokenAdoptsListedIssuer(t *testing.T) {
	f := newBrowserFixture(t, true)
	f.s.oidcCfg.AdoptIssuers = []string{oldIssuerForTest}
	f.seedForeignAccount(t)

	rec := f.getAs(f.idToken([]string{"admins"}), "/api/v1/jobs")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	after, err := f.st.GetHumanAccountBySub(t.Context(), "u1")
	require.NoError(t, err)
	assert.Equal(t, f.idp.URL, after.OIDCIssuer)
}

// A refused (no role) identity must not refresh the snapshot of an account
// that belongs to another issuer, on either path.
func TestRefusedIdentityDoesNotTouchForeignIssuerAccount(t *testing.T) {
	f := newBrowserFixture(t, true)
	f.seedForeignAccount(t)
	f.groups = []string{"nobody"}

	code, _ := f.webLogin(t)
	require.Equal(t, http.StatusForbidden, code)
	require.Equal(t, http.StatusForbidden, f.getAs(f.idToken([]string{"nobody"}), "/api/v1/jobs").Code)

	after, err := f.st.GetHumanAccountBySub(t.Context(), "u1")
	require.NoError(t, err)
	assert.Equal(t, "old@example.com", after.Email)
	assert.Equal(t, []string{"old-group"}, after.Claims)
	assert.Equal(t, oldIssuerForTest, after.OIDCIssuer)
}

// PATs created under the old issuer keep resolving their grants from the
// stored account (documented behaviour).
func TestForeignIssuerAccountPATsKeepWorking(t *testing.T) {
	f := newBrowserFixture(t, true)
	f.seedForeignAccount(t)
	createOwnedPATForTest(t, f.st, ownedPATInput{Name: "p", TokenHash: HashToken("old-pat"),
		Owner: ownerIdentity{Sub: "u1", Email: "u1@example.com", Claims: []string{"admins"}}})
	acct, err := f.st.GetHumanAccountBySub(t.Context(), "u1")
	require.NoError(t, err)
	require.NotEqual(t, f.idp.URL, acct.OIDCIssuer)
	assert.Equal(t, http.StatusOK, f.getAs("old-pat", "/api/v1/jobs").Code)
}

// upsertCountingStore counts UpsertHumanAccount calls.
type upsertCountingStore struct {
	store.Store
	n atomic.Int32
}

func (c *upsertCountingStore) UpsertHumanAccount(ctx context.Context, sub, issuer string, adopt []string, email string, emailVerified bool, claims []string) (*store.Account, error) {
	c.n.Add(1)
	return c.Store.UpsertHumanAccount(ctx, sub, issuer, adopt, email, emailVerified, claims)
}

func TestCLIBrowserLoginIssuerMismatchHasOwnErrorCode(t *testing.T) {
	f := newBrowserFixture(t, true)
	f.seedForeignAccount(t)
	state, cb := f.confirmedState(t)
	rec := f.callbackWith(callbackForState(state), cb)
	require.Equal(t, http.StatusFound, rec.Code, rec.Body.String())
	assert.Equal(t, "http://127.0.0.1:5555/callback?error=account_issuer_mismatch", rec.Header().Get("Location"))
	assert.Equal(t, int32(0), f.st.created.Load(), "no code is issued")
	after, err := f.st.GetHumanAccountBySub(t.Context(), "u1")
	require.NoError(t, err)
	assert.Equal(t, oldIssuerForTest, after.OIDCIssuer)
}

func TestUpsertHumanWarnsOncePerIntervalAndLogsAdoption(t *testing.T) {
	f := newBrowserFixture(t, true)
	f.s.legacyBound.Store(true)
	now := time.Now()
	f.s.clock = func() time.Time { return now }
	f.seedForeignAccount(t)
	buf := captureSlog(t)
	warns := func() int { return strings.Count(buf.String(), "login refused: account belongs to a different OIDC issuer") }

	for i := 0; i < 3; i++ {
		_, err := f.s.upsertHuman(t.Context(), "u1", "u1@example.com", true, []string{"admins"})
		require.True(t, isIssuerMismatch(err))
	}
	assert.Equal(t, 1, warns(), "one WARN per account per interval")
	assert.Contains(t, buf.String(), "storedIssuer="+oldIssuerForTest)
	now = now.Add(overageWarnInterval + time.Second)
	_, err := f.s.upsertHuman(t.Context(), "u1", "u1@example.com", true, []string{"admins"})
	require.True(t, isIssuerMismatch(err))
	assert.Equal(t, 2, warns())

	f.s.oidcCfg.AdoptIssuers = []string{oldIssuerForTest}
	_, err = f.s.upsertHuman(t.Context(), "u1", "u1@example.com", true, []string{"admins"})
	require.NoError(t, err)
	assert.Equal(t, 1, strings.Count(buf.String(), "account adopted from issuer"))
}

func TestBearerRefusalIsCachedForTheTTL(t *testing.T) {
	f := newBrowserFixture(t, true)
	cs := &upsertCountingStore{Store: f.s.store}
	f.s.store = cs
	now := time.Now()
	f.s.clock = func() time.Time { return now }
	f.seedForeignAccount(t)
	tok := f.idToken([]string{"admins"})

	for i := 0; i < 3; i++ {
		require.Equal(t, http.StatusForbidden, f.getAs(tok, "/api/v1/jobs").Code)
	}
	assert.Equal(t, int32(1), cs.n.Load(), "later refusals are answered from the cache")
	now = now.Add(idTokenAccountTTL + time.Second)
	require.Equal(t, http.StatusForbidden, f.getAs(tok, "/api/v1/jobs").Code)
	assert.Equal(t, int32(2), cs.n.Load())

	// Adopting makes the next request succeed once the cached refusal expires.
	f.s.oidcCfg.AdoptIssuers = []string{oldIssuerForTest}
	now = now.Add(idTokenAccountTTL + time.Second)
	assert.Equal(t, http.StatusOK, f.getAs(tok, "/api/v1/jobs").Code)
}

func TestBindLegacyAccountsMakesEmptyIssuerForeign(t *testing.T) {
	f := newBrowserFixture(t, true)
	_, err := f.st.UpsertHumanAccount(t.Context(), "u1", "", nil, "u1@example.com", true, nil)
	require.NoError(t, err)
	_, err = f.st.UpsertHumanAccount(t.Context(), "u2", "", nil, "u2@example.com", true, nil)
	require.NoError(t, err)
	buf := captureSlog(t)

	require.NoError(t, f.s.BindLegacyAccounts(t.Context()))
	assert.Contains(t, buf.String(), "count=2")
	for _, sub := range []string{"u1", "u2"} {
		a, err := f.st.GetHumanAccountBySub(t.Context(), sub)
		require.NoError(t, err)
		assert.Equal(t, f.idp.URL, a.OIDCIssuer)
	}
	code, body := f.webLogin(t)
	require.Equal(t, http.StatusFound, code, body)

	// A row without issuer that appears after the binding is foreign.
	_, err = f.st.UpsertHumanAccount(t.Context(), "u3", "", nil, "u3@example.com", true, nil)
	require.NoError(t, err)
	_, err = f.s.upsertHuman(t.Context(), "u3", "u3@example.com", true, nil)
	assert.True(t, isIssuerMismatch(err), "got %v", err)
}

func TestWarnAdoptIssuers(t *testing.T) {
	f := newBrowserFixture(t, false)
	cur := f.s.oidcCfg.Issuer
	f.s.oidcCfg.AdoptIssuers = []string{cur, cur + "/", strings.ToUpper(cur), "https://elsewhere.example.com"}
	buf := captureSlog(t)
	f.s.WarnAdoptIssuers()
	out := buf.String()
	assert.Contains(t, out, "lists the configured issuer")
	assert.Equal(t, 2, strings.Count(out, "only by a trailing slash or letter case"))
	assert.NotContains(t, out, "elsewhere.example.com")
}

func TestWarnForeignIssuerAccounts(t *testing.T) {
	f := newBrowserFixture(t, false)
	cur := f.s.oidcCfg.Issuer
	ctx := t.Context()
	seed := func(sub, issuer string) {
		_, err := f.st.UpsertHumanAccount(ctx, sub, issuer, nil, sub+"@example.com", true, nil)
		require.NoError(t, err)
	}

	// Nothing foreign: no warning (bound to the current issuer, adopted, unbound).
	f.s.oidcCfg.AdoptIssuers = []string{oldIssuerForTest}
	seed("cur", cur)
	seed("adopted", oldIssuerForTest)
	buf := captureSlog(t)
	f.s.WarnForeignIssuerAccounts(ctx)
	assert.Empty(t, buf.String())

	seed("s1", cur+"/")
	seed("s2", cur+"/")
	seed("c1", strings.ToUpper(cur))
	seed("o1", "https://elsewhere.example.com")
	buf = captureSlog(t)
	f.s.WarnForeignIssuerAccounts(ctx)
	out := buf.String()
	assert.Equal(t, 1, strings.Count(out, "level=WARN"), "one warning in all")
	assert.Contains(t, out, "issuers are compared exactly; these accounts will be refused at login; add the old issuer to oidc.adoptIssuers or fix oidc.issuer")
	assert.Contains(t, out, "accounts=4")
	assert.Contains(t, out, cur+"/ (2 accounts, differs only by trailing slash or letter case)")
	assert.Contains(t, out, strings.ToUpper(cur)+" (1 account, differs only by trailing slash or letter case)")
	assert.Contains(t, out, "https://elsewhere.example.com (1 account)")
	assert.NotContains(t, out, oldIssuerForTest)
}

func TestWarnForeignIssuerAccountsCapsTheList(t *testing.T) {
	f := newBrowserFixture(t, false)
	ctx := t.Context()
	for i := 0; i < 7; i++ {
		_, err := f.st.UpsertHumanAccount(ctx, fmt.Sprintf("u%d", i), fmt.Sprintf("https://idp%d.example.com", i), nil, "", true, nil)
		require.NoError(t, err)
	}
	buf := captureSlog(t)
	f.s.WarnForeignIssuerAccounts(ctx)
	out := buf.String()
	assert.Contains(t, out, "accounts=7")
	assert.Equal(t, 5, strings.Count(out, ".example.com ("), "at most 5 issuers listed")
	assert.Contains(t, out, "2 more")
}
