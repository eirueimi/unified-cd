package k8sagent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	agentlib "github.com/eirueimi/unified-cd/internal/agent"
)

// apiServerAnswering is a fake API server that answers every request with
// code and a Kubernetes Status body, as the real API server does for a token
// it no longer accepts (401) or a request it forbids (403).
func apiServerAnswering(t *testing.T, code int, reason string) *rest.Config {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_, _ = w.Write([]byte(`{"kind":"Status","apiVersion":"v1","metadata":{},"status":"Failure","message":"` + reason + `","reason":"` + reason + `","code":` + strconv.Itoa(code) + `}`))
	}))
	t.Cleanup(srv.Close)
	return &rest.Config{Host: srv.URL, BearerToken: "revoked-token"}
}

func realExecutor(t *testing.T, cfg *rest.Config) *Executor {
	t.Helper()
	cs, err := kubernetes.NewForConfig(cfg)
	require.NoError(t, err)
	return NewExecutor(cs, cfg, "ci")
}

// The real exec path (SPDY upgrade) does not return a StatusError for a 401:
// the upgrade fails with a plain "unable to upgrade connection: Unauthorized".
// That is exactly what an agent whose pod was force-deleted gets when it starts
// a step, so it must still be recognised as a revoked identity.
func TestExecutor_RevokedTokenExecIsIdentityRevoked(t *testing.T) {
	ex := realExecutor(t, apiServerAnswering(t, http.StatusUnauthorized, "Unauthorized"))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := ex.execArgv(ctx, "p", "job", []string{"true"}, io.Discard, io.Discard)
	require.Error(t, err)
	assert.True(t, isIdentityRevoked(err), "a 401 on the exec upgrade is a revoked identity; err = %v", err)
}

// A 403 on the exec upgrade is a permission problem of the run (RBAC), not
// agent loss: it must not be taken for a revoked identity.
func TestExecutor_ForbiddenExecIsNotIdentityRevoked(t *testing.T) {
	ex := realExecutor(t, apiServerAnswering(t, http.StatusForbidden, "Forbidden"))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := ex.execArgv(ctx, "p", "job", []string{"true"}, io.Discard, io.Discard)
	require.Error(t, err)
	assert.False(t, isIdentityRevoked(err), "err = %v", err)
}

// The scenario of the durable-runs e2e (g): an agent whose pod was just
// force-deleted (its token is revoked) starts the next step of a durable run,
// for example right after an approval. With the real executor the step's
// detached start fails with the SPDY upgrade's 401. The run must be left for
// takeover, not reported Failed; a non-durable run fails as before.
func TestExecuteRun_RealExecRevokedTokenLeavesDurableRun(t *testing.T) {
	prevInitial, prevMax := agentlib.RetryInitialWait, agentlib.RetryMaxWait
	agentlib.RetryInitialWait, agentlib.RetryMaxWait = time.Millisecond, 5*time.Millisecond
	t.Cleanup(func() { agentlib.RetryInitialWait, agentlib.RetryMaxWait = prevInitial, prevMax })

	for _, durable := range []bool{true, false} {
		name := "non-durable"
		if durable {
			name = "durable"
		}
		t.Run(name, func(t *testing.T) {
			agentID, runID := "k8s-unauth-real", "run-unauth-real"
			s := newDurableServer(t, agentID, runID)
			pm := &fakePM{}
			a := &K8sAgent{
				cfg:    Config{AgentID: agentID, Namespace: "ci", PodImage: "img", ShimImage: "shim", AgentName: "agent-a"},
				client: s.client, pm: pm, exec: realExecutor(t, apiServerAnswering(t, http.StatusUnauthorized, "Unauthorized")),
				podBindings: newPodBindingSet(),
			}
			c := durableClaim(runID)
			c.Durable = durable

			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			a.executeRun(ctx, c)

			s.mu.Lock()
			finished := statusStrings(s.finished)
			s.mu.Unlock()
			pm.mu.Lock()
			deleted := append([]string(nil), pm.deleted...)
			pm.mu.Unlock()

			if durable {
				assert.Empty(t, finished, "a durable run is left for its successor: no finish is reported")
				assert.Empty(t, deleted, "the pod is kept for the successor")
				keys := s.keys()
				assert.Contains(t, keys, "main/s0/a1", "the 401 came from the step attempt's exec, not an earlier call")
				assert.NotContains(t, keys, "main/s0/a1#r", "no attempt result records the 401 as the step's outcome")
				assert.NotContains(t, keys, "main/s0/report#r", "no step verdict is recorded")
				assert.True(t, a.identityRevoked.Load(), "the agent notes that its identity is revoked")
				return
			}
			assert.False(t, a.identityRevoked.Load())
			require.Equal(t, []string{"Failed"}, finished, "a non-durable run fails as before")
		})
	}
}

