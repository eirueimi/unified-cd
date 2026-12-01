package cli

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// controllerStub is the controller side of the long-running-command tests: it
// accepts a bearer only while its JWT exp is in the future and it is not revoked.
type controllerStub struct {
	mu      sync.Mutex
	revoked map[string]bool
	seen    []string // bearer of every request, in order
	posts   atomic.Int32
	// flipAt: GET /runs/r1 reports Succeeded once this time has passed.
	flipAt time.Time
}

func (c *controllerStub) serve(w http.ResponseWriter, r *http.Request) {
	bearer := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	c.mu.Lock()
	c.seen = append(c.seen, bearer)
	revoked := c.revoked[bearer]
	c.mu.Unlock()
	if r.Method == http.MethodPost {
		c.posts.Add(1)
	}
	exp, err := idTokenExpiry(bearer)
	if revoked || err != nil || exp.Before(time.Now()) {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/runs/r1":
		st := "Running"
		if time.Now().After(c.flipAt) {
			st = "Succeeded"
		}
		fmt.Fprintf(w, `{"id":"r1","status":%q}`, st)
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/runs/r1/logs":
		fmt.Fprint(w, `[]`)
	case r.Method == http.MethodPost:
		fmt.Fprint(w, `{"id":"r2","status":"Pending"}`)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (c *controllerStub) bearers() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.seen...)
}

func (c *controllerStub) revoke(tok string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.revoked[tok] = true
}

// renewFixture wires a fakeSSO (IdP + relay + controller) and a config file
// holding a token that expires at tokExp.
func renewFixture(t *testing.T, tokExp time.Time, mut func(*Config)) (*fakeSSO, *controllerStub, string, Config) {
	t.Helper()
	f := newFakeSSO(t)
	ctl := &controllerStub{revoked: map[string]bool{}, flipAt: time.Now().Add(400 * time.Millisecond)}
	f.handle = ctl.serve
	path, c := staleConfig(t, f, func(c *Config) {
		c.Token = testJWT(tokExp)
		c.TokenExpiry = tokExp
		if mut != nil {
			mut(c)
		}
	})
	return f, ctl, path, c
}

func renewClient(path string, c Config, stderr io.Writer) (*http.Client, *renewingTransport) {
	rt := newRenewingTransport(http.DefaultTransport, path, c, stderr)
	return &http.Client{Transport: rt}, rt
}

// useDefaultClientTransport routes http.DefaultClient (which logs -f and many
// commands use directly) through rt for the duration of the test.
func useDefaultClientTransport(t *testing.T, rt http.RoundTripper) {
	t.Helper()
	prev := http.DefaultClient.Transport
	http.DefaultClient.Transport = rt
	t.Cleanup(func() { http.DefaultClient.Transport = prev })
}

