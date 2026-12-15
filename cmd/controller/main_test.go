package main

import (
	"context"
	"flag"
	"io"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eirueimi/unified-cd/internal/agent"
	"github.com/eirueimi/unified-cd/internal/config"
	"github.com/eirueimi/unified-cd/internal/controller"
	"github.com/eirueimi/unified-cd/internal/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/rest"
)

func TestConfigureKubernetesEnrollmentClientAppliesBoundedTimeout(t *testing.T) {
	kubeConfig := &rest.Config{Timeout: time.Minute}
	configureKubernetesEnrollmentClient(kubeConfig)
	assert.Equal(t, controller.KubernetesEnrollmentRequestTimeout, kubeConfig.Timeout)
}

func TestBuildKubernetesEnrollmentConfigUsesInClusterIdentityWhenUnspecified(t *testing.T) {
	original := inClusterKubernetesConfig
	inClusterKubernetesConfig = func() (*rest.Config, error) { return &rest.Config{Host: "https://kubernetes.default.svc"}, nil }
	t.Cleanup(func() { inClusterKubernetesConfig = original })

	got, err := buildKubernetesEnrollmentConfig("")
	require.NoError(t, err)
	assert.Equal(t, "https://kubernetes.default.svc", got.Host)
}

type policyBootstrapStore struct{ policies []store.AgentEnrollmentPolicy }

func (s *policyBootstrapStore) UpsertAgentEnrollmentPolicy(_ context.Context, policy store.AgentEnrollmentPolicy) (*store.AgentEnrollmentPolicy, error) {
	s.policies = append(s.policies, policy)
	return &policy, nil
}

func TestBootstrapKubernetesEnrollmentPoliciesUpsertsEnabledPolicyBeforeServing(t *testing.T) {
	st := &policyBootstrapStore{}
	auth := &config.ControllerAgentAuthConfig{KubernetesEnrollmentPolicies: []config.ControllerKubernetesEnrollmentPolicyConfig{{
		Name: "unified-cd-k8s-agents", Cluster: "in-cluster", Namespaces: []string{"unified-cd"}, ServiceAccounts: []string{"unified-cd-k8s-agent"},
		AllowedLabels: []string{"kind:kubernetes"}, RequiredLabels: []string{"kind:kubernetes"}, AccessTokenTTL: "1h", Enabled: true,
	}}}

	require.NoError(t, bootstrapKubernetesEnrollmentPolicies(t.Context(), st, auth))
	require.Len(t, st.policies, 1)
	assert.Equal(t, "unified-cd-k8s-agents", st.policies[0].Name)
	assert.True(t, st.policies[0].Enabled)
	assert.Equal(t, []string{"kind:kubernetes"}, st.policies[0].RequiredLabels)
	// Capabilities are auto-detected/self-reported at register time, never
	// seeded from the enrollment policy.
	assert.Empty(t, st.policies[0].AuthorizedCapabilities)
}

// TestEnvIntOr covers the malformed-value warning path added for review
// finding M10: envIntOr runs at flag-registration time, before the slog
// default logger exists, so it can't log directly — it writes a message into
// the caller-supplied *string instead, for the caller to log once the logger
// is ready.
func TestEnvIntOr(t *testing.T) {
	t.Run("unset falls back to default with no warning", func(t *testing.T) {
		t.Setenv("UNIFIED_TEST_ENVINTOR", "")
		var warning string
		got := envIntOr("UNIFIED_TEST_ENVINTOR", 64, &warning)
		assert.Equal(t, 64, got)
		assert.Empty(t, warning)
	})

	t.Run("valid value parses with no warning", func(t *testing.T) {
		t.Setenv("UNIFIED_TEST_ENVINTOR", "128")
		var warning string
		got := envIntOr("UNIFIED_TEST_ENVINTOR", 64, &warning)
		assert.Equal(t, 128, got)
		assert.Empty(t, warning)
	})

	t.Run("malformed value falls back to default and records a warning", func(t *testing.T) {
		t.Setenv("UNIFIED_TEST_ENVINTOR", "not-a-number")
		var warning string
		got := envIntOr("UNIFIED_TEST_ENVINTOR", 64, &warning)
		assert.Equal(t, 64, got, "malformed value should fall back to default")
		assert.NotEmpty(t, warning, "malformed value should record a warning message")
		assert.Contains(t, warning, "UNIFIED_TEST_ENVINTOR")
		assert.Contains(t, warning, "not-a-number")
	})

	t.Run("nil warning pointer is safe", func(t *testing.T) {
		t.Setenv("UNIFIED_TEST_ENVINTOR", "not-a-number")
		got := envIntOr("UNIFIED_TEST_ENVINTOR", 64, nil)
		assert.Equal(t, 64, got)
	})
}

