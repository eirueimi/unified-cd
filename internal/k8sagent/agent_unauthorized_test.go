package k8sagent

import (
	"context"
	"fmt"
	"io"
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
					return
				}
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
		_, err := runDetached(context.Background(), f, "p", "job", agentlib.StepExec{Key: "k"}, []string{"x"}, io.Discard, io.Discard, stallTimings(c))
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
		_, err := runDetached(context.Background(), f, "p", "job", agentlib.StepExec{Key: "k"}, []string{"x"}, io.Discard, io.Discard, tm)
		require.Error(t, err)
		assert.True(t, isIdentityRevoked(err), "err = %v", err)
		assert.Empty(t, c.nap)
	})
	t.Run("start", func(t *testing.T) {
		f := &detachedFake{start: func([]string, io.Writer, io.Writer) (int, error) { return -1, revoked }}
		_, err := runDetached(context.Background(), f, "p", "job", agentlib.StepExec{Key: "k"}, []string{"x"}, io.Discard, io.Discard, fastTimings)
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
