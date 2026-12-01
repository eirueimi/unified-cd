package controller

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/eirueimi/unified-cd/internal/config"
	"github.com/eirueimi/unified-cd/internal/secrets"
	"github.com/eirueimi/unified-cd/internal/store"
	"golang.org/x/oauth2"
)

// Web session lifecycle.
//
// A session has three clocks:
//
//   - expires_at, the idle expiry. It slides with activity: an accepted request
//     sets it to min(now+24h, absolute_expires_at, last_verified_at+24h), written
//     at most once a minute (TouchSession). A user who uses the web UI at least
//     once every 24h is not signed out for being idle.
//   - last_verified_at, when the IdP last vouched for the session (login or the
//     last successful refresh). A request that finds it at least
//     sessionRecheckInterval old re-checks the session at the IdP (a silent
//     refresh; one replica at a time). A session is never valid past
//     last_verified_at+24h, so an IdP outage longer than 24h ends active
//     sessions too, and a transient refresh failure never extends trust.
//   - absolute_expires_at, login time plus oidc.sessionMaxLifetime. Nothing
//     moves it; the cookie expires then.
//
// A session whose IdP issued no refresh token cannot be re-checked, so it never
// slides and never refreshes: it ends 24h after login.

const (
	// sessionRecheckInterval is how old last_verified_at may get before a
	// request re-checks the session at the IdP.
	sessionRecheckInterval = time.Hour
	// sessionRefreshRetryAfter is how long a refresh claim blocks the next
	// attempt. A successful refresh releases the claim at once; after a
	// failure it stays, so a failing IdP is not called on every request.
	sessionRefreshRetryAfter = time.Minute
	// sessionRefreshTimeout bounds the IdP round trips of one refresh.
	sessionRefreshTimeout = 15 * time.Second
	// sessionSweepInterval is how often every replica deletes expired sessions.
	sessionSweepInterval = time.Hour
)

// Fixed log messages, so operators can grep for them; the troubleshooting
// guide (docs/troubleshooting/controller-and-database.md) quotes them verbatim.
const (
	sessionRefreshTransientMessage = "oidc: could not refresh a web session at the identity provider; the session is kept and the refresh is retried later"
	sessionRefreshClientMessage    = "oidc: the identity provider rejected the controller's client while refreshing a web session; the session is kept (check oidc.clientId and oidc.clientSecret)"
	sessionRefreshRevokedMessage   = "oidc: the identity provider no longer accepts a session's refresh token; the session was ended and the user must sign in again"
)

// sessionMaxLifetime is the configured absolute web session lifetime.
func (s *Server) sessionMaxLifetime() time.Duration {
	if s.oidcCfg != nil && s.oidcCfg.SessionMaxLifetime > 0 {
		return s.oidcCfg.SessionMaxLifetime
	}
	return config.DefaultSessionMaxLifetime
}

// newSessionDeadlines returns the idle and absolute deadlines of a session
// created at now. refreshable is false when the IdP issued no refresh token.
func (s *Server) newSessionDeadlines(now time.Time, refreshable bool) (idle, absolute time.Time) {
	absolute = now.Add(s.sessionMaxLifetime())
	idle = now.Add(sessionDuration)
	if idle.After(absolute) {
		idle = absolute
	}
	if !refreshable {
		absolute = idle
	}
	return idle, absolute
}

// sessionExpired reports whether the session is past its idle expiry, its
// absolute deadline, or 24h after the IdP last vouched for it.
func sessionExpired(sess *store.Session, now time.Time) bool {
	return sess.ExpiresAt.Before(now) || !sess.AbsoluteExpiresAt.After(now) ||
		!sess.LastVerifiedAt.Add(sessionDuration).After(now)
}

// sessionRefreshDue reports whether a request on sess should re-check it at the
// IdP: it has a refresh token and was last verified at least
// sessionRecheckInterval ago.
func (s *Server) sessionRefreshDue(sess *store.Session, now time.Time) bool {
	return s.oidcCfg != nil && s.km != nil && len(sess.RefreshTokenCT) > 0 &&
		now.Sub(sess.LastVerifiedAt) >= sessionRecheckInterval
}

// isUndecryptable reports whether a decrypt error says the stored token itself
// is bad (tampered, substituted, wrong format or wrapped by another key
// provider), as opposed to the key manager being unreachable.
func isUndecryptable(err error) bool {
	return errors.Is(err, secrets.ErrBindingMismatch) ||
		errors.Is(err, secrets.ErrUnsupportedVersion) ||
		errors.Is(err, secrets.ErrProviderMismatch)
}

