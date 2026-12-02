package controller

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func (f *browserFixture) getAs(token, path string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.RemoteAddr = "192.0.2.10:4444"
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	f.s.Router().ServeHTTP(rec, req)
	return rec
}

func (f *browserFixture) idToken(groups []string) string {
	claims := map[string]any{"aud": "web", "sub": "u1", "email": "u1@example.com", "exp": f.exp.Unix()}
	if groups != nil {
		claims["groups"] = groups
	}
	return f.idp.Sign(claims)
}

// seedAdmittedWithPAT admits u1 through a browser login (group "admins") and
// gives the account a PAT.
func (f *browserFixture) seedAdmittedWithPAT(t *testing.T) string {
	t.Helper()
	loc, cookie := f.webLoginStart(t, f.s)
	rec := f.webCallback(f.s, loc.Query().Get("state"), cookie, "&code=idp-code")
	require.Equal(t, http.StatusFound, rec.Code, rec.Body.String())
	createOwnedPATForTest(t, f.st, ownedPATInput{Name: "u1-pat", TokenHash: HashToken("u1-pat-tok"),
		Owner: ownerIdentity{Sub: "u1", Email: "u1@example.com", Claims: []string{"admins"}}})
	require.Equal(t, http.StatusOK, f.getAs("u1-pat-tok", "/api/v1/jobs").Code, "PAT works while the group is held")
	return "u1-pat-tok"
}

// A person who loses their last group and then tries a browser login (which is
// refused) must lose the group grants on their PATs.
func TestRefusedBrowserLoginRefreshesClaimsSnapshot(t *testing.T) {
	f := newBrowserFixture(t, true)
	pat := f.seedAdmittedWithPAT(t)

	f.groups = []string{"nobody"} // the IdP dropped the person from "admins"
	loc, cookie := f.webLoginStart(t, f.s)
	rec := f.webCallback(f.s, loc.Query().Get("state"), cookie, "&code=idp-code")
	require.Equal(t, http.StatusForbidden, rec.Code)
	assert.Contains(t, rec.Body.String(), "forbidden: no role assigned")
	assert.False(t, hasSessionCookie(rec))

	acct, err := f.st.GetHumanAccountBySub(t.Context(), "u1")
	require.NoError(t, err)
	require.NotNil(t, acct)
	assert.NotContains(t, acct.Claims, "admins")
	assert.Equal(t, http.StatusForbidden, f.getAs(pat, "/api/v1/jobs").Code, "the PAT lost the group grants")
}

// The same on the bearer id_token path, which refreshes at most once a minute.
func TestRefusedBearerRefreshesClaimsSnapshotThrottled(t *testing.T) {
	f := newBrowserFixture(t, true)
	now := time.Now()
	f.s.clock = func() time.Time { return now }
	pat := f.seedAdmittedWithPAT(t)

	refused := f.idToken([]string{"nobody"})
	rec := f.getAs(refused, "/api/v1/jobs")
	require.Equal(t, http.StatusForbidden, rec.Code)
	assert.Equal(t, msgNoRole+"\n", rec.Body.String())
	assert.Equal(t, http.StatusForbidden, f.getAs(pat, "/api/v1/jobs").Code, "the PAT lost the group grants")

	acct, err := f.st.GetHumanAccountBySub(t.Context(), "u1")
	require.NoError(t, err)
	require.NotNil(t, acct)
	assert.NotContains(t, acct.Claims, "admins")
	assert.Nil(t, acct.DisabledAt)

	// Throttle: a second refused request within a minute does not write again.
	_, err = f.st.UpsertHumanAccount(t.Context(), "u1", acct.OIDCIssuer, nil, "u1@example.com", false, []string{"marker"})
	require.NoError(t, err)
	now = now.Add(30 * time.Second)
	require.Equal(t, http.StatusForbidden, f.getAs(refused, "/api/v1/jobs").Code)
	acct, err = f.st.GetHumanAccountBySub(t.Context(), "u1")
	require.NoError(t, err)
	assert.Equal(t, []string{"marker"}, acct.Claims, "no second write within a minute")

	now = now.Add(time.Minute)
	require.Equal(t, http.StatusForbidden, f.getAs(refused, "/api/v1/jobs").Code)
	acct, err = f.st.GetHumanAccountBySub(t.Context(), "u1")
	require.NoError(t, err)
	assert.Equal(t, []string{"nobody"}, acct.Claims, "refreshed once the minute has passed")
}

// A refused identity that was never admitted leaves no account row, on either path.
func TestRefusedNeverAdmittedCreatesNoAccount(t *testing.T) {
	f := newBrowserFixture(t, true)
	f.groups = []string{"nobody"}

	loc, cookie := f.webLoginStart(t, f.s)
	rec := f.webCallback(f.s, loc.Query().Get("state"), cookie, "&code=idp-code")
	require.Equal(t, http.StatusForbidden, rec.Code)
	require.Equal(t, http.StatusForbidden, f.getAs(f.idToken([]string{"nobody"}), "/api/v1/jobs").Code)

	acct, err := f.st.GetHumanAccountBySub(t.Context(), "u1")
	require.NoError(t, err)
	assert.Nil(t, acct, "a person who was never admitted leaves no row")
}

// A disabled account stays disabled when a refused login refreshes its snapshot.
func TestRefusedRefreshKeepsDisabledFlag(t *testing.T) {
	f := newBrowserFixture(t, true)
	f.seedAdmittedWithPAT(t)
	acct, err := f.st.GetHumanAccountBySub(t.Context(), "u1")
	require.NoError(t, err)
	require.NoError(t, f.st.SetAccountDisabled(t.Context(), acct.ID, true))

	f.groups = []string{"nobody"}
	loc, cookie := f.webLoginStart(t, f.s)
	require.Equal(t, http.StatusForbidden, f.webCallback(f.s, loc.Query().Get("state"), cookie, "&code=idp-code").Code)
	acct, err = f.st.GetHumanAccountBySub(t.Context(), "u1")
	require.NoError(t, err)
	assert.NotNil(t, acct.DisabledAt)
	assert.NotContains(t, acct.Claims, "admins")
}

// A refused bearer id_token that simply lacks the roles claim says nothing about
// the person's groups: it must not wipe the stored snapshot.
func TestRefusedBearerWithoutRolesClaimKeepsSnapshot(t *testing.T) {
	f := newBrowserFixture(t, true)
	pat := f.seedAdmittedWithPAT(t)
	before, err := f.st.GetHumanAccountBySub(t.Context(), "u1")
	require.NoError(t, err)
	require.NotNil(t, before)

	rec := f.getAs(f.idToken(nil), "/api/v1/jobs")
	require.Equal(t, http.StatusForbidden, rec.Code)

	after, err := f.st.GetHumanAccountBySub(t.Context(), "u1")
	require.NoError(t, err)
	assert.Equal(t, before.Claims, after.Claims)
	assert.Equal(t, http.StatusOK, f.getAs(pat, "/api/v1/jobs").Code, "the PAT keeps its grants")
}
