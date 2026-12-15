# Durable Runs on the Kubernetes Agent Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** A run driven by the Kubernetes agent survives the loss of that agent process: another agent of the same configuration takes it over and continues it from a per-run journal, re-attaching to the step still running in the job pod.

**Architecture:** The controller stores a per-run journal (`run_journal`) plus ownership state (`durable`, `claim_epoch`, `takeover_after`, `takeover_group`) and offers append/get/orphaned/takeover/requeue endpoints. The shared orchestrator (`RunClaim`) routes every decision and side effect through one primitive, `JournalDo`, which is a no-op passthrough when no journal is attached (host agent). Step commands run detached in the pod under a `ucd-sh` supervisor keyed by a deterministic exec key, logs carry byte offsets that the controller deduplicates, and the k8s agent polls for orphaned runs of its group and replays them through the same `RunClaim`.

**Tech Stack:** Go, PostgreSQL (pgx, embedded SQL migrations), chi, client-go (pods/exec, SPDY), Helm chart, kind (CI).

**Spec:** `docs/superpowers/specs/2026-12-11-k8s-durable-runs-design.md` (binding; section 9 holds settled decisions). Read it before any task.

## Global Constraints

- Takeover timeout is a controller setting, default **10 min**; an unclaimed orphan is then failed with `agent lost and no agent took the run over`.
- Takeover group key = **cluster + namespace + `agentName`**. Durable mode requires `agentName`; an agent without it does not advertise `durable`.
- The chart sets a default `agentName` (the Deployment name, `unified-cd-k8s-agent`) when none is given.
- The journal is **deleted when the run is finalized** (`MarkRunFinished` / `FinishRun`). It is working state, not history.
- **No secret values** in the journal or the controller. On replay, step outputs are re-evaluated from `/.ucd/steps/<execKey>/stdout` with re-fetched secrets; if the file is gone the run fails with an explicit message.
- Each journal write is **synchronous** (one controller round trip) before the action it records. **No batching across decisions**; a batch within one decision is allowed only if atomic.
- `seq` is assigned by the writer and must be exactly `last_seq + 1`; an existing `key` with an identical payload is an idempotent retry; a different payload is a conflict.
- Durable mode is used **only when the claiming agent advertises the `durable` capability**. A run claimed before the upgrade is not durable and behaves as today.
- **Controller first** rollout: new endpoints, columns and reaper behaviour ship in the controller; an agent advertising `durable` is refused by an older controller (`unknown capability: durable`).
- **Host agent behaviour is unchanged**; every journal call there is a no-op that executes directly. Existing host test suites stay green unmodified.
- A takeover must never execute a finished step again, create a second child run for one `call:` step, or apply a second set of side effects. When the journal cannot prove whether a side effect happened, the run fails with an explicit message.
- Two agents must never drive the same run at the same time; an old agent that is rejected stops driving and must not delete the job pod or scope pods.
- Step directories under `/.ucd/steps/` are created **mode 0700** by the user the step runs as.
- Durability starts when the claim pod is Running and journal entry `run/pod-ready` exists; a run lost earlier is **requeued** (claim pod deleted by deterministic name), not failed.
- Sidecar logs are best effort and may repeat up to one second of lines; step output read from the pod is never lost (while the pod lives) and never duplicated.
- Locks (`mutex_holders`, `named_lock_slots`) are keyed by run ID and stay held across a takeover.
- Repository rules (AGENTS.md): English only; no PII; every new route gets a row in `routeTable`; docs, examples and templates updated with the behaviour; migrations are numbered `NNN_name.up.sql`/`.down.sql` (next free: `043`).

## Review Focus

1. **Controller replicas caching run ownership.** `claimedByCache` (`internal/controller/agent_guard.go`) assumes `claimed_by` never changes; after a takeover a replica that cached the old owner keeps accepting the zombie's writes and rejecting the new owner's. Expected: durable runs are never served from the cache. Pinned by `TestAgentRunGuard_DurableRunOwnershipNotCached` (Task 3).
2. **Agent drain timeout during a durable run.** A SIGTERM with `drainTimeout` cancels the agent's run context; without care the in-flight attempt is journaled as a failure and the takeover replays a fake failure. Expected: nothing is recorded after the agent's own lifecycle context ends; the run is left for takeover. Pinned by `TestJournalDo_LifecycleCancelledRecordsNoResult` (Task 7) and `TestDurable_DrainCancelLeavesAttemptOpen` (Task 9).
3. **Heartbeat reconcile right after a takeover.** `claimed_at` is not changed by a takeover, so a heartbeat from the new owner that does not yet list the run would orphan it again. Expected: the agent lists the run as active before calling takeover. Pinned by `TestHeartbeatReconcile_DurableRunAwaitsTakeover` (Task 4) and `TestTakeoverLoop_RunActiveBeforeTakeoverCall` (Task 15).
4. **A paused agent that resumes after takeover.** Its contexts get cancelled when it notices; cancellation must not `ucd-sh signal` the step, and its teardown must not delete the claim pod, scope pods or volume locks. Pinned by `TestRunDetached_DetachedStopDoesNotSignal` (Task 13) and `TestZombieAgent_StopsAndKeepsPod` (Task 15).
5. **Lines the agent writes into step log writers.** The exec-error diagnostic, panic text and retry separator go through the same writers as followed pod output; if they advanced the byte offset, resume would skip or repeat pod bytes. Expected: such lines carry no offset. Pinned by `TestLogPusher_UntrackedWritesCarryNoOffset` (Task 6) and an assertion in `TestDurable_ResumeMidStepNoLossNoDup` (Task 9).

---

## File Structure

| File | Responsibility |
|---|---|
| `internal/store/migrations/043_durable_runs.{up,down}.sql` | All schema for this feature |
| `internal/store/postgres_journal.go` (new) | Journal, takeover, orphan, offset, idempotency queries |
| `internal/controller/api_agent_durable.go` (new) | Journal, orphaned, takeover, requeue handlers; `takeoverGroup`; `orphanRun` |
| `internal/agent/journal.go` (new) | `Journal`, `JournalDo`, `JournalRecord`, transport |
| `internal/agent/journal_keys.go` (new) | Deterministic key builders, `ExecKey`, `StepExec` context value |
| `internal/agent/orchestrator.go` | Threads the journal through `RunClaim` |
| `internal/shim/detached*.go` (new), `cmd/ucd-sh/main.go` | Supervisor subcommands |
| `internal/k8sagent/detached.go` (new) | Detached exec/follow/signal over pods/exec |
| `internal/k8sagent/takeover.go` (new) | Orphan polling, resume, rebind, pre-ready requeue |
| `scripts/e2e/durable-runs.sh`, `test/k8s-durable/jobs/*.yaml` (new) | kind end-to-end scenarios |

---

### Task 1: Store — schema, journal append/get, durable claim, finalization

**Files:**
- Create: `internal/store/migrations/043_durable_runs.up.sql`, `043_durable_runs.down.sql`
- Create: `internal/store/postgres_journal.go`, test `internal/store/postgres_journal_test.go`
- Modify: `internal/store/store.go:269-500` (interface), `:851-855` (`ClaimedRun`)
- Modify: `internal/store/postgres.go:558` (`GetRun` select), `:1041-1127` (`claimNextRun`), `:1129-1142` (`RequeueClaimedRun`), `:1192-1240` (`finishRunFrom`)
- Modify: `internal/api/types.go:95-118` (`Run`)

**Interfaces:**
- Produces (schema, `043_durable_runs.up.sql`):
  - `runs`: `durable boolean NOT NULL DEFAULT false`, `claim_epoch integer NOT NULL DEFAULT 0`, `takeover_after timestamptz NULL`, `takeover_group text NULL`, `call_parent_run_id uuid NULL`, `call_idempotency_key text NULL`; `CREATE UNIQUE INDEX runs_call_idempotency ON runs(call_parent_run_id, call_idempotency_key) WHERE call_idempotency_key IS NOT NULL`; `CREATE INDEX runs_awaiting_takeover ON runs(takeover_group, takeover_after) WHERE takeover_after IS NOT NULL`.
  - `agents`: `takeover_group text NULL`.
  - `run_journal(run_id uuid NOT NULL REFERENCES runs(id) ON DELETE CASCADE, seq bigint NOT NULL, key text NOT NULL, kind text NOT NULL, payload jsonb NOT NULL, created_at timestamptz NOT NULL DEFAULT now(), PRIMARY KEY (run_id, seq), UNIQUE (run_id, key))`.
  - `run_log_offsets(run_id uuid NOT NULL REFERENCES runs(id) ON DELETE CASCADE, stream_key text NOT NULL, end_offset bigint NOT NULL, PRIMARY KEY (run_id, stream_key))`.
  - Down drops all of the above.
- Produces (Go, `internal/store`):
  - `type JournalEntry struct { Seq int64; Key, Kind string; Payload []byte }`
  - `var ErrJournalSeq, ErrJournalConflict, ErrJournalEpoch = errors.New(...)` (messages: `journal seq is not last+1`, `journal key exists with a different payload`, `claim epoch mismatch`)
  - `AppendRunJournal(ctx context.Context, runID string, epoch int, entries []JournalEntry) error` — one transaction; `SELECT claim_epoch, status FROM runs WHERE id=$1 FOR UPDATE`; non-Running → `ErrRunFinalized`; epoch mismatch → `ErrJournalEpoch`; per entry: existing key with `payload = $x::jsonb` → skip, different → `ErrJournalConflict`; else `seq != last+1` → `ErrJournalSeq` (last is `-1` for an empty journal); all-or-nothing.
  - `GetRunJournal(ctx context.Context, runID string) (epoch int, entries []JournalEntry, err error)` ordered by seq.
  - `ClaimedRun` gains `Durable bool`.
- Produces (`api.Run`): `Durable bool \`json:"durable,omitempty"\``, `ClaimEpoch int \`json:"claimEpoch,omitempty"\``, `TakeoverAfter *time.Time \`json:"takeoverAfter,omitempty"\``.

- [ ] **Step 1: Write failing store tests** in `postgres_journal_test.go` (each uses `NewTestPostgres(t)`):
  - `TestAppendRunJournal_SeqMustBeContiguous`: append seq 0 ok; seq 2 → `errors.Is(err, ErrJournalSeq)`; journal still has 1 row.
  - `TestAppendRunJournal_SameKeySamePayloadIsIdempotent`: append `{1,"k","decision",{"a":1}}` twice → both nil; 2 rows total (seq 0 claim + 1).
  - `TestAppendRunJournal_SameKeyDifferentPayloadConflicts` → `ErrJournalConflict`.
  - `TestAppendRunJournal_EpochMismatch`: epoch 1 against `claim_epoch=0` → `ErrJournalEpoch`.
  - `TestAppendRunJournal_BatchIsAtomic`: batch `[seq1 ok, seq3 gap]` → error and zero rows added.
  - `TestAppendRunJournal_TerminalRunRejected`: after `FinishRun(Succeeded)` → `ErrRunFinalized`.
  - `TestFinishRun_DeletesJournal`: journal rows exist → `FinishRun(Failed)` → `GetRunJournal` returns 0 entries.
  - `TestClaimNextRun_DurableOnlyWithCapabilityAndGroup`: agent with caps `[pod container durable]` and `takeover_group "k8s:c:ns:a"` → `claimed.Durable == true`, `GetRun().Durable == true`; agent with `durable` but NULL group → false; agent with group but no `durable` → false.
  - `TestRequeueClaimedRun_ResetsDurableState`: durable claimed run with journal rows and `claim_epoch=2` → requeue → status Queued, `Durable=false`, `ClaimEpoch=0`, `TakeoverAfter==nil`, journal empty.