// refreshSession refreshes sess at the IdP.
//
// Only the replica that wins the database claim calls the IdP; every other
// request is served with the session as it is. The refresh runs detached from
// the request, so a client that disconnects cannot interrupt it between the
// IdP rotating the refresh token and the new one being stored.
//
// drop is true when the session must end: the IdP no longer accepts its
// refresh token, or the stored token is corrupt (binding, version or key
// provider mismatch). Any other failure (network, timeout, 5xx, discovery, a
// rejected client, an unreachable KMS, a database error) keeps the session; it
// still ends 24h after its last successful verification. When the
// refreshed id_token verifies, claims holds the new roles-claim values and
// claimsOK is true (see refreshedClaims).
func (s *Server) refreshSession(ctx context.Context, sess *store.Session, host string) (claims []string, claimsOK, drop bool) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sessionRefreshTimeout)
	defer cancel()

	now := s.now()
	cur, claimed, err := s.store.ClaimSessionRefresh(ctx, sess.ID, now, sessionRecheckInterval, sessionDuration, sessionRefreshRetryAfter)
	if err != nil {
		slog.Warn(sessionRefreshTransientMessage, "session", sess.ID, "reason", "claim", "error", err)
		return nil, false, false
	}
	if !claimed {
		return nil, false, false
	}

	// The claimed row holds the latest rotated refresh token; sess may be stale.
	rt, err := secrets.Decrypt(ctx, s.km, cur.RefreshTokenDEK, cur.RefreshTokenCT, secrets.SessionRefreshBinding(cur.ID))
	if err != nil {
		logSecretDecryptFailure("oidc-refresh", cur.ID, err)
		if isUndecryptable(err) {
			return nil, false, true
		}
		slog.Warn(sessionRefreshTransientMessage, "session", cur.ID, "reason", "decrypt", "error", err)
		return nil, false, false
	}
	if len(rt) == 0 {
		return nil, false, false // the IdP issued no refresh token (sessions created before this check)
	}

	ctx, _, oauth2Cfg, err := s.oidcProvider(ctx, host)
	if err != nil {
		slog.Warn(sessionRefreshTransientMessage, "session", cur.ID, "reason", "discovery", "error", err)
		return nil, false, false
	}
	newToken, err := oauth2Cfg.TokenSource(ctx, &oauth2.Token{RefreshToken: string(rt)}).Token()
	if err != nil {
		return nil, false, s.classifyRefreshError(cur.ID, err)
	}

	// The IdP has accepted the old refresh token and may have rotated it: the
	// new one must be stored, or the session is lost at the next refresh.
	dek, ct, err := secrets.Encrypt(ctx, s.km, []byte(newToken.RefreshToken), secrets.SessionRefreshBinding(cur.ID))
	if err != nil {
		slog.Error("oidc: could not encrypt the refreshed token of a web session; the session will end when the IdP rejects the old one", "session", cur.ID, "error", err)
		return nil, false, false
	}
	if err := s.store.CompleteSessionRefresh(ctx, cur.ID, dek, ct, now, sessionDuration); err != nil {
		slog.Error("oidc: could not store the refreshed token of a web session; the session will end when the IdP rejects the old one", "session", cur.ID, "error", err)
		return nil, false, false
	}

	rawIDToken, _ := newToken.Extra("id_token").(string)
	values, ok := s.refreshedClaims(ctx, rawIDToken)
	if !ok {
		return nil, false, false
	}
	if err := s.store.UpdateSessionClaims(ctx, cur.ID, values); err != nil {
		slog.Warn("oidc: could not store the refreshed claims of a web session", "session", cur.ID, "error", err)
		return nil, false, false
	}
	return values, true, false
}

// classifyRefreshError logs a failed refresh and reports whether the session
// must end.
//
//   - invalid_grant: the refresh token expired or was revoked. The session
//     ends.
//   - invalid_client, unauthorized_client: the controller's own client is
//     misconfigured or disabled. That is not the user's fault, so the session
//     is kept and the error is logged at ERROR for the operator.
//   - anything else (network error, timeout, 5xx, other OAuth errors): kept;
//     the claim makes the next attempt wait sessionRefreshRetryAfter.
func (s *Server) classifyRefreshError(sessionID string, err error) (drop bool) {
	var re *oauth2.RetrieveError
	if !errors.As(err, &re) {
		slog.Warn(sessionRefreshTransientMessage, "session", sessionID, "reason", "network", "error", err)
		return false
	}
	status := 0
	if re.Response != nil {
		status = re.Response.StatusCode
	}
	switch re.ErrorCode {
	case "invalid_grant":
		slog.Info(sessionRefreshRevokedMessage, "session", sessionID)
		return true
	case "invalid_client", "unauthorized_client":
		slog.Error(sessionRefreshClientMessage, "session", sessionID, "oauthError", re.ErrorCode, "status", status)
	default:
		slog.Warn(sessionRefreshTransientMessage, "session", sessionID, "reason", "idp", "oauthError", re.ErrorCode, "status", status)
	}
	return false
}

// RunSessionSweeper deletes expired web sessions (past their idle expiry or
// their absolute deadline) every interval until ctx ends. Sessions are also
// deleted when a request finds them expired, but a browser that never returns
// would leave its row behind. Every replica runs it: the delete is idempotent,
// so no leader is needed.
func RunSessionSweeper(ctx context.Context, st store.Store, interval time.Duration) {
	sweep := func() {
		n, err := st.DeleteExpiredSessions(ctx, time.Now(), sessionDuration)
		if err != nil {
			if ctx.Err() == nil {
				slog.Warn("session sweep failed", "error", err)
			}
			return
		}
		if n > 0 {
			slog.Info("expired sessions deleted", "deleted", n)
		}
	}
	sweep()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			sweep()
		}
	}
}
