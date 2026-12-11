//go:build k8s

package k8sagent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	agentlib "github.com/eirueimi/unified-cd/internal/agent"
	"github.com/eirueimi/unified-cd/internal/agentauth"
	"github.com/eirueimi/unified-cd/internal/api"
	"github.com/eirueimi/unified-cd/internal/authz"
	"github.com/eirueimi/unified-cd/internal/controller"
	"github.com/eirueimi/unified-cd/internal/store"
	"github.com/eirueimi/unified-cd/internal/store/storetest"
)

// This file is the kind-cluster test harness for takeover: a real controller
// over a test Postgres, a real cluster, and two in-process k8s agents of one
// takeover group. A test starts agent A, lets it run a job, takes A's network
// away (cutTransport) and shows agent B finishing the run.

var errTransportCut = errors.New("test: the network is cut")

// cutTransport is one process's link to the outside world, as a test can take
// it away. It serves as the HTTP transport of an agent's controller client and,
// through Proxy, as the gate in front of every request an agent makes to the
// Kubernetes API (REST and exec upgrade alike: client-go consults the proxy
// function for each request).
//
// Three states: open (requests pass), blocked (requests wait until Unblock or
// their own context ends, as if the network stalled) and cut (requests fail at
// once, as if the process were gone). Each request that gets through is
// recorded, so a test can show what an agent did after it was let loose again.
type cutTransport struct {
	base http.RoundTripper

	mu     sync.Mutex
	state  string // "open", "blocked" or "cut"
	opened chan struct{}
	passed []passedRequest
}

type passedRequest struct {
	Method string
	URL    string
	Status int // response status; 0 for the Kubernetes API, where only the request is seen
}

func newCutTransport(base http.RoundTripper) *cutTransport {
	if base == nil {
		base = http.DefaultTransport
	}
	return &cutTransport{base: base, state: "open", opened: make(chan struct{})}
}

func (c *cutTransport) set(state string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.state == "blocked" && state != "blocked" {
		close(c.opened) // release everything waiting
	}
	if state == "blocked" && c.state != "blocked" {
		c.opened = make(chan struct{})
	}
	c.state = state
}

// Block makes requests wait. Cut makes them fail. Unblock lets them through,
// including the ones that were waiting.
func (c *cutTransport) Block()   { c.set("blocked") }
func (c *cutTransport) Cut()     { c.set("cut") }
func (c *cutTransport) Unblock() { c.set("open") }

// await returns once a request may pass, or an error when it may not.
func (c *cutTransport) await(ctx context.Context) error {
	for {
		c.mu.Lock()
		state, opened := c.state, c.opened
		c.mu.Unlock()
		switch state {
		case "open":
			return nil
		case "cut":
			return errTransportCut
		}
		select {
		case <-opened:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (c *cutTransport) record(r passedRequest) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.passed = append(c.passed, r)
	return len(c.passed) - 1
}

// Passed returns the requests that got through, in order.
func (c *cutTransport) Passed() []passedRequest {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]passedRequest(nil), c.passed...)
}

// RoundTrip is the controller-facing side.
func (c *cutTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := c.await(req.Context()); err != nil {
		return nil, err
	}
	i := c.record(passedRequest{Method: req.Method, URL: req.URL.Path})
	resp, err := c.base.RoundTrip(req)
	if err == nil {
		c.mu.Lock()
		c.passed[i].Status = resp.StatusCode
		c.mu.Unlock()
	}
	return resp, err
}

// Proxy is the Kubernetes-facing side, for rest.Config.Proxy: it gates the
// request and otherwise leaves routing to the environment.
func (c *cutTransport) Proxy(req *http.Request) (*url.URL, error) {
	if err := c.await(req.Context()); err != nil {
		return nil, err
	}
	c.record(passedRequest{Method: req.Method, URL: req.URL.String()})
	return http.ProxyFromEnvironment(req)
}

type staticToken string

func (s staticToken) Token(context.Context) (string, error) { return string(s), nil }

// takeoverEnv is the controller and cluster the agents share.
type takeoverEnv struct {
	t       *testing.T
	pg      *store.Postgres
	ts      *httptest.Server
	kube    *kubernetes.Clientset
	restCfg *rest.Config
	ns      string
	shim    string
}

