package k8sagent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"runtime"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	agentlib "github.com/eirueimi/unified-cd/internal/agent"
	"github.com/eirueimi/unified-cd/internal/api"
	"github.com/eirueimi/unified-cd/internal/dsl"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// logAutoFlushInterval is how often a step's stdout/stderr LogPushers (and a
// user sidecar's log pump) are flushed while still running, so sparse output
// appears in the WebUI before the step/pump completes (mirrors the host
// agent's streaming behavior). Named for what it governs now that stdout has
// its own LogPusher too — it used to be stderr-only, back when stdout shipped
// synchronously per line and needed no flush timer of its own. It is a var
// (not a const) so tests can shorten it.
var logAutoFlushInterval = 2 * time.Second

// podManager and stepExecutor are the narrow slices of *PodManager / *Executor
// that K8sAgent depends on. Interfaces (satisfied by the concrete types) make
// pod-lifecycle and exec paths unit-testable with fakes.
type podManager interface {
	CreatePod(ctx context.Context, pod *corev1.Pod) (*corev1.Pod, error)
	WaitForPodRunning(ctx context.Context, name string) error
	DeletePod(ctx context.Context, name string) error
	ListPods(ctx context.Context, labelSelector string) (*corev1.PodList, error)
	GetPod(ctx context.Context, name string) (*corev1.Pod, error)
}

type stepExecutor interface {
	ExecStep(ctx context.Context, podName, container, script string, shell []string, env []string, stdout, stderr io.Writer) (int, error)
	ExecStepArgv(ctx context.Context, podName, container string, argv []string, stdout, stderr io.Writer) (int, error)
}

// K8sAgent is an agent that claims Runs from the master and executes them inside a Kubernetes Pod.
type K8sAgent struct {
	cfg    Config
	client *agentlib.Client
	pm     podManager
	exec   stepExecutor
	pool   *PodPool
	// dispatch executes one claimed run. Defaults to executeRun; overridable in
	// tests to exercise the claim loop's drain/concurrency without a pod backend.
	dispatch func(ctx context.Context, c api.ClaimResponse)
	// resume continues one durable run taken over from a lost agent. Defaults to
	// resumeRun; overridable in tests to exercise the takeover loop without a
	// cluster.
	resume func(ctx context.Context, runID string, epoch int)
	// groupStamped is set once a claim carrying this agent's agentName and
	// capabilities has been answered, so the controller holds this agent's
	// takeover group. The orphan poll waits for it: an agent whose row was
	// recreated without the group would otherwise be offered no orphans.
	groupStamped atomic.Bool

	// identityRevoked is set on the first sign that the API server no longer
	// accepts this agent's credentials (noteIdentityRevoked); stopClaims, set
	// by Run, then ends the claim loops.
	identityRevoked atomic.Bool
	revokeOnce      sync.Once
	stopMu          sync.Mutex
	stopClaims      context.CancelFunc

	// podBindings tracks, for every run this process currently has in
	// flight, the Pod (name + UID) executing it — see podbindings.go. A
	// struct field (not a Run()-local, unlike activeRuns) because
	// executeRun, which learns the Pod's identity, and k8sClaimLoop, which
	// owns the claim's lifecycle, are different methods that both need it;
	// Run() only ever reads it (via Snapshot, for the heartbeat).
	podBindings *podBindingSet

	// kube is the clientset PVC provisioning (applyVolumes) runs against. It is
	// the pool's own client, so it targets the same cluster and namespace as
	// every pod this agent creates.
	kube kubernetes.Interface
	// volMu serialises choosing a free volume and creating the pod that mounts
	// it (see createClaimPod) within this process. Exclusion against another
	// replica is the PVC lock's job (volumes_lock.go), not this mutex's.
	volMu sync.Mutex
	// drain is Run's claim context: it is cancelled when the agent starts
	// draining. A run still waiting for a volume gives up then (createClaimPod),
	// where a run that already holds its volumes is left to finish. Set once by
	// Run before any claim loop starts; nil (never drains) when executeRun is
	// called directly.
	drain context.Context
	// lockGraceOverride replaces defaultVolumeLockGrace when positive. Tests only.
	lockGraceOverride time.Duration
	// clock replaces time.Now for the volume reclaim grace when set. Tests only.
	clock func() time.Time
	// volumeStats caches the latest in-pod measurement of each named volume
	// (see measureVolumes). It is written by runs and read by the heartbeat.
	volumeStats volumeReadings
	// volState is the volume set the controller delivered (volumes_apply.go).
	volState volumeState
	// volGate remembers which volumes the claim gate is withholding, to log
	// each transition once (volume_gate.go).
	volGate k8sVolumeGate
}

// k8sAgentCapabilities reports what the k8s agent can execute: it always
// builds a Kubernetes Pod, and that pod always has a runnable container.
// securitycontext is deliberately not listed: Kubernetes honours every
// securityContext field by construction, and the controller adds it to any
// agent that advertises pod (dsl.NormalizeCapabilities). Advertising it
// explicitly would make a new k8s agent fail registration against an older
// controller that does not know the name.
//
// podtemplate IS listed, for the opposite reason: the agent builds named
// templates only from the controller's snapshot, so a new agent against an
// older controller (which sends only the template name) must be refused. That
// controller rejects the registration with `unknown capability: podtemplate`,
// which enforces "upgrade the controller first".
//
// durable is added when the agent journals its runs for takeover
// (Config.DurableEnabled). A controller that predates durable runs refuses the
// unknown capability, which enforces "upgrade the controller first" the same
// way podtemplate does.
func k8sAgentCapabilities(durable bool) []string {
	caps := []string{dsl.CapPod, dsl.CapContainer, dsl.CapPodTemplate}
	if durable {
		caps = append(caps, dsl.CapDurable)
	}
	return caps
}