func TestPostgresPoolConfigFromEnv(t *testing.T) {
	const (
		apiEnv        = "UNIFIED_DB_API_MAX_CONNS"
		backgroundEnv = "UNIFIED_DB_BACKGROUND_MAX_CONNS"
		lockEnv       = "UNIFIED_DB_LOCK_MAX_CONNS"
		listenEnv     = "UNIFIED_DB_LISTEN_MAX_CONNS"
	)
	clear := func(t *testing.T) {
		t.Helper()
		for _, name := range []string{apiEnv, backgroundEnv, lockEnv, listenEnv} {
			t.Setenv(name, "")
		}
	}

	t.Run("defaults", func(t *testing.T) {
		clear(t)

		got, warnings := postgresPoolConfigFromEnv()

		assert.Equal(t, store.DefaultPostgresPoolConfig(), got)
		assert.Empty(t, warnings)
	})

	t.Run("positive overrides", func(t *testing.T) {
		clear(t)
		t.Setenv(apiEnv, "256")
		t.Setenv(backgroundEnv, "64")
		t.Setenv(lockEnv, "24")
		t.Setenv(listenEnv, "512")

		got, warnings := postgresPoolConfigFromEnv()

		assert.Equal(t, store.PostgresPoolConfig{
			APIMaxConns:        256,
			BackgroundMaxConns: 64,
			LockMaxConns:       24,
			ListenMaxConns:     512,
		}, got)
		assert.Empty(t, warnings)
	})

	for _, tc := range []struct {
		name  string
		env   string
		value string
	}{
		{name: "malformed", env: apiEnv, value: "many"},
		{name: "zero", env: backgroundEnv, value: "0"},
		{name: "negative", env: lockEnv, value: "-1"},
		{name: "overflow", env: listenEnv, value: "2147483648"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clear(t)
			t.Setenv(tc.env, tc.value)

			got, warnings := postgresPoolConfigFromEnv()

			assert.Equal(t, store.DefaultPostgresPoolConfig(), got)
			require.Len(t, warnings, 1)
			assert.Contains(t, warnings[0], tc.env)
			assert.Contains(t, warnings[0], tc.value)
		})
	}
}

func TestQueuedRunGraceDefault(t *testing.T) {
	t.Setenv("UNIFIED_QUEUED_RUN_GRACE", "")
	assert.Equal(t, 5*time.Minute, queuedRunGraceDefault())

	t.Setenv("UNIFIED_QUEUED_RUN_GRACE", "20m")
	assert.Equal(t, 20*time.Minute, queuedRunGraceDefault())

	t.Setenv("UNIFIED_QUEUED_RUN_GRACE", "bogus")
	assert.Equal(t, 5*time.Minute, queuedRunGraceDefault())

	t.Setenv("UNIFIED_QUEUED_RUN_GRACE", "-1m")
	assert.Equal(t, 5*time.Minute, queuedRunGraceDefault())
}

