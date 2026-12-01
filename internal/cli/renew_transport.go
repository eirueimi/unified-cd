package cli

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// renewingTransport keeps an OIDC-login token fresh for the whole life of a
// long-running command (`run --wait`, `logs -f`, ...). Those commands read the
// token once from the resolved Config and stamp it on every poll, so without
// this the id_token expires mid-command and every later request gets 401.
//
// It wraps http.DefaultClient's transport. For a request to the configured
// server whose bearer is the login token (or one this transport issued):
//
//   - if the token is stale per tokenStale, it is refreshed first (same code
//     path as the start-up refresh: relay or direct, saved to the config file
//     under its file lock) and the new bearer is sent;
//   - if the controller still answers 401 and the request is a GET or HEAD, the
//     token is refreshed once and the request is retried once.
//
// Retry rule: only GET and HEAD, which the API treats as side-effect free, and
// only when the request has no body to replay. A POST/PUT/PATCH/DELETE is
// never retried (it may already have taken effect), and no refresh is made on
// its 401 either; a refresh BEFORE sending is safe for every method because
// nothing has been sent yet. A refresh failure prints the usual warning once,
// keeps the old token and disables further refresh attempts in this process,
// so the 401 surfaces as it did before.
//
// Requests with any other bearer (flag/env tokens, PATs) pass through
// untouched; the root command does not install the transport for them.
type renewingTransport struct {
	base   http.RoundTripper
	path   string
	server string
	stderr io.Writer
	now    func() time.Time

	// sem serialises refreshes (one in flight per process). It is a channel
	// rather than a mutex so a waiter can give up when its request is
	// cancelled. mu guards the fields below and is only held briefly, never
	// across network I/O.
	sem chan struct{}

	mu          sync.Mutex
	cfg         Config              // current token fields
	issued      map[string]struct{} // bearers that identify "the login token"
	disabled    bool                // refresh failed or is impossible: stop trying
	lastAttempt time.Time           // last refresh attempt, success or failure
}

// minProactiveInterval is the minimum gap between proactive (pre-send)
// refreshes. Without it a freshly issued token that is already "stale" (IdP
// lifetime <= 60s, or a fast local clock) would be refreshed before every
// request. The 401 retry path ignores it (once per request).
var minProactiveInterval = 30 * time.Second

func newRenewingTransport(base http.RoundTripper, path string, c Config, stderr io.Writer) *renewingTransport {
	if base == nil {
		base = http.DefaultTransport
	}
	return &renewingTransport{
		base:   base,
		path:   path,
		server: c.Server,
		stderr: stderr,
		now:    time.Now,
		cfg:    c,
		issued: map[string]struct{}{c.Token: {}},
		sem:    make(chan struct{}, 1),
	}
}

func (t *renewingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	bearer, ok := strings.CutPrefix(req.Header.Get("Authorization"), "Bearer ")
	if !ok || !t.ours(req.URL, bearer) {
		return t.base.RoundTrip(req)
	}
	tok := t.fresh(req)
	resp, err := t.send(req, tok)
	if err != nil || resp.StatusCode != http.StatusUnauthorized || !replaySafe(req) {
		return resp, err
	}
	next, ok := t.renewRejected(req, tok)
	if !ok {
		return resp, nil
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	resp.Body.Close()
	return t.send(req, next)
}

// ours reports whether the request targets the configured server with the login
// token (the one the command resolved, or one this transport issued since).
func (t *renewingTransport) ours(u *url.URL, bearer string) bool {
	su, err := url.Parse(t.server)
	if err != nil || su.Host == "" || !sameOrigin(u, su) {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	_, ok := t.issued[bearer]
	return ok
}

// sameOrigin reports whether u has the same scheme, host and port as the
// server URL. A missing port is the scheme's default (http 80, https 443), so
// https://h and https://h:443 are one origin, while http://h, https://h:8443
// and a different host are not: the login token is only refreshed for, and
// resent to, the exact origin it was issued for.
func sameOrigin(u, server *url.URL) bool {
	if !strings.EqualFold(u.Scheme, server.Scheme) || !strings.EqualFold(u.Hostname(), server.Hostname()) {
		return false
	}
	return originPort(u) == originPort(server)
}

func originPort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return "443"
	case "http":
		return "80"
	}
	return ""
}

