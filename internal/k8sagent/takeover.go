package k8sagent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	agentlib "github.com/eirueimi/unified-cd/internal/agent"
	"github.com/eirueimi/unified-cd/internal/api"
	"github.com/eirueimi/unified-cd/internal/dsl"
)

// orphanPollInterval is how often the claim loop looks for durable runs of its
// takeover group whose agent was lost. The claim long poll is shortened to the
// same interval for a durable agent, so the loop is back in time.
const orphanPollInterval = 10 * time.Second

// orphanListLimit bounds one orphan listing; a poll takes over no more runs
// than it has free slots for anyway.
const orphanListLimit = 10

// claimPodName is the deterministic name of a run's claim pod, which is how a
// takeover agent finds it again.
func claimPodName(runID string) string {
	suffix := runID
	if len(suffix) > 16 {
		suffix = suffix[:16]
	}
	return "ucd-run-" + suffix
}

// pollOrphans takes over the durable runs of this agent's takeover group that
// are waiting for an agent, as many as there are free slots in sem (nil = no
// limit). The same sem, wg, activeRuns and pod-binding bookkeeping a claim
// gets applies to a taken-over run, so drain, the concurrency limit and the
// heartbeat treat it like any other.
//
// The run goes into the active set BEFORE the takeover request: takeover
// leaves the run's claim time alone, so a heartbeat that reached the
// controller between the takeover and this agent reporting the run would see an
// old claim that is missing from the reported set and orphan the run again.
func (a *K8sAgent) pollOrphans(ctx, runCtx context.Context, sem chan struct{}, wg *sync.WaitGroup, activeRuns *agentlib.RunSet, detached bool) {
	limit := orphanListLimit
	if sem != nil {
		free := cap(sem) - len(sem)
		if free <= 0 {
			return
		}
		limit = min(limit, free)
	}
	orphans, err := a.client.ListOrphanedRuns(ctx, a.cfg.AgentID, detached, limit)
	if err != nil {
		if ctx.Err() == nil {
			slog.Warn("k8s: listing orphaned runs failed", "error", err, "detached", detached)
		}
		return
	}
	resume := a.resume
	if resume == nil {
		resume = a.resumeRun
	}
	for _, o := range orphans {
		if ctx.Err() != nil {
			return
		}
		// A run this process still drives was flagged while its heartbeat was
		// late; its next heartbeat clears the flag. Taking it over here would
		// start a second driver of the same run.
		if activeRuns.Has(o.RunID) {
			continue
		}
		if sem != nil {
			select {
			case sem <- struct{}{}:
			default:
				return
			}
		}
		release := func() {
			if sem != nil {
				<-sem
			}
		}
		runID := o.RunID
		untrack := a.trackRun(activeRuns, runID)
		resp, err := a.client.TakeoverRun(ctx, a.cfg.AgentID, runID)
		if err != nil {
			untrack()
			release()
			if errors.Is(err, agentlib.ErrTakeoverLost) {
				slog.Info("k8s: another agent took the run over first", "runId", runID)
				continue
			}
			slog.Warn("k8s: takeover failed", "runId", runID, "error", err)
			continue
		}
		slog.Info("k8s: took over run", "runId", runID, "claimEpoch", resp.ClaimEpoch)
		wg.Add(1)
		go func(runID string, epoch int) {
			defer wg.Done()
			defer release()
			defer func() {
				if r := recover(); r != nil {
					slog.Error("k8s: agent panic in takeover", "runId", runID, "panic", r, "stack", string(debug.Stack()))
					defer func() { _ = recover() }()
					a.failRun(runCtx, runID, fmt.Sprintf("agent panic: %v", r))
				}
			}()
			defer untrack()
			resume(runCtx, runID, epoch)
		}(runID, resp.ClaimEpoch)
	}
}

