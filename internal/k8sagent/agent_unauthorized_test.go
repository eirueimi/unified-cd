package k8sagent

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	agentlib "github.com/eirueimi/unified-cd/internal/agent"
	"github.com/eirueimi/unified-cd/internal/api"
	"github.com/eirueimi/unified-cd/internal/dsl"
)

// An Unauthorized reply from the API server means the agent's own pod was
// deleted (its bound service account token is revoked first). On a durable run
// that is agent loss: the run is left for takeover with nothing reported and no
// pod torn down. On a non-durable run it fails the run as before.

func unauthorized(what string) error {
	return fmt.Errorf("%s: %w", what, apierrors.NewUnauthorized("agent token revoked"))
}

// unauthorizedExec fails every exec with Unauthorized, as the exec upgrade of a
// revoked agent does.
type unauthorizedExec struct{}

func (unauthorizedExec) ExecStep(context.Context, string, string, string, []string, []string, io.Writer, io.Writer) (int, error) {
	return -1, unauthorized("exec")
}
func (unauthorizedExec) ExecStepArgv(context.Context, string, string, []string, io.Writer, io.Writer) (int, error) {
	return -1, unauthorized("exec")
}

func TestExecuteRun_Unauthorized(t *testing.T) {
	prevInitial, prevMax := agentlib.RetryInitialWait, agentlib.RetryMaxWait
	agentlib.RetryInitialWait, agentlib.RetryMaxWait = time.Millisecond, 5*time.Millisecond
	t.Cleanup(func() { agentlib.RetryInitialWait, agentlib.RetryMaxWait = prevInitial, prevMax })

	poolTemplate := &dsl.JobPodTemplate{Reuse: true, Spec: map[string]any{
		"containers": []any{map[string]any{"name": "job", "image": "img"}},
	}}

	cases := []struct {
		name string
		// build returns the agent under test, given the shared controller client.
		build func(t *testing.T, a *K8sAgent, pm *fakePM)
		reuse bool
	}{
		{"pod wait (awaitPodRunning)", func(_ *testing.T, _ *K8sAgent, pm *fakePM) { pm.waitErr = unauthorized("failed to get Pod x") }, false},
		{"claim pod create (createClaimPod)", func(_ *testing.T, _ *K8sAgent, pm *fakePM) { pm.createErr = unauthorized("create") }, false},
		{"pool claim (ClaimPod)", func(_ *testing.T, a *K8sAgent, _ *fakePM) {
			kube := fake.NewSimpleClientset()
			kube.PrependReactor("create", "pods", func(clienttesting.Action) (bool, runtime.Object, error) {
				return true, nil, apierrors.NewUnauthorized("agent token revoked")
			})
			a.pool = NewPodPool(kube, "ci", NewPodManager(kube, "ci", "img"))
		}, true},
		{"workspace clear (clearWorkspaceIfRequested)", func(_ *testing.T, a *K8sAgent, _ *fakePM) {
			kube := fake.NewSimpleClientset()
			a.pool = NewPodPool(kube, "ci", NewPodManager(kube, "ci", "img"))
			a.exec = unauthorizedExec{}
		}, true},
		{"step exec", func(_ *testing.T, a *K8sAgent, _ *fakePM) { a.exec = unauthorizedExec{} }, false},
	}

	for _, tc := range cases {
		for _, durable := range []bool{true, false} {
			name := tc.name + "/non-durable"
			if durable {
				name = tc.name + "/durable"
			}
			t.Run(name, func(t *testing.T) {
				agentID, runID := "k8s-unauth", "run-unauth"
				s := newDurableServer(t, agentID, runID)
				pm := &fakePM{}
				a := &K8sAgent{
					cfg:    Config{AgentID: agentID, Namespace: "ci", PodImage: "img", ShimImage: "shim", AgentName: "agent-a"},
					client: s.client, pm: pm, exec: &fakeExec{}, podBindings: newPodBindingSet(),
				}
				tc.build(t, a, pm)
				c := durableClaim(runID)
				c.Durable = durable
				if tc.reuse {
					c.PodTemplate = poolTemplate
				}

				ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
				defer cancel()
				a.executeRun(ctx, c)

				s.mu.Lock()
				finished := append([]string(nil), statusStrings(s.finished)...)
				s.mu.Unlock()
				pm.mu.Lock()
				deleted := append([]string(nil), pm.deleted...)
				pm.mu.Unlock()

				if durable {
					assert.Empty(t, finished, "a durable run is left for its successor: no finish is reported")
					assert.Empty(t, deleted, "the pod is kept for the successor")
					// No result row records the 401 as the outcome of a
					// journaled effect (the workspace clear in particular):
					// the successor must run it again, not replay a failure.
					for _, k := range s.keys() {
						assert.NotEqual(t, "run/workspace-cleared#r", k, "a revoked clear must not be journaled as the clear's result")
					}
					assert.True(t, a.identityRevoked.Load(), "the agent notes that its identity is revoked")
					return
				}
				assert.False(t, a.identityRevoked.Load(), "a non-durable run's 401 is handled as before")
				require.Equal(t, []string{"Failed"}, finished, "a non-durable run fails as before")
			})
		}
	}
}

