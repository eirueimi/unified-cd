package cli

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/eirueimi/unified-cd/internal/api"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

// TestLogin_DeviceFlow_CancelsWithContext verifies that a cancelled command
// context (what main.go wires Ctrl-C to) aborts the OIDC device flow promptly
// instead of leaving `login` hung waiting for browser approval.
func TestLogin_DeviceFlow_CancelsWithContext(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/auth/oidc-config":
			w.Header().Set("Content-Type", "application/json")
			// Point the device + token endpoints back at this server so the
			// device flow actually starts and, on the OLD (buggy) code path,
			// polls forever — only ctx cancellation can stop it.
			_, _ = w.Write([]byte(`{"issuer":"` + srv.URL + `","deviceClientId":"cli","deviceAuthEndpoint":"` + srv.URL + `/device","tokenEndpoint":"` + srv.URL + `/token"}`))
		case "/device":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"device_code":"dc","user_code":"UC","verification_uri":"` + srv.URL + `/v","verification_uri_complete":"` + srv.URL + `/v?uc=UC","expires_in":600,"interval":1}`))
		case "/token":
			// Never approves: the token endpoint keeps the flow polling, so the
			// only way out is context cancellation.
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"authorization_pending"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cmd := newLoginCmd()
	cmd.SetArgs([]string{"--server", srv.URL})
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // already cancelled — the device flow must fail fast, not hang.

	done := make(chan error, 1)
	go func() { done <- cmd.ExecuteContext(ctx) }()
	select {
	case err := <-done:
		require.Error(t, err, "login must fail fast under a cancelled context, not hang")
	case <-time.After(5 * time.Second):
		t.Fatal("login hung despite a cancelled context — Ctrl-C would not abort it")
	}
}

func TestFetchServerOIDCConfig_Success(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/auth/oidc-config", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"issuer":"https://dex.example.com","clientId":"cli"}`))
	}))
	defer srv.Close()

	cfg, err := fetchServerOIDCConfig(srv.URL)
	require.NoError(t, err)
	assert.Equal(t, "https://dex.example.com", cfg.Issuer)
	assert.Equal(t, "cli", cfg.ClientID)
}

func TestFetchServerOIDCConfig_404_ReturnsErrOIDCNotConfigured(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	cfg, err := fetchServerOIDCConfig(srv.URL)
	assert.Nil(t, cfg)
	assert.ErrorIs(t, err, errOIDCNotConfigured)
}

func TestFetchServerOIDCConfig_500_ReturnsGenericError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	cfg, err := fetchServerOIDCConfig(srv.URL)
	assert.Nil(t, cfg)
	require.Error(t, err)
	assert.NotErrorIs(t, err, errOIDCNotConfigured, "HTTP 500 must not return the sentinel")
}

// newTestCmd creates a minimal cobra.Command wired with the given stdin reader and a
// captured stdout. Used to test tokenPromptLogin without touching os.Stdin directly.
func newTestCmd(stdin string) (*cobra.Command, *bytes.Buffer) {
	out := &bytes.Buffer{}
	cmd := &cobra.Command{}
	cmd.SetIn(strings.NewReader(stdin))
	cmd.SetOut(out)
	cmd.SetErr(out)
	return cmd, out
}

// loginServerProbe starts a fake controller that answers only the OIDC config
// probe with 404 (no SSO), so login falls through to the token prompt. hits
// counts requests to /api/v1/auth/oidc-config.
func loginServerProbe(t *testing.T) (*httptest.Server, *int) {
	t.Helper()
	hits := new(int)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/auth/oidc-config" {
			*hits++
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)
	return srv, hits
}

// runLoginWith runs `login` under a root-like command that carries the
// persistent --config flag, with HOME pointing at an empty directory so the
// default config path never touches the real one.
func runLoginWith(t *testing.T, configYAML string, args ...string) error {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	if configYAML != "" {
		require.NoError(t, os.WriteFile(cfgPath, []byte(configYAML), 0o600))
	}
	root := &cobra.Command{Use: "unified-cli", SilenceUsage: true, SilenceErrors: true}
	root.PersistentFlags().String("config", "", "config file")
	root.AddCommand(newLoginCmd())
	root.SetIn(strings.NewReader("\n"))
	root.SetOut(&bytes.Buffer{})
	root.SetErr(&bytes.Buffer{})
	root.SetArgs(append([]string{"login", "--config", cfgPath}, args...))
	return root.Execute()
}