// resumeRun continues a run this agent has just taken over: it reads the
// run's journal, re-binds to the job pod the lost agent left, and hands the run
// to the shared orchestrator, which replays the journal and carries on.
//
// A run whose pod was never journaled as ready has produced no step output, so
// it is cleaned up and put back in the queue instead (requeuePreReady).
func (a *K8sAgent) resumeRun(ctx context.Context, runID string, epoch int) {
	slog.Info("k8s: resuming taken-over run", "runId", runID, "claimEpoch", epoch)

	var resp api.JournalResponse
	var readErr error
	agentlib.RetryUntilSuccess(ctx, func(cc context.Context) error {
		r, err := a.client.GetJournal(cc, a.cfg.AgentID, runID)
		if err == nil {
			resp = r
		}
		readErr = err
		return err
	})
	if readErr != nil {
		// Not the owner any more, or this agent is going away: the run is
		// somebody else's, or waits for the next takeover.
		slog.Warn("k8s: could not read the taken-over run's journal; leaving it", "runId", runID, "error", readErr)
		return
	}
	if resp.AlreadyFinalized {
		slog.Info("k8s: taken-over run is already finalized", "runId", runID)
		return
	}
	j := agentlib.NewJournal(agentlib.NewClientJournalTransport(a.client, a.cfg.AgentID), runID, epoch, resp.Entries, resp.LogOffsets, ctx)
	c, ok := j.Claim()
	if !ok {
		a.failRunJ(ctx, j, runID, "k8s: the run's journal holds no claim snapshot, so it cannot be resumed")
		return
	}
	// fail reports a run that cannot continue, unless the journal has stopped:
	// the run is another agent's then, or this agent is going away.
	fail := func(reason string) {
		if j.Stopped() {
			slog.Info("k8s: taken-over run left for the next owner", "runId", runID, "reason", reason)
			return
		}
		a.failRunJ(ctx, j, runID, reason)
	}

	raw, ready := j.Lookup("run/pod-ready")
	if !ready {
		a.requeuePreReady(ctx, j, runID)
		return
	}
	var rec podReadyRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		fail(fmt.Sprintf("k8s: the run's pod record is unreadable: %v", err))
		return
	}

	pod, err := a.getRunPod(ctx, rec.PodName)
	switch {
	case a.leaveIfRevokedJ(j, runID, err):
		// This agent lost its identity: the run is the next owner's.
		return
	case err != nil && !apierrors.IsNotFound(err):
		fail(fmt.Sprintf("k8s: could not look up the run's pod %s: %v", rec.PodName, err))
		return
	case err != nil || pod.Status.Phase != corev1.PodRunning || pod.DeletionTimestamp != nil ||
		(rec.PodUID != "" && string(pod.UID) != rec.PodUID):
		if err == nil {
			// A pod that is not Running will not run steps again; remove it
			// so it stops holding the run's volumes.
			a.discardRunPod(ctx, runID, rec.PodName)
		} else {
			a.unlockRunVolumes(context.WithoutCancel(ctx), runID)
		}
		fail("k8s: the run's pod was lost while no agent was driving it")
		return
	}

	a.podBindings.Add(runID, api.PodBinding{PodName: pod.Name, PodUID: string(pod.UID)})
	defer func() {
		// Taken over again, or this agent is going away: the pod belongs to the
		// run's next owner.
		if j.Stopped() {
			return
		}
		teardownCtx, cancelTeardown := a.claimPodTeardownContext(ctx)
		defer cancelTeardown()
		var pp *PooledPod
		if rec.Pooled {
			pp = &PooledPod{PodName: pod.Name, PoolKey: pod.Annotations[annoPoolKey], PodUID: string(pod.UID)}
		}
		a.releaseClaimPod(teardownCtx, pod.Name, pp, firstStepContainer(c), func(ctx context.Context) { a.unlockRunVolumes(ctx, runID) })
	}()

	// The lock the lost agent held stays on the PVC until it goes stale; naming
	// the run again keeps it honoured for as long as this run uses the volume,
	// and makes it this agent's to release.
	a.retakeRunVolumes(ctx, runID, pod)

	if err := a.clearWorkspaceIfRequested(ctx, j, c, pod.Name, rec.MountPath, rec.Pooled, rec.RootVolume, rec.Volumes); err != nil {
		fail(err.Error())
		return
	}

	backend := newK8sBackend(a, runID, c.JobName, pod.Name, rec.MountPath, dsl.SidecarContainerNames(c.PodTemplate), metav1.NewTime(rec.ClaimSince))
	backend.podTmpl = c.PodTemplate
	backend.volumePaths = rec.VolumePaths
	backend.volumes = rec.Volumes
	backend.journal = j
	// Sidecar logs resume from the latest line the controller stored, to the
	// second, so a line may repeat but none is skipped.
	for i, name := range backend.sidecarNames {
		if t, ok := resp.SidecarLogSince[dsl.SidecarLogIndex(i)]; ok && !t.IsZero() {
			if backend.sidecarSince == nil {
				backend.sidecarSince = map[string]metav1.Time{}
			}
			backend.sidecarSince[name] = metav1.NewTime(t.Truncate(time.Second))
		}
	}
	if err := backend.adoptScopePods(ctx); err != nil {
		if a.leaveIfRevokedJ(j, runID, err) {
			return
		}
		fail(fmt.Sprintf("k8s: could not re-adopt the run's scope pods: %v", err))
		return
	}

	agentlib.RunClaimDurable(ctx, a.client, a.cfg.AgentID, c, backend, j)
}