func statusStrings[T ~string](in []T) []string {
	out := make([]string, 0, len(in))
	for _, s := range in {
		out = append(out, string(s))
	}
	return out
}

// follow, status and podLost answering Unauthorized end the detached step at
// once (no ten minute stall budget), and the error is still recognisable.
func TestRunDetached_UnauthorizedEndsAtOnce(t *testing.T) {
	revoked := apierrors.NewUnauthorized("agent token revoked")
	t.Run("follow", func(t *testing.T) {
		f := &detachedFake{follow: func(context.Context, int, []string, io.Writer, io.Writer) (int, error) { return -1, revoked }}
		c := &fakeClock{}
		_, err := runDetached(context.Background(), f, "p", "job", agentlib.StepExec{Key: testExecKey}, []string{"x"}, io.Discard, io.Discard, stallTimings(c))
		require.Error(t, err)
		assert.True(t, isIdentityRevoked(err), "err = %v", err)
		assert.Empty(t, c.nap, "no backoff before giving up")
	})
	t.Run("podLost", func(t *testing.T) {
		f := &detachedFake{follow: func(context.Context, int, []string, io.Writer, io.Writer) (int, error) {
			return 1, fmt.Errorf("stream broke")
		}}
		c := &fakeClock{}
		tm := stallTimings(c)
		tm.podLost = func(context.Context) (bool, error) { return false, revoked }
		_, err := runDetached(context.Background(), f, "p", "job", agentlib.StepExec{Key: testExecKey}, []string{"x"}, io.Discard, io.Discard, tm)
		require.Error(t, err)
		assert.True(t, isIdentityRevoked(err), "err = %v", err)
		assert.Empty(t, c.nap)
	})
	t.Run("start", func(t *testing.T) {
		f := &detachedFake{start: func([]string, io.Writer, io.Writer) (int, error) { return -1, revoked }}
		_, err := runDetached(context.Background(), f, "p", "job", agentlib.StepExec{Key: testExecKey}, []string{"x"}, io.Discard, io.Discard, fastTimings)
		require.Error(t, err)
		assert.True(t, isIdentityRevoked(err), "err = %v", err)
	})
}

func TestIsIdentityRevoked(t *testing.T) {
	assert.False(t, isIdentityRevoked(nil))
	assert.False(t, isIdentityRevoked(fmt.Errorf("connection refused")))
	assert.False(t, isIdentityRevoked(apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "p", fmt.Errorf("no"))))
	assert.True(t, isIdentityRevoked(apierrors.NewUnauthorized("x")))
	assert.True(t, isIdentityRevoked(fmt.Errorf("wrapped: %w", apierrors.NewUnauthorized("x"))))
}

// Creating a scope pod with revoked credentials ends the attempt without a
// verdict on a durable run (the journal stops); on a run without a journal the
// error is returned as before.
func TestK8sBackend_EnsureScope_Unauthorized(t *testing.T) {
	step := api.ClaimStep{ScopeID: "scope:build", ScopeImage: "golang:1.22"}
	for _, durable := range []bool{true, false} {
		pm := &fakePM{createErr: unauthorized("create scope pod")}
		a := &K8sAgent{cfg: Config{Namespace: "default"}, pm: pm}
		b := newK8sBackend(a, "run-1", "job", "pod-default", "/workspace", nil, metav1.Time{})
		if durable {
			b.journal = agentlib.NewJournal(agentlib.NewClientJournalTransport(agentlib.NewClient("http://127.0.0.1:1", "tok"), "a"), "run-1", 0, nil, nil, context.Background())
		}
		_, err := b.EnsureScope(context.Background(), step, nil)
		require.Error(t, err)
		assert.Equal(t, durable, b.journal.Stopped(), "durable=%v: the journal stops only for a durable run", durable)
	}
}