// replaySafe: GET/HEAD with no body. The caller's request is never mutated.
func replaySafe(req *http.Request) bool {
	if req.Method != http.MethodGet && req.Method != http.MethodHead {
		return false
	}
	return req.Body == nil || req.Body == http.NoBody
}

func (t *renewingTransport) send(req *http.Request, tok string) (*http.Response, error) {
	r := req.Clone(req.Context())
	r.Header.Set("Authorization", "Bearer "+tok)
	return t.base.RoundTrip(r)
}

// fresh returns the bearer to send: the current token, refreshed first when
// stale. Serialised by mu, so parallel requests trigger one refresh.
func (t *renewingTransport) fresh(req *http.Request) string {
	if !t.needsProactive() {
		return t.token()
	}
	if !t.acquire(req) {
		return t.token() // cancelled while waiting; the send fails on its own
	}
	defer t.release()
	// Another goroutine may have refreshed while we waited.
	if t.needsProactive() {
		t.refresh(req, "")
	}
	return t.token()
}

func (t *renewingTransport) token() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.cfg.Token
}

// needsProactive: stale, refresh still possible, and not attempted too recently.
func (t *renewingTransport) needsProactive() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.disabled || !tokenStale(t.cfg, t.now()) {
		return false
	}
	return t.lastAttempt.IsZero() || t.now().Sub(t.lastAttempt) >= minProactiveInterval
}

// acquire takes the refresh slot, giving up if the request is cancelled first.
func (t *renewingTransport) acquire(req *http.Request) bool {
	select {
	case t.sem <- struct{}{}:
		return true
	case <-req.Context().Done():
		return false
	}
}

func (t *renewingTransport) release() { <-t.sem }

// renewRejected refreshes after a 401 for rejected and returns the token to
// retry with. ok is false when there is nothing new to retry with.
func (t *renewingTransport) renewRejected(req *http.Request, rejected string) (string, bool) {
	if !t.acquire(req) {
		return "", false
	}
	defer t.release()
	t.mu.Lock()
	need := t.cfg.Token == rejected && !t.disabled
	t.mu.Unlock()
	if need {
		t.refresh(req, rejected)
	}
	// Another goroutine may already have replaced the rejected token.
	cur := t.token()
	return cur, cur != rejected
}

// refresh runs the shared refresh path and records the outcome. The caller
// holds the refresh slot. The refresh itself is detached from the request's
// cancellation (bounded by refreshTimeout) so a Ctrl-C or --timeout arriving
// mid-call cannot discard a rotated refresh token before it is saved.
func (t *renewingTransport) refresh(req *http.Request, rejected string) {
	t.mu.Lock()
	old := t.cfg
	t.lastAttempt = t.now()
	t.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.WithoutCancel(req.Context()), refreshTimeout)
	defer cancel()
	var got Config
	var err error
	if rejected == "" {
		got, err = refreshIfNeeded(ctx, t.path, old, t.now())
	} else {
		got, err = refreshRejected(ctx, t.path, old, t.now(), rejected)
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	if err != nil {
		if req.Context().Err() != nil {
			return // cancelled (Ctrl-C), not a refresh failure
		}
		t.disabled = true
		if t.stderr != nil {
			fmt.Fprintln(t.stderr, refreshWarning(err))
		}
		return
	}
	if got.Token == old.Token {
		// Nothing changed: a server override, or the file no longer has a
		// refresh token. Stop asking.
		t.disabled = true
		return
	}
	t.cfg = got
	t.issued[got.Token] = struct{}{}
}