// takeoverAgentName is the agent name sent to the controller to place this
// agent in a takeover group: the configured agentName when durable runs are
// enabled, "" (not eligible) otherwise.
func (a *K8sAgent) takeoverAgentName() string {
	if !a.cfg.DurableEnabled() {
		return ""
	}
	return a.cfg.AgentName
}

// NewK8sAgent creates a new K8sAgent.
func NewK8sAgent(cfg Config, agentClient *agentlib.Client, pm *PodManager, exec *Executor, pool *PodPool) *K8sAgent {
	a := &K8sAgent{cfg: cfg, client: agentClient, pm: pm, exec: exec, pool: pool, podBindings: newPodBindingSet()}
	if pool != nil {
		a.kube = pool.client
		pool.limitFor = func(pt *dsl.JobPodTemplate) (resource.Quantity, bool) { return resolveWorkspaceSizeLimit(a.cfg, pt) }
	}
	a.dispatch = a.executeRun
	a.resume = a.resumeRun
	return a
}

// Run executes the agent's main loop.
// After registering with the master server, it continuously claims and executes Runs.
// Continues until the context is cancelled.
func (a *K8sAgent) Run(parent context.Context) error {
	host, _ := os.Hostname()
	labels := appendLabelIfMissing(a.cfg.Labels, "kubernetes")
	// ctx is the claim context: it ends on shutdown (parent) and when the
	// agent's identity is revoked (noteIdentityRevoked).
	ctx, stopClaims := context.WithCancel(parent)
	defer stopClaims()
	a.stopMu.Lock()
	a.stopClaims = stopClaims
	a.stopMu.Unlock()
	if a.identityRevoked.Load() {
		stopClaims()
	}
	a.drain = ctx

	if err := a.client.Register(ctx, api.AgentRegisterRequest{
		AgentID:  a.cfg.AgentID,
		Hostname: host,
		OS:       runtime.GOOS + "/k8s",
		Labels:   labels,
		// Same build variable the host agent reports (both binaries are
		// stamped from the same release tag), so `GET /api/v1/agents` shows a
		// version for k8s agents too instead of an empty string.
		Version:      agentlib.Version,
		Capabilities: k8sAgentCapabilities(a.cfg.DurableEnabled()),
		AgentName:    a.takeoverAgentName(),
		// No volumes and VolumesKnown false: the controller has not told this
		// agent its set yet; the first heartbeat follows immediately.
	}); err != nil {
		return err
	}

	// Restore adopts only POOLED pods. A per-run claim pod that outlived the
	// previous process needs no adopting: nothing about volume occupancy lives
	// in this process, because it is read from the pods' labels on every claim
	// (BusyVolumes).
	if err := a.pool.Restore(ctx, a.client); err != nil {
		slog.Warn("k8s: pool restore failed, continuing without pool", "error", err)
	}
	slog.Info("k8s agent registered", "agentId", a.cfg.AgentID, "labels", labels)

	// Fail runs a previous process incarnation left behind BEFORE claiming
	// anything (e.g. the Deployment's pod was replaced mid-run): the restarted
	// agent re-registers under the same ID and resumes heartbeating, so the
	// stuck-run reaper never sees those runs as orphaned. Retried until it
	// succeeds — claiming with unreconciled orphans would leave them Running
	// forever, and failing fatally would just crash-loop the pod.
	for {
		count, err := a.client.ReconcileRuns(ctx, a.cfg.AgentID)
		if err == nil {
			if count > 0 {
				slog.Warn("k8s: failed orphaned runs left by previous agent process", "count", count)
			}
			break
		}
		slog.Warn("k8s: reconcile orphaned runs failed; retrying", "error", err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}

	// ctx is the claim context: cancelled on shutdown to stop new claims. runCtx
	// outlives it so in-flight runs can drain; DrainTimeout (0 = wait forever)
	// bounds the drain window. Mirrors the host agent (internal/agent/agent.go).
	runCtx, runCancel := context.WithCancel(context.Background())
	defer runCancel()
	go func() {
		select {
		case <-ctx.Done():
		case <-runCtx.Done():
			return
		}
		d := a.cfg.DrainTimeoutDuration()
		// A revoked agent cannot drive its runs any more: it gives them a
		// short time to leave on their own, then abandons them (a stopped
		// journal leaves a durable run for takeover).
		if a.identityRevoked.Load() && (d <= 0 || d > revokedLeaveGrace) {
			d = revokedLeaveGrace
		}
		if d <= 0 {
			return
		}
		timer := time.NewTimer(d)
		defer timer.Stop()
		select {
		case <-timer.C:
			runCancel()
		case <-runCtx.Done():
		}
	}()

	// activeRuns tracks the run IDs this process currently has in flight, so
	// the heartbeat below can report them to the controller (foundation for
	// the controller's lost-claim reconcile). Shared across every dispatch
	// goroutine below.
	activeRuns := agentlib.NewRunSet()

	// Heartbeat bound to runCtx (not ctx): a drain must not stop heartbeats, or
	// the stuck-run reaper would fail a healthy draining run after staleAfter.
	// Joined before Run returns so no beat outlives Run.
	hbDone := agentlib.StartHeartbeatKicked(runCtx, a.client, a.cfg.AgentID, agentlib.DefaultHeartbeatInterval, a.buildHeartbeat(activeRuns.Snapshot), func(resp *api.HeartbeatResponse) { a.onHeartbeat(runCtx, resp) }, a.podBindings.Kicks())
	go a.runPodGC(runCtx, time.Minute)

	// Concurrency gates: MaxConcurrent for normal runs; a SEPARATE
	// MaxDetachedConcurrent pool for detached (spec.detached) runs so a detached
	// orchestrator's call: wait never holds a normal semaphore token. 0/unset
	// defaults to 16 (detached claimable out of the box); a negative value
	// disables the pool.
	// (positive MaxConcurrent -> semaphore; negative -> unlimited; Validate 0->100.)
	var sem chan struct{}
	if a.cfg.MaxConcurrent > 0 {
		sem = make(chan struct{}, a.cfg.MaxConcurrent)
	}
	dmax := a.cfg.MaxDetachedConcurrent
	if dmax == 0 {
		dmax = 16
	}
	if dmax < 0 {
		dmax = 0
	}
	var detSem chan struct{}
	if dmax > 0 {
		detSem = make(chan struct{}, dmax)
	}

	var wg sync.WaitGroup     // in-flight dispatched runs
	var loopWG sync.WaitGroup // the claim loops themselves
	loopWG.Add(1)
	go func() {
		defer loopWG.Done()
		a.k8sClaimLoop(ctx, runCtx, labels, sem, &wg, activeRuns, false)
	}()
	if dmax > 0 {
		loopWG.Add(1)
		go func() {
			defer loopWG.Done()
			a.k8sClaimLoop(ctx, runCtx, labels, detSem, &wg, activeRuns, true)
		}()
	}
	loopWG.Wait()

	// Stop claiming; wait for in-flight runs to drain (bounded by DrainTimeout),
	// then stop and join the heartbeat before returning.
	wg.Wait()
	runCancel()
	<-hbDone

	// ctx is cancelled; deregister on a fresh context so the master drops us
	// immediately instead of waiting for heartbeat staleness.
	deregCtx, deregCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer deregCancel()
	if err := a.client.Deregister(deregCtx, a.cfg.AgentID); err != nil {
		slog.Warn("k8s: deregister failed", "agentId", a.cfg.AgentID, "error", err)
	} else {
		slog.Info("k8s agent deregistered", "agentId", a.cfg.AgentID)
	}
	if a.identityRevoked.Load() && parent.Err() == nil {
		return ErrIdentityRevoked
	}
	return parent.Err()
}

// k8sClaimLoop claims runs for one pool until ctx is cancelled. sem gates
// concurrency (nil = ungated); detached selects the claim kind (ClaimDetached vs
// Claim) so the normal and detached pools draw from independent semaphores. wg
// tracks in-flight dispatched runs (shared across both pools so drain waits for
// all), and activeRuns feeds the heartbeat.
func (a *K8sAgent) k8sClaimLoop(ctx, runCtx context.Context, labels []string, sem chan struct{}, wg *sync.WaitGroup, activeRuns *agentlib.RunSet, detached bool) {
	// A durable agent also takes over runs a lost agent of its group left behind
	// (takeover.go), at most every orphanPollInterval. The claim long poll is
	// shortened to the same interval, so the loop comes back here in time.
	claimWait := "30s"
	if a.cfg.DurableEnabled() {
		claimWait = fmt.Sprintf("%ds", int(orphanPollInterval/time.Second))
	}
	var lastOrphanPoll time.Time
	for {
		if ctx.Err() != nil {
			return
		}
		if a.cfg.DurableEnabled() && a.groupStamped.Load() && time.Since(lastOrphanPoll) >= orphanPollInterval {
			lastOrphanPoll = time.Now()
			a.pollOrphans(ctx, runCtx, sem, wg, activeRuns, detached)
		}
		if sem != nil {
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				return
			}
		}
		var resp api.ClaimResponse
		var err error
		if detached {
			resp, err = a.client.ClaimDetached(ctx, a.cfg.AgentID, claimWait, labels)
		} else {
			// The volumes this agent declares, and the exclusive ones a live pod
			// holds (empty for an agent that declares none).
			req := a.claimRequest(ctx)
			// Always send the capability set, volumes or not: a heartbeat can
			// recreate this agent's row without it, and this poll is what puts
			// pod back so the row can claim the runs only this agent can run.
			req.Capabilities = k8sAgentCapabilities(a.cfg.DurableEnabled())
			req.AgentName = a.takeoverAgentName()
			resp, err = a.client.Claim(ctx, a.cfg.AgentID, claimWait, labels, req)
			if err == nil {
				a.groupStamped.Store(true)
			}
		}
		if err != nil {
			if sem != nil {
				<-sem
			}
			slog.Error("claim error", "error", err, "detached", detached)
			select {
			case <-ctx.Done():
				return
			case <-time.After(2 * time.Second):
			}
			continue
		}
		if resp.RunID == "" {
			if sem != nil {
				<-sem
			}
			continue
		}
		wg.Add(1)
		go func(c api.ClaimResponse) {
			defer wg.Done()
			if sem != nil {
				defer func() { <-sem }()
			}
			// Defense-in-depth: a.dispatch has its own error handling, but a panic
			// anywhere in that call graph would otherwise crash the whole agent
			// process and take every other in-flight run down with it. Recover here
			// and fail just this run (mirrors the host agent's executeRun guard).
			defer func() {
				if r := recover(); r != nil {
					slog.Error("k8s: agent panic in dispatch", "runId", c.RunID, "panic", r, "stack", string(debug.Stack()))
					// An inner recover so a panic INSIDE failRun can't re-crash this goroutine.
					defer func() { _ = recover() }()
					a.failRun(runCtx, c.RunID, fmt.Sprintf("agent panic: %v", r))
				}
			}()
			// Enrolled/retired around dispatch so the heartbeat reports this run as
			// active for its whole execution (defers run LIFO regardless of outcome).
			// a.podBindings' entry for c.RunID (added inside executeRun, once
			// its Pod is known) must not outlive the claim either — a stale
			// binding for a run this process no longer owns would otherwise
			// linger in every heartbeat until the next Add overwrites it, so
			// trackRun's cleanup removes both in the same step.
			defer a.trackRun(activeRuns, c.RunID)()
			a.dispatch(runCtx, c)
		}(resp)
	}
}