func doGet(t *testing.T, cl *http.Client, url, token string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := cl.Do(req)
	require.NoError(t, err)
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func TestRenew_RunWait_TokenExpiresMidCommand(t *testing.T) {
	// Fresh at start (outside the refresh skew), stale ~200ms in.
	f, ctl, path, c := renewFixture(t, time.Now().Add(refreshSkew+200*time.Millisecond), nil)
	oldTok := c.Token
	var stderr bytes.Buffer
	cl, _ := renewClient(path, c, &stderr)

	cmd := newRunWaitCmd(func() (Config, error) { return c, nil }, cl)
	cmd.SetArgs([]string{"r1"})
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	require.NoError(t, cmd.Execute())

	assert.Equal(t, int32(1), f.idpCalls.Load(), "one refresh")
	assert.Empty(t, stderr.String())
	saved, err := LoadConfig(path)
	require.NoError(t, err)
	assert.NotEqual(t, oldTok, saved.Token, "config file updated")
	seen := ctl.bearers()
	assert.Equal(t, saved.Token, seen[len(seen)-1], "last request used the refreshed token")
	for _, b := range seen {
		exp, err := idTokenExpiry(b)
		require.NoError(t, err)
		assert.True(t, exp.After(time.Now()), "controller never saw an expired token")
	}
}

func TestRenew_LogsFollow_TokenExpiresMidCommand(t *testing.T) {
	f, ctl, path, c := renewFixture(t, time.Now().Add(refreshSkew+200*time.Millisecond), nil)
	oldTok := c.Token
	_, rt := renewClient(path, c, &bytes.Buffer{})
	useDefaultClientTransport(t, rt)

	cmd := newLogsCmd(func() (Config, error) { return c, nil })
	cmd.SetArgs([]string{"-f", "r1"})
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	require.NoError(t, cmd.Execute())

	assert.Equal(t, int32(1), f.idpCalls.Load())
	saved, err := LoadConfig(path)
	require.NoError(t, err)
	assert.NotEqual(t, oldTok, saved.Token)
	seen := ctl.bearers()
	assert.Equal(t, saved.Token, seen[len(seen)-1])
}

func TestRenew_PAT_NeverRefreshed(t *testing.T) {
	// No refresh token: a PAT login. Even a 401 must not trigger a refresh or retry.
	f, ctl, path, c := renewFixture(t, time.Now().Add(-time.Hour), func(c *Config) {
		c.RefreshToken = ""
		c.Token = "pat-secret"
	})
	cl, _ := renewClient(path, c, &bytes.Buffer{})
	resp := doGet(t, cl, f.srv.URL+"/api/v1/runs/r1", "pat-secret")
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	assert.Equal(t, []string{"pat-secret"}, ctl.bearers())
	assert.Zero(t, f.idpCalls.Load()+f.relayCalls.Load())
}

func TestRenew_FlagToken_NeverRefreshed(t *testing.T) {
	f, ctl, path, _ := renewFixture(t, time.Now().Add(-time.Minute), nil)
	prev := http.DefaultClient.Transport
	t.Cleanup(func() { http.DefaultClient.Transport = prev })

	root := NewRoot()
	root.SetArgs([]string{"--config", path, "--token", "from-flag", "run", "wait", "r1"})
	root.SetOut(&bytes.Buffer{})
	root.SetErr(&bytes.Buffer{})
	require.Error(t, root.Execute()) // the stub 401s a non-JWT bearer
	assert.Zero(t, f.idpCalls.Load()+f.relayCalls.Load())
	for _, b := range ctl.bearers() {
		assert.Equal(t, "from-flag", b)
	}
}

func TestRenew_401_GET_RefreshesOnceAndRetriesOnce(t *testing.T) {
	// Not stale by exp, but the controller rejects it: 401 -> one refresh -> one retry.
	f, ctl, path, c := renewFixture(t, time.Now().Add(2*time.Hour), nil)
	ctl.revoke(c.Token)
	cl, _ := renewClient(path, c, &bytes.Buffer{})

	resp := doGet(t, cl, f.srv.URL+"/api/v1/runs/r1/logs", c.Token)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, int32(1), f.idpCalls.Load())
	seen := ctl.bearers()
	require.Len(t, seen, 2, "original request plus exactly one retry")
	assert.Equal(t, c.Token, seen[0])
	assert.NotEqual(t, c.Token, seen[1])
}

func TestRenew_401_GET_StillRejected_NoSecondRetry(t *testing.T) {
	f, ctl, path, c := renewFixture(t, time.Now().Add(2*time.Hour), nil)
	ctl.revoke(c.Token)
	f.mu.Lock()
	f.newExp = time.Now().Add(-time.Hour) // the IdP hands back an already-expired token
	f.mu.Unlock()
	cl, _ := renewClient(path, c, &bytes.Buffer{})

	resp := doGet(t, cl, f.srv.URL+"/api/v1/runs/r1/logs", c.Token)
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	assert.Len(t, ctl.bearers(), 2)
	assert.Equal(t, int32(1), f.idpCalls.Load())
}

func TestRenew_401_POST_NotRetried(t *testing.T) {
	f, ctl, path, c := renewFixture(t, time.Now().Add(2*time.Hour), nil)
	ctl.revoke(c.Token)
	cl, _ := renewClient(path, c, &bytes.Buffer{})

	req, err := http.NewRequest(http.MethodPost, f.srv.URL+"/api/v1/runs", strings.NewReader(`{}`))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+c.Token)
	resp, err := cl.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	assert.Equal(t, []string{c.Token}, ctl.bearers(), "POST sent exactly once")
	assert.Zero(t, f.idpCalls.Load(), "no refresh for a request that is not retried")
}

func TestRenew_StalePOST_UsesFreshTokenBeforeSending(t *testing.T) {
	// A refresh BEFORE sending is safe for any method: nothing was sent yet.
	f, ctl, path, c := renewFixture(t, time.Now().Add(-time.Minute), nil)
	cl, _ := renewClient(path, c, &bytes.Buffer{})
	req, err := http.NewRequest(http.MethodPost, f.srv.URL+"/api/v1/runs", strings.NewReader(`{}`))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+c.Token)
	resp, err := cl.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, int32(1), ctl.posts.Load())
	assert.Equal(t, int32(1), f.idpCalls.Load())
}

