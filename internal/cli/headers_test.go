package cli

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"github.com/eirueimi/unified-cd/internal/headercmd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseHeaders(t *testing.T) {
	kvs, err := parseHeaders([]string{
		"Proxy-Authorization: Bearer abc.def:ghi", // value keeps colons
		"X-Empty:",     // empty value ok
		"  ",           // blank skipped
		"X-No-Space:v", // no space after colon
	})
	require.NoError(t, err)
	require.Len(t, kvs, 3)
	assert.Equal(t, headerKV{"Proxy-Authorization", "Bearer abc.def:ghi"}, kvs[0])
	assert.Equal(t, headerKV{"X-Empty", ""}, kvs[1])
	assert.Equal(t, headerKV{"X-No-Space", "v"}, kvs[2])

	_, err = parseHeaders([]string{"no-colon"})
	assert.Error(t, err)
	_, err = parseHeaders([]string{": novalue-key"})
	assert.Error(t, err)
}

// recordRT records the last request it saw and returns 204.
type recordRT struct{ last *http.Request }

func (r *recordRT) RoundTrip(req *http.Request) (*http.Response, error) {
	r.last = req
	return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody, Header: http.Header{}}, nil
}

func TestHeaderRoundTripper_ScopedToHost(t *testing.T) {
	rec := &recordRT{}
	rt := &headerRoundTripper{
		base:    rec,
		host:    "controller.example:8080",
		headers: []headerKV{{"Proxy-Authorization", "Bearer iap"}},
	}

	// Matching host → header injected.
	req, _ := http.NewRequest(http.MethodGet, "https://controller.example:8080/api/v1/jobs", nil)
	_, err := rt.RoundTrip(req)
	require.NoError(t, err)
	assert.Equal(t, "Bearer iap", rec.last.Header.Get("Proxy-Authorization"))
	// Original request not mutated (clone was used).
	assert.Empty(t, req.Header.Get("Proxy-Authorization"))

	// Different host (e.g. the OIDC issuer) → NOT injected.
	rec.last = nil
	req2, _ := http.NewRequest(http.MethodGet, "https://issuer.example/token", nil)
	_, err = rt.RoundTrip(req2)
	require.NoError(t, err)
	assert.Empty(t, rec.last.Header.Get("Proxy-Authorization"))
}

func TestInstallHeaderTransport(t *testing.T) {
	orig := http.DefaultClient.Transport
	t.Cleanup(func() { http.DefaultClient.Transport = orig })

	var gotHeader string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeader = r.Header.Get("X-Iap")
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	require.NoError(t, installHeaderTransport(Config{Server: srv.URL, Headers: []string{"X-Iap: tok"}}))
	resp, err := http.DefaultClient.Get(srv.URL + "/api/v1/jobs")
	require.NoError(t, err)
	resp.Body.Close()
	assert.Equal(t, "tok", gotHeader)

	// No headers configured → transport untouched (no-op).
	http.DefaultClient.Transport = orig
	require.NoError(t, installHeaderTransport(Config{Server: srv.URL}))
	assert.Equal(t, orig, http.DefaultClient.Transport)
}

// End-to-end through the root command: --header reaches the server, and --token
// still populates Authorization (the two do not collide).
func TestRoot_HeaderFlagReachesServer(t *testing.T) {
	orig := http.DefaultClient.Transport
	t.Cleanup(func() { http.DefaultClient.Transport = orig })

	var auth, iap string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		iap = r.Header.Get("Proxy-Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[]`))
	}))
	defer srv.Close()

	root := NewRoot()
	root.SetArgs([]string{"jobs", "list", "--server", srv.URL, "--token", "apptok",
		"--header", "Proxy-Authorization: Bearer iaptok"})
	require.NoError(t, root.Execute())

	assert.Equal(t, "Bearer apptok", auth) // app token untouched in Authorization
	assert.Equal(t, "Bearer iaptok", iap)  // IAP token in the extra header
}

// `login` has its own --server flag. Extra headers must go to THAT host (not the
// server named in the config file) and never to the OIDC issuer.
func TestLogin_HeaderScopedToLoginServer(t *testing.T) {
	orig := http.DefaultClient.Transport
	t.Cleanup(func() { http.DefaultClient.Transport = orig })

	var issuerSeen, otherSeen, loginSeen []string
	issuer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		issuerSeen = append(issuerSeen, r.Header.Get("X-Jwt"))
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer issuer.Close()
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		otherSeen = append(otherSeen, r.Header.Get("X-Jwt"))
		w.WriteHeader(http.StatusNotFound)
	}))
	defer other.Close()
	login := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		loginSeen = append(loginSeen, r.Header.Get("X-Jwt"))
		if r.URL.Path != "/api/v1/auth/oidc-config" || r.Header.Get("X-Jwt") != "tok" {
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte("<html>denied</html>"))
			return
		}
		_, _ = w.Write([]byte(`{"issuer":"` + issuer.URL + `","clientId":"c","deviceClientId":"d",` +
			`"deviceAuthEndpoint":"` + issuer.URL + `/device","tokenEndpoint":"` + issuer.URL + `/token"}`))
	}))
	defer login.Close()

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.WriteFile(cfgPath, []byte("server: "+other.URL+string(rune(10))), 0o600))

	root := NewRoot()
	root.SetOut(io.Discard)
	root.SetErr(io.Discard)
	root.SetArgs([]string{"login", "--config", cfgPath, "--server", login.URL, "-H", "X-Jwt: tok"})
	// The device flow fails at the fake issuer; only the requests matter.
	_ = root.Execute()

	require.NotEmpty(t, loginSeen)
	assert.Equal(t, "tok", loginSeen[0], "oidc-config request must carry the header")
	for _, v := range issuerSeen {
		assert.Empty(t, v, "issuer must not receive the header")
	}
	for _, v := range otherSeen {
		assert.Empty(t, v, "config-file server must not receive the header")
	}
}

func TestSameHost_PortAware(t *testing.T) {
	cases := []struct {
		server, req string
		want        bool
	}{
		{"https://cd.example", "https://cd.example/api", true},
		{"https://cd.example", "https://cd.example:443/api", true},
		{"https://cd.example", "https://cd.example:8443/api", false},
		{"http://cd.example", "http://cd.example:9000/api", false},
		{"https://cd.example:8443", "https://cd.example:8443/api", true},
		{"https://cd.example:8443", "https://cd.example/api", false},
		{"https://[::1]", "https://[::1]/api", true},
		{"https://[::1]", "https://[::1]:8443/api", false},
		{"https://cd.example", "https://idp.example/token", false},
	}
	for _, tc := range cases {
		su, _ := url.Parse(tc.server)
		host := net.JoinHostPort(su.Hostname(), su.Port())
		if su.Port() == "" {
			host = headercmd.ScopeHost(tc.server)
		}
		ru, _ := url.Parse(tc.req)
		if got := headercmd.SameHost(ru, host); got != tc.want {
			t.Errorf("server %s, request %s: sameHost = %v, want %v", tc.server, tc.req, got, tc.want)
		}
	}
}
