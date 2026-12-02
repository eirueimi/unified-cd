package controller

import (
	"net/http"
	"testing"
	"time"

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
	// The helper binds the account to authzTestIssuer, which is not the
	// fixture's configured issuer, so the account is foreign here.
	createOwnedPATForTest(t, f.st, ownedPATInput{Name: "p", TokenHash: HashToken("old-pat"),
		Owner: ownerIdentity{Sub: "u1", Email: "u1@example.com", Claims: []string{"admins"}}})
	acct, err := f.st.GetHumanAccountBySub(t.Context(), "u1")
	require.NoError(t, err)
	require.NotEqual(t, f.idp.URL, acct.OIDCIssuer)
	assert.Equal(t, http.StatusOK, f.getAs("old-pat", "/api/v1/jobs").Code)
}

func TestIssuerMismatchWarningIsRateLimited(t *testing.T) {
	var l overageLimiter
	now := time.Now()
	assert.True(t, l.allow("acct", now))
	assert.False(t, l.allow("acct", now.Add(time.Second)))
}
