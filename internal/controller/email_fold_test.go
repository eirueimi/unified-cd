package controller

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/eirueimi/unified-cd/internal/api"
	"github.com/eirueimi/unified-cd/internal/authz"
	"github.com/eirueimi/unified-cd/internal/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEmailFolds(t *testing.T) {
	cases := map[string]struct {
		claims map[string]any
		want   bool
	}{
		"true bool":      {map[string]any{"email": "a@x.com", "email_verified": true}, true},
		"true string":    {map[string]any{"email": "a@x.com", "email_verified": "TRUE"}, true},
		"absent":         {map[string]any{"email": "a@x.com"}, false},
		"false bool":     {map[string]any{"email": "a@x.com", "email_verified": false}, false},
		"false string":   {map[string]any{"email": "a@x.com", "email_verified": "false"}, false},
		"number":         {map[string]any{"email": "a@x.com", "email_verified": 1}, false},
		"verified no id": {map[string]any{"email_verified": true}, false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, emailFolds(tc.claims))
		})
	}
}

// A case variant of a userMap or permissions users key is admitted only when
// the IdP reported email_verified true; an absent claim matches exactly, and
// false does not use the e-mail at all.
func TestAdmission_EmailCaseFoldingNeedsEmailVerifiedTrue(t *testing.T) {
	const policy = `
global:
  users:
    "Bob@Example.com": [viewer]
`
	s, _ := newAuthzTestServer(t, authz.Legacy{
		UserMap:     map[string]string{"Alice@Example.com": "admin"},
		DefaultRole: "deny",
	}, policy)
	ctx := context.Background()
	claims := func(sub, email string, verified any) map[string]any {
		c := map[string]any{"sub": sub, "email": email}
		if verified != nil {
			c["email_verified"] = verified
		}
		return c
	}
	for _, email := range []string{"alice@example.com", "bob@example.com"} {
		sub := "sub-" + email
		status, msg := s.admitOIDCClaims(ctx, claims(sub, email, true))
		assert.Equal(t, 0, status, "verified true folds: %s: %s", email, msg)
		status, _ = s.admitOIDCClaims(ctx, claims(sub+"-absent", email, nil))
		assert.Equal(t, http.StatusForbidden, status, "absent email_verified matches exactly: %s", email)
		status, _ = s.admitOIDCClaims(ctx, claims(sub+"-false", email, false))
		assert.Equal(t, http.StatusForbidden, status, "email_verified false: %s", email)
	}
	// The exact-case address is admitted whatever the claim says, except false.
	for _, email := range []string{"Alice@Example.com", "Bob@Example.com"} {
		status, msg := s.admitOIDCClaims(ctx, claims("exact-"+email, email, nil))
		assert.Equal(t, 0, status, "exact match without email_verified: %s: %s", email, msg)
	}
}

// Sessions and PATs resolve their grants from the stored account, so the
// verified flag recorded at login decides whether the case variant still holds.
func TestAccountGrants_EmailCaseFoldingFollowsStoredFlag(t *testing.T) {
	s, pg := newAuthzTestServer(t, authz.Legacy{
		UserMap:     map[string]string{"Alice@Example.com": "admin"},
		DefaultRole: "deny",
	}, "")
	ctx := context.Background()

	verified := addVerifiedHumanAccount(t, pg, "sub-v", "alice@example.com", nil)
	require.True(t, verified.EmailVerified)
	_, ok := s.accountGrants(ctx, verified)
	assert.True(t, ok, "verified account folds")

	unverified := addHumanAccount(t, pg, "sub-u", "alice@example.com", nil)
	require.False(t, unverified.EmailVerified)
	_, ok = s.accountGrants(ctx, unverified)
	assert.False(t, ok, "account without a verified e-mail matches exactly")

	exact := addHumanAccount(t, pg, "sub-e", "Alice@Example.com", nil)
	_, ok = s.accountGrants(ctx, exact)
	assert.True(t, ok)
}

// authz explain applies the rule of login: the e-mail of a user without an
// account is matched exactly; the stored identity of an account (including
// its verified flag) is used when there is one.
func TestAuthzExplain_EmailCaseFoldingMatchesLogin(t *testing.T) {
	s, pg := newAuthzTestServer(t, authz.Legacy{
		UserMap:     map[string]string{"Alice@Example.com": "admin"},
		DefaultRole: "deny",
	}, authzViewPolicy)
	makeRolePAT(t, s, pg, "tok-admin", "admin")

	resp, rec := explain(t, s, "tok-admin", api.AuthzExplainRequest{User: "alice@example.com"})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.False(t, resp.LoginAllowed, "no account: the e-mail is matched exactly")
	resp, _ = explain(t, s, "tok-admin", api.AuthzExplainRequest{User: "Alice@Example.com"})
	assert.True(t, resp.LoginAllowed)

	addHumanAccount(t, pg, "sub-u", "alice@example.com", nil)
	resp, _ = explain(t, s, "tok-admin", api.AuthzExplainRequest{User: "alice@example.com"})
	assert.False(t, resp.LoginAllowed, "an account whose e-mail was not verified is matched exactly")

	_, err := pg.UpsertHumanAccount(context.Background(), "sub-u", authzTestIssuer, nil, "alice@example.com", true, nil)
	require.NoError(t, err)
	resp, _ = explain(t, s, "tok-admin", api.AuthzExplainRequest{User: "alice@example.com"})
	assert.True(t, resp.LoginAllowed, "a verified account folds, like its login does")
	resp, _ = explain(t, s, "tok-admin", api.AuthzExplainRequest{User: "sub-u"})
	assert.True(t, resp.LoginAllowed, "the account is found by sub too")
}

