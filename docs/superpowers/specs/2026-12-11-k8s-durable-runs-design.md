# Durable runs on the Kubernetes agent — design

Status: draft for review (2026-12-11)

## Intent

A run executed by the Kubernetes agent must survive the loss of the agent
process that is driving it. The concrete need: run the `unified-cd-k8s-agent`
Deployment on Spot nodes (about 30 s of preemption notice) while jobs contain a
single step that runs for about six hours and use matrix, parallel groups,
`spec.concurrency` locks, retry, `post:` hooks and `finally:`. Today the loss of
the agent fails every run it owns, even though the job pod — on a regular node —
is still alive and the step is still running in it.

The agent is stateful only while it drives runs: the run's progress lives in
the orchestrator's memory and the step's stdout, stderr and exit code reach the
agent over a pods/exec stream. This design moves that state into the
controller database and the step's I/O into the job pod, so that any agent of
the same installation can take a run over and continue it where it stopped.

## Goals

- A run on the Kubernetes agent continues when its agent pod disappears
  without warning (Spot preemption, OOM kill, node loss of the agent's node,
  `kubectl delete --force`), provided the job pod is still alive.
- The step that was running keeps running; no step that already finished is
  executed again; the run's final status, step reports, outputs and logs are the
  same as if the agent had never been replaced (logs: no line lost while the
  pod lives, no line duplicated).
- All job features keep their semantics across a takeover: stages, matrix,
  parallel groups, `if:` and status functions, retry with backoff, step and job
  timeouts, approvals, `call:` child runs, cache and artifact steps, sidecars,
  scope pods, `post:` hooks, `finally:`, step and run outputs,
  `spec.concurrency` locks.
- Takeover is automatic and finishes within a few minutes of the loss.

## Non-goals

- Survival of the job pod itself (node drain, node preemption, eviction of the
  job pod). Losing the job pod still fails the run. Keeping job pods alive
  through a node drain for their grace period is a separate, smaller change
  (`ucd-sh pause` and the sidecar waiting while a run is active).
- Resuming runs on the host agent. The orchestrator code is shared, but
  journaling is enabled only for the Kubernetes backend; host behaviour does not
  change.
- Moving orchestration into the controller (considered and rejected below).

## Anti-goals

- A takeover must never execute a finished step a second time, create a
  second child run for one `call:` step, or apply a second set of side effects
  that the first agent already applied. When the journal cannot prove whether a
  side effect happened, the run fails with an explicit message rather than
  guessing.
- Two agents must never drive the same run at the same time.

## Approaches considered

1. Rebuild state from the existing records (step reports, outputs,
   approvals) per feature. Rejected: matrix, parallel, retry, post and finally
   each keep intermediate state that those records do not capture, and each
   would need its own reconstruction logic and its own combination tests.
2. Snapshot the orchestrator's whole in-memory state at each transition.
   Rejected: the snapshot format couples to internal structs, breaks across
   versions, and would include secrets.
3. Move orchestration into the controller (agents execute single steps).
   Rejected for now: rewrites the orchestrator, affects the host agent, and needs
   multi-replica controller coordination. Largest change.
4. **Chosen: a per-run journal in the controller database.** Every decision and
   every side effect of the orchestrator is recorded before it takes effect,
   under a deterministic key. A replacement agent rebuilds the orchestrator's
   state by replaying the journal: recorded decisions are reused, recorded
   results are returned without re-executing, and steps that were started but
   not finished are re-attached in the pod. This keeps one mechanism for all
   features and keeps the existing orchestrator. Chosen by the user.

Latency: each journal write is synchronous (one controller round trip, tens of
milliseconds) before the action it records. The user accepted this for CI/CD
workloads; no batching in the first version.

## Design

### 1. Run journal (controller)

- New table `run_journal (run_id, seq bigint, key text, kind text, payload
  jsonb, created_at)`, primary key `(run_id, seq)`, unique `(run_id, key)`.
  `seq` is assigned by the writer and must be exactly `last_seq + 1`; the
  controller rejects gaps and reorders. A write whose `key` already exists with
  an identical payload returns the existing row (idempotent retry); a different
  payload is a conflict error.
- New agent endpoints, guarded like every other run write (owner check, see
  §3): `POST /agents/{id}/runs/{runId}/journal` (append one or a small batch)
  and `GET /agents/{id}/runs/{runId}/journal` (full journal, for takeover).
