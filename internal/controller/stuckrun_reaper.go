package controller

import (
	"context"
	"log/slog"
	"time"

	"github.com/eirueimi/unified-cd/internal/api"
	"github.com/eirueimi/unified-cd/internal/metrics"
	"github.com/eirueimi/unified-cd/internal/store"
)

// stuckRunReaperLockKey is the advisory lock key for the stuck-run reaper.
// Distinct from scheduler(0x65786364), approval(0x61707276), cache(0x63616368),
// logArchiver(0x6C6F6761), appSource(0x61707073).
const stuckRunReaperLockKey = int64(0x7374756B) // 'stuk'

// RunStuckRunReaper periodically fails Running runs whose claiming agent has
// died (no heartbeat within staleAfter, or the agent row is gone), so a run
// never hangs forever on agent loss. Leader-elected via an advisory lock so only
// one replica acts. Fails (never re-queues) — re-running partially-executed steps
// could duplicate side effects. Returns immediately if st is nil.
//
// The first sweep runs once, right after a wait of staleAfter from the call
// (see waitReaperStartupGrace); later sweeps follow every interval.
func RunStuckRunReaper(ctx context.Context, st store.Store, interval, staleAfter, grace, takeoverTimeout time.Duration) {
	if st == nil {
		return
	}
	if interval == 0 {
		interval = 30 * time.Second
	}
	if !waitReaperStartupGrace(ctx, staleAfter) {
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	// missingSince tracks, per run, when this leader FIRST saw the run's claiming
	// agent missing from the inventory. See runStuckRunReaperOnce.
	missingSince := map[string]time.Time{}
	for {
		if ctx.Err() != nil {
			return
		}
		metrics.ObservePass("stuck_run_reaper", func() (int, int, error) {
			return runStuckRunReaperOnce(ctx, st, staleAfter, grace, takeoverTimeout, missingSince)
		})
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// waitReaperStartupGrace blocks for grace (the agent-liveness window) before a
// reaper's first sweep, and reports false if ctx ended first.
//
// Liveness is judged from agents.last_seen_at, which only advances while a
// controller is reachable. After a full controller outage (every replica down,
// agents alive and retrying heartbeats) the restarted process sees timestamps
// frozen at the moment the outage began, so a sweep run before agents have had
// a full staleness window to reach it would read healthy agents as dead and
// fail their runs (or their Queued runs as unclaimable). Delaying the first
// sweep by the staleness window gives live agents a chance to heartbeat
// first (the window starts before the listener and any load balancer are
// ready, so the effective time is staleAfter minus start-up/readiness time). A replica that has been up all along is unaffected: its goroutine
// started long ago and heartbeats kept landing on it.
func waitReaperStartupGrace(ctx context.Context, grace time.Duration) bool {
	if grace <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(grace)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// runStuckRunReaperOnce fails one sweep's worth of orphaned runs.
//
// The two ways a run can match are NOT equally trustworthy, and the difference is
// the whole reason for missingSince:
//
//   - a STALE HEARTBEAT is measured silence. The agent had a row, stopped writing
//     to it, and staleAfter has elapsed. Act immediately, as before.
//   - a MISSING ROW is not evidence of anything. The `agents` row is not owned by
//     the process that heartbeats into it: any process holding that agent ID's
//     credential can delete it, and `Agent.Run` deregisters unconditionally at the
//     end of drain — so an ordinary start-before-stop rollout under one agent ID
//     deletes a row a healthy, heartbeating process is using. The predicate has no
//     time component for this branch (an absent row has no timestamp to age), so
//     before this confirmation a healthy agent's run was failed as "agent lost"
//     purely because its row happened to be absent at sweep time. Measured end to
//     end with a plain `docker compose stop` of a duplicate-ID twin: 28.4s of row
//     absence, run failed at claimed_at + 80.089s.
//
// So a missing row must be observed CONTINUOUSLY for staleAfter before it is acted
// on. TouchAgent recreates the row on the next heartbeat (≤ one heartbeat interval),
// which clears the observation; a genuinely dead agent never clears it. The state is
// leader-local and in-memory on purpose: it needs no schema, and losing it on
// leadership change only DELAYS a reap by one confirmation window, which is the safe
// direction. Note this branch is not the one that handles ordinary agent death —
// that is the stale-heartbeat branch at staleAfter — it only handles rows that
// DeleteStaleAgents removed, five minutes after the run was already reaped.
// runStuckRunReaperOnce returns (runs reaped, per-run errors, pass error).
// A rising reap rate means agents are dying; that is a fleet signal, and
// until now it existed only as a log line.
func runStuckRunReaperOnce(ctx context.Context, st store.Store, staleAfter, grace, takeoverTimeout time.Duration, missingSince map[string]time.Time) (int, int, error) {
	release, err := st.AcquireAdvisoryLock(ctx, stuckRunReaperLockKey)
	if err != nil {
		slog.Warn("stuck-run reaper lock", "error", err)
		return 0, 0, err
	}
	if release == nil {
		return 0, 0, nil // Another replica is leader.
	}
	defer release()

	refs, err := st.ListStuckRuns(ctx, staleAfter, grace)
	if err != nil {
		slog.Error("stuck-run reaper list error", "error", err)
		return 0, 0, err
	}

	now := time.Now()
	// Forget runs that are no longer listed with a missing agent row — either the
	// agent came back (its heartbeat or claim poll re-inserted the row) or the run
	// left the Running state. Either way the earlier observation is void and must
	// not accumulate toward a future reap.
	stillMissing := make(map[string]struct{}, len(refs))
	for _, ref := range refs {
		if ref.AgentMissing {
			stillMissing[ref.ID] = struct{}{}
		}
	}
	for id := range missingSince {
		if _, ok := stillMissing[id]; !ok {
			delete(missingSince, id)
		}
	}

	failed, errs := 0, 0
	for _, ref := range refs {
		if ref.AgentMissing {
			first, seen := missingSince[ref.ID]
			if !seen {
				missingSince[ref.ID] = now
				slog.Info("stuck-run reaper: claiming agent has no inventory row; confirming before reaping",
					"runId", ref.ID, "confirmAfter", staleAfter.String())
				continue
			}
			if now.Sub(first) < staleAfter {
				continue // Not yet confirmed; re-check next sweep.
			}
		}
		awaiting, err := orphanRun(ctx, st, ref.ID)
		if err != nil {
			slog.Error("stuck-run reaper: mark failed", "runId", ref.ID, "error", err)
			errs++
			continue
		}
		delete(missingSince, ref.ID)
		if awaiting {
			slog.Warn("stuck-run reaper: durable run awaits takeover (agent lost)", "runId", ref.ID)
			continue
		}
		failed++
		reason := "agent heartbeat stale"
		if ref.AgentMissing {
			reason = "agent inventory row absent for longer than the staleness window"
		}
		slog.Warn("stuck-run reaper: failed orphaned run (agent lost)", "runId", ref.ID, "reason", reason)
	}

	// Fail durable runs no agent of the group took over within the timeout.
	expired, err := st.ListExpiredTakeovers(ctx, takeoverTimeout)
	if err != nil {
		slog.Error("stuck-run reaper: list expired takeovers", "error", err)
		return failed, errs + 1, err
	}
	for _, id := range expired {
		if _, err := st.AppendLog(ctx, id, -1, "stderr", time.Now().UTC(), takeoverExpiredReason); err != nil {
			slog.Error("stuck-run reaper: append takeover-expired reason", "runId", id, "error", err)
		}
		if err := failOrphanedRun(ctx, st, id); err != nil {
			slog.Error("stuck-run reaper: fail expired takeover", "runId", id, "error", err)
			errs++
			continue
		}
		failed++
		slog.Warn("stuck-run reaper: failed durable run nobody took over", "runId", id)
	}
	if failed > 0 {
		slog.Info("stuck-run reaper: failed orphaned runs", "count", failed)
	}
	return failed, errs, nil
}

// takeoverExpiredReason is the run-log line written when a durable run is
// failed because no agent of its group took it over in time.
const takeoverExpiredReason = "agent lost and no agent took the run over"

// orphanRun handles a run whose executing agent is gone. A Running durable run
// is flagged as awaiting takeover (awaiting true) and left Running with its
// steps untouched, so another agent of the group can resume it; any other run
// is failed via failOrphanedRun.
func orphanRun(ctx context.Context, st store.Store, runID string) (awaiting bool, err error) {
	awaiting, err = st.MarkRunAwaitingTakeover(ctx, runID)
	if err != nil {
		return false, err
	}
	if awaiting {
		return true, nil
	}
	return false, failOrphanedRun(ctx, st, runID)
}

// failOrphanedRun marks a run Failed and cascade-cancels its call: descendants
// — the shared semantics for a run whose executing agent process is gone.
// Used by the stuck-run reaper (heartbeat loss / agent deleted) and the agent
// reconcile endpoint (restart with the same ID / force shutdown). Failed, not
// re-queued: re-running partially-executed steps could duplicate side effects.
// MarkRunFinished also releases the run's mutex/semaphore locks, so it must be
// called per-run rather than via a bulk UPDATE.
func failOrphanedRun(ctx context.Context, st store.Store, runID string) error {
	// Terminalize the run's in-flight steps BEFORE failing the run, while the
	// run is still listable by the reaper: a transient error here is then
	// retried on the next tick instead of leaving a step stuck showing Running
	// under an already-Failed run (which the reaper would never re-list).
	if _, err := st.MarkRunStepsInterrupted(ctx, runID); err != nil {
		return err
	}
	if err := st.MarkRunFinished(ctx, runID, api.RunFailed); err != nil {
		return err
	}
	// An orphaned parent should not leave its call: children running/queued.
	cancelDescendantRuns(ctx, st, runID)
	return nil
}
