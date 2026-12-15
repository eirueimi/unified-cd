# High Availability (HA) Guide

This document covers how to run unified-cd controllers in a redundant, single-point-of-failure-free configuration.

## Design Principles

The unified-cd controller is designed to be **stateless**.
All persistent state lives externally:

- **PostgreSQL** — single source of truth for jobs, runs, queues, schedules, PATs, sessions, and encrypted secrets.
- **S3-compatible object store (Garage/S3)** — log archives, artifacts, and git template caches.

Because the controller holds no in-memory persistent state, **running N instances behind a load balancer**
is all that is needed for horizontal scaling and redundancy.
Coordination between replicas happens entirely via PostgreSQL — no in-memory inter-replica communication.

---

## HA Architecture

```
                    ┌──────────────┐
   Browser / CLI ──►│ Load Balancer │  (L7, /readyz for routing checks)
   Agents           └──────┬───────┘
                           │  distributed (no sticky sessions needed)
        ┌──────────────────┼──────────────────┐
        ▼                  ▼                  ▼
 ┌────────────┐     ┌────────────┐     ┌────────────┐
 │controller 1│     │controller 2│     │controller 3│   ← stateless, N instances
 └─────┬──────┘     └─────┬──────┘     └─────┬──────┘
       └──────────────────┼──────────────────┘
              ┌───────────┴───────────┐
              ▼                       ▼
      ┌───────────────┐      ┌───────────────────┐
      │ PostgreSQL(HA) │      │ S3 / Garage (HA)  │
      │ primary+standby│      │  logs / artifacts │
      └───────────────┘      └───────────────────┘
```

- All replicas share the same PostgreSQL and S3.
- Work that must run on exactly one instance (e.g. the scheduler) is arbitrated via
  PostgreSQL **advisory locks** for leader election.
- Claiming individual Runs is distributed conflict-free via `FOR UPDATE SKIP LOCKED`.

---

## Per-Component HA Behavior

### API server (request processing)

Completely stateless. Any replica reads and writes PostgreSQL/S3 for every request,
so the LB can freely distribute traffic (no sticky sessions required — see below).

### Background jobs

Each replica starts multiple background goroutines at startup.
Jobs that must not run on more than one replica are restricted to a single leader
via PostgreSQL **session-level advisory locks**.
When the leader goes down, the lock is released and another replica picks it up on the next tick.

| Job | Arbitration | Behavior with multiple replicas |
|-----|------------|----------------------------------|
| Scheduler (`RunScheduler`) | advisory lock (`schedulerLockKey`) | Only the leader transitions Pending→Queued and fires schedules |
| Log archiver (`RunLogArchiver`) | advisory lock (`logArchiverLockKey`) | Only the leader archives logs |
| Cache cleanup (`RunCacheCleanup`) | advisory lock (`cacheCleanupLockKey`) | Only the leader deletes expired cache entries |
| Multipart sweep (`RunMultipartSweep`) | advisory lock (`multipartSweepLockKey`) | Only the leader aborts multipart uploads abandoned for more than 24h (S3-compatible stores only) |
| AppSource reconciler (`RunAppSourceReconciler`) | advisory lock (`appSourceReconcilerLockKey`) | Only the leader reconciles |
| Approval-timeout reaper (`internal/controller/approval_reaper.go`) | advisory lock (`approvalReaperLockKey`) | Only the leader times out expired approval gates |
| Audit-log retention (`internal/controller/audit_retention.go`) | advisory lock (`auditRetentionLockKey`) | Only the leader prunes audit logs past the retention window |
| Run retention (`RunRunRetention`) | advisory lock (`runRetentionLockKey`) | Only the leader deletes expired runs |
| Log trim (`RunLogTrim`) | advisory lock (`logTrimLockKey`) | Only the leader trims archived runs' log rows |
| Queued-run reaper (`internal/controller/queuedrun_reaper.go`) | advisory lock (`queuedRunReaperLockKey`) | Only the leader fails Queued runs that no live agent can claim within `UNIFIED_QUEUED_RUN_GRACE` |
| AppSource sync reaper (`internal/controller/appsource_sync_reaper.go`) | advisory lock (`appSourceSyncReaperLockKey`) | Only the leader reaps stuck AppSource sync attempts |
| Git resolver (`RunGitResolver`) | none (idempotent) | Runs on all replicas. `git://` URI resolution is idempotent and harmless if duplicated |
| OIDC state cleanup | none (idempotent) | Runs on all replicas. Expired state deletion is idempotent |
| Web session sweep (`RunSessionSweeper`) | none (idempotent) | Runs hourly on all replicas. Deletes sessions past their idle expiry, their absolute lifetime, or 24 hours after their last IdP verification; deletion is idempotent |
| Web session refresh at the IdP | row claim in `sessions` (`refresh_claimed_at`) | Whichever replica serves a request that finds a session last verified an hour ago or more claims it with one atomic `UPDATE`; only that replica calls the IdP, so a rotating refresh token is not spent twice. The claim is released on success and lapses after a minute |

> Advisory locks are held at session level on a dedicated DB connection for the lifetime of the goroutine.
> They are released on ctx cancellation or error. If the leader crashes (process stop = connection close),
> PostgreSQL automatically releases the lock, so failover is automatic.

---