// The cache and artifact sidecar execs follow the same rule as step execs: a
// durable run is left for takeover; without a journal the outcome is what it
// always was (a cache miss only warns, a failed upload fails the run).
func TestExecuteRun_UnauthorizedSidecarExec(t *testing.T) {
	prevInitial, prevMax := agentlib.RetryInitialWait, agentlib.RetryMaxWait
	agentlib.RetryInitialWait, agentlib.RetryMaxWait = time.Millisecond, 5*time.Millisecond
	t.Cleanup(func() { agentlib.RetryInitialWait, agentlib.RetryMaxWait = prevInitial, prevMax })

	cases := []struct {
		name           string
		step           api.ClaimStep
		wantNonDurable string
	}{
		{"cache restore", api.ClaimStep{Index: 0, StageIndex: 0, Name: "deps", Cache: &dsl.CacheStep{Key: "go-mod", Path: "vendor"}}, "Succeeded"},
		{"artifact upload", api.ClaimStep{Index: 0, StageIndex: 0, Name: "publish", UploadArtifact: &api.UploadArtifactStep{Name: "app", Path: "bin/app"}}, "Failed"},
		{"artifact download", api.ClaimStep{Index: 0, StageIndex: 0, Name: "fetch", DownloadArtifact: &api.DownloadArtifactStep{Name: "app", DestDir: "dl"}}, "Failed"},
	}
	for _, tc := range cases {
		for _, durable := range []bool{true, false} {
			name := tc.name + "/non-durable"
			if durable {
				name = tc.name + "/durable"
			}
			t.Run(name, func(t *testing.T) {
				agentID, runID := "k8s-unauth-sc", "run-unauth-sc"
				s := newDurableServer(t, agentID, runID)
				pm := &fakePM{}
				a := &K8sAgent{
					cfg:    Config{AgentID: agentID, Namespace: "ci", PodImage: "img", ShimImage: "shim", AgentName: "agent-a", SidecarImage: "sidecar"},
					client: s.client, pm: pm, exec: unauthorizedExec{}, podBindings: newPodBindingSet(),
				}
				c := durableClaim(runID)
				c.Durable = durable
				c.Stages = []api.ClaimStage{{Step: &tc.step}}

				ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
				defer cancel()
				a.executeRun(ctx, c)

				s.mu.Lock()
				finished := statusStrings(s.finished)
				s.mu.Unlock()
				pm.mu.Lock()
				deleted := append([]string(nil), pm.deleted...)
				pm.mu.Unlock()
				if durable {
					assert.Empty(t, finished, "a durable run is left for its successor")
					assert.Empty(t, deleted, "the pod is kept for the successor")
					return
				}
				require.Equal(t, []string{tc.wantNonDurable}, finished)
			})
		}
	}
}