- The journal is deleted when the run is finalized (`MarkRunFinished` /
  `FinishRun`). It is working state, not history.
- Size: one row per decision; roughly 3–6 rows per step execution (start,
  attempt, finish, hook registration, log cursor commits are not rows — see §6).
  A run with 50 step executions writes about 250 rows, small next to its log
  lines.

### 2. Claim snapshot

The claim payload (`ClaimResponse`) is today rebuilt from live data (global
vars, matrix limit, run metadata). Replay needs the exact original. At claim
time the controller stores the payload — without secret values — as journal
entry `seq 0, key "claim"`. A takeover agent reads the claim from the journal,
never from a fresh claim.

Secrets are fetched again by the takeover agent. If a secret value changed in
between, later steps see the new value; already-recorded outputs are not
re-filtered. This is documented behaviour.

### 3. Ownership and takeover

- Runs claimed by a durable-capable agent are marked durable (`runs.durable
  bool`), set at claim time from a new agent capability `durable`.
- New column `runs.claim_epoch int`, incremented on every claim, takeover and
  requeue and never reset, so a driver of an earlier claim never matches it
  again (journal appends and a durable run's finish echo it). Every agent
  write for a run already passes the `claimed_by == agentID` guard; after a
  takeover `claimed_by` names the new agent, so the old agent's writes are
  rejected (`runWriteNotOwned`). An old agent that sees this rejection stops
  driving the run and must not delete the job pod or scope pods.
- Agent group: an agent may take over only runs claimed by an agent of the same
  configuration (same cluster, namespace and `agentName`; see §9), and only runs
  it could have claimed itself: the claim's label and capability predicate
  applies to listing and taking over orphans. An agent never takes over a run it
  owns, and a live owner's heartbeat that reports the run clears
  `takeover_after`.
- Orphan detection: today the stuck-run reaper fails a run whose owner's
  heartbeat is older than 90 s, startup `ReconcileRuns` fails the restarted
  agent's runs, and heartbeat reconcile fails runs missing from `ActiveRunIDs`.
  For durable runs these paths instead set the run to awaiting takeover
  (`runs.takeover_after timestamp`, status stays Running). If no agent takes it
  over within `takeoverTimeout` (controller setting, default 10 min), the run is
  failed with "agent lost and no agent took the run over".
- Takeover: agents poll `GET /agents/{id}/runs/orphaned` (durable runs of their
  group awaiting takeover) in the claim loop, subject to their `maxConcurrent`
  slots, and call `POST /agents/{id}/runs/{runId}/takeover`, which atomically
  sets `claimed_by`, `claimed_at` stays, bumps `claim_epoch`, clears
  `takeover_after`. Losing the race returns 409 and the agent moves on.
- Locks (`mutex_holders`, `named_lock_slots`) are keyed by run ID and stay held
  across the takeover; nothing changes for them.

### 4. Journaling in the orchestrator

A journal handle is passed into `RunClaim` by the Kubernetes agent (nil on the
host agent, where every journal call is a no-op that executes directly). Every
decision point goes through one primitive:

```
Do(key, kind, fn) -> recorded result
```

If the journal already has a result for `key`, return it without calling `fn`.
Otherwise append an intent row, call `fn`, append the result row. Keys are
deterministic: built from phase (`main`, `drain1`, `finally`, `drain2`,
`close`), stage index, step index, matrix variant, attempt number and hook
sequence. The matrix variant is the combination key, which is unique per
variant: the matrix expansion appends `#<position>` to the key of a repeated
value (`a,a` gives `a` and `a#1`), so two variants never share a journal key.

Examples of what is journaled:

| Decision or effect | Recorded payload |
|---|---|
| Workspace cleared (k8s, once per run) | done |
| Run start time and job deadline | absolute timestamps |
| Matrix expansion of a stage | ordered variant list |
| `if:` evaluation of a step | bool, skipped report sent |
| Step attempt start | attempt number, exec key, start time, step deadline |
| Step attempt result | exit code or error class, end time |
| Retry backoff | absolute wake-up time |
| Approval wait | created; decision read from controller (already durable) |
| `call:` child run | child run ID (creation made idempotent, below) |
| Post hook / cache-save registration | registration sequence number |
| Hook execution start and result | as step attempts |
| Entering finally | frozen status view, phase deadline |
| Cancellation observed | cancelled-by-master vs reaped |
| Step outputs and run outputs | already stored by the controller; journal records "sent" |

Non-determinism is removed by recording, not by recomputing: wall-clock
deadlines are stored as absolute times; parallel and matrix completion order is
recorded as each member finishes, and replay applies results in recorded order
(this fixes the post-hook LIFO order and the failure list); random values are
not used. Template data (`.Steps`, `.Run`) is rebuilt from recorded results.

Child-run creation (`POST /agents/{id}/runs/{runId}/children`) is not
idempotent today. It gains an idempotency key (the journal key of the call
step attempt); the controller stores it on the child run and returns the
existing child for a repeated key. This closes the gap between "created" and
"journaled".

Replay is not a separate code path: the takeover agent runs the same
`RunClaim` over the stored claim with the journal attached. Completed `Do`
calls return instantly; the first `Do` without a result is where live execution
resumes. A started-but-unfinished step attempt re-attaches (§5) instead of
starting a new process.

### 5. Detached step execution in the job pod

- `ucd-sh` gains a supervisor mode. The agent starts a step with a short exec of
  `ucd-sh exec-detached --dir /.ucd/steps/<execKey> -- <argv>`, which starts the
  command in its own session, appends stdout and stderr to files in that
  directory, writes the exit code atomically when the command ends, and returns
  immediately. The exec key is a hash of the run, step, variant and attempt
  plus a random 128-bit nonce drawn per attempt; the agent journals it with the
  attempt's intent before the start, so a takeover re-attaches to the same
  directory and never starts the same attempt twice. A new start creates the
  directory with `mkdir` and fails if it exists; a takeover first runs `exec-detached
  --attach-only` and starts the step only if the directory is absent. The shim
  also refuses a symlink at `/.ucd/steps` and never chmods through one. An
  intent journaled by v0.29.0 holds the plain hash: a successor attaches to
  that directory, or starts under that name when it is absent; for a plain
  name the shim keeps "exists = already started" so a v0.29.0 agent
  re-driving its run still works. A new attempt never gets a nonce-less key,
  and the key is always read back from the journal (the outputs re-read after
  a takeover attaches to it). Exit codes of `exec-detached`: 0 started or
  attached, 1 error, 2 usage, 3 attach-only and absent, 4 nonce-named
  directory already exists and is the caller's (a resume attaches, a new
  start fails), 5 nonce-named directory not owned by the caller's euid with
  mode 0700 (refused). The nonce is unguessable before the start but readable
  from `/proc/<pid>/cmdline` by processes in the PID namespace, and by any container
  of the Pod by listing `/.ucd/steps`, afterwards, so
  the ownership and mode check guards an existing directory, not its name.
  The check stops other users only: a process running as the step's exec user,
  or as root, that can see the exec's command line can still pre-create a
  directory that passes it (the claim pod is one trust domain). The init container creates
  `/.ucd/steps` so no step's user owns it. Rolling back to v0.29.0 with
  durable runs in flight is not supported (see the operator manual).