func TestGitResolveDeadlineDefault(t *testing.T) {
	t.Setenv("UNIFIED_GIT_RESOLVE_DEADLINE", "")
	assert.Equal(t, time.Hour, gitResolveDeadlineDefault(), "unset falls back to default")

	t.Setenv("UNIFIED_GIT_RESOLVE_DEADLINE", "2h")
	assert.Equal(t, 2*time.Hour, gitResolveDeadlineDefault())

	t.Setenv("UNIFIED_GIT_RESOLVE_DEADLINE", "bogus")
	assert.Equal(t, time.Hour, gitResolveDeadlineDefault(), "invalid value falls back to default")

	t.Setenv("UNIFIED_GIT_RESOLVE_DEADLINE", "-1m")
	assert.Equal(t, time.Hour, gitResolveDeadlineDefault(), "negative value falls back to default")

	t.Setenv("UNIFIED_GIT_RESOLVE_DEADLINE", "0")
	assert.Equal(t, time.Hour, gitResolveDeadlineDefault(), "0 must NOT disable the deadline — it falls back to default")
}

// TestServeUntilShutdown_WaitsForInFlightRequest proves the stop sequence
// does not return (so main does not exit and run its deferred closers) until
// an in-flight slow request has completed with a full response.
func TestServeUntilShutdown_WaitsForInFlightRequest(t *testing.T) {
	const handlerDelay = 500 * time.Millisecond

	started := make(chan struct{})
	var handlerDone atomic.Bool
	mux := http.NewServeMux()
	mux.HandleFunc("/slow", func(w http.ResponseWriter, r *http.Request) {
		close(started)
		time.Sleep(handlerDelay)
		handlerDone.Store(true)
		_, _ = w.Write([]byte("done"))
	})
	httpSrv := &http.Server{Handler: mux}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var drained atomic.Bool
	returned := make(chan error, 1)
	go func() {
		returned <- serveUntilShutdown(ctx, httpSrv, ln, func() { drained.Store(true) }, 50*time.Millisecond, 5*time.Second)
	}()

	type result struct {
		body string
		code int
		err  error
	}
	resCh := make(chan result, 1)
	go func() {
		resp, err := http.Get("http://" + ln.Addr().String() + "/slow")
		if err != nil {
			resCh <- result{err: err}
			return
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		resCh <- result{body: string(b), code: resp.StatusCode, err: err}
	}()

	<-started
	cancel() // simulate SIGTERM while the request is in flight

	if err := <-returned; err != nil {
		t.Fatalf("serveUntilShutdown: %v", err)
	}
	if !handlerDone.Load() {
		t.Fatal("serveUntilShutdown returned before the in-flight handler finished")
	}
	if !drained.Load() {
		t.Fatal("onDrain was not called")
	}
	res := <-resCh
	if res.err != nil || res.code != http.StatusOK || res.body != "done" {
		t.Fatalf("in-flight request got code=%d body=%q err=%v, want 200 \"done\"", res.code, res.body, res.err)
	}
}

// TestServeUntilShutdown_ForcesCloseAfterTimeout checks a handler that
// outlives the shutdown timeout does not hang the stop sequence.
func TestServeUntilShutdown_ForcesCloseAfterTimeout(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	mux := http.NewServeMux()
	mux.HandleFunc("/stuck", func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
	})
	httpSrv := &http.Server{Handler: mux}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	returned := make(chan error, 1)
	go func() {
		returned <- serveUntilShutdown(ctx, httpSrv, ln, nil, 0, 100*time.Millisecond)
	}()
	go func() { _, _ = http.Get("http://" + ln.Addr().String() + "/stuck") }()
	<-started
	cancel()
	select {
	case err := <-returned:
		if err != nil {
			t.Fatalf("serveUntilShutdown: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("serveUntilShutdown hung past the shutdown timeout")
	}
}

func TestTakeoverTimeoutFlagDefault(t *testing.T) {
	parse := func(args ...string) time.Duration {
		fs := flag.NewFlagSet("test", flag.ContinueOnError)
		sf := registerServerFlags(fs, &config.ControllerConfig{}, "")
		require.NoError(t, fs.Parse(args))
		return *sf.takeoverTimeout
	}
	t.Setenv("UNIFIED_TAKEOVER_TIMEOUT", "")
	assert.Equal(t, 10*time.Minute, parse())
	assert.Equal(t, 2*time.Minute, parse("--takeover-timeout=2m"))

	t.Setenv("UNIFIED_TAKEOVER_TIMEOUT", "3m")
	assert.Equal(t, 3*time.Minute, parse())

	t.Setenv("UNIFIED_TAKEOVER_TIMEOUT", "bogus")
	assert.Equal(t, 10*time.Minute, parse())
}

func TestEnvDurationOr(t *testing.T) {
	t.Setenv("UNIFIED_TEST_ENVDUR", "")
	var warning string
	assert.Equal(t, time.Minute, envDurationOr("UNIFIED_TEST_ENVDUR", time.Minute, &warning))
	assert.Empty(t, warning)

	t.Setenv("UNIFIED_TEST_ENVDUR", "90s")
	assert.Equal(t, 90*time.Second, envDurationOr("UNIFIED_TEST_ENVDUR", time.Minute, &warning))
	assert.Empty(t, warning)

	t.Setenv("UNIFIED_TEST_ENVDUR", "nope")
	assert.Equal(t, time.Minute, envDurationOr("UNIFIED_TEST_ENVDUR", time.Minute, &warning))
	assert.Contains(t, warning, "UNIFIED_TEST_ENVDUR")
	assert.Equal(t, time.Minute, envDurationOr("UNIFIED_TEST_ENVDUR", time.Minute, nil))
}

func TestReaperTimingFlagsAndEnv(t *testing.T) {
	parse := func(args ...string) *serverFlags {
		fs := flag.NewFlagSet("test", flag.ContinueOnError)
		sf := registerServerFlags(fs, &config.ControllerConfig{}, "")
		require.NoError(t, fs.Parse(args))
		return sf
	}
	t.Setenv("UNIFIED_AGENT_STALE_AFTER", "")
	t.Setenv("UNIFIED_REAPER_INTERVAL", "")
	sf := parse()
	assert.Equal(t, 90*time.Second, *sf.agentStaleAfter)
	assert.Equal(t, 30*time.Second, *sf.reaperInterval)

	sf = parse("--agent-stale-after=45s", "--reaper-interval=3s")
	assert.Equal(t, 45*time.Second, *sf.agentStaleAfter)
	assert.Equal(t, 3*time.Second, *sf.reaperInterval)

	t.Setenv("UNIFIED_AGENT_STALE_AFTER", "30s")
	t.Setenv("UNIFIED_REAPER_INTERVAL", "5s")
	sf = parse()
	assert.Equal(t, 30*time.Second, *sf.agentStaleAfter)
	assert.Equal(t, 5*time.Second, *sf.reaperInterval)
	assert.Empty(t, sf.agentStaleAfterEnvWarning)
	assert.Empty(t, sf.reaperIntervalEnvWarning)

	t.Setenv("UNIFIED_AGENT_STALE_AFTER", "bogus")
	t.Setenv("UNIFIED_REAPER_INTERVAL", "-1s")
	sf = parse()
	assert.Equal(t, 90*time.Second, *sf.agentStaleAfter)
	assert.Equal(t, 30*time.Second, *sf.reaperInterval)
	assert.Contains(t, sf.agentStaleAfterEnvWarning, "UNIFIED_AGENT_STALE_AFTER")
	assert.Contains(t, sf.reaperIntervalEnvWarning, "UNIFIED_REAPER_INTERVAL")
}

func TestValidateReaperTimings(t *testing.T) {
	assert.Equal(t, agent.DefaultHeartbeatInterval, agentHeartbeatInterval)
	assert.NoError(t, validateReaperTimings(90*time.Second, 30*time.Second))
	assert.NoError(t, validateReaperTimings(30*time.Second, 5*time.Second))
	assert.NoError(t, validateReaperTimings(30*time.Second, 30*time.Second))
	assert.ErrorContains(t, validateReaperTimings(29*time.Second, 5*time.Second), "--agent-stale-after")
	assert.ErrorContains(t, validateReaperTimings(10*time.Second, 5*time.Second), "heartbeat")
	assert.ErrorContains(t, validateReaperTimings(90*time.Second, 0), "positive")
	assert.ErrorContains(t, validateReaperTimings(90*time.Second, 91*time.Second), "must not exceed")
}