// A run left for takeover must also disappear from the active-run list the
// agent reports on its heartbeat. The controller reconciles each heartbeat
// against the runs it believes this agent owns
// (internal/controller/api_agent.go, ListReconcilableRunIDsByAgent then
// orphanRun for every run missing from req.ActiveRunIDs), so a run that was
// left but is still listed would be stuck under a live agent, while one that is
// not listed is put up for takeover even if the agent survives (a false
// positive Unauthorized).
func TestClaimLoop_RevokedIdentityDropsRunFromHeartbeat(t *testing.T) {
	const agentID, runID = "k8s-unauth-hb", "run-unauth-hb"
	var claims atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/agents/"+agentID+"/claim", func(w http.ResponseWriter, r *http.Request) {
		drainRequestBody(r)
		if claims.Add(1) == 1 {
			orchestrateWriteJSON(w, durableClaim(runID))
			return
		}
		time.Sleep(50 * time.Millisecond)
		orchestrateWriteJSON(w, api.ClaimResponse{})
	})
	var finishes atomic.Int32
	mux.HandleFunc("POST /api/v1/agents/"+agentID+"/runs/"+runID+"/finish", func(w http.ResponseWriter, _ *http.Request) {
		finishes.Add(1)
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{}`)) })
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	activeRuns := agentlib.NewRunSet()
	exec := &listedExec{runID: runID, active: activeRuns}
	a := &K8sAgent{
		cfg:    Config{AgentID: agentID, Namespace: "ci", PodImage: "img", ShimImage: "shim", AgentName: "agent-a"},
		client: agentlib.NewClient(srv.URL, "tok"), pm: &fakePM{}, exec: exec, podBindings: newPodBindingSet(),
	}
	done := make(chan struct{})
	a.dispatch = func(ctx context.Context, c api.ClaimResponse) {
		a.executeRun(ctx, c)
		close(done)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var wg sync.WaitGroup
	go a.k8sClaimLoop(ctx, context.Background(), nil, nil, &wg, activeRuns, false)

	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("the run was not dispatched")
	}
	cancel()
	// The claim goroutine's deferred activeRuns.Remove runs after dispatch returns.
	require.Eventually(t, func() bool { return len(activeRuns.Snapshot()) == 0 }, 5*time.Second, 10*time.Millisecond,
		"the run is still in the active set after it was left for takeover")

	assert.True(t, exec.sawListed.Load(), "while it ran, the run was listed on the heartbeat")
	hb := a.buildHeartbeat(activeRuns.Snapshot)()
	require.NotNil(t, hb)
	assert.NotContains(t, hb.ActiveRunIDs, runID, "the next heartbeat must not list the run")
	assert.Zero(t, finishes.Load(), "the run was left, not finished")
}

// listedExec records whether the run was in the active set when the first exec
// ran, then fails with Unauthorized.
type listedExec struct {
	runID     string
	active    *agentlib.RunSet
	sawListed atomic.Bool
}

func (l *listedExec) record() {
	for _, id := range l.active.Snapshot() {
		if id == l.runID {
			l.sawListed.Store(true)
		}
	}
}
func (l *listedExec) ExecStep(context.Context, string, string, string, []string, []string, io.Writer, io.Writer) (int, error) {
	l.record()
	return -1, unauthorized("exec")
}
func (l *listedExec) ExecStepArgv(context.Context, string, string, []string, io.Writer, io.Writer) (int, error) {
	l.record()
	return -1, unauthorized("exec")
}

// Item C-I3 (b): an agent that took a run over and then loses its identity
// leaves the run for the next takeover instead of failing it, whether the 401
// comes from the pod lookup or from the journaled workspace clear.
func TestResumeRun_UnauthorizedLeavesRun(t *testing.T) {
	t.Run("pod lookup", func(t *testing.T) {
		s := newTakeoverServer(t)
		s.setJournal(t, durableClaim(resumeRunID), podReadyFor(resumeRunID))
		a := newTakeoverAgent(s, nil)
		a.pm = &fakePM{getErr: unauthorized("get pod")}
		a.exec = &fakeExec{}

		a.resumeRun(context.Background(), resumeRunID, 1)

		assert.Empty(t, s.status(resumeRunID), "no finish: the run is left for the next takeover")
		assert.NotContains(t, s.logText(), "could not look up the run's pod")
		assert.True(t, a.identityRevoked.Load())
	})
	t.Run("workspace clear", func(t *testing.T) {
		f := newRebindFixtureWith(t, wipeClaim(), "k8s-new", wipeRecord())
		f.a.exec = unauthorizedExec{}

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		f.a.resumeRun(ctx, resumeRunID, 1)

		assert.Empty(t, f.s.status(resumeRunID), "no finish: the run is left for the next takeover")
		f.s.mu.Lock()
		appended := append([]api.JournalEntry(nil), f.s.appended...)
		f.s.mu.Unlock()
		for _, e := range appended {
			assert.NotEqual(t, "run/workspace-cleared#r", e.Key, "a revoked clear must not be journaled as the clear's result")
		}
		assert.Contains(t, f.podNames(t), "ucd-run-"+resumeRunID[:16], "the pod is kept for the successor")
		assert.True(t, f.a.identityRevoked.Load())
	})
}

// Item C-I3 (c): the first sign that the agent's own identity is revoked stops
// its claims and orphan polls, and Run returns an error (the process exits
// non-zero and Kubernetes restarts it with a fresh token) once its runs are
// left, instead of looping claim, leave, takeover while it is alive.
func TestRun_IdentityRevokedStopsClaimingAndExits(t *testing.T) {
	s := newTakeoverServer(t)
	dur := true
	a := NewK8sAgent(Config{AgentID: "k8s:c:ns:rev", AgentName: "ci", Namespace: "ns", MaxConcurrent: 2, MaxDetachedConcurrent: -1, DurableRuns: &dur},
		s.client(), nil, nil, nil)
	a.pm = &fakePM{}
	cs := fake.NewSimpleClientset()
	a.pool = NewPodPool(cs, "ns", NewPodManager(cs, "ns", "img"))
	a.kube = cs
	a.podBindings = newPodBindingSet()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()
	require.Eventually(t, func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return len(s.order) > 0
	}, 10*time.Second, 10*time.Millisecond)

	a.noteIdentityRevoked()
	var err error
	select {
	case err = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return after the identity was revoked")
	}
	require.ErrorIs(t, err, ErrIdentityRevoked)
	assert.NoError(t, ctx.Err(), "the agent stopped on its own, not because it was asked to")

	s.mu.Lock()
	n := len(s.order)
	s.mu.Unlock()
	time.Sleep(300 * time.Millisecond)
	s.mu.Lock()
	defer s.mu.Unlock()
	assert.Equal(t, n, len(s.order), "no claim or orphan poll after Run returned")
}
