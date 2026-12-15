# Kubernetes Integration Guide

unified-cd can integrate with Kubernetes clusters through the `k8s-agent`. For each job it receives, the agent spawns a Pod to execute the steps and deletes the Pod when finished.

---

## Architecture

```
unified-cd-master
       │  HTTP (claim / report)
       ▼
  k8s-agent  ─────────────────────────────────────────────────────
  (runs inside or outside the cluster)                            │
       │                                                          │
       │ Kubernetes API                                           │
       ▼                                                          │
  Job Pod (namespace: ci)                                         │
  ┌─────────────────────────┐                                     │
  │  container: job         │← steps executed via exec            │
  │  container: sidecar … │← switching to another container ok  │
  │  volume: /workspace     │← emptyDir (+ PVCs for named volumes)│
  └─────────────────────────┘                                     │
                                                                  │
  PodPool (when reuse: true)                                      │
  ┌──────────────────────────┐                                    │
  │ existing Pods pooled for reuse │─────────────────────────────┘
  └──────────────────────────┘
```

The k8s agent implements the same step DSL and master-communication interface as the standard
agent (`cmd/unified-cd-agent`); job steps run inside a Pod instead of locally. Orchestration itself is now a
single shared implementation (`internal/agent`'s `RunClaim`, driven through the `ExecBackend`
seam) — only the execution backend differs per agent. The remaining intentional differences are:

- **`container:`** — supported on both agents as the canonical way to target a named
  `podTemplate` container. On k8s it execs into the named container of the job Pod. On
  the standard agent it execs into the corresponding container of the claim pod (see
  [Job Isolation: `native` and the claim
  pod](../user-guide/writing-jobs/isolation-and-containers.md#job-isolation-native-and-the-claim-pod)); a sidecar's `command`/`args`
  now match standard Kubernetes/OCI ENTRYPOINT/CMD semantics on **both** backends —
  see [Host container command/args
  semantics](#host-container-commandargs-semantics) below for the full truth table
  and per-runtime support matrix. Other host-unsupported `podTemplate` fields (extra
  pod-spec beyond `containers`, `volumes` and `securityContext`, a `serviceAccountName` in a
  named [PodTemplate](../user-guide/resources/pod-template.md), a volume that is not a plain
  `emptyDir`, and any other container field outside the host-supported set) require a
  Kubernetes agent — the run is pinned there, not degraded on the standard agent. Mounts of an
  `emptyDir` volume are honoured on the standard agent too. An
  `env` entry that sets `valueFrom` instead of a literal `value` also requires a
  Kubernetes agent: the standard agent's docker/podman backend has no Kubernetes API
  to resolve `valueFrom` against, so a container that needs it is pinned to a
  Kubernetes agent rather than having the value silently dropped. See the [migration
  guide](migrations/podtemplate-subfield-routing.md) if this changes which runs
  schedule for you. As on k8s, the standard agent's claim-pod containers
  share one network namespace (via the pause container), so sidecars **are**
  reachable at `localhost` from every claim-pod container.
- **`securityContext`** — honoured on both agents for the identity and group fields
  (`runAsUser`, `runAsGroup`, `runAsNonRoot`, `supplementalGroups`, `fsGroup`,
  `fsGroupChangePolicy`, `supplementalGroupsPolicy: Merge`) at pod and container level, and for
  the hardening fields `allowPrivilegeEscalation: false`, `capabilities.drop` (with
  `capabilities.add` limited to `NET_BIND_SERVICE`), `readOnlyRootFilesystem`, `privileged:
  false`, `procMount: Default` and `seccompProfile` / `appArmorProfile` of type `RuntimeDefault`.
  A job that sets only those is claimed by a Kubernetes agent or by a standard agent that
  advertises the `securitycontext` capability. A `securityContext` using anything else still pins
  the job to a Kubernetes agent: `sysctls`, `seLinuxOptions`, `windowsOptions`,
  `supplementalGroupsPolicy: Strict`, a `seccompProfile` / `appArmorProfile` of type `Unconfined`
  or `Localhost`, `privileged: true`, `capabilities.add` of anything but `NET_BIND_SERVICE`, a
  `procMount` other than `Default`, and any unlisted key. Mixed honoured and pinned values pin the
  whole job. On a standard agent `readOnlyRootFilesystem` leaves the workspace and named volumes
  writable (they are mounts) and `/tmp` read-only, as on Kubernetes. See
  [Running as a non-root
  user](../user-guide/writing-jobs/isolation-and-containers.md#running-as-a-non-root-user).
  The k8s-agent advertises `pod` and `container` only; the controller records `pod` as implying
  `securitycontext`, so every k8s-agent, older or current, claims these jobs. See the [migration
  note](migrations/2026-10-23-host-security-context.md) for what moves and the upgrade order.
- **Resource `requests`** (`podTemplate.spec.containers[].resources.requests`) — applied
  only on Kubernetes, because docker/podman/nerdctl have no request concept for the
  standard agent to map it onto. A `podTemplate` container that sets
  `resources.requests` now requires a Kubernetes agent: the run is pinned there rather
  than claimed by a standard agent and quietly run with only `resources.limits`
  honoured. Use `resources.limits` if the standard agent should remain eligible, set
  [`podTemplate.hostCompatible`](../user-guide/resources/pod-template.md#running-a-kubernetes-shaped-template-on-a-host-agent)
  to let a host agent drop the requests (it logs each one), or
  see the [migration guide](migrations/podtemplate-subfield-routing.md). **This only
  applies to `cpu` and `memory` spelled as YAML strings.** The standard agent's
  `resources.limits` handling reads exactly those two keys as strings and silently
  drops everything else — an extended resource (`nvidia.com/gpu`,
  `ephemeral-storage`, `hugepages-*`, ...), `resources.claims`, or a bare numeric
  `cpu`/`memory` value (e.g. `cpu: 1`, valid Kubernetes `Quantity` syntax the host's
  string check just drops). Any of those now requires a Kubernetes agent too, the
  same as `resources.requests`. Separately, a Kubernetes agent with `workspaceSizeLimit` set
  injects an `ephemeral-storage` **request** into the `job` container itself; it does so only
  when nothing in the template already sets `ephemeral-storage`, and it never overrides yours (see
  [Disk limits and headroom](#disk-limits-and-headroom)).
- **`native: true`** — host-only. A `native: true` job claimed by the k8s-agent fails the
  run immediately with a clear error. You do not need `agentSelector` to keep native jobs
  away from k8s-agents: capability routing never offers a `native: true` job to an agent
  that does not advertise `native`.
- **Drain window** — on shutdown (SIGTERM/rollout) the k8s agent stops claiming immediately
  but lets in-flight runs keep going, same as the standard agent's `--drain-timeout`; see
  [Resilience & concurrency](#resilience-concurrency) below. Any run still in flight when the
  Pod is actually killed (drain window elapsed, or the process was force-killed) is taken over
  by another agent of the same group when the run is [durable](#durable-runs-and-spot-nodes),
  and otherwise failed by the startup reconcile / stuck-run reaper. On Kubernetes the Pod's
  `terminationGracePeriodSeconds` (chart value `agent.terminationGracePeriodSeconds`, default
  3600) is the effective cap on the drain: see
  [Upgrading without failing runs](#upgrading-without-failing-runs).

Feature parity between the two agents is enforced by the shared conformance suite
(`internal/paritycases`) — new DSL behavior must pass identical expectations on both agents.

### Host container command/args semantics

A `podTemplate` container's `command:`/`args:` mean the same thing on both
backends now — standard Kubernetes/OCI ENTRYPOINT/CMD override semantics:

| `command` | `args` | Resulting process (both backends) |
|---|---|---|
| unset | unset | The image's own `ENTRYPOINT` + `CMD`, unmodified (e.g. a sidecar's own service command, `mysqld`). |
| unset | set | The image's own `ENTRYPOINT`, invoked with `args` as its arguments (image `CMD` replaced). |
| set | unset or set | `command` replaces the image `ENTRYPOINT`; `args` (if also set) follow as its arguments. The image `ENTRYPOINT` is never invoked. |

On k8s this was already native `corev1.Container` behavior and is
unchanged. On the standard agent, this is a **breaking change** from the
previous behavior, where `command` and `args` were merged into one
positional `CMD` override and the image's `ENTRYPOINT` always ran
regardless of `command`; a job that relied on that merge behavior should set
`command`/`args` explicitly to match the per-field semantics described above.

**On both backends, the primary `job` container's own image `ENTRYPOINT`
is always ignored**, regardless of any `command`/`args` a `podTemplate` sets
on it — the pod build unconditionally forces it to the `ucd-sh pause`
keep-alive (via an `ENTRYPOINT` override on the standard agent, via a
`Command` override on k8s), so it stays alive as the exec target for
`container:`-less steps. This applies uniformly to the primary `job`
container on **both** the standard agent's claim pod and the k8s-agent's
job Pod — see [Keep-alive: `ucd-sh pause`](#keep-alive-ucd-sh-pause) below.
Sidecar containers on both backends still honor `command`/`args` as
described in the table above; only the primary `job` container's
`command`/`args` are discarded.

#### Per-runtime support for the ENTRYPOINT clear (standard agent only)

On the standard agent, replacing a container's `ENTRYPOINT` (the `command`
column above) requires the container CLI to support the empty-clear form
(docker's `--entrypoint ""`, emitted before the image). Support is recorded
per runtime, verified on real binaries — not assumed:

| Runtime | `--entrypoint ""` empty-clear | Status |
|---|---|---|
| docker | Supported | Verified (Docker 29.6.1) |
| podman | Unverified | Not present on the verification machine; not tested |
| nerdctl | Unverified | Not present on the verification machine; not tested |
| wslc | Unverified | Not present on the verification machine; not tested |
| Apple `container` | Unverified | Not available on the verification machine (Windows); not tested |

A runtime confirmed **not** to support the empty clear is added to
`internal/runtime`'s `noEmptyEntrypointClear` set (currently empty — no
runtime has failed verification). For a runtime in that set, a `command`
override degrades to the pre-parity behavior: `command`+`args` run as
positional `CMD` and the image's own `ENTRYPOINT` still executes, plus one
`WARN` log naming the runtime and the limitation. This never silently
produces a broken command — it produces a diagnosed fallback to the old,
still-functional-if-imprecise behavior.

---

## Setup

### 1. Config file

Create `k8s-agent-config.yaml`:

```yaml
# HTTPS endpoint of an externally provided TLS terminator and workload enrollment policy
server: https://unified-cd-master.example.com
enrollmentPolicy: unified-cd-k8s-agents
serviceAccountTokenFile: /var/run/secrets/unified-cd-agent/token
labels:
  - kind:kubernetes   # requested label; controller policy is authoritative

namespace: ci          # Kubernetes namespace where job Pods are created
maxConcurrent: 100     # max concurrent Pods (0/unset -> 100; negative -> unlimited; see below)

# Fallback image when no podTemplate is specified. Bash-less images (as here)
# work fine by default — steps exec via the injected ucd-sh shim, not bash.
podImage: golang:1.24-alpine

# Image the prepended init container runs to install the ucd-sh shim onto
# the shared /.ucd volume (see "Step execution mechanism" below). Defaults
# to the k8s-agent's own image at the tag matching the agent's version
# (:latest for a locally built agent); the image ships /ucd-sh at its root.
# Set a digest to pin it (see "Shim image: pin it in production" below).
# shimImage: ghcr.io/eirueimi/unified-cd-k8s-agent:v0.7.0

# kubeconfig omitted → uses InClusterConfig if running inside the cluster,
#                       or ~/.kube/config if running outside
# kubeconfig: /path/to/kubeconfig

# Named volumes are declared on the controller (kind: AgentVolume) and delivered to the
# agent; there is no `volumes:` key here (see "Named volumes" below).
# agentName prefixes the PVC names (<agentName>.<volume>); it is required for the agent
# to provision any volume and must never change while they hold data.
# agentName: ci-main

# Named pod templates are declared on the controller (kind: PodTemplate), not here;
# a `podTemplates:` key makes the agent refuse to start (see "Pod template policy" below).
```

Named pod templates are controller resources: apply a `kind: PodTemplate` with `unified-cli apply` (see [PodTemplate](../user-guide/resources/pod-template.md)). The controller sends the template to the agent with the run, and the agent checks it against its `podTemplatePolicy` before it builds the Pod; see [Pod template policy](#pod-template-policy). A `podTemplates:` key in this file is refused at startup ([migration guide](migrations/2026-12-09-controller-declared-pod-templates.md)). The namespace's Pod Security level is a second limit: the shipped `ci` namespace enforces `baseline`, which refuses `privileged: true`, `hostPath` and the like in a template as well. If you add a template with a Docker-in-Docker container (`privileged: true`), relabel the namespace or run it from a separate agent and namespace.

Policy opt-ins go in the same file: a `jobPodPolicy:` block for what a job writes itself (see [Job Pod field policy](#job-pod-field-policy)) and a `podTemplatePolicy:` block for what a controller-declared template may use (see [Pod template policy](#pod-template-policy)). Leave either out for the most restrictive policy.

### 2. Starting the agent

Before starting a Pod agent, configure the controller with a Kubernetes cluster verifier and an enabled policy that binds the exact agent ServiceAccount and namespace. The Helm chart and the release bundles declare `in-cluster` and `unified-cd-k8s-agents`; its policy accepts only ServiceAccount `unified-cd-k8s-agent` in the release namespace (`unified-cd` in the bundles) and the label `kind:kubernetes`. The policy does not assign capabilities: the agent reports `pod`, `container` and `podtemplate` itself. The controller must run with the TokenReview and bounded Pod-read RBAC in [`charts/unified-cd/templates/controller/rbac.yaml`](https://github.com/eirueimi/unified-cd/blob/main/charts/unified-cd/templates/controller/rbac.yaml). To replace the policy list, set `controller.config.agentAuth.kubernetesEnrollmentPolicies` in the chart values; a list you supply replaces the computed one entirely.

The chart also renders the controller config key `externalUrl` (the controller's public base URL). Set `controller.externalUrl` explicitly, or leave it empty to derive it from the first `ingress.hosts` entry when the Ingress is enabled: `https://<host>` if an `ingress.tls` entry lists that host, otherwise `http://<host>`. With no value and no Ingress host the key is omitted. `controller.config.externalUrl` overrides both.

The agent Pod mounts a projected ServiceAccount token with audience `unified-cd-agent-enrollment`. It exchanges that token for a short-lived access token in memory; it never stores a refresh token or receives a shared controller token.

The k8s-agent has no `make build` target; build it from source or use its Docker image:

```bash
go build -o bin/unified-cd-k8s-agent ./cmd/k8s-agent
```

```bash
# Inside the cluster (running as a Pod, no kubeconfig needed)
./bin/unified-cd-k8s-agent --config k8s-agent-config.yaml

# Via environment variable
UNIFIED_K8S_CONFIG=k8s-agent-config.yaml ./bin/unified-cd-k8s-agent
```

The Helm chart and the install bundles (`install.yaml`, `core-install.yaml`, `agent-only.yaml` — rendered from the chart and published as release assets) default the `unified-cd-k8s-agent` Deployment to `replicas: 2` (`agent.replicas`), running active-active; see [Agent Redundancy](high-availability.md#agent-redundancy) in the HA guide for why this is safe.

### Controller side of an agent-only install

When the controller runs outside the cluster that hosts the agent and the job Pods (Docker Compose on a host, another cluster), the chart on the agent side configures none of the controller's trust. The controller needs three things, all of them for the agent's cluster:

1. **A cluster entry with a `kubeconfig`.** The controller reaches the agent's cluster with the credentials in that file. Do not use the `in-cluster` entry: it uses the controller's own ServiceAccount and fails at startup when the controller is not running in a cluster.
2. **An enrollment policy** that binds the agent's identity. The agent-only chart and bundle fix them: namespace `unified-cd` (the release namespace), ServiceAccount `unified-cd-k8s-agent`, label `kind:kubernetes`.
3. **A store-credential policy** for the job Pods. Without it every artifact or cache step fails with `401 unauthorized` from the presign endpoint, because the controller trusts no cluster to authenticate job Pods. The policy names the job namespace (`ci` by default, `jobNamespace.name`) and every ServiceAccount the jobs run under (`default` unless a `podTemplate` or `jobPodPolicy.allowServiceAccounts` names others).

```yaml
agentAuth:
  kubernetesClusters:
    - name: edge
      kubeconfig: /etc/unified-cd/edge.kubeconfig   # a path on the controller's filesystem
  kubernetesEnrollmentPolicies:
    - name: unified-cd-k8s-agents
      cluster: edge
      namespaces: [unified-cd]
      serviceAccounts: [unified-cd-k8s-agent]
      allowedLabels: ["kind:kubernetes"]
      requiredLabels: ["kind:kubernetes"]
      accessTokenTTL: 1h
      enabled: true
  kubernetesStoreCredentialPolicies:
    - cluster: edge
      namespaces: [ci]
      serviceAccounts: [default]
```

The identity in that kubeconfig needs this RBAC in the agent's cluster. The controller makes exactly two kinds of calls: a `TokenReview` (cluster-scoped) and a `get` of the Pod a token is bound to, in that Pod's own namespace:

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: unified-cd-token-reviewer
rules:
  - apiGroups: ["authentication.k8s.io"]
    resources: ["tokenreviews"]
    verbs: ["create"]
---
# Repeat this Role and RoleBinding in every namespace named by a policy:
# unified-cd (the agent's namespace) and each job namespace, for example ci.
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: unified-cd-pod-reader
  namespace: ci
rules:
  - apiGroups: [""]
    resources: ["pods"]
    verbs: ["get"]
```

Bind the ClusterRole with a ClusterRoleBinding and each Role with a RoleBinding to the identity the kubeconfig authenticates as. A missing `pods get` shows as `503 kubernetes identity unavailable` (the controller logs the forbidden Pod `get`); a TokenReview sent to the wrong cluster comes back unauthenticated and shows as `401` on presign and `403` on enrollment, with the cause in the controller log.

**Installing that controller with the chart.** The `kubeconfig` path is a file in the controller container, so mount it with `controller.extraVolumes` and `controller.extraVolumeMounts`: create a Secret holding the kubeconfig, mount it read-only (for example at `/etc/unified-cd/kubeconfigs/edge`), and point the entry at the mounted file.

```yaml
controller:
  extraVolumes:
    - name: edge-kubeconfig
      secret:
        secretName: edge-kubeconfig     # kubectl create secret generic edge-kubeconfig --from-file=kubeconfig=./edge.kubeconfig
        defaultMode: 256                # octal 0400
  extraVolumeMounts:
    - name: edge-kubeconfig
      mountPath: /etc/unified-cd/kubeconfigs/edge
      readOnly: true
  config:
    agentAuth:
      kubernetesClusters:
        - name: edge
          kubeconfig: /etc/unified-cd/kubeconfigs/edge/kubeconfig
      # kubernetesEnrollmentPolicies and kubernetesStoreCredentialPolicies for
      # "edge", as in the snippet above
```

The chart's computed policies follow the first cluster entry without a `kubeconfig`, and an `in-cluster` entry must not have one, so when every entry is remote you supply both policy lists yourself (the render fails otherwise). The chart creates no RBAC in the remote cluster; the Roles above are yours to apply there. Rotating the Secret does not restart the controller: restart it yourself. `controller.extraEnv` and `controller.extraEnvFrom` add environment variables to the same container. The agent-side chart and `agent-only.yaml` need no change.

---

## Resilience & concurrency

Four config fields (full reference: [Configuration: K8s Agent config
fields](../reference/configuration.md#k8s-agent-config-fields)) bound how the k8s-agent behaves under
scheduling pressure, during cleanup, and during shutdown:

| Field (yaml) | Env override | Default | Behavior |
|---|---|---|---|
| `podStartTimeout` | `UNIFIED_K8S_POD_START_TIMEOUT` | `5m` | Bounds how long the agent waits for a run Pod to reach `Running` before failing the run. Without this, an unschedulable or `ImagePullBackOff` Pod would wedge the run forever — under `RestartPolicy: Never` a stuck-Pending Pod never transitions to `Failed` on its own. The wait also aborts early (without overriding the controller's status) if the run is already terminal at the controller. |
| `drainTimeout` | `UNIFIED_K8S_DRAIN_TIMEOUT` | `0` (wait indefinitely) | On SIGTERM/rollout, the agent stops claiming new runs immediately but lets in-flight runs keep going — heartbeats keep beating throughout drain so a draining run isn't reaped as stuck — until they finish or `drainTimeout` elapses, whichever is first. `0`/unset sets no agent-side cutoff, but the Pod's `terminationGracePeriodSeconds` still applies: Kubernetes SIGKILLs the Pod when it ends (chart value `agent.terminationGracePeriodSeconds`, default 3600; Kubernetes' own default is 30s). The effective cap is therefore the smaller of the two; set `drainTimeout` below the grace period if you want the agent to stop on its own. See [Upgrading without failing runs](#upgrading-without-failing-runs). Parity with the standard agent's `--drain-timeout`. |
| `finallyTimeout` | `UNIFIED_K8S_FINALLY_TIMEOUT` | `10m` | Bounds **each** post-DAG cleanup phase of a run: each `post:`/`cache:` hook drain, the [`spec.finally`](../user-guide/writing-jobs/approval-and-finally.md#finally-block-finally) pipeline, and scope/Pod teardown — plus a **fifth** window on this agent, for the claim Pod's own deletion or return to the idle pool, which runs after the shared cleanup loop returns and so cannot share the fourth. **Size a rollout's `terminationGracePeriodSeconds` against 5 × this value (50m at the default)**; four windows, 40m, is the standard agent's number, which tears its claim pod down inside the fourth. Every one of those windows is enforced against the Kubernetes API server directly; no `rest.Config.Timeout` is set, and none can be, because the same client config drives exec streams and follow-mode log reads, which are legitimately long-lived. Those phases deliberately survive run cancellation, which also discards the job-level `spec.timeoutMinutes` deadline — so without this ceiling a cleanup step that never returns (most easily a `call:` waiting on a child run that will never be claimed) pins the run and its concurrency slot indefinitely, and nothing trips: the stuck-run reaper keys on agent liveness, and the agent keeps heartbeating. Non-positive falls back to the default; "unbounded" is not expressible; an unparseable value is rejected at startup and the agent exits 1. A phase cut short by this budget is recorded on the run's own **System** stream — for a hook drain that record is the only signal, since a post hook never changes a run's status. Parity with the standard agent's `--finally-timeout`. |
| `maxConcurrent` | — | `100` | Max simultaneous job Pods, enforced by a semaphore around the claim loop. `0`/unset → `100` (raised from the previous default of `5`). A **negative** value (e.g. `-1`) removes the agent-side cap entirely — concurrency is then bounded only by cluster scheduling/quota. A positive value is an exact concurrency bound. |

Env vars, where present, override the config-file value (see [Configuration: Priority
Order](../reference/configuration.md#priority-order) — CLI flags still win over both, but these fields have
no CLI flag).

**API-server load.** The agent sets its Kubernetes client's rate limit itself, from `maxConcurrent`:
`2 × maxConcurrent + maxConcurrent/5 + 20` queries per second, with the same figure as the burst
(240 at the default of 100; the same figure applies when `maxConcurrent` is negative, sized as the
default). It is not configurable, and it replaces any QPS or burst a kubeconfig carried. The default
client limit of 5 QPS is shared by every call and would make a Pod create wait minutes behind the
agent's own start-up polling (about 2 QPS per starting run). Step `exec` streams are not counted
against it. The practical consequence is that a fleet of this agent can send up to that rate to the
API server, so size `maxConcurrent` against your API server's capacity.

### Durable runs and Spot nodes

A run on the k8s-agent is **durable**: it continues when the agent Pod that drives it disappears
without warning (Spot preemption, an OOM kill, loss of the agent's node, `kubectl delete pod
--force`), as long as the **job Pod** is still alive. The agent journals every decision (matrix
expansion, `if:` results, attempt starts and results, retry backoff, approvals, `call:` children,
hook registrations, `finally:`) in the controller database, and runs each step command detached
inside the job Pod with [`ucd-sh`](#ucd-shim-injection), so the command keeps running while no agent
watches it. Another agent of the same **takeover group** then reads the journal, re-attaches to
the running step and continues; steps that already finished are not executed again, and the run's
status, step reports, outputs and logs are the same as if the agent had never been replaced.
Durable runs are on by default; nothing in a Job changes.

**What survives and what does not**

| Event | Result |
|---|---|
| The agent Pod is lost (Spot preemption, OOM, node loss, force delete, rolling upgrade) while the job Pod lives | The run is taken over and continues. |
| The job Pod is lost (node drain, node preemption, eviction, deleted by hand) | The run fails with `k8s: the run's pod was lost while no agent was driving it` if no agent was driving it at that moment; otherwise the running step fails as before. Durable runs do not protect the job Pod. |
| The agent is lost before the job Pod is `Running` (volume-lock wait, Pod pending, image pull) | No step has run, so the run is normally **requeued** and claimed again from scratch (any partial claim Pod is deleted, and the requeue waits, up to the Pod's termination grace period plus 10 s, until it is gone, since the next claim reuses its name; the controller also drops the run's Pod bindings, and the requeue route only accepts durable runs). If the controller refuses the requeue, the run fails with `k8s: the run's agent was lost before its pod was ready, and the run could not be put back in the queue`. |
| No agent of the group takes the run over within the takeover timeout | The run fails with `agent lost and no agent took the run over`. |
| The agent's identity is revoked while it still runs (its Pod object was deleted, so its ServiceAccount token stopped working: the API server answers `Unauthorized`) | The agent writes nothing more for its durable runs and leaves them for takeover; it does not fail them. This includes a step the agent starts after its Pod object was deleted, for example the step after an approval granted in the agent's last seconds: the API server refuses the step's `exec`, and the run is left, not failed. It also stops claiming and polling for orphaned runs at once, gives its runs up to 30 s to leave, and exits with an error (`the API server no longer accepts this agent's credentials`), so Kubernetes restarts it with a fresh token instead of it claiming runs it can no longer start. |

**Takeover group.** Only agents of the same configuration may take over each other's runs: the
group is **cluster + namespace + `agentName`**. All replicas of one Deployment share it. Durable
mode needs `agentName`: an agent without it does not advertise the `durable` capability and its
runs behave as before (a lost agent fails them). The Helm chart sets `agentName:
unified-cd-k8s-agent` by default. Two agents in one namespace with different `agentName`
values never take over each other's runs. The group is only the first filter: a takeover is also
held to the claim's own rule, so an agent sees and takes over only runs it could have claimed
(the job's `agentSelector` must be within the agent's enrollment-authorized labels, and the agent
must have every capability the run requires). Choosing an `agentName` does not give an agent
access to runs its enrollment does not authorize, and an agent never takes over a run it still
drives itself.

**Configuration.**

| Setting | Where | Default |
|---|---|---|
| `durableRuns` / `UNIFIED_K8S_DURABLE_RUNS` | k8s-agent config | `true` when `agentName` is set; `false` turns durable runs off |
| `--takeover-timeout` / `UNIFIED_TAKEOVER_TIMEOUT` | controller | `10m` |
| `--agent-stale-after` / `UNIFIED_AGENT_STALE_AFTER` | controller | `90s` (minimum `30s`) |
| `--reaper-interval` / `UNIFIED_REAPER_INTERVAL` | controller | `30s` |

The takeover timeout is the longest a lost run may wait for an agent to take it over. Size it
above the time your agents need to come back (a node-pool scale-up on Spot can take minutes), and
keep at least one agent of the group running; the failure otherwise is the one in the table above.
A run claimed while `durableRuns` is off, or claimed before the upgrade to a release with durable
runs, is not durable and fails when its agent is lost, as before.

**Timing.** A takeover normally starts about 2 minutes after the loss: the controller treats the
agent as lost when its heartbeat is 90 s stale, the stuck-run reaper sweeps every 30 s, and a
durable agent polls for orphaned runs every 10 s (its claim long poll is 10 s instead of 30 s so
the loop returns in time). These are the defaults; `--agent-stale-after` and `--reaper-interval`
change the first two (the repository's kind test sets 30 s and 5 s to start a takeover within
about 45 s). Lowering them is for tests and tuning: a briefly unreachable agent's runs are then
taken over sooner. After a controller restart the first sweep runs once, right after a
90 s wait from the process start, so a takeover cannot start earlier than that. A takeover needs a
free `maxConcurrent` slot on the taking agent. A
SIGTERM drain (a rolling upgrade) is unchanged: the agent still finishes in-flight runs within its
grace period, and a shorter grace period now only means more takeovers.

**Upgrading and rolling back with durable runs in flight.** The shim in a Pod is the one embedded in
the agent that created it, so mixed versions can meet during a rolling upgrade or a rollback.
- A new agent taking over a run of v0.29.0 attaches to the plain-named step directories that run
  used (and starts under the plain name an open attempt whose directory is absent). Its Pods
  still carry the old shim, which has none of the directory hardening; that applies to those runs
  and to pooled Pods (`podTemplate.reuse`) until they are recycled. This includes a
  world-writable `/.ucd`, which only a Pod created by the new shim makes root-owned. New attempts get nonce names,
  which already rules out pre-created directories.
- The new shim treats an existing directory under a plain (nonce-less) name as "already started",
  as v0.29.0 did, so a v0.29.0 agent that re-drives an open attempt of its own run still works.
- A v0.29.0 agent that takes over a run on which a newer agent already started a step resumes the
  open attempt under the journaled (nonce) key with a plain start. The new shim answers exit 4 for
  the existing directory, which v0.29.0 treats as an error, so the step fails; if the directory is
  absent it starts the step once under the nonce name. For a step that already has a result, v0.29.0
  re-reads `outputs:` under the plain name, the nonce-named directory is not there, and the step
  fails (`its outputs cannot be re-evaluated`). Do not roll the agent back to v0.29.0 while durable
  runs are in flight; drain them first.

**Spot guidance (long jobs).** To run the agent on Spot nodes while jobs contain steps of many
hours:

- Run at least two agent replicas (the chart default) and keep the job Pods on regular
  (on-demand) nodes: job Pods are created from the job's `podTemplate`, so give them a
  `nodeSelector` or affinity for on-demand nodes, and schedule the agent Deployment (`agent.tolerations`,
  `agent.nodeSelector`) on Spot. If the job Pod is preempted, the run fails.
- Leave `agentName` set (the chart does it) and `durableRuns` on.
- Keep the takeover timeout above your worst-case replacement time (default 10 minutes).
- A single `post:` hook, a `finally:` block, retry backoff, an approval wait or a `call:` child
  that is in progress when the agent is lost all continue after takeover.

**Behaviour to know**

- Secrets are fetched again by the taking agent. If a secret value changed in between, later
  steps see the new value. A step's outputs are re-evaluated from the step's stdout file in the
  Pod with the re-fetched secrets, so step outputs are not stored in the journal; if that file is
  gone the step fails with `its outputs cannot be re-evaluated after an agent takeover`.
  Values a template *computes* are journaled as computed, though: a `cache:` key or path, and
  the values of a `matrix` expansion. The journal never stores a secret value. If such a template
  uses `{{ .Secrets.* }}` (rejected when the job is applied: the secret is not fetched for these
  fields), or a step output that holds a secret, the agent refuses it when it
  expands the value, before it is journaled or sent anywhere: nothing is stored, the step (or the
  `matrix` expansion) fails, and the run log says `step "<name>": cache key contains a secret
  value of this run; refusing to use it ...` (or `cache path ...`, or `matrix expansion for step
  "<name>": dimension "<dim>" contains a secret value ...`). This refusal is not specific to durable
  runs: a host agent and a non-durable Kubernetes agent refuse the same values, because a cache key,
  a `call:` parameter and a matrix value are stored outside the run in the clear (see the
  troubleshooting entry). The journal's own check (`run journal failure: ... a secret value;
  durable runs cannot store secret values in the run journal`) remains as a second line of defence.
  The message never prints the secret. To fix the job, take the secret out of the `cache:`
  `key:`/`path:` or the `matrix` source, for example key the cache on a lock-file hash, or on a
  non-secret `vars` or `params` value. See
  [the troubleshooting entry](../troubleshooting/steps-and-execution.md#a-step-is-refused-because-a-value-contains-a-secret-value).
- One journal record may hold at most 64 KiB of JSON. A record that is larger (in practice a
  large `matrix` expansion, or the frozen list of failed steps of a very wide run) is refused by
  the controller with HTTP 400, and the run fails with a run-level log line
  `run journal failure: journal append for key "<key>" rejected by controller (http 400)`. The
  same job on a host agent, which keeps no journal, is not affected.
- `{{ .Agent.ID }}` and `UNIFIED_AGENT_*` name the new agent for the steps that run after a
  takeover.
- A step whose start was cut off before the command was launched fails with `step start was
  interrupted before the command was launched`; the journal cannot prove whether the command
  ran, so it is never started a second time.
- Step output read from the Pod is neither lost nor duplicated (offset-based). Lines the agent
  writes itself (retry separators, notes) can repeat once if the agent was lost in the middle of
  the decision that wrote them. Sidecar logs are best effort: they resume from the last stored
  sidecar log time (truncated to the second) and can repeat up to one second of lines, or lose a
  line that was still buffered in the lost agent.
- Delivery is at least once in two places: a terminal step report can be sent twice for
  concurrent `matrix` or `parallel` members, and a `Running` report can be missing for a step
  that started just before the loss. Run status and outputs are unaffected.
- When a run is **cancelled**, the controller finalizes it at once and deletes its journal, so
  the cleanup that follows (`finally:`, `post:` drain) is not durable: if the agent is lost
  during it, that cleanup stops.
- `spec.concurrency` locks stay held by the run across the takeover. PVC volume locks are kept:
  the lock the previous agent left on an exclusive volume stays in place and the taking agent
  re-asserts it under the same run ID, so it becomes the new agent's to release when the run
  ends. A volume lock held by a live run of a different ID is only logged, not replaced.
- The step supervisor needs the job container to reap its children. `ucd-sh pause` does this
  when it is PID 1 (the default keep-alive). If you replace PID 1 with something that does not
  reap, a killed supervisor stays a zombie and is not detected as `died`: the step still looks
  running, so the agent keeps following it until the step's `timeout:` or the job's timeout ends
  it, and waits forever if neither is set. (The 10-minute stall budget applies only while the
  agent cannot reach the step at all, not to a step that looks alive.)

Troubleshooting: [agent lost and no agent took the run over](../troubleshooting/runs-and-scheduling.md#run-failed-with-agent-lost-and-no-agent-took-the-run-over),
[outputs cannot be re-evaluated](../troubleshooting/steps-and-execution.md#step-failed-its-outputs-cannot-be-re-evaluated-after-an-agent-takeover).

### Upgrading without failing runs

A `helm upgrade` that changes the agent image or config replaces the agent Pods. Kubernetes
sends SIGTERM, the agent [drains](#resilience-concurrency), and Kubernetes SIGKILLs the Pod
when its `terminationGracePeriodSeconds` ends, whatever `drainTimeout` says.

For a [durable run](#durable-runs-and-spot-nodes) that is not a failure: the new (or another)
agent of the group takes the run over about 2 minutes after the old Pod stops heartbeating, and the
step keeps running in the job Pod meanwhile. The grace period then only decides how many runs are
taken over instead of finished in place. For a run that is **not durable** (the agent has no
`agentName`, `durableRuns: false`, or the run was claimed before the upgrade), a step still
running when the Pod is killed is lost: heartbeats stop and the stuck-run reaper fails the run.
The advice below keeps that from happening.

- **Upgrade order.** Upgrade the controller first. An agent that advertises the `durable`
  capability is rejected by an older controller at registration with `unknown capability:
  durable`, so a mixed rollout where the agent comes first leaves the agent unable to register.
  Roll the controller out and wait for it to be ready before the agents run the new version.
  The refused agent exits (registration is a single call, so the 400 is not retried) and
  Kubernetes restarts it until the controller is upgraded, so a wrong order delays the agents but
  breaks no running run; see [the troubleshooting
  entry](../troubleshooting/agents-and-enrollment.md#an-agent-exits-after-an-upgrade-with-status400-and-unknown-capability-durable). You can also set
  `agent.config.durableRuns: false` for the interim.
  Runs claimed before the agent upgrade stay non-durable until they finish.
- The chart sets `agent.terminationGracePeriodSeconds` to **3600** (1 hour). Without it
  Kubernetes would use its default of 30 seconds. Set it above your longest step plus
  cleanup; the cleanup windows alone can take up to 5 × `finallyTimeout` (50 minutes at the
  default). If you do not use the chart, set `terminationGracePeriodSeconds` on the agent
  Deployment yourself. This matters for non-durable and host agents; durable runs are
  protected without it.
- A larger value costs time, not capacity: the old Pod lingers for up to that long after a
  rollout. The agent Deployment uses the Kubernetes default `RollingUpdate` strategy
  (`maxSurge` and `maxUnavailable` 25%). Surge rounds up and unavailable rounds down, so even
  with one replica the new Pod starts first (surge 1, unavailable 0) and takes new runs while
  the old Pod drains. With several replicas some old Pods are replaced per step, so a full
  rollout can take several grace periods if every old Pod holds a long run.
- If `drainTimeout` is set, keep it below the grace period; otherwise the grace period wins
  and the Pod is killed without a clean exit. The chart does not check this because
  `drainTimeout` lives in the free-form `agent.config`.
- This protects only the agent Pod. A node drain or a Kubernetes upgrade also evicts the job
  Pods themselves, and the runs in them fail, durable or not. Drain nodes that run job Pods
  when no long runs are active, or accept a retry.

---

## podTemplate in Job YAML

### Pattern 1: Named template reference

Reference a [PodTemplate](../user-guide/resources/pod-template.md) declared on the controller by name.

```yaml
apiVersion: unified-cd/v1
kind: Job
metadata:
  name: go-build
spec:
  agentSelector:
    - kind:kubernetes
  podTemplate:
    name: golang        # the kind: PodTemplate named golang, resolved by the controller
  steps:
    - name: build
      run: go build ./...
    - name: test
      run: go test ./...
```

### Pattern 2: Inline PodSpec

Specify the PodSpec directly in the Job without a pre-defined template.

A Kubernetes agent refuses some inline fields (a ServiceAccount, `hostPath`, `privileged`, Secrets, PVCs and more) unless its operator allows them; see [Job Pod field policy](#job-pod-field-policy).

```yaml
apiVersion: unified-cd/v1
kind: Job
metadata:
  name: python-lint
spec:
  agentSelector:
    - kind:kubernetes
  podTemplate:
    workspace:
      mountPath: /workspace   # an emptyDir: empty at the start of every run, gone with the Pod
    spec:
      containers:
        - name: job
          image: python:3.12-slim
  steps:
    - name: lint
      run: ruff check /workspace
```

### Pattern 3: Multi-container

Add containers to the template and switch the execution container per step.

```yaml
spec:
  podTemplate:
    name: golang
    override:
      containers:
        - name: trivy
          image: aquasec/trivy:latest   # agent auto-injects ["/.ucd/ucd-sh", "pause"]
  steps:
    - name: build
      run: go build -o /workspace/app ./cmd/server
      # container omitted → runs in the "job" container

    - name: scan
      container: trivy                  # /workspace is shared across all containers
      run: trivy rootfs /workspace/app --exit-code 1
```

### Pattern 4: Pod reuse (faster start)

With `reuse: true`, the Pod is returned to a pool after the run and reused by the next run, so that
run skips scheduling and image pulls. **It does not carry the workspace over**: the agent empties
the workspace of a reused Pod, dot-files included, before every run. If it cannot, the run fails
(`k8s: could not clear the reused Pod's workspace: ...`) and the Pod is deleted rather than returned
to the pool. Everything outside the emptied workspace is **kept**, though: a reused `mysql`
sidecar keeps its data directory and listeners, processes a previous run backgrounded keep
running, and `/tmp`, `$HOME`, installed packages and other container-filesystem changes
survive, as do the Pod's other volumes (an `emptyDir` or a generic `ephemeral` volume from
`podTemplate.spec.volumes`; see [Reusing a slow-to-create volume](../user-guide/writing-jobs/isolation-and-containers.md#reusing-a-slow-to-create-volume-csi-clone)).
Do not rely on a reused Pod being clean. The standard (host) agent pools its claim pods for `reuse`
too, with the same rule (only the workspace is emptied) and its own limits; see [Claim-pod
pool](agents.md#claim-pod-pool-podtemplatereuse). Earlier releases kept `/workspace` between runs of a reused Pod, and
`podTemplate.cleanWorkspace: false` was how you asked for that; it no longer has any effect on an
ordinary workspace.

```yaml
spec:
  podTemplate:
    name: golang
    reuse: true
  steps:
    - name: restore-modules
      cache:
        path: .gomodcache
        key: go-mod-v1   # hashFile is not available on the Kubernetes agent
    - name: build
      run: GOMODCACHE="$UNIFIED_WORKSPACE/.gomodcache" go build ./...
```

For data that must survive between runs use `cache:` (cheap to move) or a [named
volume](#named-volumes) (expensive to move). A job that mounts a volume cannot also set
`reuse: true`; apply rejects the combination.

---

## Workspace (`/workspace`) behavior

| Configuration | Behavior |
|---------------|----------|
| `workspace` not set, or only `mountPath` set | `emptyDir` (empty when the run starts, deleted when the Pod is deleted) |
| `spec.volumes` names a volume at `mountPath: "."` | That volume's PVC *is* the workspace and persists between runs |
| `spec.volumes` names a volume at any other path | The workspace stays an `emptyDir`; the PVC appears at that path |

All containers in the Pod mount the same path (`mountPath`), so files are shared between containers.

The `emptyDir` is unlimited unless the agent's `workspaceSizeLimit` (or the PodTemplate's
`spec.workspaceSizeLimit`) is set, in which case it gets a `sizeLimit` and the `job`
container an `ephemeral-storage` request; see [Disk limits and headroom](#disk-limits-and-headroom).

The workspace is **always ephemeral** unless a named volume replaces it, on this agent and on the
standard agent alike. The `pvc` block that an earlier release accepted under `workspace` (a persistent claim or a
per-Pod ephemeral one) has been removed; a job or agent config that still carries it is rejected. See the [migration
guide](migrations/2026-10-20-named-volumes.md).

> **A `podTemplate.workspace.mountPath` on its own is honored.** A job whose `podTemplate` sets *only*
> `workspace.mountPath`, with neither `name` nor `spec`, gets the agent's default Pod with the
> workspace mounted at that path, exactly as on the standard agent. The mount path is also where
> `UNIFIED_WORKSPACE`, relative artifact and cache paths, volume mounts and the workspace wipe resolve.

---

## Named volumes

A k8s-agent's Pod workspace is an `emptyDir`: it is empty when the run starts and dies with the
Pod. The only thing that survives between runs is a **named volume**, which the agent owns as a
PVC and a job mounts by name with `spec.volumes`. The job-author view is [Volumes: Keeping Data
Between Runs](../user-guide/writing-jobs/volumes.md); the host-agent equivalent is [Named
volumes](agents.md#named-volumes). This section is the Kubernetes specifics.

A volume is declared on the controller with a `kind: AgentVolume` resource (`spec.mode`,
`spec.size`, optional `spec.storageClassName` and `spec.agentSelector`, optional
`spec.reclaimPolicy`); the controller delivers the set that matches this agent in every heartbeat
answer, and the agent provisions a PVC for each. The agent config only needs the PVC name prefix:

```yaml
# k8s-agent-config.yaml
agentName: ci-main            # required to provision AgentVolumes
```

```yaml
# An AgentVolume (applied with `unified-cd apply -f`)
apiVersion: unified-cd/v1
kind: AgentVolume
metadata:
  name: unity-main            # a DNS label
spec:
  mode: exclusive             # ReadWriteOnce
  size: 200Gi                 # required
  storageClassName: gp3       # optional; unset means the cluster default
  agentSelector: [kubernetes] # optional; empty means every agent
  reclaimPolicy: Retain       # Retain (default) or Delete
```

A `volumes:` key in the k8s-agent config is refused at startup with
`k8s agent config: "volumes" is no longer supported; declare volumes on the controller with kind: AgentVolume (see docs/operator-manual/migrations/2026-11-18-controller-declared-volumes.md)`.

**`agentName`.** The PVCs are named `<agentName>.<volume>` (`ci-main.unity-main`). It is a separate
field, not the agent ID, because the enrolled ID is `k8s:<cluster>:<namespace>:<pod UID>`: it
contains colons a claim name cannot, and it changes on every restart, so a prefix derived from it
would provision a fresh, empty PVC on each restart and leave the last one behind. Replicas of one
Deployment share a config and so share one set of PVCs. Two k8s-agents in one namespace need two
different `agentName`s. **Never change `agentName` while the volumes hold data**: the new name
provisions new, empty PVCs and leaves the old ones behind, still holding your data and still
costing money.

**Names and collisions.** An `AgentVolume` name and `agentName` are both DNS labels (lower-case
letters, digits and `-`, at most 63 characters each, no `.`). The `.` between them in
`<agentName>.<volume>` is what keeps two different pairs from sharing a claim: agent `a-b` with
volume `c` and agent `a` with volume `b-c` get `a-b.c` and `a.b-c`. The longest possible claim is
127 characters, within the 253 a PVC name allows. An `agentName` that is not a DNS label makes
every volume not ready with `invalid: agentName "<name>" is not usable in a PVC name: ...`.

**Claims from before 0.17.** Earlier versions named the PVC `<agentName>-<volume>`. The agent
never adopts, patches, resizes or deletes such a claim: it creates the new `<agentName>.<volume>`
empty and leaves the old one alone, even one with `reclaimPolicy: Delete`. To keep the data, copy
it over and then delete the old claim yourself; see
[Kubernetes volume PVC names](migrations/2026-11-20-k8s-volume-pvc-names.md).

**PVC lifecycle.**

- When the controller delivers a volume, the agent creates a missing PVC with the volume's `size`,
  the access mode implied by `mode`, and the `storageClassName` **only if you set one**; left unset,
  the PVC requests the cluster's default StorageClass rather than the empty class that means "no
  StorageClass". It labels the PVC `unified-cd/volume-owner=<agentName>` and records the reclaim
  policy in the annotation `unified-cd/reclaim-policy`. A create that fails (quota, RBAC) is
  reported as `create PVC: <error>` and retried on the next heartbeat; the other volumes are
  unaffected.
- An **existing** PVC with that name is used as it is and never recreated. If its size, access mode
  or storage class differs from the `AgentVolume` the agent logs a warning and leaves the PVC alone:
  it never resizes one. Expand it through your StorageClass, or delete and recreate it yourself.
  Only a PVC that carries the owner label (one this agent, or an earlier agent of the same
  `agentName`, created) is ever reclaimed; a PVC you created yourself is used but never deleted.
- A volume that leaves the set (its `AgentVolume` is deleted, or its `agentSelector` stops matching
  this agent) stops being advertised at once, even while a run holds it; the run finishes normally.
  With `reclaimPolicy: Retain` (the default) the PVC stays, logged once as left behind: removing a
  resource must not destroy tens of gigabytes. With **`reclaimPolicy: Delete` the agent deletes the
  PVC**, and only when all of these hold:
  - the PVC is named `<agentName>.<volume>` and carries the owner label and the `Delete` annotation;
  - the volume has been absent from the delivered set for **10 minutes** without interruption. The
    first agent to see it missing stamps the annotation `unified-cd/left-desired-at` (and logs
    `volume left the set; reclaim scheduled after 10m0s`); any replica that is still delivered the
    volume removes the annotation on its next heartbeat, which restarts the clock, so replicas
    sharing an `agentName` whose sets briefly disagree do not delete it;
  - no live Pod holds it, judged from the Pod list (by the Pods' volume labels and their PVC
    volumes) that the agent reads under its volume lock at the start of that heartbeat's apply;
  - the PVC's lock annotations (`unified-cd/volume-held-by`, `unified-cd/volume-held-at`) name no
    holder stamped within the lock grace (two minutes), which covers a run on another replica that
    has taken the lock but not created its Pod yet.

  The delete is conditional on the PVC's `resourceVersion` from that same read, so a lock taken or
  an annotation cleared in the meantime cancels it until the next heartbeat. The decision survives
  an agent restart: the policy and the clock are read back from the annotations, not kept in
  memory. A failed delete is reported as `reclaim: <error>` and retried. **This destroys the
  data.** A volume that returns to the set before the PVC is deleted is never deleted. The grace
  does not help with a change that lasts longer than 10 minutes: moving an `AgentVolume` between
  AppSources, deleting and re-applying it later, restoring the controller database to a state
  without it, or an `agentSelector`/label edit (see
  [Named-Volume Hygiene](operations.md#named-volume-hygiene)).
- An existing PVC that is being deleted (it has a deletion timestamp, for example while a Pod
  still mounts it) is not offered; the volume is reported not ready with
  `create PVC: <claim> is being deleted` and the agent creates a fresh PVC once it is gone.
- A `mode` change is applied only while no Pod holds the volume; until then the volume is not
  offered (status `waiting for runs holding it to finish before switching to <mode>`). The existing
  PVC's access mode is not changed (a warning says so): recreate the PVC if the new mode needs a
  different one.
- A heartbeat that fails, answers `204` (a controller too old to deliver AgentVolumes) or carries no
  volume set never removes, changes or deletes anything: the agent keeps its last known set, and
  after a restart it offers no volumes until the first answer arrives.
- **Free space.** The agent measures each volume's filesystem from inside the claim pod, before the
  run and again after it, and the controller exports it as
  `unifiedcd_agent_volume_filesystem_free_bytes{agent_name,volume}`, with the space in use (total minus
  free) as `unifiedcd_agent_volume_used_bytes{agent_name,volume}`. An idle volume is not measured,
  so its figure ages (see `unifiedcd_agent_volume_measured_timestamp_seconds`), and a restarted agent
  has no figures until a run next mounts each volume. Replicas sharing one config report the same PVC
  under different `agent` IDs: aggregate free space with `min by (agent_name, volume)` and used
  space with `max by (agent_name, volume)`; as with `min`, check the measured timestamp before
  acting on a stale replica's reading. See [Watching agent disk
  headroom](operations.md#watching-agent-disk-headroom).
- **Low free space holds runs back.** The same readings feed `minFreeDisk` (default `1%`): a volume
  below it is withheld from the claim and the runs that mount it stay `Queued`. It has a
  10-minute staleness escape and a restart clears it; see [Disk limits and
  headroom](#disk-limits-and-headroom).

**Exclusion across replicas.** `mode: exclusive` is not left to the `ReadWriteOnce` access mode,
which is a *node*-level constraint and says nothing about two Pods on one node. Instead the agent
takes a lock on the PVC itself: a run writes its ID to the PVC's `unified-cd/volume-held-by`
annotation before its Pod is created and clears it when the Pod has been deleted. Occupancy is read
from the live Pods that mount each PVC, so it is correct across replicas and across an agent
restart. A run that finds its volume held waits, holding its concurrency slot, with
`waiting for volumes [[...]], which another run is using` in its log.

> **A crashed holder blocks its exclusive volume for up to about three minutes.** A lock whose run
> has no live Pod is taken over only after the two-minute grace that protects a lock whose Pod is
> still being created, plus the Pod garbage-collection cadence. It clears itself. See [A volume
> stays held after its run
> crashed](../troubleshooting/steps-and-execution.md#a-volume-stays-held-after-its-run-crashed).

**`mode: shared`** requests `ReadWriteMany`, which binds only on a StorageClass that supports RWX.
In practice that means a network filesystem (NFS, CephFS, EFS, Azure Files, Longhorn), which is slow
for many-small-file workloads such as a Go module cache or a Unity `Library/`. Where RWX is not
available, or is too slow, declare several `exclusive` volumes instead and let jobs list them as
candidates (`name: [go-cache-1, go-cache-2, go-cache-3]` with `as:`): the agent picks a free one
and you get the same parallelism without RWX. A `shared` volume cannot be mounted at the workspace
root. If RWX is unavailable the PVC stays `Pending` and a run fails after `podStartTimeout`; see
[A shared volume never binds](../troubleshooting/steps-and-execution.md#a-shared-volume-never-binds-rwx-unavailable).

**A freshly provisioned PVC is usually root-owned**, so a container that runs as a non-root user
cannot write to it. Give the job's Pod a `securityContext.fsGroup` that matches the container's
group, in its `podTemplate`:

```yaml
podTemplate:
  spec:
    securityContext:
      fsGroup: 1000
    containers:
      - name: job
        image: my-builder:latest
        securityContext:
          runAsUser: 1000
```

This `securityContext` uses only honoured fields, so the job is not pinned: a standard agent that
advertises `securitycontext` applies the same group to its volume and can run it too. Whether
Kubernetes regroups a PVC at all depends on the storage driver's `fsGroupPolicy`: `File` always,
`ReadWriteOnceWithFSType` only when the volume has a filesystem type, `None` never. In-tree
`hostPath` and the `local-path` provisioner never regroup. On such a cluster `fsGroup` has no
effect on the volume and the permission error persists; that is a storage configuration matter,
not a unified-cd one. For a very large volume add `fsGroupChangePolicy: OnRootMismatch` so the
group is not rewritten on every run. A `securityContext` that also sets a pinned field (see the
`securityContext` item above) keeps the job on a Kubernetes agent. `fsGroup` and `runAsUser` are allowed by the
[Job Pod field policy](#job-pod-field-policy) with no opt-in.

**Mounting.** A volume is mounted at its `mountPath` in **every** container of the Pod, including
the `unified-artifact` sidecar, so artifact and cache paths inside a volume work and an archive of
an ancestor path excludes the volume (see [Artifacts and Cache](#artifacts-and-cache)). A scoped
(`runsIn.image`) step runs in its own container that mounts none. `podTemplate.reuse: true` cannot
be combined with `spec.volumes`: a pooled Pod keeps the volumes it was created with, and apply
rejects the combination.

**Creating the Pod is bounded.** For a volume-bearing run the agent gives each Pod create at most a
quarter of the two-minute lock grace (30 seconds). A create that times out, or that finds the
previous attempt's Pod still terminating, releases the run's locks and is retried; after **five**
consecutive failed attempts the run fails with `k8s: creating the run's pod did not complete in 5
consecutive attempts, with no wait for a busy volume between them; giving up. Last attempt: ...`. A
wait for a busy volume between two failures starts the count over, so a run that queued for hours
behind another is not failed for scattered, unrelated timeouts. Each retry is logged on the run as `creating the run's pod did
not complete (attempt N of 5: ...); its volume locks were released and it will try again`. A cluster
that is merely slow costs a run time; one that never answers does not hold the run and its slot
forever.

**Roll the Role before the image.** With AgentVolumes delivered, the agent reads, lists, creates,
patches and updates PVCs on every heartbeat and when it takes a lock, and deletes the PVC of a
`reclaimPolicy: Delete` volume. The Role needs `get`, `list`, `create`, `update`, `patch` and
`delete` on `persistentvolumeclaims`; an older Role without `patch` makes the agent report each
volume `create PVC: annotate ... with reclaim policy: ... forbidden`. See [RBAC
example](#rbac-example).

A run still waiting for its volumes when the agent starts draining is failed with `k8s: run
abandoned: the agent is draining and the run was still waiting for its volumes ...` instead of
holding up the drain.

---

## Disk limits and headroom

Two independent settings keep a Kubernetes agent from running out of disk. Neither is a quota: one
protects the cluster's nodes from a single run, the other protects your volumes from being filled
by runs that are admitted too late.

### Capping the workspace: `workspaceSizeLimit`

A run's workspace is an `emptyDir`, which lives on the node's disk and is not limited by default. A
run that writes without bound fills the node and the kubelet starts evicting unrelated pods. Set
`workspaceSizeLimit` (a Kubernetes quantity) to prevent that:

```yaml
# k8s-agent-config.yaml
workspaceSizeLimit: 20Gi          # global default; omit to leave the workspace uncapped (the default)
```

```yaml
# a PodTemplate applied to the controller
apiVersion: unified-cd/v1
kind: PodTemplate
metadata:
  name: unity
spec:
  workspaceSizeLimit: 80Gi        # overrides the global value for this template
  template:
    containers:
      - name: job
        image: my-unity-builder:latest
```

(or `UNIFIED_K8S_WORKSPACE_SIZE_LIMIT` for the global value; the per-template key is
`spec.workspaceSizeLimit` of the PodTemplate. The agent config loader ignores unknown keys, so
check the spelling: a misspelled key leaves the workspace uncapped without any error. A template
that sets `workspaceSizeLimit` runs only on Kubernetes agents.)

When it applies, the agent sets `sizeLimit` on the `workspace` `emptyDir` **and** an
`ephemeral-storage` **request** of the same size on the `job` container. The request makes the
scheduler place the pod only on a node with that much ephemeral storage free; the `sizeLimit` makes
the kubelet evict the pod if the workspace grows past it. No `ephemeral-storage` *limit* is added,
because a container limit also counts logs and the container's writable layer and would kill runs
for reasons the operator did not choose. The limit is applied only when the workspace is an
`emptyDir` (not when a named volume replaces it) and when nothing in the pod template already sets
an `ephemeral-storage` request or limit, on any container or init container, or a `sizeLimit` on
the workspace: what you wrote in the template always wins. Scope pods (`runsIn.image` steps) get the
global value, and each one reserves the full global `workspaceSizeLimit` as its own
`ephemeral-storage` request, so a run with N `runsIn.image` scopes reserves (N+1) times the limit
across its pods. Pooled pods (`podTemplate.reuse`) are keyed by their resolved limit, so changing the
limit gives new runs new pods rather than reusing one created with the old cap.

**It is unset by default** because a limit that is too small kills legitimate runs, and the right
number depends on the largest job you run. While it is unset the agent logs at startup that "a run
can fill the node's ephemeral storage". Start from the largest workspace your jobs produce plus
margin, and watch for evictions (below).

When a run's pod is evicted, the run fails with the kubelet's own message first, then the hint:

```
k8s: pod <pod name> was evicted: Usage of EmptyDir volume "workspace" exceeds the limit "20Gi".
The workspace emptyDir is limited to 20Gi by the agent workspaceSizeLimit; use a larger PodTemplate (spec.workspaceSizeLimit on kind: PodTemplate), or keep large data in a named volume (spec.volumes).
(exec error: ...)
```

The hint appears only when a limit is configured and the kubelet message mentions `emptyDir` or ephemeral storage. See [Kubernetes run fails: pod was
evicted](../troubleshooting/artifacts-and-storage.md#kubernetes-run-fails-pod-was-evicted-usage-of-emptydir-volume-workspace-exceeds-the-limit).
To look for evictions on the cluster:

```bash
kubectl -n ci get pods --field-selector=status.phase=Failed
kubectl -n ci get events --field-selector reason=Evicted
```

### Gating claims on volume headroom: `minFreeDisk`

`minFreeDisk` (`1%` by default; also `"10Gi"`, a byte count, or `0` / `"off"`; env
`UNIFIED_K8S_MIN_FREE_DISK`) applies to the agent's [named volumes](#named-volumes). A volume whose
free space is below the threshold is withheld from the claim: runs that mount it stay `Queued`
(for another agent, or until space is freed) and other runs are unaffected. A volume that is not
being gated does not block anything, and there is no workspace gate on this agent, because the
workspace is an `emptyDir` governed by `workspaceSizeLimit` instead. A malformed value fails
startup. The Kubernetes agent's config loader ignores unknown keys, so spell the key exactly:
`minFreeDisk`.

A Kubernetes agent can measure a volume only from inside a pod that has the PVC mounted, so a
volume is measured only by a run that mounts it (before the run starts and again after it ends).
That shapes the gate:

- **A volume that was never measured is not gated.** A new or freshly restarted agent has no
  readings; the first run that mounts the volume goes through and measures it.
- **A reading older than 10 minutes no longer gates.** Nothing measures an idle volume, so a gated
  volume would otherwise stay gated forever even after you free space. Ten minutes after the last
  reading, **runs are let through until one of them measures the volume again**: there is no
  single probe, so a shared volume, or an agent running several runs at once, can start more than
  one in that window. A run's pre-run measurement either clears the gate or, if the volume is still
  low, re-arms it, and the run's own log then carries a warning such as
  `volume go-cache has 3.1GiB free (0.6%), below minFreeDisk 1%; this run may fail for lack of
  space`. The window is fixed; it is not configurable.
- **A restart clears the readings**, and with them the gate. Restarting the agent (`kubectl rollout
  restart deployment/unified-cd-k8s-agent`) is the way to lift a gate immediately after freeing
  space. The metric `unifiedcd_agent_volume_claim_blocked` reads `0` once a reading is more than 10
  minutes old, consistent with the claim decision.
- **Each replica keeps its own readings.** Replicas share one set of PVCs but not one cache, so one
  replica may be gating a volume while another, which measured it earlier or later, is not.
  Aggregate `volume_claim_blocked` with `max by (agent_name, volume)`.
- **A threshold that is not smaller than the volume** (an absolute `minFreeDisk` of `100Gi` on a
  `50Gi` PVC) can never be met, so that volume is not gated and the agent logs a WARN once.

The log lines are `volume below minFreeDisk, not claiming runs that mount it` when a volume enters
the gate and `volume no longer below minFreeDisk (or its reading is too old to trust), claiming
runs that mount it again` when it leaves. See [Run stays Queued: the volume it mounts is below
`minFreeDisk`](../troubleshooting/runs-and-scheduling.md#run-stays-queued-the-volume-it-mounts-is-below-minfreedisk)
and [Operations: Choosing a threshold](operations.md#choosing-a-threshold).

---

## Step execution mechanism

The k8s-agent follows these steps:

1. Create the Pod: prepend the `ucd-shim` init container (see below),
   unconditionally inject the `["/.ucd/ucd-sh", "pause"]` keep-alive into
   the primary `job` container, discarding any `command`/`args` a
   `podTemplate` set on it
2. Send each step into the Pod via the equivalent of `kubectl exec`, running
   `/.ucd/ucd-sh -c <script>` by default (or the step's effective `shell:`
   argv — see [Job Reference: Shell (`shell:`)](../user-guide/writing-jobs/steps.md#shell-shell))
3. Report results and logs to the master in real time
4. After all steps complete, delete the Pod (or return to pool if `reuse: true`)

Use `container:` to switch the execution container per step. When omitted, the first container (`job`) is used.

**`bash -lc` is gone as the hardcoded exec wrapper.** Every earlier version
of this agent exec'd steps with `bash -lc "<script>"`, which meant every
`podImage`/`podTemplate` container needed a working `bash` — a requirement
the DSL never stated and this doc's own `golang:1.24-alpine`/`alpine`
examples silently violated. Steps now exec via the injected `ucd-sh` shim by
default (`/.ucd/ucd-sh -c "<script>"`), which requires **no shell binary in
the image** — bash-less/sh-less images with coreutils (`alpine`,
busybox-based) are valid `job`/sidecar images. Exec-time environment variables are applied through the same shim (`/.ucd/ucd-sh env K=V... -- <command>`), not the image's `env` binary, so a truly empty image (`scratch`, distroless-static) can run steps with the default shell. A job that relies on real bash
semantics (login-shell profile sourcing, `wait -n`, `PIPESTATUS`, signal
traps, ...) opts back in explicitly with `spec.shell: [bash, -lc]` or a
step-level override — see the [interpreter constraints
table](../user-guide/writing-jobs/steps.md#the-default-the-ucd-sh-shim) for exactly what the default
shim does and doesn't support.

### `/.ucd` shim injection

Every Pod this agent builds — job Pods, scope Pods (from a `uses:`-level
`runsIn.image`), and pool-reused Pods — gets:

- An `emptyDir` volume named `ucd-tools`, mounted at `/.ucd` on **every**
  container in the pod (the primary `job` container and every
  `podTemplate`/`override` sidecar — a sidecar is itself a `container:` exec
  target and needs the shim too).
- A **prepended** init container, `ucd-shim`, running the agent's
  `shimImage` (config field `shimImage`, default the k8s-agent's own image,
  which ships `/ucd-sh` at its root) with `command: ["/ucd-sh", "--install",
  "/.ucd/ucd-sh"]` — it self-copies onto the shared volume before any other
  container starts. This is the Tekton/Argo emissary init-container pattern:
  a Pod has no host filesystem to bind-mount the shim from, unlike the
  standard agent's claim pod (which bind-mounts its own tools directory
  read-only).
- If the `podTemplate`/`override` already declares `initContainers:`,
  `ucd-shim` is **prepended** ahead of them — the shim must be on disk
  before any user init container (or any regular container) that might also
  need it.
- Step directories: every step command runs detached and writes its raw stdout, stderr and exit
  code under `/.ucd/steps/<execKey>/`. The key ends in a random per-attempt nonce that the agent
  journals before it starts the step, so no process in the Pod can predict (and pre-create) the
  directory of a later step. `/.ucd/steps` is created world-writable with the sticky
  bit so a step running as any user can create its own directory, which is mode `0700` (other
  users in the Pod cannot read it). The `ucd-shim` init container creates `/.ucd/steps` itself
  (owned by the init container's user, normally root), so no step's user owns it; if that fails the
  first step creates it, and `/.ucd` is left world-writable (the installer logs it). After that, when the init container runs as root (the default), it makes
  `/.ucd` itself root-owned and mode `0755`, so no other user can add, rename or remove anything
  directly in `/.ucd`: a non-root job cannot replace `/.ucd/ucd-sh` or swap `/.ucd/steps` for
  another directory. This holds only against non-root jobs: a job running as uid 0, or with
  `CAP_DAC_OVERRIDE`, `CAP_FOWNER` or `CAP_CHOWN`, can still replace `/.ucd/ucd-sh` or swap `/.ucd/steps`, and in
  a pooled Pod a replaced shim carries over into later runs. If the init container does not run as root (a pod-level `runAsUser`, for
  instance), or the change fails, `ucd-sh --install` logs one line and `/.ucd` stays world-writable
  as in v0.29.1; the Pod works either way. The shim refuses to start a step whose (nonce-named) directory already
  exists (shim exit code 4; only a takeover's resume, which expects the directory, attaches to it,
  and only if it is owned by the exec user with mode `0700`, else exit 5 and the step fails), and
  refuses a symlink at `/.ucd/steps`. The nonce name is unguessable before the step starts. Afterwards any container of the Pod can
  learn it by listing `/.ucd/steps` (which is world-readable), and processes that share the PID
  namespace can also read it from `/proc/<pid>/cmdline` (the same container, or the whole Pod
  with `shareProcessNamespace`), so the ownership check, not the name, guards an existing
  directory; the guards do not rely on the name being secret. That check stops other users only: a process running as the
  step's exec user, or as root, that can see the exec's command line can still pre-create a
  directory that passes it (the shared trust domain above). All containers of a claim Pod still share one trust domain:
  a process running as the same user (or root) in a container of the Pod can read and alter the
  files of the step that is running, and the user that owns `/.ucd/steps` (when the init container
  could not create it) can rename any step directory in it. `/.ucd` itself is root-owned `0755`
  when the init container ran as root, which excludes a swap of `/.ucd/steps` or a replacement
  of `ucd-sh` by a non-root job (a job running as uid 0, or with `CAP_DAC_OVERRIDE`,
  `CAP_FOWNER` or `CAP_CHOWN`, is not excluded); when it did not (see above) `/.ucd` is world-writable, and a swap of
  `/.ucd/steps` after the shim's checks is not excluded. A Pod created by v0.29.1 keeps its
  world-writable `/.ucd` for its lifetime. The files hold the **raw, unmasked** output (masking happens in
  the agent before logs are sent) and live on the Pod's `ucd-tools` `emptyDir` until the run ends.
  A per-run Pod is deleted at the end of the run and takes them with it. A pooled Pod
  (`podTemplate.reuse`) outlives the run, so the agent removes everything under `/.ucd/steps`
  (in the first step's container) before returning the Pod to the idle pool; if that fails (an
  exec error, or an entry it is not allowed to remove because a step ran as another user), the Pod
  is deleted instead of being pooled, and the agent logs `could not remove the run's step
  directories from a pooled Pod; deleting it instead of returning it to the pool`.
  **Sizing:** every step's full output stays on node ephemeral storage for the whole run, in an
  `emptyDir` that has no `sizeLimit` and is not covered by `workspaceSizeLimit`. A run whose
  steps write a lot of output (verbose builds, large test logs) needs that much node ephemeral
  storage on top of its workspace; if you set `ephemeral-storage` requests in the pod template,
  include the expected step output. A node that runs out evicts the Pod.
  Scope Pods have their own `/.ucd`. See [Durable runs and Spot nodes](#durable-runs-and-spot-nodes).
- `shimImage` is configurable for air-gapped registries that mirror the
  k8s-agent image under a different name/tag, **and to pin the shim** — see
  below.

#### Shim image: pin it in production

The `shimImage` default is the k8s-agent's *own* image, at the tag that matches
the agent's version: a `v0.7.0` agent defaults to
`ghcr.io/eirueimi/unified-cd-k8s-agent:v0.7.0`, so a released agent injects the
shim published with its own release by construction. An agent built any other
way (`make`, a plain `go build`; it reports `dev` or a `git describe` string)
defaults to `:latest`. The default is deliberately **not** digest-pinned: it
names this binary's own image, so a digest written into the source could only
ever be the previous release's, which would hard-code the version skew the
lockstep rule in [operations.md](operations.md) forbids. See the
`defaultShimImage` comment in `internal/k8sagent/config.go` for the full
reasoning.

The same rule now sets **every** unified-cd default image: `podImage` (the
runner) and `sidecarImage` default to a tag derived from the agent's version
too, and this section's guidance applies to all three. The one default that is
still a digest is the host agent's `pauseImage` (busybox); see [Default images
and the pause image digest](operations.md#default-images-and-the-pause-image-digest).

A tag is mutable, so the shipped defaults carry two risks an operator should
close explicitly:

1. **Mutable-tag exposure.** Whoever can write to the registry repository can
   move a tag. For `shimImage` that is fleet-wide code execution: the
   `ucd-shim` init container installs the `ucd-sh` binary that every
   subsequent step execs. For `sidecarImage` it is a credential-exfiltration
   path (see [Sidecar image](#sidecar-image)); for `podImage`, code execution
   in the primary container of every job that declares no container of its own.
2. **Version skew on a locally built agent.** `:latest` tracks the newest
   *published release*, not the agent you are running, so an agent built from a
   commit ahead of the last release injects an older shim, contrary to the
   lockstep requirement in [operations.md](operations.md). A released agent
   does not have this problem. Concretely, the agent applies step environment variables through the shim's `env` mode (`ucd-sh env K=V... -- <command>`); a shim from a release older than that mode rejects it with the usage error (exit 2), failing every step. Keep `shimImage` at the agent's own release.

Both are closed by setting the field to the exact image you deployed, by
digest:

```yaml
# k8s-agent-config.yaml
shimImage: ghcr.io/eirueimi/unified-cd-k8s-agent@sha256:<digest of your agent image>
sidecarImage: ghcr.io/eirueimi/unified-cd-artifact-sidecar@sha256:<digest of the sidecar of the same release>
podImage: ghcr.io/eirueimi/unified-cd-runner@sha256:<digest of the runner of the same release>
```

Resolve each digest with:

```bash
docker buildx imagetools inspect ghcr.io/eirueimi/unified-cd-k8s-agent:<your tag>
docker buildx imagetools inspect ghcr.io/eirueimi/unified-cd-artifact-sidecar:<your tag>
docker buildx imagetools inspect ghcr.io/eirueimi/unified-cd-runner:<your tag>
```

Use the **top-level `Digest:`** of the multi-arch index, not one of the
per-platform digests under `Manifests:`. For the shim this is by construction
the lockstep-correct value, since it is the same image the agent itself runs.

A digest you set no longer follows the agent: **update all three whenever you
upgrade the agent**, or you will be running a shim, sidecar or runner from the
old release. The sidecar is the one that breaks visibly, because it speaks a
binary exec protocol to the agent (see [Sidecar image](#sidecar-image)). The
[migration note](migrations/2026-10-22-version-derived-default-images.md) lists
who is affected and what else changes with these defaults.

`/.ucd` is therefore a **reserved path**: a `podTemplate` that mounts
something else there is user error and fails loudly (an exec into that
container looks for `/.ucd/ucd-sh` and won't find it) the first time a step
runs.

### Keep-alive: `ucd-sh pause`

The primary `job` container's keep-alive is **unconditionally injected**,
discarding any `command`/`args` the container has set — a `podTemplate`
that sets `command`/`args` on the container named `job` has that command
silently overridden by the keep-alive on both backends; put the actual
workload in `steps:` instead. (Sidecar containers are unaffected: a
sidecar with no `command`/`args` still runs its own image entrypoint, and a
sidecar's own service command, e.g. `mysqld`, is never clobbered — only the
primary `job` container is forced.) The keep-alive argv itself
changed from `["sleep", "infinity"]` to `["/.ucd/ucd-sh", "pause"]`. This
applies uniformly, including the **bare `podImage` fallback** (no
`podTemplate` at all): that path routes through the same injection logic as
a `podTemplate`-defined `job` container, so it also gets the shim
keep-alive rather than being left uninjected. `ucd-sh pause` blocks until
SIGTERM/SIGINT, reaps zombie children while running as PID 1, and needs no
`sleep` binary in the image — the `scratch`/distroless keep-alive case that
`sleep infinity` could never satisfy.

The zombie reaping also matters for [durable runs](#durable-runs-and-spot-nodes): the step
supervisor is a child of the container's PID 1, and a supervisor that was killed is only seen as
dead once PID 1 has reaped it.

### podTemplate container validation

`BuildPod` validates every `podTemplate` container before the Pod is sent
to the API server — matching validation the standard agent's claim pod
also performs (see [Job Reference: podTemplate container parity
notes](../user-guide/writing-jobs/isolation-and-containers.md#podtemplate-container-parity-notes-host-and-k8s)):

- **Every container must have a `name`.** An empty/missing `name` is a
  hard error at pod-build time (`podTemplate container at index N has no
  name`) rather than being sent to the API server and rejected late.
- **An `env` entry's `value` must be a string.** An unquoted number or
  boolean (`value: 8080`) fails Pod-spec decoding; quote it
  (`value: "8080"`).

### Job Pod field policy

A job's `podTemplate` can name any Kubernetes Pod field, and anyone with `job.configure` (every
`developer`, and anyone granted it on any folder) can write a job; folder permissions do not confine
what a job's Pod reaches. So the k8s-agent filters what **job-supplied** Pod content may reach
the Kubernetes API server. By default it refuses, when it claims the run, a job whose own
`podTemplate` reaches a ServiceAccount, the node, a Kubernetes Secret, a PersistentVolumeClaim, or
a field the agent has not classified. Each category comes back through an explicit opt-in in the
agent config (`jobPodPolicy`, below).

**What is checked, and what is not.**

| Source | Checked? |
|---|---|
| `podTemplate.spec` (inline), including containers and volumes merged in from `uses:` templates | Yes, the whole decoded PodSpec |
| `podTemplate.override.containers` / `.volumes` | Yes, each patch container and volume |
| An override container's `volumeMounts` / `volumeDevices` that mount a volume of the **named PodTemplate** | Yes: the template volume is checked as if the job had declared it, so a job cannot add a container that mounts the operator's `hostPath` or `secret` volume |
| Controller-declared PodTemplates (`kind: PodTemplate`) | **Not by `jobPodPolicy`.** They are checked by [`podTemplatePolicy`](#pod-template-policy) instead, before the job's own content |
| `podTemplate.name` alone, `reuse`, `cleanWorkspace`, `spec.volumes` (named volumes), `runsIn.image` | No: none of them lets a job write a Pod field |
| `podTemplate.workspace.mountPath` set by the **job**, and an absolute `mountPath` of a `spec.volumes` entry | Yes, by [the mount path rule](#job-chosen-mount-paths): these paths are mounted into every container, the artifact sidecar included |

The check runs once, right after the claim, before the pool, any volume lock and `BuildPod`. A
refused run therefore creates no Pod, takes no lock and cannot be served from an idle pooled Pod.
Moving the content into a PodTemplate is an alternative to opting in, but it is then checked by `podTemplatePolicy`, which you configure separately.

**What is denied by default.** Everything not listed as allowed is denied, and a PodSpec field or
volume type added by a later Kubernetes library bump is denied until the agent classifies it.

| Pod-level field | Default | Setting that allows it |
|---|---|---|
| `containers`, `initContainers`, `volumes`, `securityContext`, `restartPolicy`, `terminationGracePeriodSeconds`, `activeDeadlineSeconds`, `nodeSelector`, `affinity`, `tolerations`, `topologySpreadConstraints`, `hostname`, `subdomain`, `setHostnameAsFQDN`, `enableServiceLinks`, `os`, `hostUsers`, `resources` | allowed (nested content is checked) | none needed |
| `serviceAccountName`, `serviceAccount` | denied | `allowServiceAccounts: [<name>]` |
| `automountServiceAccountToken: true` | denied unless the Pod's effective account is allowed (`false` is always allowed) | `allowServiceAccounts: [<effective account>]` |
| `nodeName` | denied | `allowNodeName: true` |
| `hostNetwork`, `hostPID`, `hostIPC` set to `true` | denied | `allowHostAccess: true` |
| `imagePullSecrets` | denied | `allowImagePullSecrets: [<name>]` |
| `shareProcessNamespace`, `runtimeClassName`, `priorityClassName`, `priority`, `preemptionPolicy`, `schedulerName`, `readinessGates`, `overhead`, `schedulingGates`, `resourceClaims`, `hostnameOverride`, `schedulingGroup`, `hostAliases`, `dnsPolicy`, `dnsConfig` | denied | `allowPodSpecFields: [<field>]` |
| `ephemeralContainers` | denied; the API server rejects it on Pod create anyway | nothing |

| Container rule (`containers`, `initContainers`, override containers) | Default | Setting that allows it |
|---|---|---|
| `ports[].hostPort`, `ports[].hostIP` | denied | `allowHostAccess: true` |
| `livenessProbe` / `readinessProbe` / `startupProbe` / `lifecycle` hook `httpGet.host` or `tcpSocket.host` | denied | `allowHostAccess: true` |
| `env[].valueFrom.secretKeyRef`, `envFrom[].secretRef` | denied | `allowSecrets: [<name>]` |
| `configMapKeyRef`, `fieldRef`, `resourceFieldRef`, `fileKeyRef`, `configMapRef` | allowed | none needed |
| Mounting `sidecar-store-credential-token` | denied | nothing (see below) |

| Volume type | Default | Setting that allows it |
|---|---|---|
| `emptyDir`, `configMap`, `downwardAPI`, `image`, `projected` (its `configMap`, `downwardAPI`, `clusterTrustBundle` sources) | allowed | none needed |
| `projected` `secret` source, `secret` volume | denied | `allowSecrets: [<name>]` |
| `projected` `serviceAccountToken` / `podCertificate` source | denied unless the Pod's effective account is allowed | `allowServiceAccounts: [<effective account>]` |
| `persistentVolumeClaim` | denied | `allowPersistentVolumeClaims: [<claim>]` |
| `hostPath` | denied | `allowHostAccess: true` |
| `ephemeral`, `csi`, `nfs`, `iscsi`, `fc`, `rbd`, `cephfs`, `glusterfs`, `flexVolume`, `gitRepo`, `cinder`, `flocker`, `azureFile`, `azureDisk`, `awsElasticBlockStore`, `gcePersistentDisk`, `vsphereVolume`, `quobyte`, `photonPersistentDisk`, `portworxVolume`, `scaleIO`, `storageos` | denied | `allowVolumeTypes: [<type>]` |

| Security context (Pod level and container level) | Default | Setting that allows it |
|---|---|---|
| `runAsUser` (including `0`), `runAsGroup`, `runAsNonRoot`, `readOnlyRootFilesystem`, `allowPrivilegeEscalation`, `supplementalGroups`, `supplementalGroupsPolicy`, `fsGroup`, `fsGroupChangePolicy`, `seLinuxChangePolicy`, `capabilities.drop` | allowed | none needed |
| `privileged: true` | denied | `allowPrivileged: true` |
| `capabilities.add` outside the `baseline` set (`AUDIT_WRITE`, `CHOWN`, `DAC_OVERRIDE`, `FOWNER`, `FSETID`, `KILL`, `MKNOD`, `NET_BIND_SERVICE`, `SETFCAP`, `SETGID`, `SETPCAP`, `SETUID`, `SYS_CHROOT`) | denied | `allowPrivileged: true` |
| `procMount` other than `Default`; `seLinuxOptions` with `user`/`role` or a `type` outside the `baseline` set; `sysctls` outside the safe set; `windowsOptions.hostProcess: true` | denied | `allowPrivileged: true` |
| `seccompProfile.type` or `appArmorProfile.type` of `Unconfined` (`RuntimeDefault` and `Localhost` are allowed) | denied | `allowUnconfinedProfiles: true` |

The default policy is meant to be a subset of Pod Security `baseline` for job content, plus the
unified-cd categories `baseline` does not cover (ServiceAccounts, Secrets, image pull Secrets,
PVCs, `nodeName`, the field allowlists). It does not go beyond `baseline` on container hardening:
`allowPrivilegeEscalation: true` and `runAsUser: 0` pass. Set the `restricted` level on the
namespace if you want those refused. The agent does not inject a default container
`securityContext` (`allowPrivilegeEscalation: false`, `seccompProfile: RuntimeDefault`) either:
`baseline` permits both settings as they are, and forcing `allowPrivilegeEscalation: false` would
break jobs whose images use `sudo` or setuid binaries. Jobs that want the hardening can set it in
their own `podTemplate` containers, and operators can put it in PodTemplates.

**The effective ServiceAccount.** For an inline spec it is `serviceAccountName`, else
`serviceAccount`, else `default`. For an override it is the **named PodTemplate's** account, because a
patch carries only containers and volumes. `allowServiceAccounts: [deployer]` therefore lets a job
project a token only into a Pod that really runs as `deployer`.

**Configuration.** A new top-level block in the k8s-agent config file. Every entry is optional, and
an absent block is the most restrictive policy. It is file-only: there are no environment variables
for it. See also the [configuration
reference](../reference/configuration.md#k8s-agent-config-fields).

```yaml
# k8s-agent-config.yaml
jobPodPolicy:
  # Named objects: list each name. There are no wildcards.
  allowServiceAccounts: []        # serviceAccountName / serviceAccount values a job may set; also gates
                                  # automountServiceAccountToken: true and projected serviceAccountToken /
                                  # podCertificate sources (checked against the Pod's effective account)
  allowSecrets: []                # Secrets a job may read: secretKeyRef, secretRef, secret volumes, projected
                                  # secret sources.
  allowImagePullSecrets: []       # imagePullSecrets a job may name (the kubelet pulls with the Secret; the
                                  # job cannot read it)
  allowPersistentVolumeClaims: [] # claimName values of persistentVolumeClaim volumes. A job that names
                                  # one of this agent's named-volume claims (<agentName>.<volume>) is
                                  # refused even if it is listed here.
  # Categories:
  allowHostAccess: false          # hostPath; hostNetwork / hostPID / hostIPC; hostPort / hostIP; probe and
                                  # lifecycle httpGet.host / tcpSocket.host
  allowPrivileged: false          # privileged; non-baseline capabilities.add; procMount; non-baseline
                                  # seLinuxOptions; unsafe sysctls; windowsOptions.hostProcess
  allowUnconfinedProfiles: false  # seccompProfile / appArmorProfile type Unconfined
  allowNodeName: false            # nodeName
  # Escape hatches for fields that are neither always allowed nor in a category:
  allowPodSpecFields: []          # e.g. [runtimeClassName, priorityClassName, hostAliases, dnsConfig]
  allowVolumeTypes: []            # e.g. [nfs, csi, ephemeral]
```

At startup the agent logs one line, `k8s: job pod policy`, with the effective opt-ins
(`allowed=none` when there are none).

**Startup validation.** The agent refuses to start (exit 1) on any of these, so a typo cannot
silently narrow or widen the policy. All but the first are reported as `invalid config:
jobPodPolicy: ...`:

- An unknown key under `jobPodPolicy:` (reported while loading the file, as `load config: ...:
  jobPodPolicy: ... field <key> not found`). The block is decoded strictly, although the rest of
  the config file is not.
- A name in `allowServiceAccounts`, `allowSecrets`, `allowImagePullSecrets` or
  `allowPersistentVolumeClaims` that is not a valid Kubernetes object name (a DNS-1123 subdomain).
  An entry containing `*` gets `wildcards are not supported; list each name`.
- A job whose `podTemplate` mounts one of this agent's named-volume claims (`<agentName>.<volume>`)
  directly, whether or not `allowPersistentVolumeClaims` lists it. The volumes are delivered by the
  controller, so this is checked against the live set when the run is claimed, not at startup; the
  run fails with
  `a volume of PersistentVolumeClaim "<claim>", this agent's named volume "<volume>"; jobs reach it only through spec.volumes, which holds its lock`.
- An `allowPodSpecFields` or `allowVolumeTypes` entry that is not an opt-in name:
  `"<x>" is always allowed; remove it`, `"<x>" is governed by jobPodPolicy.<key>; use that instead`,
  `"<x>" cannot be allowed: it cannot be set when a Pod is created` (`ephemeralContainers`), or
  `"<x>" is not an opt-in PodSpec field; valid entries: ...` (the message lists the valid names).

**The run error.** A refused run fails immediately. The error is the first thing in the run's own
log (the "System" entry), the run finishes `Failed`, and nothing was executed. Every violation is
listed in one message, in a fixed order, each with the setting that would allow it:

```
k8s: job pod policy: the job's podTemplate sets 4 field(s) this agent does not allow: podTemplate.spec.serviceAccountName: selects ServiceAccount "deployer" (allow with jobPodPolicy.allowServiceAccounts: ["deployer"] in the k8s-agent config); podTemplate.spec.containers[1].securityContext.privileged (container "docker"): privileged: true (allow with jobPodPolicy.allowPrivileged: true in the k8s-agent config); podTemplate.spec.containers[2].env[0].valueFrom.secretKeyRef (container "db"): reads Secret "db-password" (allow with jobPodPolicy.allowSecrets: ["db-password"] in the k8s-agent config); podTemplate.spec.volumes[0].hostPath (volume "root"): a hostPath volume ("/" on the node) (allow with jobPodPolicy.allowHostAccess: true in the k8s-agent config). Controller-declared PodTemplates are checked by podTemplatePolicy; see "Job Pod field policy" in docs/operator-manual/kubernetes-integration.md
```

A violation that nothing can allow ends with `(no k8s-agent setting allows this)` instead. The
grep-able prefix is `k8s: job pod policy:`. For the job author's view, see [Run fails immediately
on Kubernetes: "k8s: job pod
policy: ..."](../troubleshooting/steps-and-execution.md#run-fails-immediately-on-kubernetes-k8s-job-pod-policy).

**Names that can never be allowed.**

- The artifact sidecar's token volume, `sidecar-store-credential-token`, can never be mounted by a
  job container. A `volumeMounts` or `volumeDevices` entry naming it is refused whatever the policy
  says.
- `allowPersistentVolumeClaims` may not name a named-volume claim. The agent refuses to start if the
  config lists one. A named volume is reachable only through `spec.volumes`, behind its lock.

**`hostAliases`, `dnsPolicy` and `dnsConfig` are opt-in.** Name resolution is a Pod-wide setting,
so it applies to the artifact sidecar as well as to the job containers. A job that could set it
would decide where the sidecar's connections to the controller and to the object store go. Allow them only for jobs you trust, with `allowPodSpecFields: [hostAliases]`
(and so on), or put them in a PodTemplate and allow them with `podTemplatePolicy.allowPodSpecFields`.

**What the opt-in does not do.** Keeping these three fields out of a job's `podTemplate` stops a job
from using the PodSpec fields; it does not isolate the sidecar's network path from a job container.
Every container in the Pod shares one network namespace and the kubelet's single writable
`/etc/hosts`. A job container that runs as root (the `baseline` profile allows root) can edit that
`/etc/hosts` for the whole Pod, can listen on `127.0.0.1` on the port the sidecar's controller or
object-store client uses, and, because `baseline` keeps `NET_RAW`, can sniff the Pod's traffic.
The mitigations that work are:

- **Serve the controller over TLS** and point the agent at an
  `https://` URL. The shipped install reaches it over plain HTTP, so an on-Pod attacker who can
  redirect or sniff the connection sees the sidecar's token. With TLS and certificate verification
  the redirect or sniff yields nothing usable.
- **Run job containers as non-root with a read-only root filesystem** (`securityContext:
  runAsNonRoot: true`, `readOnlyRootFilesystem: true`, and `capabilities: {drop: [NET_RAW]}`) in
  your PodTemplates, so a job cannot rewrite `/etc/hosts` or sniff. This is operator policy in
  a template; neither pod policy imposes it.

Treat both as recommendations to apply, not as something the policy already guarantees.

**Job-chosen mount paths.**{ #job-chosen-mount-paths } The workspace `emptyDir` and every absolute `spec.volumes` entry are
mounted into every container of the Pod, and that includes the artifact sidecar. So the agent
refuses, whatever `jobPodPolicy` says, a run whose job-supplied `podTemplate.workspace.mountPath` or
absolute `spec.volumes[].mountPath` is not absolute, is not clean (`path.Clean` would change it), is
`/`, or is equal to, inside or above any of `/usr`, `/bin`, `/sbin`, `/lib`, `/lib32`, `/lib64`,
`/libx32`, `/etc`, `/proc`, `/sys`, `/dev`, `/run`, `/var/run`, `/.ucd`, `/usr/local/bin` or the
sidecar's credential mount directories. `/workspace` and `/home/runner/work` are fine. A relative
`spec.volumes` path resolves under the workspace and is covered by the workspace check. The check
runs on the path the agent will actually mount: a backslash is turned into `/` and the result
cleaned and, if relative, joined under the workspace before it is compared (`\usr\local\bin` is
`/usr/local/bin`), through the same helper the mount code uses. `apply` also rejects any backslash
in a `spec.volumes` or `workspace` `mountPath` (`mountPath must be a POSIX path`). A
`workspace.mountPath` in a PodTemplate is validated when the template is applied, with the same
rules. The agent also starts and execs the sidecar as
`/usr/local/bin/unified-sidecar`, by absolute path, so a mount cannot redirect a `PATH` lookup.

**The sidecar only reads and writes inside the workspace.**{ #sidecar-filesystem-confinement } A job controls symlinks in the
workspace, but the sidecar follows them in its own filesystem, where its credential mounts and
trust store live. So the sidecar opens the workspace mount (the `--root` it is given on every
artifact and cache invocation) as a confined root and resolves every path beneath it: a symlink or
`..` that leads outside the workspace is never followed, on upload or on download and restore. An
`uploadArtifact` of `l/token`, where `l` is a symlink to `/var/run/secrets/unified-cd-store-credentials`, now fails
instead of archiving the token, and a download or cache restore into a path below a symlink
that points outside the workspace fails instead of writing there. A symlink inside the workspace
that stays inside it keeps working as a path component. A symlink found while archiving a directory
is stored as a link entry and its target is not read (the host agent does the same). The sidecar and the agent must be upgraded
together, because the agent now passes `--root`.

**No step can target the sidecar.** Independently of the Pod policy, and on every agent type, a
step's `container:` can never be `unified-artifact` (the sidecar) or `ucd-shim` (the init
container, which has exited before any step runs). It is rejected when the job is applied, again
after `uses:` templates are resolved, and on the k8s-agent when the run is claimed and when the
exec is attempted. See [Reserved container name](#reserved-container-name) and the [migration
note](migrations/2026-10-26-k8s-job-pod-field-policy.md#reserved-step-targets).

**The shipped namespace enforces Pod Security `baseline`.** [`charts/unified-cd/templates/job-namespace.yaml`](https://github.com/eirueimi/unified-cd/blob/main/charts/unified-cd/templates/job-namespace.yaml)
labels the `ci` namespace (`jobNamespace.name`; the levels are `jobNamespace.podSecurity.enforce` and `.audit`) `pod-security.kubernetes.io/enforce: baseline` and
`pod-security.kubernetes.io/audit: restricted`. This is a second, independent layer: the agent
policy is the unified-cd-side floor, and admission is the cluster-side ceiling. There is no
`warn: restricted` label, because every agent-built Pod (shim init container, sidecar) violates
`restricted` and the agent log would get a warning on every Pod create. The audit annotation costs
nothing and tells you what a move to `restricted` would break. No version labels are set, so the
level follows the cluster's own `latest`. The `unified-cd` namespace that holds the controller and
the agent is not labelled. A namespace you create yourself carries no such labels; add them.

`baseline` is enforced by the API server whatever the agent config says, so it also refuses
**operator** templates that use `privileged: true`, `hostPath`, host namespaces, `Unconfined`
profiles and the like. The create fails with `k8s: failed to create Pod: pods "ucd-run-..." is
forbidden: violates PodSecurity "baseline:latest": ...`. If a template needs one of these (the
`golang` example's Docker-in-Docker container, rootless BuildKit), either relabel the job
namespace (`pod-security.kubernetes.io/enforce: privileged`) or, better, give those jobs a
separate agent with its own namespace. See [Run fails: violates PodSecurity
"baseline:latest"](../troubleshooting/steps-and-execution.md#run-fails-k8s-failed-to-create-pod-violates-podsecurity-baselinelatest).

**Job Pods do not get a ServiceAccount token.** A Pod that names no `serviceAccountName` runs as
the namespace's `default` ServiceAccount, and Kubernetes would mount that account's token. Jobs
cannot choose a ServiceAccount, so that token gives them nothing they are entitled to and is only
an API credential inside job code. The agent therefore sets `automountServiceAccountToken: false`
on every Pod it builds that names no ServiceAccount (neither `serviceAccountName` nor
`serviceAccount`) and does not set the field: job Pods and the scope Pods created for `runsIn.image`.
A Pod that names a ServiceAccount (a PodTemplate allowed by `podTemplatePolicy`, or an inline spec allowed by
`allowServiceAccounts`) keeps Kubernetes' default, and an explicit value is always kept. A job's own
`automountServiceAccountToken: true` is still refused by the policy. Idle pooled Pods built before
the upgrade keep the token until they are removed. The artifact sidecar is
unaffected: its store-credential token is an explicit projected volume mounted only into the
sidecar. A job that calls the Kubernetes API with the `default` account's token no longer works;
give it credentials another way (an allowed Secret, or `allowServiceAccounts` plus a PodTemplate
that sets the field).

**Recommended: also switch off the `default` ServiceAccount's token.** As defence in depth for
Pods the agent does not build, opt the account out in the job namespace:

```yaml
apiVersion: v1
kind: ServiceAccount
metadata:
  name: default
  namespace: ci
automountServiceAccountToken: false
```

**Keep an admission policy for `serviceAccountName` as defence in depth.** Neither layer replaces
a cluster policy: Pod Security does not restrict `serviceAccountName`, and the agent policy is only
as good as its config. Keep ServiceAccounts with API permissions out of the job namespace, or deny
their use with an admission policy (Kyverno, Gatekeeper, or a `ValidatingAdmissionPolicy`).

**Existing deployments.** The policy and the namespace labels are breaking changes. See the
[migration note](migrations/2026-10-26-k8s-job-pod-field-policy.md).

### Pod template policy

A named template is a controller resource, [`kind: PodTemplate`](../user-guide/resources/pod-template.md),
and the controller can be written to by more people than the agent's operator: anyone with
`podtemplate.write`, and anyone who can push to a path an [AppSource](../user-guide/resources/app-source.md)
syncs. So the k8s-agent does not trust a template. It checks the **whole** template, the snapshot
the controller sends with the run, against its `podTemplatePolicy` before it builds the Pod. A
controller that is compromised, or that holds a template its operator should not have written,
cannot reach the cluster beyond what you allowed here.

`podTemplatePolicy` has exactly the keys of [`jobPodPolicy`](#job-pod-field-policy), with the same
meaning, and the same most restrictive zero value: an absent block allows none of the gated
categories. The two blocks are independent. `podTemplatePolicy` applies to the template's own
content (containers, volumes and pod fields, `serviceAccountName` included). `jobPodPolicy` still
applies to what the job adds itself, an inline `spec` or an `override`, with the template as its
base. A job that names a template and adds nothing is checked by `podTemplatePolicy` alone.

```yaml
# k8s-agent-config.yaml
podTemplatePolicy:
  allowServiceAccounts: [ci-deployer]   # the service accounts a PodTemplate may set
  allowSecrets: []
  allowImagePullSecrets: []
  allowPersistentVolumeClaims: []
  allowHostAccess: false
  allowPrivileged: false
  allowUnconfinedProfiles: false
  allowNodeName: false
  allowPodSpecFields: []
  allowVolumeTypes: []
```

A service account listed in `podTemplatePolicy.allowServiceAccounts` can be used by every job author, because any job may name any PodTemplate and there is no per-template allowlist. List only service accounts that every job author may use.

At startup the agent logs one line, `k8s: pod template policy`, with the effective opt-ins
(`allowed=none` when there are none), next to the `k8s: job pod policy` line. The block is decoded
strictly and validated like `jobPodPolicy` (an unknown key is a startup error, reported as
`load config: ...: podTemplatePolicy: ... field <key> not found`; a bad entry as `invalid config:
podTemplatePolicy: ...`). It is file-only: there are no environment variables for it.

**The run error.** A template that the policy refuses fails the run immediately, with the error as
the first thing in the run's own log (the "System" entry). No Pod was created. Every violation is
listed, each with the setting that would allow it:

```
k8s: pod template policy: PodTemplate "deploy" sets 1 field(s) this agent does not allow: PodTemplate "deploy".spec.template.serviceAccountName: selects ServiceAccount "ci-deployer" (allow with podTemplatePolicy.allowServiceAccounts: ["ci-deployer"] in the k8s-agent config); see "Pod template policy" in docs/operator-manual/kubernetes-integration.md
```

The grep-able prefix is `k8s: pod template policy:`. A violation that nothing can allow (for
example a mount of the artifact sidecar's token volume) ends with `(no k8s-agent setting allows
this)`. Fix a refusal by editing the template, or by allowing the field here and restarting the
agent. For the troubleshooting entry, see [Run fails immediately on Kubernetes: "k8s: pod template
policy: ..."](../troubleshooting/steps-and-execution.md#run-fails-immediately-on-kubernetes-k8s-pod-template-policy).

**Service accounts and the Helm chart.** List a service account once, in
`agent.config.podTemplatePolicy.allowServiceAccounts`. The chart feeds that list to the agent's
check and also adds it to the controller's object-store credential policy, which is what lets a
Pod running as that account ask for artifact and cache access. The same holds for
`agent.config.jobPodPolicy.allowServiceAccounts`. The chart does not need any RBAC for it: the agent's
Role already creates Pods, and Kubernetes does not require RBAC on a ServiceAccount for a Pod to run
as it. If you supply `kubernetesStoreCredentialPolicies` yourself, add the service account there as well.

**A template that cannot run on a host agent runs only here.** `serviceAccountName`, the volumes
and fields the policy governs are Kubernetes-only, so a template that sets them is routed to a
Kubernetes agent only (see [Which agent runs a job that names a
template](../user-guide/resources/pod-template.md#which-agent-runs-a-job-that-names-a-template)).
The exception is a job that sets `podTemplate.hostCompatible: true`: for it, `serviceAccountName`,
`nodeSelector`, `affinity`, `tolerations`, `priorityClassName`, `topologySpreadConstraints` and
`resources.requests` no longer pin the run here, so a host agent may claim it and drop them. A
template whose ServiceAccount matters should be used with an `agentSelector` for a Kubernetes agent.
A Kubernetes agent that does claim the run honours these fields and applies its policy as usual.
The namespace's Pod Security level still applies on top of `podTemplatePolicy`; see the note on
`baseline` above.

**A controller older than the agent.** A new agent advertises the `podtemplate` capability, which an
older controller does not know, so the older controller refuses its registration with `unknown
capability: podtemplate`. Upgrade the controller first; see the [migration
guide](migrations/2026-12-09-controller-declared-pod-templates.md#upgrade-order).

---

## Artifacts and Cache

The k8s-agent supports `uploadArtifact`, `downloadArtifact`, and `cache` steps via an auto-injected sidecar container that talks **directly to S3** — object bytes never transit the controller.

### How it works

When a job pod is created, the agent automatically adds a sidecar container named `unified-artifact` to the pod, running the `unified-sidecar` binary, always invoked by its absolute path `/usr/local/bin/unified-sidecar` (a static, distroless image — no shell, `tar`, or `curl` inside it). The container is kept alive with `unified-sidecar idle`; individual transfers are dispatched into it via `exec` with an explicit argv (e.g. `unified-sidecar artifact upload --run <id> --name <name> --path <dir>`), never through a shell string. The sidecar spools upload parts (and, on a store where multipart upload is unavailable such as GCS, the whole archive) into a dedicated `emptyDir` volume (`sidecar-spool`, mounted at `/var/lib/unified-sidecar/spool` and exported as `TMPDIR`), not into its container's writable layer, so it works with a read-only root filesystem. That volume counts toward the Pod's ephemeral storage like any `emptyDir`: leave headroom for one 64 MiB part per upload, or for the largest archive on GCS. The sidecar shares the pod's workspace volume and reads/writes objects in the S3-compatible bucket configured for the agent.

Cache transfers additionally carry a `--job <qualifiedJobName>` argument (e.g. `unified-sidecar cache restore --key <key> --path <dir> --job team-a/build`), required and non-empty, so cache entries stay namespaced per job — see "Cache entries are namespaced per job" below.

Object key layout:

- Artifacts: `artifacts/{runID}/{name}.tar.gz`
- Cache: `caches/<base64url(sha256(qualifiedJobName))>/<base64url(sha256(key))>.tar.zst` (+ matching `.meta` for TTL/owner metadata) — unpadded, URL-safe base64 of each raw SHA-256 digest, not the hex digest itself. The job component namespaces every entry — see [Job Reference: Cache](../user-guide/writing-jobs/artifacts-and-cache.md#cache) for the security rationale and what this means for pre-existing cache entries.

Job-container steps (`run:` commands) are unaffected — the sidecar runs in its own container and is invisible to the main step execution.

The `unified-artifact` sidecar's own `exec` output (the transfers themselves) is streamed into the run's logs under its own "Sidecars" group entry (named `artifact`) in the run detail UI, the same as any user-declared `podTemplate` sidecar — see [Job Reference: Sidecar container logs](../user-guide/writing-jobs/isolation-and-containers.md#sidecar-container-logs). It no longer ships mixed into the first step's log stream.

**Cache** is best-effort: a `cache:` step restores at step time if a matching key exists, but a miss or restore error never fails the step. The matching save is deferred until the end of the run (after all stages complete, mirroring the standard agent's cache semantics) and is also best-effort — a save error is logged but never fails the run. **Artifacts are not best-effort** — a failed `uploadArtifact`/`downloadArtifact` transfer fails the step, same as the pre-existing k8s behavior.

### Reserved container name

The container name `unified-artifact` is **reserved**. A `podTemplate` must not define a container with that name. The agent returns a `BuildPod` error at job start if the name conflicts.

It is also never a valid step target: a step's `container: unified-artifact` (or `container: ucd-shim`) is rejected at apply time and refused by the k8s-agent at claim time, because the sidecar holds the object-store credentials. Only `job` and containers you declare in the `podTemplate` can be targeted. See [Job Pod field policy](#job-pod-field-policy).

### Sidecar image

The sidecar image is configurable via the agent's `sidecarImage` config field:

```yaml
# k8s-agent-config.yaml
# The default is derived from the agent's version (:v0.7.0 for a v0.7.0 agent,
# :latest for a locally built agent). Leave it unset to follow the agent; a
# literal tag pasted here pins the sidecar while the agent moves on.
# sidecarImage: ghcr.io/eirueimi/unified-cd-artifact-sidecar:<agent version>   # default
```

Anonymously pullable, verified 2026-10-29 for v0.11.0 (`ghcr.io/eirueimi/unified-cd-artifact-sidecar:v0.11.0`, index digest `sha256:f4743442f9a0769a90c2fbe637b346cdd0c97c3f38799451809af4fb8960e7a8`): no registry credentials or `imagePullSecrets` are needed. A release's tag is published by the Release Docker Images workflow, so
an air-gapped or mirrored registry must carry it too.

The default is a version-derived tag, not a digest. The sidecar is
auto-injected into every job and scope Pod and holds a token the controller
accepts for presigned object URLs, so a mutable tag would let a registry
compromise steal those tokens and read job caches and artifacts from every Pod
in the fleet. If that matters to you, set
`sidecarImage` to a digest, as described under [Shim image: pin it in
production](#shim-image-pin-it-in-production), which covers all the default
images.

Pinning by digest closes the registry risk but not skew: the sidecar and the
k8s-agent talk over a binary exec protocol and must be upgraded in lockstep
(see [Operations: Upgrades](operations.md#upgrades)), so a digest left behind
across a k8s-agent upgrade pins the *wrong* sidecar. The version-derived default
does not have this problem: it moves with the agent. To confirm a running
pod's pair actually matches, ask both binaries:

```bash
kubectl exec <pod> -c unified-artifact -- unified-sidecar version
kubectl exec <pod> -- /k8s-agent --version
```

Both print `dev` unless the image was built from a release tag, and nothing
compares them automatically — this is an operator check, not an enforced
constraint.

**What skew costs now.** When a job archives an *ancestor* of a named volume's mount point (`path:
.`, say), the agent passes the sidecar one `--exclude <path>` per volume, so the volume's contents
stay out of the archive (or, for a download, are not extracted into); the flag exists on
`artifact upload`, `artifact download`, `cache save` and `cache restore`. The
agent adds it **only** in that case, so an older sidecar image that does not know the flag works
for every other job and exits 2 (`flag provided but not defined: -exclude`) for this one: the
artifact upload fails, and the cache reads as "not restored". Roll the sidecar image and the
agent together. See [the troubleshooting
entry](../troubleshooting/artifacts-and-storage.md#artifact-upload-fails-or-a-cache-is-never-restored-flag-provided-but-not-defined-exclude).

### How the sidecar reaches the object store

The sidecar holds **no object-store credentials** and needs no Secret. There is no `sidecarS3SecretName` or `sidecarS3SecretMode` any more, and the agent refuses to start while either is set (see below). Each transfer works like this:

1. The agent adds a **projected ServiceAccount token** volume to the job Pod, mounted into the sidecar container only, and gives the sidecar two environment variables: `UNIFIED_CONTROLLER_URL` (the agent's own `server` URL) and `UNIFIED_POD_TOKEN_FILE` (the path of the token). The kubelet mints the token from the Pod spec, so the agent needs no new RBAC. The token has its own audience, `unified-cd-store-credentials`, which differs from the agent's enrollment audience, so neither kind of token can be used as the other.
2. For every cache or artifact transfer the sidecar asks the controller (`POST /api/v1/runs/{runID}/objects/presign`) for a **presigned URL**, sending the token as a bearer. The controller verifies it with a `TokenReview`, checks that the Pod's namespace and ServiceAccount are allowed by `agentAuth.kubernetesStoreCredentialPolicies`, and checks that the Pod is **bound to that run** (below).
3. The sidecar sends the archive to, or fetches it from, the object store with that URL. Each URL covers one object key and one operation, expires after 15 minutes, and carries no other privilege. The controller derives the object key itself (an artifact from the run and name, a cache from the run's job and the cache key); the sidecar never names a raw key and cannot read or write any other object.

**Binding.** The controller serves a Pod only for a run it is bound to. A run is bound to its claim Pod and to every isolated scope Pod (an image scope) the agent creates for it, because each scope Pod runs its own sidecar with its own token; the agent reports the scope Pod as an extra binding when it creates it and withdraws it when the Pod is deleted, and the controller accepts a request whose Pod is any of the run's bound Pods. A Pod bound to one run still cannot ask for another run's objects. The controller records a Pod binding only from the agent that has claimed the run and only while the run is not finished, so one agent cannot bind its Pod to another agent's run. All bindings of a run are deleted when the agent finishes the run, and a late heartbeat does not bring them back. A run that ends any other way (cancelled, reaped as stuck, or failed by the scheduler) keeps its bindings until the claiming agent reports the run finished, which also deletes them for a run that was already terminal. So the controller also refuses a sidecar request for a run that has finished, by any means, with `409 run-finished`; the sidecar treats that answer as final and does not retry. One exception: a **cancelled** run's cleanup (hook drains, `finally:` steps) still transfers objects through the sidecar, so a bound Pod keeps access to a cancelled run until the agent finishes it or one hour (`cancelledRunObjectGrace`) has passed since the cancel, whichever comes first. If the agent's `finallyTimeout` is long enough for cleanup to outlast that hour, the late transfers fail with `409 run-finished`. Either way a pooled Pod's sidecar can no longer ask for objects of a run it has finished. URLs already issued stay valid until they expire (at most 15 minutes). The agent reports each Pod's name and UID in its heartbeat (the `podBindingSets` field; older agents send one Pod in `podBindings`, which the controller still reads) as soon as the Pod is created, and sends that heartbeat immediately instead of waiting for the next 15-second tick (a heartbeat already in progress, such as a volume apply, can delay it by up to 30 seconds). A sidecar request that arrives before the controller has recorded the binding is answered `409 binding-pending` and retried for up to 30 seconds, so a pooled Pod's first step does not fail while the binding is in flight. If the controller never learns the binding (for example the agent cannot reach it), the transfer fails with an error naming `binding-pending`.

**`kubernetesStoreCredentialPolicies` keeps its name.** The setting authorizes which job Pods (cluster, namespace, ServiceAccount) may ask the controller for object access. It predates presigned URLs, when the same list authorized fetching store credentials, and it keeps the name so existing configuration is unchanged. The Helm chart renders it whenever the controller is installed, with the job namespace and the ServiceAccounts the rendered agent config can run job Pods under: `default`, every `agent.config.podTemplatePolicy.allowServiceAccounts` entry, and every `agent.config.jobPodPolicy.allowServiceAccounts` entry, sorted. A job Pod under any other ServiceAccount (a PodTemplate served by a different agent, or a second job namespace) needs your own list. A `controller.config.agentAuth.kubernetesStoreCredentialPolicies` list **replaces** the computed one entirely, so include `default` and every other ServiceAccount and namespace you need; write them as one entry per namespace with all its ServiceAccounts, though several entries for one cluster also work, because a Pod is allowed when any entry of its cluster lists its namespace and ServiceAccount. The related rate limit (`UNIFIED_STORE_CREDENTIAL_RATE_*`) now bounds presign requests.

**The controller needs `pods get` in every job namespace.** To check a job Pod's token the controller reads the Pod (`get` on `pods`) in the Pod's own namespace, not only in the release namespace. The Helm chart and the release bundles grant it: a Role and RoleBinding named `unified-cd-controller-job-pods` for the controller's ServiceAccount in the namespace of each `kubernetesStoreCredentialPolicies` entry for the controller's own cluster, the `kubernetesClusters` entry without a `kubeconfig` (`in-cluster` by default; the job namespace by default). If you add a namespace through `controller.config`, create it before installing. For a policy on a cluster with a `kubeconfig`, or if you install the controller without the chart, grant the controller's identity `get` on `pods` in each job namespace yourself. Without it, presign requests from job Pods fail with `503 kubernetes identity unavailable` (see [Troubleshooting](../troubleshooting/artifacts-and-storage.md)).

**Job Pods must reach the store endpoint.** The sidecar transfers bytes to the object store itself, so the endpoint the controller puts in the presigned URL (the controller's own `UNIFIED_S3_ENDPOINT`) must be reachable from the job namespace's Pods, over the same scheme the controller advertises. The Pods also need to reach the controller URL in the agent's `server`. For an object store that cannot presign (a local filesystem store, or a store without presign support), the controller answers `mode: "controller"` and the archive streams through the controller instead; no store access is needed then.

**What changed for operators.**

- No Secret in any job namespace, and no `UNIFIED_S3_*` variables for the sidecar. Delete the old `sidecarS3SecretName` Secrets once every agent is upgraded.
- The agent no longer fails an artifact claim at claim time for a missing Secret, and cache steps no longer degrade silently without one.
- The sidecar image ships with the agent and must be upgraded with it: an older sidecar still reads `UNIFIED_S3_*` and will fail against the new controller.
- Setting `sidecarS3SecretName` or `sidecarS3SecretMode` (in the config file or through `UNIFIED_K8S_SIDECAR_S3_SECRET_NAME` / `UNIFIED_K8S_SIDECAR_S3_SECRET_MODE`) makes the k8s-agent exit at startup with `k8s-agent config: sidecarS3SecretName and sidecarS3SecretMode are no longer supported; the artifact sidecar uses controller-issued URLs (see docs/operator-manual/migrations/2026-11-20-run-scoped-object-access.md)`. Remove the keys.

### Security note / threat model

The sidecar holds a projected token, not store credentials. The token is mounted into the **sidecar container** only; **by default** the job container never sees it (container-boundary isolation, the same trust boundary Argo Workflows and Tekton use for their artifact sidecars/init-containers). Six things keep that true: the [Job Pod field policy](#job-pod-field-policy) refuses a job's `secretKeyRef` / `secret` volume for any Secret the operator has not listed and refuses any mount of the agent-injected token volume; it refuses a job-chosen workspace or volume mount path over the sidecar's binaries, libraries, configuration or token mount (checked on the path as the agent will mount it, and the agent runs the sidecar by absolute path), the sidecar confines all of its file access to the workspace so a job-planted symlink cannot make it read its own token or write over its own files, and it denies `hostAliases`, `dnsPolicy` and `dnsConfig` unless the operator opts in, so a job cannot set Pod-wide name resolution (this does not stop a root job container from editing the shared `/etc/hosts` or listening in the shared network namespace; see "What the opt-in does not do" above); no step can target the sidecar (`container: unified-artifact` is rejected at apply time, after `uses:` resolution, and on the k8s-agent at claim and exec time); and the default policy does not allow `shareProcessNamespace`. The remaining exceptions are operator opt-ins, and none should be set on an agent that runs untrusted jobs: `jobPodPolicy.allowPodSpecFields: [shareProcessNamespace]` lets the job container read the sidecar's `/proc/<pid>/environ` and root filesystem and so defeats the container boundary, and `[hostAliases, dnsPolicy, dnsConfig]` let a job set Pod-wide name resolution that redirects the sidecar's controller and object-store connections. Even without them, a job container running as root can edit the Pod's shared `/etc/hosts` or listen and sniff in the shared network namespace; the real mitigations are serving the controller over TLS (the shipped install uses plain HTTP) and running job containers non-root with `readOnlyRootFilesystem` and `NET_RAW` dropped.

This is a narrower exposure than the bucket-wide credential the sidecar held before. A stolen token is valid only while the Pod exists (the kubelet projects it for one hour and refreshes it), only authorizes presign requests for **the one run the Pod is bound to**, and only yields URLs for that run's own artifacts and its job's caches, each good for one object and 15 minutes. It cannot list the bucket, read another job's cache or write another run's artifact. It does let a holder read the job's caches and, given a run ID and an artifact name, any existing run's artifact (the same reach as `downloadArtifact` with `run:`), so restrict `pods/exec` in the job namespace to trusted operators, and restrict `agentAuth.kubernetesStoreCredentialPolicies` to the namespaces and ServiceAccounts that actually run jobs.

---

## RBAC example

The Role below matches [`charts/unified-cd/templates/agent/rbac.yaml`](https://github.com/eirueimi/unified-cd/blob/main/charts/unified-cd/templates/agent/rbac.yaml) exactly, and the agent needs all of it. `update` and `patch` on Pods are what
`podTemplate.reuse` uses to mark a finished Pod idle (without them reuse silently never happens). The agent never watches: there is no `watch` verb.

**Roll the Role first and the agent image second.** The agent reads, lists and creates its PVCs on
every heartbeat, patches them to record a volume's reclaim policy and when it left the set,
updates them to take and release
an exclusive volume's lock, and deletes the PVC of a `reclaimPolicy: Delete` volume. The Role that
shipped before named volumes granted only `create` and `delete` on `persistentvolumeclaims`, and
the one before controller-declared volumes lacked `patch`. The `persistentvolumeclaims` rule below
is needed only when the controller delivers AgentVolumes to the agent.

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  namespace: ci
  name: unified-cd-k8s-agent
rules:
  - apiGroups: [""]
    resources: ["pods", "pods/exec", "pods/log"]
    verbs: ["create", "get", "list", "delete", "update", "patch"]
  - apiGroups: [""]
    resources: ["persistentvolumeclaims"]
    # Only needed when the controller delivers AgentVolumes: the agent reads and
    # creates its PVCs, records the reclaim policy and the left-set time (patch), takes/releases an
    # exclusive volume by updating the claim's `unified-cd/volume-held-by`
    # annotation, and deletes the PVC of a `reclaimPolicy: Delete` volume
    # (only one it created, once it has been out of the set for 10 minutes and
    # no Pod or lock holds it).
    verbs: ["create", "get", "list", "update", "patch", "delete"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  namespace: ci
  name: unified-cd-k8s-agent
subjects:
  - kind: ServiceAccount
    name: unified-cd-k8s-agent
    namespace: ci
roleRef:
  kind: Role
  name: unified-cd-k8s-agent
  apiGroup: rbac.authorization.k8s.io
```
