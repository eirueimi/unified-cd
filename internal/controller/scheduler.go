package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/eirueimi/unified-cd/internal/api"
	"github.com/eirueimi/unified-cd/internal/cache"
	"github.com/eirueimi/unified-cd/internal/dsl"
	"github.com/eirueimi/unified-cd/internal/gittemplate"
	"github.com/eirueimi/unified-cd/internal/metrics"
	"github.com/eirueimi/unified-cd/internal/objectstore"
	"github.com/eirueimi/unified-cd/internal/store"
)

// pendingWindow is how many Pending runs one scheduler tick examines. It bounds
// per-tick DB work (each candidate costs a SELECT ... FOR UPDATE), NOT how long a
// run may wait: the window advances across ticks, so every Pending run is examined
// within ceil(backlog / pendingWindow) ticks. Before the window moved, this constant
// was also a hard visibility horizon — a runnable run at backlog position
// pendingWindow+1 was never examined at all while the head stayed blocked.
const pendingWindow = 50

// RunScheduler transitions Pending runs to Queued.
// Only one replica acts as leader at a time via a Postgres advisory lock held on a dedicated connection.
// The lock is acquired once and kept for the goroutine's lifetime; it is released on ctx cancel or error.
func RunScheduler(ctx context.Context, st store.Store, tick time.Duration) {
	if tick == 0 {
		tick = 200 * time.Millisecond
	}
	ticker := time.NewTicker(tick)
	defer ticker.Stop()

	var release func()              // non-nil when this instance is the leader
	var lastScheduleCheck time.Time // time of the last schedule check
	var cursor *store.PendingCursor // position in the Pending sweep; nil = start at the head
	var sweepStart = time.Now()     // when the current full sweep of Pending began
	var sweptFull bool              // this sweep needed more than one window

	defer func() {
		if release != nil {
			release()
		}
	}()

	for {
		select {
		case <-ctx.Done():
			return
		case t := <-ticker.C:
			// Try to acquire the lock if not yet the leader.
			if release == nil {
				var err error
				release, err = st.AcquireSchedulerLock(ctx)
				if err != nil {
					slog.Error("scheduler advisory lock error", "error", err)
					continue
				}
				if release == nil {
					continue // Another replica is leader.
				}
				slog.Info("scheduler became leader")
			}

			// Sweep the Pending set in pendingWindow-sized steps rather than
			// re-examining the same head window every tick. A run blocked on a held
			// mutex is never written at all — tryQueueRun rolls back and leaves it
			// Pending — so a fixed head window is permanently occupied by blocked
			// runs, and a fully runnable run past position pendingWindow is never
			// examined at all for as long as the block lasts.
			n, next, err := st.TransitionPendingToQueuedFrom(ctx, pendingWindow, cursor)
			if err != nil {
				slog.Error("scheduler transition error", "error", err)
				// Release leadership so another replica can take over.
				release()
				release = nil
				cursor = nil
				continue
			}
			if n > 0 {
				slog.Info("scheduler enqueued", "count", n)
			}
			cursor = next
			if next != nil {
				// The window came back full: there are more Pending runs behind it,
				// and the next tick continues from here instead of restarting at the
				// head. Report it — the backlog that produces this state was
				// previously invisible on every surface.
				if !sweptFull {
					sweptFull = true
					slog.Info("scheduler: Pending backlog exceeds one window; sweeping in steps",
						"window", pendingWindow)
				}
			} else if sweptFull {
				slog.Info("scheduler: completed a full sweep of the Pending backlog",
					"duration", time.Since(sweepStart).String())
				sweptFull = false
				sweepStart = time.Now()
			} else {
				sweepStart = time.Now()
			}

			// Run the schedule check once per minute.
			if t.Sub(lastScheduleCheck) >= time.Minute {
				checkAndFireSchedules(ctx, st, t)
				lastScheduleCheck = t
			}
		}
	}
}