// executeRun is the k8s agent's thin wrapper over the shared orchestration
// loop (agentlib.RunClaim, internal/agent/orchestrator.go): it handles the
// things only the k8s agent needs to decide before the shared loop can run —
// acquiring (or building) this claim's Pod, waiting for it to be Running, and
// clearing the workspace for a reused pooled pod — then constructs
// k8sBackend (the ExecBackend seam for this pod) and hands off to RunClaim
// for everything else (secrets fetch, cancellation, step dispatch, finally,
// output promotion, FinishRun).
func (a *K8sAgent) executeRun(ctx context.Context, c api.ClaimResponse) {
	slog.Info("k8s: executing Run", "runId", c.RunID, "job", c.JobName)

	// j journals a durable run (nil otherwise; every Journal method is then a
	// no-op). A fresh claim builds it with nil entries: the controller already
	// wrote seq 0 (the claim snapshot), so appending starts at seq 1. ctx is the
	// run context, which ends with the agent's drain timeout or shutdown; the
	// journal stops then, and a stopped journal means the run is left for a
	// takeover: this agent writes nothing more for it and tears nothing down.
	var j *agentlib.Journal
	if c.Durable {
		j = agentlib.NewJournal(agentlib.NewClientJournalTransport(a.client, a.cfg.AgentID), c.RunID, c.ClaimEpoch, nil, nil, ctx)
	}
	// fail reports a claim that could not begin executing, unless the journal
	// has stopped (taken over, or this agent is going away): the new owner
	// decides what happens to the run then.
	fail := func(reason string) {
		if j.Stopped() {
			slog.Info("k8s: durable run left for takeover", "runId", c.RunID, "reason", reason)
			return
		}
		a.failRunJ(ctx, j, c.RunID, reason)
	}
	// leaveForTakeover is the one rule for an Unauthorized reply from the API
	// server on a durable run: this agent has lost its identity (its pod was
	// deleted), which is agent loss, not a fault of the run. The journal is
	// marked lost so that nothing more is reported and no pod is torn down;
	// the successor requeues the run (nothing ran yet) or re-binds to the pod
	// (journaled as ready). It reports whether the run was left.
	leaveForTakeover := func(err error) bool {
		return a.leaveIfRevokedJ(j, c.RunID, err)
	}

	if c.Native {
		fail("native: true jobs are host-only; the k8s agent cannot run them")
		return
	}

	// Backstop for jobs stored before apply-time validation existed: no step
	// may exec into the artifact sidecar (it holds the object-store
	// credentials) or the exited shim init container.
	if name, ctr, bad := forbiddenTargetStep(c); bad {
		fail(fmt.Sprintf("k8s: step %q targets container %q, which is reserved for the agent (the artifact sidecar holds the object-store credentials; ucd-shim has exited before steps run); no step may run in it. Re-apply the job with container: %q or a podTemplate container", name, ctr, dsl.PrimaryContainerName))
		return
	}
	// The pod policies (podpolicy.go): podTemplatePolicy on the controller's
	// snapshot, jobPodPolicy on the job's own content. Checked before the pool,
	// any volume lock and BuildPod: a reused pod is handed out without BuildPod,
	// and a refused run must neither wait for nor take a volume.
	if err := a.checkClaimPodPolicy(c.PodTemplate); err != nil {
		fail(err.Error())
		return
	}
	// Job-chosen mount paths are mounted into the artifact sidecar too; no
	// jobPodPolicy setting allows a path over its binaries or credentials.
	if err := CheckClaimMountPaths(c.PodTemplate, a.workspaceMount(c.PodTemplate), c.Volumes); err != nil {
		fail(err.Error())
		return
	}

	// Capture the claim's start time up front, before pod acquisition. The
	// sidecar log pump uses it as GetLogs' SinceTime so a reused pooled pod
	// (whose sidecar containers are never restarted between runs) replays only
	// THIS run's sidecar output, not a previous claim's history.
	claimSince := metav1.Now()

	usePool := c.PodTemplate != nil && c.PodTemplate.Reuse

	// A pooled pod's volumes are fixed when it is created, and successive runs
	// need different ones. Apply-time validation refuses the combination; this
	// is the backstop for a claim that arrives with both anyway, and it must
	// fail rather than quietly run without the volumes it was routed for.
	if usePool && len(c.Volumes) > 0 {
		fail("k8s: spec.volumes cannot be combined with podTemplate.reuse: a reused pod keeps the volumes it was created with, which contradicts a volume's lifecycle")
		return
	}

	var pooledPod *PooledPod
	var podName string
	podReady := false
	var podUID string
	var volumePaths map[string]string
	var volumeMounts []PodVolume
	rootVolume := false

	if usePool {
		pp, err := a.pool.ClaimPod(ctx, c.RunID, c.PodTemplate, a.cfg.PodImage,
			SidecarSpec{Image: a.cfg.SidecarImage, ControllerURL: a.cfg.Server}, a.cfg.ShimImage)
		if err != nil {
			if leaveForTakeover(err) {
				return
			}
			fail(fmt.Sprintf("k8s: failed to acquire Pod: %v", err))
			return
		}
		pooledPod = pp
		podName = pp.PodName
		podUID = pp.PodUID
		// Record the run/Pod binding as soon as the Pod is known — CreatePod
		// (inside pool.ClaimPod, above) already returned, so pp.PodUID is the
		// real API-server UID, not a placeholder. Deliberately BEFORE
		// awaitPodRunning below: the presign endpoint only needs to know
		// which Pod is allowed to ask, not whether it has started yet. Adding the
		// binding also kicks the heartbeat loop, so the controller learns it
		// now instead of at the next tick; until it does, the sidecar's first
		// request would be answered 409 binding-pending.
		a.podBindings.Add(c.RunID, api.PodBinding{PodName: pp.PodName, PodUID: pp.PodUID})
		defer func() {
			// Taken over, or this agent is going away with the run left for
			// takeover: the pod belongs to the run's next owner.
			if j.Stopped() {
				return
			}
			teardownCtx, cancelTeardown := a.claimPodTeardownContext(ctx)
			defer cancelTeardown()
			if !podReady {
				// The pod never reached Running; do not return a possibly-wedged
				// pod to the idle pool — delete it so the pool re-creates next time.
				if err := a.pm.DeletePod(teardownCtx, podName); err != nil {
					slog.Warn("k8s: failed to delete not-ready pooled Pod", "pod", podName, "error", err)
				}
				return
			}
			a.releaseClaimPod(teardownCtx, podName, pooledPod, firstStepContainer(c), nil)
		}()
	} else {
		claimed, err := a.createClaimPod(ctx, c)
		if err != nil {
			if errors.Is(err, errRunTerminalWhileWaiting) {
				slog.Info("k8s: run became terminal while waiting for its volumes; abandoning", "runId", c.RunID)
				return
			}
			if leaveForTakeover(err) {
				return
			}
			fail(err.Error())
			return
		}
		created := claimed.pod
		volumePaths, rootVolume, volumeMounts = claimed.volumePaths, claimed.rootVolume, claimed.mounts
		podName = created.Name
		podUID = string(created.UID)
		releaseVolumes := claimed.release
		// See the pooled branch's identical call above for why this happens
		// here rather than after awaitPodRunning.
		a.podBindings.Add(c.RunID, api.PodBinding{PodName: created.Name, PodUID: string(created.UID)})
		defer func() {
			// See the pooled branch: no delete and no volume release once the
			// run is left for takeover (the next owner re-takes the locks).
			if j.Stopped() {
				return
			}
			teardownCtx, cancelTeardown := a.claimPodTeardownContext(ctx)
			defer cancelTeardown()
			// The volumes are released after the delete is issued, never
			// before: the pod's label keeps the volume busy while it terminates.
			a.releaseClaimPod(teardownCtx, podName, nil, "", releaseVolumes)
		}()
	}

	masterTerminal, err := a.awaitPodRunning(ctx, podName, c.RunID)
	if err != nil {
		if masterTerminal {
			slog.Info("k8s: run became terminal before pod ready; abandoning", "runId", c.RunID, "pod", podName)
			return
		}
		// Unauthorized means this agent has lost its own identity: its bound
		// service account token is revoked the moment its pod object is deleted
		// (kubectl delete --grace-period=0 --force), which is a moment before the
		// kubelet kills the process. That is agent loss, not a pod that failed to
		// start, so a durable run is left for takeover (which requeues it, since
		// nothing has run) instead of being failed.
		if leaveForTakeover(err) {
			return
		}
		fail(fmt.Sprintf("k8s: run pod did not become ready: %v", err))
		return
	}
	podReady = true

	// Where the pod mounted the workspace: resolved exactly as BuildPod did, so
	// the backend, the volume paths and any wipe name the same directory.
	mountPath := a.workspaceMount(c.PodTemplate)
	mounted := mountedVolumes(mountPath, volumeMounts)

	// Durability starts here: once this row exists a takeover agent re-binds to
	// the pod instead of discarding it and requeueing the run. On a replayed
	// claim the recorded row wins.
	if _, err := agentlib.JournalRecord(ctx, j, "run/pod-ready", "run", func() podReadyRecord {
		return podReadyRecord{
			PodName: podName, PodUID: podUID, Pooled: usePool, MountPath: mountPath,
			VolumePaths: volumePaths, Volumes: mounted, RootVolume: rootVolume, ClaimSince: claimSince.Time,
		}
	}); err != nil {
		if !j.Stopped() {
			fail(fmt.Sprintf("k8s: could not journal the run pod: %v", err))
		}
		return
	}

	// A reused pod outlives its runs, so its workspace holds the previous
	// run's files; a workspace volume may be wiped when the job asks. See
	// clearWorkspaceIfRequested for the rule, shared with a takeover.
	if err := a.clearWorkspaceIfRequested(ctx, j, c, podName, mountPath, usePool, rootVolume, mounted); err != nil {
		if j.Stopped() || leaveForTakeover(err) {
			return
		}
		if usePool {
			// Do not hand a dirty pod back to the idle pool: delete it.
			podReady = false
		}
		fail(err.Error())
		return
	}

	// The run is about to use its volumes, so this is when their headroom is
	// cheapest to read: the pod is up, the mounts are in place and a requested
	// wipe has just happened. Best effort and time-bounded; it never fails the
	// run. It stays off the heartbeat goroutine, which only reads the result.
	// The run is measured again after it ends (below).
	a.measureVolumes(ctx, podName, firstStepContainer(c), mountPath, volumeMounts)
	// A run that gets here on a volume still under minFreeDisk is the probe the
	// gate lets through once a reading is stale: say so in its own log.
	a.warnLowVolumes(ctx, c.RunID, volumeMounts)

	// backend is the seam between the shared step-orchestration loop
	// (agentlib.RunClaim) and this pod's concrete execution environment. Its
	// scope-pod map is torn down at claim end by RunClaim's own deferred
	// b.CloseScopes, mirroring the pre-refactor scopePods defer (RunClaim
	// installs the masker itself via SetMasker after fetching secrets, so
	// this wrapper does neither).
	backend := newK8sBackend(a, c.RunID, c.JobName, podName, mountPath, dsl.SidecarContainerNames(c.PodTemplate), claimSince)
	backend.podTmpl = c.PodTemplate
	backend.volumePaths = volumePaths
	backend.volumes = mounted
	backend.journal = j

	agentlib.RunClaimDurable(ctx, a.client, a.cfg.AgentID, c, backend, j)

	// Measure again now the run is over. The reading above is the headroom the
	// run started with (after a requested wipe it is always near-full), and a
	// run that fills a volume and fails would otherwise never be seen. This one
	// is the figure an alert needs. The pod is still alive: its delete and the
	// volume release are deferred above and have not run. WithoutCancel so a
	// cancelled or timed-out run is measured too; measureVolumes adds its own
	// bound. A dead container just fails the exec and caches nothing.
	if !j.Stopped() {
		a.measureVolumes(context.WithoutCancel(ctx), podName, firstStepContainer(c), mountPath, volumeMounts)
	}
}

