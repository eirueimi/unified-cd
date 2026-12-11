# Job

## Job

The primary unit of work. See [Job Reference](../writing-jobs/index.md) for the full feature guide.

```yaml
apiVersion: unified-cd/v1
kind: Job
metadata:
  name: <string>                  # required
  labels:                         # optional
    <key>: <value>
  annotations:                    # optional
    <key>: <value>
spec:
  params:
    inputs:
      - name: <string>                    # required
        type: string | bool | int | array # required
        required: <bool>
        default: <any>
        description: <string>
    outputs:
      - name: <string>
        type: string | bool | int | artifact
  agentSelector:
    - <label>                     # e.g. "kind:linux"
  concurrency:
    mutex: <string>
    semaphores:
      - pool: <string>
        capacity: <int>
    orLocks:
      - name: <string>
        in:                       # list of candidate values, or a $param expression
          - <string>
  timeoutMinutes: <number>
  native: <bool>                  # true = host-process job, no containers, host-agent only
                                   # (mutually exclusive with podTemplate and step container:)
  cleanWorkspace: <bool>          # empty a volume mounted at the workspace root ("."), once, before
                                   # this run; an ordinary workspace is always emptied (see Volumes)
  volumes:                        # named volumes to mount (kind: AgentVolume); the only data that survives
                                   # between runs (see user-guide/writing-jobs/volumes.md)
    - name: <string | [string]>   # a volume an AgentVolume declares; a list = candidates, the agent
                                   # picks a free one; may contain {{ .Params.X }}
      as: <string>                # handle steps use ($UNIFIED_VOLUME_<AS>); required for a list
                                   # or a templated name, otherwise defaults to the name
      mountPath: <string>         # "." = the workspace root; else relative to the workspace, or an
                                   # absolute path outside it
  podTemplate:                    # sidecar containers for an isolated job (default when native
                                   # is unset/false); full pod config is k8s-agent only, the
                                   # standard agent reads only spec.containers to build its claim
                                   # pod (see Kubernetes Integration Guide)
    name: <string>                # a kind: PodTemplate (see pod-template.md); not together with spec
    spec: <PodSpec map>           # inline pod; use instead of name
    workspace:
      mountPath: <string>         # where the (ephemeral) workspace is mounted; default /workspace
    reuse: <bool>                 # pool the Pod for the next run of the same job (only the workspace is emptied; both agents pool; the host agent also keeps one per maxConcurrent slot)
    cleanWorkspace: <bool>        # same as spec.cleanWorkspace; the two are ORed
    override:
      containers: [<map>]
      volumes: [<map>]
  steps:
    - name: <string>              # required, unique within the job
      if: <CEL expression>        # e.g. params.env == "production"; see user-guide/writing-jobs/expressions.md
      env:
        <KEY>: <value>            # supports {{ secrets.NAME }} and {{ .Params.X }}
      run: <shell script>
      outputs:
        <key>: <template expression>
      call:
        job: <job-name>
        with:
          <key>: <value>
      uses:
        job: git://<host>/<owner>/<repo>/<path>@<ref>   # target must be kind: JobTemplate (see job-template.md)
        with:
          <key>: <value>
      cache:
        path: <string>
        key: <string>
        restoreKeys: [<string>, ...]
        ttlDays: <int>            # default: 30
      uploadArtifact:
        name: <string>
        path: <string>
      downloadArtifact:
        name: <string>
        destDir: <string>         # default: current directory
      post:
        run: <shell script>
        env:
          <KEY>: <value>
      container: <string>          # exec into a named podTemplate container instead of the primary
      continueOnError: <bool>     # default: false
      timeoutMinutes: <number>
    - parallel:                   # OR: a group of steps that run concurrently; see user-guide/writing-jobs/steps.md
        - name: <string>          # ("Concurrent Steps (parallel)")
          run: <shell script>
  finally:                        # optional — same structure as steps; see user-guide/writing-jobs/approval-and-finally.md#finally-block-finally
    - name: <string>
      run: <shell script>
```

### Job isolation: `native` and `container:`