// requeuePreReady is the takeover of a run that never journaled its pod as
// ready: no step started, so whatever the lost agent built for it (a partly
// created pod, a pooled pod it had claimed, volume locks) is removed and the
// run goes back in the queue for a fresh claim.
func (a *K8sAgent) requeuePreReady(ctx context.Context, j *agentlib.Journal, runID string) {
	discarded := a.discardRunPod(ctx, runID, claimPodName(runID))
	// The next claim of the run creates its pod under the same deterministic
	// name, so the run goes back to the queue only once the discarded pods are
	// gone (bounded by their grace period); a claim racing a terminating pod
	// would otherwise fail with AlreadyExists.
	a.waitPodsGone(ctx, runID, discarded)
	requeued, err := a.requeueRun(ctx, runID)
	switch {
	case err != nil:
		slog.Warn("k8s: could not requeue a taken-over run whose pod was never ready", "runId", runID, "error", err)
	case !requeued:
		a.failRunJ(ctx, j, runID, "k8s: the run's agent was lost before its pod was ready, and the run could not be put back in the queue")
	default:
		slog.Info("k8s: requeued a taken-over run whose pod was never ready", "runId", runID)
	}
}

// requeueRun asks the controller to requeue the run, retrying transient errors.
func (a *K8sAgent) requeueRun(ctx context.Context, runID string) (bool, error) {
	var requeued bool
	var rerr error
	agentlib.RetryUntilSuccess(ctx, func(cc context.Context) error {
		requeued, rerr = a.client.RequeueRun(cc, a.cfg.AgentID, runID)
		return rerr
	})
	return requeued, rerr
}

// podGonePollInterval is how often waitPodsGone checks. A variable for tests.
var podGonePollInterval = time.Second

// waitPodsGone waits until none of the named pods exists any more, for at
// most the longest of their termination grace periods plus podGoneMargin. A
// pod still there at the deadline is logged; the caller goes on (the next
// claim's create retries over a terminating pod of its own run as well).
func (a *K8sAgent) waitPodsGone(ctx context.Context, runID string, names []string) {
	if len(names) == 0 {
		return
	}
	start := time.Now()
	window := time.Duration(0)
	for {
		var left []string
		for _, n := range names {
			p, err := a.pm.GetPod(ctx, n)
			if apierrors.IsNotFound(err) || (err == nil && p == nil) {
				continue
			}
			left = append(left, n)
			if g := podGraceOf(p); err == nil && g > window {
				window = g
			}
		}
		if len(left) == 0 {
			return
		}
		names = left
		if window == 0 {
			window = defaultPodGracePeriod
		}
		if time.Since(start) >= window+podGoneMargin {
			slog.Warn("k8s: the run's discarded pods are still terminating; requeueing anyway", "runId", runID, "pods", left)
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(podGonePollInterval):
		}
	}
}