// podReadyRecord is the payload of the journaled `run/pod-ready` row: what a
// takeover agent needs to re-bind to the run's pod. It is written once the pod
// is Running, before the workspace is touched or any step starts.
type podReadyRecord struct {
	PodName     string                   `json:"podName"`
	PodUID      string                   `json:"podUid"`
	Pooled      bool                     `json:"pooled"`
	MountPath   string                   `json:"mountPath"`
	VolumePaths map[string]string        `json:"volumePaths,omitempty"`
	Volumes     []agentlib.MountedVolume `json:"volumes,omitempty"`
	// RootVolume is true when a volume is the workspace itself, which a takeover
	// agent needs to decide whether a job's requested wipe still applies.
	RootVolume bool      `json:"rootVolume,omitempty"`
	ClaimSince time.Time `json:"claimSince"`
}

// JournalSecretStrings: the record holds the agent-generated pod name and UID,
// a clock, and volume names and mount paths taken from the claim, which never
// holds a secret value; nothing in it comes from a template or a step output.
func (podReadyRecord) JournalSecretStrings() []string { return nil }

// clearWorkspaceIfRequested is the one place that decides whether a run's
// workspace is wiped before its first step, for a fresh claim and for a takeover
// alike. A reused pooled pod outlives its runs, so its workspace is cleared
// before every run, whatever cleanWorkspace says. A persistent volume at the
// workspace root is wiped only when the job asked (spec 4.10, the one
// deliberate way unified-cd destroys a volume's data); the agent-wide clean flag
// never reaches here, a fresh emptyDir needs no clearing, and volumes below the
// root are other volumes and are left alone. The clear is journaled: one that
// completed is not repeated (a takeover must not wipe what steps wrote), one that
// was cut off runs again. The error carries the message to report.
func (a *K8sAgent) clearWorkspaceIfRequested(ctx context.Context, j *agentlib.Journal, c api.ClaimResponse, podName, mountPath string, pooled, rootVolume bool, mounted []agentlib.MountedVolume) error {
	switch {
	case pooled:
		if err := a.journaledClear(ctx, j, podName, c, mountPath, nil); err != nil {
			return fmt.Errorf("k8s: could not clear the reused Pod's workspace: %w", err)
		}
	case rootVolume && agentlib.ClaimWantsClean(c):
		if err := a.journaledClear(ctx, j, podName, c, mountPath, mounted); err != nil {
			return fmt.Errorf("k8s: could not clear the workspace volume: %w", err)
		}
	}
	return nil
}

