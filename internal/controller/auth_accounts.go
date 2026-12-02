package controller

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/eirueimi/unified-cd/internal/authz"
	"github.com/eirueimi/unified-cd/internal/store"
)

const (
	// msgAccountDisabled is the 403 body for a disabled or unknown account.
	msgAccountDisabled = "forbidden: account disabled"
	// msgAccountIssuerMismatch is the 403 body when the account belongs to an
	// OIDC issuer other than the configured one.
	msgAccountIssuerMismatch = "forbidden: this account belongs to a different identity provider; an administrator must add the old issuer to oidc.adoptIssuers or disable the old account"
	// msgAccountStoreError is the 500 body when the account lookup itself
	// failed (the same answer ServerAuth gives a failed account upsert).
	msgAccountStoreError = "account store error"
	// msgNoRole is the 403 body for an account that holds no grants.
	msgNoRole = "forbidden: no role"

	// idTokenAccountTTL bounds how long the bearer id_token path trusts a
	// cached account row: the account is upserted (last_seen_at, claims) and
	// its disabled flag re-read at most this often per sub.
	idTokenAccountTTL = time.Minute
	// adminLeaseTTL bounds how stale the cached admin_enabled_until may be.
	adminLeaseTTL = 10 * time.Second
	// idTokenAccountCacheMax caps the id_token account cache; it is reset
	// when exceeded (entries are cheap to rebuild).
	idTokenAccountCacheMax = 10000
)

// refusalStatus is the HTTP status for a refusal message from patPrincipal,
// sessionAccount or resolveAccount: 500 for a store failure, 403 otherwise.
func refusalStatus(msg string) int {
	if msg == msgAccountStoreError {
		return http.StatusInternalServerError
	}
	return http.StatusForbidden
}

// now returns the server clock (time.Now unless a test replaced it).
func (s *Server) now() time.Time {
	if s != nil && s.clock != nil {
		return s.clock()
	}
	return time.Now()
}

// idTokenAccounts caches the human account row per OIDC sub for the bearer
// id_token path.
type idTokenAccounts struct {
	mu      sync.Mutex
	entries map[string]idTokenAccount
	// refused records when the claims snapshot of a refused sub was last
	// refreshed, so a refused bearer client cannot cause a write per request.
	refused map[string]time.Time
}

type idTokenAccount struct {
	acct    *store.Account
	fetched time.Time
}

// adminLease caches the admin_enabled_until setting.
type adminLease struct {
	mu      sync.Mutex
	until   *time.Time
	fetched time.Time
	valid   bool
}

// adminEnabled reports whether the built-in admin account may authenticate:
// the config enables it, or a recovery lease is still running. The database
// read is cached for adminLeaseTTL.
func (s *Server) adminEnabled(ctx context.Context) bool {
	if s == nil {
		return false
	}
	if s.cfg.AdminEnabled {
		return true
	}
	now := s.now()
	s.adminLease.mu.Lock()
	defer s.adminLease.mu.Unlock()
	if !s.adminLease.valid || now.Sub(s.adminLease.fetched) >= adminLeaseTTL {
		st, err := s.store.GetBootstrapState(ctx)
		if err != nil {
			slog.Warn("read admin enablement lease failed", "error", err)
			s.adminLease.until = nil
		} else {
			s.adminLease.until = st.AdminEnabledUntil
		}
		s.adminLease.fetched, s.adminLease.valid = now, true
	}
	return s.adminLease.until != nil && now.Before(*s.adminLease.until)
}

// accountGrants returns the permissions an account holds under the current
// config, before any PAT ceiling. ok is false for a disabled account, a
// service account missing from the config, the built-in admin while it is not
// enabled, and a human the OIDC policy no longer admits.
func (s *Server) accountGrants(ctx context.Context, a *store.Account) (authz.Grants, bool) {
	_, g, msg := s.resolveAccount(ctx, a)
	return g, msg == ""
}

// resolveAccount is accountGrants with the refusal reason: msg is "" when the
// account is usable, msgAccountDisabled for a disabled or unknown account and
// msgNoRole for an account that holds nothing. role is the legacy global role
// of a human account (and "admin" for the built-in admin account).
func (s *Server) resolveAccount(ctx context.Context, a *store.Account) (role string, g authz.Grants, msg string) {
	if s == nil || a == nil || a.DisabledAt != nil {
		return "", authz.Grants{}, msgAccountDisabled
	}
	switch a.Kind {
	case store.AccountKindHuman:
		role, g, admitted := s.accountIdentityGrants(a)
		if !admitted || g.IsEmpty() {
			return "", authz.Grants{}, msgNoRole
		}
		return role, g, ""
	case store.AccountKindService:
		if a.Name == authz.BuiltinAdminAccount {
			if !s.adminEnabled(ctx) {
				return "", authz.Grants{}, msgAccountDisabled
			}
			return "admin", authz.AllGrants("sa:admin"), ""
		}
		g, ok := s.cfg.ServiceAccountGrants[a.Name]
		if !ok {
			return "", authz.Grants{}, msgAccountDisabled
		}
		if g.IsEmpty() {
			return "", authz.Grants{}, msgNoRole
		}
		return globalRoleOf(g), g, ""
	}
	return "", authz.Grants{}, msgAccountDisabled
}