func newTakeoverEnv(t *testing.T) *takeoverEnv {
	t.Helper()
	kube, restCfg := newTestKubeClient(t)
	shim := testShimImageOrSkip(t)
	ns := newTestNamespace(t, kube)

	pg := storetest.NewTestPostgres(t)
	ctx := context.Background()
	require.NoError(t, pg.SyncServiceAccounts(ctx, []string{"test-admin"}))
	accts, err := pg.ListAccounts(ctx)
	require.NoError(t, err)
	for _, a := range accts {
		if a.Kind == store.AccountKindService && a.Name == "test-admin" {
			_, err := pg.CreatePAT(ctx, store.NewPAT{Name: "test-admin", TokenHash: controller.HashToken("secret"), AccountID: a.ID})
			require.NoError(t, err)
		}
	}
	srv := controller.NewServer(controller.Config{
		ServiceAccountGrants: map[string]authz.Grants{"test-admin": authz.RoleGrants("admin", "sa:test-admin")},
	}, pg)
	t.Cleanup(srv.Close)
	ts := httptest.NewServer(srv.Router())
	t.Cleanup(ts.Close)

	bg, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go controller.RunScheduler(bg, pg, 100*time.Millisecond)

	return &takeoverEnv{t: t, pg: pg, ts: ts, kube: kube, restCfg: restCfg, ns: ns, shim: shim}
}

func (e *takeoverEnv) adminDo(method, path string, body any) []byte {
	e.t.Helper()
	var rd *bytes.Reader
	if body != nil {
		b, err := json.Marshal(body)
		require.NoError(e.t, err)
		rd = bytes.NewReader(b)
	} else {
		rd = bytes.NewReader(nil)
	}
	req, err := http.NewRequest(method, e.ts.URL+path, rd)
	require.NoError(e.t, err)
	req.Header.Set("Authorization", "Bearer secret")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(e.t, err)
	defer resp.Body.Close()
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(resp.Body)
	require.Equal(e.t, http.StatusOK, resp.StatusCode, buf.String())
	return buf.Bytes()
}

// startRun applies the job and triggers a run of it.
func (e *takeoverEnv) startRun(jobYAML, jobName string) string {
	e.t.Helper()
	e.adminDo(http.MethodPost, "/api/v1/jobs", api.ApplyJobRequest{YAML: jobYAML})
	var run api.Run
	require.NoError(e.t, json.Unmarshal(e.adminDo(http.MethodPost, "/api/v1/runs", api.TriggerRunRequest{JobName: jobName}), &run))
	return run.ID
}

func (e *takeoverEnv) run(runID string) *api.Run {
	e.t.Helper()
	r, err := e.pg.GetRun(context.Background(), runID)
	require.NoError(e.t, err)
	require.NotNil(e.t, r)
	return r
}

func (e *takeoverEnv) waitRunID(runID, what string, within time.Duration, cond func(*api.Run) bool) {
	e.t.Helper()
	require.Eventually(e.t, func() bool {
		r, err := e.pg.GetRun(context.Background(), runID)
		return err == nil && r != nil && cond(r)
	}, within, 250*time.Millisecond, what)
}

// stdoutLines are the run's stored step output lines (step 0, stdout), in order.
func (e *takeoverEnv) stdoutLines(runID string) []string {
	e.t.Helper()
	lines, err := e.pg.TailLogs(context.Background(), runID, 0, 100000)
	require.NoError(e.t, err)
	var out []string
	for _, l := range lines {
		if l.StepIndex == 0 && l.Stream == "stdout" {
			out = append(out, l.Line)
		}
	}
	return out
}

func (e *takeoverEnv) agentToken(agentID string) string {
	e.t.Helper()
	issued, err := agentauth.Generate(agentauth.AccessToken)
	require.NoError(e.t, err)
	_, err = e.pg.IssueExternalAgentAccess(context.Background(), store.AgentCredentialIssue{
		AgentID: agentID, EnrollmentMethod: "test", ExternalSubject: "test:" + agentID,
		Access: store.NewAgentCredential{ID: issued.ID, Kind: "access", TokenHash: issued.Hash, ExpiresAt: time.Now().Add(time.Hour)},
	})
	require.NoError(e.t, err)
	return issued.Plaintext
}