// stepDirsCleanupScript removes every step directory under /.ucd/steps (the
// raw, unmasked output of the run's detached steps). The directory itself,
// world-writable with the sticky bit, is kept for the next run. rm exits
// non-zero when an entry could not be removed (a step that ran as another
// user, say), which is how a leak is detected.
const stepDirsCleanupScript = "rm -rf " + detachedStepsDir + "/* " + detachedStepsDir + "/.[!.]* " + detachedStepsDir + "/..?*"

// releaseClaimPod ends a run's claim pod: a pooled pod (pp non-nil, with a pool)
// goes back to the idle pool, any other is deleted. A pooled pod outlives the
// run, so the run's step directories are removed first (in container, the
// run's step container); if that fails the pod is deleted instead of being
// pooled with the run's output in it. A deleted pod takes them with it.
// afterDelete, when set, then runs; it is how volume locks are given back, and
// it must come after the delete is issued.
func (a *K8sAgent) releaseClaimPod(ctx context.Context, podName string, pp *PooledPod, container string, afterDelete func(context.Context)) {
	if pp != nil && a.pool != nil {
		if err := a.removeStepDirs(ctx, podName, container); err != nil {
			slog.Warn("k8s: could not remove the run's step directories from a pooled Pod; deleting it instead of returning it to the pool",
				"pod", podName, "error", err)
			if derr := a.pm.DeletePod(ctx, podName); derr != nil {
				slog.Warn("k8s: failed to delete Pod", "pod", podName, "error", derr)
			}
		} else if err := a.pool.ReleasePod(ctx, pp, true); err != nil {
			slog.Warn("k8s: failed to release Pod", "pod", podName, "error", err)
		}
	} else if err := a.pm.DeletePod(ctx, podName); err != nil {
		slog.Warn("k8s: failed to delete Pod", "pod", podName, "error", err)
	}
	if afterDelete != nil {
		afterDelete(ctx)
	}
}