func TestWebhookLogThrottle(t *testing.T) {
	var th webhookLogThrottle
	t0 := time.Unix(1_000_000, 0)

	ok, n := th.allow("r1", "bad signature", t0)
	assert.True(t, ok)
	assert.Zero(t, n)
	for i := 0; i < 5; i++ {
		ok, _ = th.allow("r1", "bad signature", t0.Add(time.Duration(i)*time.Second))
		assert.False(t, ok, "within the interval")
	}
	// Another reason and another receiver have their own budget.
	ok, _ = th.allow("r1", "missing header", t0)
	assert.True(t, ok)
	ok, _ = th.allow("r2", "bad signature", t0)
	assert.True(t, ok)

	ok, n = th.allow("r1", "bad signature", t0.Add(webhookLogInterval))
	assert.True(t, ok)
	assert.EqualValues(t, 5, n, "the dropped failures are reported with the next line")
	ok, n = th.allow("r1", "bad signature", t0.Add(webhookLogInterval+time.Second))
	assert.False(t, ok)
	assert.Zero(t, n)
}

// A userMap demotion or deny key written in another case than the IdP sends
// must not loosen the outcome when folding is off: it is applied as a cap on
// the session/PAT, explain and login paths alike.
func TestUserMapCaseOnlyKeyIsACapWithoutVerifiedEmail(t *testing.T) {
	s, pg := newAuthzTestServer(t, authz.Legacy{
		RoleMap: map[string]string{"admins": "admin"},
		UserMap: map[string]string{
			"Demoted@Example.com": "viewer",
			"Denied@Example.com":  "deny",
			"Promo@Example.com":   "admin",
		},
		DefaultRole: "deny",
	}, "")
	makeRolePAT(t, s, pg, "tok-admin", "admin")
	ctx := context.Background()
	groups := []string{"admins"}

	roleOf := func(acct *store.Account) (string, bool) {
		role, _, msg := s.resolveAccount(ctx, acct)
		return role, msg == ""
	}
	for _, tc := range []struct {
		email      string
		verifiedOK string // role with a verified e-mail ("" = refused)
		unverified string // role without verification
	}{
		{"demoted@example.com", "viewer", "viewer"},
		{"denied@example.com", "", ""},
		{"promo@example.com", "admin", "admin"}, // roleMap admin anyway: min(admin, admin)
	} {
		v := addVerifiedHumanAccount(t, pg, "v-"+tc.email, tc.email, groups)
		role, ok := roleOf(v)
		assert.Equal(t, tc.verifiedOK != "", ok, "verified %s", tc.email)
		assert.Equal(t, tc.verifiedOK, role, "verified %s", tc.email)

		u := addHumanAccount(t, pg, "u-"+tc.email, tc.email, groups)
		role, ok = roleOf(u)
		assert.Equal(t, tc.unverified != "", ok, "unverified %s", tc.email)
		assert.Equal(t, tc.unverified, role, "unverified %s", tc.email)

		// explain for the same account gives the same answer.
		resp, rec := explain(t, s, "tok-admin", api.AuthzExplainRequest{User: u.OIDCSub, Groups: &groups})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Equal(t, tc.unverified != "", resp.LoginAllowed, "explain unverified %s", tc.email)
		resp, _ = explain(t, s, "tok-admin", api.AuthzExplainRequest{User: v.OIDCSub, Groups: &groups})
		assert.Equal(t, tc.verifiedOK != "", resp.LoginAllowed, "explain verified %s", tc.email)

		// login
		for _, vv := range []any{true, nil} {
			c := map[string]any{"sub": "l-" + tc.email, "email": tc.email, "groups": []any{"admins"}}
			want := tc.verifiedOK
			if vv == nil {
				want = tc.unverified
			} else {
				c["email_verified"] = true
			}
			sub, email, fold, values := oidcIdentityQuiet(s, c)
			role, _, admitted := s.identityGrants(values, email, sub, fold)
			assert.Equal(t, want, role, "login %s verified=%v", tc.email, vv)
			assert.Equal(t, want != "", admitted, "login %s verified=%v", tc.email, vv)
		}
	}
}

// A userMap promotion that matches the unverified e-mail only by case does not
// raise the role: the person keeps what roleMap gives (viewer), on the
// session/PAT path and in explain. With a verified e-mail the key folds and
// grants admin.
func TestUserMapCaseOnlyPromotionDoesNotRaiseUnverifiedRole(t *testing.T) {
	s, pg := newAuthzTestServer(t, authz.Legacy{
		RoleMap:     map[string]string{"readers": "viewer"},
		UserMap:     map[string]string{"Boost@Example.com": "admin"},
		DefaultRole: "deny",
	}, "")
	makeRolePAT(t, s, pg, "tok-admin", "admin")
	groups := []string{"readers"}

	u := addHumanAccount(t, pg, "u-boost", "boost@example.com", groups)
	role, _, msg := s.resolveAccount(context.Background(), u)
	assert.Empty(t, msg)
	assert.Equal(t, "viewer", role)
	resp, rec := explain(t, s, "tok-admin", api.AuthzExplainRequest{User: u.OIDCSub, Groups: &groups})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.True(t, resp.LoginAllowed)
	assert.Equal(t, "viewer", resp.GlobalRole)

	v := addVerifiedHumanAccount(t, pg, "v-boost", "boost@example.com", groups)
	role, _, msg = s.resolveAccount(context.Background(), v)
	assert.Empty(t, msg)
	assert.Equal(t, "admin", role)
	resp, _ = explain(t, s, "tok-admin", api.AuthzExplainRequest{User: v.OIDCSub, Groups: &groups})
	assert.Equal(t, "admin", resp.GlobalRole)
}