- The agent follows output with a streaming exec of `ucd-sh follow --dir ...
  --from <offsets>`, which streams new bytes of both files and ends after the
  exit code appears. A dropped stream is resumed from the last committed
  offsets.
- Cancellation and timeouts are delivered by `ucd-sh signal --dir ...`
  (process group). Step and job timeouts stay agent-side, computed from the
  journaled absolute deadlines.
- Applies to every step that runs a user command in the job pod or a scope pod.
  Short sidecar operations (artifact, cache, `unified-sidecar`) stay plain execs:
  they are journaled as effects; one cut off by the agent's loss is re-executed
  by the takeover agent. These operations must be idempotent (artifact and cache
  uploads overwrite the same key; this is verified in the plan).
- `/.ucd` is a per-pod emptyDir; the files disappear with the pod, which is
  acceptable because losing the pod fails the run anyway.

### 6. Logs without loss or duplication

Each log stream (step, variant, attempt, stdout/stderr) carries a byte offset.
`AppendLogBulk` requests include the starting offset of the chunk; the
controller stores the highest accepted offset per stream and drops chunks or
the part of a chunk below it. The takeover agent resumes `follow` from the
controller's accepted offsets. Sidecar log pumps resume from a journaled
`since` time.

### 7. Kubernetes agent changes