// removeStepDirs runs stepDirsCleanupScript in the pod.
func (a *K8sAgent) removeStepDirs(ctx context.Context, podName, container string) error {
	exit, err := a.exec.ExecStep(ctx, podName, container, stepDirsCleanupScript, nil, nil, io.Discard, io.Discard)
	if err != nil {
		return err
	}
	if exit != 0 {
		return fmt.Errorf("removing %s/* exited %d", detachedStepsDir, exit)
	}
	return nil
}

// journaledClear runs clearReusedWorkspace once per run across agent restarts
// (journal key `run/workspace-cleared`). Clearing is idempotent, so a clear that
// was cut off is simply run again (ReplayRerun); a clear that completed is not
// repeated, which matters because a takeover must not wipe files steps wrote.
func (a *K8sAgent) journaledClear(ctx context.Context, j *agentlib.Journal, podName string, c api.ClaimResponse, mountPath string, vols []agentlib.MountedVolume) error {
	_, _, err := agentlib.JournalDo(ctx, j, "run/workspace-cleared", "run", agentlib.ReplayRerun, nil,
		func(ctx context.Context, _ json.RawMessage) (struct{}, error) {
			err := a.clearReusedWorkspace(ctx, podName, c, mountPath, vols)
			// A revoked identity is agent loss, not the clear's outcome:
			// stopping the journal here, before JournalDo records a result,
			// leaves the clear open, so the successor runs it again instead
			// of replaying a failure.
			a.leaveIfRevokedJ(j, c.RunID, err)
			return struct{}{}, err
		})
	return err
}