func TestLogin_UsesUnifiedServerEnvWhenFlagOmitted(t *testing.T) {
	// The server does not need to actually respond correctly here: we're only
	// verifying that login proceeds past the server check (and attempts to
	// reach the URL from UNIFIED_SERVER) instead of erroring immediately.
	t.Setenv("UNIFIED_SERVER", "http://127.0.0.1:0")

	err := runLoginWith(t, "")
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "server URL is not set")
}

func TestLogin_MissingServerEnvAndConfig_ReturnsError(t *testing.T) {
	t.Setenv("UNIFIED_SERVER", "")

	err := runLoginWith(t, "")
	require.Error(t, err)
	assert.Equal(t, "server URL is not set; use --server flag, set UNIFIED_SERVER, or set 'server' in config file", err.Error())
}

func TestLogin_UsesConfigServerWhenNoFlagOrEnv(t *testing.T) {
	t.Setenv("UNIFIED_SERVER", "")
	srv, hits := loginServerProbe(t)

	err := runLoginWith(t, "server: "+srv.URL+"\n")
	require.Error(t, err) // no token on stdin; the point is the server was contacted
	assert.NotContains(t, err.Error(), "server URL is not set")
	assert.Equal(t, 1, *hits)
}

func TestLogin_ServerPrecedence_FlagBeatsEnvBeatsConfig(t *testing.T) {
	flagSrv, flagHits := loginServerProbe(t)
	envSrv, envHits := loginServerProbe(t)
	cfgSrv, cfgHits := loginServerProbe(t)
	cfg := "server: " + cfgSrv.URL + "\n"

	t.Setenv("UNIFIED_SERVER", envSrv.URL)
	_ = runLoginWith(t, cfg, "--server", flagSrv.URL)
	assert.Equal(t, []int{1, 0, 0}, []int{*flagHits, *envHits, *cfgHits})

	_ = runLoginWith(t, cfg)
	assert.Equal(t, []int{1, 1, 0}, []int{*flagHits, *envHits, *cfgHits})

	t.Setenv("UNIFIED_SERVER", "")
	_ = runLoginWith(t, cfg)
	assert.Equal(t, []int{1, 1, 1}, []int{*flagHits, *envHits, *cfgHits})
}

func TestLogin_InvalidConfigFile_ReturnsError(t *testing.T) {
	t.Setenv("UNIFIED_SERVER", "http://127.0.0.1:0")

	err := runLoginWith(t, "server: [unterminated\n")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "read config")
}

func TestTokenPromptLogin_Success(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/tokens":
			assert.Equal(t, "Bearer mytoken123", r.Header.Get("Authorization"))
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`[]`))
		default:
			t.Errorf("unexpected request: %s", r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	configPath := filepath.Join(t.TempDir(), "config.yaml")
	cmd, out := newTestCmd("mytoken123\n")
	err := tokenPromptLogin(cmd, srv.URL, configPath)
	require.NoError(t, err)
	assert.Contains(t, out.String(), "SSO is not configured on this server.")
	assert.Contains(t, out.String(), "Logged in.")

	// Verify config file written correctly
	b, err := os.ReadFile(configPath)
	require.NoError(t, err)
	var cfg Config
	require.NoError(t, yaml.Unmarshal(b, &cfg))
	assert.Equal(t, srv.URL, cfg.Server)
	assert.Equal(t, "mytoken123", cfg.Token)
}

func TestTokenPromptLogin_InvalidToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/tokens":
			w.WriteHeader(http.StatusUnauthorized)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	configPath := filepath.Join(t.TempDir(), "config.yaml")
	cmd, _ := newTestCmd("badtoken\n")
	err := tokenPromptLogin(cmd, srv.URL, configPath)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid token")

	// Config must NOT have been written
	_, statErr := os.Stat(configPath)
	assert.True(t, os.IsNotExist(statErr), "config must not be written on auth failure")
}