func TestRenew_Concurrent_OneRefresh(t *testing.T) {
	f, _, path, c := renewFixture(t, time.Now().Add(-time.Minute), nil)
	cl, _ := renewClient(path, c, &bytes.Buffer{})
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req, _ := http.NewRequest(http.MethodGet, f.srv.URL+"/api/v1/runs/r1/logs", nil)
			req.Header.Set("Authorization", "Bearer "+c.Token)
			resp, err := cl.Do(req)
			if assert.NoError(t, err) {
				assert.Equal(t, http.StatusOK, resp.StatusCode)
				resp.Body.Close()
			}
		}()
	}
	wg.Wait()
	assert.Equal(t, int32(1), f.idpCalls.Load())
}

func TestRenew_RefreshFailure_WarnsOnceKeepsOldToken(t *testing.T) {
	f, ctl, path, c := renewFixture(t, time.Now().Add(-time.Minute), nil)
	f.mu.Lock()
	f.failCode = "invalid_grant"
	f.mu.Unlock()
	var stderr bytes.Buffer
	cl, _ := renewClient(path, c, &stderr)

	for i := 0; i < 3; i++ {
		resp := doGet(t, cl, f.srv.URL+"/api/v1/runs/r1", c.Token)
		assert.Equal(t, http.StatusUnauthorized, resp.StatusCode, "the 401 surfaces")
	}
	assert.Equal(t, "token refresh failed: invalid_grant; run \"unified-cli login\" again\n", stderr.String())
	assert.Equal(t, int32(1), f.idpCalls.Load(), "no refresh hammering after a failure")
	for _, b := range ctl.bearers() {
		assert.Equal(t, c.Token, b, "old token kept")
	}
}

func TestRenew_OtherProcessAlreadyRefreshed_NoIdPCall(t *testing.T) {
	f, ctl, path, c := renewFixture(t, time.Now().Add(2*time.Hour), nil)
	ctl.revoke(c.Token)
	// Another process stored a newer token in the file.
	stored, err := LoadConfig(path)
	require.NoError(t, err)
	stored.Token = testJWT(time.Now().Add(3 * time.Hour))
	stored.TokenExpiry = time.Now().Add(3 * time.Hour)
	require.NoError(t, SaveConfig(path, stored))
	cl, _ := renewClient(path, c, &bytes.Buffer{})

	resp := doGet(t, cl, f.srv.URL+"/api/v1/runs/r1/logs", c.Token)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Zero(t, f.idpCalls.Load(), "re-read the file and reused the other process's token")
	assert.Equal(t, stored.Token, ctl.bearers()[1])
}

func TestRenew_ForeignBearerUntouched(t *testing.T) {
	f, ctl, path, c := renewFixture(t, time.Now().Add(-time.Minute), nil)
	cl, _ := renewClient(path, c, &bytes.Buffer{})
	// A bearer that is not the CLI's login token is passed through as is.
	resp := doGet(t, cl, f.srv.URL+"/api/v1/runs/r1", "someone-else")
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	assert.Equal(t, []string{"someone-else"}, ctl.bearers())
	assert.Zero(t, f.idpCalls.Load())
}

func TestRenew_Root_InstallsTransportForOIDCLogin(t *testing.T) {
	f, ctl, path, c := renewFixture(t, time.Now().Add(refreshSkew+200*time.Millisecond), nil)
	prev := http.DefaultClient.Transport
	t.Cleanup(func() { http.DefaultClient.Transport = prev })

	root := NewRoot()
	root.SetArgs([]string{"--config", path, "run", "wait", "r1"})
	root.SetOut(&bytes.Buffer{})
	root.SetErr(&bytes.Buffer{})
	require.NoError(t, root.Execute())
	assert.Equal(t, int32(1), f.idpCalls.Load())
	saved, err := LoadConfig(path)
	require.NoError(t, err)
	assert.NotEqual(t, c.Token, saved.Token)
	seen := ctl.bearers()
	assert.Equal(t, saved.Token, seen[len(seen)-1])
}

// A token whose lifetime is within the 60s skew is "stale" the moment it is
// issued. Proactive refresh must not run before every request then.
func TestRenew_ShortLivedToken_BoundedRefreshes(t *testing.T) {
	f, ctl, path, c := renewFixture(t, time.Now().Add(-time.Minute), nil)
	f.mu.Lock()
	f.newExp = time.Now().Add(30 * time.Second)
	f.mu.Unlock()
	cl, _ := renewClient(path, c, &bytes.Buffer{})

	for i := 0; i < 20; i++ {
		resp := doGet(t, cl, f.srv.URL+"/api/v1/runs/r1/logs", c.Token)
		assert.Equal(t, http.StatusOK, resp.StatusCode)
	}
	assert.Equal(t, int32(1), f.idpCalls.Load(), "one refresh, then the minimum interval holds")
	assert.Len(t, ctl.bearers(), 20)
}