// An exec that fails in a shape not recognised as a revoked identity (a stream
// broken while the agent's own pod is torn down, say) is followed by one pod
// lookup in explainPodLoss. When that lookup answers Unauthorized, the agent's
// identity is revoked and the exec failure is agent loss: a durable run is
// left for takeover. Without a journal the error is returned as before.
func TestK8sBackend_ExplainPodLoss_RevokedLookupLeavesDurableRun(t *testing.T) {
	for _, durable := range []bool{true, false} {
		pm := &fakePM{getErr: unauthorized("get pod")}
		a := &K8sAgent{cfg: Config{Namespace: "ci"}, pm: pm}
		b := newK8sBackend(a, "run-1", "job", "pod-default", "/workspace", nil, metav1.Time{})
		if durable {
			b.journal = agentlib.NewJournal(agentlib.NewClientJournalTransport(agentlib.NewClient("http://127.0.0.1:1", "tok"), "a"), "run-1", 0, nil, nil, context.Background())
		}
		execErr := errors.New("start detached step: error dialing backend: connection reset by peer")
		err := b.explainPodLoss(context.Background(), "pod-default", execErr)
		require.ErrorIs(t, err, execErr, "durable=%v: the exec error is returned unchanged", durable)
		assert.Equal(t, durable, b.journal.Stopped(), "durable=%v: the journal stops only for a durable run", durable)
		assert.Equal(t, durable, a.identityRevoked.Load(), "durable=%v", durable)
	}
}

// spoofedPhrase is the exact text of the SPDY upgrade's 401. A step controls
// files under /.ucd/steps/<key> (pid, exit) and the shim echoes their content
// on stderr, so this text can reach an error built from shim output. Only the
// executor's own transport error may count as a revoked identity.
const spoofedPhrase = "unable to upgrade connection: Unauthorized"

// spoofExecer answers the detached-step protocol with shim failures whose
// stderr carries spoofedPhrase, as a step that wrote it into its pid file
// would cause.
type spoofExecer struct {
	startFails bool
	statuses   int
}

func (s *spoofExecer) execArgv(_ context.Context, _, _ string, argv []string, _, stderr io.Writer) (int, error) {
	switch argv[1] {
	case "exec-detached":
		if s.startFails {
			_, _ = io.WriteString(stderr, spoofedPhrase)
			return 1, nil
		}
		return 0, nil
	case "status":
		s.statuses++
		_, _ = io.WriteString(stderr, `parse /.ucd/steps/k/pid: strconv.Atoi: parsing "`+spoofedPhrase+`": invalid syntax`)
		return 1, nil
	}
	return 1, errors.New("unexpected " + argv[1])
}

func TestIsIdentityRevoked_PlainTextIsNotRevoked(t *testing.T) {
	assert.False(t, isIdentityRevoked(errors.New(spoofedPhrase)), "text alone never counts")
	assert.False(t, isIdentityRevoked(fmt.Errorf("ucd-sh status exited 1: %s", spoofedPhrase)))
}

// Step-controlled text with the 401 phrase on the shim's stderr must not end
// the step as agent loss, neither on the start nor while waiting for it.
func TestRunDetached_SpoofedUnauthorizedTextIsNotRevoked(t *testing.T) {
	t.Run("start", func(t *testing.T) {
		_, err := runDetached(context.Background(), &spoofExecer{startFails: true}, "p", "job", agentlib.StepExec{Key: testExecKey}, []string{"x"}, io.Discard, io.Discard, fastTimings)
		require.Error(t, err)
		assert.Contains(t, err.Error(), spoofedPhrase, "the shim text is still reported")
		assert.False(t, isIdentityRevoked(err), "err = %v", err)
	})
	t.Run("status", func(t *testing.T) {
		c := &fakeClock{}
		ex := &spoofExecer{}
		_, err := runDetached(context.Background(), ex, "p", "job", agentlib.StepExec{Key: testExecKey}, []string{"x"}, io.Discard, io.Discard, stallTimings(c))
		require.Error(t, err)
		assert.False(t, isIdentityRevoked(err), "err = %v", err)
		assert.NotEmpty(t, c.nap, "a status failure is retried for the stall budget, not ended at once")
		assert.Greater(t, ex.statuses, 1)
	})
	t.Run("explainPodLoss", func(t *testing.T) {
		pm := &fakePM{}
		a := &K8sAgent{cfg: Config{Namespace: "ci"}, pm: pm}
		b := newK8sBackend(a, "run-1", "job", "pod-default", "/workspace", nil, metav1.Time{})
		b.journal = agentlib.NewJournal(agentlib.NewClientJournalTransport(agentlib.NewClient("http://127.0.0.1:1", "tok"), "a"), "run-1", 0, nil, nil, context.Background())
		_ = b.explainPodLoss(context.Background(), "pod-default", fmt.Errorf("start detached step: ucd-sh exec-detached exited 1: %s", spoofedPhrase))
		assert.False(t, b.journal.Stopped(), "a durable run is not left because of step-controlled text")
		assert.False(t, a.identityRevoked.Load())
	})
}
