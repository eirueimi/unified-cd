# Agents and Enrollment

## Agent requests fail with 403 `run <id> is claimed by another agent`

**Symptom**

agent requests fail with 403 `run <id> is claimed by another agent`.

**Cause**

the run is owned by a different agent ID (`runs.claimed_by`). Common cause: a stale agent process from before a restart still flushing reports, or two agents configured with conflicting IDs.

**Fix**

restart/retire the stale agent; ensure every agent has a unique ID. The rejected write was not applied.

Separately, outputs (step or run) reported by the *owning* agent after the
run has already been cancelled or completed are not recorded either — this
includes outputs from `finally:` steps of a cancelled run, since those steps
execute after cancellation has already marked the run terminal; the request
gets a 200 `{"alreadyFinalized": true}` response rather than a 403.

## Every agent reports `"version": "dev"`

**Symptom**

`GET /api/v1/agents` (and the web UI's Agents page) shows `"version": "dev"`
for every agent, so a fleet mid-upgrade looks identical to one that is fully
upgraded.

**Cause**

the version is stamped into the binary at build time. A binary built any
other way than a release build — a bare `go build`, or a container image
built from a Dockerfile without `--build-arg VERSION=...` — reports `dev`,
which is the honest answer: that binary has no release identity.

**Fix**

use a released image (`ghcr.io/eirueimi/unified-cd-agent:<tag>`), or pass
`--build-arg VERSION=<tag>` when building the image yourself, or `make build`
for a local binary (it stamps `git describe`). Confirm with
`docker run <image> --version` before rolling it out. Note that the
controller does **not** compare versions and will never reject an old agent
— see [Operations: Checking which version is
running](../operator-manual/operations.md#checking-which-version-is-running).

## Agent enrollment and credentials

### VM agent cannot enroll or refresh

**Symptom:** the agent receives `unauthorized`, `agent identity disabled`, or
`enrollment unavailable` while starting or refreshing.

**Fix:** `unauthorized` means a one-time enrollment credential was malformed,
expired, used, revoked, or a refresh credential is no longer valid. Create a
new enrollment file; plaintext tokens cannot be retrieved from list/get
responses. For a lost or replayed refresh credential, run `unified-cli agent
identity revoke-credentials <agent-id>`, create a new enrollment, and restart
the agent with private `credentialFile` and `enrollmentTokenFile` paths.
After a **full controller database loss** every host agent's credential is
unknown to the controller and its logs show `credential request returned http 401`
with a re-enroll hint: create a new enrollment for the same agent ID and restart the
agent with it (see [Agent recovery contract](../operator-manual/operations.md#agent-recovery-contract)).
Kubernetes agents recover by themselves once their enrollment policy exists again.
`agent identity disabled` requires an administrator to investigate and enable
the identity or replace it. `enrollment unavailable` is retryable only after
PostgreSQL/controller availability is restored; auth fails closed.

### Enrollment creation is refused with an enrollment-labels or agentId message

**Symptom:** `unified-cli agent enrollment create` fails with `403` and one of:

```
label "pool:gpu" is not in this token's enrollment labels
agentId cannot be set with agent.enroll; it is generated
```

**Cause:** the token in use holds `agent.enroll` without `agent.manage` (an [enrollment-only PAT](../operator-manual/authorization.md#enrollment-only-pats)). Such a token can request only labels listed in its enrollment labels (a PAT created without `--enroll-label` can request none), and it cannot choose the agent ID.

**Fix:** drop `--agent-id`, request only labels from the PAT's bound (`unified-cli token list` shows it), or create the PAT again with the labels you need. A caller with `agent.manage` has neither restriction.

### Agent startup reports multiple default credential files

**Symptom:** an ID-less agent start without an enrollment token fails with:

```
multiple default agent credential files found; set --id or --credential-file
```

**Cause:** more than one ID-scoped credential exists below
`$HOME/.unified-cd/`, so the agent cannot safely infer which identity should
run.

**Fix:** restart with `--id <agent-id>` to use that ID's default credential,
or use `--credential-file <path>` to select an explicit file. A valid explicit
enrollment token takes precedence over local discovery and persists its
credential under the returned ID. The former shared
`$HOME/.unified-cd/credential.json` file is not discovered; migrate it or pass
it explicitly with `--credential-file`. See
[Migrating to ID-scoped agent credentials](../operator-manual/migrations/agent-id-scoped-credentials.md).

### Agent enrollment rejects a non-portable VM agent ID

**Symptom:** enrollment creation or default credential-path resolution fails
with:

```
agent ID must use lowercase ASCII letters, digits, '.', '_', or '-', start and end with a letter or digit, and not use a reserved Windows name
```

**Cause:** literal agent IDs are credential directory names, so uppercase,
Unicode, leading or trailing punctuation, separators, and Windows reserved
names could collide or fail on a supported filesystem.

**Fix:** create the VM enrollment with a portable lowercase ID such as
`build-agent-01`. For a pre-existing credential whose embedded ID cannot be
renamed, select its file explicitly with `--credential-file`; implicit
default-path discovery intentionally rejects it.

### Agent rejects a redirected default credential directory

**Symptom:** startup fails with:

```
credential directory must not be a symbolic link or reparse point
```

**Cause:** `$HOME/.unified-cd` or its selected `<agent-id>` directory is a
symbolic link, junction, mount-point reparse path, or another redirecting
filesystem object. Following it could write one agent's credential into
another path.

**Fix:** stop the agent, replace the redirect with a real owner-controlled
directory, and retry enrollment. If an intentionally redirected legacy path
must remain, pass the exact credential file with `--credential-file` and
secure that directory separately.

### Kubernetes agent returns 403 or 503 during enrollment

**Symptom:** `enrollment policy rejected` (403) or `kubernetes identity
unavailable` (503).

**Fix:** A 403 indicates an unrecognized/disabled policy, wrong audience,
ServiceAccount or namespace mismatch, requested label/capability escalation,
or a Pod UID that does not match the live bound Pod. Check the policy and
projected token volume; do not substitute a static Secret. The controller logs the cause of a 403 from a Kubernetes agent as a `level=WARN` line, `kubernetes enrollment: rejected`, with `policy`, `cluster` and `reason` (a namespace or ServiceAccount the policy does not list is named in the reason). A 503 is retryable:
check the configured cluster verifier, TokenReview permission, bounded Pod
`get` permission, and API-server health. The required audience is
`unified-cd-agent-enrollment`. The controller logs the real cause of a 503 as
a `level=WARN` line (`kubernetes enrollment: identity unavailable`, with
`policy`, `cluster` and `error`), for example a forbidden Pod `get`. The same
permission is needed in every job namespace for artifact and cache transfers;
see [Artifacts and Storage](artifacts-and-storage.md).

### Cloud VM agent returns 403 or 503 during enrollment

**Symptom:** an agent started with `--enrollment-provider aws`, `gcp` or `azure` fails with `403 enrollment policy rejected`, `503 <provider> identity unavailable` (for example `503 aws identity unavailable`) or `403 agent identity disabled`.

**Cause and fix:**

- `403 enrollment policy rejected` is returned for every verification or policy mismatch, deliberately without a reason. The reason is in the controller log, not in the audit log: `cloud enrollment rejected` (with `provider`, `policy` and `reason`: policy not found, policy disabled, provider mismatch or labels not allowed) or `cloud enrollment verification failed` (with `provider`, `policy` and `error`). Common causes: the policy does not exist, is disabled or belongs to another provider; the audience on the agent differs from the policy's `--audience`; the account, project, subscription, role, service account or managed identity is not in the policy; a requested label is not in the policy's `--allowed-label`.
- AWS: the role's session name is not an instance ID (the role was assumed by something other than the instance profile); an `--sts-region` list that does not include the VM's region; a China-partition STS host (`*.amazonaws.com.cn`), which is not supported.
- Azure: a scale set instance or a user-assigned managed identity (the token's `xms_mirid` is not a plain virtual machine), a `--tenant-id` that differs from the token's tenant, or an audience that is not the app registration's Application ID URI.
- `503 <provider> identity unavailable` means the controller could not reach STS (AWS) or the Google or Microsoft Entra key endpoint, or got a server error. It is retryable; check the controller's outbound HTTPS access.
- `403 agent identity disabled`: an administrator disabled this VM's identity (`unified-cli agent identity get <agent-id>`). Re-enrolling never enables it again; run `unified-cli agent identity enable <agent-id>` if that is intended.

**Agent startup errors.** These are printed before any network call:

```
--enrollment-provider must be aws, gcp or azure
--enrollment-provider requires --enrollment-policy and --enrollment-audience
--enrollment-provider cannot be combined with --enrollment-token, --enrollment-token-file, --credential-file or --id
```

If the first enrollment fails (for example the agent cannot read the instance metadata, or the controller refuses it), the agent logs `resolve agent identity` with the cause and exits; it must complete this within 30 seconds of starting, so let your service manager restart it. The agent fetches metadata directly, so `HTTP_PROXY` and `HTTPS_PROXY` are not used for it, redirects are not followed and each request times out after 5 seconds; a metadata endpoint that is only reachable through a proxy, or that is blocked by a host firewall, cannot work. Check from the VM that the metadata address (`169.254.169.254`, or `metadata.google.internal` on GCP) is reachable without a proxy. See [Cloud VM enrollment](../operator-manual/agents.md#cloud-vm-enrollment-aws-gcp-azure).

### Agent request returns `agent identity mismatch`

**Symptom:** an agent request is rejected with 403 `agent identity mismatch`.

**Fix:** A per-agent access credential was used with another agent's route or
body ID. Start the correct agent identity and do not share credential files.
The controller also preserves the immutable claimed-run ownership check.

### A host agent fails at startup with `agent config: "volumes" is no longer supported`

**Symptom:** a host agent exits at startup with:

```
agent config: "volumes" is no longer supported; declare volumes on the controller with kind: AgentVolume (see docs/operator-manual/migrations/2026-11-18-controller-declared-volumes.md)
```

**Cause:** the agent config file still has a top-level `volumes:` key (with entries, or as an empty
list). Named volumes are declared on the controller with `kind: AgentVolume` and delivered to each
matching agent in its heartbeat answer.

**Fix:** delete the `volumes:` key from the agent config, apply an `AgentVolume` for each volume
(`unified-cd apply -f volume.yaml`), and restart the agent. An existing directory at
`<workspaceDir>/volumes/<name>` is used as it is, so data is kept; a `path:` that pointed elsewhere
was already ignored.

**Related warning:** if the agent logs `controller does not deliver AgentVolumes; upgrade the
controller`, the controller answered its heartbeat with an empty 204 (an older controller). The agent
offers no volumes until the controller is upgraded; it logs this once per start.

### A Kubernetes agent fails at startup with `k8s agent config: "volumes" is no longer supported`

**Symptom:** a Kubernetes agent exits at startup with:

```
k8s agent config: "volumes" is no longer supported; declare volumes on the controller with kind: AgentVolume (see docs/operator-manual/migrations/2026-11-18-controller-declared-volumes.md)
```

**Cause:** the k8s-agent config file still has a top-level `volumes:` key (with entries, or as an
empty list). Named volumes are declared on the controller with `kind: AgentVolume` and delivered to
each matching agent in its heartbeat answer.

**Fix:** delete the `volumes:` key from the k8s-agent config, apply an `AgentVolume` for each volume
(`unified-cd apply -f volume.yaml`) and restart the agent. An existing PVC named
`<agentName>.<volume>` is used as it is. Old PVCs named `<agentName>-<volume>` (from 0.16 and
earlier) are ignored from 0.17: the data in them is not picked up, so copy it over first (see
[Kubernetes volume PVC names](../operator-manual/migrations/2026-11-20-k8s-volume-pvc-names.md)).
Keep `agentName` as it was: a new `agentName` provisions new, empty PVCs and leaves the old ones
behind.

### A Kubernetes volume is empty after upgrading to 0.17

**Symptom:** after upgrading the k8s-agent, a volume that held data (a build cache, a checkout) is
empty, and `kubectl -n <namespace> get pvc` lists both `<agentName>-<volume>` and
`<agentName>.<volume>`.

**Cause:** PVCs are now named `<agentName>.<volume>`. The agent creates that claim empty and never
adopts, patches or deletes an old `<agentName>-<volume>` one. It logs
`k8s: a PVC from the pre-0.17 naming is ignored; see docs/operator-manual/migrations/2026-11-20-k8s-volume-pvc-names.md`
once per such claim (attribute `pvc`).

**Fix:** copy the data to the new claim and delete the old one, as described in
[Kubernetes volume PVC names](../operator-manual/migrations/2026-11-20-k8s-volume-pvc-names.md). Delete
an old claim only after the rollout has finished and no old agent pod is running, or the old pod
creates it again, empty. Do not change `agentName`.

### A Kubernetes agent fails at startup with `agentName "..." is not usable in a PVC name`

**Symptom:** a Kubernetes agent exits at startup, logging `invalid config` with (for
`agentName: Bad_Name`):

```
agentName "Bad_Name" is not usable in a PVC name: a lowercase RFC 1123 label must consist of lower case alphanumeric characters or '-', and must start and end with an alphanumeric character (e.g. 'my-name',  or '123-abc', regex used for validation is '[a-z0-9]([-a-z0-9]*[a-z0-9])?')
```

**Cause:** `agentName` in the k8s-agent config prefixes every volume PVC name
(`<agentName>.<volume>`), so it must be a DNS label. The check runs at startup even when the agent
serves no volumes, so an agent that started before controller-declared volumes can be refused
after the upgrade.

**Fix:** set `agentName` to lowercase letters, digits and `-`, starting and ending with a letter or
digit (or remove it if the agent never serves volumes). If PVCs named with the old value already
hold data, rename carefully: a new `agentName` provisions new, empty PVCs.

### A Kubernetes agent reports a volume not ready (`GET /api/v1/agents`)

**Symptom:** a volume appears in the agent's volume status with `ready: false` and one of these
reasons, and jobs that need it stay `Queued`:

```
invalid: agentName "Ci_Main" is not usable in a PVC name: ...
invalid: agentName is not set in the agent config; it prefixes the PVC names
create PVC: persistentvolumeclaims "ci-main.go-cache" is forbidden: User "system:serviceaccount:unified-cd:unified-cd-k8s-agent" cannot create resource "persistentvolumeclaims" ...
create PVC: annotate ci-main.go-cache with reclaim policy: ... forbidden
create PVC: ci-main.go-cache is being deleted
reclaim: persistentvolumeclaims "ci-main.go-cache" is forbidden: ... cannot delete resource "persistentvolumeclaims" ...
waiting for runs holding it to finish before switching to shared
```

**Cause:** the other volumes in the set are applied; only the one named is affected. `agentName` must be
a DNS label and set in the k8s-agent config; the agent's Role needs `get`, `list`, `create`, `update`, `patch` and
`delete` on `persistentvolumeclaims` (a Role from before controller-declared volumes lacks `patch`);
a PVC that is being deleted (it has a deletion timestamp, typically waiting for a Pod that still
mounts it) is not used, and a fresh one is created once it is gone; and a `mode` change waits
until no Pod holds the volume. The agent retries on every heartbeat.

**Fix:** correct the cause. For the RBAC reasons, upgrade the Helm release (or apply the release
bundle) so the Role in
[`charts/unified-cd/templates/agent/rbac.yaml`](https://github.com/eirueimi/unified-cd/blob/main/charts/unified-cd/templates/agent/rbac.yaml)
is current (or add the verbs to your own) **before** rolling the agent image. Never change
`agentName` on an agent whose volumes already hold data to "fix" one of these. See [Named
volumes on Kubernetes](../operator-manual/kubernetes-integration.md#named-volumes).

### A Kubernetes agent fails at startup with `workspace.pvc was removed`

**Symptom:** the Kubernetes agent exits at startup:

```
/etc/unified-cd/k8s-agent.yaml: podTemplates["golang"].workspace.pvc: workspace.pvc was removed: the workspace is now ephemeral on every agent, and persistence comes from a named volume (declare it on the controller with kind: AgentVolume and mount it with spec.volumes); see docs/operator-manual/migrations/2026-10-20-named-volumes.md
```

**Cause:** a template still carries `workspace.pvc`. The field is gone; this check exists because
the loader would otherwise silently drop it, turning a persistent workspace into an ephemeral one.
(A Kubernetes agent whose config still has a `podTemplates:` key now stops earlier, with the error
in the next entry.)

**Fix:** remove the block and move the persistence to a named volume, following the [migration
guide](../operator-manual/migrations/2026-10-20-named-volumes.md#workspacepvc-is-removed).

### A Kubernetes agent fails at startup with `"podTemplates" is no longer supported`

**Symptom:** the Kubernetes agent exits at startup, and its log shows (with `load config` as the
message):

```
k8s agent config: "podTemplates" is no longer supported; declare pod templates on the controller with kind: PodTemplate (see docs/operator-manual/migrations/2026-12-09-controller-declared-pod-templates.md)
```

**Cause:** the agent config file still has a top-level `podTemplates:` key, with entries, as an
empty map or as a bare key. Named pod templates are now `kind: PodTemplate` resources on the
controller. The agent refuses the key instead of ignoring it, because its loader ignores unknown
keys and the templates would otherwise vanish, leaving every job that names one to fail at run time.

**Fix:** follow the [migration guide](../operator-manual/migrations/2026-12-09-controller-declared-pod-templates.md):
apply a `PodTemplate` for each entry, move the service accounts into `podTemplatePolicy.allowServiceAccounts`,
remove `podTemplates:` from the file and restart the agent. With the Helm chart, a values file that
still sets `agent.config.podTemplates` fails `helm template` / `helm install` with
`agent.config.podTemplates is no longer supported; declare pod templates with kind: PodTemplate and list their service accounts in agent.config.podTemplatePolicy.allowServiceAccounts (see docs/operator-manual/migrations/2026-12-09-controller-declared-pod-templates.md)`.

### An agent exits after an upgrade with `status=400` and `unknown capability: podtemplate`

**Symptom:** a new host agent or Kubernetes agent exits shortly after start and claims no jobs. A host
agent's log ends with `permanent error, giving up retry` with `status=400` and
`error="response omitted"`: the agent discards the response body, so the capability name is
never in the agent log. A Kubernetes agent has no retry wrapper: it logs `k8s agent run` with
`error="http 400: response omitted"` and exits. The controller does not log the rejection
either; `unknown capability: podtemplate` appears only in the HTTP response of the
registration request.

**Cause:** the controller is older than the agent. The new agent advertises the `podtemplate`
capability, and a controller that predates the PodTemplate resource rejects the registration. A 4xx
is permanent, so the agent gives up instead of retrying. This is deliberate: an older controller
cannot send the agent the template content, so the agent must not run.

**Fix:** upgrade the controller first, apply your `PodTemplate` resources, then restart the agents.
See the [migration guide](../operator-manual/migrations/2026-12-09-controller-declared-pod-templates.md#upgrade-order).

### An agent exits after an upgrade with `status=400` and `unknown capability: durable`

**Symptom:** a new Kubernetes agent exits shortly after start and keeps restarting (a restart loop).
Its log shows `k8s agent run` with `error="http 400: response omitted"`: the agent discards the
response body, and the controller does not log the rejection, so `unknown capability: durable`
appears only in the HTTP response of the registration request.

**Cause:** the controller is older than the agent. A Kubernetes agent with an `agentName` and
`durableRuns` not `false` advertises the `durable` capability, and a controller that predates durable
runs rejects the registration. The agent registers with a single call, so the 400 is not retried and
the agent exits; Kubernetes restarts it.

**Fix:** upgrade the controller first, then the agents. As an interim, set
`agent.config.durableRuns: false` (the agent then does not advertise `durable`). See
[Upgrading without failing runs](../operator-manual/kubernetes-integration.md#upgrading-without-failing-runs).

### An agent exits after an upgrade with `status=400` and `unknown capability: hostcompat`

**Symptom:** a new host agent that has a container runtime exits shortly after start and claims no
jobs. Its log ends with `permanent error, giving up retry` with `status=400` and
`error="response omitted"` (the agent discards the response body and the controller does not log
the rejection, so `unknown capability: hostcompat` appears only in the HTTP response).
Kubernetes agents are not affected: they do not advertise `hostcompat`.

**Cause:** the controller is older than the agent. Every host agent with a container runtime
advertises the `hostcompat` capability (whether or not any job sets `podTemplate.hostCompatible`),
and a controller that predates it rejects the registration. A 4xx is permanent, so the agent gives
up instead of retrying.

**Fix:** upgrade the controller first, then restart the agents (or let your service manager's
restart loop do it). See [Capabilities and routing](../operator-manual/agents.md#capabilities-and-routing).

### A run fails with `controller did not resolve podTemplate <name>; upgrade the controller`

**Symptom:** a run that names a template fails at once on a new agent, and the first line of its
log (the "System" entry) is:

```
controller did not resolve podTemplate golang; upgrade the controller
```

**Cause:** the agent received a claim that names a template but carries no snapshot of it. A
controller that predates the PodTemplate resource sends only the name. A new agent never builds a pod
from a name alone, so it fails the run. This can also happen to a run that was created before the
controller was upgraded and is claimed afterwards: its stored spec has no snapshot.

**Fix:** upgrade the controller (a controller that old also rejects the agent's registration, so
the agent normally never gets this far; see the previous entry). For a run created before the
upgrade, trigger a new run: it resolves the template at creation.

### A host agent run fails with `host agent cannot run this pod`

**Symptom:** a run fails on a host agent before any step starts, with a message like:

```
host agent cannot run this pod: podTemplate "deploy" sets serviceAccountName; the controller routes such runs to Kubernetes agents (is the controller older than this agent?)
```

**Cause:** the claim carries a pod that needs a Kubernetes agent (the reason names the first field),
and the host agent refuses to run it with that field silently ignored. The controller normally
routes such a run only to a Kubernetes agent, so this means the controller and agent disagree about
what a host agent honours, most often because the controller is older than the agent.

**Fix:** upgrade the controller. See [PodTemplate: which agent runs a
job](../user-guide/resources/pod-template.md#which-agent-runs-a-job-that-names-a-template).

## A host agent run fails with `claim pod image pull failed`

**Symptom.** A run on a host agent fails before any step starts, and the run log (step -1) shows one of:

```
claim pod image pull failed: pull image "myapp:latest": <runtime error>
claim pod image pull failed: image "myapp:latest" is not present after pull
```

**What it means.** Before creating any container, the agent pulls the claim pod's images. An image
whose reference has no digest and either no tag or the tag `latest` is pulled on **every claim**, even
when it is already on the host, and that pull failed. The first form carries the container runtime's
own error output after `exit status 1` (`pull access denied`, `manifest unknown`, `toomanyrequests`, a
network error; at most the last 4 KiB), so the cause is readable in the run log; the second
means the pull reported success but the runtime has no such image afterwards.

**Likely causes.**

- The image exists only on the host (built or loaded locally, never pushed) and is referenced as
  `:latest` or with no tag.
- The host is offline or cannot reach the registry (air-gapped host, proxy, DNS).
- The registry needs authentication the container runtime does not have (`docker login`).
- A rate limit, typically Docker Hub for an untagged sidecar such as `redis` or `postgres`
  (`toomanyrequests`).

**Fix.** Use a tag other than `latest`, or pin the image by digest: such an image is pulled only when
it is missing from the host. For an image that is only local, push it to a registry the agent can
reach (or a mirror) and reference it there. For auth or rate limits, log the runtime in to the
registry, use a mirror, or switch to a tag. Run `docker pull <image>` (or `podman`/`nerdctl`) as the
agent's user on the agent host to reproduce. See
[Migrating: host agent claim-pod behaviour](../operator-manual/migrations/2026-11-20-host-claim-pod-parity.md).

## A host agent run fails with `claim pod image pull exceeded podPullTimeout`

**Symptom.** A run on a host agent fails before any step starts, and the run log (step -1) shows:

```
claim pod image pull exceeded podPullTimeout (30m0s)
```

**What it means.** Before creating any container, the agent pulls every image of the claim pod
(the pause image, the runner image and each `podTemplate` image). That pull did not finish within
`podPullTimeout`. Images tagged `:latest` or with no tag are pulled on every run, so a slow registry
affects every such run, not just the first.

**What to check.** Registry reachability and speed from the agent host, the size of the images (a
multi-gigabyte image on a slow link can exceed the default), and registry rate limits or auth
prompts that stall the pull. Run `docker pull <image>` (or `podman`/`nerdctl`) on the agent host to
time it.

**Fix.** Pin large images to a tag or digest so they are pulled only when missing, pre-pull them on
the host, use a closer mirror, or raise the limit with `--pod-pull-timeout` /
`UNIFIED_AGENT_POD_PULL_TIMEOUT` / `podPullTimeout` (a Go duration such as `1h`; a non-positive or
unset value means the 30m default). A cancelled run does not produce this message; see the
[agents guide](../operator-manual/agents.md#job-isolation-on-the-standard-agent-claim-pod).

## A host agent run fails with `claim pod start exceeded podStartTimeout`

**Symptom.** A run on a host agent fails before any step starts, and the run log (step -1) shows:

```
claim pod start exceeded podStartTimeout (5m0s)
```

**What it means.** The images were already local, but creating and starting the claim pod's
containers did not finish within `podStartTimeout`. The agent removes the containers it had created.

**What to check.** The container runtime's storage driver: `vfs` (or an unaccelerated
`fuse-overlayfs`) copies every layer on container creation and can take minutes for large images;
`overlay2` or native overlayfs is much faster. Also check disk I/O pressure and an overloaded or hung
container daemon (`docker info`, daemon logs).

**Fix.** Switch the runtime to a faster storage driver, or raise `--pod-start-timeout` /
`UNIFIED_AGENT_POD_START_TIMEOUT` / `podStartTimeout` (a Go duration such as `10m`; a non-positive or
unset value means the 5m default). On the Kubernetes agent the equivalent setting is
[`podStartTimeout`](../operator-manual/kubernetes-integration.md), which also covers the image pull.

## A host agent run fails with `spec.volumes cannot be combined with podTemplate.reuse`

**Symptom.** A run on a host agent fails before any step starts, and the run log (step -1) shows:

```
spec.volumes cannot be combined with podTemplate.reuse: a reused pod keeps the volumes it was created with, which contradicts a volume's lifecycle
```

**What it means.** The job sets both `podTemplate.reuse: true` and `spec.volumes`. A pooled claim pod
keeps the mounts it was created with, so it cannot serve runs that mount different volumes. The
Kubernetes agent rejects the same combination.

**Fix.** Remove `reuse: true`, or move the data off `spec.volumes`.

## A host agent logs `reused claim pod could not be prepared; creating a fresh one`

**Symptom.** The agent log (Info) shows `reused claim pod could not be prepared; creating a fresh one`
with an `error` attribute, and the run starts slower than a pooled run normally does.

**What it means.** The run was about to reuse a pooled claim pod, but emptying its workspace or
re-applying its `fsGroup` failed, or the container runtime could not report the sidecars' log times.
The agent removed that pod and started a fresh one, so the run itself is not affected.

**What to check.** The `error` attribute. A pause image without `rm`, or a runtime whose log driver does
not support `docker logs` (for example `none`), makes every reuse attempt fall back. See [Claim-pod
pool](../operator-manual/agents.md#claim-pod-pool-podtemplatereuse).

## A host agent is not claiming: `free disk space below minimum, skipping claim`

**Symptom**

Runs sit `Queued` although an agent that matches them is connected and heartbeating, and that agent's
log says, once when the agent starts declining (with a reminder at most once a minute while it
stays blocked, and an `INFO` line, `free disk space is no longer below minimum, claiming again`,
when it recovers):

```
level=WARN msg="free disk space below minimum, skipping claim" freeBytes=4203003904 thresholdBytes=5368709120 minFreeDisk=1% thresholdPercent=1 totalBytes=536870912000
```

On `/metrics` the agent shows:

```
unifiedcd_agent_claim_blocked_by_disk{agent="build-agent-01"} 1
```

**Cause**

The free space on the agent's **workspace** filesystem (`workspaceDir`) has dropped below its
`minFreeDisk`, so the agent declines to claim anything until space frees up. `minFreeDisk` is on by
default at `1%` of the filesystem, so you do not have to have set it. Nothing is deleted and no run
fails; the queue just stops draining on that agent. The line tells you the numbers: `freeBytes`
against `thresholdBytes` (the threshold resolved to bytes), `minFreeDisk` is the configured form
and, for a percentage, `thresholdPercent` and `totalBytes` show how it was resolved.
`unifiedcd_agent_workspace_filesystem_free_bytes` against `unifiedcd_agent_min_free_disk_bytes`
shows the same on `/metrics`; the value is reported with the agent's 15s heartbeat, so it can trail
the log line by up to that long.

**How to tell the workspace gate from the volume gate.** The workspace gate stops *all* claiming and
is logged as above, with `unifiedcd_agent_claim_blocked_by_disk` at `1`. The volume gate only keeps
back runs that mount the low volume, is logged as `volume below minFreeDisk, not claiming runs that
mount it` and shows as `unifiedcd_agent_volume_claim_blocked{volume="..."} 1`; see [Run stays Queued:
the volume it mounts is below
`minFreeDisk`](runs-and-scheduling.md#run-stays-queued-the-volume-it-mounts-is-below-minfreedisk).
If only some jobs wait, it is the volume gate.

If the metric `unifiedcd_agent_claim_blocked_by_disk` is `0`, the agent is not declining because of
disk: look at labels, concurrency and volumes instead ([Run stays `Queued`
forever](runs-and-scheduling.md#run-stays-queued-forever)). If the series is absent, the agent is a
Kubernetes agent (which has no workspace gate), is not alive, or predates the metric, so its absence
says nothing about disk. If `unifiedcd_agent_min_free_disk_bytes` is `0`, `minFreeDisk` was set to
`0` / `off` and this check is disabled: a full disk will fail runs instead of pausing claims. (It is
omitted, not `0`, in the first seconds after start while a percentage cannot be resolved yet.)

**Fix**

Free space on the filesystem that holds `workspaceDir`: remove workspaces a crashed run left behind,
prune container images and stopped claim containers, or enable `workspaceRetentionDays`
(see [Operations Guide: Workspace and Claim-Container
Hygiene](../operator-manual/operations.md#workspace-and-claim-container-hygiene)). The agent resumes
claiming on its own at the next check, and `unifiedcd_agent_claim_blocked_by_disk` returns to `0`. If
the threshold itself is too high for this disk (a `1%` default that is larger than the room you
actually keep free, or an absolute value copied from a bigger host), lower it or set `minFreeDisk:
0` and restart the agent; see [Operations: Choosing a
threshold](../operator-manual/operations.md#choosing-a-threshold). If you see `free disk space check
failed, proceeding with claim` instead, the agent could not measure the filesystem and kept
claiming; check that `workspaceDir` exists and is readable.

If the agent fails at startup with `UNIFIED_AGENT_MIN_FREE_DISK: invalid minFreeDisk "..."` (or
`--min-free-disk: ...`, or a `minFreeDisk` error from the config file), the value is malformed:
use a percentage (`1%`), a size (`10GiB`), a byte count or `off`. See the [migration
note](../operator-manual/migrations/2026-10-23-disk-gating-defaults.md).

## A host agent refuses to start: `headerCommands[N] (Header): command "x" not found`

**Symptom**

The host agent exits at startup with `agent config <path>: headerCommands[N] (Header): command "x" not found` (for example `headerCommands[0] (X-Goog-Iap-Jwt-Assertion): command "gcloud" not found`). Other config errors from this feature read `headerCommands[N]: ...` (for example `duplicate header`, `... is reserved and cannot be configured`) or `headerCommands[N] (Header): prefix must not contain a line break or NUL byte`.

**Cause**

At startup the agent checks that the first word of every `headerCommands[].command` resolves to an executable on the agent's `PATH`. The agent's `PATH` is the one of its service (systemd unit, Windows service), which is often shorter than your login shell's. It does not start a half-working agent that could never reach the controller.

**Fix**

Install the tool for the account that runs the agent, give the command an absolute path (`["/usr/local/bin/gcloud", ...]`), or set `PATH` in the service environment. Restart the agent. See [Configuration: host agent](../reference/configuration.md) and [Controller behind an authenticating proxy](../operator-manual/authenticating-proxy.md).

## A host agent cannot reach the controller: `header X: command "y" failed`

**Symptom**

The agent log shows one of these when it contacts the controller (it then retries with the normal backoff, and the command runs again on the next attempt), or the agent exits at startup on a first or cloud enrollment:

- `header X: command "y" failed: exit status N`
- `header X: command "y" timed out after 30s`
- `header X: command "y" produced empty output`
- `header X: command "y" output contains a line break or NUL byte`

**Cause**

The `headerCommands` command ran and failed. `X` is the header and `y` the command's first word only: arguments and output are never logged. Typical causes are an expired or missing credential for the account that runs the agent (for example `gcloud` not logged in), a command slower than its `timeout` (default 30s), a command that prints nothing, or one that prints more than one line (for example a progress message on stdout).

**Fix**

Run the same command by hand as the agent's OS user and fix what it prints: stdout must be exactly one line holding the credential, and diagnostics must go to stderr (the agent passes the command's stderr through to its own). Raise `timeout` if the command is legitimately slow, but keep it well below the 30 second identity-resolution budget on a first enrollment. A persistent failure on a first enrollment makes the agent exit, so run it under a supervisor.

The same failure on the CLI is described in [CLI header command errors](controller-and-database.md#cli-header-command-errors).

## A host agent gets 401 from the proxy and the log says nothing about the unified-cd token

**Symptom**

Agent requests fail with `401` although the agent's credential was not revoked, for example after the proxy's credential changed.

**Cause**

A `401` from an authenticating proxy looks the same as a `401` from the controller for a revoked unified-cd token. After a 401 the agent re-runs its header commands, and replays the request once, only if the cached command value is older than 60 seconds; a fresher value is assumed good, so a wrong credential is not re-minted more than once a minute.

**Fix**

Tell the two apart: run the `headerCommands` command by hand as the agent's user and check that the proxy accepts its output (for example with `curl -H "Header: value" <controller URL>/healthz`), and look in the proxy's own logs (for IAP, the request log shows the rejected credential). If the proxy lets the request through and the controller still answers 401, the unified-cd credential is the problem; see [Agent request returns `agent identity mismatch`](#agent-request-returns-agent-identity-mismatch) and re-enroll the agent.