- [ ] **Step 2: Run, expect FAIL** — `go test ./internal/store/ -run 'TestAppendRunJournal|TestFinishRun_DeletesJournal|TestClaimNextRun_Durable|TestRequeueClaimedRun_Resets' -v` → compile errors (`AppendRunJournal` undefined).
- [ ] **Step 3: Implement.** Migration as above. `claimNextRun`'s UPDATE becomes `UPDATE runs r SET ..., durable = (a.takeover_group IS NOT NULL AND 'durable' = ANY(COALESCE(a.capabilities,'{}'))), takeover_group = a.takeover_group, claim_epoch = 0, takeover_after = NULL FROM picked LEFT JOIN agents a ON a.id = $1 WHERE r.id = picked.id RETURNING ..., r.durable`. `finishRunFrom` adds `DELETE FROM run_journal WHERE run_id = $1` inside the `updated` branch, before commit. `RequeueClaimedRun` becomes a transaction that also sets `durable=false, claim_epoch=0, takeover_after=NULL, takeover_group=NULL` and deletes the run's journal. `GetRun` selects the three new `api.Run` fields.
- [ ] **Step 4: Run, expect PASS** — same command; then `go test ./internal/store/ -run 'TestMigrat|TestFinishRun|TestRequeue|TestClaim' -v` (existing tests unchanged).
- [ ] **Step 5: Commit** — `store: run journal table and durable claim state`

---

### Task 2: Store — takeover queries, log offsets, child-run idempotency

**Files:**
- Modify: `internal/store/postgres_journal.go`, `internal/store/store.go` (interface, `LogAppend` at `:245-252`, `RunOrigin` at `:254-261`)
- Modify: `internal/store/postgres.go:393-457` (`CreateRun`), `:1651+` (`AppendLogs`), `:2215-2240` (`ListStuckRuns`)
- Test: `internal/store/postgres_takeover_test.go`, `internal/store/postgres_log_offsets_test.go`, `internal/store/postgres_callrun_test.go`

**Interfaces:**
- Consumes: Task 1 schema.
- Produces:
  - `SetAgentTakeoverGroup(ctx context.Context, agentID, group string) error` (`""` stores NULL)
  - `MarkRunAwaitingTakeover(ctx context.Context, runID string) (durable bool, err error)` — `UPDATE runs SET takeover_after = COALESCE(takeover_after, NOW()) WHERE id=$1 AND status='Running' AND durable RETURNING id`; true iff a row matched.
  - `type OrphanedRunRef struct { ID string; Detached bool; TakeoverAfter time.Time }`
  - `ListOrphanedRuns(ctx context.Context, group string, detached bool, limit int) ([]OrphanedRunRef, error)` — Running, durable, `takeover_after IS NOT NULL`, `takeover_group=$1`, `detached=$2`, oldest first.
  - `TakeoverRun(ctx context.Context, runID, agentID string) (epoch int, ok bool, err error)` — `UPDATE runs r SET claimed_by=$2, claim_epoch=r.claim_epoch+1, takeover_after=NULL, updated_at=NOW() FROM agents a WHERE r.id=$1 AND a.id=$2 AND r.status='Running' AND r.durable AND r.takeover_after IS NOT NULL AND r.takeover_group = a.takeover_group RETURNING r.claim_epoch`. `claimed_at` is not touched.
  - `ListExpiredTakeovers(ctx context.Context, timeout time.Duration) ([]string, error)` — Running, `takeover_after < NOW() - timeout`.
  - `ListStuckRuns` adds `AND r.takeover_after IS NULL`.
  - `LogAppend` gains `StreamKey string; EndOffset int64`; `const LogSeqDuplicate int64 = -1`. `AppendLogs`: for a run group containing any `StreamKey != ""`, one transaction: lock that run's `run_log_offsets` rows for the involved keys (`FOR UPDATE`), drop lines whose `EndOffset <= stored` (returned seq `LogSeqDuplicate`), insert the rest in input order, upsert `end_offset = GREATEST(old, max new)`. Lines without `StreamKey` keep today's path exactly.
  - `GetLogOffsets(ctx context.Context, runID string) (map[string]int64, error)`
  - `GetSidecarLogSince(ctx context.Context, runID string) (map[int]time.Time, error)` — `SELECT step_index, MAX(ts) FROM logs WHERE run_id=$1 AND step_index >= dsl.SidecarLogIndexBase GROUP BY step_index`.
  - `type CallIdempotency struct { ParentRunID, Key string }`; `RunOrigin` gains `Call CallIdempotency`; `CreateRun` writes `call_parent_run_id`/`call_idempotency_key` when `Key != ""`; a unique violation returns `ErrDuplicateChildRun`.
  - `GetChildRunByIdempotencyKey(ctx context.Context, parentRunID, key string) (*api.Run, error)` — `nil, nil` when none.