// takeoverAgent is one in-process k8s agent with its own network links.
type takeoverAgent struct {
	id     string
	a      *K8sAgent
	http   *cutTransport // to the controller
	kube   *cutTransport // to the Kubernetes API
	cancel context.CancelFunc
	done   chan struct{}
}

// startAgent starts an agent of the takeover group "ci" in the test namespace.
// uid stands for the pod UID in the agent ID, so two agents of the group differ
// in ID only. drain is the agent's drainTimeout: with it set, cancelling the
// agent also cancels its in-flight runs after that long, which is how a test
// ends an agent's lifecycle context.
func (e *takeoverEnv) startAgent(uid, drain string) *takeoverAgent {
	e.t.Helper()
	id := "k8s:test:" + e.ns + ":" + uid
	httpCT := newCutTransport(nil)
	kubeCT := newCutTransport(nil)

	client := agentlib.NewClientWithTokenSource(e.ts.URL, staticToken(e.agentToken(id)), &http.Client{Transport: httpCT})
	cfg := rest.CopyConfig(e.restCfg)
	cfg.Proxy = kubeCT.Proxy
	cs, err := kubernetes.NewForConfig(cfg)
	require.NoError(e.t, err)
	pm := NewPodManager(cs, e.ns, testImage)
	a := NewK8sAgent(Config{
		AgentID: id, AgentName: "ci", Namespace: e.ns, PodImage: testImage, ShimImage: e.shim,
		Server: e.ts.URL, MaxConcurrent: 4, DrainTimeout: drain,
	}, client, pm, NewExecutor(cs, cfg, e.ns), NewPodPool(cs, e.ns, pm))

	ctx, cancel := context.WithCancel(context.Background())
	ag := &takeoverAgent{id: id, a: a, http: httpCT, kube: kubeCT, cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(ag.done)
		_ = a.Run(ctx)
	}()
	e.t.Cleanup(func() {
		cancel()
		select {
		case <-ag.done:
		case <-time.After(30 * time.Second):
		}
	})
	return ag
}

// kill ends the agent as a crash would: its network goes first, so nothing of
// it lands afterwards, then its lifecycle context is cancelled.
func (ag *takeoverAgent) kill() {
	ag.http.Cut()
	ag.kube.Cut()
	ag.cancel()
}

// startReaper runs the controller's stuck-run reaper with a 2 s staleness
// window until the returned stop is called. A test starts it only once the
// agent is gone, and stops it once the run has a new owner: an agent heartbeats
// every 15 s, which a 2 s window would take for staleness.
func (e *takeoverEnv) startReaper() (stop func()) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		controller.RunStuckRunReaper(ctx, e.pg, 500*time.Millisecond, 2*time.Second, time.Second, 5*time.Minute)
	}()
	var once sync.Once
	stop = func() { once.Do(func() { cancel(); <-done }) }
	e.t.Cleanup(stop)
	return stop
}

const longStepJob = `
apiVersion: unified-cd/v1
kind: Job
metadata:
  name: long-step
spec:
  steps:
    - name: count
      run: |
        for i in $(seq 1 20); do echo $i; sleep 1; done
`

func wantCount() []string {
	var want []string
	for i := 1; i <= 20; i++ {
		want = append(want, strconv.Itoa(i))
	}
	return want
}

// runningOn starts the long-step job on a fresh agent A and waits until A has
// claimed it and streamed its first lines, then starts agent B (so B cannot
// have claimed the run).
func (e *takeoverEnv) runningOn(drain string) (runID string, a, b *takeoverAgent) {
	e.t.Helper()
	a = e.startAgent("uid-a", drain)
	runID = e.startRun(longStepJob, "long-step")
	e.waitRunID(runID, "agent A claims the run", 2*time.Minute, func(r *api.Run) bool {
		return r.ClaimedBy == a.id
	})
	require.True(e.t, e.run(runID).Durable, "a run claimed by a named k8s agent is durable")
	b = e.startAgent("uid-b", "")
	require.Eventually(e.t, func() bool {
		for _, l := range e.stdoutLines(runID) {
			if l == "3" {
				return true
			}
		}
		return false
	}, 2*time.Minute, 250*time.Millisecond, "step output reaches the controller")
	return runID, a, b
}

func (e *takeoverEnv) podsOf(runID string) []string {
	pods, err := e.kube.CoreV1().Pods(e.ns).List(context.Background(), metav1.ListOptions{LabelSelector: labelRunID + "=" + runID})
	require.NoError(e.t, err)
	var names []string
	for _, p := range pods.Items {
		names = append(names, p.Name)
	}
	return names
}

