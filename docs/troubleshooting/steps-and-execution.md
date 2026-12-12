# Steps and Execution

## Run fails with `dynamic secret name must be resolved from a parameter before execution`

**Symptom**

A run fails before any step starts with:

```
dynamic secret name must be resolved from a parameter before execution
```

**Cause**

The job selects a secret name from a runtime value such as `.Steps`, `.Matrix`,
or `.Foreach`. The controller must know the literal secret names before an
agent claims the run so it can authorize only those secrets.

**Fix**

Pass a literal secret name through a Job parameter, a JobTemplate default, or
`uses.with`, then reference it as `{{ index .Secrets .Params.token_secret }}`.
Do not derive the secret name from a normal step output or another runtime
value.
Do not work around the validation by assigning `.Secrets` to a variable or
passing it through `or`, `and`, `with`, `range`, a pipeline, or a named
template. Rewrite the job so the secret name is a literal `with:` value that
feeds the exact `index .Secrets .Params.NAME` form.

## A step is refused because a value contains a secret value

**Symptom**

A `call:`, `cache:` or `matrix`/`foreach` step fails on any agent (host or Kubernetes, durable or not).
The run's System log (step index -1) shows one of:

```
unified-cd: step "deploy": call param "key" contains a secret value of this run; refusing to use it because it would be stored outside the run's secret store (the value is not shown)
unified-cd: step "build": cache key contains a secret value of this run; refusing to use it because it would be stored outside the run's secret store (the value is not shown)
unified-cd: step "build": cache path contains a secret value of this run; refusing to use it ...
unified-cd: step "build": cache restoreKeys contains a secret value of this run; refusing to use it ...
unified-cd: matrix expansion for step "deploy": dimension "env" contains a secret value of this run; refusing to use it ...
```

The message names the field and never contains the secret.

A job that writes `{{ .Secrets.NAME }}` directly in a cache `key`, `path` or `restoreKeys` entry, or in a
`matrix`/`foreach` source, never gets this far: it is rejected when applied with
`cache.key must not reference {{ .Secrets.* }}` (or `cache.path`, `cache.restoreKeys[<n>]`, `foreach.in`,
`matrix.<dimension>`). The same message fails the claim of a run whose stored job predates the rule. Such a
secret is not fetched for the run unless an `env:` or `run:` of the job also references it (only those
two fields declare a secret dependency; the same is true of `outputs:` and `uses.with`, where
`{{ .Secrets.NAME }}` renders empty), so without the rejection the field would render empty.

**Cause**

The expanded value contains the value of one of the run's secrets, taken from a step output that holds a
secret (step outputs are kept unfiltered inside the run). These values do
not stay in the run: a `call:` parameter is stored with the child run (its params, display name and
metrics) in the clear; a cache key is stored in the audit log and in the cache entry's metadata in object
storage; a matrix value becomes part of the step's name and variant in reports, outputs and metrics labels.
The agent refuses them rather than masking them, because a masked key or parameter would mean something else.