// clearReusedWorkspace empties mountPath in a reused pooled pod, or in a
// workspace volume the job asked to have wiped, before the run's first step,
// dot-prefixed entries included. vols are the volumes mounted into the pod; any
// below mountPath is left alone (see clearWorkspaceScript). It runs in the
// first step's container, since that is the one guaranteed to exist and carry
// the workspace mount. A failure is returned rather than ignored: running on a workspace that
// still holds the previous run's files is exactly what this prevents.
func (a *K8sAgent) clearReusedWorkspace(ctx context.Context, podName string, c api.ClaimResponse, mountPath string, vols []agentlib.MountedVolume) error {
	firstContainer := firstStepContainer(c)
	// nil shell: this is an internal maintenance script (not user-authored
	// run:), so the shim default (["/.ucd/ucd-sh","-c"], POSIX-compatible)
	// is always sufficient regardless of any step's declared shell:.
	script := clearWorkspaceScript(mountPath, vols)
	exit, err := a.exec.ExecStep(ctx, podName, firstContainer, script, nil, nil, io.Discard, io.Discard)
	if err != nil {
		return err
	}
	if exit != 0 {
		return fmt.Errorf("clearing %s exited %d", mountPath, exit)
	}
	return nil
}

// firstStepContainer is the container of the claim's first step: the one
// guaranteed to exist and carry the workspace and volume mounts, so it is where
// maintenance commands run. "" when the claim has no step, which the executor
// reads as the default "job" container.
func firstStepContainer(c api.ClaimResponse) string {
	for _, stage := range c.Stages {
		steps := api.StageSteps(stage)
		if len(steps) > 0 {
			return execContainer(steps[0])
		}
	}
	return ""
}

// claimPodTeardownContext builds the context for the claim Pod's own teardown
// (delete, or release back to the idle pool), which runs from runClaim's
// defers AFTER agentlib.RunClaim — and therefore after RunClaim's own
// teardown window (b.CloseScopes, which handles the claim's SCOPE Pods) has
// already closed.
//
// context.WithoutCancel, because teardown must happen whether the run was
// cancelled, timed out, or the agent is draining — the same reason every
// other post-DAG phase does it. WithTimeout on top of it, because
// WithoutCancel also strips the deadline: this used to be a bare
// context.Background(), so a Kubernetes API server that accepts connections
// and stops answering pinned the claim here forever. No rest.Config.Timeout
// guards it — the same rest.Config drives exec streams and follow-mode log
// reads, which are legitimately long-lived (cmd/k8s-agent/main.go), so a
// client-wide timeout is not available as a fix.
//
// It reuses finallyTimeout rather than introducing a knob of its own, so
// there is exactly one cleanup ceiling for an operator to size. This is the
// FIFTH such window on the Kubernetes agent (see agentlib.DefaultFinallyBudget
// for the four the shared loop owns); the host agent has no equivalent,
// because hostBackend.CloseScopes tears its claim pod down inside window four.
func (a *K8sAgent) claimPodTeardownContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), a.cfg.FinallyTimeoutDuration())
}

// failRun fails a claim that could not begin executing (pod build/create/acquire
// or the run pod never becoming ready). reason is surfaced into the run's own
// logs (stepIndex -1, rendered "System" in the UI) before FinishRun(Failed).
// The log line is best-effort; FinishRun is retried until it lands so the run
// never sits stuck as Running. Mirrors the host agent's Agent.failRun.
// trackRun adds runID to the active set for one driver of the run and returns
// that driver's cleanup, which removes the run from the active set and its pod
// bindings, but only while the entry is still this driver's: a superseded
// driver that exits after a newer driver of the same run started here (a
// takeover or a requeue and re-claim) must not take the newer one's entries
// with it, or the heartbeat would stop reporting a run that is being driven.
func (a *K8sAgent) trackRun(activeRuns *agentlib.RunSet, runID string) func() {
	gen := activeRuns.Add(runID)
	return func() {
		activeRuns.RemoveIf(runID, gen, func() { a.podBindings.Remove(runID) })
	}
}

func (a *K8sAgent) failRun(ctx context.Context, runID, reason string) {
	a.failRunJ(ctx, nil, runID, reason)
}