## Leader Failover Sequence

Leadership here refers specifically to the **scheduler's** leader, elected via its own
PostgreSQL **session-level advisory lock** (key `0x65786364` = 'excd'). There is no single
global process leader: each background job in the table above elects its own leader
independently via its own advisory-lock key, using the same mechanism described below.
No external coordinator is needed.

### Normal operation (200ms tick)

```
Each replica's RunScheduler goroutine:

  tick ──► Am I the leader? (release != nil)
            │
            ├─ YES → run scheduling logic
            │
            └─ NO  → try pg_try_advisory_lock('excd') (non-blocking)
                       │
                       ├─ acquired → became leader, log "scheduler became leader"
                       └─ failed   → another replica is leader, skip until next tick
```

`pg_try_advisory_lock` is non-blocking (acquires immediately if free, returns `false` if held).
The lock is held at session level on a dedicated DB connection **for as long as that connection lives**.

### Failover sequence after leader loss

**Step 1: lock release** (speed varies by failure type)

| Failure type | How the lock is released | Release speed |
|---|---|---|
| Graceful stop (SIGTERM / rolling deploy) | ctx cancel → `defer release()` calls `pg_advisory_unlock` | Immediate |
| Process crash (panic / OOM / kill -9) | OS closes the socket → PG detects session end and auto-releases | Usually within a few seconds |
| Hard failure (power loss / network partition, no FIN) | PG detects connection death via TCP keepalive | **Up to several minutes** (tuning required) |

Because advisory locks are session-level, PostgreSQL auto-releases when it detects the connection is gone,
even if the app never explicitly unlocks.

**Step 2: another replica becomes leader**

Once the lock is free, the **first surviving follower to reach its next tick** wins
`pg_try_advisory_lock` and becomes leader.
Even if multiple replicas try simultaneously, PostgreSQL only grants the lock to one,
so **split-brain cannot occur**.

**Estimated failover time**

```
Graceful / crash:
  lock release (immediate to a few seconds) + next tick (≤200ms) = well under a second to a few seconds

Hard failure:
  PG keepalive detection (minutes by default) + next tick (≤200ms)
  → tune tcp_keepalives_idle / tcp_keepalives_interval to reduce this
```

### What happens during leader absence

Only **Pending→Queued transitions and schedule fires are paused** while there is no leader.

- Already Queued / in-progress Runs continue — agents keep executing, and claiming uses `SKIP LOCKED` across all replicas.
- API requests are handled by all replicas without interruption.
- After promotion, the new leader processes accumulated Pending Runs starting on the next tick — no runs are lost.
  Each tick examines a bounded window of 50 Pending runs, and the window **advances** across ticks
  (200ms apart) until the whole backlog has been swept, so a backlog of N is fully examined within
  `ceil(N/50)` ticks rather than in one. A backlog wider than one window is reported:
  `INFO scheduler: Pending backlog exceeds one window; sweeping in steps`, followed by
  `INFO scheduler: completed a full sweep of the Pending backlog` with the duration.

### Hard failure mitigation

To reduce the window for network-partition failures where FIN packets are not delivered,
tune PostgreSQL keepalive settings:

```
# postgresql.conf
tcp_keepalives_idle     = 10   # seconds before sending keepalives after last data
tcp_keepalives_interval = 5    # keepalive retransmit interval
tcp_keepalives_count    = 3    # retries before declaring the connection dead
# → worst case: 10 + 5×3 = 25 seconds until connection close → lock released
```

This tuned-keepalive bound is verified by `test/ha/hardfailure_test.go`: a `docker network disconnect` partition of the leader (a real no-FIN blackhole) causes PostgreSQL to release the advisory lock via TCP keepalive detection, and the survivor becomes leader and queues a new run within ~8 s (measured; `hfBound = 20 s`). **Without `tcp_keepalives_*` tuning, PostgreSQL falls back to OS defaults (often ~2 h), making hard-failure failover unbounded — the tuning is REQUIRED for bounded hard-failure failover.**

---

### Run distribution

Agents long-poll the controller to `claim` a Run.
Queue dequeue uses `FOR UPDATE SKIP LOCKED`, so **multiple agents and multiple controllers
claiming concurrently cannot cause double execution**.
Concurrency slot (`concurrency`) acquisition uses the same mechanism and is also conflict-free.

### Event delivery (SSE)

The log stream at `GET /api/v1/runs/{id}/events` is implemented via PostgreSQL
**LISTEN/NOTIFY** on a single global `log_appended` channel. Each replica holds
exactly **one** `LISTEN` connection (started on that replica's first SSE viewer,
not one per viewer), fanning wake-ups out in-process to whichever viewers it is
serving — so size the listen pool against **replica count**, not concurrent
viewer count.
Because NOTIFY propagates even when the writing replica differs from the SSE-serving replica,
**SSE clients can connect to any replica** (no sticky sessions needed).

A NOTIFY is never queued for a session that is not listening, so each replica also
wakes its viewers unconditionally every 15 seconds as a backstop. Viewers re-read
from their own last-seen sequence on every wake-up, so a missed notification costs
latency, never lines. This matters in one operational case: **during a rolling
upgrade**, a replica still running the previous version publishes only the old
per-run channel, which upgraded replicas do not listen to. Viewers attached to an
upgraded replica can therefore see log lines up to one backstop interval late until
the rollout completes. No action is required, and nothing is lost.