Every job is isolated by default on both agents — see [Job Isolation:
`native` and the claim pod](../writing-jobs/isolation-and-containers.md#job-isolation-native-and-the-claim-pod)
in the Job Reference for the full model (claim pod construction, supported
runtimes, sidecar behavior). The schema-level surface is small:

| Field | Behavior |
|---|---|
| `spec.native` | `true` opts the whole job out of isolation: every step runs as a host process, exactly like pre-isolation behavior. Host-agent only (a k8s-agent fails a `native: true` claim fast). Mutually exclusive with `podTemplate` and any step `container:` (apply-time errors). |
| `podTemplate` | Sidecar container definitions for an isolated job, either inline (`spec`) or by the name of a [`kind: PodTemplate`](pod-template.md) (`name`; the two cannot be combined, and the `override` patches a named template). Full PodSpec is k8s-agent only, and a Kubernetes agent refuses some fields (ServiceAccounts, host access, Secrets, PVCs, `privileged`, ...) unless its operator allows them; `hostCompatible: true` lets a host agent drop Kubernetes scheduling and sizing settings instead of requiring a Kubernetes agent (see [PodTemplate](pod-template.md#running-a-kubernetes-shaped-template-on-a-host-agent)); the standard agent reads `spec.containers` (name/image/env/`resources.limits`) to build its claim pod — see [Kubernetes Pod Template (`podTemplate`)](../writing-jobs/isolation-and-containers.md#kubernetes-pod-template-podtemplate) in the Job Reference. |
| `spec.volumes` | Mounts named volumes into the run. The volume is declared on the controller as a [`kind: AgentVolume`](agent-volume.md) (name, mode, size, which agents get it) and the job only names it and says where it appears, so the same YAML runs on a host agent and a Kubernetes agent. This is the only way data survives between runs: a workspace with no volume is empty at the start of every run and discarded at the end. Entries are `name` (a string, a list of candidates, or a template), `as` and `mountPath`. Not allowed with `spec.detached` or `podTemplate.reuse` (apply-time errors). See [Volumes](../writing-jobs/volumes.md). |
| `spec.cleanWorkspace` | `true` empties a volume mounted at the workspace root (`mountPath: "."`) before the run. It is the only deliberate way unified-cd destroys a volume's data, and the only way a `native: true` job (which cannot set `podTemplate.cleanWorkspace`) can reach it. `podTemplate.cleanWorkspace` does the same and the two are ORed. An ordinary workspace is always emptied, so it changes nothing without a root volume. |
| `step.container` | Exec into a named `podTemplate` container instead of the job's primary container. Requires a `podTemplate` defining that container name (checked at apply time for isolated jobs). The only reserved name allowed is `job`, the primary container: `unified-artifact` and `ucd-shim` are rejected at apply time. This is the **canonical** field for targeting a container — the old step-level `runsIn: { image / container }` is **removed**. |

Resource limits for a `podTemplate` container live on the container
definition, matching Kubernetes: `podTemplate.spec.containers[].resources.
limits`. The standard agent applies CPU/memory limits from there the same way
k8s does.

`runsIn.image` is validated at apply time: it must be non-empty, must not start
with `-` (a container CLI would parse it as an option), and must not contain
whitespace or control characters. Registry, `host:port`, tag and `@sha256`
digest forms are accepted. The host agent re-checks the same rule before it
invokes docker/podman/`container`.

An image may instead be a template, such as `"{{ .Vars.GO_IMAGE }}"`. At apply
time it is then only checked to parse as a template; the expanded value is
validated by the rule above when the run is claimed, and a failure fails the
run. See [Container images](../variables.md#container-images).

The **uses-level** `runsIn.image` (an isolated "scope" spanning an entire
inlined `uses:` template) has its own `resources` field — `runsIn.resources`
— covered in the next section. It is wired to both backends, but it is not a
separate, unaffected copy of `podTemplate`'s resource handling: until
2026-08, `runsIn.resources` parsed and validated correctly but was silently
dropped by both execution backends — a job author setting
`runsIn.resources.limits.memory` got a clean `apply` and no limit at all. It
is now wired through; see [Uses-level `runsIn.image`
resources](#uses-level-runsinimage-resources) below for exactly what it
supports.

#### Uses-level `runsIn.image` (scope)

- **Uses-level** `runsIn.image` (on a `uses:` step): **scope mode**. The whole
  inlined template runs inside **one** isolated environment (a "scope") that
  stays alive for all of the template's steps, instead of each inlined step
  running against the outer job's environment.
- **Uses-level** `runsIn.container` is rejected (a parse error) — target a
  named container from the template's own steps with `container:` instead.
- A `uses` step without `runsIn`: unchanged current inlining behavior
  (inlined steps run in the outer job's environment, isolated or native
  depending on the job).

#### Uses-level `runsIn.image` resources

`runsIn.resources` sets CPU/memory bounds on the scope container/pod, using
the same Kubernetes quantity strings (`"500m"`, `"1"`, `"256Mi"`, `"1Gi"`) as
`podTemplate`:

```yaml
steps:
  - name: build-in-container
    uses:
      job: git://github.com/my-org/ci-templates/jobs/build.yaml@v1
    runsIn:
      image: golang:1.22
      resources:
        limits:
          cpu: "1"
          memory: "512Mi"
```

**`limits` only — `requests` is rejected at apply time.**

- `runsIn.resources.limits` is honored on **both** backends: the standard
  agent maps `cpu`/`memory` to the container runtime's `--cpus`/`--memory`
  (docker/podman), and the Kubernetes agent sets them on the scope pod's
  `step` container. No `agentSelector`/capability changes are needed to use
  it — a scope's limits work on whichever agent claims the run.
- `runsIn.resources.requests` is a **parse error**: `apply` fails immediately,
  naming the field, rather than accepting it and silently ignoring it. The
  standard agent's container runtime has no request concept to map it to, and
  routing it to Kubernetes (the way `podTemplate.spec.containers[].resources.
  requests` is routed — see [Migrating podTemplate sub-field
  routing](../../operator-manual/migrations/podtemplate-subfield-routing.md))
  is a bigger, separate decision this field does not make. If a scope needs a
  resource *request* (as opposed to a limit), it cannot be expressed via
  `runsIn.resources` — use `podTemplate` instead, which already supports
  `requests` and already has the capability routing that pins such a job to a
  Kubernetes agent.

#### Uses-level scope: artifacts & cache in the isolated environment

When a `uses:` step declares `runsIn.image`, every step inlined from that
template shares one isolated scope environment (one container on the standard
agent, one dedicated pod on k8s). `cache`, `uploadArtifact`, and
`downloadArtifact` steps inside that scope operate on **the scope's own
filesystem**, not the outer job workspace — so a template that builds
something in its isolated environment can save/restore that output as an
artifact or cache entry without ever touching the outer workspace.

The scope does not share the outer job workspace; it starts from a fresh,
empty filesystem:

- **Inputs** enter the scope via `with:` (environment variables, as with any
  `uses`) and `downloadArtifact` (which writes into the scope's filesystem).
- **Outputs** leave the scope via `uploadArtifact` (pushed to the run's
  artifact store) and `outputs:`/stdout.

Because artifacts are keyed by run, not by workspace path, they cross the
isolation boundary naturally — on Kubernetes this means no shared
`ReadWriteMany` volume is required for a scoped `uses`.

```yaml
steps:
  - name: build-in-container
    uses:
      job: git://github.com/my-org/ci-templates/jobs/build.yaml@v1
      with:
        target: ./cmd/server
      runsIn:
        image: golang:1.22
```

If `build.yaml` contains a `download-deps` step with `cache:`, a `compile`
step with `run:`, and a `save-binary` step with `uploadArtifact:`, all three
run inside the same `golang:1.22` scope: the cache is restored into and saved
from the scope's filesystem, the compile step writes into that same
filesystem, and the artifact upload reads the compiled binary from it — none
of it touches the outer job's workspace.

Under `matrix`/`foreach`, each variant of a scoped `uses` step gets its own,
independent scope instance (its own container/pod), so matrix variants never
share isolated state.

**Validation — the following are parse errors inside a scoped `uses` (a `uses`
whose own `runsIn.image` is set), because they are incompatible with holding
one isolated environment open for the template's steps:**

| Inside a scoped `uses` | Why it's a parse error |
|---|---|
| A nested `runsIn:` (any form) on an inlined step | A scope must be homogeneous — one environment for the whole template, not a per-step override. |
| An `approval:` step | An approval pause would hold the scope's container/pod alive across a human wait (up to the approval timeout), wasting resources and risking a k8s pod deadline killing it mid-wait. |
| A `call:` step | `call:` spawns a separate child run on another agent/workspace that cannot see the scope's isolated filesystem — undefined semantics inside a scope. |

These checks apply to both concrete steps and members of a `parallel:` block,
and are inert outside scope mode — a plain `uses` (with no `runsIn`) still
allows `approval:`/`call:` unchanged. `parallel:` sub-steps inside a scoped
`uses` execute concurrently, but all still target the same shared scope
environment.

---