func TestRenew_ProactiveRefreshResumesAfterInterval(t *testing.T) {
	f, _, path, c := renewFixture(t, time.Now().Add(-time.Minute), nil)
	f.mu.Lock()
	f.newExp = time.Now().Add(30 * time.Second)
	f.mu.Unlock()
	cl, rt := renewClient(path, c, &bytes.Buffer{})
	base := time.Now()
	rt.now = func() time.Time { return base }

	doGet(t, cl, f.srv.URL+"/api/v1/runs/r1/logs", c.Token)
	doGet(t, cl, f.srv.URL+"/api/v1/runs/r1/logs", c.Token)
	assert.Equal(t, int32(1), f.idpCalls.Load())
	rt.now = func() time.Time { return base.Add(minProactiveInterval + time.Second) }
	doGet(t, cl, f.srv.URL+"/api/v1/runs/r1/logs", c.Token)
	assert.Equal(t, int32(2), f.idpCalls.Load())
}

// A cancelled request must not discard a refresh token the IdP already rotated.
func TestRenew_CancelledDuringRefresh_StillSavesRotatedToken(t *testing.T) {
	f, _, path, c := renewFixture(t, time.Now().Add(-time.Minute), nil)
	f.mu.Lock()
	f.delay = 300 * time.Millisecond
	f.mu.Unlock()
	cl, _ := renewClient(path, c, &bytes.Buffer{})

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, f.srv.URL+"/api/v1/runs/r1/logs", nil)
	req.Header.Set("Authorization", "Bearer "+c.Token)
	resp, err := cl.Do(req)
	if err == nil {
		resp.Body.Close()
	}
	require.Error(t, err, "the request itself is cancelled")

	saved, err := LoadConfig(path)
	require.NoError(t, err)
	assert.NotEqual(t, c.Token, saved.Token, "rotated tokens were saved")
	assert.NotEqual(t, c.RefreshToken, saved.RefreshToken)
	assert.Equal(t, int32(1), f.idpCalls.Load()+f.relayCalls.Load())
}

// Waiting for another goroutine's refresh must respect the request's context.
func TestRenew_WaiterRespectsContext(t *testing.T) {
	f, _, path, c := renewFixture(t, time.Now().Add(-time.Minute), nil)
	cl, rt := renewClient(path, c, &bytes.Buffer{})
	rt.sem <- struct{}{} // a refresh is "in flight"
	t.Cleanup(func() { <-rt.sem })

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, f.srv.URL+"/api/v1/runs/r1/logs", nil)
	req.Header.Set("Authorization", "Bearer "+c.Token)
	start := time.Now()
	resp, err := cl.Do(req)
	if err == nil {
		resp.Body.Close()
	}
	require.Error(t, err)
	assert.Less(t, time.Since(start), 2*time.Second)
	assert.Zero(t, f.idpCalls.Load()+f.relayCalls.Load())
}

func TestSameOrigin(t *testing.T) {
	parse := func(s string) *url.URL {
		u, err := url.Parse(s)
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	for _, tc := range []struct {
		a, b string
		want bool
	}{
		{"https://ucd.example.com/api", "https://ucd.example.com", true},
		{"https://ucd.example.com:443/api", "https://ucd.example.com", true},
		{"https://ucd.example.com/api", "https://ucd.example.com:443", true},
		{"http://ucd.example.com:80/x", "http://ucd.example.com", true},
		{"HTTPS://UCD.example.com/x", "https://ucd.example.com", true},
		{"http://ucd.example.com/x", "https://ucd.example.com", false},
		{"https://ucd.example.com:8443/x", "https://ucd.example.com", false},
		{"https://ucd.example.com/x", "https://ucd.example.com:8443", false},
		{"https://other.example.com/x", "https://ucd.example.com", false},
		{"https://sub.ucd.example.com/x", "https://ucd.example.com", false},
		{"http://localhost:8080/x", "http://localhost:8080", true},
		{"http://localhost:8081/x", "http://localhost:8080", false},
		{"http://[::1]:8080/x", "http://[::1]:8080", true},
	} {
		if got := sameOrigin(parse(tc.a), parse(tc.b)); got != tc.want {
			t.Errorf("sameOrigin(%s, %s) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
	}
}