// checkAndFireSchedules checks all schedules and creates Runs for those that are due.
// Called every minute while RunScheduler holds the leader lock.
//   - Fires a Run when next ∈ [now-1h, now].
//   - Advances last_fired_at without creating a Run when next < now-1h (missed while down).
//   - Does not update last_fired_at when the due job can't be loaded, when
//     param validation fails, when agentSelector template expansion fails, or
//     on CreateRun failure (allows retry on the next tick in all four cases).
func checkAndFireSchedules(ctx context.Context, st store.Store, now time.Time) {
	schedules, err := st.ListSchedules(ctx)
	if err != nil {
		slog.Warn("checkAndFireSchedules: failed to list schedules", "error", err)
		return
	}
	windowStart := now.Add(-time.Hour)
	for _, sc := range schedules {
		base := windowStart
		if sc.LastFiredAt != nil {
			base = *sc.LastFiredAt
		}
		next, err := dsl.NextCronTime(sc.Cron, base)
		if err != nil {
			slog.Warn("checkAndFireSchedules: invalid cron expression", "schedule", sc.Name, "cron", sc.Cron, "error", err)
			continue
		}
		switch {
		case next.After(now):
			// Not yet due — do nothing.
		case !next.Before(windowStart):
			// next ∈ [windowStart, now] → fire.
			// The job must be loaded before firing: its spec becomes the
			// run's stored SPEC (buildClaimResponse in api_agent.go builds
			// all stages/finally/podTemplate/native from that column, so a
			// run created with an empty spec silently executes no steps),
			// its input defs are needed to resolve/validate params, and
			// dsl.RequiredCaps needs it for capability inference. If the
			// job can't be loaded there is nothing useful to fire, so skip
			// this tick and retry on the next one rather than create an
			// empty-spec run (mirrors the param-validation-failure skip
			// below).
			job, jerr := st.GetJob(ctx, sc.JobName)
			if jerr != nil {
				slog.Warn("checkAndFireSchedules: failed to load job, skipping fire", "schedule", sc.Name, "job", sc.JobName, "error", jerr)
				continue // Do not update last_fired_at — allow retry on the next tick.
			}
			// Parse the job spec once and reuse it for input defs (param
			// resolution), agentSelector expansion, and capability inference —
			// mirrors the API/webhook trigger paths (api_runs.go,
			// api_webhooks.go), which derive all three from a single parse of
			// the stored spec.
			var jobSpec dsl.Spec
			serr := json.Unmarshal(job.Spec, &jobSpec)
			if serr != nil {
				// Best-effort degraded path: the stored spec doesn't even parse
				// as JSON. Unlike the GetJob failure above, the spec bytes
				// exist and are still usable as the run's SPEC (job.Spec is
				// passed to CreateRun as-is), so we still fire rather than
				// skip — but capability inference and agentSelector expansion
				// both need a parsed dsl.Spec, so both degrade to their zero
				// value (nil requiredCaps, nil agentSelector) rather than
				// blocking the fire. A nil agentSelector matches every agent's
				// labels, which is the same best-effort routing this path
				// already used for requiredCaps before this fix.
				slog.Warn("checkAndFireSchedules: failed to parse job spec, firing with best-effort nil caps/selector", "schedule", sc.Name, "job", sc.JobName, "error", serr)
			}
			inputs := jobSpec.Params.Inputs
			params, perr := resolveParams(inputs, sc.Params)
			if perr != nil {
				slog.Warn("checkAndFireSchedules: param validation failed", "schedule", sc.Name, "error", perr)
				continue // Do not update last_fired_at — allow retry on the next tick.
			}
			var requiredCaps []string
			var agentSelector []string
			var displayName string
			runSpec := job.Spec
			if serr == nil {
				var selErr error
				agentSelector, selErr = dsl.ExpandAgentSelector(jobSpec.AgentSelector, params)
				if selErr != nil {
					// Deterministic template error (e.g. malformed {{ }}
					// syntax) — same treatment as the param-validation failure
					// above: retrying without a spec/schedule fix won't help,
					// so skip this tick and leave last_fired_at untouched
					// rather than fire with a broken selector. This mirrors
					// the API/webhook trigger paths, which reject the request
					// outright (400) instead of creating the Run.
					slog.Warn("checkAndFireSchedules: agentSelector expansion failed", "schedule", sc.Name, "error", selErr)
					continue // Do not update last_fired_at — allow retry on the next tick.
				}
				// A selector element that expanded to an empty key or value
				// (e.g. "pool:" when the schedule does not define the param a
				// "pool:{{ .Params.pool }}" template needs) can never match an
				// agent label: firing would deterministically produce a run
				// the queued-run reaper fails after its grace period — once
				// per fire, forever, until the schedule or job is fixed. Skip
				// the fire loudly instead (mirroring the agent's "cache key
				// expanded to empty; skipping" precedent). The API/webhook
				// paths intentionally keep creating such runs: there the
				// caller sees the Queued run immediately, while a schedule is
				// unattended.
				if bad, ok := degenerateSelectorElement(agentSelector); ok {
					slog.Warn("checkAndFireSchedules: agentSelector element expanded empty; skipping fire",
						"schedule", sc.Name, "element", bad)
					continue // Do not update last_fired_at — warn again next tick.
				}
				// Deterministic template error, same treatment as the
				// agentSelector expansion failure just above: retrying
				// without a job fix won't help, so skip this tick rather
				// than fire with a broken displayName template.
				var dnErr error
				displayName, dnErr = expandRunDisplayName(jobSpec.DisplayName, params)
				if dnErr != nil {
					slog.Warn("checkAndFireSchedules: displayName expansion failed", "schedule", sc.Name, "error", dnErr)
					continue // Do not update last_fired_at — allow retry on the next tick.
				}
				runSpec, err = prepareRunSpec(job.Spec, params)
				if err != nil {
					slog.Warn("checkAndFireSchedules: secret name resolution failed", "schedule", sc.Name, "error", err)
					continue
				}
				// Snapshot the named PodTemplate before inferring routing, as the
				// API and webhook paths do. A missing template or an invalid
				// container reference is a deterministic job error, so skip the
				// fire and leave last_fired_at untouched; the schedule fires
				// once the template is declared.
				runSpec, err = resolvePodTemplate(ctx, st, runSpec, &jobSpec)
				if err != nil {
					slog.Warn("checkAndFireSchedules: podTemplate resolution failed, skipping fire", "schedule", sc.Name, "job", sc.JobName, "error", err)
					continue
				}
				requiredCaps = dsl.RequiredCaps(jobSpec)
			}
			scheduledAt := next
			_, err := st.CreateRun(ctx, sc.JobName, params, runSpec, agentSelector, requiredCaps, "schedule:"+sc.Name, displayName, store.RunOrigin{Trigger: api.TriggerSchedule, JobLabels: job.Labels, JobAnnotations: job.Annotations, ScheduledAt: &scheduledAt})
			if err != nil {
				slog.Warn("checkAndFireSchedules: failed to create Run", "schedule", sc.Name, "error", err)
				continue // Do not update last_fired_at — allow retry on the next tick.
			}
			if err := st.UpdateScheduleLastFiredAt(ctx, sc.Name, next); err != nil {
				slog.Warn("checkAndFireSchedules: failed to update last_fired_at", "schedule", sc.Name, "error", err)
			}
		default:
			// next < windowStart → too old to fire; advance last_fired_at
			if err := st.UpdateScheduleLastFiredAt(ctx, sc.Name, next); err != nil {
				slog.Warn("checkAndFireSchedules: failed to update last_fired_at", "schedule", sc.Name, "error", err)
			}
		}
	}
}