- Startup: no longer fails its own durable runs (it has a new ID anyway); it
  takes over orphaned runs through §3.
- `PodPool.Restore` must not delete in-use pooled pods whose run is still
  Running; `runPodGC` is already safe.
- On takeover the backend re-binds to the claim pod (deterministic name and
  `unified-cd/runId` label), re-adopts scope pods by label, restarts the sidecar
  log pump, and reports the pod binding in its heartbeat.
- Drain on SIGTERM is unchanged (finish in-flight runs within the grace
  period); with durable runs a shorter grace only means more takeovers.

### 8. Compatibility and rollout

- Controller first: the new endpoints, columns and reaper behaviour ship in the
  controller; durable mode is used only when the claiming agent advertises the
  `durable` capability.
- Agent config `durableRuns` (default true for the Kubernetes agent once
  released) lets an operator turn it off.
- A run claimed before the upgrade is not durable and behaves as today.

### 9. Settled points (designer's calls, after the builder check)

- **Takeover group.** Only replicas of the same agent configuration may take
  over each other's runs: group key = cluster + namespace + `agentName`.
  Several agents in one namespace can differ in PVC names, pod policies,
  labels and images, so the namespace alone is not enough. Durable mode
  requires `agentName`; an agent without it does not advertise `durable`. The
  chart sets a default `agentName` (the Deployment name) when none is given;
  this is safe because without `agentName` no volume claims exist yet. The
  group key is sent at registration and stored with the agent row; the
  orphan query filters on it.
- **Secret-bearing step outputs.** The journal and the controller never hold
  secret values. On replay, a step's outputs are re-evaluated from the step's
  stdout file in the pod (`/.ucd/steps/<execKey>/stdout`) with the re-fetched
  secrets, exactly as the original agent evaluated them. If the file is gone,
  the run fails with an explicit message. Values a template computes are
  journaled as computed (a `cache:` key/path, `matrix` variant keys and
  values), so the journal refuses them when they hold a secret: each payload
  type lists the strings that derive from templates or step outputs, and
  `Journal.append` checks those against the run's secret masker (decoded
  strings, so JSON escaping cannot hide a secret) before appending. Agent
  generated fields (clocks, exec keys, pod names, ids) are never checked, so a
  short or numeric secret cannot fail a run by matching a timestamp. A payload
  that contains a secret value is not stored, and the run fails with `<what>
  contains a secret value; durable runs cannot store secret values in the run
  journal`, naming the step and the journal key but never the value. Masking
  or hashing the value is rejected: it would break replay. Free-text
  diagnostics (error text of an attempt or a hook, `if:` errors) are display
  only: they are masked with the run masker where produced and never refused.
  Rows written before the secrets are fetched are secret-free by construction:
  they come from the claim (stored without secret values) and from agent
  generated values.
- **Before the pod is ready.** Durability starts when the claim pod is Running
  and the journal entry "pod ready" exists. If the agent is lost earlier
  (volume-lock wait, pool claim, Pending, image pull), no step has run, so the
  takeover agent deletes any partial claim pod by its deterministic name and
  requeues the run (`claimed_by` cleared, as the existing requeue path does)
  instead of failing it. The requeue route accepts durable runs only (a
  non-durable run gets 409, because its owner is cached on the premise that it
  never changes), and the requeue transaction also deletes the run's pod
  bindings so the discarded Pods lose their access to the run. Scope pods created later are journaled effects and
  re-adopted by their labels.
- **Which log lines are covered.** The no-loss/no-duplicate guarantee covers
  step output read from the pod (offset-based, §6). Lines the agent writes
  itself (retry separators, notes, system lines) are emitted inside journaled
  decisions: a completed decision is not re-run on replay, so its lines are not
  repeated; a decision cut off before its result was recorded may repeat its
  lines once. Sidecar logs are best effort: they resume from a journaled time
  and may repeat up to one second of lines.
- **Output files in the pod.** Each step directory under `/.ucd/steps/` is
  created mode 0700 by the user the step runs as, so containers running as
  other users cannot read it. Containers of the same pod running as the same
  user could already read the shared workspace; the pod is the trust boundary,
  as today. Scope pods have their own `/.ucd`. Files hold raw output (masking
  happens in the agent before logs are sent), and they disappear with the pod.