// failRunJ is failRun for a run driven with journal j: a durable run's
// finish carries the driver's claim epoch, so the controller refuses it when a
// takeover or a requeue has superseded this driver (nil j: no fence).
func (a *K8sAgent) failRunJ(ctx context.Context, j *agentlib.Journal, runID, reason string) {
	slog.Error(reason, "runId", runID)
	_ = a.client.AppendLogBulk(ctx, a.cfg.AgentID, runID, -1, []api.LogAppendRequest{{
		RunID:     runID,
		StepIndex: -1,
		Stream:    "stderr",
		Timestamp: time.Now().UTC(),
		Line:      reason,
	}})
	agentlib.RetryUntilSuccess(ctx, func(cc context.Context) error {
		return agentlib.FinishRunFenced(cc, a.client, a.cfg.AgentID, runID, api.RunFailed, j)
	})
}

// warnRun is failRun's non-fatal twin: it records reason in the agent log and
// in the run's own log (the same step -1 "run level" stream failRun uses), but
// leaves the run's status alone. Used for conditions the operator must see but
// which are not, by design, run-failing — a cache step with no sidecar S3
// credentials being the motivating case.
func (a *K8sAgent) warnRun(ctx context.Context, runID, reason string) {
	slog.Warn(reason, "runId", runID)
	_ = a.client.AppendLogBulk(ctx, a.cfg.AgentID, runID, -1, []api.LogAppendRequest{{
		RunID:     runID,
		StepIndex: -1,
		Stream:    "stderr",
		Timestamp: time.Now().UTC(),
		Line:      reason,
	}})
}

// forbiddenTargetStep returns the first claim step (main DAG or finally,
// parallel included) whose container is a reserved agent container, so a job
// stored before apply-time validation existed still cannot exec into the
// artifact sidecar.
func forbiddenTargetStep(c api.ClaimResponse) (step, container string, found bool) {
	for _, stages := range [][]api.ClaimStage{c.Stages, c.Finally} {
		for _, st := range stages {
			if st.Step != nil && dsl.IsForbiddenStepContainer(st.Step.Container) {
				return st.Step.DisplayName(), st.Step.Container, true
			}
			for i := range st.Parallel {
				if dsl.IsForbiddenStepContainer(st.Parallel[i].Container) {
					return st.Parallel[i].DisplayName(), st.Parallel[i].Container, true
				}
			}
		}
	}
	return "", "", false
}

// awaitPodRunning waits for podName to reach Running, bounded by
// cfg.PodStartTimeoutDuration(), and abortable early if the controller marks the
// run terminal (user cancel or reap) before the pod is ready. Under
// RestartPolicy: Never a Pending/ImagePullBackOff pod never transitions to
// Failed, so without this bound the wait would hang until full agent shutdown.
//
// It returns masterTerminal=true (with a non-nil err) when the wait was aborted
// because the run is already terminal at the controller — the caller must clean
// up the pod but must NOT override the controller's authoritative status.
func (a *K8sAgent) awaitPodRunning(ctx context.Context, podName, runID string) (masterTerminal bool, err error) {
	waitCtx, cancel := context.WithTimeout(ctx, a.cfg.PodStartTimeoutDuration())
	defer cancel()

	// Read the poll interval on this (the caller's) goroutine before spawning the
	// watcher, so a test mutating agentlib.CancelPollInterval concurrently never
	// races the watcher's read (mirrors internal/agent/orchestrator.go:91-100).
	pollInterval := agentlib.CancelPollInterval

	var terminal atomic.Bool
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		ticker := time.NewTicker(pollInterval)
		defer ticker.Stop()
		for {
			select {
			case <-waitCtx.Done():
				return
			case <-ticker.C:
				run, gerr := a.client.GetRun(waitCtx, runID)
				if gerr != nil {
					continue
				}
				if isTerminalRunStatus(run.Status) {
					terminal.Store(true)
					cancel()
					return
				}
			}
		}
	}()

	werr := a.pm.WaitForPodRunning(waitCtx, podName)
	cancel()
	<-watchDone

	if terminal.Load() {
		return true, fmt.Errorf("run %s reached terminal status before pod %s became ready", runID, podName)
	}
	return false, werr
}

// execContainer returns the pod container a step should exec into. After DSL
// normalization the canonical exec target is the flat Container field; an empty
// string means the default container.
func execContainer(s api.ClaimStep) string {
	return s.Container
}

// imageStepEnv returns a fresh env map for a Linux scope pod: the step's env
// plus UNIFIED_AGENT_OS and UNIFIED_WORKSPACE. Always a new map, so callers
// never mutate the claim. The scope pod runs a Linux container image
// regardless of the agent's host OS, so UNIFIED_AGENT_OS is "linux" — not
// the agent process's runtime.GOOS. UNIFIED_WORKSPACE is scopeMountPath
// ("/workspace"), the scope pod's fixed working directory (scopepod.go) —
// these are the defaults a scope pod's creation env falls back to when the
// caller passes no override (e.g. resolveScope's cache/artifact-step path,
// which calls EnsureScope with a nil env); ensureScopePod (backend.go)
// merges the orchestrator's already-expanded extraEnv over this baseline for
// scoped run: steps, so the caller's value still wins there.
func imageStepEnv(step api.ClaimStep) map[string]string {
	env := make(map[string]string, len(step.Env)+2)
	for k, v := range step.Env {
		env[k] = v
	}
	env[agentlib.EnvAgentOS] = "linux"
	env[agentlib.EnvWorkspace] = scopeMountPath
	return env
}

func appendLabelIfMissing(labels []string, label string) []string {
	for _, l := range labels {
		if l == label {
			return labels
		}
	}
	return append(labels, label)
}