// systemLogStepIndex is the sentinel value for logs.step_index that marks a
// log line as controller/system-generated rather than belonging to a
// specific job step. Mirrors the unexported store.systemLogStepIndex
// (internal/store/postgres.go) — that constant isn't exported, so it's
// redefined here for controller-package call sites that append system log
// lines directly via st.AppendLog.
const systemLogStepIndex = -1

const cacheCleanupLockKey = int64(0x63616368) // 'cach'

// RunCacheCleanup deletes expired cache entries every 24 hours.
// Returns immediately if st or obj is nil.
// Even when multiple replicas are running, only one performs the cleanup due to the advisory lock.
func RunCacheCleanup(ctx context.Context, st store.Store, obj objectstore.ObjectStore) {
	if st == nil || obj == nil {
		return
	}
	ticker := time.NewTicker(24 * time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		metrics.ObservePass("cache_cleanup", func() (int, int, error) { return runCacheCleanupAsLeader(ctx, st, obj) })
	}
}

func runCacheCleanupAsLeader(ctx context.Context, st store.Store, obj objectstore.ObjectStore) (int, int, error) {
	release, err := st.AcquireAdvisoryLock(ctx, cacheCleanupLockKey)
	if err != nil {
		slog.Warn("cache cleanup lock", "error", err)
		return 0, 0, err
	}
	if release == nil {
		return 0, 0, nil // Another replica is leader.
	}
	defer release()
	n, err := cache.DeleteExpired(ctx, obj, time.Now())
	if err != nil {
		slog.Warn("cache cleanup error", "error", err)
		return 0, 0, err
	}
	if n > 0 {
		slog.Info("cache cleanup", "deleted", n)
	}
	return n, 0, nil
}