---

## Required Configuration

Settings that must match / be shared across all replicas for correct HA operation.

### ⚠️ The encryption key (most critical)

Every replica must be given the **same** key. The controller no longer stores a
key in the database, so replicas cannot converge on one by sharing a database —
a replica started with a different key cannot read secrets written by another.

Two supported options:

- `UNIFIED_CONTROLLER_KEY_FILE` — mount the identical key file into every
  replica (a Kubernetes Secret, or a shared mount). Generate it once with
  `unified-cli keygen --out`, then treat it as you would any other critical
  secret: back it up, and restrict it to mode 0400.
- `UNIFIED_KMS_URI` — **recommended for HA.** Every replica points at the same
  external KMS, so there is no key file to distribute or keep in sync, and
  rotation becomes a KMS operation rather than a redeploy.

Losing the key makes every stored secret unrecoverable. There is no escrow copy
in the database any more.

### Other environment variables to keep consistent

| Variable | HA requirement |
|----------|----------------|
| `UNIFIED_CONTROLLER_KEY_FILE` / `UNIFIED_KMS_URI` | **Same key on all replicas** (see above) |
| `UNIFIED_DB_DSN` | Must point to the HA PostgreSQL endpoint (primary or pooler) |
| `UNIFIED_INITIAL_ADMIN_TOKEN` | Optional. In HA set the same value on all replicas (or use SSO): a generated token is written to the local disk of the one replica that generates it, so the other replicas cannot show it to you. Any replica accepts the exchange, because only the hash is in PostgreSQL |
| `serviceAccounts`, `tokens`, `ui` (config file) | Same on all replicas: each replica evaluates account permissions and PAT limits from its own config file |
| `UNIFIED_S3_*` | All replicas must point to the same S3/Garage |
| `UNIFIED_OIDC_*` | Same on all replicas when SSO is used (see [Authentication Guide](authentication.md)) |

> Auth state (PATs, sessions) is stored in PostgreSQL and can be validated by any replica.
> OIDC id_tokens are validated independently by each replica using JWT verification — no shared state needed.

---

## Load Balancer and Sessions

**Sticky sessions (session affinity) are not needed.**
As described above, auth state lives in the DB or JWT, and SSE is propagated to all replicas via NOTIFY.

- Use `/readyz` (see below) as the LB routing health check target.
- Set `trustedProxies` on the controllers to the LB's address range so per-client rate limits and the
  access log see the real client address (see [Reverse Proxy](reverse-proxy.md)).
- SSE is a long-lived connection; set the LB idle timeout generously (e.g. several minutes or more)
  and ensure buffering is disabled (the controller sends `X-Accel-Buffering: no`).

### Upstream failover tuning

unified-cd's own failover is sub-second (a new leader is elected within one scheduler tick
of the previous leader releasing its advisory lock). Delivering that sub-second failover to
clients is the **operator's LB responsibility**: with the LB's defaults, a hard-killed
(SIGKILL) controller leaves clients hanging on the now-dead TCP peer for the default connect
timeout (~60s on nginx), which undermines the fast failover the controllers provide.

Configure the LB to fail fast and re-try a healthy upstream. For nginx, the reference settings
(see `test/ha/nginx.conf` for a complete working example) are:

- `proxy_connect_timeout 2s` — a dead upstream fails the connect quickly instead of hanging
  for the ~60s default.
- `server controller:8080 max_fails=1 fail_timeout=5s` (per upstream) — eject a controller
  from rotation after a single failure so subsequent requests skip it.
- `proxy_next_upstream error timeout http_502 http_503 http_504` with
  `proxy_next_upstream_tries 3` and `proxy_next_upstream_timeout 8s` — retry the request
  against the next controller on a connect/response error, bounded so one request can traverse
  all three replicas within a few seconds.