// TestTakeover_LongStepContinues_K8s: agent A dies mid-step; agent B takes the
// run over, re-binds to the job pod the step is still running in, and the run
// succeeds with every output line stored exactly once.
func TestTakeover_LongStepContinues_K8s(t *testing.T) {
	e := newTakeoverEnv(t)
	runID, a, b := e.runningOn("1s")

	a.kill()
	stop := e.startReaper()
	e.waitRunID(runID, "agent B takes the run over", 3*time.Minute, func(r *api.Run) bool {
		return r.ClaimedBy == b.id && r.ClaimEpoch >= 1
	})
	stop()

	e.waitRunID(runID, "run succeeds", 3*time.Minute, func(r *api.Run) bool { return r.Status == api.RunSucceeded })
	assert.Equal(t, wantCount(), e.stdoutLines(runID), "every line stored exactly once, in order")
	require.Eventually(t, func() bool { return len(e.podsOf(runID)) == 0 }, time.Minute, 500*time.Millisecond,
		"B deletes the run's pod at the end: %v", e.podsOf(runID))
}

// TestZombieAgent_StopsAndKeepsPod: agent A is not gone, only cut off for a
// while. B takes the run over; when A's network returns, its next journal write
// is refused, and it writes nothing else for the run: no finish, no pod delete,
// no signal to the step. B completes the run.
func TestZombieAgent_StopsAndKeepsPod(t *testing.T) {
	e := newTakeoverEnv(t)
	runID, a, b := e.runningOn("")

	a.http.Block()
	a.kube.Block()
	stop := e.startReaper()
	e.waitRunID(runID, "agent B takes the run over", 3*time.Minute, func(r *api.Run) bool {
		return r.ClaimedBy == b.id && r.ClaimEpoch >= 1
	})
	stop()

	httpMark, kubeMark := len(a.http.Passed()), len(a.kube.Passed())
	a.http.Unblock()
	a.kube.Unblock()

	e.waitRunID(runID, "run succeeds", 3*time.Minute, func(r *api.Run) bool { return r.Status == api.RunSucceeded })
	assert.Equal(t, wantCount(), e.stdoutLines(runID), "every line stored exactly once, in order")
	assert.Equal(t, b.id, e.run(runID).ClaimedBy)

	// A's journal writes after it is let loose: at least one must have been
	// refused. A 200 (alreadyFinalized) is acceptable only for a write that
	// reached the controller after B had finished the run, which is the case
	// here by the time the run is Succeeded; so a 200 is allowed only when
	// refusals were also seen, and which case happened is asserted.
	refused, accepted := 0, 0
	for _, r := range a.http.Passed()[httpMark:] {
		assert.False(t, strings.HasSuffix(r.URL, "/finish"), "the zombie must not finish the run: %+v", r)
		// The old owner stops at its first refused write, which is either a
		// journal write or (as often) a step log write: both are guarded by the
		// same claimed_by check, so either one shows the refusal.
		if r.Method == http.MethodPost && (strings.HasSuffix(r.URL, "/journal") || strings.HasSuffix(r.URL, "/logs/bulk")) {
			switch r.Status {
			case http.StatusForbidden, http.StatusConflict:
				refused++
			case http.StatusOK:
				accepted++
			}
		}
	}
	require.Positive(t, refused, "the old owner's next write is refused (403/409); accepted(200 alreadyFinalized)=%d", accepted)
	if accepted > 0 {
		assert.Equal(t, api.RunSucceeded, e.run(runID).Status, "a 200 for the old owner is alreadyFinalized, only possible once B has finished")
	}
	for _, r := range a.kube.Passed()[kubeMark:] {
		assert.False(t, r.Method == http.MethodDelete && strings.Contains(r.URL, "/pods/"), "the zombie must not delete a pod: %+v", r)
		assert.False(t, strings.Contains(r.URL, "/exec") && strings.Contains(r.URL, "signal"), "the zombie must not signal the step: %+v", r)
	}
	require.Eventually(t, func() bool { return len(e.podsOf(runID)) == 0 }, time.Minute, 500*time.Millisecond,
		"B deletes the run's pod at the end: %v", e.podsOf(runID))
}