// discardRunPod deletes the run's claim pod (by podName) and any pooled pod
// still marked as its own, then releases the run's volume locks. The pods'
// deletion is issued before the locks are released, as at the end of a run.
// It returns the names of the pods whose deletion was issued (or which may
// still exist), for waitPodsGone.
func (a *K8sAgent) discardRunPod(ctx context.Context, runID, podName string) (discarded []string) {
	cleanCtx, cancel := a.claimPodTeardownContext(ctx)
	defer cancel()
	if err := a.pm.DeletePod(cleanCtx, podName); err != nil && !apierrors.IsNotFound(err) {
		slog.Warn("k8s: failed to delete the run's pod", "runId", runID, "pod", podName, "error", err)
		discarded = append(discarded, podName)
	} else if err == nil {
		discarded = append(discarded, podName)
	}
	if pods, err := a.pm.ListPods(cleanCtx, labelRunID+"="+runID); err != nil {
		slog.Warn("k8s: failed to list the run's pods", "runId", runID, "error", err)
	} else {
		for i := range pods.Items {
			p := &pods.Items[i]
			if p.Name == podName || p.Annotations[annoPoolRunID] != runID {
				continue
			}
			if err := a.pm.DeletePod(cleanCtx, p.Name); err != nil && !apierrors.IsNotFound(err) {
				slog.Warn("k8s: failed to delete the run's pooled pod", "runId", runID, "pod", p.Name, "error", err)
			}
			discarded = append(discarded, p.Name)
		}
	}
	a.unlockRunVolumes(cleanCtx, runID)
	return discarded
}

// getRunPod reads the run's pod, retrying errors other than NotFound a few
// times before giving up.
func (a *K8sAgent) getRunPod(ctx context.Context, name string) (*corev1.Pod, error) {
	var pod *corev1.Pod
	var err error
	for attempt := 0; attempt < 5; attempt++ {
		pod, err = a.pm.GetPod(ctx, name)
		if err == nil || apierrors.IsNotFound(err) || isIdentityRevoked(err) {
			return pod, err
		}
		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(time.Second):
		}
	}
	return nil, err
}

// retakeRunVolumes writes the run's lock onto every exclusive volume its pod
// mounts. A lock the previous owner left, or that is already the run's, is
// kept as it is; a lock a live run of another ID holds is only reported, since
// the pod already mounts the volume.
func (a *K8sAgent) retakeRunVolumes(ctx context.Context, runID string, pod *corev1.Pod) {
	names := sortedKeys(heldVolumes([]corev1.Pod{*pod}, a.cfg.AgentName))
	if len(names) == 0 {
		return
	}
	_, contended, err := a.lockExclusive(ctx, names, runID)
	switch {
	case err != nil:
		slog.Warn("k8s: could not take a taken-over run's volume locks again", "runId", runID, "error", err)
	case contended != "":
		slog.Warn("k8s: a taken-over run's volume is locked by another run", "runId", runID, "volume", contended)
	}
}

// unlockRunVolumes releases every volume lock held under runID: each of this
// agent's PVCs (<agentName>.<volume>) whose holder annotation names the run.
func (a *K8sAgent) unlockRunVolumes(ctx context.Context, runID string) {
	if a.kube == nil || a.cfg.AgentName == "" {
		return
	}
	pvcs, err := a.kube.CoreV1().PersistentVolumeClaims(a.cfg.Namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		slog.Warn("k8s: could not list PVCs to release a run's volume locks; they go stale once the run has no live pod", "runId", runID, "error", err)
		return
	}
	prefix := a.cfg.AgentName + "."
	for i := range pvcs.Items {
		pvc := &pvcs.Items[i]
		volume, ok := strings.CutPrefix(pvc.Name, prefix)
		if !ok || pvc.Annotations[annoVolumeHeldBy] != runID {
			continue
		}
		if err := a.unlockVolume(ctx, volume, runID); err != nil {
			slog.Warn("k8s: could not release a volume lock; it goes stale once the run has no live pod", "volume", volume, "runId", runID, "error", err)
		}
	}
}