// issuerForAccounts is the configured OIDC issuer recorded on human accounts.
func (s *Server) issuerForAccounts() string {
	if s != nil && s.oidcCfg != nil {
		return s.oidcCfg.Issuer
	}
	return ""
}

// accountIdentityGrants resolves the grants of a human account from the
// identity stored at its last login. It is the one place that turns a stored
// account into an identityGrants call, so a session, a PAT and `authz explain`
// apply the same matching rule as login (the e-mail folds only when the IdP
// reported it verified).
func (s *Server) accountIdentityGrants(a *store.Account) (role string, g authz.Grants, admitted bool) {
	return s.accountIdentityGrantsFor(a, a.Claims)
}

// accountIdentityGrantsFor is accountIdentityGrants with the claim values
// supplied by the caller instead of the stored snapshot.
func (s *Server) accountIdentityGrantsFor(a *store.Account, claims []string) (role string, g authz.Grants, admitted bool) {
	return s.identityGrants(claims, a.Email, a.OIDCSub, a.EmailVerified)
}

// adoptIssuersForAccounts is the configured list of former issuers whose
// accounts may be rebound to the current issuer.
func (s *Server) adoptIssuersForAccounts() []string {
	if s != nil && s.oidcCfg != nil {
		return s.oidcCfg.AdoptIssuers
	}
	return nil
}

// upsertHuman writes (or refreshes) the human account of an admitted OIDC
// identity. An account bound to a foreign issuer is left untouched and the
// error is a *store.ErrAccountIssuerMismatch (see isIssuerMismatch); an account
// rebound from an adoptIssuers entry is logged once.
func (s *Server) upsertHuman(ctx context.Context, sub, email string, emailVerified bool, claims []string) (*store.Account, error) {
	acct, err := s.store.UpsertHumanAccount(ctx, sub, s.issuerForAccounts(), s.adoptIssuersForAccounts(), email, emailVerified, claims)
	if err != nil {
		var mm *store.ErrAccountIssuerMismatch
		if errors.As(err, &mm) && s.issuerWarn.allow(mm.AccountID, time.Now()) {
			slog.Warn("login refused: account belongs to a different OIDC issuer",
				"account", mm.AccountID, "storedIssuer", mm.StoredIssuer, "configuredIssuer", mm.Issuer)
		}
		return nil, err
	}
	if acct.AdoptedFrom != "" {
		slog.Info("account adopted from issuer", "account", acct.ID, "fromIssuer", acct.AdoptedFrom, "toIssuer", acct.OIDCIssuer)
	}
	return acct, nil
}

// isIssuerMismatch reports whether err is the refusal of an account bound to
// a foreign issuer.
func isIssuerMismatch(err error) bool {
	var mm *store.ErrAccountIssuerMismatch
	return errors.As(err, &mm)
}

// refreshRefusedHuman updates the email and claims snapshot of the existing
// human account of an identity that was verified but is not admitted (it holds
// no role any more), so the grants of its PATs follow the IdP. It never creates
// an account, never touches disabled_at, and a failure is logged only: the
// caller still answers 403.
func (s *Server) refreshRefusedHuman(ctx context.Context, sub, email string, emailVerified bool, claims []string) {
	if sub == "" {
		return
	}
	if _, err := s.store.RefreshHumanAccountClaims(ctx, sub, s.issuerForAccounts(), s.adoptIssuersForAccounts(), email, emailVerified, nonNilClaims(claims)); err != nil {
		slog.Error("refresh claims of refused human account failed", "error", err)
	}
}

// refreshRefusedHumanThrottled is refreshRefusedHuman for the bearer id_token
// path, which sees the identity on every request: at most once per
// idTokenAccountTTL per sub.
func (s *Server) refreshRefusedHumanThrottled(ctx context.Context, sub, email string, emailVerified bool, claims []string) {
	now := s.now()
	c := &s.idAccounts
	c.mu.Lock()
	if last, ok := c.refused[sub]; ok && now.Sub(last) < idTokenAccountTTL {
		c.mu.Unlock()
		return
	}
	if c.refused == nil || len(c.refused) >= idTokenAccountCacheMax {
		c.refused = map[string]time.Time{}
	}
	c.refused[sub] = now
	c.mu.Unlock()
	s.refreshRefusedHuman(ctx, sub, email, emailVerified, claims)
}

// idTokenAccount returns the human account of a bearer id_token identity that
// has already been admitted. The account is upserted at most once per
// idTokenAccountTTL per sub; in between the cached row (and so its disabled
// flag) is used.
func (s *Server) idTokenAccount(ctx context.Context, sub, email string, emailVerified bool, claims []string) (*store.Account, error) {
	now := s.now()
	c := &s.idAccounts
	c.mu.Lock()
	if e, ok := c.entries[sub]; ok && now.Sub(e.fetched) < idTokenAccountTTL {
		c.mu.Unlock()
		return e.acct, nil
	}
	c.mu.Unlock()
	acct, err := s.upsertHuman(ctx, sub, email, emailVerified, claims)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	if c.entries == nil || len(c.entries) >= idTokenAccountCacheMax {
		c.entries = map[string]idTokenAccount{}
	}
	c.entries[sub] = idTokenAccount{acct: acct, fetched: now}
	c.mu.Unlock()
	return acct, nil
}