### 10. Rulings from planning

- **Cancelled runs.** Cancelling finalizes the run at once, which deletes the
  journal, so the cleanup that follows a cancel (`finally:`, hook drains) is
  not durable: if the agent is lost during it, that cleanup stops. Accepted for
  the first version and documented.
- **Takeover group on the run.** The agent row is deleted on deregister and by
  stale-agent cleanup, so the group key is also stamped on the run at claim
  time (`runs.takeover_group`); the orphan query filters on the run.
- **Sidecar log resume point.** Sidecar logs resume from the latest sidecar log
  time the controller stored, truncated to the second, falling back to the
  claim time. A line still buffered in the lost agent can be lost (best effort,
  as §9 says).
- **The agent's own shutdown.** When the agent's drain timeout or shutdown
  cancels its run context, it writes nothing more for its durable runs (no
  failure, no step result) and leaves them for takeover.
- **The agent's own pod deleted.** Deleting the agent's Pod object revokes its
  ServiceAccount token, and the process can run for a few seconds more (the
  SIGTERM drain keeps driving its runs). An `Unauthorized` from the API server
  on a call whose failure would decide a durable run's outcome (pod create and
  wait, step and hook execs, including the step exec's refused upgrade, which
  the executor classifies by type; sidecar cache and artifact execs; the
  workspace clear; scope pod creation; and the pod lookup after a failed step
  exec) stops the journal and leaves the run for takeover, so it never becomes
  a step or run failure. Best-effort calls (a volume statfs, the teardown pod
  delete) only log their 401; they do not decide the outcome.
- **Heartbeat after takeover.** `claimed_at` is unchanged by a takeover, so the
  new owner adds the run to its active set before calling takeover, to keep
  heartbeat reconcile from orphaning it again.
- **Ownership cache.** The controller's `claimed_by` cache assumed ownership
  never changes; durable runs are not cached.
- **Volume locks.** PVC locks held under the run ID are released and re-taken
  by the new owner on takeover.
- **Step directories.** `/.ucd/steps` is created world-writable with the sticky
  bit so each step can create its own 0700 directory, named with a per-attempt
  random nonce (see section 5). It is listable, so the nonce name is not a
  secret; the guards do not depend on it. It must be a real directory, not a
  symlink. The init container, when it runs as root, then makes `/.ucd`
  root-owned 0755 (v0.29.1 left it world-writable, so a path swap of
  `/.ucd/steps` or `/.ucd/ucd-sh` was possible); a non-root init container
  leaves it as is. The lock holds only against non-root jobs: a job running as
  uid 0, or with CAP_DAC_OVERRIDE, CAP_FOWNER or CAP_CHOWN, can still replace the shim or
  swap `/.ucd/steps`, and in a pooled Pod a replaced shim carries over.
- **Agent identity in templates.** After a takeover, `.Agent` and
  `UNIFIED_AGENT_*` name the new agent for the steps that run afterwards.

## Testing (what must be shown)

- Unit: `Do` semantics (replay returns recorded result, intent without result
  re-attaches or re-executes per kind), key determinism, journal append
  conflicts, offset-based log dedupe, ownership guard after takeover.
- Kind end-to-end: kill the agent pod with `--grace-period=0 --force` during
  (a) a long single step, (b) a matrix stage with parallel members running,
  (c) a retry backoff, (d) a post hook, (e) finally, (f) a `call:` step waiting
  on its child, (g) an approval wait, (h) the claim pod still Pending (run is
  requeued, not failed), (i) a step whose outputs read a secret. Each run completes with the expected
  status, no step executed twice, logs complete and not duplicated, locks
  released once.
- Zombie: an old agent that is paused (not dead) and resumes after takeover
  stops driving and does not delete the pod.
- Host agent: existing test suites unchanged.

## Left to the builder

- Exact table and column names, endpoint paths and payload field names.
- Batching of journal writes within one decision (allowed if each batch is
  atomic).
- How `RunClaim` is threaded with the journal handle (wrapping helpers vs
  explicit calls), as long as every row in the table above is covered.
- Poll interval for orphaned runs.