func TestTokenPromptLogin_EmptyToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	configPath := filepath.Join(t.TempDir(), "config.yaml")
	cmd, _ := newTestCmd("\n")
	err := tokenPromptLogin(cmd, srv.URL, configPath)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "token cannot be empty")
}

func TestTokenPromptLogin_VerificationServerError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	configPath := filepath.Join(t.TempDir(), "config.yaml")
	cmd, _ := newTestCmd("sometoken\n")
	err := tokenPromptLogin(cmd, srv.URL, configPath)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "token verification failed")
}

func TestDeviceScopes(t *testing.T) {
	def := []string{"openid", "email", "profile"}
	assert.Equal(t, def, deviceScopes(nil))
	assert.Equal(t, def, deviceScopes(&serverOIDCConfig{}))
	assert.Equal(t, []string{"openid", "email", "profile", "groups"},
		deviceScopes(&serverOIDCConfig{Scopes: []string{"openid", "email", "profile", "groups"}}))
}

func TestLogin_DeviceFlow_RequestsServerScopes(t *testing.T) {
	for name, tc := range map[string]struct {
		scopesJSON string
		want       string
	}{
		"server scopes": {`,"scopes":["openid","email","profile","groups"]`, "openid email profile groups"},
		"older server":  {``, "openid email profile"},
	} {
		t.Run(name, func(t *testing.T) {
			var srv *httptest.Server
			got := make(chan string, 1)
			srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/auth/oidc-config":
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"issuer":"` + srv.URL + `","deviceClientId":"cli","deviceAuthEndpoint":"` + srv.URL + `/device","tokenEndpoint":"` + srv.URL + `/token"` + tc.scopesJSON + `}`))
				case "/device":
					_ = r.ParseForm()
					select {
					case got <- r.Form.Get("scope"):
					default:
					}
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(`{"error":"invalid_request"}`))
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer srv.Close()
			cmd := newLoginCmd()
			cmd.SetArgs([]string{"--server", srv.URL})
			cmd.SetOut(&bytes.Buffer{})
			cmd.SetErr(&bytes.Buffer{})
			_ = cmd.ExecuteContext(context.Background())
			select {
			case s := <-got:
				assert.Equal(t, tc.want, s)
			default:
				t.Fatal("device authorization was not requested")
			}
		})
	}
}

// A login that names its own IdP client must not store a refresh token: the
// server's refresh and revoke relays would act as the server's client.
func TestLogin_ManualIssuerAndClientID_StoresNoRefreshToken(t *testing.T) {
	var idp *httptest.Server
	idp = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			_, _ = w.Write([]byte(`{"device_authorization_endpoint":"` + idp.URL + `/device","token_endpoint":"` + idp.URL + `/token"}`))
		case "/device":
			_, _ = w.Write([]byte(`{"device_code":"dc","user_code":"UC","verification_uri":"` + idp.URL + `/v","expires_in":600,"interval":1}`))
		case "/token":
			_, _ = w.Write([]byte(`{"access_token":"at","token_type":"Bearer","refresh_token":"manual-refresh","id_token":"` + testJWT(time.Now().Add(time.Hour)) + `","expires_in":3600}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer idp.Close()
	// The controller reports no OIDC config (404): nothing is relayed.
	ctl := httptest.NewServer(http.NotFoundHandler())
	defer ctl.Close()

	path := filepath.Join(t.TempDir(), "cfg.yaml")
	_, stderr, err := runLoginCmd(t, "--server", ctl.URL, "--issuer", idp.URL, "--client-id", "mine", "--config", path)
	require.NoError(t, err, stderr)
	saved, err := LoadConfig(path)
	require.NoError(t, err)
	assert.NotEmpty(t, saved.Token)
	assert.Empty(t, saved.RefreshToken, "a manual login stores no refresh token")
	assert.Empty(t, saved.LoginClient)
	assert.False(t, saved.LoginRelay)
	assert.NotContains(t, stderr, "manual-refresh")
}

func TestLogin_ManualFlagsRejectedWhenServerRelaysDeviceFlow(t *testing.T) {
	ctl := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/auth/oidc-config" {
			_, _ = w.Write([]byte(`{"issuer":"https://idp.invalid","clientId":"web","deviceClientId":"cli","deviceRelay":true}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer ctl.Close()
	for _, extra := range [][]string{
		{"--issuer", "https://idp.invalid"},
		{"--client-id", "mine"},
		{"--issuer", "https://idp.invalid", "--client-id", "mine"},
	} {
		path := filepath.Join(t.TempDir(), "cfg.yaml")
		_, _, err := runLoginCmd(t, append([]string{"--server", ctl.URL, "--config", path}, extra...)...)
		require.Error(t, err, "%v", extra)
		assert.Equal(t, "--issuer and --client-id cannot be used when the server relays the device flow", err.Error())
		cfg, _ := LoadConfig(path)
		assert.Empty(t, cfg.Token)
	}
}

// directDeviceLogin runs a direct (non-relay) device login against a fake IdP
// whose device authorization response is deviceJSON (with %s replaced by the
// IdP base URL) and returns the captured stdout.
func directDeviceLogin(t *testing.T, deviceJSON string) string {
	t.Helper()
	var idp *httptest.Server
	idp = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			_, _ = w.Write([]byte(`{"device_authorization_endpoint":"` + idp.URL + `/device","token_endpoint":"` + idp.URL + `/token"}`))
		case "/device":
			_, _ = w.Write([]byte(strings.ReplaceAll(deviceJSON, "%s", idp.URL)))
		case "/token":
			_, _ = w.Write([]byte(`{"access_token":"at","token_type":"Bearer","id_token":"` + testJWT(time.Now().Add(time.Hour)) + `","expires_in":3600}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer idp.Close()
	ctl := httptest.NewServer(http.NotFoundHandler())
	defer ctl.Close()
	path := filepath.Join(t.TempDir(), "cfg.yaml")
	stdout, stderr, err := runLoginCmd(t, "--server", ctl.URL, "--issuer", idp.URL, "--client-id", "mine", "--config", path)
	require.NoError(t, err, stderr)
	return stdout
}

func TestLogin_Direct_PrintsCompleteURIWhenPresent(t *testing.T) {
	out := directDeviceLogin(t, `{"device_code":"dc","user_code":"AB-CD","verification_uri":"%s/v","verification_uri_complete":"%s/v?user_code=AB-CD","expires_in":600,"interval":1}`)
	assert.Contains(t, out, "/v?user_code=AB-CD")
	assert.Contains(t, out, "AB-CD")
}

func TestLogin_Direct_NoCompleteURI_PrintsVerificationURIAndCode(t *testing.T) {
	out := directDeviceLogin(t, `{"device_code":"dc","user_code":"AB-CD","verification_uri":"%s/v","expires_in":600,"interval":1}`)
	assert.Contains(t, out, "/v\n")
	assert.Contains(t, out, "enter the code AB-CD")
}

// Microsoft Entra's v1 endpoint returns the misspelled verification_url key.
func TestLogin_Direct_LegacyVerificationURLKey(t *testing.T) {
	out := directDeviceLogin(t, `{"device_code":"dc","user_code":"AB-CD","verification_url":"%s/legacy","expires_in":600,"interval":1}`)
	assert.Contains(t, out, "/legacy\n")
	assert.Contains(t, out, "enter the code AB-CD")
}

// An IdP token response without an id_token (no openid scope, or not an OIDC
// provider) must fail the login: the access token is not accepted as an API
// credential by the controller, so saving it would report "Logged in" and then
// fail every call with 401.
func TestLogin_Direct_NoIDToken_FailsWithoutSaving(t *testing.T) {
	var idp *httptest.Server
	idp = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			_, _ = w.Write([]byte(`{"device_authorization_endpoint":"` + idp.URL + `/device","token_endpoint":"` + idp.URL + `/token"}`))
		case "/device":
			_, _ = w.Write([]byte(`{"device_code":"dc","user_code":"UC","verification_uri":"` + idp.URL + `/v","expires_in":600,"interval":1}`))
		case "/token":
			_, _ = w.Write([]byte(`{"access_token":"ya29.opaque","token_type":"Bearer","expires_in":3600}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer idp.Close()
	ctl := httptest.NewServer(http.NotFoundHandler())
	defer ctl.Close()

	path := filepath.Join(t.TempDir(), "cfg.yaml")
	stdout, _, err := runLoginCmd(t, "--server", ctl.URL, "--issuer", idp.URL, "--client-id", "mine", "--config", path)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no id_token")
	assert.Contains(t, err.Error(), "openid")
	assert.NotContains(t, stdout, "Logged in")
	cfg, _ := LoadConfig(path)
	assert.Empty(t, cfg.Token)
}

// The relay path applies the same rule: a relayed token response without an
// id_token must not be saved.
func TestFinishRelayLogin_NoIDToken_Fails(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cfg.yaml")
	cmd := &cobra.Command{}
	var out bytes.Buffer
	cmd.SetOut(&out)
	err := finishRelayLogin(cmd, "http://ctl.invalid", path, api.CLITokenResponse{RefreshToken: "r"})
	require.ErrorIs(t, err, errNoIDToken)
	assert.NotContains(t, out.String(), "Logged in")
	cfg, _ := LoadConfig(path)
	assert.Empty(t, cfg.Token)
}

// A provider whose discovery has no device_authorization_endpoint gets a
// message that names the cause and points to --browser (direct path).
func TestLogin_DirectNoDeviceEndpointSuggestsBrowser(t *testing.T) {
	var idp *httptest.Server
	idp = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/.well-known/openid-configuration" {
			_, _ = w.Write([]byte(`{"token_endpoint":"` + idp.URL + `/token"}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer idp.Close()
	ctl := httptest.NewServer(http.NotFoundHandler())
	defer ctl.Close()

	path := filepath.Join(t.TempDir(), "cfg.yaml")
	_, _, err := runLoginCmd(t, "--server", ctl.URL, "--issuer", idp.URL, "--client-id", "mine", "--config", path)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "does not advertise a device authorization endpoint")
	assert.Contains(t, err.Error(), "unified-cli login --browser")
	assert.NotContains(t, err.Error(), "unavailable")
}

// Relay path: the controller's distinct code becomes the same message.
func TestLogin_RelayNoDeviceEndpointSuggestsBrowser(t *testing.T) {
	ctl := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/auth/oidc-config":
			_, _ = w.Write([]byte(`{"issuer":"https://idp.invalid","clientId":"web","deviceClientId":"cli","deviceRelay":true}`))
		case "/api/v1/auth/cli/device/start":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"device_flow_unsupported","errorDescription":"identity provider does not advertise a device authorization endpoint"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer ctl.Close()

	path := filepath.Join(t.TempDir(), "cfg.yaml")
	_, _, err := runLoginCmd(t, "--server", ctl.URL, "--config", path)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "does not advertise a device authorization endpoint")
	assert.Contains(t, err.Error(), "unified-cli login --browser")
}

// A real outage on the relay keeps the generic error.
func TestLogin_RelayBadGatewayStaysGeneric(t *testing.T) {
	ctl := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/auth/oidc-config":
			_, _ = w.Write([]byte(`{"issuer":"https://idp.invalid","clientId":"web","deviceClientId":"cli","deviceRelay":true}`))
		case "/api/v1/auth/cli/device/start":
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`{"error":"server_error","errorDescription":"identity provider unavailable"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer ctl.Close()

	path := filepath.Join(t.TempDir(), "cfg.yaml")
	_, _, err := runLoginCmd(t, "--server", ctl.URL, "--config", path)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "--browser")
}

// An issuer that ends in "/" (Auth0) must not produce "//" in the discovery URL.
func TestDiscoverOIDCEndpoint_TrailingSlashIssuer(t *testing.T) {
	var gotPath string
	idp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		_, _ = w.Write([]byte(`{"device_authorization_endpoint":"https://idp/device","token_endpoint":"https://idp/token"}`))
	}))
	defer idp.Close()
	ep, err := discoverOIDCEndpoint(idp.URL + "/")
	require.NoError(t, err)
	assert.Equal(t, "/.well-known/openid-configuration", gotPath)
	assert.Equal(t, "https://idp/device", ep.DeviceAuthURL)
}
