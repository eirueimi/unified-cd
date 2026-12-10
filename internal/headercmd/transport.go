package headercmd

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// replayAge is the minimum age of a cached command value for a 401 to be
// treated as "the value went stale" rather than "the value is wrong".
const replayAge = 60 * time.Second

// Static is a fixed header sent with every request to the controller.
type Static struct{ Name, Value string }

type replayKey struct{}

// Transport adds static and command-produced headers to requests bound for the
// controller host only, and replays a request once after a 401 when a command
// value turns out to have been stale.
type Transport struct {
	base    http.RoundTripper
	host    string
	static  []Static
	sources []*Source
}

// NewTransport builds a Transport. serverURL scopes the headers to its
// host:port; with an empty serverURL static headers go to every host and
// command headers are refused, so a token never reaches an unknown host.
func NewTransport(base http.RoundTripper, serverURL string, static []Static, sources []*Source) *Transport {
	if base == nil {
		base = http.DefaultTransport
	}
	return &Transport{base: base, host: ScopeHost(serverURL), static: static, sources: sources}
}

// RoundTrip implements http.RoundTripper.
func (t *Transport) RoundTrip(req *http.Request) (*http.Response, error) {
	inScope := t.host == "" || SameHost(req.URL, t.host)
	if !inScope || (len(t.static) == 0 && len(t.sources) == 0) {
		return t.base.RoundTrip(req)
	}
	if t.host == "" && len(t.sources) > 0 {
		closeBody(req)
		return nil, fmt.Errorf("header %s: no server URL configured, refusing to send command-produced headers", t.sources[0].Header())
	}
	out := req.Clone(req.Context())
	for _, s := range t.static {
		out.Header.Set(s.Name, s.Value)
	}
	for _, s := range t.sources {
		v, err := s.Value(req.Context())
		if err != nil {
			closeBody(req)
			return nil, err
		}
		out.Header.Set(s.Header(), v)
	}
	resp, err := t.base.RoundTrip(out)
	if err != nil || resp.StatusCode != http.StatusUnauthorized || len(t.sources) == 0 {
		return resp, err
	}
	if req.Context().Value(replayKey{}) != nil || !replayable(req) {
		return resp, nil
	}
	stale := false
	for _, s := range t.sources {
		if s.InvalidateIfOlder(replayAge) {
			stale = true
		}
	}
	if !stale {
		return resp, nil
	}
	io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()
	retry := req.Clone(context.WithValue(req.Context(), replayKey{}, true))
	if req.GetBody != nil {
		body, err := req.GetBody()
		if err != nil {
			return nil, err
		}
		retry.Body = body
	}
	return t.RoundTrip(retry)
}

// closeBody closes the request body on an error path taken before the base
// transport sees the request, as the RoundTripper contract requires.
func closeBody(req *http.Request) {
	if req.Body != nil {
		req.Body.Close()
	}
}

func replayable(req *http.Request) bool {
	return req.Body == nil || req.Body == http.NoBody || req.GetBody != nil
}

// SameHost reports whether u targets the given "host" (host:port, or a bare
// host). The port must match, with a URL that has none using its scheme's
// default, so another service on the same machine (e.g. an IdP on a different
// port) never receives the headers. A bare host (no port could be derived)
// matches on hostname alone.
func SameHost(u *url.URL, host string) bool {
	if u.Host == host {
		return true
	}
	h, want, err := net.SplitHostPort(host)
	if err != nil {
		return u.Hostname() == strings.Trim(host, "[]")
	}
	if u.Hostname() != h {
		return false
	}
	got := u.Port()
	if got == "" {
		got = defaultPort(u.Scheme)
	}
	return got == want
}

func defaultPort(scheme string) string {
	if strings.EqualFold(scheme, "https") {
		return "443"
	}
	return "80"
}

// ScopeHost derives the host:port that headers are scoped to from the server
// URL, pinning the scheme's default port when the URL has none. It returns ""
// for an empty or unparsable URL.
func ScopeHost(serverURL string) string {
	if serverURL == "" {
		return ""
	}
	u, err := url.Parse(serverURL)
	if err != nil {
		return ""
	}
	host := u.Host
	if u.Port() == "" && u.Hostname() != "" {
		host = net.JoinHostPort(u.Hostname(), defaultPort(u.Scheme))
	}
	return host
}