// RunGitResolver periodically resolves git:// URIs in Pending runs.
// For each Pending run with unresolved git:// uses.job URIs, it fetches the
// referenced YAML and inlines its steps directly into the run's spec.
// After UpdateRunSpec, the next RunScheduler tick will queue the run normally.
// Returns immediately if resolver is nil. creds supplies uses: credentials
// (nil = every fetch is anonymous).
//
// deadline bounds how long a run may sit Pending while its git-template
// resolution keeps failing transiently: past it, the run is Failed instead
// of retried forever (see resolveGitPendingRuns).
func RunGitResolver(ctx context.Context, st store.Store, resolver *gittemplate.Resolver, creds *GitCredentialResolver, tick, deadline time.Duration) {
	if resolver == nil {
		return
	}
	if tick == 0 {
		tick = 200 * time.Millisecond
	}
	ticker := time.NewTicker(tick)
	defer ticker.Stop()
	// Leader-local backoff tracker for candidates whose resolution keeps
	// failing transiently (see failureBackoff). Created once for the
	// lifetime of this goroutine so failures accumulate across ticks.
	bo := newFailureBackoff(time.Minute, time.Hour, 10_000)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			resolveGitPendingRuns(ctx, st, resolver, creds, bo, deadline)
		}
	}
}

// resolveGitPendingRuns resolves one batch of Pending runs' git:// URIs.
// bo tracks consecutive transient resolve failures per run so a poisoned
// candidate (e.g. a persistently unreachable host) doesn't fill every batch;
// deadline bounds how long a run may keep failing transiently before it is
// given up on and Failed instead of left Pending forever.
func resolveGitPendingRuns(ctx context.Context, st store.Store, resolver *gittemplate.Resolver, creds *GitCredentialResolver, bo *failureBackoff, deadline time.Duration) {
	runs, err := st.ListPendingRuns(ctx, 50, bo.Excluded(time.Now()))
	if err != nil {
		slog.Warn("git resolver: list pending runs", "error", err)
		return
	}
	for _, r := range runs {
		if !gittemplate.HasGitURIs(r.Spec) {
			continue
		}
		jobName := r.JobName
		credFn := func(ctx context.Context, req gittemplate.CredentialRequest) (gittemplate.Credential, error) {
			req.JobName = jobName
			return creds.ForUses(ctx, req)
		}
		resolved, err := resolver.ResolveSpec(ctx, r.Spec, credFn)
		if err != nil {
			if gittemplate.IsResolveError(err) {
				slog.Error("git resolver: deterministic resolution failure, failing run", "runID", r.ID, "error", err)
				if ferr := st.MarkRunFinished(ctx, r.ID, api.RunFailed); ferr != nil {
					slog.Warn("git resolver: mark run failed failed", "runID", r.ID, "error", ferr)
				}
				bo.Success(r.ID) // run left the Pending set; forget it
				continue
			}
			slog.Warn("git resolver: resolve spec failed", "runID", r.ID, "error", err)
			bo.Failure(r.ID, time.Now())
			if time.Since(r.CreatedAt) > deadline {
				msg := fmt.Sprintf("git template resolution failed for more than %s: %v", deadline, err)
				slog.Error("git resolver: resolve deadline exceeded, failing run", "runID", r.ID, "age", time.Since(r.CreatedAt))
				if _, lerr := st.AppendLog(ctx, r.ID, systemLogStepIndex, "stderr", time.Now(), msg); lerr != nil {
					slog.Warn("git resolver: append system log", "runID", r.ID, "error", lerr)
				}
				if ferr := st.MarkRunFinished(ctx, r.ID, api.RunFailed); ferr != nil {
					slog.Warn("git resolver: mark run failed failed", "runID", r.ID, "error", ferr)
				}
				bo.Success(r.ID) // run left the Pending set; forget it
			}
			continue
		}
		// Validate that every container: reference in the fully-resolved spec
		// (after uses merge) resolves to a real container. An undefined reference
		// is a deterministic authoring error — fail the run now with a clear
		// reason instead of letting it fail opaquely at exec time.
		var rspec dsl.Spec
		if uerr := json.Unmarshal(resolved, &rspec); uerr != nil {
			slog.Error("git resolver: unmarshal resolved spec, failing run", "runID", r.ID, "error", uerr)
			if ferr := st.MarkRunFinished(ctx, r.ID, api.RunFailed); ferr != nil {
				slog.Warn("git resolver: mark run failed failed", "runID", r.ID, "error", ferr)
			}
			bo.Success(r.ID)
			continue
		}
		// failResolved fails the run with a clear System-log reason; the
		// authoring errors below are deterministic, so retrying cannot help.
		failResolved := func(msg string, verr error) {
			slog.Error("git resolver: "+msg+", failing run", "runID", r.ID, "error", verr)
			if _, lerr := st.AppendLog(ctx, r.ID, systemLogStepIndex, "stderr", time.Now(), verr.Error()); lerr != nil {
				slog.Warn("git resolver: append system log", "runID", r.ID, "error", lerr)
			}
			if ferr := st.MarkRunFinished(ctx, r.ID, api.RunFailed); ferr != nil {
				slog.Warn("git resolver: mark run failed failed", "runID", r.ID, "error", ferr)
			}
			bo.Success(r.ID)
		}
		// No step may exec into the artifact sidecar or the shim init
		// container. This needs no podTemplate knowledge, so it runs on every
		// resolved spec, including named-podTemplate ones (uses: templates
		// can introduce such a step after apply-time validation).
		if verr := dsl.ValidateStepContainerTargets(rspec); verr != nil {
			failResolved("forbidden step container target", verr)
			continue
		}
		// A uses: template can also contribute a cache key or matrix source that
		// reads {{ .Secrets.* }}, which apply-time validation of the job cannot see.
		if verr := dsl.ValidateNoSecretExpansions(rspec); verr != nil {
			failResolved("secret in a cache key or matrix source", verr)
			continue
		}
		// Container references are validated against the merged pod, which for
		// a named podTemplate is the run's resolved snapshot plus the job's
		// override and any uses: contributions. This is the first point where
		// that pod is complete: apply defers named-template jobs to here.
		if verr := dsl.ValidateContainerReferences(rspec); verr != nil {
			failResolved("invalid container reference", verr)
			continue
		}
		// bo.Success is deferred until the UpdateRunSpec write actually lands.
		// Marking success right after a successful resolve (before the write)
		// would let a persistent UpdateRunSpec failure re-resolve the full
		// git fetch every tick forever — the same hammer-loop class this
		// backoff exists to fix, just moved one step later in the pipeline.
		if err := st.UpdateRunSpec(ctx, r.ID, resolved); err != nil {
			slog.Warn("git resolver: update spec failed", "runID", r.ID, "error", err)
			bo.Failure(r.ID, time.Now())
			continue
		}
		bo.Success(r.ID) // resolved and persisted; forget any prior transient failures
	}
}

// degenerateSelectorElement returns the first agentSelector element that can
// never match an agent label: an empty string, or a "key:value" form whose
// key or value is empty (e.g. "pool:" after a template expanded against a
// schedule that does not define the referenced param). Bare labels without a
// colon (e.g. "kubernetes") are fine. Used by checkAndFireSchedules to skip
// deterministically-unclaimable fires.
func degenerateSelectorElement(sel []string) (string, bool) {
	for _, s := range sel {
		if s == "" || strings.HasPrefix(s, ":") || strings.HasSuffix(s, ":") {
			return s, true
		}
	}
	return "", false
}