Detection matches the secret's exact value and a few encodings (see [Automatic Log
Masking](../user-guide/secrets.md#automatic-log-masking)), so a refusal can look unrelated to the secret:

- A short secret matches any value that contains the same characters: with a secret whose value is `42`,
  the key `node-v42` is refused.
- A key derived from a hash or other generated text, such as `go-{{ hashFile "go.sum" }}`, is refused at
  random when the generated text happens to contain a short secret (a 64-character hex hash contains a given
  two-character secret about one time in five). It then passes or fails as the file changes; renaming the key
  does not help.
- A secret whose value also appears in non-secret configuration (a `vars` or `params` value, or a literal in
  the job) is refused wherever that configuration is used in one of these fields, whatever its length.
- For a multi-line secret, each line of at least four bytes counts as the secret.

A value derived from a secret in another form (for example the base64 of `user:password`) is not detected.

**Fix**

Take the secret out of the field (and remove any `{{ .Secrets.* }}` that apply rejected). Key the cache on something that is not secret, such as a lock-file hash, a
`vars` value or a `params` value; drive a `matrix` from non-secret values. To give a child job a credential,
pass the secret's *name* as the parameter and let the child job read it as a secret. If the refusal comes
from a short secret matching part of an unrelated value or from a generated key, stop referencing that secret
in this job (renaming a hash-derived key does not help); for a typed key or parameter, change it so it does
not contain the secret's characters.

## A durable run fails because a secret would be stored in the run journal

This is the second line of defence behind the refusal above. The agent refuses a `cache:` key or path and a
`matrix` value that contains a secret when it expands them, so a durable run normally fails with the
messages in [the previous entry](#a-step-is-refused-because-a-value-contains-a-secret-value) and never
reaches the journal.

**Symptom**

A run on a Kubernetes agent with durable runs fails, and the run's System log (step index -1) shows:

```
run journal failure: a journaled value contains a secret value; durable runs cannot store secret values in the run journal (journal key "<key>"; remove the secret from it)
```

This generic message is now only a fallback: it appears for a journaled payload type that has no list of
the strings that come from templates, and for which the journal therefore checks every string. (The
payload types for a `cache:` restore and a `matrix` expansion produce a more specific start, `cache key or
path contains` and `matrix values contain`, but the agent-side refusal stops those values before they get
there.) The message never contains the secret itself. Error text of a failed step is not refused: it is
stored with the secret masked as `***`.

**Cause**

A durable run records the values its templates compute in the run's journal in the controller database, so
that another agent can take the run over. The journal never stores a secret value. Nothing was stored, and
the run fails rather than being retried or handed to another agent. The same job on a host agent, which
keeps no journal, has no journal check (but the agent-side refusal above still applies).

**Fix**

Remove the secret from the template that computes the value, as described in the previous entry. If you
see this message for a payload you did not expect, report it as a bug.

## Job isolation

Jobs are isolated by default (see [Job Isolation: `native` and the claim
pod](../user-guide/writing-jobs/isolation-and-containers.md#job-isolation-native-and-the-claim-pod)); most of the failures below are an
isolation setup gap surfacing as a run failure.

### Run fails immediately: "isolated job requires a container runtime"

**Symptom**

A run fails immediately — no step ever starts — with a **System** log line (`stepIndex -1`):

```
isolated job requires a container runtime (docker/podman/nerdctl); mark the job native: true or route it via agentSelector
```

**Cause**

The job is isolated (no `spec.native: true`) and was claimed by a standard agent whose host has
none of docker, podman, or nerdctl installed. An isolated job needs a container runtime to build
its claim pod; without one, the agent fails the run immediately instead of silently running the
steps on the host (`internal/agent/agent.go`).

**Fix**

- Install docker, podman, or nerdctl on the agent host, or
- Add `spec.native: true` to the job if it's meant to run as host processes, or
- Route the job to an agent that has a runtime via `agentSelector`.

### Run fails immediately: "native execution is disabled on this agent"

```text
native execution is disabled on this agent (disableNative / --disable-native); route the job to an agent that allows native execution, or remove native: true so it runs isolated
```

The job has `spec.native: true` and was claimed by a standard agent started with
`--disable-native` (`UNIFIED_AGENT_DISABLE_NATIVE=true`, or `disableNative: true` in its config).
Such an agent does not advertise the `native` capability, so this only happens with stale routing.
Remove `native: true` so the job runs isolated, or run it on an agent that allows native
execution. See [Disabling native execution](../operator-manual/agents.md#disabling-native-execution).

An agent that exits at startup with `native execution is disabled (disableNative) and no container
runtime is available` has no capabilities left: install a container runtime or drop the setting.

### Agent log: "no native shell", or a native run fails with "no native shell (bash) was found"

```text
WARN no native shell: this agent will not run native (host process) jobs; ...
native execution is unavailable on this agent: no native shell (bash) was found at startup; ...
```

At startup the agent looks for Git Bash (Windows) or `bash` on `PATH` (Linux/macOS). When none is
found it keeps running, drops `native` from its capabilities and serves isolated jobs only, so
`native: true` jobs queue until an agent with a shell exists. Install Git for Windows (or bash) and
restart the agent. The Windows WSL launcher (`System32\bash.exe`) does not count. If the agent
exits with `no native shell (bash) and no container runtime are available`, it has nothing to run:
install either one. See [Native shell not found](../operator-manual/agents.md#native-shell-not-found).

### Run fails immediately on Kubernetes: "native: true jobs are host-only"

**Symptom**

A run fails immediately with:

```
native: true jobs are host-only; the k8s agent cannot run them
```

**Cause**

The job sets `spec.native: true`, but it was claimed by a k8s-agent. `native` opts a job out of
containerization entirely, and the k8s-agent has no concept of running outside a Pod, so it
cannot honor that (`internal/k8sagent/agent.go`).

**Fix**

Route `native: true` jobs away from k8s-agents (and toward host agents with the tools the job
needs) via `agentSelector`.

### Run fails immediately on Kubernetes: "k8s: job pod policy: ..."

**Symptom**

A run on a Kubernetes agent fails at once, before any step runs, and the first line of its log (the
"System" entry) starts with `k8s: job pod policy:`. No Pod was created. Example (one line in the log):

```
k8s: job pod policy: the job's podTemplate sets 2 field(s) this agent does not allow: podTemplate.spec.containers[1].securityContext.privileged (container "docker"): privileged: true (allow with jobPodPolicy.allowPrivileged: true in the k8s-agent config); podTemplate.spec.volumes[0].hostPath (volume "root"): a hostPath volume ("/" on the node) (allow with jobPodPolicy.allowHostAccess: true in the k8s-agent config). Controller-declared PodTemplates are checked by podTemplatePolicy; see "Job Pod field policy" in docs/operator-manual/kubernetes-integration.md
```

**Cause**

The job's own `podTemplate` (an inline `spec` or an `override` patch) sets Pod fields that this
agent's `jobPodPolicy` does not allow. By default a Kubernetes agent refuses a ServiceAccount, host
access, `privileged` and other privilege, `Unconfined` profiles, `nodeName`, Kubernetes Secrets,
PersistentVolumeClaims, and any field it has not classified. See [Job Pod field
policy](../operator-manual/kubernetes-integration.md#job-pod-field-policy) for the full tables.

**Fix**

Read every violation: each gives the field path, what it does and an `allow with` hint. The text
`(no k8s-agent setting allows this)` means no setting allows it and the field must be removed (for
example a mount of the sidecar's credential volumes, or a `podTemplate.workspace.mountPath` /
absolute `spec.volumes` `mountPath` such as `/usr/local/bin` that is on, inside or above a system
directory: choose a path like `/workspace`; a backslash in a `mountPath` is read as `/` there and
is also rejected by `apply`). `hostAliases`, `dnsPolicy` and `dnsConfig` are
opt-in through `allowPodSpecFields`.

- **Job author:** remove the field from the job. You cannot allow it from the job.
- **Operator:** either add the named setting to the `jobPodPolicy:` block of the k8s-agent config
  and restart the agent (for example `allowPrivileged: true`, or `allowSecrets: ["db-password"]`),
  or move the content into a [PodTemplate](../user-guide/resources/pod-template.md) and have the
  job reference it with `podTemplate.name`. A PodTemplate is not checked by `jobPodPolicy`, but by
  the agent's `podTemplatePolicy`, which you configure separately (see the next entry). Allowing a
  field widens what every `developer` can do on that agent, so prefer a template or a separate,
  dedicated agent for privileged work.

If a name you listed is rejected when the agent starts, see [Startup
validation](../operator-manual/kubernetes-integration.md#job-pod-field-policy).

### Run fails immediately on Kubernetes: "k8s: pod template policy: ..."

**Symptom**

A run that names a [PodTemplate](../user-guide/resources/pod-template.md) fails at once on a
Kubernetes agent, before any step runs, and the first line of its log (the "System" entry) starts
with `k8s: pod template policy:`. No Pod was created. Example (one line in the log):

```
k8s: pod template policy: PodTemplate "deploy" sets 1 field(s) this agent does not allow: PodTemplate "deploy".spec.template.serviceAccountName: selects ServiceAccount "ci-deployer" (allow with podTemplatePolicy.allowServiceAccounts: ["ci-deployer"] in the k8s-agent config); see "Pod template policy" in docs/operator-manual/kubernetes-integration.md
```

**Cause**

The template sets Pod fields that this agent's `podTemplatePolicy` does not allow. A
Kubernetes agent checks the whole template, not only what a job adds, and the default is the most
restrictive policy: no ServiceAccount, host access, `privileged`, Secrets, PersistentVolumeClaims
and so on. A missing `podTemplatePolicy:` block in the agent config therefore refuses every
template that sets a `serviceAccountName`. See [Pod template
policy](../operator-manual/kubernetes-integration.md#pod-template-policy).

**Fix**

Each violation gives the field path and an `allow with` hint. The text `(no k8s-agent setting
allows this)` means no setting allows it and the field must be removed from the template.

- **Operator:** add the named setting to the `podTemplatePolicy:` block of the k8s-agent config
  and restart the agent (with the Helm chart, `agent.config.podTemplatePolicy`), or edit the
  template and re-apply it. New runs use the new template; a run that already exists keeps the
  definition it was created with, so trigger a new run (a replay would reuse the old definition).
- **Job author:** you cannot allow it from the job; ask the operator.

The same fields in a job's own `podTemplate` are checked by `jobPodPolicy` instead; see the
previous entry.

### Run fails: "k8s: failed to create Pod: ... violates PodSecurity "baseline:latest""

**Symptom**

A run on a Kubernetes agent fails when its Pod is created, with an error like:

```
k8s: failed to create Pod: pods "ucd-run-..." is forbidden: violates PodSecurity "baseline:latest": privileged (container "docker" must not set securityContext.privileged=true)
```

This is not the `k8s: job pod policy:` or `k8s: pod template policy:` error: the agent policies
allowed the Pod and the API server refused it.

**Cause**

The shipped `ci` namespace (`jobNamespace.podSecurity` in the Helm chart, rendered from [`job-namespace.yaml`](https://github.com/eirueimi/unified-cd/blob/main/charts/unified-cd/templates/job-namespace.yaml)) enforces Pod Security
`baseline` (`pod-security.kubernetes.io/enforce: baseline`). It refuses privileged containers,
`hostPath`, host namespaces, `Unconfined` seccomp/AppArmor profiles and similar, **whatever the
agent config says**, and it applies to PodTemplates too. A PodTemplate with a
Docker-in-Docker container (`privileged: true`) and
`templates/buildkit-rootless-build-push.yaml` (`Unconfined`) are examples.

**Fix**

- Preferred: give those jobs a separate agent and a separate namespace that does not enforce
  `baseline`, and keep the shipped `ci` namespace strict.
- Or relabel the job namespace to admit what the workload needs, for example
  `kubectl label namespace ci pod-security.kubernetes.io/enforce=privileged --overwrite`. This lifts
  the check for every job in that namespace.
- Or remove the privileged setting from the template.

See [Job Pod field policy](../operator-manual/kubernetes-integration.md#job-pod-field-policy) and the
[migration note](../operator-manual/migrations/2026-10-26-k8s-job-pod-field-policy.md#the-ci-namespace-now-enforces-pod-security-baseline).

### Step fails: container "unified-artifact" is reserved for the agent's artifact sidecar

**Symptom**

`unified-cd apply` fails, or a run fails before any step runs, with one of:

```
spec.steps[0] (upload): container "unified-artifact" is reserved for the agent's artifact sidecar, which holds the object-store credentials; steps cannot run in it. Use the primary container "job" or a container declared in podTemplate
```

```
spec.steps[1] (setup): container "ucd-shim" is the agent's ucd-sh installer init container, which has exited before any step runs; steps cannot run in it. Use the primary container "job" or a container declared in podTemplate
```

```
k8s: step "upload" targets container "unified-artifact", which is reserved for the agent (the artifact sidecar holds the object-store credentials; ucd-shim has exited before steps run); no step may run in it. Re-apply the job with container: "job" or a podTemplate container
```

The first two come from `apply` (or, for a step that arrives through a `uses:` template, from the
run's System log when the controller resolves the template). The third is the Kubernetes agent
refusing a job that was stored before the check existed.

**Cause**

A step has `container: unified-artifact` or `container: ucd-shim`. The artifact sidecar holds the
object-store credentials, so no step may run job code in it, and the shim init container has
already exited. Only `job` and containers declared in the `podTemplate` are valid targets.

**Fix**

Change the step to `container: job` (or remove `container:`), or to a container declared in
`podTemplate`. For a job stored before the upgrade, edit it and `apply` it again. A step that comes
from a `uses:` template needs the template (or the `uses:` entry's own `container:`) fixed. See the
[migration note](../operator-manual/migrations/2026-10-26-k8s-job-pod-field-policy.md#reserved-step-targets).

### Run fails with `prepare workspace failed: clean workspace ...`

**Symptom**

A run fails before its first step, and the run's own log (and the agent log) carries:

```
prepare workspace failed: clean workspace /data/ws/working0/my-job: ... (cleanup container: ...)
```

with a preceding agent-log WARN `workspace clean failed; retrying via cleanup container`. On the
Kubernetes agent, a run on a **reused** Pod (`podTemplate.reuse: true`) fails with:

```
k8s: could not clear the reused Pod's workspace: ...
```

**Cause**

Every ordinary workspace is emptied before every run, so a run never starts on another run's
files. When emptying fails the run fails too: it used to warn and proceed on the dirty directory.
The usual cause is **files owned by another user** that a container wrote into the
bind-mounted workspace: root-owned files from a rootful docker container, or files a job's
`securityContext.runAsUser` wrote as another UID (a subordinate UID under rootless podman). The
(usually non-root) agent process cannot remove either. The agent retries
through a throwaway root cleanup container (the pinned image
`docker.io/library/busybox:1.36@sha256:73aaf090f3d85aa34ee199857f03fa3a95c8ede2ffd4cc2cdb5b94e566b11662` with the directory mounted), and
the run fails only if that also fails (no container runtime reachable, the image cannot be pulled,
the directory is on a filesystem the container cannot see). A reused Kubernetes Pod whose
workspace cannot be cleared is deleted rather than returned to the pool.

(The `.ucd-mode` marker file that earlier agents kept in every workspace, and the reset of the
directory when a job flipped between `native` and isolated, no longer exist for ordinary
workspaces. A volume used as the workspace is different: see [Run fails: volume was last used by
a native/isolated run](#run-fails-volume-was-last-used-by-a-nativeisolated-run).)

**Fix**

- Run **rootless podman** on the agent host: the container's root maps to the agent's own user, so
  leftovers from a job that ran as root are the agent's own files. This does not cover a job that
  sets `securityContext.runAsUser`: its files belong to a subordinate UID the agent cannot remove,
  and only the root cleanup container (above) can. A pod-level `securityContext.fsGroup` makes the
  files group-owned, so the job itself can reuse them, but the agent still relies on the fallback.
- With rootful docker, delete the affected `working<N>/<job>` directory by hand with elevated
  permissions and re-trigger the run, and make sure the agent host can pull the pinned cleanup image
  (`docker.io/library/busybox:1.36@sha256:73aaf090f3d85aa34ee199857f03fa3a95c8ede2ffd4cc2cdb5b94e566b11662`) or has it
  preloaded (an air-gapped host must load it). See [Workspace lifecycle](../operator-manual/agents.md#workspace-lifecycle).

### Stray `ucd-sh pause` containers on an agent host after an agent crash

**Symptom**

`docker ps` (or `podman ps`) on an agent host shows pause and/or sidecar containers still running
`/.ucd/ucd-sh pause` long after the runs that created them finished — typically noticed after the
agent process was killed, OOM'd, or the host rebooted. (Older agent versions ran `sleep infinity`
instead — same symptom, different command.)

**Cause**

Claim pod containers are long-lived (`/.ucd/ucd-sh pause`, not `--rm`) and are torn down by the agent
itself when a claim finishes; if the agent exits ungracefully mid-claim, that teardown never runs. The
host agent labels its containers and removes its own leftovers with a startup sweep, so a crash is
normally cleaned up the next time the same agent starts. See
[Crash-orphaned claim containers](../operator-manual/agents.md#crash-orphaned-claim-containers).

**Fix**

Restart the agent with the same agent ID: the sweep removes the containers labelled with it. Containers
that persist after that are either from an agent that never restarted under that ID (decommissioned, or
renamed), or were created by a version from before the labels existed (they carry no labels and are never
swept). Remove those by hand, for example with `docker ps -a --filter label=unified-cd/agent-id=<id>`
for the first case and the `ancestor=<pauseImage>` filter described in the linked section for the
second.

---

## A run waits for a volume another run holds

**Symptom**

A run that mounts a [named volume](../user-guide/writing-jobs/volumes.md) is claimed but runs no
steps. Its own log (the run-level "System" stream) has one line, and the agent holds the run in a
concurrency slot until it ends:

```
waiting for volumes ["unity-main"] and paths [], which another run on this agent is using
```

On a Kubernetes agent the line is:

```
waiting for volumes [["unity-main"]], which another run is using
```

**Cause**

An `exclusive` volume is held by one run at a time, and a native job's absolute `mountPath` is held
agent-wide, whatever the volume's mode. The controller avoids handing an agent a run for a volume it
reports busy, but it cannot be exact, so a claimed run can still wait: it holds a slot, and nothing
is wrong. It starts when the holder ends. Cancelling the waiting run frees its slot; so does the
agent draining, which fails the waiting run with `run abandoned: the agent is draining and the run
was still waiting for its volumes`.

**Fix**

- Wait, or add copies: declare several volumes and list them as candidates in the job
  (`name: [go-cache-1, go-cache-2]` with `as:`), so concurrent runs each get a free one.
- If the volume is only a cache, declare it `shared`.
- A native run with an **absolute** `mountPath` waits for the path even when copies are free:
  candidate lists help a native run only for relative mount paths.

## A run waits and the agent logs "volume assignment search abandoned"

**Symptom**

A run that mounts several [named volumes](../user-guide/writing-jobs/volumes.md) is claimed but runs
no steps, even though the volumes it names are free. The agent logs a warning once per such run
(on a Kubernetes agent the same line is also written to the run's own log):

```
volume assignment search abandoned after 20000 nodes for a job with 12 volume entries; the run will wait instead of starting. Reduce the number of volume entries, or make each entry's candidate list name enough distinct volumes
```

**Cause**

To give every volume entry its own volume, the agent searches the candidate lists. When some group
of entries names fewer volumes between them than there are entries in the group (for example, eleven
entries that all list the same ten volumes), no assignment exists, and proving that by search takes
exponentially longer with each added entry. The search is capped so that one job cannot hold up
every other claim on the agent; when the cap is hit, the run is held back rather than started on a
guess. It never aliases two entries onto one volume in that case. Such a run typically waits until
it is cancelled or times out, because the search is repeated on every retry and gives up the same
way.

**Fix**

Make the job satisfiable: give each group of entries enough distinct candidate volumes, or reduce
the number of entries. Cancel the waiting run to free its slot.

## A volume stays held after its run crashed

**Symptom**

On a Kubernetes agent, runs that mount an `exclusive` volume log `waiting for volumes [[...]], which
another run is using` for a few minutes after the run that held it crashed or its Pod was deleted,
and then proceed on their own. The PVC carries the annotation `unified-cd/volume-held-by: <run id>`.

**Cause**

The holder's run ID is recorded on the PVC before its Pod is created and cleared once the Pod has
been deleted. A holder that dies without clearing it blocks the volume until the lock is judged
stale: the lock is taken over once its run has **no live Pod**, which takes the two-minute grace
that protects a lock whose Pod is still being created plus the Pod garbage-collection cadence.
**Expect up to about three minutes.**

**Fix**

Nothing: it clears itself. Do not remove the annotation by hand while a Pod of that run still
exists. The takeover is logged as `k8s: taking over a volume lock whose run has no live pod`.

## A run warns that a volume is also held by another agent process

**Symptom**

A run that mounts an `exclusive` volume on a host agent starts normally, but its log (the "System"
lines, shown before step 1) and the agent log carry:

```
volume "unity-main" is also held by another agent process (pid 4102 on build-host-1, run 7f3c..., since 2026-10-20T09:14:02Z). An exclusive volume is only exclusive within one agent process, so this run and that one may be using the same data at once. Give each agent its own workspaceDir (or its own explicit path for this volume), and start each agent ID once. This is a warning: the run continues. If no other agent is running on this directory (a crashed agent left the record), remove <wsBase>/.ucd-volume-locks/unity-main/4102-....json
```

**Cause**

`exclusive` is enforced by an in-memory table inside one agent process. A second agent process on
the same volume directory has its own table, so it hands the volume to a run while the first still
has it: two runs then share one checkout. The agent cannot prevent this, only notice it, through the
holder records it keeps in `<workspaceDir>/.ucd-volume-locks/<volume>/` (one small JSON file per
process that holds the volume, removed when the run ends). The usual causes are two agents on one
machine with the same `workspaceDir` (both default to `<workspaceDir>/volumes/<name>`), or one agent
ID started twice during a restart.

**Fix**

Stop the second process, or give each agent its own `workspaceDir` (the volume directory is
`<workspaceDir>/volumes/<name>`). If no other agent is running, the record is left over from a crash on another host or
a container with a changed hostname: remove the file the message names. A record of a process on
the same host that is no longer running is swept silently at startup and ignored at reservation, so
it never produces this warning.

## Run fails: volume was last used by a native/isolated run

**Symptom**

A run that uses a volume as its workspace (`mountPath: "."`) on a host agent fails with:

```
prepare workspace failed: volume "unity-main" was last used by a native run and this run is isolated: the agent will not reset a volume itself, because that would delete its contents. To keep the data, run the job as native again. To wipe the volume once and continue as isolated, set spec.cleanWorkspace: true on the job. The agent records the mode in <wsBase>/.ucd-volume-modes/unity-main; deleting that file also lets the run proceed without wiping
```

**Cause**

The agent records, in its own state directory and never inside the volume, whether each
workspace volume was last used by a `native` or an isolated run. Ordinary workspaces are simply
recreated; a volume is never reset by the agent because that would delete up to tens of
gigabytes. So a mode flip fails the run and names the three ways out.

**Fix**

- Run the job in the mode the volume was last used in (undo the `spec.native` change), or
- set `spec.cleanWorkspace: true` for **one** run to wipe the volume and continue in the new mode,
  then remove it (leaving it set wipes the volume on every run), or
- delete the marker file named in the message, to adopt the volume as it is. Do this when you know
  the contents are compatible with the new mode; a rootful container leaves root-owned files that
  break a later native run.

## Run fails: `already exists and was not created by this agent as a volume link`

**Symptom**

A `native: true` run fails before its first step:

```
volume mount failed: /home/ci/.cache/go already exists and was not created by this agent as a volume link, so it will not be replaced; remove or rename it, or choose a different mountPath
```

**Cause**

On a native run a volume is realised as a symlink, and an *absolute* `mountPath` is a symlink at
that host path. unified-cd never moves or deletes what it did not create, so if a real file or
directory sits there (for example the toolchain's own cache directory from before you mounted a
volume there) the run fails instead of replacing it. A stale link of the agent's own is
replaced silently; this message means the path holds something else.

**Fix**

Remove or rename the existing path on the agent host, or mount the volume at a different
`mountPath` (a relative one lives inside the workspace and cannot collide with anything).

## Run fails: `cannot link ... on Windows`

**Symptom**

A `native: true` run on a Windows agent fails:

```
volume mount failed: cannot link <link> to <target> on Windows: creating a symlink failed (...; it needs administrator rights or Developer Mode) and so did creating a directory junction (...; it needs an NTFS volume and a path without cmd.exe metacharacters)
```

**Cause**

A native volume mount is a symlink. On Windows, creating one needs administrator rights or
Developer Mode; the agent falls back to a directory junction, which needs an NTFS volume and a
path with no `cmd.exe` metacharacters (such as `&`, `^`, `%`). Both failed.

**Fix**

Enable Developer Mode (or run the agent with the symlink privilege), or put the volume's directory
(`<workspaceDir>/volumes/<name>`) and the workspace on an NTFS volume and rename any directory containing a metacharacter. The error
carries both underlying causes; read them.

## Run fails: volume is shared and cannot be mounted at the workspace root

**Symptom**

```
spec.volumes[0]: volume "go-cache" is shared and cannot be mounted at the workspace root (mountPath "."): several runs would work in one checkout with no exclusion. Declare it exclusive in its AgentVolume, or mount it at a subdirectory
```

(prefixed `volume mount failed: ` on a host agent, `k8s: ` on the Kubernetes agent).

**Cause**

`mode` lives in the volume's `AgentVolume`, which apply of the job does not consult; the same job
YAML is valid when the volume is declared `exclusive`. Several runs sharing one working tree would overwrite
each other.

**Fix**

Set `spec.mode: exclusive` on the volume's `AgentVolume` and apply it (agents pick the change up on
their next heartbeat; no restart), or mount the volume at a subdirectory (`mountPath: .ucd-cache/go`).
The mode switch is deferred while any run holds the volume: new claims do not get it until the
holder releases, and then it is offered with the new mode.

## A shared volume never binds (RWX unavailable)

**Symptom**

On a Kubernetes agent, a run that mounts a `mode: shared` volume fails after the pod start
timeout (default 5 minutes):

```
k8s: run pod did not become ready: waiting for Pod ucd-run-... to become Running: context deadline exceeded ...
```

and the volume's PVC (`<agentName>.<volume>`) is stuck `Pending`.

**Cause**

`mode: shared` requests a `ReadWriteMany` PVC, which only binds on a StorageClass that supports
RWX: in practice a network filesystem (NFS, CephFS, EFS, Azure Files, Longhorn). The agent creates
the PVC when the controller delivers the volume regardless; the cluster cannot bind it, so every Pod that mounts it stays
`Pending`.

**Fix**

- `kubectl -n <ns> describe pvc <agentName>.<volume>` shows the provisioner's reason.
- Set `storageClassName` on the volume to an RWX-capable class. The agent **does not change an
  existing PVC** (it logs a mismatch warning): delete the Pending PVC, then restart the agent so it
  is recreated.
- Or declare several `exclusive` volumes and list them as candidates in the job; the agent picks a
  free one. That gives the same parallelism without RWX, and a local-disk StorageClass is faster
  than a network filesystem for a Go module cache or a Unity `Library/`.

## Permission denied writing to a volume as a non-root user

**Symptom**

A step whose container runs as a non-root user fails writing into a mounted volume (on a standard
agent, also into the workspace or a volume that earlier root runs left root-owned):

```
mkdir: cannot create directory '/workspace/.ucd-cache/go/build': Permission denied
```

**Cause**

On Kubernetes, a freshly provisioned PVC is usually owned by root, and many storage provisioners do
not change that. A container that runs as a non-root user cannot write to it.

On a standard agent a volume root is a directory the agent user created, so a non-root container
cannot write to it either unless the job sets a `fsGroup`. A volume that earlier runs left with
root-owned files (a root container with no `securityContext`) causes the same error for a later run
that sets `runAsUser`. These are the same problems Kubernetes has, and the same field fixes both.

**Fix**

Set `securityContext.fsGroup` in the job's `podTemplate.spec` (or the agent's named template) to the
container user's group, so the volume is made group-writable when it is mounted (by the kubelet on
Kubernetes, by the agent on a standard agent):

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

A job that sets only the honoured `securityContext` fields (identity, `fsGroup` and the hardening fields) is not pinned to
Kubernetes: a standard agent that advertises `securitycontext` runs it, applying the group to the
workspace and every volume and repairing the ownership of root-owned leftovers (under the default
`fsGroupChangePolicy: Always`). Put `runAsUser` and `fsGroup` at the **pod** level, so files the
platform writes for the job (artifact downloads, cache restores) are owned by that user too. For a
volume of tens of GB add `fsGroupChangePolicy: OnRootMismatch` so the group is not rewritten on
every run.

**If it still fails on Kubernetes**, the storage driver may not apply `fsGroup`. Whether a PVC is
regrouped depends on the CSI driver's `fsGroupPolicy` (`File` always, `ReadWriteOnceWithFSType` only
with a filesystem type, `None` never), and `hostPath` and the `local-path` provisioner never
regroup. Check `kubectl get csidriver <driver> -o yaml`, or use a StorageClass whose driver
supports it. This is a cluster storage setting; unified-cd cannot change it.

## Run fails: `is not mapped by this agent's rootless container runtime`

**Symptom**

On a standard agent running a rootless container runtime, a run that sets `runAsUser`, `runAsGroup`,
`supplementalGroups` or `fsGroup` fails before any step starts:

```
runAsUser 100000 is not mapped by this agent's rootless container runtime (mapped container IDs 0-65535); use an ID within that range or run the job on a Kubernetes agent
```

**Cause**

A rootless runtime maps only a limited range of container IDs (typically 65536, from `/etc/subuid`
and `/etc/subgid`). Kubernetes would start the container with a UID above that range; the rootless
runtime cannot.

**Fix**

Use an ID inside the reported range, widen the agent user's `subuid`/`subgid` range, or pin the job
to a Kubernetes agent with `agentSelector: [kubernetes]`.

## Run fails: `container has runAsNonRoot and image will run as root`

**Symptom**

A run that sets `runAsNonRoot: true` fails before any container starts:

```
container has runAsNonRoot and image will run as root (container: job, image: alpine:3.20)
```

or `container has runAsNonRoot and image has non-numeric user (...), cannot verify user is non-root`.

**Cause**

`runAsNonRoot` is a safety check: no `runAsUser` is set (or it is `0`) and the image's own user is
root or a name that cannot be verified. Kubernetes refuses the same container, and so does the
standard agent.

**Fix**

Set a numeric non-zero `runAsUser` on the container or the pod, or use an image that declares a
numeric non-root `USER`.

## A securityContext job stays Queued: `container runtime cannot honour securityContext`

**Symptom**

A job that sets `securityContext` (identity, `fsGroup` or a hardening field) stays `Queued` with the unschedulable
warning, or runs only on Kubernetes agents. A standard agent's log has this warning at startup:

```
WARN container runtime cannot honour securityContext (<reason>); jobs that set securityContext will not be routed to this agent
```

**Cause**

A standard agent measures its container runtime once at startup. When a check fails (for example the
workspace directory is on a filesystem that does not honour the setgid bit, as a Windows or macOS
file-sharing mount often does), the agent does not advertise `securitycontext`, and the controller
will not give it a run that needs it, rather than letting it drop the fields silently.

**Fix**

Read `<reason>`, fix the cause (typically move `--workspace-dir` to a local filesystem), and restart
the agent: the probe runs once per process. See [Job isolation
notes](../reference/configuration.md#job-isolation-notes). An agent that predates the capability
also never claims these jobs; upgrade it.

## Agent exits after an upgrade: `permanent error, giving up retry` with `status=400`

**Symptom**

After upgrading a standard agent, it exits shortly after start. Its log ends with
`permanent error, giving up retry` and `status=400`, and it claims no jobs.

**Cause**

The controller is older than the agent. A controller that predates the `securitycontext`
capability rejects the registration with `400 unknown capability: securitycontext` (that text is
only in the controller's HTTP response body; the controller does not log it and the agent log shows only `status=400`). A 4xx is
permanent, so the agent gives up and exits instead of retrying.

**Fix**

Upgrade the controller first, then restart the agent (or let your service manager's restart
loop do it).

The same happens with `400 unknown capability: podtemplate` when the controller predates the
PodTemplate resource; see [An agent exits after an upgrade with `unknown capability:
podtemplate`](agents-and-enrollment.md#an-agent-exits-after-an-upgrade-with-status400-and-unknown-capability-podtemplate).
A new host agent against a controller that predates `hostcompat` fails the same way with `400 unknown
capability: hostcompat`; see [An agent exits after an upgrade with `unknown capability:
hostcompat`](agents-and-enrollment.md#an-agent-exits-after-an-upgrade-with-status400-and-unknown-capability-hostcompat).

## Step failed because its `if:` could not be evaluated

**Symptom**

A step gated with `if:` is reported **Failed** without running, later steps
are skipped, and the **run's own log** contains a `System` line like:

```
unified-cd: step "deploy": if: expression "{{ eq .Params.x \"y\" }}" compile error: ERROR: <input>:1:17: Syntax error: missing ':' at '"y"' — the condition could not be evaluated, so the step did NOT run and is reported Failed (fail closed)
```

The agent log carries the same reason as `if: condition eval failed, failing
step without running it` (both agents share the orchestrator, so the line is identical on the
host and Kubernetes agents).

**Cause**

`if:` expressions are **CEL**, not Go templates — unlike `run:`, `env:`, and
`outputs:` in the same job, which do use `{{ .Params.X }}`-style Go template
syntax. An expression that fails to compile or evaluate **fails closed**: the
step does not run, it is reported Failed, and the run fails (unless the step
sets `continueOnError`). Before this behaviour the step ran anyway — see the
[migration note](../operator-manual/migrations/2026-10-23-unevaluable-if-fails-step.md).

A *malformed* expression is caught earlier: `unified-cd apply` compiles every
`if:` against the same environment the agent uses and rejects the job with
`if: expression "..." does not compile`. What apply cannot catch is an
expression that compiles and then errors during evaluation — the commonest
cause being a `steps.X.outputs.Y` whose step or output was never set, which raises
`no such key` — or one
that only appears at run time because it came from a `uses:` template
(resolved after apply).

**Fix**

- Use valid CEL syntax, with lowercase variables and no `{{ }}` delimiters:
  ```yaml
  if: 'params.env == "production"'
  ```
  not:
  ```yaml
  if: '{{ eq .Params.env "production" }}'   # wrong — Go template, rejected at apply
  ```
- Check the spelling of every `steps.X.outputs.Y` reference: an undefined one
  fails the step. For `params` names, nothing validates the name at apply time —
  a param does not have to be declared under `spec.params.inputs` to reach a
  run (`--param`, a webhook `paramsMapping`, a schedule, and a `call:` step's
  `with:` all pass undeclared keys through), so a typo cannot be told apart
  from a legitimate pass-through reference. An undefined `params.X`, `vars.X` or
  `secrets.X` does **not** fail — it reads as the empty string, so the gate
  stays shut (the step is skipped), and the run's log gets a `System` line
  naming the key.
- After a run, check the run's log for `System` lines beginning
  `unified-cd: step "..."` — that is where a condition that did not mean what
  it says now reports itself.
- See [Job Reference: Conditional Execution (`if`)](../user-guide/writing-jobs/steps.md#conditional-execution-if)
  for the full CEL variable/function reference — this is especially important
  to verify for any `if:` gating a production deploy.

## A step's log shows `step panicked: ...`

**Symptom**

A step fails with a log line like:

```
step panicked: runtime error: invalid memory address or nil pointer dereference
```

(stream `stderr`), and the run is `Failed` (or, for a `continueOnError: true`
step, the step itself is `Failed` but the run continues).

**Cause**

Something inside the step's own execution path — the step body, template
expansion, or the underlying backend exec — panicked instead of returning a
normal error. The agent recovers the panic at the step boundary, writes the
panic value and stack into that step's own log (this line), and reports the
step `Failed`, honoring `continueOnError` exactly like a normal error would.
Only this run is affected: sibling concurrent runs on the same agent and the
agent process itself are unaffected — a panic here used to crash the whole
agent process (taking down every run it was executing), which is why this is
now caught at the step boundary rather than left to propagate.

**Fix**

Treat it like any other step failure: the panic message and stack trace in
the step's log point at the failing code path (a job's `run:` script, a
custom tool, or the like). Fix the underlying bug in whatever the step
invoked; there is no agent-side workaround needed once the run itself is
correctly reported `Failed` rather than stuck `Running`.

A rarer variant panics outside the step body itself — e.g. while preparing
the workspace, before any step started — and surfaces instead as the run
being failed with an `agent panic: ...` message (no per-step log line, since
no step ever ran). The cause and fix are the same: something panicked, the
agent turned it into a normal Failed outcome instead of crashing, and the
panic text points at the failing code.

---

## A `finally` step fails with `context deadline exceeded` and the run is `Failed`

**Symptom**

A step inside `spec.finally` is reported `Failed` after roughly ten minutes,
its log carries a line like

```
unified-cd: step "cleanup" failed to execute: context deadline exceeded
```

and the run's **System** stream carries

```
unified-cd: the finally: phase did not finish: it hit the 10m cleanup budget (finallyTimeout) and was stopped. Work still in flight was interrupted and anything not yet started was skipped.
```

The run finishes `Failed` — including runs a user had cancelled, which
previously finished `Cancelled`, and including a `finally` block whose steps
are all `continueOnError: true`, because a phase that did not finish is not a
step's fact to suppress.

**The same symptom with no step involved.** If the System line names a hook
drain instead —

```
unified-cd: the post:/cache: hook drain that follows the main steps did not finish: it hit the 10m cleanup budget (finallyTimeout) and was stopped. Work still in flight was interrupted and anything not yet started was skipped. Interrupted: the cache: save for step "deps" (key "go-mod-linux-9f3c"). Never started: the post: hook of step "integration".
```

— then a `post:`/`cache:` hook was cut off and the run's status is **not**
affected: a successful job still reports `Succeeded`. That is the case to look
for when a `cache:` save silently did not land and the next run got a cache
miss. Post-hook failures have never changed a run's status; the System line is
the record.

Read the `Interrupted:` / `Never started:` tail to find **which** cache or
hook: `Interrupted:` names the one item the deadline landed inside (at most
one), `Never started:` the queued items behind it, summarised as `(+N more)`
past five so a job with hundreds of hooks still yields one line. Items named
there are the ones whose side effects did not happen — those caches are stale,
those hooks did not run.

**Cause**

The cleanup phase now has a ceiling. `finally` deliberately ignores run
cancellation, and that also discards the job-level `spec.timeoutMinutes`
deadline, so the agent applies `finallyTimeout` (default **10m**) to each
cleanup phase instead — each `post:`/`cache:` hook drain, the `finally`
pipeline, and scope/claim-pod teardown — plus, on the Kubernetes agent, a
fifth window for the claim Pod's own deletion or return to the idle pool,
which happens after the shared cleanup loop returns. So a run's worst-case
post-DAG time is 5 × `finallyTimeout` (50m at the default) on the Kubernetes
agent and 4 × (40m) on the standard agent; size anything against the larger.
Before this existed, such a step ran forever: it pinned the run, held
one of the agent's concurrency slots, and nothing detected it, because the
stuck-run reaper keys on **agent** liveness and the agent keeps heartbeating.
The most common way to hit the wall is a `call:` in `finally` with no
`timeoutMinutes:`, waiting on a child run that will never be claimed.

**Fix**

- Set `timeoutMinutes:` on the cleanup step itself. It works inside `finally`
  and is the precise control; the fleet-wide budget is only a backstop.
- If the cleanup genuinely needs longer (a large cache save, a slow rollback),
  raise the agent's budget: `--finally-timeout` /
  `UNIFIED_AGENT_FINALLY_TIMEOUT` / `finallyTimeout` on the standard agent,
  `finallyTimeout` / `UNIFIED_K8S_FINALLY_TIMEOUT` on the Kubernetes agent. A
  non-positive value does **not** mean "unbounded" — it falls back to the 10m
  default; an unparseable one is a startup error (except in
  `UNIFIED_AGENT_FINALLY_TIMEOUT`, which is ignored when it does not parse).
- If the step is hanging rather than slow, the deadline is telling you the
  truth: fix what it is waiting on. See
  [Bounding a run's cleanup phase](../operator-manual/agents.md#bounding-a-runs-cleanup-phase-finallytimeout).

---

## A cancelled run finished `Failed` instead of `Cancelled`

**Symptom**

A user cancelled a run; the run's terminal status is `Failed`, and a step
inside `spec.finally` is reported `Failed`.

**Cause**

This is correct, and is a deliberate change. A `finally` step that exits
non-zero failed for its own reasons — its context was never cancelled, since
the whole point of `finally` is that it runs after a cancellation — so the
failure is reported as a failure and the run is marked `Failed`. Previously
the step was relabelled `Cancelled` and the failure was discarded, which
showed operators a clean cancellation over broken teardown.

**Fix**

Read the failing `finally` step's log and fix the cleanup. If the run should
have finished `Cancelled`, the cleanup must succeed — a `finally` block whose
steps all succeed still leaves a cancelled run `Cancelled`. See
[Approval and Finally](../user-guide/writing-jobs/approval-and-finally.md#finally-block-finally).

## Run fails fetching a GitHub App token: `is not covered by jobAccess.folders`

**Symptom**

A run fails at start with (HTTP 403 from the agent's secrets fetch):

```
gitcredential "<name>": job "<job>" is not covered by jobAccess.folders
```

**Cause**

The job references a `githubApp` GitCredential (as `.Secrets.<name>` or through a template parameter such as `token_secret`), but the credential's `jobAccess.folders` does not cover the run's job. `team-a` covers jobs inside `team-a/`, not a job named `team-a`, and a job at the root is covered only by `"*"`. The check uses the credential as it is when the agent fetches, not when the run was created. The denial is recorded in the audit log as `gitcredential.token_issue` with status `403` and `details.reason: folder`.

**Fix**

Add the job's folder (or `"*"`) to `jobAccess.folders` (needs `gitcredential.write`), or move the job into a covered folder. See [GitCredential](../user-guide/resources/git-credential.md#jobaccess-which-jobs-and-how-far).

## Run fails: `is the private key of GitHub App credential`

**Symptom**

A run fails with HTTP 403:

```
secret "<name>" is the private key of GitHub App credential "<credential>" and is never delivered to jobs
```

**Cause**

The job asked for the StoredSecret named by a `githubApp` credential's `secretRef`. The App's private key stays on the controller.

**Fix**

Reference the credential by its own name instead (`{{ .Secrets.<credential> }}`), which delivers a short-lived installation token, and give that credential a `jobAccess` that covers the job.

## A GitHub App token stops working partway through a long run

**Symptom**

A step late in a run fails with `401 Bad credentials` from GitHub, with a token that worked earlier.

**Cause**

A run receives the credential's job token with 50 to 60 minutes left and does not get a new one. A run that keeps using it after that fails. Tokens for longer runs are an open item in `TODO.md`.

**Fix**

Split the work so that each run (or each child run started with `call:`) stays under 50 minutes after it fetches its secrets, or do the long work with a token that does not expire. Do not extend the run by retrying the same step: the same expired token is read from the run's environment.

## Step failed: `its outputs cannot be re-evaluated after an agent takeover`

**Symptom**

A step that declares `outputs:` fails and the run log has a line like:

```
unified-cd: step "build": its outputs cannot be re-evaluated after an agent takeover because the step's output file in the pod is gone
```

or `... after an agent takeover: <error>`.

**Cause**

The agent that ran the step was lost before it had recorded the step's outputs,
and the agent that took the run over has to read them again. For a
[durable run](../operator-manual/kubernetes-integration.md#durable-runs-and-spot-nodes)
it re-evaluates them from the step's stdout file in the job Pod
(`/.ucd/steps/<execKey>/stdout`), using the secrets it fetches again, because no
secret value is stored in the controller. The first message means that file is
gone (the container's `/.ucd` volume was recreated, or the directory was removed
by the step itself); the second means reading it failed.

**Fix**

Re-trigger the run. A step must not delete or move `/.ucd`. If the step's output
reads a secret that was rotated during the takeover, later steps see the new
value.

## Step failed: `step start was interrupted before the command was launched`

**Symptom**

A step fails with `step start was interrupted before the command was launched`.

**Cause**

On a durable Kubernetes run, a step command starts once per attempt: the agent
creates the step's directory in the job Pod and launches the command through the
`ucd-sh` supervisor. The agent was lost between creating the directory and
launching the command, so the taking agent cannot prove whether the command ran,
and does not start it a second time (it could repeat a side effect).

**Fix**

Re-trigger the run, or add `retry:` to a step that is safe to repeat; a retry is
a new attempt with its own directory.