// newAdoptedScopeEntry is the scope entry for a pod a takeover agent found
// ready: created and waited for, its once already spent, so EnsureScope for the
// key joins the pod instead of creating another. Like any entry it is left
// unclaimed, so CloseScopes deletes the pod when the run ends.
func newAdoptedScopeEntry(podName string) *scopeEntry {
	e := &scopeEntry{abandoned: make(chan struct{}), name: podName, done: true}
	e.once.Do(func() {})
	return e
}

// adoptScopePods re-adopts the scope pods of the run's lost owner. They are
// listed by the run label and grouped by the scopeKey label. Each creation
// attempt of a key is journaled under its own row (scope/<hash>/<n>, see
// scopeRecordKey), and a later attempt can exist beside an abandoned earlier one,
// so for a key the NEWEST recorded pod that still exists and is usable is kept;
// older recorded pods, and any pod with no record, are deleted. A pod with no
// record at all was created by an attempt cut off before it was journaled, so
// no step ever ran in it; a step creates the scope afresh. A kept pod that is not
// Running yet is waited for; one that has finished is deleted.
func (b *k8sBackend) adoptScopePods(ctx context.Context) error {
	list, err := b.a.pm.ListPods(ctx, labelRunID+"="+b.runID)
	if err != nil {
		return fmt.Errorf("list the run's pods: %w", err)
	}
	groups := map[string][]*corev1.Pod{}
	for i := range list.Items {
		p := &list.Items[i]
		hash := p.Labels[scopeKeyLabelKey]
		if hash == "" || p.Name == b.podName {
			continue
		}
		groups[hash] = append(groups[hash], p)
	}
	for hash, pods := range groups {
		byName := map[string]*corev1.Pod{}
		for _, p := range pods {
			byName[p.Name] = p
		}
		recorded := b.recordedScopePods(hash) // oldest first
		var keep *corev1.Pod
		for i := len(recorded) - 1; i >= 0 && keep == nil; i-- {
			p := byName[recorded[i]]
			if p == nil {
				continue
			}
			if key := p.Annotations[scopeKeyAnnotation]; key != "" && b.scopePodUsable(ctx, p) {
				keep = p
			}
		}
		for _, p := range pods {
			if p != keep {
				b.deleteAdoptionLeftover(ctx, p.Name)
			}
		}
		if keep == nil {
			continue
		}
		b.scopesMu.Lock()
		b.scopes[keep.Annotations[scopeKeyAnnotation]] = newAdoptedScopeEntry(keep.Name)
		b.scopesMu.Unlock()
		b.a.podBindings.AddScope(b.runID, api.PodBinding{PodName: keep.Name, PodUID: string(keep.UID)})
	}
	return nil
}

// recordedScopePods returns the pod names journaled for a scope key hash, in
// creation order.
func (b *k8sBackend) recordedScopePods(hash string) []string {
	var out []string
	for n := 1; ; n++ {
		raw, ok := b.journal.Lookup(scopeRecordKey(hash, n))
		if !ok {
			return out
		}
		var rec scopeRecord
		if json.Unmarshal(raw, &rec) == nil && rec.Pod != "" {
			out = append(out, rec.Pod)
		}
	}
}

// scopePodUsable reports whether a recorded scope pod can run steps: it is
// Running, or Pending and becomes Running within the pod start timeout.
func (b *k8sBackend) scopePodUsable(ctx context.Context, p *corev1.Pod) bool {
	switch p.Status.Phase {
	case corev1.PodRunning:
		return p.DeletionTimestamp == nil
	case corev1.PodPending:
		waitCtx, cancel := context.WithTimeout(ctx, b.a.cfg.PodStartTimeoutDuration())
		defer cancel()
		if err := b.a.pm.WaitForPodRunning(waitCtx, p.Name); err != nil {
			slog.Warn("k8s: a re-adopted scope pod did not become ready", "pod", p.Name, "error", err)
			return false
		}
		return true
	default:
		return false
	}
}

func (b *k8sBackend) deleteAdoptionLeftover(ctx context.Context, name string) {
	if err := b.deleteScopePod(ctx, name); err != nil && !apierrors.IsNotFound(err) {
		slog.Warn("k8s: failed to delete a scope pod that is not re-adopted", "pod", name, "error", err)
	}
}