The equivalent knobs on other load balancers (HAProxy `connect`/`retries`/`observe`, cloud L7
LBs' health-check and connection-drain settings) achieve the same goal: eject dead backends
fast and re-dispatch in-flight requests to a healthy replica.

---

## Rolling Deploys and Graceful Shutdown

On SIGINT/SIGTERM, the controller shuts down in stages:

1. `/healthz` and `/readyz` start returning **503**, so the load balancer stops sending new traffic (drain begins).
2. Agent claim long-polls and live log streams (`/api/v1/runs/{id}/events`) end immediately. Agents simply claim again and the web UI reopens its log stream after 2 seconds; both land on another replica. The web UI also reopens the stream after a network error or a 5xx/408/429 response (for example a proxy answering 502 during the rollout), waiting 2 seconds at first and doubling the wait up to 30 seconds while the failures continue; 401, 403 and 404 responses are not retried. `unified-cd logs -f` polls rather than holding a stream, so it is unaffected.
3. The controller keeps serving for ~2 seconds so load balancers can observe the 503s.
4. The HTTP server then shuts down gracefully: it stops accepting connections and waits up to **10 seconds** for in-flight requests to finish. The process does not exit (and the database connection is not closed) until that wait ends. Requests still running after 10 seconds are cut off.
5. The process exits.

The whole sequence takes at most ~12 seconds, which fits within the Helm chart's `terminationGracePeriodSeconds: 30`. If you run the controller under another orchestrator, set its termination grace period to at least 15 seconds.

This enables one-at-a-time rolling deploys with no downtime.

!!! warning "The internal-accounts upgrade is not a rolling deploy"
    The migration that introduces accounts drops the old PAT owner columns, which replicas of the previous version read. Stop **every** replica, upgrade, then start them; never run old and new replicas against one database. See [Migrating: internal accounts](migrations/2026-11-27-internal-accounts.md#3-upgrade-stop-every-replica-first).

### Health check endpoints

| Endpoint | Purpose | During shutdown |
|----------|---------|-----------------|
| `/healthz` | Process liveness | Returns 503 (for drain) |
| `/readyz` | Readiness / LB routing (also checks DB connectivity) | Returns 503 |

In Kubernetes, assign `/healthz` as the liveness probe and `/readyz` as the readiness probe.
`/readyz` pings the DB, so replicas with a DB connectivity issue are automatically rotated out.

---

## External Dependency Redundancy

Redundant controllers are not enough if PostgreSQL or S3 is a single point of failure.

### PostgreSQL

- Use a managed HA service (Cloud SQL, Amazon RDS/Aurora, etc.) or a Patroni primary+standby setup.
- A connection pooler (PgBouncer etc.) is recommended to keep connection counts manageable across many replicas.
  - **Important**: advisory locks and LISTEN/NOTIFY are **session-level** features. If using a pooler,
    configure it in **session pooling mode** (transaction pooling breaks advisory locks and NOTIFY).
- After a PostgreSQL failover, controllers reconnect automatically and leader election re-runs.

### S3 / Object store

- For production, use managed S3 (high durability and availability). For Garage, use distributed mode
  (multiple nodes, `replication_factor` ≥ 2).
- The controller starts without S3, but log archival is disabled (`no object store configured — log archival disabled`).
  S3 is required for HA operation.

### Vault / OpenBao (when `UNIFIED_KMS_URI` is used)

- **Operator-provided.** Like Postgres and object storage, unified-cd does not
  ship a production Vault. Use an existing instance, or deploy with the official
  Helm chart.
- **Every replica points at the same Vault**, and at the Vault *service* rather
  than a specific node: Vault HA is active/standby and standbys forward requests
  to the active node.
- **Vault HA gives failover, not throughput.** All Transit calls are served by
  the active node; HA shortens unplanned outages rather than scaling capacity.
- **The controller fails closed.** It will not start if Vault is unreachable, so
  a Vault outage during a rollout crash-loops pods until Vault returns. This is
  deliberate: a controller that started without a key manager would fail every
  secret operation anyway.
- **The DEK cache is not a substitute for HA.** It absorbs brief blips and
  reduces load on the active node, but a job needing an uncached secret while
  Vault is down still fails.
- **Auto-unseal is a prerequisite for unattended HA** — without it, every node
  restart needs a manual unseal.

See [Secrets Management Guide: Using Vault or OpenBao (Transit)](../user-guide/secrets.md#using-vault-or-openbao-transit)
for the policy and setup unified-cd itself requires.

---

## Agent Redundancy

- Run **multiple agents** with the same label set (pool) — if one goes down, the others keep claiming jobs.
- Claiming uses `SKIP LOCKED`, so adding more agents increases throughput linearly.
- Agents also support graceful drain (stop claiming = cordon → finish in-progress Runs → exit).
- Agents can connect to any controller replica (behind the LB URL).

### k8s-agent replicas

The k8s agent runs active-active: the Helm chart and the install bundles default to
`replicas: 2` (`agent.replicas`). This is safe without leader election because run claiming is
atomic (`FOR UPDATE SKIP LOCKED`), each pod registers under its own agent ID
(derived by the controller from the pod's verified enrollment identity —
cluster, namespace, and Pod UID — during workload enrollment), scope pods use
`generateName`, and pod GC only touches pods whose runs are terminal or
absent. During a *full* k8s-agent outage (for example a node-pool upgrade
taking every replica down), queued runs are failed once they have waited
longer than the queued-run reaper grace — configurable on the controller via
`UNIFIED_QUEUED_RUN_GRACE` (default `5m`). Raise it if such outages can
exceed the default in your environment.

The grace is a **floor**, not the deadline: the reaper acts on a 30s sweep, so a run
is actually failed somewhere in `[grace, grace + 30s)` after it was created. Size a
maintenance window against the floor. Two further details when planning one:

- the clock runs from the run's `created_at`, not from when it entered `Queued`, so a
  run that spent the grace legitimately blocked on a mutex arrives in `Queued` already
  past it and gets no grace of its own.
- an agent that returns *after* the grace still saves its run whenever it registers
  before the next sweep, so a run surviving past `grace` is expected, not a bug.

Each run is re-validated at the moment it is failed: a run that a returning agent has
claimed since the sweep's snapshot is skipped (`INFO queued-run reaper: run left the
Queued state before it could be failed; skipping`), and nothing — not the terminal
status, not the reason line, not its concurrency locks — is written for it.

**Startup delay.** The reaper's first sweep runs once, right after a wait of 90s (`staleAfter`)
measured from the controller process start (not 30s as the sweep interval alone would give); sweeps
then continue every 30s. "No live agent" is judged from the
agents' `last_seen_at`, which cannot advance while no controller is reachable. After a *full
controller outage* a freshly started controller would otherwise see timestamps frozen at the
moment the outage began and conclude that every agent is gone. Waiting one staleness window
gives live agents (heartbeat every 15s) a chance to reach the new process first. The wait starts
with the process, before the listener and any load balancer or readiness probe are ready, so
agents effectively get the window minus that start-up time. A replica that has been running
throughout is unaffected.

**Named volumes and replicas.** Replicas of one k8s-agent Deployment share a config and therefore
share one set of volume PVCs (`<agentName>.<volume>`), so `agentName` must be identical across them
and must never change while the volumes hold data. Exclusion on an `exclusive` volume does not rely
on any one replica's memory: a run takes a lock on the PVC itself (its `unified-cd/volume-held-by`
annotation) and occupancy is read from the live Pods that mount it, so two replicas, including two
alive at once during a rollout, cannot hand one volume to two runs. A crashed holder's lock clears
itself after up to about three minutes. On **host** agents, volume occupancy is tracked in the agent
process, which is authoritative only for that process: never point two host agent processes at the
same volume `path` or workspace directory. Two agents that declare the same volume *name* hold two
independent copies, not one shared one. See [Named volumes on
Kubernetes](kubernetes-integration.md#named-volumes) and [Named volumes](agents.md#named-volumes).

**Replicas take over each other's runs.** Replicas that share one `agentName` (and cluster and
namespace) form a *takeover group*. When a replica is lost (Spot preemption, OOM kill, node
loss), another replica of the group takes over the runs it was driving, provided the job Pods are
still alive, and the runs continue instead of failing. A takeover needs a free `maxConcurrent`
slot on the taking replica, so keep at least two replicas. See
[Durable runs and Spot nodes](kubernetes-integration.md#durable-runs-and-spot-nodes) and
[Orphaned-Run Recovery](#orphaned-run-recovery).

---

## Orphaned-Run Recovery

Horizontal scaling of agents (above) prevents *new* Runs from being starved when an agent dies,
but it does not by itself resolve a Run that an agent had already claimed at the moment it died.
Without the mechanisms below, such a Run would stay `Running` forever (and, on k8s, its pod-per-run
Pod would leak). Four independent pieces close this gap. For a **durable run** (a run on a k8s-agent
that has an `agentName`; see [Durable runs and Spot nodes](kubernetes-integration.md#durable-runs-and-spot-nodes))
the first three do not fail the run: they hand it to another agent of the same group, and fail it
only when none takes it over within `takeoverTimeout`. A run on a host agent, or a run claimed by an
agent without `agentName` or with `durableRuns: false`, is failed as described below.

### 1. Agent heartbeat

Both the standard agent and the k8s-agent run a background heartbeat loop (`agentlib.StartHeartbeat`,
shared by both via `agentlib.Client.Heartbeat`) that calls `POST /api/v1/agents/{id}/heartbeat`
every `DefaultHeartbeatInterval` = **15s**, refreshing the agent's `last_seen_at`.

This is **independent of claim polling** — a fully-saturated agent (all concurrency slots busy
executing Runs) still sends heartbeats on its own ticker. This matters because `DeleteStaleAgents`
(background job, threshold **5 minutes**) removes agents whose `last_seen_at` is stale; before the
heartbeat existed, a busy-but-alive agent that wasn't polling for new claims could be misidentified
as dead and deleted. The heartbeat is best-effort: a failed send is logged and retried on the next tick,
and never crashes the agent.

The heartbeat **upserts**: if the agent's row is absent it is re-inserted, not silently skipped. This
matters because the row is not owned by the process that heartbeats into it — `DELETE /api/v1/agents/{id}`
(and the deregistration every agent issues at the end of its drain) removes it unconditionally, so a
start-before-stop rollout under one agent ID can delete the row a healthy, running process is using.
Before the upsert, that heartbeat matched zero rows, still answered `204`, and left the agent invisible
to the stuck-run reaper's inventory check while it was demonstrably alive. When a heartbeat restores a
missing row the controller logs

```
WARN agent heartbeat re-created a missing inventory row; the agent is alive but something deleted its agents row agentId=...
```

which is worth investigating: it means something deleted a live agent's row.

### 2. Stuck-run reaper

`internal/controller/stuckrun_reaper.go` runs `RunStuckRunReaper`, leader-elected the same way as
the other background jobs (a dedicated PG advisory lock, `stuckRunReaperLockKey`, distinct from
the scheduler/approval/cache/log-archiver/AppSource/run-retention/log-trim keys). Every **30s**, the leader calls
`ListStuckRuns(staleAfter=90s, grace=60s)`, which finds `Running` runs where (a durable run found
this way is flagged for takeover instead of failed; see below):

- the claiming agent's `last_seen_at` is older than `staleAfter` (**90s**), **or**
- the agent row is gone entirely (`LEFT JOIN` — covers `DeleteStaleAgents` having already removed it),

excluding runs claimed within the last `grace` (**60s**), so a run isn't reaped moments after being
claimed and before the new agent's first heartbeat lands.

**Startup delay.** The first sweep (including the `takeoverTimeout` check below) runs once, right
after a wait of `staleAfter` (**90s**) measured from the controller process start; sweeps then
continue every 30s.
`last_seen_at` only advances while a controller is reachable, so after a *full controller outage*
(every replica down, agents still running and retrying their heartbeats every 15s) the restarted
controller initially sees timestamps frozen at the start of the outage. Without the delay, after an outage longer than about 60s a first
sweep 30s after start would read a healthy agent whose first heartbeat had not yet landed as
silent for longer than `staleAfter`, and fail its non-durable run. Waiting one staleness window
gives live agents a chance to heartbeat first. The wait starts with the process, before the
listener and any load balancer or readiness probe are ready, so agents effectively get the window
minus that start-up time (an agent's heartbeat request has a 10s timeout and retries every 15s).
A replica that has been running
all along is unaffected (heartbeats kept landing on it), so in an HA deployment only a restarted
process waits. The queued-run reaper has the same delay. What this does and does not protect
is summarised under [Controller outage tolerance](#controller-outage-tolerance).

`staleAfter` (90s) is intentionally well under `DeleteStaleAgents`'s 5-minute threshold, so in the
common case the reaper acts on a still-present (but stale) agent row; the `LEFT JOIN` handles the
rarer case where the agent row was already deleted first.

**The two disjuncts are not treated alike, and the difference matters.** A stale `last_seen_at` is
*measured silence*: the agent had a row, stopped writing to it, and 90s passed. An absent row is not
evidence of anything — it carries no timestamp, so the query has no time component for it, and a row
deleted one millisecond ago is indistinguishable from one deleted an hour ago. Since deregistration by
a duplicate-ID sibling produces exactly that state against a healthy agent, the reaper **confirms** a
missing row across sweeps: the first sweep that sees one only records the observation and logs

```
INFO stuck-run reaper: claiming agent has no inventory row; confirming before reaping runId=... confirmAfter=1m30s
```

and the run is failed only if the row is *still* absent `staleAfter` later. A live agent's next
heartbeat re-inserts the row (see §1) and clears the observation; a genuinely dead agent never does.
The stale-heartbeat branch is unaffected and still acts on the first sweep, so ordinary agent-death
recovery keeps its existing latency. The confirmation state is leader-local and in-memory: a leader
change only delays such a reap by one confirmation window.

For a **durable** run the reaper does not fail anything at this point. It marks the run *awaiting
takeover* (the run stays `Running`, its steps and locks untouched) and logs

```
WARN stuck-run reaper: durable run awaits takeover (agent lost) runId=...
```

Agents of the run's group that could have claimed the run (the same label and capability check as a
claim) poll for such runs every 10s (`orphanPollInterval`) and take one over
when they have a free slot (`409` for the agents that lose the race). So a takeover starts about
`staleAfter` (90s) + reaper interval (30s) + poll interval (10s) after the last heartbeat. If no
agent takes the run over within **`takeoverTimeout`** (controller flag `--takeover-timeout`, env
`UNIFIED_TAKEOVER_TIMEOUT`, default `10m`), the leader fails it with the run-log line
`agent lost and no agent took the run over` and the log line `stuck-run reaper: failed durable run
nobody took over`; its in-flight steps are marked interrupted, its locks released and its `call:`
descendants cancelled, exactly as for a non-durable run.

An agent that was only out of touch (a controller or database outage, a network partition) keeps
driving its runs meanwhile. Its first heartbeat after the outage reports those runs as active,
which clears their *awaiting takeover* flag, so the run is neither taken over by another agent nor
failed by `takeoverTimeout` under its live owner. A finish from a driver that a takeover has
already replaced is refused by the controller (it carries the driver's claim epoch).

For every other stuck run, the reaper calls `store.MarkRunFinished(id, api.RunFailed)` — **not** a bulk
`UPDATE runs` — because `MarkRunFinished` also releases the run's `mutex_holders` and
`named_lock_slots` rows; a bulk update would leak those locks and block unrelated runs indefinitely.

**For a non-durable run the reaper fails the run; it does not re-queue it.** Re-running a
partially-executed Run risks duplicating side effects that already happened on the dead agent (e.g.
a deploy step that already ran) — the same trade-off GitHub Actions and similar systems make when
a runner is lost. Recovery is a human decision (inspect the run, then manually re-trigger the job
if it's safe to repeat). A durable run avoids the problem differently: the takeover agent replays
a journal, so a step that already finished is never executed again and a step that was running is
re-attached, not restarted.

The one exception to "never re-queued" is a durable run whose agent was lost **before its job Pod
was ready** (volume-lock wait, Pod pending, image pull). No step has run, so the taking agent
deletes any partial claim Pod, waits (up to the Pod's termination grace period plus 10 s) until it is gone, requeues the run, and it is claimed again from scratch. If the controller refuses the requeue, the run is failed with `k8s: the run's agent was lost before its pod was ready, and the run could not be put back in the queue`.

### 3. Agent-restart reconcile & force-shutdown report

The reaper above cannot see one case: the agent process is **replaced** (SIGKILL, OOM, container
restart) and the new process re-registers under the **same agent ID** within `staleAfter`. The
heartbeat resumes immediately, so runs claimed by the previous process incarnation never look stuck
— yet nothing is executing them anymore.

Both agents therefore call `POST /api/v1/agents/{id}/runs/reconcile` on startup, after registering
and **before the first claim**: the controller fails every `Running` run still claimed by that agent
ID, with the same semantics as the reaper (`Failed`, never re-queued, locks released, `call:`
descendants cascade-cancelled; a durable run is instead flagged awaiting takeover). A restarted
k8s-agent has a new agent ID (it contains the Pod UID), so for it this call finds nothing: its
predecessor's durable runs are taken over through the reaper path above. The call is retried until it succeeds — claiming with unreconciled
orphans would leave the hole open.

The standard agent also calls the same endpoint best-effort (3s budget) on **force shutdown**
(second SIGINT/SIGTERM), so an operator who skips the drain gets the abandoned runs failed
immediately instead of after the reaper's 90s staleness window. A true SIGKILL still runs no
handler — that case is covered by the startup reconcile (if the agent returns) or the reaper
(if it does not).

### 4. k8s orphan-pod GC

The k8s-agent additionally leaks `ucd-run-*` Pods if not cleaned up, since pod-per-run does not
reuse Pods across Runs. (A durable run's Pod outlives its agent on purpose: the taking agent
re-binds to it.) `internal/k8sagent/podgc.go` sweeps run Pods every **~1 minute** and deletes
a Pod when its backing Run is terminal (`Succeeded` / `Failed` / `Cancelled`) or definitively gone
(`GetRun` returns HTTP 404) — so it naturally cleans up Pods for runs the stuck-run reaper just
Failed. Pods still owned by the Pod-reuse pool are never touched. Any other error resolving the Run
(a transient controller/network blip) causes that Pod to be skipped for the cycle rather than
deleted, since deleting the Pod for a Run that's actually still live would spuriously kill it.

### Controller outage tolerance

A full controller outage does not make the reapers fail in-flight runs, provided the agents reach
the restarted controller within `staleAfter` (90s) of its start (the startup delay described in [Stuck-run reaper](#2-stuck-run-reaper)). That
statement covers the reaper's liveness judgement only; it is not a guarantee that every run
survives (see the list below). Durable k8s runs are never failed by the reaper for agent silence:
they are only flagged awaiting takeover, and the agent's first heartbeat clears the flag. What
remains independent of how long the outage lasts:

- A step that **ends during the outage** loses the part of its log it could not send. After the
  step ends the agent retries the final flush for about 5s (3 retries, 1s apart) and then gives up.
- Each step/stream buffers at most **1 MiB** of unsent log lines while the controller is
  unreachable; beyond that the oldest lines are dropped, and a
  `[N log line(s) dropped: controller unreachable]` marker is written once delivery resumes.
- **Single-shot controller calls** made during the outage are not retried and fail the step,
  durable runs included: for example creating the child run of a `call:` step (a journaled
  durable run records the step as Failed), or the presign request of an artifact transfer when the
  connection is refused. Other one-shot calls, such as credential fetches, may fail the same way;
  the final run report (`FinishRun`), by contrast, is retried until it lands.

Very long outages are not a supported operating mode: size rollouts and maintenance so that all
controller replicas are not down at once, and treat an outage longer than a few minutes as an
incident (expect lost log tails and failed steps even though the reaper stays quiet).

### Summary of default thresholds

| Setting | Default | Purpose |
|---|---|---|
| Heartbeat interval | 15s | Keeps a busy agent's `last_seen_at` fresh independent of claim polling |
| Stuck-run reaper interval | 30s | How often the leader sweeps for stuck runs (`--reaper-interval`, `UNIFIED_REAPER_INTERVAL`). The first sweep after a controller process starts is delayed by `staleAfter` |
| `staleAfter` | 90s | How stale an agent's heartbeat must be before its `Running` runs are reaped (or, for durable runs, flagged awaiting takeover) (`--agent-stale-after`, `UNIFIED_AGENT_STALE_AFTER`; minimum 30s) |
| `takeoverTimeout` | 10m | How long a durable run may wait for another agent of its group to take it over before it is failed (`--takeover-timeout`, `UNIFIED_TAKEOVER_TIMEOUT`) |
| `orphanPollInterval` | 10s | How often a durable k8s-agent asks for orphaned runs of its group (not configurable) |
| Grace window | 60s | Runs claimed more recently than this are never reaped |
| `DeleteStaleAgents` threshold | 5m | When an agent row itself is deleted; kept well above `staleAfter` |
| k8s pod GC sweep interval | ~1m | How often orphaned `ucd-run-*` Pods are cleaned up |

`staleAfter` and the reaper interval are the defaults of `--agent-stale-after` and `--reaper-interval`. Every
place in this guide that quotes 90s or 30s refers to these defaults. The same `staleAfter` also drives the
queued-run reaper and the agent liveness metrics. The settings exist for tests and tuning: lowering them
makes the runs of an agent that is only briefly unreachable get reaped (or taken over) sooner, and
`staleAfter` below 30s (twice the heartbeat interval) is rejected at startup.

---

## Deployment Examples

### docker compose (simple scale-out)

```bash
# Scale to 3 controller replicas (assumes LB handles port exposure)
docker compose up -d --scale controller=3
```

> The repo-root `docker-compose.yaml` is for development (source build with hot
> reload) and exposes fixed ports. For a published-image stack see
> [`deployments/docker/docker-compose.yaml`](https://github.com/eirueimi/unified-cd/blob/main/deployments/docker/docker-compose.yaml).
> For HA, remove the `ports` from the controller service and put a reverse proxy (nginx etc.) in front.

### Kubernetes (conceptual example)

```yaml
apiVersion: apps/v1
kind: Deployment
metadata:
  name: unified-cd-controller
spec:
  replicas: 3
  selector:
    matchLabels: { app: unified-cd-controller }
  template:
    metadata:
      labels: { app: unified-cd-controller }
    spec:
      containers:
        - name: controller
          image: your-registry/unified-cd-controller:latest
          args: ["--addr", ":8080"]
          ports: [{ containerPort: 8080 }]
          env:
            - name: UNIFIED_DB_DSN
              valueFrom: { secretKeyRef: { name: unified-cd, key: db-dsn } }
            - name: UNIFIED_CONTROLLER_KEY_FILE
              value: /etc/unified-cd/kek
            - name: UNIFIED_INITIAL_ADMIN_TOKEN
              valueFrom: { secretKeyRef: { name: unified-cd, key: initial-admin-token } }
            - name: UNIFIED_S3_ENDPOINT
              value: s3.amazonaws.com
            # UNIFIED_S3_BUCKET / KEY / SECRET etc. similarly
          volumeMounts:
            - name: controller-kek
              mountPath: /etc/unified-cd/kek
              subPath: kek
              readOnly: true
          livenessProbe:
            httpGet: { path: /healthz, port: 8080 }
            periodSeconds: 10
          readinessProbe:
            httpGet: { path: /readyz, port: 8080 }
            periodSeconds: 10
      volumes:
        - name: controller-kek     # same key file on all replicas, mounted from Secret
          secret:
            secretName: unified-cd
            items:
              - key: controller-key
                path: kek
            defaultMode: 0400
      terminationGracePeriodSeconds: 30   # drain grace period (>= 12s)
---
apiVersion: v1
kind: Service
metadata:
  name: unified-cd-controller
spec:
  selector: { app: unified-cd-controller }
  ports: [{ port: 80, targetPort: 8080 }]
```

> Controller replicas handle API availability and scheduling. Run execution capacity
> is scaled separately via the number of agents.

---

## Failure Scenarios and Behavior

| Failure | Behavior |
|---------|----------|
| A non-leader controller goes down | LB stops routing to it (fails `/readyz`). Other replicas continue. No impact. |
| The **leader** controller goes down | Advisory lock is released, a follower becomes leader on the next tick. Scheduling pauses briefly. |
| PostgreSQL primary fails → failover | All controllers get temporary DB errors. `/readyz` returns 503 and they are rotated out. Auto-reconnect and leader re-election after promotion. |
| S3 failure | API continues. Log archive/retrieval temporarily fails (leader retries). In-progress Runs continue on agents. |
| All controllers down | In-progress Runs continue on agents, but results cannot be reported and claiming stops. Resumes after controller recovery. The reapers do not judge agent liveness until the restarted controller has been up for `staleAfter` (90s), so a healthy run is not failed because of the outage itself; see [Controller outage tolerance](#controller-outage-tolerance) for what is still lost (log tails, single-shot calls). |
| An agent dies mid-Run | Its `Running` run is failed (not re-queued) by the stuck-run reaper within `staleAfter` (90s) + reaper interval (30s) of its last heartbeat. See [Orphaned-Run Recovery](#orphaned-run-recovery). Exception: a durable k8s-agent run is taken over by another agent of its group instead (see the next row). |
| A k8s-agent pod is killed (Spot preemption, OOM, node loss) while its job pod lives | Durable runs continue: after about 90s + 30s + 10s another agent of the same group (cluster + namespace + `agentName`) takes the run over and re-attaches to the running step. If no agent takes it over within `takeoverTimeout` (10m) the run fails with `agent lost and no agent took the run over`. A run lost before its job pod was ready is requeued. If the job pod is lost too, the run fails. See [Durable runs and Spot nodes](kubernetes-integration.md#durable-runs-and-spot-nodes). |
| Deploy (rolling) | One replica at a time: drain → stop → start new version. Zero-downtime via `/readyz` 503 drain. |

---

## HA Checklist

- [ ] Controller is running on 2+ instances behind an L7 load balancer
- [ ] **The same key file (`UNIFIED_CONTROLLER_KEY_FILE`) or KMS URI (`UNIFIED_KMS_URI`) is given to every replica**
- [ ] `UNIFIED_INITIAL_ADMIN_TOKEN` (non-SSO) / `UNIFIED_S3_*` / `UNIFIED_OIDC_*` / `serviceAccounts` are consistent across all replicas
- [ ] PostgreSQL is in an HA configuration (managed service or Patroni etc.)
- [ ] If using a pooler, it is in **session pooling mode** (required for advisory locks and NOTIFY)
- [ ] S3 is managed or distributed Garage
- [ ] LB routing health check is pointed at `/readyz`; process liveness monitoring uses `/healthz`
- [ ] LB idle timeout is long enough for SSE connections
- [ ] Sticky sessions are **disabled** (not needed)
- [ ] Multiple agents are running in the same pool
- [ ] Rolling deploy with zero downtime has been verified

---

See also: [Authentication Guide (SSO / non-SSO)](authentication.md)