- [ ] **Step 1: Write failing tests:**
  - `TestMarkRunAwaitingTakeover_OnlyDurableRunning`: durable Running → true and `TakeoverAfter != nil`; second call → true, timestamp unchanged; non-durable → false.
  - `TestListStuckRuns_SkipsAwaitingTakeover`: stale-agent durable run marked awaiting → absent from `ListStuckRuns`.
  - `TestTakeoverRun_SameGroupWinsOnce`: two agents in group G call `TakeoverRun` → exactly one `ok`, epoch 1, `claimed_by` = winner, `TakeoverAfter == nil`, `claimed_at` unchanged.
  - `TestTakeoverRun_OtherGroupRefused`: agent in group H → `ok == false`.
  - `TestListOrphanedRuns_FiltersGroupAndKind`: rows for G/normal, G/detached, H/normal → `(G,false)` returns only the first.
  - `TestListExpiredTakeovers`: `takeover_after` set to 11 min ago via SQL → listed for timeout 10m; 9 min ago → not.
  - `TestAppendLogs_OffsetDedupe`: lines `k/stdout` with EndOffsets 10,20 → stored; resend 10,20,30 → seqs `[-1,-1,>0]`, 3 rows total, `GetLogOffsets()["k/stdout"] == 30`.
  - `TestAppendLogs_NoStreamKeyUnchanged`: lines without key appended twice → 2× rows (today's behaviour).
  - `TestGetSidecarLogSince_MaxPerIndex`.
  - `TestCreateRun_ChildIdempotencyKeyUnique`: second `CreateRun` with same `(parent,key)` → `ErrDuplicateChildRun`; `GetChildRunByIdempotencyKey` returns the first run's ID.
- [ ] **Step 2: Run, expect FAIL** — `go test ./internal/store/ -run 'TestMarkRunAwaiting|TestListStuckRuns_Skips|TestTakeoverRun|TestListOrphaned|TestListExpiredTakeovers|TestAppendLogs_|TestGetSidecarLogSince|TestCreateRun_ChildIdem' -v`.
- [ ] **Step 3: Implement** the methods above in `postgres_journal.go` (offset logic inside `AppendLogs` in `postgres.go`).
- [ ] **Step 4: Run, expect PASS** — same command, then `go test ./internal/store/ -run 'TestListStuckRuns|TestAppendLogs|TestCreateRun|TestLogs' -v`.
- [ ] **Step 5: Commit** — `store: takeover, log offset and child idempotency queries`

---

### Task 3: Controller — journal endpoints, claim snapshot, takeover group, ownership cache

**Files:**
- Create: `internal/controller/api_agent_durable.go`, test `internal/controller/api_agent_durable_test.go`
- Modify: `internal/api/types.go` (new types; `AgentRegisterRequest:228-242`, `ClaimRequest`, `ClaimResponse:280-312`)
- Modify: `internal/dsl/capabilities.go:20-27,67-69` (`CapDurable = "durable"`, `ValidCapability`)
- Modify: `internal/controller/api_agent.go:24-92` (register), `:308-499` (claim)
- Modify: `internal/controller/agent_guard.go:98-133`
- Modify: `internal/controller/server.go:418-437` (`agentRouteIdentityMatrix`), `internal/controller/authz_routes.go:228-242`

**Interfaces:**
- Consumes: Task 1 `AppendRunJournal`, `GetRunJournal`; Task 2 `SetAgentTakeoverGroup`.
- Produces (`internal/api/types.go`):
  - `type JournalEntry struct { Seq int64 \`json:"seq"\`; Key string \`json:"key"\`; Kind string \`json:"kind"\`; Payload json.RawMessage \`json:"payload"\` }`
  - `type JournalAppendRequest struct { ClaimEpoch int \`json:"claimEpoch"\`; Entries []JournalEntry \`json:"entries"\` }`
  - `type JournalResponse struct { ClaimEpoch int \`json:"claimEpoch"\`; Entries []JournalEntry \`json:"entries"\`; LogOffsets map[string]int64 \`json:"logOffsets,omitempty"\`; SidecarLogSince map[int]time.Time \`json:"sidecarLogSince,omitempty"\`; AlreadyFinalized bool \`json:"alreadyFinalized,omitempty"\` }` (offset fields filled in Task 5)
  - `AgentRegisterRequest.AgentName`, `ClaimRequest.AgentName` (`json:"agentName,omitempty"`)
  - `ClaimResponse.Durable bool \`json:"durable,omitempty"\``, `ClaimResponse.ClaimEpoch int \`json:"claimEpoch,omitempty"\``
- Produces (controller):
  - `func takeoverGroup(agentID, agentName string) (string, bool)` — only for IDs `k8s:<cluster>:<namespace>:<podUID>` and a DNS-1123 `agentName`; returns `agentID[:strings.LastIndex(agentID, ":")] + ":" + agentName`.
  - Routes (agent-only, `bindPath: true`):
    `POST /api/v1/agents/{agentId}/runs/{runId}/journal` → `handleAgentAppendJournal`;
    `GET /api/v1/agents/{agentId}/runs/{runId}/journal` → `handleAgentGetJournal`.
  - Append status codes: 204 ok; 200 `{"runId","alreadyFinalized":true}` for terminal; 403 not owner; **409** `ErrJournalEpoch`; **422** `ErrJournalSeq`/`ErrJournalConflict`; 400 more than 100 entries or an entry payload over 64 KiB.
  - Journal key `"claim"`, kind `"claim"`, seq 0, epoch 0: the final `ClaimResponse` JSON (after `MatrixMaxCombinations` is set), written by the claim handler when `claimed.Durable`.

- [ ] **Step 1: Write failing tests** (`api_agent_durable_test.go`, real store via `storetest.NewTestPostgres`):
  - `TestTakeoverGroup`: `("k8s:c1:ns:uid","ci")` → `"k8s:c1:ns:ci", true`; host ID `"host-1"` → false; `agentName ""` → false; `"Bad_Name"` → false.
  - `TestRegister_StoresTakeoverGroup`: k8s principal registers with `AgentName:"ci"` → agents row group `k8s:c1:ns:ci`.
  - `TestRegister_DurableCapabilityAccepted`: `Capabilities:[pod,container,podtemplate,durable]` → 204 (was 400 `unknown capability`).
  - `TestClaim_DurableWritesClaimSnapshot`: durable agent claims → response `Durable == true`, `ClaimEpoch == 0`; `GetRunJournal` has exactly one entry `{Seq:0, Key:"claim"}` whose payload unmarshals to the same `ClaimResponse` (incl. `MatrixMaxCombinations`), and `SecretsNeeded` names only (no `Secrets` values exist on the type).
  - `TestClaim_NonDurableWritesNoJournal`.
  - `TestAppendJournal_StatusCodes`: owner append seq1 → 204; gap → 422; same key other payload → 422; epoch 1 → 409; other agent → 403; after finish → 200 with `alreadyFinalized`.
  - `TestGetJournal_OwnerOnly`: owner → 200 with 2 entries and `ClaimEpoch`; other agent → 403.
  - `TestAgentRunGuard_DurableRunOwnershipNotCached` (**Review Focus 1**): durable run owned by A; guard(A, rejectTerminal=false) → OK; `TakeoverRun` to B via store; guard(A) → `runWriteNotOwned`; guard(B) → OK. Same test on a non-durable run still serves the cache (one `GetRun` call for two guards, counted with a wrapping store).
  - Route classification tests already exist (`TestEveryRegisteredRouteIsClassified`); they must pass with the new rows.
- [ ] **Step 2: Run, expect FAIL** — `go test ./internal/controller/ -run 'TestTakeoverGroup|TestRegister_|TestClaim_Durable|TestClaim_NonDurable|TestAppendJournal|TestGetJournal|TestAgentRunGuard_Durable|TestEveryRoute' -v`.
- [ ] **Step 3: Implement.** Register: after `UpsertAgent`, `SetAgentTakeoverGroup(agentID, group)` (empty when not eligible); claim: when `claimReq.AgentName != ""` also call it (restores a row a heartbeat recreated). Claim snapshot failure takes the existing transient path (`RequeueClaimedRun` + empty response). Guard: `s.claimedBy.put` only when `!run.Durable`.
- [ ] **Step 4: Run, expect PASS** — same command, then `go test ./internal/controller/ ./internal/dsl/` (no regressions).
- [ ] **Step 5: Commit** — `controller: run journal endpoints and claim snapshot`

---

### Task 4: Controller — orphan handling, orphaned list, takeover, requeue, takeover timeout

**Files:**
- Modify: `internal/controller/api_agent_durable.go`, `internal/controller/stuckrun_reaper.go:23-164`, `internal/controller/api_agent.go:134-268` (heartbeat), `:1419-1436` (reconcile)
- Modify: `internal/controller/server.go` (`Config.TakeoverTimeout time.Duration`; routes), `internal/controller/authz_routes.go`
- Modify: `cmd/controller/main.go:189,256,543,677,830` (flag, env helper, wiring)
- Modify: `docs/reference/configuration.md:37,92` (flag line and env row)
- Test: `internal/controller/stuckrun_reaper_test.go`, `internal/controller/api_agent_durable_test.go`

**Interfaces:**
- Consumes: Task 2 store methods.
- Produces:
  - `func orphanRun(ctx context.Context, st store.Store, runID string) (awaiting bool, err error)` — `MarkRunAwaitingTakeover`; when false, `failOrphanedRun`. Used by the stuck-run reaper, `handleAgentReconcileRuns` and heartbeat reconcile in place of `failOrphanedRun`.
  - `const takeoverExpiredReason = "agent lost and no agent took the run over"`
  - `RunStuckRunReaper(ctx, st, interval, staleAfter, grace, takeoverTimeout time.Duration)`; `runStuckRunReaperOnce(ctx, st, staleAfter, grace, takeoverTimeout, missingSince)` — after the stuck pass, `ListExpiredTakeovers(takeoverTimeout)` → `AppendLog(runID, -1, "stderr", now, takeoverExpiredReason)` → `failOrphanedRun`.
  - `type api.OrphanedRun struct { RunID string \`json:"runId"\`; Detached bool \`json:"detached"\`; TakeoverAfter time.Time \`json:"takeoverAfter"\` }`; `type api.TakeoverResponse struct { RunID string \`json:"runId"\`; ClaimEpoch int \`json:"claimEpoch"\` }`
  - `GET /api/v1/agents/{agentId}/runs/orphaned?kind=detached&limit=N` (limit default 10, max 100) → `[]api.OrphanedRun` for the caller's stored group (empty list when it has none).
  - `POST /api/v1/agents/{agentId}/runs/{runId}/takeover` → 200 `TakeoverResponse` | 409 `run is not available for takeover`. Not owner-guarded (the caller is not the owner yet); audit via `auditAgentEvent(r, agentID, "run.takeover", runID, status, nil)`.
  - `POST /api/v1/agents/{agentId}/runs/{runId}/requeue` → owner-guarded (`agentRunGuard(..., true)`), `RequeueClaimedRun(runID, agentID)` → 200 `{"requeued":bool}`.
  - Flag `--takeover-timeout` (duration), env `UNIFIED_TAKEOVER_TIMEOUT`, default `10m`; `func envDurationOr(name string, def time.Duration, warning *string) time.Duration` beside `envIntOr`.

- [ ] **Step 1: Write failing tests:**
  - `TestStuckRunReaper_DurableRunAwaitsTakeover`: durable run, stale agent → after one pass status Running, `TakeoverAfter != nil`, no step marked interrupted; non-durable control run → Failed.
  - `TestStuckRunReaper_ExpiredTakeoverFails`: awaiting run with `takeover_after` 11 min ago, timeout 10m → Failed, run log contains `agent lost and no agent took the run over`, mutex released.
  - `TestReconcileRuns_DurableRunAwaitsTakeover` → response `failedRuns == 0`, run awaiting.
  - `TestHeartbeatReconcile_DurableRunAwaitsTakeover` (**Review Focus 3**): durable run claimed by A 2 min ago, heartbeat from A with `activeRunIds: []` → awaiting, not Failed.
  - `TestOrphanedRuns_ListsOwnGroupOnly`.
  - `TestTakeover_EndpointRaceOneWinner`: B and C (same group) call concurrently → one 200 (`ClaimEpoch 1`), one 409; afterwards A's `POST .../steps` → 403.
  - `TestRequeue_OwnerOnly`: non-owner → 403; owner → `{"requeued":true}`, run Queued, journal empty.
  - `TestTakeoverTimeoutFlagDefault` in `cmd/controller` (parse with no env → `10*time.Minute`; `UNIFIED_TAKEOVER_TIMEOUT=3m` → 3m).
- [ ] **Step 2: Run, expect FAIL** — `go test ./internal/controller/ -run 'TestStuckRunReaper_|TestReconcileRuns_Durable|TestHeartbeatReconcile_Durable|TestOrphanedRuns|TestTakeover_|TestRequeue_|TestEveryRoute' -v` and `go test ./cmd/controller/ -run TestTakeoverTimeoutFlagDefault -v`.
- [ ] **Step 3: Implement** as specified; update existing reaper test call sites to the new signature (pass `10*time.Minute`); add the flag line `--takeover-timeout duration  How long a durable run whose agent was lost may wait for another agent of its group before it is failed (default: 10m, env: UNIFIED_TAKEOVER_TIMEOUT)` and an env-table row to `docs/reference/configuration.md`.
- [ ] **Step 4: Run, expect PASS** — same commands, then `go test ./internal/controller/ ./cmd/controller/`.
- [ ] **Step 5: Commit** — `controller: durable orphan handling, takeover and requeue`

---

### Task 5: Controller — idempotent child creation, offset dedupe, resume data

**Files:**
- Modify: `internal/controller/api_runs.go:55-110` (`createRunFromJob`), `internal/controller/api_agent.go:1370-1410` (children), `:1247-1341` (logs bulk)
- Modify: `internal/controller/api_agent_durable.go` (`handleAgentGetJournal` fills offsets)
- Modify: `internal/api/types.go:80-93,427-433`
- Test: `internal/controller/api_agent_callrun_idem_test.go`, `internal/controller/api_agent_logbulk_test.go`

**Interfaces:**
- Consumes: Task 2 `CallIdempotency`, `GetChildRunByIdempotencyKey`, `ErrDuplicateChildRun`, `LogAppend.StreamKey/EndOffset`, `LogSeqDuplicate`, `GetLogOffsets`, `GetSidecarLogSince`.
- Produces:
  - `CreateChildRunRequest.IdempotencyKey string \`json:"idempotencyKey,omitempty"\``
  - `LogAppendRequest.StreamKey string \`json:"streamKey,omitempty"\``, `LogAppendRequest.EndOffset int64 \`json:"endOffset,omitempty"\`` (raw byte offset in the pod file just past this line)
  - `func (s *Server) createRunFromJobOrigin(ctx, jobName string, reqParams map[string]string, triggeredBy, trigger string, call store.CallIdempotency) (*api.Run, int, string)`; `createRunFromJob` delegates with the zero value.
  - `handleAgentGetJournal` fills `LogOffsets` and `SidecarLogSince`.

- [ ] **Step 1: Write failing tests:**
  - `TestCreateChildRun_IdempotencyKeyReturnsExisting`: two POSTs with `idempotencyKey:"main/s3/call"` → same `id`; one child run exists; parent step report `child_run_id` set once.
  - `TestCreateChildRun_NoKeyCreatesEachTime` (today's behaviour).
  - `TestLogBulk_OffsetDedupe`: post lines EndOffset 5,9 then 5,9,14 for `streamKey "e/stdout"` → stored lines are exactly 3; `logs ingested` metric counts duplicates as neither ingested nor sealed-dropped.
  - `TestGetJournal_IncludesLogOffsetsAndSidecarSince`.
- [ ] **Step 2: Run, expect FAIL** — `go test ./internal/controller/ -run 'TestCreateChildRun_|TestLogBulk_Offset|TestGetJournal_Includes' -v`.
- [ ] **Step 3: Implement.** Children: with a key, look up first; on `ErrDuplicateChildRun` re-read and return the existing run; the parent-link upsert runs in both cases. Logs: copy `StreamKey/EndOffset` into `store.LogAppend`; count `LogSeqDuplicate` separately (log `dropping duplicate log lines below accepted offset` at Debug).
- [ ] **Step 4: Run, expect PASS** — same command, then `go test ./internal/controller/`.
- [ ] **Step 5: Commit** — `controller: idempotent call children and offset-based log dedupe`

---

### Task 6: Agent client methods and offset-tracking log pusher

**Files:**
- Modify: `internal/agent/client.go:268-410`, `internal/agent/runner.go:260-642` (`LogPusher`)
- Test: `internal/agent/client_durable_test.go`, `internal/agent/logpusher_offsets_test.go`

**Interfaces:**
- Consumes: Tasks 3–5 routes and types.
- Produces (`internal/agent`):
  - `var ErrRunAlreadyFinalized = errors.New("run already finalized at the controller")`, `var ErrTakeoverLost = errors.New("takeover lost to another agent")`
  - `(c *Client) AppendJournal(ctx context.Context, agentID, runID string, req api.JournalAppendRequest) error` — 200 `alreadyFinalized` → `ErrRunAlreadyFinalized`; non-2xx → `*HTTPError`.
  - `(c *Client) GetJournal(ctx context.Context, agentID, runID string) (api.JournalResponse, error)`
  - `(c *Client) ListOrphanedRuns(ctx context.Context, agentID string, detached bool, limit int) ([]api.OrphanedRun, error)`
  - `(c *Client) TakeoverRun(ctx context.Context, agentID, runID string) (api.TakeoverResponse, error)` — 409 → `ErrTakeoverLost`
  - `(c *Client) RequeueRun(ctx context.Context, agentID, runID string) (bool, error)`
  - `(c *Client) CreateChildRunIdempotent(ctx context.Context, agentID, parentRunID, jobName string, params map[string]string, step api.ClaimStep, idempotencyKey string) (api.Run, error)`; `CreateChildRun` delegates with `""`.
  - `(p *LogPusher) TrackOffsets(streamKey string, start int64)` — every line flushed afterwards carries `StreamKey` and `EndOffset = start + raw bytes consumed through that line's newline` (counted on raw bytes, before masking; a forced no-newline flush ends at the bytes consumed).
  - `(p *LogPusher) Untracked() io.Writer` — complete lines written to it are shipped immediately (after flushing complete tracked lines) with no `StreamKey`/`EndOffset` and never advance the offset.
  - `func UntrackedWriter(w io.Writer) io.Writer` — returns `w.(interface{ Untracked() io.Writer }).Untracked()` when implemented, else `w`.
  - `AgentRegisterRequest`/`ClaimRequest` callers unchanged here (Task 14 sets `AgentName`).

- [ ] **Step 1: Write failing tests:**
  - `TestClient_AppendJournalAlreadyFinalized` (httptest returns 200 `{"alreadyFinalized":true}` → `errors.Is(err, ErrRunAlreadyFinalized)`); `TestClient_TakeoverRun409` → `ErrTakeoverLost`; `TestClient_CreateChildRunIdempotentSendsKey`.
  - `TestLogPusher_TrackOffsetsEndOffsets`: `TrackOffsets("k/stdout", 100)`; write `"ab\ncd\n"` then flush → lines `ab`(EndOffset 103), `cd`(106).
  - `TestLogPusher_OffsetsCountRawBytesNotMasked`: masker replaces `SECRET`→`***`; write `"x SECRET\n"` → EndOffset `start+9`.
  - `TestLogPusher_UntrackedWritesCarryNoOffset` (**Review Focus 5**): tracked `"a\n"`, untracked `"diag\n"`, tracked `"b\n"` → `diag` has empty `StreamKey`; `b` has EndOffset `start+4`.
- [ ] **Step 2: Run, expect FAIL** — `go test ./internal/agent/ -run 'TestClient_AppendJournal|TestClient_TakeoverRun409|TestClient_CreateChildRunIdem|TestLogPusher_' -v`.
- [ ] **Step 3: Implement** (offset counter lives beside `buf`; `flushLocked` computes per-line end offsets from the raw chunk before masking).
- [ ] **Step 4: Run, expect PASS** — same, then `go test ./internal/agent/ -run 'LogPusher|Client' -v` (existing `logpusher_maskboundary_test.go`, `logpusher_order_test.go` unchanged).
- [ ] **Step 5: Commit** — `agent: durable-run client calls and offset-tracking log pusher`

---

### Task 7: Journal primitive

**Files:**
- Create: `internal/agent/journal.go`, `internal/agent/journal_keys.go`, tests `internal/agent/journal_test.go`, `internal/agent/journal_keys_test.go`

**Interfaces:**
- Consumes: Task 6 client methods; `api.JournalEntry`.
- Produces:
  - `type JournalTransport interface { AppendJournal(ctx context.Context, runID string, epoch int, entries []api.JournalEntry) error }`; `func NewClientJournalTransport(c *Client, agentID string) JournalTransport`
  - `type ReplayPolicy int` with `ReplayRerun` (intent without result: call fn again), `ReplayResume` (call fn with the recorded intent), `ReplayFail` (return `*UnprovableEffectError{Key}` without calling fn).
  - `func NewJournal(t JournalTransport, runID string, epoch int, entries []api.JournalEntry, logOffsets map[string]int64, lifecycle context.Context) *Journal`
  - `(*Journal)` methods, all nil-safe (nil = host agent, journaling off): `Enabled() bool`, `Epoch() int`, `Claim() (api.ClaimResponse, bool)`, `HasResult(key string) bool`, `LogOffsets(execKey string) LogOffsets`, `MarkLost()`, `Lost() bool`, `Stopped() bool` (`Lost() || lifecycle done`), `OnStop(fn func())`, `NextRegSeq() int64`.
  - `func JournalDo[T any](ctx context.Context, j *Journal, key, kind string, policy ReplayPolicy, intent any, fn func(ctx context.Context, prior json.RawMessage) (T, error)) (T, error)`
  - `func JournalRecord[T any](ctx context.Context, j *Journal, key, kind string, compute func() T) (T, error)` — single result row; replay returns the recorded value.
  - Row layout: intent row `{Key: key, Kind: kind, Payload: {"intent": <intent>}}`; result row `{Key: key + "#r", Kind: "result", Payload: {"value": <T>, "error": "<msg or empty>"}}`. A replayed non-empty `error` returns `&ReplayedError{Msg}`.
  - Errors: `ErrRunTakenOver` (transport 403 or 409 → `MarkLost`, run `OnStop` callbacks), `ErrJournalAbandoned` (lifecycle done: **no result row is written** after fn returns), `*JournalRejectedError{Key, Status}` (422). `ErrRunAlreadyFinalized` from the transport switches the journal off (`Enabled() == false`) and the current and later `JournalDo` calls run fn live without recording. Other transport errors retry with `RetryInitialWait` backoff until success or `Stopped()`.
  - Appends are serialized by a mutex; seq = last+1 assigned under it.
  - `journal_keys.go`: phase constants `PhaseMain="main"`, `PhaseDrain1="drain1"`, `PhaseFinally="finally"`, `PhaseDrain2="drain2"`, `PhaseClose="close"`; `func StepKey(phase string, step api.ClaimStep) string` → `"<phase>/s<Index>"` plus `"/v=" + url.QueryEscape(MatrixKey)` when set; `func ExecKey(runID, journalKey string) string` → first 32 hex chars of SHA-256(`runID + "\x00" + journalKey`); `type LogOffsets struct{ Stdout, Stderr int64 }`; `type StepExec struct { Key string; Offsets LogOffsets; AttachOnly bool; Detach func() bool }`; `func WithStepExec(ctx context.Context, se StepExec) context.Context`; `func StepExecFrom(ctx context.Context) (StepExec, bool)`; `func (se StepExec) StreamKey(stream string) string` → `se.Key + "/" + stream`.

- [ ] **Step 1: Write failing tests** (in-memory `fakeJournalTransport` recording appended entries and able to return a configured error):
  - `TestJournalDo_NilJournalCallsFnDirectly` (zero appends).
  - `TestJournalDo_LiveAppendsIntentThenResult`: seqs 1,2; keys `k`, `k#r`.
  - `TestJournalDo_ReplayReturnsRecordedWithoutCallingFn` (fn counter stays 0; value equal).
  - `TestJournalDo_ReplayRecordedErrorReturnsReplayedError`.
  - `TestJournalDo_IntentOnly` table: `ReplayRerun` → fn called again with `prior` = the recorded intent, and only the result row is appended; `ReplayResume` → fn receives the recorded intent; `ReplayFail` → `*UnprovableEffectError`, fn not called.
  - `TestJournalDo_LifecycleCancelledRecordsNoResult` (**Review Focus 2**): fn cancels the lifecycle context then returns `(1, nil)` → `ErrJournalAbandoned`, only the intent row appended.
  - `TestJournalDo_Forbidden403MarksLostAndStops`: transport 403 → `ErrRunTakenOver`, `Lost()`, `OnStop` callback ran once.
  - `TestJournalDo_AlreadyFinalizedDisablesJournaling`: transport returns `ErrRunAlreadyFinalized` → fn still runs, returns its value, `Enabled() == false`, later calls append nothing.
  - `TestJournalDo_ConcurrentSeqsContiguous`: 50 goroutines → appended seqs are exactly 1..100.
  - `TestJournalRecord_ReplayIgnoresCompute`.
  - `TestNextRegSeq_ContinuesAfterReplayedMax`: entries contain kind `reg` values 3 and 7 → next is 8.
  - `TestStepKey_Deterministic` (`main/s4/v=os%3Dlinux` for MatrixKey `os=linux`), `TestExecKey_StableAndSafe` (32 hex chars; same input same output).
- [ ] **Step 2: Run, expect FAIL** — `go test ./internal/agent/ -run 'TestJournal|TestNextRegSeq|TestStepKey|TestExecKey' -v`.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run, expect PASS** — same command with `-race`.
- [ ] **Step 5: Commit** — `agent: run journal primitive with replay semantics`

---

### Task 8: Orchestrator I — durable entry point, run start, stop semantics, matrix, `if:`

**Files:**
- Modify: `internal/agent/orchestrator.go:212-305` (entry, timeout, poller), `:656-708` (`if:`), `:1300-1301` (main pipeline call)
- Modify: `internal/agent/pipeline.go:183-223`
- Create test harness: `internal/agent/durable_harness_test.go`; tests `internal/agent/orchestrator_durable_test.go`

**Interfaces:**
- Consumes: Task 7.
- Produces:
  - `func RunClaimDurable(ctx context.Context, client *Client, agentID string, c api.ClaimResponse, b ExecBackend, j *Journal)`; `RunClaim(...)` becomes `RunClaimDurable(..., nil)`.
  - `func runPipelineJ(ctx context.Context, j *Journal, phase string, stages []api.ClaimStage, getData func() dsl.TemplateData, maxCombos int, mode ConcurrencyMode, run func(context.Context, api.ClaimStep) error) error`; `RunPipeline` delegates with `j == nil`.
  - Journal keys/payloads (exact):
    - `run/start` (`JournalRecord`): `{"startedAt": RFC3339Nano, "jobDeadline": RFC3339Nano|null}`; the job timeout becomes `context.WithDeadline(ctx, jobDeadline)`.
    - `run/cancel` (`JournalRecord`): `{"by": "master"|"reaped"}` written by the poller when it observes a terminal status.
    - `<phase>/s<Index>/matrix` (`JournalRecord`): `[{"key": MatrixKey, "values": MatrixValues}]`; replay builds the variants from the record, not from `ExpandMatrixStep`.
    - `<StepKey>/if` (`JournalDo`, `ReplayRerun`): value `{"run": bool, "err": string, "warnings": []string}`; the Skipped report and `recordIfDiagnostic` lines are sent inside fn.
  - Stop semantics: `j.OnStop(cancelRun)`; the step runner returns `errJournalStopped` when `j.Stopped()`; after the main pipeline, `if j.Stopped() { return }` before drains, `finally:` and `FinishRun`; the `CloseScopes` defer is skipped when `j.Stopped()`.
  - Poller: in addition to today's checks, when `j.Enabled()` and (`run.ClaimedBy != agentID` or `run.ClaimEpoch != j.Epoch()`) → `j.MarkLost()`.
  - Harness (test-only): `newDurableHarness(t) *durableHarness` — httptest controller with journal append/get, steps, logs, outputs, finish, run status; `fakeDurableBackend` implementing `ExecBackend`, honouring `StepExec` (per exec key: started once; scripted exit/stdout; resume writes from offsets) and counting starts per exec key; `h.runUntil(c, stopAt func(event) bool)` cancels the lifecycle context at a chosen event and returns; `h.resume(c)` runs `RunClaimDurable` again with `NewJournal(entries so far)` and a new agent ID after `h.takeover()`.

- [ ] **Step 1: Write failing tests** (`orchestrator_durable_test.go`):
  - `TestDurable_NilJournalMatchesRunClaim`: same claim through `RunClaim` and `RunClaimDurable(nil)` → identical step reports and finish status.
  - `TestDurable_RunStartReplayedKeepsJobDeadline`: job `timeoutMinutes` 1; first agent records `run/start` then dies; resume 30 s later (fake clock via recorded value) → job context deadline equals the recorded one.
  - `TestDurable_MatrixReplayUsesRecordedVariants`: matrix source `{{ .Steps.gen.outputs.list }}`; resume with a different `gen` output in template data → executed variant keys equal the recorded list.
  - `TestDurable_IfNotReevaluatedOnReplay`: `if:` diagnostic line appears once across both agents.
  - `TestDurable_LostStopsWithoutFinishOrTeardown`: poller sees `ClaimedBy` = other → no `FinishRun`, `CloseScopes` not called, `finally:` steps not started.
- [ ] **Step 2: Run, expect FAIL** — `go test ./internal/agent/ -run 'TestDurable_' -v`.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run, expect PASS** — same with `-race`; then the full host suite `go test ./internal/agent/...` unchanged.
- [ ] **Step 5: Commit** — `agent: durable RunClaim entry, run start, matrix and if journaling`

---

### Task 9: Orchestrator II — step attempts, retry, timeouts, outputs

**Files:**
- Modify: `internal/agent/orchestrator.go:709-717` (step timeout), `:801-1130` (attempt loop, outputs, report)
- Modify: `internal/agent/backend.go` (doc comment: backends read `StepExecFrom(ctx)`; host ignores it)
- Test: `internal/agent/orchestrator_durable_test.go`

**Interfaces:**
- Consumes: Tasks 7–8.
- Produces (keys/payloads):
  - `<StepKey>/start` (`JournalRecord`): `{"startedAt", "deadline"|null}` — replaces `time.Now()` for `started`/`stepStart` and the non-retry `context.WithTimeout` (now `WithDeadline`). The `Running` report is sent only when this record is fresh.
  - `<StepKey>/a<n>` (`JournalDo`, `ReplayResume`): intent `{"execKey", "startedAt", "deadline"|null}`; value `{"exitCode": int, "errClass": ""|"exec"|"timeout"|"cancelled", "errMsg": string, "endedAt"}`. fn sets `WithStepExec(attemptCtx, StepExec{Key: intent.execKey, Offsets: j.LogOffsets(execKey), Detach: j.Stopped})` and calls the backend exactly as today. `execKey = ExecKey(c.RunID, "<StepKey>/a<n>")`.
  - `<StepKey>/a<n>/backoff` (`JournalRecord`): `{"wakeAt"}`; the wait is `retrySleep(stepCtx, time.Until(wakeAt))`; the separator line is written inside this record's compute so it is not repeated.
  - `<StepKey>/outputs` (`JournalDo`, `ReplayRerun`): value `{"sent": [keys]}` — `SetStepOutputs` is idempotent.
  - `<StepKey>/report` (`JournalDo`, `ReplayRerun`): final `ReportStep`.
  - Replay of a completed successful attempt of a step with `outputs:`: call the same backend method with `StepExec{Key: execKey, AttachOnly: true}` and writers `(&stdoutBuf, io.Discard)`; `ErrStepDirMissing` (new, `var ErrStepDirMissing = errors.New("step output directory missing")`) fails the step with run-log line `unified-cd: step %q: its outputs cannot be re-evaluated after an agent takeover because the step's output file in the pod is gone`.
  - For a scoped step replayed from the journal, `stepScope` is recovered with `b.EnsureScope` (adopted pod; no creation).
  - Diagnostic writes use `UntrackedWriter(shippedStderr)` (exec-error line, `:991`) and the panic line.

- [ ] **Step 1: Write failing tests:**
  - `TestDurable_FinishedStepNotRerun`: die after step 1 result → resume → backend start count for step 1's exec key == 1; reports identical to a no-loss run.
  - `TestDurable_ResumeMidStepNoLossNoDup` (**Review Focus 5**): die while step 2 streams lines 1–50 (controller accepted up to line 30); resume → step 2 started once, stored lines for step 2 are exactly 1..100 in order, and the exec-error diagnostic (forced once) has no `StreamKey`.
  - `TestDurable_RetryBackoffResumesAtRecordedWake`: die during backoff after attempt 1 → resume waits only the remainder; attempt numbering continues at 2; separator line appears once.
  - `TestDurable_StepTimeoutUsesRecordedDeadline`.
  - `TestDurable_DrainCancelLeavesAttemptOpen` (**Review Focus 2**): cancel lifecycle mid-attempt → journal has the attempt intent and no `#r` row; no `Failed` report sent.
  - `TestDurable_SecretOutputReevaluatedFromStdout`: output `{{ .Stdout }}` contains a secret value → first agent sends no step output (filtered) and records outputs; resume with re-fetched secrets → `.Steps.x.outputs.k` visible to step 3's template, still not sent to the controller.
  - `TestDurable_OutputFileGoneFailsExplicitly`: fake backend returns `ErrStepDirMissing` on attach-only → step Failed, run log contains `outputs cannot be re-evaluated`.
- [ ] **Step 2: Run, expect FAIL** — `go test ./internal/agent/ -run 'TestDurable_' -v`.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run, expect PASS** — same with `-race`; `go test ./internal/agent/...`.
- [ ] **Step 5: Commit** — `agent: journal step attempts, retry backoff and outputs`

---

### Task 10: Orchestrator III — approvals, `call:`, cache and artifact effects

**Files:**
- Modify: `internal/agent/orchestrator.go:719-799` (approval, cache, upload, download), `:824-843` (call)
- Modify: `internal/agent/approval.go` (deadline parameter), `internal/agent/callstep.go` (idempotency key)
- Test: `internal/agent/orchestrator_durable_test.go`; `internal/controller/api_artifacts_test.go`; `internal/cache/cache_test.go`

**Interfaces:**
- Consumes: Tasks 6–9.
- Produces:
  - `func WaitForApprovalUntil(ctx context.Context, c *Client, agentID, runID string, step api.ClaimStep, poll time.Duration, deadline time.Time) bool`; `WaitForApproval` computes the deadline and delegates.
  - `<StepKey>/approval` (`JournalDo`, `ReplayRerun`): intent `{"deadline"}`; value `{"approved": bool}`. `CreatePendingApproval` is `ON CONFLICT DO NOTHING`, so re-running is safe.
  - `func ExecuteCallStepKeyed(ctx context.Context, client *Client, agentID, runID string, step api.ClaimStep, tplData dsl.TemplateData, idempotencyKey string) (map[string]string, string, error)`; `ExecuteCallStep` delegates with `""`.
  - `<StepKey>/call` (`JournalDo`, `ReplayRerun`): value `{"childRunId", "status"}`; idempotency key = `<StepKey>/call`. Child outputs are re-read with `GetRunOutputs` on replay (already filtered at the child).
  - `<StepKey>/cache-restore` (`ReplayRerun`): value `{"hit": bool, "key", "path", "ttlDays"}` — the save hook is re-registered from the value on replay; `<StepKey>/upload`, `<StepKey>/download` (`ReplayRerun`).

- [ ] **Step 1: Write failing tests:**
  - `TestDurable_CallStepCreatesOneChild`: die after child creation but before the `#r` row → resume → harness saw two create requests with the same `idempotencyKey` and returned one child ID; step output from the child present once.
  - `TestDurable_ApprovalWaitResumesWithRecordedDeadline`: die while waiting; approve via harness after resume → step Succeeded; deadline unchanged.
  - `TestDurable_CacheRestoreReplayReregistersSave`: die after restore → resume → exactly one `CacheSave` in drain 1 with the recorded key.
  - `TestDurable_UploadCutOffIsRerun`: die inside upload (intent only) → resume uploads once more; step Succeeded once.
  - Idempotency pins (expected PASS immediately; they record the property the spec requires): `TestArtifactUpload_SameNameTwiceOverwrites` (controller: second PUT of `runs/<id>/artifacts/out` → 2xx, download returns the second body) and `TestCacheSave_SameKeyTwiceOverwrites` (internal/cache).
- [ ] **Step 2: Run, expect FAIL** for the `TestDurable_*` tests — `go test ./internal/agent/ -run 'TestDurable_(Call|Approval|Cache|Upload)' -v`; `go test ./internal/controller/ -run TestArtifactUpload_SameNameTwice ./internal/cache/ -run TestCacheSave_SameKeyTwice -v` → PASS.
- [ ] **Step 3: Implement.** If either idempotency pin fails, stop and report: the spec's re-execution of cut-off sidecar operations depends on it.
- [ ] **Step 4: Run, expect PASS** — all of the above with `-race`.
- [ ] **Step 5: Commit** — `agent: journal approvals, call children, cache and artifact effects`

---

### Task 11: Orchestrator IV — hooks, `finally:`, close phase

**Files:**
- Modify: `internal/agent/agent.go:72-84` (`deferredHook`, `postHookEntry` gain `regSeq int64`)
- Modify: `internal/agent/orchestrator.go:1081-1101` (registration), `:1192-1298` (`drainHooks`), `:1303-1381` (finally), `:1383-1499` (outputs/finish), `:318-339` (close defer), `:1611-1720` (`executeCacheStep` registration)
- Test: `internal/agent/orchestrator_durable_test.go`

**Interfaces:**
- Consumes: Tasks 7–10.
- Produces (keys/payloads):
  - `<StepKey>/post-reg`, `<StepKey>/cache-reg` (`JournalRecord`, kind `reg`): `{"seq": j.NextRegSeq()}`; non-durable runs use a local counter so ordering code is shared.
  - `drainHooks` sorts both detached slices by `regSeq` ascending; saves run ascending, post hooks descending (LIFO).
  - `drain<k>/enter` (`JournalRecord`): `{"deadline"}`; the hook context is `WithDeadline(WithoutCancel(ctx), deadline)`.
  - `drain<k>/hook/<regSeq>` (`JournalDo`, `ReplayResume`, `StepExec` with `ExecKey(runID, key)`) for post hooks; `drain<k>/save/<regSeq>` (`ReplayRerun`) for cache saves.
  - `finally/enter` (`JournalRecord`): `{"failed", "cancelled", "durationNanos", "failures": []dsl.StepFailure, "deadline"}` — replaces the frozen view, `finalView.Duration` and the `finallyCtx` deadline.
  - `close/enter` (`JournalRecord`): `{"deadline"}` for `CloseScopes`; `close/run-outputs` (`JournalDo`, `ReplayRerun`) wraps `SetRunOutputs`. `FinishRun` itself is not journaled (finalization deletes the journal).

- [ ] **Step 1: Write failing tests:**
  - `TestDurable_PostHookLIFOAfterReplay`: parallel group of 3 steps with `post:` finishing in order B, A, C; die after drain 1 started hook C → resume → hook order C, A, B; C started once.
  - `TestDurable_FinallyReplayKeepsFrozenView`: die inside `finally:` → resume → `UNIFIED_RUN_STATUS`, failures JSON and duration env equal the first agent's; finally phase deadline equal.
  - `TestDurable_FinallyHooksDrainOnceEach`.
  - `TestDurable_RunOutputsPromotedOnce`.
  - `TestDurable_EndToEndEquivalence` (table over die points: each journal append index of a fixed job with matrix, parallel, retry, post, finally) → final status, step report set (deduplicated by step/variant/status) and stored log lines equal the no-loss run; every exec key started at most once.
- [ ] **Step 2: Run, expect FAIL** — `go test ./internal/agent/ -run 'TestDurable_' -v`.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run, expect PASS** — `go test -race ./internal/agent/...` (host suites unchanged, including `orchestrator_finally_hooks_test.go` and the `post-hooks-lifo` parity case).
- [ ] **Step 5: Commit** — `agent: journal hook drains, finally entry and close phase`

---

### Task 12: `ucd-sh` supervisor subcommands

**Files:**
- Create: `internal/shim/detached.go`, `internal/shim/detached_unix.go`, `internal/shim/detached_other.go`, test `internal/shim/detached_test.go` (`//go:build linux`)
- Modify: `cmd/ucd-sh/main.go:18-109` (dispatch, `usage`), test `cmd/ucd-sh/main_test.go`
- Regenerate: `internal/shim/embedded/ucd-sh-amd64`, `ucd-sh-arm64`, `ucd-sh-source.sha256`

**Interfaces:**
- Produces (`internal/shim`):
  - Files in a step directory: `stdout`, `stderr` (0600, append), `pid` (decimal process-group ID, written atomically the same way), `exit` (decimal exit code, written via a uniquely named `exit.tmp-*` file in the same directory + rename; a signal death is `128+signo`).
  - `const StepsDir = "/.ucd/steps"`
  - `var ErrStepDirMissing = errors.New("step directory missing")`
  - `func ExecDetached(dir string, attachOnly bool, argv []string) error` — parent `filepath.Dir(dir)` created if absent and chmod `01777` (tolerate `EEXIST`; retry `EACCES` for up to 1 s); `os.Mkdir(dir, 0700)` is the start-once lock: `EEXIST` → return nil without starting; `attachOnly` and absent → `ErrStepDirMissing`. On creation, re-exec `os.Executable()` as `__supervise --dir <dir> -- argv` with `Setsid: true`, stdio `/dev/null`, then wait up to 10 s for `pid`.
  - `func Supervise(dir string, argv []string) int` — opens the output files, starts argv with `Setpgid: true`, writes `pid`, waits, writes `exit`.
  - `type DetachedState struct { State string; ExitCode int }` with `State` one of `"starting"` (dir, no `pid`), `"running"`, `"exited"`, `"missing"`; `func Status(dir string) (DetachedState, error)`.
  - `func Follow(ctx context.Context, dir string, fromStdout, fromStderr int64, stdout, stderr io.Writer, poll time.Duration) error` — streams new bytes of both files from the offsets; returns nil once `exit` exists and both files are drained.
  - `func Signal(dir string, sig syscall.Signal) error` — `kill(-pgid, sig)`; nil when already exited.
- Produces (`cmd/ucd-sh`): `ucd-sh exec-detached --dir D [--attach-only] -- argv...` (exit 0 started or present, 3 `ErrStepDirMissing`, 1 error); `ucd-sh follow --dir D --stdout-from N --stderr-from M` (poll 200 ms; exit 0 complete, 1 error); `ucd-sh status --dir D` (prints `starting`, `running`, `exited <n>` or `missing`; exit 0); `ucd-sh signal --dir D TERM|KILL`; hidden `ucd-sh __supervise --dir D -- argv`.

- [ ] **Step 1: Write failing tests:**
  - `TestExecDetached_StartsOnceAndRecordsExit`: `sh -c 'echo out; echo err >&2; exit 7'` → `Status` eventually `exited 7`; files contain `out\n`/`err\n`; second `ExecDetached` with the same dir does not start again (a counter file appended by the command has one line).
  - `TestExecDetached_StepDirMode0700` and parent mode `01777`.
  - `TestExecDetached_AttachOnlyMissing` → `ErrStepDirMissing`.
  - `TestExecDetached_SurvivesCallerExit`: the caller process exits (subprocess helper) while the command sleeps 1 s → exit recorded.
  - `TestFollow_FromOffsetsStreamsRemainder`: offsets (4,0) of `"abc\ndef\n"` → follow emits `def\n` only.
  - `TestSignal_TermKillsProcessGroup`: `sh -c 'sleep 60 & wait'` → `Signal(TERM)` → `exited 143`; no `sleep` left in the group.
  - `TestRun_ExecDetachedUsage` etc. in `cmd/ucd-sh/main_test.go` for flag parsing and exit codes.
- [ ] **Step 2: Run, expect FAIL** — `go test ./internal/shim/ ./cmd/ucd-sh/ -run 'Detached|Follow|Signal|ExecDetached' -v` (on Linux or in `docker run --rm -v "$PWD:/work" -w /work golang:1.26.10 go test ...`).
- [ ] **Step 3: Implement**; then regenerate the shim: `go generate ./internal/shim/embedded/...` (or the docker form printed by `internal/shim/embedded/freshness_test.go`).
- [ ] **Step 4: Run, expect PASS** — same command, plus `go test ./internal/shim/... ./internal/agent/ -run 'Shim'`.
- [ ] **Step 5: Commit** — `ucd-sh: detached step supervisor (exec-detached, follow, status, signal)`

---

### Task 13: k8s executor and backend — detached execution

**Files:**
- Create: `internal/k8sagent/detached.go`, tests `internal/k8sagent/detached_test.go`, `internal/k8sagent/detached_k8s_test.go` (`//go:build k8s`)
- Modify: `internal/k8sagent/backend.go:238-300` (`RunDefault`, `RunNamedContainer`, `RunInScope`), `:1259-1283` (`RunPostHook`), `:1313-1340` (`StepLogWriters`)

**Interfaces:**
- Consumes: Task 7 `StepExec`, `StepExecFrom`, `LogOffsets`; Task 6 `TrackOffsets`; Task 12 CLI.
- Produces:
  - `const signalGrace = 10 * time.Second`; `const detachedStartGrace = 30 * time.Second`; `const followRetryDelay = time.Second`
  - `var errDetachedStartLost = errors.New("step start was interrupted before the command was launched")` — returned when `status` stays `starting` past `detachedStartGrace`; the orchestrator reports it as an exec error.
  - `func (e *Executor) RunDetached(ctx context.Context, podName, container string, se agentlib.StepExec, argv []string, stdout, stderr io.Writer) (int, error)` — algorithm:
    1. exec `ucd-sh exec-detached --dir /.ucd/steps/<se.Key> [--attach-only] -- argv`; exit 3 → `agentlib.ErrStepDirMissing`.
    2. loop: exec `ucd-sh follow` from the counted offsets (start `se.Offsets`, advanced by counting writers wrapped around `stdout`/`stderr`); a stream error that is not `ctx` → wait `followRetryDelay`, re-follow (pod loss is surfaced by the caller's `explainPodLoss`).
    3. `ctx.Done()`: if `se.Detach != nil && se.Detach()` → return `ctx.Err()` **without** any signal; else `signal TERM`, keep following on `context.WithoutCancel` for `signalGrace`, then `signal KILL`.
    4. exec `ucd-sh status`: `exited n` → return `n, nil`.
  - k8s backend: when `StepExecFrom(ctx)` is present, the four run methods build `argv := buildEnvShellCommand(shell, script, env)` and call `RunDetached`; otherwise today's `ExecStep`. `StepLogWriters` calls `TrackOffsets(se.StreamKey("stdout"|"stderr"), se.Offsets.Stdout|Stderr)` when ctx carries a `StepExec`.

- [ ] **Step 1: Write failing tests** (`detached_test.go` with a fake exec runner interface `detachedExecer` injected into `RunDetached`'s helper):
  - `TestRunDetached_ResumeFollowsFromOffsets`: offsets (10,3) → the first follow argv contains `--stdout-from 10 --stderr-from 3`.
  - `TestRunDetached_FollowDropReconnectsFromCountedOffsets`: follow fails after 5 bytes → second follow starts at `--stdout-from 5`; output bytes not duplicated.
  - `TestRunDetached_CancelSignalsTermThenKill`.
  - `TestRunDetached_DetachedStopDoesNotSignal` (**Review Focus 4**): `Detach()` true, ctx cancelled → no `signal` exec issued, error returned.
  - `TestRunDetached_AttachOnlyMissingMapsError` → `errors.Is(err, agentlib.ErrStepDirMissing)`.
  - `TestRunDetached_StartingTooLongFails` → `errDetachedStartLost`.
  - kind (`detached_k8s_test.go`): `TestDetachedExec_SurvivesExecStreamLoss_K8s` — start `sleep 3; echo done`, cancel the follow stream, re-run `RunDetached` with the same key → exit 0, output `done` once, `exec-detached` started the command once.
- [ ] **Step 2: Run, expect FAIL** — `go test ./internal/k8sagent/ -run 'TestRunDetached' -v`; `go test -tags k8s ./internal/k8sagent/ -run TestDetachedExec_ -v` (kind cluster; `UCD_K8S_TEST_SHIM_IMAGE` as in `testutil_k8s_test.go`).
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run, expect PASS** — same commands; then `go test ./internal/k8sagent/` (non-durable paths unchanged: no `StepExec` → `ExecStep`).
- [ ] **Step 5: Commit** — `k8s-agent: detached step execution with resumable follow`

---

### Task 14: k8s agent — durable claims, pod-ready journaling, teardown guard, pool, chart

**Files:**
- Modify: `internal/k8sagent/config.go:21-110` (`DurableRuns *bool yaml:"durableRuns,omitempty"`), `:420-520` (env `UNIFIED_K8S_DURABLE_RUNS`)
- Modify: `internal/k8sagent/agent.go:110-112` (capabilities), `:133-147` (register `AgentName`), `:288-295` (claim request), `:357-545` (`executeRun`)
- Modify: `internal/k8sagent/scopepod.go:48-110` (labels), `internal/k8sagent/backend.go:537-640,855-966` (scope creation records)
- Modify: `internal/k8sagent/pool.go:336-413` (`Restore`)
- Modify: `charts/unified-cd/templates/_helpers.tpl:253-267`, `charts/unified-cd/values.yaml:178-183` (comment), `internal/helmchart/agent_test.go`
- Modify: `docs/reference/configuration.md:685-800` (k8s agent config table: `durableRuns`, `agentName` durable note)
- Test: `internal/k8sagent/config_test.go`, `agent_capabilities_test.go`, `pool_test.go`, `orchestrate_test.go`, `scopepod_test.go`

**Interfaces:**
- Consumes: Tasks 6–13.
- Produces:
  - `func (c *Config) DurableEnabled() bool` — `(DurableRuns == nil || *DurableRuns) && AgentName != ""`.
  - `func k8sAgentCapabilities(durable bool) []string` — appends `dsl.CapDurable` when true.
  - `type podReadyRecord struct { PodName, PodUID string; Pooled bool; MountPath string; VolumePaths map[string]string; Volumes []agentlib.MountedVolume; ClaimSince time.Time }` journaled as `run/pod-ready` (`JournalRecord`) right after `awaitPodRunning` succeeds; `run/workspace-cleared` (`JournalDo`, `ReplayRerun`) wraps both `clearReusedWorkspace` calls.
  - `executeRun` builds `j := agentlib.NewJournal(agentlib.NewClientJournalTransport(a.client, a.cfg.AgentID), c.RunID, c.ClaimEpoch, nil, nil, ctx)` when `c.Durable`, stores it on the backend (`k8sBackend.journal`), and calls `RunClaimDurable`. Every teardown defer (pod delete, pool release, `releaseVolumes`, sidecar pump stop already in `CloseScopes`) is skipped when `j.Stopped()`.
  - Scope pods gain label `unified-cd/scopeKey: <first 40 hex of SHA-256(scopeKey(step))>` and annotation `unified-cd/scopeKey: <scopeKey(step)>`; after creation the backend records `scope/<labelHash>` (`JournalRecord`, `{"pod": name}`).
  - `Restore`: an in-use pooled pod whose run is not terminal **and** `run.Durable` is skipped (left for takeover); non-durable keeps today's delete.
  - Chart: `agentName: unified-cd-k8s-agent` in `unified-cd.agentConfigDefault` (user `agent.config.agentName` still wins).

- [ ] **Step 1: Write failing tests:**
  - `TestConfig_DurableEnabled` table: unset+agentName → true; unset+no agentName → false; `durableRuns:false` → false; env `UNIFIED_K8S_DURABLE_RUNS=false` → false.
  - `TestK8sAgentCapabilities_Durable`.
  - `TestExecuteRun_DurableJournalsPodReadyBeforeFirstStep` (fake PM/backend from `fakepm_test.go`): journal order `claim`, `run/pod-ready`, then `run/start`.
  - `TestExecuteRun_StoppedSkipsPodDeleteAndVolumeRelease`: journal transport returns 403 at the first step's intent → `DeletePod` and the volume release not called.
  - `TestBuildScopePod_ScopeKeyLabelAndAnnotation`.
  - `TestPoolRestore_KeepsInUsePodOfRunningDurableRun` and `TestPoolRestore_DeletesInUsePodOfRunningNonDurableRun`.
  - `TestAgentConfig_DefaultAgentName` (helmchart): rendered config has `agentName: unified-cd-k8s-agent`; `--set agent.config.agentName=x` → `x`.
- [ ] **Step 2: Run, expect FAIL** — `go test ./internal/k8sagent/ -run 'TestConfig_Durable|TestK8sAgentCapabilities_Durable|TestExecuteRun_Durable|TestExecuteRun_Stopped|TestBuildScopePod_ScopeKey|TestPoolRestore_' -v`; `go test ./internal/helmchart/ -run TestAgentConfig_DefaultAgentName -v`.
- [ ] **Step 3: Implement**; document `durableRuns` (default `true`, needs `agentName`; env `UNIFIED_K8S_DURABLE_RUNS`) in `docs/reference/configuration.md`.
- [ ] **Step 4: Run, expect PASS** — same, then `go test ./internal/k8sagent/ ./internal/helmchart/` and `helm lint --strict charts/unified-cd`.
- [ ] **Step 5: Commit** — `k8s-agent: durable claims, pod-ready journaling and default agentName`

---

### Task 15: k8s agent — takeover loop, resume, pre-ready requeue, zombie

**Files:**
- Create: `internal/k8sagent/takeover.go`, tests `internal/k8sagent/takeover_test.go`, `internal/k8sagent/takeover_k8s_test.go` (`//go:build k8s`)
- Modify: `internal/k8sagent/agent.go:271-347` (`k8sClaimLoop`), `internal/k8sagent/backend.go` (adopt), `internal/k8sagent/sidecar_logs.go:25-60`, `internal/k8sagent/volumes_lock.go`

**Interfaces:**
- Consumes: Tasks 6, 7, 13, 14.
- Produces:
  - `const orphanPollInterval = 10 * time.Second`
  - `func (a *K8sAgent) pollOrphans(ctx, runCtx context.Context, sem chan struct{}, wg *sync.WaitGroup, activeRuns *agentlib.RunSet, detached bool)` — called from `k8sClaimLoop` at most every `orphanPollInterval` when `a.cfg.DurableEnabled()`; for each orphan while a `sem` slot is free: `activeRuns.Add(runID)` **before** `TakeoverRun`; on `ErrTakeoverLost`/error → `activeRuns.Remove` and release the slot; on success dispatch `a.resumeRun(runCtx, runID, epoch)` under the same `wg`/slot/`activeRuns`/`podBindings` defers as a claim.
  - `func (a *K8sAgent) resumeRun(ctx context.Context, runID string, epoch int)`:
    1. `GetJournal`; `AlreadyFinalized` → return. Claim = seq-0 payload; `j := NewJournal(..., epoch, entries, resp.LogOffsets, ctx)`.
    2. No `run/pod-ready` → **pre-ready requeue**: delete pod `ucd-run-<runID[:16]>` and any pooled pod annotated `annoPoolRunID=runID`, `a.unlockRunVolumes(ctx, runID)`, `RequeueRun`; return.
    3. Else rebind: get the pod from the record; missing or not Running → `failRun(ctx, runID, "k8s: the run's pod was lost while no agent was driving it")`; otherwise `podBindings.Add`, `newK8sBackend` from the record, `b.adoptScopePods(ctx)`, sidecar `since` = `resp.SidecarLogSince[idx].Truncate(time.Second)` per sidecar (fallback `record.ClaimSince`), then `RunClaimDurable` with the same teardown defers as `executeRun` (pod delete / pool release / `unlockRunVolumes`).
  - `func (b *k8sBackend) adoptScopePods(ctx context.Context) error` — list pods `unified-cd/runId=<runID>`, group by `unified-cd/scopeKey`; for a key with a `scope/<hash>` record keep that pod and delete the others; insert `newAdoptedScopeEntry(podName)` (`done: true`, `claimed: true`, `once` consumed) under the annotation's raw key.
  - `func (a *K8sAgent) unlockRunVolumes(ctx context.Context, runID string)` — `unlockVolume` for every `<agentName>.*` PVC whose `annoVolumeHeldBy == runID`.
  - `k8sSidecarPump` gains `sinceByName map[string]metav1.Time` (nil → `since`).

- [ ] **Step 1: Write failing tests:**
  - `TestTakeoverLoop_RunActiveBeforeTakeoverCall` (**Review Focus 3**): fake client records the `activeRuns.Snapshot()` at the moment `TakeoverRun` is called → contains the run ID.
  - `TestTakeoverLoop_RespectsSlots`: `maxConcurrent` 1 with one run in flight → no takeover call.
  - `TestTakeoverLoop_LostRaceReleasesSlot`.
  - `TestResumeRun_PreReadyRequeues`: journal has only `claim` → `DeletePod("ucd-run-…")`, `RequeueRun` called, no `RunClaimDurable`.
  - `TestResumeRun_PodGoneFailsRun`.
  - `TestAdoptScopePods_KeepsRecordedDeletesExtra`.
  - kind with a real controller (`storetest.NewTestPostgres` + `controller.NewServer` + `httptest`, two in-process agents with `agentName` set):
    - `TestTakeover_LongStepContinues_K8s`: job `for i in $(seq 1 20); do echo $i; sleep 1; done`; agent A's lifecycle ctx is cancelled and its kube/HTTP transports are cut (`cutTransport`) mid-step; the controller's reaper runs with `staleAfter` 2 s; B takes over → run Succeeded, lines 1..20 stored exactly once, pod `ucd-run-*` deleted at the end by B.
    - `TestZombieAgent_StopsAndKeepsPod` (**Review Focus 4**): A's transports are blocked (not cut) mid-step; B takes over; A is unblocked → A's next journal write gets 403, A sends no `FinishRun`, issues no pod delete, no `signal` exec; B completes the run.
- [ ] **Step 2: Run, expect FAIL** — `go test ./internal/k8sagent/ -run 'TestTakeoverLoop_|TestResumeRun_|TestAdoptScopePods_' -v`; `go test -tags k8s ./internal/k8sagent/ -run 'TestTakeover_|TestZombieAgent_' -timeout 20m -v`.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run, expect PASS** — same commands; `go test -tags k8s ./internal/k8sagent/... -timeout 20m` (CI's k8s job command) stays green.
- [ ] **Step 5: Commit** — `k8s-agent: take over orphaned durable runs`

---

### Task 16: kind end-to-end — agent pod killed with `--grace-period=0 --force`

**Files:**
- Create: `scripts/e2e/durable-runs.sh`, `test/k8s-durable/jobs/{long-step,matrix-parallel,retry-backoff,post-hook,finally,call-parent,call-child,approval,pending-pod,secret-output}.yaml`, `test/k8s-durable/README.md` (how to run locally)
- Modify: `.github/workflows/ci.yml:356-360` (`helm` job `timeout-minutes: 45`), `:473-...` (write the admin PAT to `$RUNNER_TEMP/admin.pat`, mode 600, after the bootstrap exchange), new step `Durable runs survive agent loss` after `Assert the install works`

**Interfaces:**
- Consumes: the installed chart (2 agent replicas, default `agentName`), Tasks 1–15.
- Produces: `scripts/e2e/durable-runs.sh` with env `NS`, `UCD_TOKEN_FILE`; it starts its own port-forward on `18081`, applies the jobs, sets the controller env `UNIFIED_TAKEOVER_TIMEOUT=10m` (default), and:
  1. Triggers every scenario run concurrently and waits until each reaches its target state: (a) long step running (`seq 1 600` with `sleep 1`); (b) matrix stage with 3 parallel members running; (c) in retry backoff (`retry: {attempts: 3, backoff: 60s}` after an `exit 1`); (d) inside a 60 s `post:` hook; (e) inside a 60 s `finally:` step; (f) `call:` step waiting on a 90 s child; (g) waiting for approval; (h) claim pod Pending (`nodeSelector: {ucd-e2e/release: "yes"}`); (i) a step whose `outputs:` reads `{{ .Stdout }}` containing secret `E2E_SECRET` and a later step echoing `{{ .Steps.s.outputs.v }}` length.
  2. Finds the agent pod(s) that own the runs (`GET /api/v1/runs/{id}` `claimedBy`) and deletes them with `kubectl delete pod --grace-period=0 --force`.
  3. Labels the node `ucd-e2e/release=yes`, approves (g) via `POST /api/v1/runs/{runID}/approvals/{stepIndex}` after takeover.
  4. Waits (timeout 15 min) and asserts per run: final status as expected (all Succeeded; (c) Succeeded on attempt 3); `GET /api/v1/runs/{id}/steps` shows each step once with the expected `attempts`; the long step's log lines are exactly `1..600` with no gap or repeat; (f) has exactly one child run; (h) was requeued (status went Queued → Running; its steps ran once); (i) step log never contains the secret value and the dependent step saw the output; `mutex`/lock holders for runs with `spec.concurrency` are released once (job (a) carries `concurrency: {mutex: e2e}`).
  Exits non-zero with the failing scenario's letter.

- [ ] **Step 1: Write the script and job files** (assertions as listed; `set -euo pipefail`; every `curl`/`kubectl` time-bounded).
- [ ] **Step 2: Run against a local kind install, expect FAIL on a build without Tasks 1–15** (e.g. checkout of `main`): `NS=unified-cd UCD_TOKEN_FILE=/tmp/admin.pat scripts/e2e/durable-runs.sh` → `scenario a: run failed`.
- [ ] **Step 3: Wire the CI step** (`run: scripts/e2e/durable-runs.sh`, env `NS`, `UCD_TOKEN_FILE: ${{ runner.temp }}/admin.pat`).
- [ ] **Step 4: Run on this branch, expect PASS** — same command locally; CI `helm` job green.
- [ ] **Step 5: Commit** — `ci: kind end-to-end for durable runs across agent loss`

---

### Task 17: Documentation

**Files:**
- Modify: `docs/operator-manual/kubernetes-integration.md:319-371` — new subsection `### Durable runs and Spot nodes` under `## Resilience & concurrency` (what survives: agent pod loss while the job pod lives; what does not: job pod loss; group = cluster + namespace + `agentName`; `durableRuns`; takeover timing ≈ heartbeat staleness 90 s + reaper 30 s + `orphanPollInterval` 10 s; `takeoverTimeout`; secrets re-fetched and a changed secret is seen by later steps only; `.Agent`/`UNIFIED_AGENT_*` name the new agent after a takeover; sidecar logs may repeat up to one second; a run lost before its pod is ready is requeued; a cancelled run's `finally:` is not durable); extend `### Upgrading without failing runs` with the controller-first order and `unknown capability: durable`; update `### Keep-alive` / `### /.ucd shim injection` with `/.ucd/steps/<execKey>` (0700, raw output, deleted with the pod).
- Modify: `docs/operator-manual/high-availability.md:350-517` — `### k8s-agent replicas` (replicas take over each other's runs), `## Orphaned-Run Recovery` (durable branch in sections 1–4; thresholds table gains `takeoverTimeout 10m`, `orphanPollInterval 10s`), `## Failure Scenarios and Behavior` row "agent pod killed (Spot)".
- Modify: `docs/troubleshooting/runs-and-scheduling.md` and `docs/troubleshooting/steps-and-execution.md` — symptom entries with the exact strings `agent lost and no agent took the run over`, `its outputs cannot be re-evaluated after an agent takeover`, `step start was interrupted before the command was launched`, `k8s: the run's pod was lost while no agent was driving it`.
- Modify: `docs/reference/configuration.md` (verify Task 4/14 rows; add `agentName` "also the takeover group" note), `charts/unified-cd/README.md` (default `agentName`), `docs/contributing/invariants.md` (new entries: "Durable-run ownership is never cached"; "A durable step command starts once per exec key"; "Nothing is journaled after the agent's own lifecycle ends"), `README.md` feature summary (one line).

- [ ] **Step 1: Sweep for stale text** — `grep -rn "fails every run it owns\|ReconcileRuns\|stuck-run reaper\|failedRuns\|agentName" docs/ charts/unified-cd/README.md README.md` and list every statement that the durable branch makes wrong (e.g. "a restarted agent's runs are failed").
- [ ] **Step 2: Edit** the files above; each new error string appears verbatim.
- [ ] **Step 3: Verify** — `go test ./internal/config/ -run TestNoPIIInTrackedFiles`; `go test ./internal/dsl/ -run 'Templates|Examples'`; `grep -rn "durableRuns\|takeover-timeout\|UNIFIED_TAKEOVER_TIMEOUT\|UNIFIED_K8S_DURABLE_RUNS" docs/` shows each documented at least once in the reference and once in the operator manual.
- [ ] **Step 4: Commit** — `docs: durable runs on the Kubernetes agent`

---

## Self-Review

**Spec coverage**

| Spec section / bullet | Task(s) |
|---|---|
| Goals: survive agent loss, step keeps running, no re-execution, same status/reports/outputs/logs | 7–11, 13, 15, 16 |
| Goals: all job features across takeover | 8 (matrix, `if:`), 9 (retry, timeouts, outputs), 10 (approval, call, cache, artifact), 11 (post, finally, run outputs), 14–15 (sidecars, scope pods), 2/4 (locks untouched) |
| Takeover automatic within minutes | 4 (reaper, timeout), 15 (poll 10 s), 16 |
| Non-goals: job pod loss fails; host agent unchanged | 15 (`pod was lost`), 8 (`RunClaim` = nil journal), Global Constraints |
| Anti-goals: no second execution/child/effect; unprovable → explicit failure; never two drivers | 7 (`ReplayFail`, epoch), 9, 10 (idempotency key), 12 (start-once dir), 13 (`errDetachedStartLost`), 3/4 (guard, 409/403) |
| §1 table, seq rule, idempotent retry, conflict, endpoints, delete at finalization, size | 1, 3 |
| §2 claim snapshot seq 0, no secrets, takeover reads it; secrets re-fetched | 3, 15, 17 (documented) |
| §3 `durable` capability, `claim_epoch`, owner guard rejects old agent | 1, 3, 4, 7 |
| §3 agent group | 2, 3, 14 |
| §3 orphan detection (reaper, reconcile, heartbeat) → awaiting; timeout failure | 2, 4 |
| §3 orphaned polling within `maxConcurrent`, takeover 409 race | 4, 6, 15 |
| §3 locks stay held | 2 (no lock change; `TestStuckRunReaper_ExpiredTakeoverFails` checks release on failure), 16 |
| §4 journal handle passed by k8s agent, nil on host; `Do` semantics; deterministic keys | 7, 8, 14 |
| §4 table rows: workspace cleared, run start/deadline, matrix, `if:`, attempt start/result, backoff, approval, `call:`, hook/cache registration, hook execution, entering finally, cancellation, outputs | 14, 8, 8, 8, 9, 9, 10, 10, 11, 11, 11, 8, 9/11 |
| §4 completion order recorded; template data rebuilt | 11 (`regSeq`), 9 |
| §4 child creation idempotency key | 2, 5, 6, 10 |
| §4 replay = same `RunClaim`; unfinished attempt re-attaches | 8, 9, 13 |
| §5 `exec-detached`, `follow`, `signal`, exec key, start no-op, timeouts agent-side, user commands only, sidecar ops idempotent, `/.ucd` emptyDir | 12, 13, 9, 10 |
| §6 offsets per stream, controller dedupe, resume from accepted offsets; sidecar `since` | 2, 5, 6, 13, 15 |
| §7 startup no longer fails durable runs; `PodPool.Restore`; re-bind claim pod, re-adopt scope pods, sidecar pump, heartbeat binding; drain unchanged | 4, 14, 15 |
| §8 controller first, `durableRuns` default true, pre-upgrade runs not durable | 1 (default false column), 3, 14, 17 |
| §9 group key + chart default `agentName` | 3, 14 |
| §9 secret outputs from stdout file; file gone → explicit failure | 9 |
| §9 before pod ready → requeue | 14 (`run/pod-ready`), 15 |
| §9 log-line coverage | 6, 9 (`UntrackedWriter`), 15 (sidecar), 17 |
| §9 0700 step dirs; scope pods own `/.ucd` | 12, 17 |
| Testing: unit `Do`, keys, conflicts, dedupe, guard | 7, 1, 2, 5, 3 |
| Testing: kind (a)–(i), zombie, host suites unchanged | 16, 15, 8–11 |

**Type consistency** — checked across tasks: `JournalDo`/`JournalRecord`/`ReplayPolicy`/`StepExec{Key, Offsets, AttachOnly, Detach}`/`ExecKey`/`StepKey`/`LogOffsets`/`ErrStepDirMissing` (agent and shim each define their own sentinel; the k8s executor maps exit 3 to `agentlib.ErrStepDirMissing`); store `AppendRunJournal(ctx, runID, epoch, entries)` ↔ API `JournalAppendRequest{ClaimEpoch, Entries}` ↔ client `AppendJournal(ctx, agentID, runID, req)` ↔ `JournalTransport.AppendJournal(ctx, runID, epoch, entries)` (adapter in Task 7); `TakeoverRun` store `(epoch, ok, err)` ↔ API `TakeoverResponse{RunID, ClaimEpoch}`; `api.Run.ClaimEpoch` used by the poller (Task 8).

**Proportion** — the plan fixes names, signatures, keys, payload shapes, status codes and test assertions; the only algorithm bodies spelled out are `RunDetached` and the store's append/dedupe rules, which the tests alone would not pin.
