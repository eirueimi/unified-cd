# Operations Guide

This guide covers what operators need to run unified-cd day to day: where state lives, how to back it up and recover it, and what to monitor.

---

## State Layout

unified-cd's controller is stateless; all durable state lives in two external stores (see the [architecture diagram](../getting-started/concepts.md) and `docker-compose.yaml`'s `UNIFIED_DB_DSN`/`UNIFIED_S3_*` env vars):

| Store | Contents |
|---|---|
| **PostgreSQL** (`UNIFIED_DB_DSN`) | Jobs, runs/steps, queue state, schedules, webhooks, PATs/sessions, agents, per-agent identities and credential hashes, encrypted secrets, `controller_settings` |
| **S3-compatible object store** (`UNIFIED_S3_*`, Garage in dev) | Log archives, artifacts, cache entries, git-template cache |

Losing the PostgreSQL database loses run history and every registered resource (jobs, schedules, webhooks, secrets, GitCredentials, AppSources) and, on a **full** loss, every agent credential. Re-apply everything that was lost:

- Re-`apply` job/schedule/webhook/AppSource/GitCredential YAML.
- Re-`secret set` every secret — secret values are never recoverable from a backup of anything other than the DB itself, and are not retrievable via the API even when present (see [Secrets Management Guide](../user-guide/secrets.md#security-model)).
- Recover the agents as described below.

### Agent recovery contract

Agent credentials (hashes of access and refresh tokens) and the agent inventory both live in PostgreSQL. What happens to a running agent depends on what was lost:

| Situation | Host (standard) agent | Kubernetes agent |
|---|---|---|
| **Inventory row lost, credentials intact** (for example a partial restore) | Self-healing: the next claim upserts the agent's row and it reappears in `agent list`. | Same. |
| **Full database loss** (credential records gone) | **Re-enrollment required.** The controller does not accept credentials it does not know: every request is rejected with `401 unauthorized` and the agent never appears in `agent list` until it is re-enrolled with a new one-time enrollment. | **Automatic, no new enrollment**, provided the enrollment policy exists again. Policies declared in the controller config (`agentAuth.kubernetesEnrollmentPolicies`) are re-created on every controller start; policies created through the API are lost with the database and must be re-created. |

**Host agents after a full loss.** The running agent does not exit. Its claim loop logs `claim` errors containing `credential request returned http 401: the controller rejected this credential ... re-enroll this agent` (or a bare `http 401: response omitted` for up to an hour while it still holds a cached access token) and retries every few seconds, and heartbeats log warnings. To recover each agent:

1. Create a new one-time enrollment: `unified-cli agent enrollment create --agent-id <agent-id> --label <label> ...` (use the agent's existing ID to keep its name; the printed command is ready to run).
2. Restart the agent with the new token (`--enrollment-token-file`, `--enrollment-token`, or `UNIFIED_AGENT_ENROLLMENT_TOKEN`). The token is read at startup, so a running agent does not pick it up. A fresh token is exchanged first and overwrites the stale local `credential.json` (default `$HOME/.unified-cd/<agent-id>/credential.json`), so you do not need to delete it. Do not leave an old, already-consumed token in place: the agent would fall back to the stale credential, which is also rejected.
3. Verify with `unified-cli agent list`: the agent reappears after its first claim.

See [Agents](agents.md) for the enrollment options and [Troubleshooting](../troubleshooting/agents-and-enrollment.md#vm-agent-cannot-enroll-or-refresh).

**Kubernetes agents after a full loss.** The controller restarted on the fresh database has the config-declared policies again. The agent keeps getting `401` on its requests until its cached access token (valid for at most one hour; roughly 40-45 minutes of uptime in practice) is due for renewal, then it proves its projected ServiceAccount token against the policy and receives new credentials with no operator action. Restarting the agent Pod makes this immediate. A policy that existed only in the lost database makes enrollment fail (`enrollment policy rejected`) until the policy is re-created.

**Cloud VM agents after a full loss.** Agents enrolled with an AWS, GCP or Azure identity hold an access credential only, so they recover like Kubernetes agents: once their credential is due for renewal (or the agent restarts) they prove their cloud identity again and receive new credentials with no new enrollment. Their policies are never declared in the controller config, so every cloud policy created through the API must be re-created first; until then enrollment fails with `enrollment policy rejected`. See [Cloud VM enrollment](agents.md#cloud-vm-enrollment-aws-gcp-azure).

During a database outage (as opposed to loss), agent authentication fails closed with `authentication unavailable` or `enrollment unavailable`, and agents recover on their own once PostgreSQL is back.

## Backup

### PostgreSQL

Back up with `pg_dump` on a regular schedule:

```bash
docker compose exec -T postgres pg_dump -U unified unified > unified-cd-backup.sql
```

(Verified in the dev stack: `docker compose exec -T postgres pg_dump --version` reports `pg_dump (PostgreSQL) 16.14`.) Restore into a fresh `unified` database with `psql` before starting the controller — the migration chain is idempotent and replays forward from whatever version the dump is on, so restoring an older dump and letting the controller migrate forward on next startup is expected to work. Two caveats, both covered under [Upgrades](#upgrades): migrations are **not** all additive, so a dump on migration `014` or earlier loses **every secret and every session** when it is migrated forward; and a dump that **predates the migrations-001-017 squash** is not migrated at all (see the Upgrades exception below and [Troubleshooting](../troubleshooting/controller-and-database.md#schema-drift-migration-renumbering)).

### S3 / object store

Artifacts, cache entries, and log archives live in the configured bucket. Use your S3 provider's bucket versioning and/or cross-region replication for durability — unified-cd itself does not replicate object data. For Garage in production, run distributed mode with `replication_factor >= 2` (see [High Availability Guide](high-availability.md#s3-object-store)).

**Streaming uploads.** Artifact and cache uploads are streamed end-to-end (tar+zstd is produced and sent incrementally) rather than buffered whole in RAM, so the agent's peak memory during an upload is bounded — a compression window plus one object-store multipart part — instead of scaling with the archive size; large artifacts and caches no longer risk OOMing the agent. The agent→controller artifact PUT uses chunked transfer-encoding (no `Content-Length`), so a length-sensitive proxy sitting in front of the controller must be configured to allow chunked request bodies. Trade-off: because the upload body is streamed and not rewindable, a mid-upload network failure fails that upload outright rather than being transparently retried internally — the step's normal retry/`continueOnError` semantics still apply on top of that.

**Run retention.** By default unified-cd keeps every run forever: `runs` rows, log rows, archived logs, and artifacts all accumulate. Note that log archival only *copies* logs to the object store — database log rows are never trimmed by it. Set `--run-retention-days` (env `UNIFIED_RUN_RETENTION_DAYS`) to enable an hourly, leader-elected sweep that deletes terminal runs older than N days, including their archived logs and artifacts. Audit logs have their own independent setting (`--audit-retention-days`); keep it enabled, because denied reads are audited synchronously and can grow the table at request rate (see [Audit: Denied reads](audit.md#denied-reads)).

**Tiered log storage.** Even before run retention fires, `--log-trim-days` (env `UNIFIED_LOG_TRIM_DAYS`) can reclaim the largest table: N days after a run's logs are archived to the object store, an hourly leader-elected sweep deletes the run's `logs` rows and marks the archive record. All log reads for such runs are then served from the archive — the WebUI viewer, CLI (including `logs --tail` and `logs --grep`), and SSE work unchanged, with a small first-view latency (one object fetch; up to 128 MiB of raw archive bytes are cached in memory — the decoded, in-memory representation can be larger). The sweeper verifies the archive object exists before trimming and never trims unarchived runs. Runs whose logs exceed the 1,000,000-line archive cap, or that received log lines after archival, are never trimmed either — the sweeper detects incomplete archive coverage and skips them. Runs archived before this feature was deployed (records without coverage data) are automatically re-archived once and then trimmed on a later sweep. Typical setup: `--log-trim-days` a few days, `--run-retention-days` much larger.

**Log sealing.** Log sealing is active whenever an object store is configured—even when `--log-trim-days` is 0/disabled—because the archiver runs regardless. Once a run's logs are archived (~30 seconds after it finishes), the archive becomes the sealed source of truth. `unified-cli logs --download <path> <run-id>` saves the archive object itself (ndjson) once it exists. Log lines arriving after archival are discarded with a controller warning (`dropping log line for sealed run`) to keep the archive consistent; storing them would make the run untrimmable and, after trim, invisible. See Troubleshooting for common causes (agent retries after network partition, late buffer flushes).

**Sweep failure backoff.** The log archiver, run-retention sweeper, and git resolver retry a persistently failing candidate with exponential backoff (1 min doubling to 1 h) instead of letting it occupy the head of every oldest-first batch — a handful of broken runs can no longer starve archival, deletion, or resolution for everything newer. The backoff state is held by the current leader only and resets on failover (each problem candidate is retried once, then re-excluded).

### Object store compatibility

Presigned object URLs and multipart uploads depend on the backend. The controller reads `s3UseSSL` and `s3Region` ([configuration](../reference/configuration.md)); set both for AWS S3 and GCS, because presigned URLs travel to clients.

| Backend | Presigned GET/PUT/HEAD | Presigned multipart upload parts | Status |
|---|---|---|---|
| AWS S3 | yes | yes | Standard S3 behavior. |
| Garage | yes | yes | Verified by the `garage` job in `.github/workflows/ci.yml` (Garage v2.3.0). |
| GCS (S3-compatible XML API, `storage.googleapis.com`, region `auto`) | yes | not yet verified | Treated as unsupported: clients fall back to a single presigned PUT, up to GCS's 5 TiB object limit. |
| Local filesystem (development) | no | no | Cannot presign: the controller streams all transfers (see below). |

**GCS finding (2026-11-19): not yet verified.** No GCS HMAC credentials were available when the primitives were written, so the check has not been run and `MultipartPresignSupported` keeps returning `false` for `storage.googleapis.com`. To check a bucket, create an HMAC key for a service account with write access and run:

```bash
UNIFIED_TEST_GCS_BUCKET=<bucket> UNIFIED_TEST_GCS_KEY=<hmac access id> UNIFIED_TEST_GCS_SECRET=<hmac secret> \
  go test -tags gcs ./internal/objectstore/ -run GCS -v
```

The test starts a multipart upload, PUTs two parts through presigned URLs and completes it. If it passes, record the date here and set the GCS branch of `MultipartPresignSupported` (`internal/objectstore/presign.go`) to `true`.

**Local filesystem store streams through the controller.** The local filesystem store cannot presign URLs, so when the controller runs with it (no S3 endpoint configured) it logs once at startup:

```
object store has no presigning (local filesystem): all agent and sidecar transfers stream through the controller
```

From then on every agent and sidecar transfer of an artifact or cache archive goes through the controller: the presign endpoint answers `{"mode":"controller"}` and the client uses `PUT`/`GET /api/v1/runs/{runID}/objects/caches` and `/objects/artifacts/{name}` instead, with the same authentication, run scoping and audit as the presign endpoint (uploads are audited as `objects.stream`). Cache prefix lookup (`restoreKeys`) and the `.meta` write happen on the controller exactly as in direct mode. Uploads are streamed with chunked transfer encoding (no `Content-Length`) and have no size cap, like the artifact upload route, so a proxy in front of the controller must allow chunked request bodies. The `X-Unified-Cache-Key` response header of a cache restore carries the matched entry's key percent-encoded (Go `url.PathEscape`), so any key is a valid header value; the client decodes it, and ordinary keys appear unchanged. A download declares its `Content-Length` when the store reports the size, and a store read failure part way resets the connection, so a client never mistakes a truncated archive for a complete one. Controller-mode downloads are not resumed after a dropped connection; the step's retry semantics apply. An upload whose body can be replayed (a small archive buffered by the client) is retried on 429 and 503; a larger one-shot stream is not.

### Networking and cost of object transfers

Agents and job Pods move artifact and cache bytes straight to the object store with presigned URLs; the controller only signs them and keeps the metadata. For operators this means:

- **Reachability.** The store endpoint the controller puts in a URL (its own `UNIFIED_S3_ENDPOINT`, over the scheme set by `UNIFIED_S3_USE_SSL`) must be reachable, under that exact name, from every host agent in `direct` mode and from every job Pod on Kubernetes. Before presigned URLs only the controller had to reach the store. An agent that cannot (a host behind NAT, another network) should use `objectTransfer: controller` or a private endpoint; see [Agents: Object transfer](agents.md#object-transfer-objecttransfer).
- **Cost.** Presigning is a local computation and is free. A multipart upload adds a few requests per large archive. The bytes moved, and so the egress charge, are unchanged. Controller bandwidth and CPU drop, because the controller no longer carries the archives (except in `controller` mode and for the local filesystem store).
- **Keep the traffic off the NAT gateway.** Agents and job Pods in private subnets reach S3 through a NAT gateway unless you add an S3 gateway VPC endpoint (no hourly or per-GB charge for the endpoint itself); on GCP, enable Private Google Access on their subnets. Without them every archive is billed as NAT data processing.
- **Client temp space.** A large upload is sent in multipart parts and the client holds one part in its temp directory at a time: 64 MiB at first, doubling every 1,000 parts, so about 4 GiB when an object reaches roughly 5 TB. A store without multipart presign (GCS) makes the client spool the whole archive to a temp file before one PUT, so the temp directory needs room for the largest archive.

- **Human downloads (`objectStore.artifactDownload`).** By default the controller streams artifact downloads for the UI and CLI (`proxy`). With `redirect` (`UNIFIED_ARTIFACT_DOWNLOAD`) it answers, after the usual authorization and audit, with a presigned GET valid for 15 minutes, so the bytes bypass the controller. The store endpoint must then be reachable from users' browsers and workstations under the name in `UNIFIED_S3_ENDPOINT`; keep `proxy` when the store has an internal-only hostname (for example a private Garage address). Agents are always proxied. A download interrupted after the URL has expired cannot resume: start it again from the UI (or rerun `artifact download`), which fetches a fresh URL. The controller refuses to start with `redirect` on the local filesystem store.

See the [migration guide](migrations/2026-11-20-run-scoped-object-access.md) for the upgrade steps.

### The controller's master key (critical)

This is the master key (KEK) used to encrypt secrets (AES-256-GCM, see [Secrets Management Guide](../user-guide/secrets.md#security-model)). The controller refuses to start unless it is given one, via exactly one of:

- `UNIFIED_CONTROLLER_KEY_FILE` — path to a file containing 64 hex characters (`unified-cli keygen --out /etc/unified-cd/kek`). The supported way to run in production; a file (not an env var) is used deliberately, since env vars leak into `docker inspect`, process listings, crash dumps, and child processes.
- `UNIFIED_KMS_URI` — an external KMS. `hashivault://[<mount>/]<key>` wraps the key with
  HashiCorp Vault or OpenBao Transit; see [Secrets Management Guide: Using Vault or OpenBao
  (Transit)](../user-guide/secrets.md#using-vault-or-openbao-transit).
- `UNIFIED_DEV_MODE=1` — generates an ephemeral in-memory key for local development only. Secrets become unreadable the moment the process restarts.

Back the key file up wherever you manage secrets (vault, KMS, sealed file, offline copy) — **independently** of the DB dump, and **never** in the same place/backup as the PostgreSQL dump it protects:

- If the key is lost, every secret encrypted with it becomes permanently undecryptable, even if the PostgreSQL dump is fully intact. There is no recovery path other than re-`secret set`-ing every value.
- Unlike earlier versions, the controller does **not** escrow a copy of the key into the database. Losing the key file (with no independent backup) is unrecoverable even if the database is perfectly intact — there is no fallback copy to fall back to.

---

## Recovery Runbook

| Situation | Action |
|---|---|
| A run is stuck (e.g. no agent can claim it, or it's hung) | `unified-cli run cancel <run-id>` — moves the run to `Cancelled`. Verified live: triggering a `sleep 30` job and running `run cancel <id>` immediately transitioned it to status `Cancelled` in `run list`. |
| A Kubernetes agent dies mid-run (Spot preemption, OOM kill, node loss) | No action needed for a [durable run](kubernetes-integration.md#durable-runs-and-spot-nodes) (the default for a k8s-agent with an `agentName`, which the chart sets): another agent of the same group takes the run over within about 2 minutes and the run continues. If none does within `--takeover-timeout` (default 10m) the run fails with `agent lost and no agent took the run over`; re-trigger it once an agent is back. The job Pod must survive: if it is lost too, the run fails. |
| An agent dies mid-run (host agent, or a run that is not durable) | No action needed. The stuck-run reaper detects the stale heartbeat and fails the run automatically — see [High Availability Guide: Orphaned-Run Recovery](high-availability.md#orphaned-run-recovery) for the full heartbeat/staleness/grace timings. In short: heartbeat every 15s, a run is eligible for reaping once its agent's heartbeat is >90s stale, with a 60s grace window after claim, and the run is marked `Failed` (never re-queued, since re-running partially-executed steps can duplicate side effects). |
| An agent claimed a run but the claim response was lost (agent process never learned it owns the run) | No action needed — this now self-heals without waiting for the reaper's stale-heartbeat check. Every agent heartbeat carries the set of run IDs it currently considers active; if the controller has a `Running` run assigned to that agent that is absent from the reported set and has sat claimed for more than ~60s (a grace window protecting a claim whose heartbeat simply hasn't landed yet), it fails that run as orphaned (a durable k8s-agent run is instead flagged for takeover by another agent of its group) on the *next* heartbeat — typically within a few heartbeat intervals, well before the reaper's 90s-stale-heartbeat path would ever trigger. A legacy agent (built before this feature) sends a bodyless heartbeat and is unaffected — no reconcile runs for it, so it falls back to the existing stale-heartbeat reaper. See [Troubleshooting: a run failed by heartbeat reconcile](../troubleshooting/runs-and-scheduling.md#run-marked-failed-by-heartbeat-reconcile-after-a-lost-claim). |
| Leftover `ucd-run-*` pods on Kubernetes | No action needed in the common case — the k8s-agent's pod GC sweeps every ~1 minute and deletes pods whose run has reached a terminal state. A manual `kubectl delete pod ucd-run-...` is safe for a run that has finished. Do not delete the Pod of a run that is still `Running`: the job Pod is where its steps execute (durable or not), and the run fails (`k8s: the run's pod was lost while no agent was driving it`, or a failed step). |
| PostgreSQL restored from a backup | Start the controller against it; migrations run automatically (see [Upgrades](#upgrades)). Re-apply any resources created after the backup was taken, and confirm the key file at `UNIFIED_CONTROLLER_KEY_FILE` (or the `UNIFIED_KMS_URI` key) matches what was in use when secrets were encrypted — there is no database copy of the key to fall back on. |

---

## Workspace and Claim-Container Hygiene

Three pieces of agent-host state can accumulate over time and, unlike the k8s-agent's pod GC
(see the Recovery Runbook above), are **not** cleaned up automatically by default:

- **Per-job workspace directories.** Every job gets its own subdirectory under each concurrency
  slot (`wsBase/working<N>/<job-name>`, where `wsBase` is `--workspace-dir` /
  `UNIFIED_AGENT_WORKSPACE_DIR` / the `workspaceDir` config key). A workspace is ephemeral: the
  agent empties it before every run and removes it after, so these no longer pile up the way
  they did when a directory persisted for every distinct job name ever run in a slot. What can
  still be left behind is the directory of a run whose agent crashed before its after-run sweep
  (and, on a root-owned leftover that even the cleanup container failed to remove, a directory the
  next run reports as `prepare workspace failed: clean workspace ...`). Keep `wsBase` in your disk
  monitoring (see [Agent Labels and Routing: Workspace
  lifecycle](agents.md#workspace-lifecycle)).
- **Named volumes.** The one thing that persists between runs, and so the one thing that grows
  without bound. See [Named-Volume Hygiene](#named-volume-hygiene) below.
- **Crash-orphaned claim containers.** If the standard agent process exits ungracefully
  mid-claim (killed, OOM, host reboot), the claim pod's pause and sidecar containers and any
  scope containers are left running. The host agent labels them and removes its own orphans on
  the next start; this needs one agent process per agent ID. Containers from an agent that
  predates the labels need a one-time manual removal (see [Agent Labels and Routing:
  Crash-orphaned claim containers](agents.md#crash-orphaned-claim-containers)).

Two agent config knobs give operators direct levers over the workspace directories — a
preflight to stop the bleeding, and an opt-in sweep to reclaim space — without
requiring an external cron job. The sweep is host-agent only (the k8s-agent's
workspaces are pod `emptyDir`s, reclaimed with the pod); the preflight exists on both
agents (the Kubernetes agent applies it to its volumes, see [Kubernetes Integration: Disk
limits and headroom](kubernetes-integration.md#disk-limits-and-headroom)). See [Configuration
Reference: Agent Config File](../reference/configuration.md#agent-config-file) for the
full flag/env/yaml forms.

- **`minFreeDisk` (`--min-free-disk` / `UNIFIED_AGENT_MIN_FREE_DISK`) — preflight lever.**
  Each concurrency slot checks free space on the workspace filesystem before
  claiming a run; below the threshold it skips claiming and backs off briefly
  instead. The same threshold is applied to every [named
  volume](#named-volume-hygiene): a volume below it is withheld from the claim, so
  only the runs that mount it wait (they stay `Queued`) while other jobs keep
  flowing. This is **not an error and not destructive** — it never deletes
  anything and never fails a run — it simply stops that agent from making the
  disk problem worse until space frees up (an operator clears old workspaces,
  an unrelated process on the host frees space, or the opt-in GC below runs).
  Watch the agent log for `free disk space below minimum, skipping claim`
  (workspace; logged once when the agent starts declining, then a reminder at most once a minute) or `volume below minFreeDisk, not claiming runs that mount it`
  (volume) to know when the lever is engaged, or alert on
  `unifiedcd_agent_claim_blocked_by_disk` and
  `unifiedcd_agent_volume_claim_blocked` (see [Watching agent disk
  headroom](#watching-agent-disk-headroom)). **The default is `1%` of the
  filesystem, so the check is on unless you set `0` / `off`.** The value may be a
  percentage (`"1%"`), a size (`"10GiB"`) or a byte count; how to pick one is
  under [Choosing a threshold](#choosing-a-threshold).
- **`workspaceRetentionDays` (`--workspace-retention-days` /
  `UNIFIED_AGENT_WORKSPACE_RETENTION_DAYS`) — opt-in GC.** When set to a
  positive number of days, the agent runs a sweep at startup and then hourly
  that removes any `working<slot>/<job>` directory whose modification time is
  older than the retention window. It is deliberately conservative about what
  it will ever touch:
  - **Deletes:** only inactive `wsBase/working<slot>/<job>` directories aged
    past retention. A directory the agent's own user cannot remove (files a
    container left owned by another UID, such as root under rootful docker or a
    job's `runAsUser`) is removed through the same root cleanup container the
    per-run sweep falls back to, so the agent needs a working container
    runtime for that. If that fails too, the sweep logs `workspace gc: remove
    failed` with the directory and tries again on the next tick.
  - **Protects, always:** `wsBase` itself; `working<slot>` directories
    themselves; any dot-prefixed entry (in particular `.ucd-tools`, the
    `ucd-sh` shim directory); and any `working<slot>/<job>` directory that
    belongs to a run this agent process currently has in flight (checked
    against its live active-claim set on every sweep tick, so a long-running
    job's workspace is never pulled out from under it).
  - **Do not enable with multiple agent processes sharing one workspace
    base.** The active-run protection above is per-agent-process only — a
    sweep only ever sees its own process's in-flight claims, so if two or
    more agent processes point at the same `wsBase` (workspace directory),
    one process's GC can remove a `working<slot>/<job>` directory a *different*
    process currently has a run in, causing data loss mid-run. Only enable
    this GC when each agent process has an exclusive workspace base.
  - **Default is off (`0`).** A workspace is emptied before and after every run, so this
    GC only reclaims what an agent crash left behind; it is an explicit opt-in. It never
    touches a [named volume](#named-volume-hygiene), whose path the agent refuses to place
    anywhere the sweep could reach.

---

## Named-Volume Hygiene

A [named volume](agents.md#named-volumes) holds whatever jobs put in it and **nothing ever
sweeps it**: not the workspace GC, not the agent's after-run cleanup, not a run finishing. That is
the point (it is how a 200 GiB Unity `Library/` survives between runs), and it makes volume disk
usage a new operator responsibility. Removing an `AgentVolume` (or narrowing its `agentSelector`)
does not delete the data either, unless the resource sets `reclaimPolicy: Delete`.

> **Warning: `reclaimPolicy: Delete` destroys data.** With `spec.reclaimPolicy: Delete`, an agent
> deletes a volume's directory (host) or PVC (Kubernetes) once the volume has been absent from its
> set for **10 minutes without interruption** and no run holds it. The volume leaves the set when
> the `AgentVolume` is deleted **or when its `agentSelector` stops matching the agent**, so a
> mistyped `agentSelector` edit deletes the data on **every agent that stops matching** unless it is
> reverted within the 10 minutes. Keep the default `Retain` for anything you cannot rebuild, and
> use `Delete` only for disposable caches. The delete is not undone by re-applying the resource: the
> agent recreates an empty volume. A reclaim that fails is reported in the agent's `volumeStatus`
> as `reclaim: <error>` and retried on the next heartbeat.
>
> These operations remove a `Delete` volume from agents' sets and so delete its data once the
> grace has passed:
>
> - moving an `AgentVolume` from one AppSource to another (the old source prunes it before the new
>   one adopts it);
> - deleting an `AgentVolume` and re-applying it more than 10 minutes later;
> - restoring the controller database to a state without the declaration (or starting a fresh
>   controller database), which delivers an empty set to every agent;
> - editing an `agentSelector`, or an agent's labels, so that the agent stops matching.
>
> When the agent first sees the volume missing it logs `volume left the set; reclaim scheduled
> after 10m0s` and reports nothing else; if the volume comes back within the grace it is kept and
> the clock starts from zero the next time it leaves. The clock survives an agent restart (host: in
> `<workspaceDir>/.ucd-volume-reclaim.json`; Kubernetes: in the PVC annotation
> `unified-cd/left-desired-at`).

A change to `spec.mode`, a removal or a re-selection takes effect for new claims at the agent's next
heartbeat (about 15 seconds); a mode switch and a reclaim are applied only once no run holds the
volume, and a reclaim only after the 10-minute grace above. A host agent offers no volumes until
its first successful heartbeat, which it sends immediately at startup.

`reclaimPolicy` is `Retain` by default, which keeps the data on disk (or the PVC in the cluster)
after the volume leaves an agent's set; you remove it yourself when you are done with it. A
controller that is unreachable never causes a reclaim: the agent keeps its last known set.

**Host agents.**

- Each volume is a directory `<workspaceDir>/volumes/<name>`, created when the controller delivers
  its `AgentVolume`. Put those
  paths under your normal disk monitoring, separately from `wsBase`'s `working<N>` directories,
  and give a large volume its own filesystem so it cannot fill the one the workspaces and the
  controller's checkouts share.
- `size` (on the `AgentVolume`) sets the PVC request on Kubernetes agents and has no effect on host
  agents: the agent neither enforces it nor measures or warns about the volume's usage. Alert on the
  filesystem free-space metric instead. `minFreeDisk` is the guard that does act: a volume whose filesystem
  has less free space than the threshold keeps new runs that mount it queued (the default is `1%` of
  the volume's filesystem, so it is on unless you turned it off). The real number is on `/metrics`:
  `unifiedcd_agent_volume_filesystem_free_bytes` reports the free space of the filesystem under each
  volume ([Watching agent disk headroom](#watching-agent-disk-headroom)).
- Two copies of a name on two agents are two independent copies, so total usage is the sum.
- **Do not let two agent processes share a volume directory.** `exclusive` is enforced inside one
  process; two agents on one machine with the same `workspaceDir`, or one agent ID started twice,
  silently lose it. The agent warns when it notices (`volume "..." is also held by another agent
  process`, [troubleshooting](../troubleshooting/steps-and-execution.md#a-run-warns-that-a-volume-is-also-held-by-another-agent-process)),
  and keeps its records under `<workspaceDir>/.ucd-volume-locks/`, which is agent state like
  `.ucd-volume-modes/` and not part of any volume.
- **Volumes written by isolated jobs on a rootful container runtime end up owned by root.** The
  agent does not walk the volume after a run, so this does not slow or fail a release, and
  `cleanWorkspace` falls back
  to a root cleanup container. But reclaiming the directory by hand needs root. Rootless podman
  removes the root-owned part (a root container's files belong to the agent's own user), but a
  job that sets `securityContext.runAsUser` still leaves files owned by a subordinate UID, which
  the agent cannot remove either; the same root fallback and the same by-hand caveat apply.
- A `reclaimPolicy: Delete` reclaim first renames the directory to
  `<workspaceDir>/volumes/.reclaim-<name>-<number>` (so the heartbeat never waits on a large
  delete, and the name can be provisioned again at once) and deletes that copy in the background.
  A background delete that fails, for example on root-owned files left by a rootful container
  runtime, logs `could not delete reclaimed volume data; it is retried at the next agent start`
  and leaves the `.reclaim-*` directory in place; the agent retries it at its next start, or you
  can remove it by hand (it is no longer any volume's data).
- To reclaim space, empty the directory with the agent stopped or the volume idle. A job with
  `cleanWorkspace: true` (which wipes a volume mounted at the workspace root only) is **not** a way
  out of a volume the gate is withholding: a job that mounts the volume waits like any other, and a
  host agent has no probe run. If the volume is below `minFreeDisk`, free the space on the host
  directly, or temporarily set `minFreeDisk: 0` (or a lower value) and restart the agent so the
  cleanup job can run. (A Kubernetes agent re-probes a stale reading after 10 minutes, so
  runs are let through eventually.) Deleting a volume's directory while a run holds it breaks that
  run.

**Kubernetes agents.**

- Each volume is a PVC named `<agentName>.<volume>`, created when the controller delivers its
  `AgentVolume` and **never resized by the agent**. A volume that leaves the set stops being
  advertised. With `reclaimPolicy: Retain` (the default) its PVC stays, logged once (`k8s: volume
  is no longer in the delivered set and no run holds it; its PVC is left in place (reclaimPolicy
  Retain). Delete the PVC yourself if the data is not wanted.`); delete it with `kubectl` when you
  are done with the data. With **`reclaimPolicy: Delete` the agent deletes the PVC** once the
  volume has been absent from every replica's set for 10 minutes and no Pod or lock holds it, so
  a mistyped `agentSelector` or an accidentally deleted `AgentVolume` that is not undone within the
  grace destroys the data. See [Named volumes](kubernetes-integration.md#named-volumes).
- Changing `size` or `mode` on the `AgentVolume` does not change an existing PVC; the agent logs a
  mismatch and leaves it alone. Expand it through your StorageClass, or delete and recreate.
- A volume's free space is on `/metrics` as `unifiedcd_agent_volume_filesystem_free_bytes`, but it
  is refreshed only when a run mounts the volume; see [Watching agent disk
  headroom](#watching-agent-disk-headroom) before alerting on it.
- **Never change `agentName` while volumes hold data.** The PVC names derive from it; a new name
  provisions new, empty PVCs and orphans the old ones.
- A crashed run's lock on an exclusive volume clears itself, after up to about three minutes
  (see [A volume stays held after its run
  crashed](../troubleshooting/steps-and-execution.md#a-volume-stays-held-after-its-run-crashed)).

**Secrets.** A volume persists whatever a job writes into it, including credentials a step wrote
to disk. An ordinary workspace is emptied between runs; a volume is not. Review what your jobs
leave there, and use `cleanWorkspace` or a `finally:` step to remove it.

---

## Authorization startup warnings

Matrix authorization (see [Authorization](authorization.md)) and internal accounts
(see [Authentication](authentication.md)) add operator responsibilities that show up
as controller log lines. Treat them as actions, not noise:

| Log line | What to do |
|---|---|
| `UNIFIED_TOKEN is no longer used by the controller and is ignored; see docs/operator-manual/migrations/2026-11-27-internal-accounts.md` (error) | `UNIFIED_TOKEN`, `--token` or `token:` is still set on the controller. It does nothing. Remove it and use [service accounts](authorization.md#service-accounts); clients keep their own `UNIFIED_TOKEN`. |
| `the built-in admin service account is enabled while SSO is configured; set serviceAccounts.admin.enabled: false once SSO works` | The built-in `admin` account is still enabled next to SSO. Once an SSO admin can sign in, disable it; `<controller binary> admin recover --enable-admin` is the way back in. |
| `initial admin token written to <path>; exchange it with "unified-cli bootstrap"` | First start of a non-SSO install. Run `unified-cli bootstrap --initial-token-file <path>` once. The log never contains the value. |
| `the initial admin token was generated by another controller replica` | Expected on every replica but one. The file is on the other replica's disk; in HA set `UNIFIED_INITIAL_ADMIN_TOKEN` on all replicas instead. |
| `UNIFIED_INITIAL_ADMIN_TOKEN is ignored: an initial admin token was already issued` | The database already holds a different initial token. Remove the variable. |
| `cannot write the initial admin token: no writable config or data directory; set UNIFIED_INITIAL_ADMIN_TOKEN` (error, controller exits) | Non-SSO start with nowhere to write the token file. Pass `-f` with a writable directory, set `--data-dir`, or set `UNIFIED_INITIAL_ADMIN_TOKEN`. |
| `personal access tokens expire within 7 days` (attributes `count`, `ids`) | Logged at startup and then daily by every replica; PATs of accounts disabled in the database (disabled humans, service accounts removed from `serviceAccounts`) and recovery PATs are not counted; PATs of the built-in `admin` are counted even while the configuration disables it. Rotate those PATs (`unified-cli token list` shows the expiry); the gauge `unifiedcd_pats_expiring_soon` carries the same count. |
| `oidc.roleMap["..."]: unknown role "..." is ignored (valid: admin, developer, viewer)` | A `roleMap` typo; fix it (an error once `oidc.permissions` is set). |

Policy changes need a controller restart (the config is read at startup);
`unified-cli authz show` prints what the running controller resolved. Group
changes at the IdP reach sessions at the next login or silent refresh and
reach PATs at their person's next browser login. Disabling a human account
(`unified-cli account disable`) refuses its sessions and PATs at once on every
replica; its CLI id_token is refused at once on the replica that handled the
disable and within 1 minute on the others. Every refused request is
recorded in the [audit log](audit.md#denied-reads) with the permission that was
missing.

### PAT expiry

Every new PAT expires (see [Configuration: tokens](../reference/configuration.md#tokens-pat-lifetimes)),
so rotating automation tokens is a routine operator task. Alert on
`unifiedcd_pats_expiring_soon` (personal access tokens that expire within 7 days) and
re-issue before it reaches zero days: a service-account PAT can create its own
successor, so CI can rotate itself without an admin (the service account needs `token.create`).

### Lost admin access

If nobody can sign in as an admin, run `<controller binary> admin recover` (with the same configuration as the server) where the
controller runs (see [Authorization: Built-in admin account and recovery](authorization.md#built-in-admin-account-and-recovery)).
It needs database access, prints a short-lived `admin` PAT and writes an audit row
with actor `recovery`.

## Monitoring Points

- **`/healthz`** — liveness endpoint; returns `200` while the process is running and `503` while draining/shutting down. Use it only to decide whether the process must be restarted.
- **`/readyz`** — readiness endpoint; also acquires an API-pool connection and pings PostgreSQL. Use it for Docker/Kubernetes readiness and load-balancer routing. A `503 db unavailable` response means the controller must not receive traffic even if `/healthz` is still `200`.
- **Agent freshness** — `unified-cli agent list` prints each agent's `last_seen_at` (refreshed by the 15s heartbeat) as the last column. An agent whose timestamp stops advancing is not accepting new claims and any run it's holding is on the clock toward the reaper's 90s staleness threshold.
- **Runs stuck in `Running`** — periodically check for runs that have been `Running` far longer than the job normally takes (`unified-cli run list --job <job-name>`). This can indicate a hung step even before the reaper's agent-liveness check would kick in, since the reaper only acts on a *dead* agent, not a live one stuck in a bad step.
- **Controller logs: AppSource sync failures** — the AppSource reconciler runs on the leader replica only and logs a `WARN` when it fails to sync a Git repo (auth failure, unreachable host, malformed YAML). Watch controller logs for these if you rely on GitOps-style job sync.
- **Approval-gate backlog** — visible via `unifiedcd_steps_completed_total{status="WaitingApproval"}`; a growing rate indicates approval gates are piling up faster than they're being actioned.

### PostgreSQL connection budgeting

The controller isolates four PostgreSQL pools so advisory locks and SSE
listeners cannot consume API capacity:

| Pool | Default maximum | Purpose |
|---|---:|---|
| API | 128 | HTTP APIs, authentication, agents, metrics, bootstrap |
| Background | 32 | Scheduler, reapers, archivers, retention, reconcilers |
| Lock | 16 | Session-level advisory locks |
| Listen | 128 | SSE PostgreSQL `LISTEN` sessions |

The repository's Docker Compose PostgreSQL service sets
`max_connections=1000`. For an external database, configure a limit satisfying:

```text
controller replicas × (API + background + lock + listen)
  + migration and administrative reserve
  < PostgreSQL max_connections
```

Pool maxima are capacity limits, not startup allocation: pgx opens connections
as demand grows. Leave the minimum at zero unless the database is sized for
every replica's pre-opened connections.

---

## Upgrades

> **⚠ Upgrading across database migrations `015`/`016` deletes every secret and
> every login session.** Plan for it before you start, not after.
>
> Two migrations destroy data unconditionally, with no `WHERE` clause and no prompt:
>
> | Migration | Statement | Effect |
> |---|---|---|
> | `015_secrets_v2.up.sql:13` | `DELETE FROM public.sessions;` | **Every login session is cleared.** Refresh tokens were stored in plaintext and are replaced by envelope-encrypted columns; rows in the old format cannot be re-encrypted. Every user must log in again. |
> | `016_drop_secret_scope.up.sql:13` | `DELETE FROM public.secrets;` | **Every stored secret is deleted.** Dropping `scope`/`scope_ref` changes the AES-GCM additional authenticated data, so *no* existing ciphertext — global rows included — can be authenticated afterwards. |
>
> **A PostgreSQL backup does not save you.** Restoring a pre-upgrade dump brings
> the secret rows back, but the new controller still cannot decrypt them: the
> binding they were sealed under no longer exists. There is no in-place recovery
> path. Recovery means running `unified-cli secret set` again for every secret,
> from your own source of truth — unified-cd has never been able to hand a
> value back to you (see [Secrets Management Guide](../user-guide/secrets.md#security-model)).
>
> **Before starting an upgrade that crosses `015`/`016`, confirm you can still
> obtain the plaintext of every secret you have set.** Run `unified-cli secret
> list` to enumerate the names; the values must come from wherever you
> originally got them.
>
> Migration `016`'s own comments (`016_drop_secret_scope.up.sql:7-11`) justify the
> deletion by asserting there are "no production secrets to preserve." That was a
> statement about the project at the time the migration was written. It is not a
> claim about *your* database, and it is not a safe assumption for anyone
> upgrading an installation that has been in use.

Upgrade order: **controller first, then agents.** The exception is the Kubernetes agent, which moves with the controller (step 3): the [run-scoped object access migration](migrations/2026-11-20-run-scoped-object-access.md) makes an old sidecar and a new controller (or the reverse) incompatible, and a host agent must also drop its removed `--cache-*` settings.

1. **Controller** — database migrations run automatically at startup (`internal/store`, via `golang-migrate` against the embedded migration set). Roll controller replicas one at a time in an HA deployment; the new version's migrations apply once.

   **Do not assume a migration is backward-compatible.** unified-cd's migration history is *not* uniformly additive. Of the 22 embedded migrations (`001`–`022`), **5 are backward-incompatible** — `003`, `005`, `014`, `015`, `016`; `017` onward, including `022_agent_volumes` (two additive `NOT NULL DEFAULT` columns), are additive or drop only an index. Between them they drop **6 columns** and **5 constraints**, set **3 columns** `NOT NULL` and then `DROP DEFAULT`, destroy data in **3 places** (2 of them unqualified `DELETE FROM`), and tighten **4 constraints** that appear in the DDL only as `ADD`s: two widened primary keys (`005`), one new `UNIQUE` (`016`), and one narrowed `CHECK` (`014`). The tightened-constraint and `DROP DEFAULT` cases are the dangerous shape, because an older binary still **starts** cleanly against the migrated schema and only fails later, at write time — an `INSERT` that omits the newly-mandatory column raises a `NOT NULL` violation, and rows that were legal under the old primary key now collide.

   **How far back this bites.** During a rolling deploy the exposure is to a controller **two releases behind (N-2), not N-1.** `v0.4.0` already embeds `001`–`016`, and `017` is purely additive, so a `v0.4.0` controller runs correctly against a schema migrated by the current tree. A `v0.3.0` controller embeds only `001`–`012` and would be running against `014`/`015`/`016`. Migrations `003` and `005` are not reachable from any released binary at all — `v0.0.1` already embeds `001`–`007`. So: **rolling one release forward is safe; running binaries more than one release apart against a shared database is not supported.** Before any upgrade that spans more than one release, take the controllers down rather than rolling them.

   **Exception:** a database provisioned before the migrations-001-017 squash (commit `79c1074`) is **not** upgraded correctly by this automatic `migrate up` — the new migration chain's version numbering starts below where such a database already is, so the migration runner treats it as already up to date and silently applies nothing. This leaves newer columns/tables (e.g. `role`, `managed_resources`, `audit_logs`, `sync_status`) missing. See [Troubleshooting: `column "..." does not exist` after upgrading](../troubleshooting/controller-and-database.md#schema-drift-migration-renumbering) for the supported fresh-init/manual-bridge paths.
2. **Agents** — upgrade standard agents after the controller is on the new version.
3. **k8s-agent + sidecar image** — upgrade it in the same window as the controller (an old sidecar cannot request presigned URLs from the new controller; see the [migration guide](migrations/2026-11-20-run-scoped-object-access.md#errors-you-will-see)). The k8s-agent and its auto-injected `unified-artifact` sidecar communicate over a binary exec protocol and **must be upgraded in lockstep**. The skew is easy to miss when it is partial: the agent passes the repeatable `--exclude` flag to the sidecar (to keep a volume's contents out of an archive of its ancestor, and an artifact or cache entry from being extracted into it) **only** for a job that archives or extracts into an ancestor of a volume, and an older sidecar exits 2 on the unknown flag, so only such a job fails (`flag provided but not defined: -exclude`; see [troubleshooting](../troubleshooting/artifacts-and-storage.md#artifact-upload-fails-or-a-cache-is-never-restored-flag-provided-but-not-defined-exclude)). The agent also passes `--root <workspace mount>` on every artifact and cache invocation, which confines the sidecar to the workspace (see [Kubernetes Integration: the sidecar only reads and writes inside the workspace](kubernetes-integration.md#sidecar-filesystem-confinement)); an older sidecar exits 2 on that flag for every artifact and cache step, and a newer sidecar paired with an older agent exits 2 with `--root is required`. More generally: an old sidecar image paired with a new agent (or vice versa) is incompatible even if the image pulls successfully. The default `sidecarImage` is derived from the agent's own version, so it moves with the agent and needs no action; if you override `sidecarImage`, bump the override to the same release as the agent binary on every upgrade (see [Kubernetes Integration Guide: Sidecar image](kubernetes-integration.md#sidecar-image)).
4. **Mirrored or air-gapped registries** — the default runner, sidecar and shim images are named after the agent's version (`:vX.Y.Z`), so the new release's tags must be in your mirror **before** its agents start, or their pods land in `ImagePullBackOff`. Nothing in this repository needs rotating for these images; see [Default images and the pause image digest](#default-images-and-the-pause-image-digest) below and the [migration note](migrations/2026-10-22-version-derived-default-images.md).

### Upgrading and uninstalling a Helm install

On Kubernetes installed with the Helm chart, an upgrade is
`helm upgrade unified-cd oci://ghcr.io/eirueimi/charts/unified-cd --version <x.y.z> -n unified-cd -f values.yaml`
(with the same values file you installed with). The controller and agent image tags default to
the chart's `appVersion`, so the chart version selects the image version. The
same order and lockstep rules as above apply: if you override
`controller.image.tag` or `agent.image.tag`, move them together.

- **The KEK is not touched.** The `unified-cd-kek-init` hook Job creates the
  `unified-cd-controller-kek` Secret only if it does not exist, so
  `helm upgrade` and a reinstall never rotate it.
- **`helm uninstall` keeps the KEK Secret and the job namespace** (`ci` by
  default, so running job Pods are not deleted). It removes everything else,
  including the trial PostgreSQL and Garage PersistentVolumeClaims and their
  data. Delete the KEK deliberately with
  `kubectl -n <ns> delete secret unified-cd-controller-kek`, only when no stored
  secret needs to be read again.
- **Config edits roll the Pods.** Changing `controller.config` or `agent.config`
  restarts the Deployments through a `checksum/config` annotation.

### Checking which version is running

An upgrade is a fleet mid-way between two versions, so every unified-cd
binary reports the release tag it was built from. Released images are stamped
from the git tag by `.github/workflows/release-docker.yml`, and release binaries
by goreleaser. `make` stamps the output of `git describe` (for example
`v0.6.0-3-gabc123-dirty`), and a plain `go build` stamps nothing, so it reports
`dev`.

| Component | How to read its version |
| --- | --- |
| Controller | First line of its log (`"unified-cd controller starting" version=...`), the `unifiedcd_build_info{version}` gauge on `/metrics`, or `docker run <controller-image> --version` |
| Agent | `version` field in `GET /api/v1/agents` and on the web UI's Agents page, or `unified-cd-agent --version` |
| k8s-agent | Same `GET /api/v1/agents` field, or `kubectl exec <pod> -- /k8s-agent --version` |
| Artifact sidecar | `kubectl exec <pod> -c unified-artifact -- unified-sidecar version` — the only way to verify the lockstep pin in step 3 above |
| CLI | `unified-cd version` |
| Runner image | No unified-cd binary and therefore no version of its own. An agent's default runner image carries the tag of the agent's version (see [Default images and the pause image digest](#default-images-and-the-pause-image-digest)); to see which image a pod actually runs, read it off the pod |

**Nothing enforces these versions.** The controller does not compare its
version against an agent's and will never refuse an old agent — compatibility
is decided by capabilities (see [Agents: Capability-based
routing](agents.md#agent-version)), which is deliberately permissive so a
rolling upgrade does not strand runs. These values exist so an operator can
*see* the fleet's state; treat a mismatch as information, not as an error the
system has already handled.

---

### Default images and the pause image digest

The fleet-wide default images — the primary container for isolated jobs that
don't supply their own `podTemplate` job container, the k8s-agent's
auto-injected artifact sidecar, the image of the `ucd-shim` init container, and
the claim pod's pause (netns-holder) container — come in two kinds.

| Image | Configured by | Default |
| --- | --- | --- |
| Runner | `runnerImage` (host agent), `podImage` (k8s-agent) | `ghcr.io/eirueimi/unified-cd-runner:<agent version>` |
| Artifact sidecar | `sidecarImage` (k8s-agent) | `ghcr.io/eirueimi/unified-cd-artifact-sidecar:<agent version>` (anonymously pullable, verified 2026-10-29 for v0.11.0, digest `sha256:f4743442f9a0769a90c2fbe637b346cdd0c97c3f38799451809af4fb8960e7a8`) |
| Shim | `shimImage` (k8s-agent) | `ghcr.io/eirueimi/unified-cd-k8s-agent:<agent version>` |
| Pause | `pauseImage` (host agent) | `busybox:1.36@sha256:<digest>` (fixed digest) |

**The three unified-cd images are derived from the agent's version and need no
rotation.** `release-docker.yml` builds all five images from one git tag and
tags every one of them `:$TAG` (and `:latest`), so a `v0.7.0` agent asking for
`:v0.7.0` is asking for an image built from the same commit. A release does not
include a "bump the default image" step, and there is no digest to resolve.

The tag comes from the version stamped into the agent binary:

| The agent reports | It asks for |
| --- | --- |
| `v0.7.0` (images) or `0.7.0` (release binaries; the `v` is added) | `:v0.7.0` |
| `v0.7.0-rc1` | `:v0.7.0-rc1` |
| `dev` (plain `go build`), `v0.6.0-3-gabc123-dirty` (`make`), a bare commit SHA, or nothing | `:latest` |

Three consequences for an operator, all covered in the [migration
note](migrations/2026-10-22-version-derived-default-images.md):

- **The default is a tag, not a digest.** Whoever can write to the registry
  repository can move it. An operator who needs immutability sets the image
  field explicitly to a digest; the migration note has the exact fields.
- **A release whose image publish failed fails loudly.** The binary asks for a
  tag that does not exist and pods sit in `ImagePullBackOff`. The `verify` job
  in `release-docker.yml` reports it and its error message says to fix the
  build and re-push the tag.
- **A locally built agent (`make`, `go build`) still asks for `:latest`** and
  can still skew against the newest release. Only *released* agents are
  self-consistent.

Because the unified-cd defaults follow the version, there is nothing to update
in the source when a runner, sidecar or shim image changes.

#### The pause image (`busybox`)

`defaultPauseImage` in `cmd/unified-cd-agent/main.go` is the one default that
stays **digest-pinned**. It is a third-party image with no unified-cd release
identity, so there is nothing to derive a tag from and no release step tied to
it; and a bare tag like `1.36` looks immutable but isn't — whoever controls
that registry repository can force-push the tag and run code in the netns-holder
container of every claim pod. Pinning to `repo:tag@sha256:<digest>` keeps the
tag for readability while the digest is what actually gets pulled.

The cost is that the pin rots silently: nothing checks that the digest still
matches the tag's current content, and it only changes when someone changes it.
It is not touched by unified-cd releases; rotate it deliberately, when you
decide to move to a newer `busybox`:

1. Resolve the new manifest-list digest:

   ```bash
   docker buildx imagetools inspect busybox:1.36
   ```

   Use the **top-level `Digest:`** from the multi-arch index output, not one
   of the per-platform manifest digests listed under `Manifests:` — a
   per-platform digest would break agents on other architectures.

2. Update `defaultPauseImage` in `cmd/unified-cd-agent/main.go`, bumping the
   tag portion alongside the digest so the two never drift apart.

3. Record both old and new digests in the commit message so the pin change
   is auditable in `git log`/`git blame`.

4. Run `go test ./cmd/unified-cd-agent/ -count=1`.
   `TestDefaultPauseImageStaysDigestPinned` only asserts the string is a
   well-formed `busybox:<tag>@sha256:<64 hex chars>` pin with no unified-cd
   version substituted into it, so it will **not** catch a stale-but-still-pinned
   digest; a smoke test that pulls the new image on at least one host is the
   real verification that the rotation took effect.

Do not "make it consistent" by deriving the pause image from the version too:
there is no `busybox:v0.7.0` for it to resolve to.

The agent also runs one other `busybox` container: the throwaway root **cleanup
container** that removes files a job's container left owned by another UID
(workspace sweeps, workspace GC and the startup probe's leftovers). Its image is a
separate constant, `cleanupImage` in `internal/agent/workspace.go`, fully qualified
and pinned to the same digest as the default pause image:

```
docker.io/library/busybox:1.36@sha256:73aaf090f3d85aa34ee199857f03fa3a95c8ede2ffd4cc2cdb5b94e566b11662
```

It is only pulled when a plain removal fails, so an **air-gapped host must pull or load
exactly this reference** (the `pauseImage` setting does not change it). When you rotate
the pause image, rotate `cleanupImage` with it, or the fleet needs two `busybox` images.

---

## Metrics

The controller exposes Prometheus metrics at `GET /metrics` when metrics are
enabled (they are wired in by default in `cmd/controller`).

**Security:** `/metrics` is intentionally unauthenticated. If the controller
is reachable from the internet (e.g. for webhook ingress), block `/metrics`
at the load balancer or firewall.

Scrape config:

```yaml
scrape_configs:
  - job_name: unified-cd
    static_configs:
      - targets: ["controller-1:8080", "controller-2:8080"]
```

Key metrics:

| Metric | Type | Meaning |
|---|---|---|
| `unifiedcd_runs_current{status}` | gauge | Non-terminal runs (queue backlog = Pending + Queued) |
| `unifiedcd_agents{state}` | gauge | Agents by heartbeat liveness (alive / stale) |
| `unifiedcd_runs_created_total{trigger}` | counter | Runs created (webhook / schedule / api) |
| `unifiedcd_runs_finished_total{status}` | counter | Terminal run transitions |
| `unifiedcd_steps_completed_total{status}` | counter | Step reports received with a non-Running status |
| `unifiedcd_step_duration_seconds{status}` | histogram | Step wall-clock duration |
| `unifiedcd_webhook_events_total{name,outcome}` | counter | Webhook ingress outcomes |
| `unifiedcd_http_requests_total{method,route,code}` | counter | API traffic by chi route pattern |
| `unifiedcd_http_request_duration_seconds{method,route}` | histogram | HTTP request duration by method and chi route pattern |
| `unifiedcd_scrape_collector_errors_total` | counter | Errors collecting DB-backed gauges (`unifiedcd_runs_current`, `unifiedcd_agents` and the `unifiedcd_agent_*` disk series below) at scrape time |
| `unifiedcd_build_info{version}` | gauge | Always `1`; the controller's build version is the label. See [Checking which version is running](#checking-which-version-is-running) |
| `unifiedcd_run_time_to_claim_seconds` | histogram | Time from run creation to an agent claiming it. Spans Pending (git template resolution, concurrency gating) as well as Queued — it is the wait a CI user actually experiences, not pure queue time |
| `unifiedcd_background_task_runs_total{task,outcome}` | counter | Background worker passes, by outcome (`success` / `error`) |
| `unifiedcd_background_task_duration_seconds{task}` | histogram | Background worker pass duration |
| `unifiedcd_background_task_items_total{task,result}` | counter | Items a worker acted on, by per-item result (`ok` / `error`) |
| `unifiedcd_log_lines_ingested_total{result}` | counter | Log lines received from agents (`accepted` / `dropped`; dropped means the run was sealed) |
| `unifiedcd_log_bytes_ingested_total` | counter | Bytes of log content received, accepted or not |
| `unifiedcd_db_pool_connections{pool,state}` | gauge | Postgres pool connections by pool (`api`, `background`, `lock`, `listen`) and state (`acquired` / `idle` / `total`) |
| `unifiedcd_db_pool_max_connections{pool}` | gauge | Configured ceiling per pool |
| `unifiedcd_db_pool_empty_acquires_total{pool}` | counter | Acquires that found no free connection and had to wait |
| `unifiedcd_db_pool_canceled_acquires_total{pool}` | counter | Acquires abandoned because the caller's context ended while waiting |
| `unifiedcd_pats_expiring_soon` | gauge | Personal access tokens that expire within 7 days (not yet expired). Refreshed at startup and then daily; every replica reports it. See [PAT expiry](#pat-expiry) |
| `unifiedcd_agent_workspace_filesystem_free_bytes{agent}` | gauge | Free bytes on the filesystem holding a **host** agent's `workspaceDir`. See [Watching agent disk headroom](#watching-agent-disk-headroom) |
| `unifiedcd_agent_workspace_filesystem_size_bytes{agent}` | gauge | Total bytes of that filesystem |
| `unifiedcd_agent_volume_filesystem_free_bytes{agent,agent_name,volume}` | gauge | Free bytes on the filesystem backing a [named volume](#named-volume-hygiene) |
| `unifiedcd_agent_volume_filesystem_size_bytes{agent,agent_name,volume}` | gauge | Total bytes of that filesystem |
| `unifiedcd_agent_volume_used_bytes{agent,agent_name,volume}` | gauge | Bytes used on a named volume's own filesystem (total minus free), as last measured. **Kubernetes agents only**: their volumes are PVCs with a filesystem of their own. Host agents do not report it |
| `unifiedcd_agent_volume_measured_timestamp_seconds{agent,agent_name,volume}` | gauge | Unix time at which the agent measured that volume: how old the free/size figures are |
| `unifiedcd_agent_min_free_disk_bytes{agent}` | gauge | A host agent's `minFreeDisk` **resolved to bytes** (a percentage is applied to the workspace filesystem's size). **`0` means the claim-time disk check is disabled** (explicit `minFreeDisk: 0`), not that the disk is full. Omitted while a percentage cannot be resolved yet (the workspace has not been measured) |
| `unifiedcd_agent_claim_blocked_by_disk{agent}` | gauge | `1` while a host agent is declining to claim anything because workspace free disk is below `minFreeDisk`, else `0` |
| `unifiedcd_agent_volume_claim_blocked{agent,agent_name,volume}` | gauge | `1` while the agent withholds this [named volume](#named-volume-hygiene) from claims because its free space is below `minFreeDisk` (runs that mount it stay `Queued`; other runs are unaffected), else `0`. Reported by host and Kubernetes agents |
| `unifiedcd_git_credential_tokens_total{credential,purpose,result}` | counter | Git credential tokens handed out for a GitHub App credential, by credential name, `purpose` (`controller`: AppSource and `uses:` fetches; `job`: hand-out to a run) and `result` (`ok` / `denied` / `error`). For `purpose="controller"`, `denied` counts **resolution attempts**, not runs: a `uses:` fetch that `jobAccess` does not allow is counted every time the controller resolves the credential, including each retry of a run that stays Pending until its template resolves. See [GitHub App credentials](#github-app-credentials) |
| `unifiedcd_github_app_token_requests_total{credential,result}` | counter | Installation token requests actually sent to GitHub (`ok` / `error`). Cache hits do not count, so this is the number that approaches GitHub's rate limits |
| `unifiedcd_job_*` | counter / gauge / histogram | Job-defined [custom metrics](../user-guide/writing-jobs/custom-metrics.md) (counters end in `_total`). Names and labels come from the `metrics:` blocks of applied jobs. See [Job-defined custom metrics](#job-defined-custom-metrics) |
| `unifiedcd_custom_metric_errors_total{metric,reason}` | counter | Custom metric samples that could not be recorded, by exposed metric name and `reason`: `template` (a `when`, label or value template failed, or the rendered labels did not match the metric), `value` (the value is not a finite number, or is negative for a counter), `conflict` (the definition clashes with another one already live, or its family collides with another custom metric), `series_cap` (a new series was dropped because the metric is at `customMetrics.maxSeriesPerMetric`), `db` (a gauge or realtime row could not be read or written; `metric` is empty for read failures). Samples are dropped, runs are not affected |
| `go_*`, `process_*` | various | Standard Go runtime and process collectors (goroutines, heap, GC pause, RSS, CPU, open FDs) |

### Job-defined custom metrics

Jobs can declare their own metrics in `metrics:` blocks (see [Custom Metrics](../user-guide/writing-jobs/custom-metrics.md)). The controller exposes them as the `unifiedcd_job_*` family. The `customMetrics.enabled`, `customMetrics.maxSeriesPerMetric` (default 1000, per metric name per replica) and `customMetrics.ttl` (default 24h) settings are in the [Configuration reference](../reference/configuration.md); with `enabled: false` the definitions still validate at apply time, but nothing is emitted.

With several controller replicas:

- **Scrape every replica separately** (list each in `targets`, as in the scrape config above), not through a load balancer.
- **Counters and histograms are per replica**: each replica counts the runs and steps it handled. Query them with `sum(rate(...))`, never a plain `sum()` of the raw counter.
- **Gauges are duplicated across replicas**: gauge values and realtime gauges live in the database, so every replica exports the same series. A `sum()` over them multiplies the value by the replica count; use `max by (...)`.
- A replica notices a changed metric definition within about 30 seconds of the apply. In that window it may count samples under `reason="conflict"`.

Watch `unifiedcd_custom_metric_errors_total`: a steady `series_cap` rate means a label has too many values (see the cardinality advice in the user guide); `conflict` points at definitions that disagree, see [Troubleshooting](../troubleshooting/controller-and-database.md#applying-a-job-fails-with-a-metric-conflict).


### GitHub App credentials

[GitHub App credentials](../user-guide/resources/git-credential.md#github-app-credentials) add these operator concerns.

- **Rate limits.** Token issuing is subject to GitHub's secondary rate limits. Each controller replica keeps its own in-memory token cache, so the shared job token keeps it to about one call per credential **per replica** per 10 minutes, and controller fetches (AppSource sync, `uses:`) add about one call per repository per replica per 55 minutes. Size the secondary limits for the number of replicas. API calls made with the tokens count against the installation's hourly limit (from 5,000 requests), which is shared by every job and every controller fetch that uses the same App. Create separate Apps per purpose (for example one for AppSource sync, one for release jobs, one for CI) so that one workload cannot exhaust the limit of another. Watch `unifiedcd_github_app_token_requests_total{result="error"}` per credential, and the `X-RateLimit-Remaining` header of the App's own API calls for the hourly limit.
- **Audit.** Every token hand-out to a run, every refusal, and every request for an App's private key (reason `private_key`) is written to the audit log as `gitcredential.token_issue` (see [Audit Log](audit.md#github-app-job-tokens)). Controller-side issuance (AppSource sync, `uses:`) is counted, not audited per fetch.
- **Rolling back migration 029.** The down migration deletes every `githubApp` credential and the audit `details` column, and drops `controller_use`, which resets every `controllerUse: false` credential to `true`: the controller uses it again, and migrating forward again restores the default `true`, not `false`. Export the GitCredentials first (`unified-cli export`, with a CLI of the current version) if you may migrate forward again.
- **CLI version.** A CLI older than the GitHub App feature drops `controllerUse`, `githubApp` and `jobAccess` from a GitCredential on `apply` and `export`, so re-applying through it resets `controllerUse` to `true` and cannot save a `githubApp` credential. Use a CLI that matches the controller for GitCredential `apply` and `export` (see [CLI: gitcredential](../reference/cli.md#gitcredential)).

```promql
# GitHub token requests failing, per credential
sum by (credential) (rate(unifiedcd_github_app_token_requests_total{result="error"}[15m])) > 0

# Jobs refused a token (folder not covered by jobAccess)
sum by (credential) (increase(unifiedcd_git_credential_tokens_total{purpose="job",result="denied"}[1h]))
```

### Watching the background workers

Background workers run on tickers with no caller waiting on them, so a
worker that fails every pass has nothing else to surface it. `outcome="error"`
catches a pass that failed outright.

`result="error"` catches the subtler case. Several of these workers iterate a
batch and deliberately swallow per-item failures so one bad item cannot abort
the sweep — the log archiver logs a run it could not archive and moves on,
returning no error. Pass-level outcome therefore reports **success** for a
worker whose every single item failed, and without the per-item counter a
dashboard cannot tell "nothing to archive" from "nothing archivable".

Instrumented tasks: `log_archiver`, `log_trim`, `run_retention`,
`audit_retention`, `cache_cleanup`, `multipart_sweep`, `approval_reaper`,
`stuck_run_reaper`, `queued_run_reaper`, `appsource_sync_reaper`.

Not instrumented: the scheduler, the git resolver, and the AppSource
reconciler. Their loop bodies carry leader state inline rather than through a
single pass function, so there is no one place to time. The scheduler is still
observable indirectly — `unifiedcd_runs_current{status="Pending"}` climbing
with `unifiedcd_run_time_to_claim_seconds` is the signal that it has stopped.

### Watching the connection pools

The four pools are separately bounded (`api` 128, `background` 32, `lock` 16,
`listen` 128 by default) so background work cannot starve the API. A **bounded**
pool under pressure does not error — it queues — so `empty_acquires_total` is
the only signal that a pool is too small, and the acquired/max ratio is the
only way to tell whether the isolation the split exists for is holding.

With multiple controller replicas, gauges report identical values on every
replica (aggregate with `max()`); counters count only events the scraped
replica processed (aggregate with `sum(rate(...))`).

`unifiedcd_build_info` is the exception to the "gauges report identical
values on every replica" rule: each replica reports its own build, so during
a rolling controller upgrade `count(count by (version) (unifiedcd_build_info))`
is greater than 1. That is the intended signal — an alert on it staying above
1 catches a rollout that stalled half-finished.

Example queries:

```promql
# Run failure rate over 1h, across replicas
sum(rate(unifiedcd_runs_finished_total{status="Failed"}[1h]))
  / sum(rate(unifiedcd_runs_finished_total[1h]))

# Queue backlog
max(unifiedcd_runs_current{status="Pending"})
  + max(unifiedcd_runs_current{status="Queued"})

# No alive agents (alert if this returns a result for 5m)
max(unifiedcd_agents{state="alive"}) == 0

# p95 step duration
histogram_quantile(0.95, sum(rate(unifiedcd_step_duration_seconds_bucket[1h])) by (le))

# A background worker whose items all fail while its passes report success
sum(rate(unifiedcd_background_task_items_total{result="error"}[15m])) by (task)

# A background worker that has stopped running at all (alert if this drops to 0)
sum(rate(unifiedcd_background_task_runs_total[15m])) by (task)

# Connection pool saturation, per pool
max(unifiedcd_db_pool_connections{state="acquired"}) by (pool)
  / max(unifiedcd_db_pool_max_connections) by (pool)

# Requests waiting on a connection — a bounded pool's only failure signal
sum(rate(unifiedcd_db_pool_empty_acquires_total[5m])) by (pool)

# p95 wait before a run starts executing
histogram_quantile(0.95, sum(rate(unifiedcd_run_time_to_claim_seconds_bucket[1h])) by (le))

# Goroutine leak
max(go_goroutines) by (instance)
```

Ready-made Prometheus alerting rules for these metrics live in
[`deployments/observability/prometheus-alerts.yaml`](https://github.com/eirueimi/unified-cd/blob/main/deployments/observability/prometheus-alerts.yaml)
(no alive agents, queue backlog, high failure rate, collector errors).

### Watching agent disk headroom

Jobs fail when an agent runs out of disk. To give an operator something to alert on first, each
agent measures the free and total space of the filesystems it depends on and reports them with its
15s heartbeat; the controller stores the reading and serves it on `/metrics` at scrape time. Your
Prometheus therefore needs to reach only the controller, never the agents.

Every figure is the free and total space of **the filesystem a path sits on** (a `statfs`), not the
number of bytes a particular volume occupies. Several volumes on one filesystem all report that
filesystem's headroom, so do not add them up. The one exception is
`unifiedcd_agent_volume_used_bytes`, which only Kubernetes agents report: each volume there is a
PVC with a filesystem of its own, so total minus free is that volume's usage.

| Series | Labels | Reported by |
|---|---|---|
| `unifiedcd_agent_workspace_filesystem_free_bytes` | `agent` | Host agents |
| `unifiedcd_agent_workspace_filesystem_size_bytes` | `agent` | Host agents |
| `unifiedcd_agent_volume_filesystem_free_bytes` | `agent`, `agent_name`, `volume` | Both |
| `unifiedcd_agent_volume_filesystem_size_bytes` | `agent`, `agent_name`, `volume` | Both |
| `unifiedcd_agent_volume_used_bytes` | `agent`, `agent_name`, `volume` | Kubernetes agents |
| `unifiedcd_agent_volume_measured_timestamp_seconds` | `agent`, `agent_name`, `volume` | Both |
| `unifiedcd_agent_min_free_disk_bytes` | `agent` | Host agents |
| `unifiedcd_agent_claim_blocked_by_disk` | `agent` | Host agents |
| `unifiedcd_agent_volume_claim_blocked` | `agent`, `agent_name`, `volume` | Both |

`agent` is the agent ID. `agent_name` is the Kubernetes agent's configured `agentName`; on a host
agent it is the machine's hostname. All are gauges.

**A missing series never means "fine".** Each series exists only while the agent can answer it, and
a series that is not there is not a zero. The cases:

- **`minFreeDisk` defaults to `1%`, and `0` means the claim-time check is disabled** (not "no space
  left"). A host agent that has not set it is protected at 1% of each filesystem; only an operator
  who set `minFreeDisk: 0` (or `off`) has no protection, and
  `unifiedcd_agent_min_free_disk_bytes` publishes that `0` so the gap is visible. The headroom
  series are a warning; **`minFreeDisk` is what turns the warning into protection**, because it is
  what makes the agent stop claiming before the disk fills. See [Workspace and Claim-Container
  Hygiene](#workspace-and-claim-container-hygiene) and [Choosing a
  threshold](#choosing-a-threshold).
- **A Kubernetes agent omits the workspace series, and only those.** It has no workspace directory
  (every claim pod gets an ephemeral `emptyDir`), so it publishes no `workspace_filesystem_*`, no
  `min_free_disk_bytes` and no `claim_blocked_by_disk`. It does gate claims on its named volumes
  with `minFreeDisk`, so it **does** publish `volume_claim_blocked` for each volume it has a reading
  for. Absent means "not applicable", and it must not be read as "not blocked". Conversely, a `0`
  does not prove the volume is fine: agents that do not gate (older agents, or `minFreeDisk`
  disabled) also publish `0` for their volumes.
- **A Kubernetes volume figure is only as fresh as the last run that mounted the volume.** The agent
  measures it from inside the claim pod, which already has the PVC mounted, both before the run
  starts and again after it ends (so it includes what the run just wrote). Nothing measures an idle
  volume, so its figure ages. Judge it by
  `unifiedcd_agent_volume_measured_timestamp_seconds`. A measurement that fails leaves the previous
  reading and its timestamp in place; it never publishes a zero. A restarted Kubernetes agent holds
  no readings at all, so a volume's series are **absent** until a run next mounts that volume,
  deliberately, rather than showing a number from before the restart. The same readings drive the
  volume gate, which is why a restart is also the way to clear it, and why a reading older than 10
  minutes stops gating (see [Kubernetes Integration: Disk limits and
  headroom](kubernetes-integration.md#disk-limits-and-headroom)): `volume_claim_blocked` reads `0`
  once the reading it rests on is more than 10 minutes old, even if the volume is still full.
- **A host agent measures every 15s**, in the background, and omits a filesystem whose measurement
  failed or went stale (no fresh answer for about two intervals, which is what a hung network mount
  looks like) rather than reporting a zero or an old number. The workspace and each volume are
  omitted independently. A volume that leaves the agent's delivered set loses its series on the next
  heartbeat.
- **Only live agents are reported.** An agent that has not heartbeated within 90s (the same window as
  `unifiedcd_agents{state="alive"}`), and one that was deleted, has no series at all rather than its
  last reading. A threshold alert on these series therefore **resolves when an agent dies**; alert on
  `unifiedcd_agents{state="stale"}` or an agent's disappearance separately. An agent running a
  version from before these series existed reports none. **A Kubernetes rollout does the same
  thing.** A Kubernetes agent's ID carries its pod UID, so a restarted pod enrols under a new ID:
  the old ID's series vanish at once when the pod shuts down gracefully (it deregisters) or after the
  90s window when it dies without deregistering, and the new ID has no volume readings until a run
  next mounts each volume. On a single-replica deployment, a rollout therefore **silently resolves a
  firing low-disk alert** for that volume, and nothing fires again until a run happens to mount it.

**Aggregate Kubernetes volumes before alerting.** Several Kubernetes agent replicas share one set of
PVCs, named `<agentName>.<volume>`, but each replica enrols under its own agent ID. One physical
volume therefore appears as several series, one per replica, each with its own age. An alert on the
raw series fires once per replica. Aggregate on the labels that identify the physical volume:

```promql
min by (agent_name, volume) (unifiedcd_agent_volume_filesystem_free_bytes)
```

On a host agent `agent_name` is the hostname, so the same query changes nothing there (barring two
host agents on one machine declaring a volume of the same name, or hosts whose hostname is empty, so that `agent_name` is blank, which it merges) and one rule serves
both agent types. `min` is the conservative choice, but it can surface a low reading from a replica
that has not mounted the volume for a while; check the timestamp before acting on it. Because
these series are read from the database, every controller replica serves the same values, and the
aggregation above also collapses the per-replica `instance` label.

Example queries:

```promql
# Free space per physical volume (alert when it falls below your threshold)
min by (agent_name, volume) (unifiedcd_agent_volume_filesystem_free_bytes)

# Space in use per physical volume (Kubernetes agents only). Replicas sharing one PVC report the
# same figure; max avoids a stale lower reading from a replica that has not mounted it lately
max by (agent_name, volume) (unifiedcd_agent_volume_used_bytes)

# Fraction free per physical volume
min by (agent_name, volume) (
  unifiedcd_agent_volume_filesystem_free_bytes / unifiedcd_agent_volume_filesystem_size_bytes
)

# Age of the freshest reading of each volume, in seconds. On a Kubernetes agent this grows while no
# run mounts the volume; on a healthy host agent it is up to about 30s and reaches about 45s only
# when a sample is missed (the agent drops a reading older than 30s, and the controller holds it
# until the next 15s heartbeat). For an agent that has stopped heartbeating but is still inside the
# 90s live window it can reach about 120s (about 105s if no sample was missed)
time() - max by (agent_name, volume) (unifiedcd_agent_volume_measured_timestamp_seconds)

# Host agent workspace filesystem more than 90% full
1 - unifiedcd_agent_workspace_filesystem_free_bytes
  / unifiedcd_agent_workspace_filesystem_size_bytes > 0.9

# Host agents whose claim-time disk check is switched off (minFreeDisk: 0 / off). An agent
# that left minFreeDisk at its 1% default publishes a non-zero value here, and a series that is
# absent (a percentage not yet resolved, or a Kubernetes agent) does not match
max by (agent) (unifiedcd_agent_min_free_disk_bytes) == 0

# Host agents within 2 GiB of the point where they stop claiming (only where the check is on)
unifiedcd_agent_workspace_filesystem_free_bytes - unifiedcd_agent_min_free_disk_bytes < 2 * 1024^3
  and unifiedcd_agent_min_free_disk_bytes > 0

# A host agent is declining to claim because of disk right now
max by (agent) (unifiedcd_agent_claim_blocked_by_disk) == 1

# A volume is being withheld from claims because it is nearly full (runs that mount it stay Queued).
# Aggregate over replicas, which share one physical volume on Kubernetes
max by (agent_name, volume) (unifiedcd_agent_volume_claim_blocked) == 1
```

### Choosing a threshold

`minFreeDisk` is a **floor**, not a margin. It is the free space below which the agent stops
starting new work; it does not reserve anything for the runs already in progress, and it cannot stop
a single run from filling the disk once it has been admitted. Two consequences:

- **Pick a value larger than what one run can write between two checks.** A percentage is easy to
  start with and scales with the disk (the default `1%` is 10 GiB of a 1 TiB disk, but only 1 GiB
  of a 100 GiB one, which a single large checkout can eat). An absolute value says what you
  actually mean: "never start a run with less than this much room".
- **Size it from your workload.** If your biggest job writes 40 GiB of intermediate output, a 10 GiB
  floor lets a second run start with room for only a quarter of what it needs, while all running
  jobs keep writing. A Unity project that keeps a 200 GiB `Library/` in a named volume and writes
  tens of gigabytes of build output per run wants something like `60GiB` on that volume's
  filesystem, so that a build is never admitted to a disk that cannot hold it. **The same value
  also gates the workspace filesystem**, so do not set it from the volume alone (see the warning
  below).

**Warning (host agents): the workspace gate has no exemption.** The threshold is one value applied to the
workspace filesystem and to every volume. (A Kubernetes agent has no workspace gate, so this warning
does not apply to it: it only gates named volumes.) A named volume whose filesystem is no bigger than an
*absolute* threshold is skipped (it can never satisfy it): that volume is not gated and the agent
logs a WARN once, naming the volume and both numbers. The workspace filesystem is **never**
skipped. If an absolute value is larger than the workspace's normal free space, the agent stops
claiming on every slot (`free disk space below minimum, skipping claim`), whatever the volumes hold.
So pick an absolute value that fits the workspace filesystem too; or put the big volume on its own
filesystem and use a percentage, which scales to each filesystem separately; or keep the default.
A host agent's volume gate reads the 15s background sample rather than measuring in the claim path,
so it reacts to a filling volume within about that time, not instantly.

**Cost of the workspace check (host agents).** With the check on by default, every claim slot (the
`maxConcurrent` ones and the detached ones) does one inline `statfs` of `workspaceDir` per claim
loop iteration. That is cheap on a local disk. On a hard-mounted NFS workspace that has hung, the
call blocks and wedges those claim slots; runs on such a workspace would hang anyway. If the
workspace is on such a mount and you would rather not take that risk, set `minFreeDisk: 0` for the
workspace (this also disables the volume gate).

The shipped alerting rules in
[`deployments/observability/prometheus-alerts.yaml`](https://github.com/eirueimi/unified-cd/blob/main/deployments/observability/prometheus-alerts.yaml)
include no disk rules, because the right thresholds depend on your disks and volumes. If your
Prometheus can also reach the cluster, kubelet publishes its own `kubelet_volume_stats_*` series for
PVCs; the series above exist for the case where only the controller is reachable.

---

See also: [Secrets Management Guide](../user-guide/secrets.md) · [High Availability Guide](high-availability.md) · [Kubernetes Integration Guide](kubernetes-integration.md) · [Troubleshooting](../troubleshooting/index.md)
