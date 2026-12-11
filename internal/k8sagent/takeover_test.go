package k8sagent

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	agentlib "github.com/eirueimi/unified-cd/internal/agent"
	"github.com/eirueimi/unified-cd/internal/api"
)

// takeoverServer is a fake controller for the takeover path: it serves the
// orphan list, takeover (with a hook that observes the agent's state at the
// moment of the call), the journal read, requeue and the writes a resumed run
// makes.
type takeoverServer struct {
	srv *httptest.Server

	mu            sync.Mutex
	orphans       []api.OrphanedRun
	lost          map[string]bool // runs whose takeover answers 409
	epoch         int
	onTakeover    func(runID string)
	listCalls     int
	takeoverCalls []string
	journal       api.JournalResponse
	requeued      []string
	finished      map[string]string
	finishEpochs  map[string]any // the claimEpoch each finish carried (nil: none)
	logs          []string
	appended      []api.JournalEntry
	steps         int
	order         []string // "claim:<agentName>:<caps>" and "orphaned", in arrival order
	owner         string   // answered as the run's claimant by GET /runs/{id}
	rejectAppends bool     // journal appends answer 403, as after a takeover
	onRequeue     func()   // called for every requeue request, before it is answered
}

func newTakeoverServer(t *testing.T) *takeoverServer {
	t.Helper()
	s := &takeoverServer{lost: map[string]bool{}, finished: map[string]string{}, finishEpochs: map[string]any{}, epoch: 1}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/agents/{agent}/runs/orphaned", func(w http.ResponseWriter, _ *http.Request) {
		s.mu.Lock()
		s.listCalls++
		s.order = append(s.order, "orphaned")
		out := append([]api.OrphanedRun{}, s.orphans...)
		s.mu.Unlock()
		orchestrateWriteJSON(w, out)
	})
	mux.HandleFunc("POST /api/v1/agents/{agent}/runs/{run}/takeover", func(w http.ResponseWriter, r *http.Request) {
		run := r.PathValue("run")
		s.mu.Lock()
		s.takeoverCalls = append(s.takeoverCalls, run)
		hook, lost, epoch := s.onTakeover, s.lost[run], s.epoch
		s.mu.Unlock()
		if hook != nil {
			hook(run)
		}
		if lost {
			http.Error(w, "gone", http.StatusConflict)
			return
		}
		orchestrateWriteJSON(w, api.TakeoverResponse{RunID: run, ClaimEpoch: epoch})
	})
	mux.HandleFunc("GET /api/v1/agents/{agent}/runs/{run}/journal", func(w http.ResponseWriter, _ *http.Request) {
		s.mu.Lock()
		j := s.journal
		s.mu.Unlock()
		orchestrateWriteJSON(w, j)
	})
	mux.HandleFunc("POST /api/v1/agents/{agent}/runs/{run}/journal", func(w http.ResponseWriter, r *http.Request) {
		var req api.JournalAppendRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		s.mu.Lock()
		reject := s.rejectAppends
		if !reject {
			s.appended = append(s.appended, req.Entries...)
		}
		s.mu.Unlock()
		if reject {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		_, _ = w.Write([]byte(`{}`))
	})
	mux.HandleFunc("POST /api/v1/agents/{agent}/runs/{run}/requeue", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		hook := s.onRequeue
		s.mu.Unlock()
		if hook != nil {
			hook()
		}
		s.mu.Lock()
		s.requeued = append(s.requeued, r.PathValue("run"))
		s.mu.Unlock()
		orchestrateWriteJSON(w, map[string]bool{"requeued": true})
	})
	mux.HandleFunc("POST /api/v1/agents/{agent}/runs/{run}/finish", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		s.mu.Lock()
		st, _ := body["status"].(string)
		s.finished[r.PathValue("run")] = st
		s.finishEpochs[r.PathValue("run")] = body["claimEpoch"]
		s.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /api/v1/agents/{agent}/runs/{run}/steps/{idx}/logs/bulk", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.logs = append(s.logs, string(body))
		s.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /api/v1/agents/{agent}/steps", func(w http.ResponseWriter, _ *http.Request) {
		s.mu.Lock()
		s.steps++
		s.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /api/v1/runs/{id}", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		owner, epoch := s.owner, s.epoch
		s.mu.Unlock()
		orchestrateWriteJSON(w, api.Run{ID: r.PathValue("id"), Status: api.RunRunning, ClaimedBy: owner, ClaimEpoch: epoch, Durable: true})
	})
	mux.HandleFunc("POST /api/v1/agents/register", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	mux.HandleFunc("POST /api/v1/agents/{agent}/heartbeat", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("DELETE /api/v1/agents/{agent}", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("POST /api/v1/agents/{agent}/runs/reconcile", func(w http.ResponseWriter, _ *http.Request) {
		orchestrateWriteJSON(w, map[string]int{"failedRuns": 0})
	})
	mux.HandleFunc("POST /api/v1/agents/{agent}/claim", func(w http.ResponseWriter, r *http.Request) {
		var req api.ClaimRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		s.mu.Lock()
		s.order = append(s.order, "claim:"+req.AgentName+":"+strings.Join(req.Capabilities, ","))
		s.mu.Unlock()
		time.Sleep(20 * time.Millisecond)
		orchestrateWriteJSON(w, api.ClaimResponse{})
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{}`)) })
	s.srv = httptest.NewServer(mux)
	t.Cleanup(s.srv.Close)
	return s
}

func (s *takeoverServer) client() *agentlib.Client { return agentlib.NewClient(s.srv.URL, "tok") }

func (s *takeoverServer) status(run string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.finished[run]
}

func (s *takeoverServer) logText() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.Join(s.logs, "\n")
}

// setJournal stores a journal of the claim plus, when podReady is non-nil, the
// run/pod-ready row.
func (s *takeoverServer) setJournal(t *testing.T, claim api.ClaimResponse, podReady *podReadyRecord, extra ...api.JournalEntry) {
	t.Helper()
	cb, err := json.Marshal(claim)
	require.NoError(t, err)
	entries := []api.JournalEntry{{Seq: 0, Key: "claim", Kind: "claim", Payload: cb}}
	if podReady != nil {
		pb, err := json.Marshal(podReady)
		require.NoError(t, err)
		entries = append(entries, api.JournalEntry{Seq: 1, Key: "run/pod-ready", Kind: "run", Payload: pb})
	}
	entries = append(entries, extra...)
	s.mu.Lock()
	s.journal = api.JournalResponse{ClaimEpoch: s.epoch, Entries: entries}
	s.mu.Unlock()
}

// newTakeoverAgent builds an agent for the pollOrphans tests, with resume
// replaced by a recorder.
func newTakeoverAgent(s *takeoverServer, resume func(ctx context.Context, runID string, epoch int)) *K8sAgent {
	a := &K8sAgent{
		cfg:         Config{AgentID: "k8s:c:ns:new", AgentName: "ci", Namespace: "ns", PodImage: "img"},
		client:      s.client(),
		podBindings: newPodBindingSet(),
	}
	a.resume = resume
	return a
}

func pollOnce(t *testing.T, a *K8sAgent, sem chan struct{}, active *agentlib.RunSet, detached bool) {
	t.Helper()
	var wg sync.WaitGroup
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	a.pollOrphans(ctx, context.Background(), sem, &wg, active, detached)
	wg.Wait()
}

// TestTakeoverLoop_RunActiveBeforeTakeoverCall pins spec 10: the run is in the
// active set when the takeover request is made, so a heartbeat that lands
// between the takeover and the resume cannot orphan it again.
func TestTakeoverLoop_RunActiveBeforeTakeoverCall(t *testing.T) {
	s := newTakeoverServer(t)
	s.orphans = []api.OrphanedRun{{RunID: "run-a"}}
	active := agentlib.NewRunSet()
	var snapshotAtCall []string
	s.onTakeover = func(string) { snapshotAtCall = active.Snapshot() }

	var gotEpoch int
	var gotRun string
	a := newTakeoverAgent(s, func(_ context.Context, runID string, epoch int) {
		gotRun, gotEpoch = runID, epoch
		assert.Contains(t, active.Snapshot(), runID, "the run stays active while it is resumed")
	})
	pollOnce(t, a, make(chan struct{}, 2), active, false)

	assert.Equal(t, []string{"run-a"}, snapshotAtCall)
	assert.Equal(t, "run-a", gotRun)
	assert.Equal(t, 1, gotEpoch)
	assert.Empty(t, active.Snapshot(), "the run leaves the active set when the resume returns")
}

func TestTakeoverLoop_RespectsSlots(t *testing.T) {
	s := newTakeoverServer(t)
	s.orphans = []api.OrphanedRun{{RunID: "run-a"}}
	resumed := false
	a := newTakeoverAgent(s, func(context.Context, string, int) { resumed = true })

	sem := make(chan struct{}, 1)
	sem <- struct{}{} // one run in flight, maxConcurrent 1
	pollOnce(t, a, sem, agentlib.NewRunSet(), false)

	s.mu.Lock()
	defer s.mu.Unlock()
	assert.Empty(t, s.takeoverCalls, "no free slot: no takeover call")
	assert.False(t, resumed)
	assert.Len(t, sem, 1, "the in-flight run's slot is untouched")
}

func TestTakeoverLoop_LostRaceReleasesSlot(t *testing.T) {
	s := newTakeoverServer(t)
	s.orphans = []api.OrphanedRun{{RunID: "run-lost"}, {RunID: "run-won"}}
	s.lost["run-lost"] = true
	active := agentlib.NewRunSet()
	var resumed []string
	var mu sync.Mutex
	a := newTakeoverAgent(s, func(_ context.Context, runID string, _ int) {
		mu.Lock()
		resumed = append(resumed, runID)
		mu.Unlock()
	})

	// One slot only: the second orphan can be taken only if the lost race
	// handed the slot back.
	sem := make(chan struct{}, 1)
	pollOnce(t, a, sem, active, false)

	s.mu.Lock()
	calls := append([]string(nil), s.takeoverCalls...)
	s.mu.Unlock()
	assert.Equal(t, []string{"run-lost", "run-won"}, calls)
	mu.Lock()
	assert.Equal(t, []string{"run-won"}, resumed)
	mu.Unlock()
	assert.Empty(t, active.Snapshot(), "a lost race leaves nothing in the active set")
	assert.Empty(t, sem, "every slot is released")
}

// TestTakeoverLoop_RestampsGroupBeforeFirstPoll: the agent's claim carries its
// agentName and the durable capability, and the first orphan poll comes after a
// claim, so an agent row recreated without a takeover group is not left
// group-less while it polls.
func TestTakeoverLoop_RestampsGroupBeforeFirstPoll(t *testing.T) {
	s := newTakeoverServer(t)
	dur := true
	a := NewK8sAgent(Config{AgentID: "k8s:c:ns:new", AgentName: "ci", Namespace: "ns", MaxConcurrent: 2, MaxDetachedConcurrent: -1, DurableRuns: &dur},
		s.client(), nil, nil, nil)
	a.pm = &fakePM{}
	cs := fake.NewSimpleClientset()
	a.pool = NewPodPool(cs, "ns", NewPodManager(cs, "ns", "img"))
	a.kube = cs
	a.podBindings = newPodBindingSet()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = a.Run(ctx); close(done) }()
	require.Eventually(t, func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		for _, o := range s.order {
			if o == "orphaned" {
				return true
			}
		}
		return false
	}, 10*time.Second, 20*time.Millisecond)
	cancel()
	<-done

	s.mu.Lock()
	defer s.mu.Unlock()
	first := -1
	for i, o := range s.order {
		if o == "orphaned" {
			first = i
			break
		}
	}
	require.Greater(t, first, 0, "a claim precedes the first orphan poll: %v", s.order)
	prior := s.order[first-1]
	assert.True(t, strings.HasPrefix(prior, "claim:ci:"), prior)
	assert.Contains(t, prior, "durable")
}

func podReadyFor(runID string) *podReadyRecord {
	return &podReadyRecord{
		PodName: "ucd-run-" + runID[:16], PodUID: "uid-1", MountPath: "/workspace",
		ClaimSince: time.Now().Add(-time.Minute).UTC(),
	}
}

const resumeRunID = "run-resume-0000001"

func TestResumeRun_PreReadyRequeues(t *testing.T) {
	s := newTakeoverServer(t)
	s.setJournal(t, durableClaim(resumeRunID), nil) // the claim only: no pod-ready row
	pm := &fakePM{}
	a := newTakeoverAgent(s, nil)
	a.pm = pm
	a.exec = &fakeExec{}

	a.resumeRun(context.Background(), resumeRunID, 1)

	pm.mu.Lock()
	assert.Equal(t, []string{"ucd-run-" + resumeRunID[:16]}, pm.deleted, "the partial claim pod is deleted by its deterministic name")
	pm.mu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	assert.Equal(t, []string{resumeRunID}, s.requeued)
	assert.Zero(t, s.steps, "no step ran")
	assert.Empty(t, s.appended, "nothing was journaled: RunClaimDurable did not start")
	assert.Empty(t, s.finished)
}

func TestResumeRun_PreReadyDeletesPooledPodAndUnlocksVolumes(t *testing.T) {
	s := newTakeoverServer(t)
	s.setJournal(t, durableClaim(resumeRunID), nil)
	cs := lockCluster(t, vcfg("data", "exclusive", "1Gi"))
	setLock(t, cs, "agent1.data", resumeRunID, time.Now())
	// a pooled pod handed to the run, under a name that is not the claim pod's
	_, err := cs.CoreV1().Pods(testVolNS).Create(context.Background(), &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: "pooled-1", Namespace: testVolNS,
		Labels:      map[string]string{labelRunID: resumeRunID},
		Annotations: map[string]string{annoPoolRunID: resumeRunID},
	}}, metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = cs.CoreV1().Pods(testVolNS).Create(context.Background(), &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: "someone-else", Namespace: testVolNS, Labels: map[string]string{labelRunID: "other-run"},
	}}, metav1.CreateOptions{})
	require.NoError(t, err)

	a := newTakeoverAgent(s, nil)
	a.cfg.Namespace, a.cfg.AgentName = testVolNS, "agent1"
	a.pm = NewPodManager(cs, testVolNS, "img")
	a.kube = cs
	seedVolumes(a, vcfg("data", "exclusive", "1Gi"))

	a.resumeRun(context.Background(), resumeRunID, 1)

	pods, err := cs.CoreV1().Pods(testVolNS).List(context.Background(), metav1.ListOptions{})
	require.NoError(t, err)
	var names []string
	for _, p := range pods.Items {
		names = append(names, p.Name)
	}
	assert.Equal(t, []string{"someone-else"}, names, "the run's pooled pod is deleted, another run's pod is not")
	assert.Empty(t, pvcAnnotation(t, cs, "agent1.data", annoVolumeHeldBy), "the run's volume lock is released")
	assert.Equal(t, []string{resumeRunID}, s.requeued)
}

func TestResumeRun_PodGoneFailsRun(t *testing.T) {
	s := newTakeoverServer(t)
	s.setJournal(t, durableClaim(resumeRunID), podReadyFor(resumeRunID))
	a := newTakeoverAgent(s, nil)
	a.pm = &fakePM{} // GetPod: NotFound
	a.exec = &fakeExec{}

	a.resumeRun(context.Background(), resumeRunID, 1)

	assert.Equal(t, string(api.RunFailed), s.status(resumeRunID))
	assert.Contains(t, s.logText(), "the run's pod was lost while no agent was driving it")
	s.mu.Lock()
	defer s.mu.Unlock()
	assert.Equal(t, float64(1), s.finishEpochs[resumeRunID], "a durable run's failure is fenced by the driver's claim epoch")
	assert.Empty(t, s.requeued)
	assert.Zero(t, s.steps)
}

func TestResumeRun_PodNotRunningFailsRun(t *testing.T) {
	s := newTakeoverServer(t)
	s.setJournal(t, durableClaim(resumeRunID), podReadyFor(resumeRunID))
	a := newTakeoverAgent(s, nil)
	a.pm = &fakePM{getPod: &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "ucd-run-" + resumeRunID[:16], UID: types.UID("uid-1")},
		Status:     corev1.PodStatus{Phase: corev1.PodFailed},
	}}
	a.exec = &fakeExec{}

	a.resumeRun(context.Background(), resumeRunID, 1)

	assert.Equal(t, string(api.RunFailed), s.status(resumeRunID))
}

func TestResumeRun_AlreadyFinalizedReturns(t *testing.T) {
	s := newTakeoverServer(t)
	s.mu.Lock()
	s.journal = api.JournalResponse{AlreadyFinalized: true}
	s.mu.Unlock()
	pm := &fakePM{}
	a := newTakeoverAgent(s, nil)
	a.pm = pm

	a.resumeRun(context.Background(), resumeRunID, 1)

	pm.mu.Lock()
	defer pm.mu.Unlock()
	assert.Empty(t, pm.deleted)
	s.mu.Lock()
	defer s.mu.Unlock()
	assert.Empty(t, s.requeued)
	assert.Empty(t, s.finished)
}

// hookExec is a step executor that calls onExec for each step and records the
// scripts.
type hookExec struct {
	mu      sync.Mutex
	scripts []string
	onExec  func()
}

func (h *hookExec) ExecStep(_ context.Context, _, _, script string, _ []string, _ []string, stdout, _ io.Writer) (int, error) {
	h.mu.Lock()
	h.scripts = append(h.scripts, script)
	hook := h.onExec
	h.mu.Unlock()
	if hook != nil {
		hook()
	}
	_, _ = stdout.Write([]byte("ok\n"))
	return 0, nil
}

func (h *hookExec) ExecStepArgv(context.Context, string, string, []string, io.Writer, io.Writer) (int, error) {
	return 0, nil
}

// rebindFixture is a cluster holding a run's job pod, as it is when a takeover
// agent finds it.
type rebindFixture struct {
	a  *K8sAgent
	cs *fake.Clientset
	s  *takeoverServer
	ex *hookExec
}

func newRebindFixture(t *testing.T, claim api.ClaimResponse, agentID string) *rebindFixture {
	t.Helper()
	return newRebindFixtureWith(t, claim, agentID, podReadyFor(claim.RunID))
}

// newRebindFixtureWith is newRebindFixture with a chosen pod-ready record and
// extra journal rows after it.
func newRebindFixtureWith(t *testing.T, claim api.ClaimResponse, agentID string, rec *podReadyRecord, extra ...api.JournalEntry) *rebindFixture {
	t.Helper()
	s := newTakeoverServer(t)
	s.owner = agentID
	cs := lockCluster(t, vcfg("data", "exclusive", "1Gi"))
	runID := claim.RunID
	_, err := cs.CoreV1().Pods(testVolNS).Create(context.Background(), &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "ucd-run-" + runID[:16], Namespace: testVolNS, UID: types.UID("uid-1"),
			Labels: map[string]string{"app": "unified-cd-agent", labelRunID: runID, volumeLabelPrefix + "data": "agent1"},
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	s.setJournal(t, claim, rec, extra...)

	ex := &hookExec{}
	a := &K8sAgent{
		cfg:         Config{AgentID: agentID, AgentName: "agent1", Namespace: testVolNS, PodImage: "img"},
		client:      s.client(),
		pm:          NewPodManager(cs, testVolNS, "img"),
		exec:        ex,
		kube:        cs,
		podBindings: newPodBindingSet(),
	}
	seedVolumes(a, vcfg("data", "exclusive", "1Gi"))
	return &rebindFixture{a: a, cs: cs, s: s, ex: ex}
}

func (f *rebindFixture) podNames(t *testing.T) []string {
	t.Helper()
	pods, err := f.cs.CoreV1().Pods(testVolNS).List(context.Background(), metav1.ListOptions{})
	require.NoError(t, err)
	var out []string
	for _, p := range pods.Items {
		out = append(out, p.Name)
	}
	return out
}

// TestResumeRun_RetakesVolumeLocksAfterRebind (P19, spec 10): the volume lock
// is taken for the run again once the agent has re-bound to the pod, and given
// back when the run ends.
func TestResumeRun_RetakesVolumeLocksAfterRebind(t *testing.T) {
	f := newRebindFixture(t, durableClaim(resumeRunID), "k8s-new")
	// the old owner's lock was released (or went stale) before the takeover
	require.Empty(t, pvcAnnotation(t, f.cs, "agent1.data", annoVolumeHeldBy))
	var heldDuringStep string
	f.ex.onExec = func() { heldDuringStep = pvcAnnotation(t, f.cs, "agent1.data", annoVolumeHeldBy) }

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	f.a.resumeRun(ctx, resumeRunID, 1)

	assert.Equal(t, resumeRunID, heldDuringStep, "the lock names the run while its steps run")
	assert.Equal(t, string(api.RunSucceeded), f.s.status(resumeRunID))
	assert.Empty(t, pvcAnnotation(t, f.cs, "agent1.data", annoVolumeHeldBy), "released when the run ends")
	assert.Empty(t, f.podNames(t), "the run's pod is deleted at the end")
}

// TestResumeRun_RetakeIsIdempotentWhenLockStillHeld: a lock the dead owner never
// released is simply kept.
func TestResumeRun_RetakeIsIdempotentWhenLockStillHeld(t *testing.T) {
	f := newRebindFixture(t, durableClaim(resumeRunID), "k8s-new")
	setLock(t, f.cs, "agent1.data", resumeRunID, time.Now())
	var heldDuringStep string
	f.ex.onExec = func() { heldDuringStep = pvcAnnotation(t, f.cs, "agent1.data", annoVolumeHeldBy) }

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	f.a.resumeRun(ctx, resumeRunID, 1)

	assert.Equal(t, resumeRunID, heldDuringStep)
	assert.Equal(t, string(api.RunSucceeded), f.s.status(resumeRunID))
	assert.Empty(t, pvcAnnotation(t, f.cs, "agent1.data", annoVolumeHeldBy))
}

// TestResumeRun_AgentTemplateNamesNewAgent (P20, spec 10): templates evaluated
// after a takeover see the new agent, not the one that claimed the run.
func TestResumeRun_AgentTemplateNamesNewAgent(t *testing.T) {
	claim := durableClaim(resumeRunID)
	claim.Stages = []api.ClaimStage{{Step: &api.ClaimStep{Index: 0, Name: "who", Run: "echo agent={{ .Agent.ID }}"}}}
	f := newRebindFixture(t, claim, "k8s-new-agent")

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	f.a.resumeRun(ctx, resumeRunID, 1)

	f.ex.mu.Lock()
	defer f.ex.mu.Unlock()
	require.Len(t, f.ex.scripts, 1)
	assert.Contains(t, f.ex.scripts[0], "agent=k8s-new-agent")
}

func TestResumeRun_StoppedJournalKeepsPod(t *testing.T) {
	f := newRebindFixture(t, durableClaim(resumeRunID), "k8s-new")
	// ownership is lost as soon as the new owner writes its first row
	f.s.mu.Lock()
	f.s.rejectAppends = true
	f.s.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	f.a.resumeRun(ctx, resumeRunID, 1)

	assert.Equal(t, []string{"ucd-run-" + resumeRunID[:16]}, f.podNames(t), "a run taken over again keeps its pod")
}

func TestUnlockRunVolumes_OnlyThisRunsLocks(t *testing.T) {
	cs := lockCluster(t, vcfg("a", "exclusive", "1Gi"), vcfg("b", "exclusive", "1Gi"), vcfg("c", "exclusive", "1Gi"))
	setLock(t, cs, "agent1.a", "run-1", time.Now())
	setLock(t, cs, "agent1.b", "run-2", time.Now())
	a := lockReplica(cs, "http://127.0.0.1:1", volPM{NewPodManager(cs, testVolNS, "img")}, []api.DesiredVolume{vcfg("a", "exclusive", "1Gi"), vcfg("b", "exclusive", "1Gi"), vcfg("c", "exclusive", "1Gi")})

	a.unlockRunVolumes(context.Background(), "run-1")

	assert.Empty(t, pvcAnnotation(t, cs, "agent1.a", annoVolumeHeldBy))
	assert.Equal(t, "run-2", pvcAnnotation(t, cs, "agent1.b", annoVolumeHeldBy))
	assert.Empty(t, pvcAnnotation(t, cs, "agent1.c", annoVolumeHeldBy))
}

// scopePod is a scope pod of runID for the scope key key, as buildScopePod makes it.
func scopePodFor(name, runID, key string, phase corev1.PodPhase) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: testVolNS, UID: types.UID("uid-" + name),
			Labels:      map[string]string{"app": "unified-cd-agent", labelRunID: runID, scopeKeyLabelKey: scopeKeyLabel(key)},
			Annotations: map[string]string{scopeKeyAnnotation: key},
		},
		Status: corev1.PodStatus{Phase: phase},
	}
}

func TestAdoptScopePods_KeepsRecordedDeletesExtra(t *testing.T) {
	const runID = "run-adopt-00000001"
	keyA := scopeKey(api.ClaimStep{ScopeID: "lint", MatrixKey: ""})
	keyB := scopeKey(api.ClaimStep{ScopeID: "build", MatrixKey: "os=linux"})
	cs := fake.NewSimpleClientset()
	for _, p := range []*corev1.Pod{
		{ObjectMeta: metav1.ObjectMeta{Name: "ucd-run-" + runID[:16], Namespace: testVolNS, Labels: map[string]string{labelRunID: runID}}, Status: corev1.PodStatus{Phase: corev1.PodRunning}},
		scopePodFor("scope-a-recorded", runID, keyA, corev1.PodRunning),
		scopePodFor("scope-a-extra", runID, keyA, corev1.PodRunning),
		scopePodFor("scope-b-unrecorded", runID, keyB, corev1.PodRunning),
		scopePodFor("other-run-scope", "other-run", keyA, corev1.PodRunning),
	} {
		_, err := cs.CoreV1().Pods(testVolNS).Create(context.Background(), p, metav1.CreateOptions{})
		require.NoError(t, err)
	}
	rec, _ := json.Marshal(scopeRecord{Pod: "scope-a-recorded"})
	s := newTakeoverServer(t)
	a := &K8sAgent{
		cfg:         Config{AgentID: "k8s-new", AgentName: "agent1", Namespace: testVolNS},
		client:      s.client(),
		pm:          NewPodManager(cs, testVolNS, "img"),
		podBindings: newPodBindingSet(),
	}
	j := agentlib.NewJournal(agentlib.NewClientJournalTransport(a.client, a.cfg.AgentID), runID, 1,
		[]api.JournalEntry{{Seq: 1, Key: "scope/" + scopeKeyLabel(keyA) + "/1", Kind: "scope", Payload: rec}}, nil, context.Background())
	b := newK8sBackend(a, runID, "job", "ucd-run-"+runID[:16], "/workspace", nil, metav1.Now())
	b.journal = j

	require.NoError(t, b.adoptScopePods(context.Background()))

	b.scopesMu.Lock()
	require.Len(t, b.scopes, 1)
	e := b.scopes[keyA]
	require.NotNil(t, e, "the entry sits under the annotation's raw key")
	assert.Equal(t, "scope-a-recorded", e.name)
	assert.True(t, e.done)
	assert.False(t, e.claimed, "an adopted pod is still the claim's to delete at teardown")
	b.scopesMu.Unlock()

	// a later EnsureScope for the key joins the adopted pod instead of creating one
	name, err := b.ensureScopePod(context.Background(), api.ClaimStep{ScopeID: "lint"}, nil)
	require.NoError(t, err)
	assert.Equal(t, "scope-a-recorded", name)

	pods, err := cs.CoreV1().Pods(testVolNS).List(context.Background(), metav1.ListOptions{})
	require.NoError(t, err)
	var names []string
	for _, p := range pods.Items {
		names = append(names, p.Name)
	}
	assert.ElementsMatch(t, []string{"ucd-run-" + runID[:16], "scope-a-recorded", "other-run-scope"}, names,
		"the extra pod of a recorded key and the pod of an unrecorded key are deleted; the claim pod and other runs' pods are left")

	b.CloseScopes(context.Background())
	_, err = cs.CoreV1().Pods(testVolNS).Get(context.Background(), "scope-a-recorded", metav1.GetOptions{})
	assert.Error(t, err, "CloseScopes deletes the adopted scope pod at the end of the run")
}

func TestSidecarPump_SinceByNameOverridesSince(t *testing.T) {
	base := metav1.NewTime(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	later := metav1.NewTime(time.Date(2026, 1, 1, 0, 5, 0, 0, time.UTC))
	p := &k8sSidecarPump{since: base, sinceByName: map[string]metav1.Time{"db": later}}
	assert.Equal(t, later, p.sinceFor("db"))
	assert.Equal(t, base, p.sinceFor("cache"))
	p.sinceByName = nil
	assert.Equal(t, base, p.sinceFor("db"))
}

// wipeClaim is a claim that asks for its workspace volume to be wiped.
func wipeClaim() api.ClaimResponse {
	c := durableClaim(resumeRunID)
	c.CleanWorkspace = true
	return c
}

func wipeRecord() *podReadyRecord {
	rec := podReadyFor(resumeRunID)
	rec.RootVolume = true
	return rec
}

func (h *hookExec) ran(script string) []int {
	h.mu.Lock()
	defer h.mu.Unlock()
	var at []int
	for i, s := range h.scripts {
		if s == script {
			at = append(at, i)
		}
	}
	return at
}

func jr(seq int64, key, kind, payload string) api.JournalEntry {
	return api.JournalEntry{Seq: seq, Key: key, Kind: kind, Payload: json.RawMessage(payload)}
}

// TestResumeRun_WipeAlreadyDoneIsNotRepeated: a takeover must not wipe what the
// steps wrote. The journal holds the wipe's result row, so no clear exec runs.
func TestResumeRun_WipeAlreadyDoneIsNotRepeated(t *testing.T) {
	f := newRebindFixtureWith(t, wipeClaim(), "k8s-new", wipeRecord(),
		jr(2, "run/workspace-cleared", "run", `{"intent":null}`),
		jr(3, "run/workspace-cleared#r", "result", `{"value":{},"error":""}`))

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	f.a.resumeRun(ctx, resumeRunID, 1)

	assert.Empty(t, f.ex.ran(clearWorkspaceScript("/workspace", nil)), "the completed wipe is not run again")
	f.ex.mu.Lock()
	assert.Len(t, f.ex.scripts, 1, "only the step ran: %v", f.ex.scripts)
	f.ex.mu.Unlock()
	assert.Equal(t, string(api.RunSucceeded), f.s.status(resumeRunID))
}

// TestResumeRun_WipeCutOffRunsAgainBeforeAnyStep: only the intent row exists, so
// the wipe may not have finished; it runs again, and before the first step.
func TestResumeRun_WipeCutOffRunsAgainBeforeAnyStep(t *testing.T) {
	f := newRebindFixtureWith(t, wipeClaim(), "k8s-new", wipeRecord(),
		jr(2, "run/workspace-cleared", "run", `{"intent":null}`))

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	f.a.resumeRun(ctx, resumeRunID, 1)

	assert.Equal(t, []int{0}, f.ex.ran(clearWorkspaceScript("/workspace", nil)), "the wipe is the first exec")
	f.ex.mu.Lock()
	assert.Len(t, f.ex.scripts, 2, "wipe, then the step: %v", f.ex.scripts)
	f.ex.mu.Unlock()
	assert.Equal(t, string(api.RunSucceeded), f.s.status(resumeRunID))
}

// TestResumeRun_NoWipeWhenNotRequested: a root volume is wiped only on request.
func TestResumeRun_NoWipeWhenNotRequested(t *testing.T) {
	f := newRebindFixtureWith(t, durableClaim(resumeRunID), "k8s-new", wipeRecord())
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	f.a.resumeRun(ctx, resumeRunID, 1)
	assert.Empty(t, f.ex.ran(clearWorkspaceScript("/workspace", nil)))
}

// TestResumeRun_PooledPodWithoutPoolIsDeleted: a pooled record on an agent with
// no pool must not dereference it at teardown; the pod is deleted instead.
func TestResumeRun_PooledPodWithoutPoolIsDeleted(t *testing.T) {
	rec := podReadyFor(resumeRunID)
	rec.Pooled = true
	f := newRebindFixtureWith(t, durableClaim(resumeRunID), "k8s-new", rec)
	require.Nil(t, f.a.pool)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	f.a.resumeRun(ctx, resumeRunID, 1)

	assert.Equal(t, string(api.RunSucceeded), f.s.status(resumeRunID))
	assert.Empty(t, f.podNames(t))
}

func adoptFixture(t *testing.T, runID string, pods []*corev1.Pod, entries []api.JournalEntry) (*k8sBackend, *fake.Clientset) {
	t.Helper()
	cs := fake.NewSimpleClientset()
	for _, p := range pods {
		_, err := cs.CoreV1().Pods(testVolNS).Create(context.Background(), p, metav1.CreateOptions{})
		require.NoError(t, err)
	}
	s := newTakeoverServer(t)
	a := &K8sAgent{
		cfg:         Config{AgentID: "k8s-new", AgentName: "agent1", Namespace: testVolNS},
		client:      s.client(),
		pm:          NewPodManager(cs, testVolNS, "img"),
		podBindings: newPodBindingSet(),
	}
	j := agentlib.NewJournal(agentlib.NewClientJournalTransport(a.client, a.cfg.AgentID), runID, 1, entries, nil, context.Background())
	b := newK8sBackend(a, runID, "job", claimPodName(runID), "/workspace", nil, metav1.Now())
	b.journal = j
	return b, cs
}

func scopeRow(t *testing.T, key string, n int, pod string) api.JournalEntry {
	t.Helper()
	rec, _ := json.Marshal(scopeRecord{Pod: pod})
	return api.JournalEntry{Seq: int64(n), Key: scopeRecordKey(scopeKeyLabel(key), n), Kind: "scope", Payload: rec}
}

// TestAdoptScopePods_NewestRecordedAttemptWins: attempt 1 was abandoned and its
// pod is gone; attempt 2 made the live pod. It must be adopted, not deleted.
func TestAdoptScopePods_NewestRecordedAttemptWins(t *testing.T) {
	const runID = "run-adopt-00000002"
	key := scopeKey(api.ClaimStep{ScopeID: "lint"})
	b, cs := adoptFixture(t, runID,
		[]*corev1.Pod{scopePodFor("scope-second", runID, key, corev1.PodRunning)},
		[]api.JournalEntry{scopeRow(t, key, 1, "scope-first"), scopeRow(t, key, 2, "scope-second")})

	require.NoError(t, b.adoptScopePods(context.Background()))

	b.scopesMu.Lock()
	e := b.scopes[key]
	b.scopesMu.Unlock()
	require.NotNil(t, e)
	assert.Equal(t, "scope-second", e.name)
	_, err := cs.CoreV1().Pods(testVolNS).Get(context.Background(), "scope-second", metav1.GetOptions{})
	assert.NoError(t, err, "the live pod of the newest attempt is kept")
}

// TestAdoptScopePods_OlderRecordedAttemptIsDeleted: both attempts' pods exist;
// only the newest is kept.
func TestAdoptScopePods_OlderRecordedAttemptIsDeleted(t *testing.T) {
	const runID = "run-adopt-00000003"
	key := scopeKey(api.ClaimStep{ScopeID: "lint"})
	b, cs := adoptFixture(t, runID,
		[]*corev1.Pod{scopePodFor("scope-first", runID, key, corev1.PodRunning), scopePodFor("scope-second", runID, key, corev1.PodRunning)},
		[]api.JournalEntry{scopeRow(t, key, 1, "scope-first"), scopeRow(t, key, 2, "scope-second")})

	require.NoError(t, b.adoptScopePods(context.Background()))

	b.scopesMu.Lock()
	e := b.scopes[key]
	b.scopesMu.Unlock()
	require.NotNil(t, e)
	assert.Equal(t, "scope-second", e.name)
	_, err := cs.CoreV1().Pods(testVolNS).Get(context.Background(), "scope-first", metav1.GetOptions{})
	assert.Error(t, err, "the older recorded pod is deleted")
}

// TestNextScopeRecordKey_ContinuesAfterRecordedAttempts: a successor numbers its
// attempts after the ones the lost owner journaled, and counts up from there.
func TestNextScopeRecordKey_ContinuesAfterRecordedAttempts(t *testing.T) {
	const runID = "run-adopt-00000004"
	key := scopeKey(api.ClaimStep{ScopeID: "lint"})
	hash := scopeKeyLabel(key)
	b, _ := adoptFixture(t, runID, nil, []api.JournalEntry{scopeRow(t, key, 1, "p1"), scopeRow(t, key, 2, "p2")})
	assert.Equal(t, scopeRecordKey(hash, 3), b.nextScopeRecordKey(hash))
	assert.Equal(t, scopeRecordKey(hash, 4), b.nextScopeRecordKey(hash))
	assert.Equal(t, scopeRecordKey(scopeKeyLabel("other"), 1), b.nextScopeRecordKey(scopeKeyLabel("other")))
}

// TestBuildAndCreate_ReplacesOwnLeftoverPod: a zombie created the run's pod
// after a requeue deleted it. A fresh claim of the run removes that leftover
// (it carries the run's label) and creates its own pod.
func TestBuildAndCreate_ReplacesOwnLeftoverPod(t *testing.T) {
	const runID = "run-resume-000000A"
	cs := fake.NewSimpleClientset()
	_, err := cs.CoreV1().Pods(testVolNS).Create(context.Background(), &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: claimPodName(runID), Namespace: testVolNS,
		Labels: map[string]string{labelRunID: runID}, Annotations: map[string]string{"leftover": "yes"},
	}}, metav1.CreateOptions{})
	require.NoError(t, err)
	a := &K8sAgent{cfg: Config{AgentID: "k8s-new", Namespace: testVolNS, PodImage: "img", ShimImage: "shim"}, pm: NewPodManager(cs, testVolNS, "img")}

	res, err := a.buildAndCreate(context.Background(), api.ClaimResponse{RunID: runID}, SidecarSpec{}, nil, nil)

	require.NoError(t, err)
	assert.Equal(t, claimPodName(runID), res.pod.Name)
	got, err := cs.CoreV1().Pods(testVolNS).Get(context.Background(), claimPodName(runID), metav1.GetOptions{})
	require.NoError(t, err)
	assert.NotContains(t, got.Annotations, "leftover", "the pod is the new claim's, not the leftover")
}

// TestBuildAndCreate_NeverTouchesForeignPodOfSameName: the name comes from a
// truncated run ID, so a pod of another run can collide; it is neither deleted
// nor adopted, and the claim fails with the create error.
func TestBuildAndCreate_NeverTouchesForeignPodOfSameName(t *testing.T) {
	const runID = "run-resume-000000B"
	cs := fake.NewSimpleClientset()
	_, err := cs.CoreV1().Pods(testVolNS).Create(context.Background(), &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: claimPodName(runID), Namespace: testVolNS, Labels: map[string]string{labelRunID: "run-resume-0000009"},
	}}, metav1.CreateOptions{})
	require.NoError(t, err)
	a := &K8sAgent{cfg: Config{AgentID: "k8s-new", Namespace: testVolNS, PodImage: "img", ShimImage: "shim"}, pm: NewPodManager(cs, testVolNS, "img")}

	_, err = a.buildAndCreate(context.Background(), api.ClaimResponse{RunID: runID}, SidecarSpec{}, nil, nil)

	require.Error(t, err)
	got, gerr := cs.CoreV1().Pods(testVolNS).Get(context.Background(), claimPodName(runID), metav1.GetOptions{})
	require.NoError(t, gerr)
	assert.Equal(t, "run-resume-0000009", got.Labels[labelRunID])
}

// TestTakeoverLoop_SkipsOwnActiveRun: an orphan this process still drives (its
// heartbeat was late) is not taken over by this process a second time.
func TestTakeoverLoop_SkipsOwnActiveRun(t *testing.T) {
	s := newTakeoverServer(t)
	s.orphans = []api.OrphanedRun{{RunID: "run-a"}}
	active := agentlib.NewRunSet()
	active.Add("run-a")
	resumed := false
	a := newTakeoverAgent(s, func(context.Context, string, int) { resumed = true })
	sem := make(chan struct{}, 2)
	pollOnce(t, a, sem, active, false)

	s.mu.Lock()
	defer s.mu.Unlock()
	assert.Empty(t, s.takeoverCalls, "no takeover of a run this process drives")
	assert.False(t, resumed)
	assert.Equal(t, []string{"run-a"}, active.Snapshot())
	assert.Empty(t, sem)
}

// TestTrackRun_OldDriverExitKeepsNewDriverEntry: when a superseded driver of a
// run exits after a newer driver of the same run started in this process, its
// cleanup leaves the newer driver's active-set entry and pod binding alone.
func TestTrackRun_OldDriverExitKeepsNewDriverEntry(t *testing.T) {
	a := &K8sAgent{podBindings: newPodBindingSet()}
	active := agentlib.NewRunSet()
	untrackOld := a.trackRun(active, "r1")
	a.podBindings.Add("r1", api.PodBinding{PodName: "p-old", PodUID: "u-old"})
	untrackNew := a.trackRun(active, "r1")
	a.podBindings.Add("r1", api.PodBinding{PodName: "p-new", PodUID: "u-new"})

	untrackOld()
	assert.Equal(t, []string{"r1"}, active.Snapshot(), "the new driver's entry survives the old driver's exit")
	assert.Equal(t, "p-new", a.podBindings.Snapshot()["r1"].PodName)

	untrackNew()
	assert.Empty(t, active.Snapshot())
	assert.Empty(t, a.podBindings.Snapshot())
}

// Item C-I2: the next claim of a requeued run reuses the deterministic pod
// name, so the requeue waits until the discarded pod is really gone (a
// scheduled pod needs its grace period) before it puts the run back.
func TestResumeRun_PreReadyWaitsForDiscardedPodBeforeRequeue(t *testing.T) {
	prev := podGonePollInterval
	podGonePollInterval = 10 * time.Millisecond
	t.Cleanup(func() { podGonePollInterval = prev })

	s := newTakeoverServer(t)
	s.setJournal(t, durableClaim(resumeRunID), nil)
	pm := &fakePM{getPod: &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: claimPodName(resumeRunID)}}} // terminating
	a := newTakeoverAgent(s, nil)
	a.pm = pm
	a.exec = &fakeExec{}
	var podAtRequeue *corev1.Pod
	s.onRequeue = func() {
		pm.mu.Lock()
		podAtRequeue = pm.getPod
		pm.mu.Unlock()
	}
	go func() {
		time.Sleep(300 * time.Millisecond)
		pm.mu.Lock()
		pm.getPod = nil // the pod object is gone
		pm.mu.Unlock()
	}()

	a.resumeRun(context.Background(), resumeRunID, 1)

	s.mu.Lock()
	defer s.mu.Unlock()
	assert.Equal(t, []string{resumeRunID}, s.requeued)
	assert.Nil(t, podAtRequeue, "the run is requeued only once its old pod is gone")
}

// Item C-I2: a pooled claim of a requeued run builds its pod under the run's
// deterministic name; the discarded pod of the earlier claim (the run's own,
// by label) is replaced instead of failing the claim.
func TestCreatePoolPod_ReplacesOwnLeftoverPod(t *testing.T) {
	const runID = "run-resume-000000C"
	cs := fake.NewSimpleClientset()
	_, err := cs.CoreV1().Pods(testVolNS).Create(context.Background(), &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: claimPodName(runID), Namespace: testVolNS,
		Labels: map[string]string{labelRunID: runID}, Annotations: map[string]string{"leftover": "yes"},
	}}, metav1.CreateOptions{})
	require.NoError(t, err)
	pool := NewPodPool(cs, testVolNS, NewPodManager(cs, testVolNS, "img"))

	pp, err := pool.createPoolPod(context.Background(), runID, "key", nil, "img", SidecarSpec{}, "shim")

	require.NoError(t, err)
	assert.Equal(t, claimPodName(runID), pp.PodName)
	got, err := cs.CoreV1().Pods(testVolNS).Get(context.Background(), claimPodName(runID), metav1.GetOptions{})
	require.NoError(t, err)
	assert.NotContains(t, got.Annotations, "leftover")
}

// Item C-I2: the run's own leftover pod can take its whole termination grace
// period to disappear; the create keeps retrying for that long (plus a
// margin), not a fixed ten seconds.
func TestBuildAndCreate_WaitsOutTerminatingOwnPod(t *testing.T) {
	prev := ownPodRetryInterval
	ownPodRetryInterval = 5 * time.Millisecond
	t.Cleanup(func() { ownPodRetryInterval = prev })

	const runID = "run-resume-000000D"
	cs := fake.NewSimpleClientset()
	_, err := cs.CoreV1().Pods(testVolNS).Create(context.Background(), &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: claimPodName(runID), Namespace: testVolNS, Labels: map[string]string{labelRunID: runID},
	}}, metav1.CreateOptions{})
	require.NoError(t, err)
	// The deleted pod is still terminating for the next 40 creates.
	var creates int
	cs.PrependReactor("create", "pods", func(clienttesting.Action) (bool, runtime.Object, error) {
		creates++
		if creates <= 41 {
			return true, nil, apierrors.NewAlreadyExists(schema.GroupResource{Resource: "pods"}, claimPodName(runID))
		}
		return false, nil, nil
	})
	a := &K8sAgent{cfg: Config{AgentID: "k8s-new", Namespace: testVolNS, PodImage: "img", ShimImage: "shim"}, pm: NewPodManager(cs, testVolNS, "img")}

	res, err := a.buildAndCreate(context.Background(), api.ClaimResponse{RunID: runID}, SidecarSpec{}, nil, nil)

	require.NoError(t, err)
	assert.Equal(t, claimPodName(runID), res.pod.Name)
}
