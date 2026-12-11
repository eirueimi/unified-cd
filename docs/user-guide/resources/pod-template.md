# PodTemplate

## PodTemplate

Declares a named pod shape that jobs select with `podTemplate.name`. You apply it once to the controller, and the job behaves the same whichever agent runs it. A template can define the primary `job` container, sidecar containers, volumes and a `serviceAccountName`.

```yaml
apiVersion: unified-cd/v1
kind: PodTemplate
metadata:
  name: golang                  # required — DNS-1123 label
spec:
  workspace:
    mountPath: /workspace       # optional
  workspaceSizeLimit: 40Gi      # optional — Kubernetes agents only
  template:                     # a Kubernetes PodSpec subset
    serviceAccountName: ci-deployer
    containers:
      - name: job
        image: golang:1.24-alpine
        volumeMounts: [{ name: cache, mountPath: /cache }]
      - name: db
        image: postgres:16
    volumes:
      - name: cache
        emptyDir: {}
```

A job selects it by name:

```yaml
spec:
  podTemplate:
    name: golang
```

### Fields

| Field | Type | Required | Description |
|---|---|---|---|
| `metadata.name` | string | Yes | Template name. Must be a DNS-1123 label (lowercase letters, digits and `-`, at most 63 characters). Jobs refer to the template by this name. |
| `spec.template` | map | No | A Kubernetes PodSpec subset: `containers`, `volumes`, `serviceAccountName`, and so on. With no container named `job`, the agent's default image is used for it, as for a job with no `podTemplate`. |
| `spec.workspace.mountPath` | string | No | Where the workspace is mounted in the pod. Same rules as a job's [`podTemplate.workspace.mountPath`](../writing-jobs/isolation-and-containers.md#podtemplate-fields). |
| `spec.workspaceSizeLimit` | string | No | A Kubernetes quantity such as `40Gi`. It sets a `sizeLimit` on the workspace `emptyDir` and applies to Kubernetes agents only; a template that sets it runs only on Kubernetes agents. |

Unknown fields are rejected. At apply time the controller also checks that:

- there is no duplicate container name, and no container or `initContainers` entry is named `unified-artifact` or `ucd-shim`;
- no volume is named `workspace` or `ucd-tools`;
- every `volumeMounts[].name`, in `containers` and in `initContainers`, refers to a volume declared in `spec.template.volumes`;
- the pod `securityContext` and container images pass the same checks as a job's inline `podTemplate`;
- `spec` is at most **64 KiB** of JSON. A larger template is refused with `spec is <n> bytes of JSON; the limit is 65536 (64 KiB)`.

A template has **no `agentSelector`**. Placement stays on the job's `spec.agentSelector`; the template only decides whether the run can go to a host agent or must go to a Kubernetes agent (see below).

### Which agent runs a job that names a template

The controller classifies the pod a run will build (the template, plus the job's `override` and any contribution from `uses:` templates) with one rule:

| Class | Fields | Host agent | Kubernetes agent |
|---|---|---|---|
| Portable | Containers that use only the fields a host agent honours (`name`, `image`, `env` with literal values, `resources` limits for `cpu`/`memory`, `command`, `args`, a supported `securityContext`, `volumeMounts` of an `emptyDir` volume), a supported pod `securityContext`, `emptyDir` volumes without `sizeLimit` or `medium`, `workspace.mountPath`, `reuse` | Honoured | Honoured |
| Kubernetes-only | Everything else: `serviceAccountName`*, `nodeSelector`*, `tolerations`*, `affinity`*, `priorityClassName`*, `topologySpreadConstraints`*, `runtimeClassName`, `imagePullSecrets`, `initContainers`, any volume that is not a plain `emptyDir`, container fields outside the portable set, `resources.requests`*, `env[].valueFrom`, `workspaceSizeLimit`, and any field the controller does not know. \* Stops counting when the job sets `hostCompatible`; see [below](#running-a-kubernetes-shaped-template-on-a-host-agent) | Never routed here | Honoured, subject to the agent's `podTemplatePolicy` and `jobPodPolicy` |

This is a binary rule: either a host agent can honour every field, or the run goes only to a Kubernetes agent. Nothing is silently dropped on a host agent, unless the job opts in with [`podTemplate.hostCompatible`](#running-a-kubernetes-shaped-template-on-a-host-agent).

- A **portable** run that names a template needs `container` (plus `securitycontext` when a security context is set) and `podtemplate`. A host agent with a container runtime or a Kubernetes agent can claim it. An inline `podTemplate.spec` needs `podtemplate` only when it declares `volumes` or container `volumeMounts`, so an agent from before this release (which would drop them) never claims it.
- A **Kubernetes-only** run needs `pod` and `podtemplate`. Only a Kubernetes agent can claim it. With [`hostCompatible`](#running-a-kubernetes-shaped-template-on-a-host-agent), the scheduling and sizing fields listed there no longer put a run in this class. If none is registered, the run stays `Queued` and says why, for example `requires a Kubernetes agent: podTemplate "deploy" sets serviceAccountName`.

`unified-cli podtemplate list` and `get`, and the Web UI, show the class of each template. That stored class is advisory: routing is recomputed for every run from the merged pod. See [Capabilities and routing](../../operator-manual/agents.md#capabilities-and-routing).

On a host agent, an `emptyDir` volume becomes a per-run directory that is bind-mounted into every container that mounts it, and removed with the claim pod. With `reuse: true` the directory is kept with the pooled pod, like a Kubernetes `emptyDir`.

### Running a Kubernetes-shaped template on a host agent

A template that sets `nodeSelector`, `tolerations` or `resources.requests` is Kubernetes-only, so a job that names it can never run on a host agent. If those settings are only scheduling and sizing hints and the job is otherwise portable, the job can opt in with `hostCompatible`:

```yaml
spec:
  podTemplate:
    name: gpu-build
    hostCompatible: true      # default false
```

With `hostCompatible: true`, a host agent drops these settings instead of making the run Kubernetes-only. A Kubernetes agent still honours all of them.

| Dropped on a host agent | Where |
|---|---|
| `nodeSelector`, `affinity`, `tolerations`, `serviceAccountName`, `priorityClassName`, `topologySpreadConstraints` | Pod level |
| `resources.requests` | Container level |
| Any `resources.limits` entry other than `cpu` and `memory`, and a `cpu` or `memory` limit that is not a YAML string | Container level |

An empty or null value (`{}`, `[]`, `""` or a bare key such as `affinity:`) drops nothing, so it is not written to the run log. It still counts for routing: without the flag it would make the pod Kubernetes-only, so a flagged pod that sets one needs the `hostcompat` capability like any other.

Everything else stays Kubernetes-only, with or without the flag: any other pod-level key (such as `initContainers`, `hostNetwork` or `runtimeClassName`), `resources.claims` and any other `resources` key, container fields outside the host-supported set, `env[].valueFrom`, a volume that is not a plain `emptyDir`, `workspaceSizeLimit`, and a `securityContext` the host does not honour. A pod that sets one of these is routed to a Kubernetes agent only, and the queued reason names that field.

What to know before you set it:

- **Run log.** A host agent writes one line to the run log for each setting it drops, in the form `podTemplate "gpu-build" sets nodeSelector: ignored on host agent`. The values are never printed.
- **No Kubernetes preference.** Without an `agentSelector`, either kind of agent may claim the run, and the run may land on a host agent even when a Kubernetes agent is free. A job that needs `serviceAccountName`, `nodeSelector` or the resource requests to take effect should select a Kubernetes agent with `agentSelector: [kind:kubernetes]`. Do not set `hostCompatible` for such a job.
- **Not an isolation boundary.** A template's `nodeSelector`, `tolerations` and similar scheduling fields do not keep a job on a dedicated or sandboxed node pool: a job author can set `hostCompatible` and run on a host agent, as they could already with `agentSelector`. `podTemplatePolicy` and `jobPodPolicy` apply only on Kubernetes agents, so they do not stop such a run from landing on a host agent. Enforce isolation with which agents exist and which labels they carry: keep host agents out of the pool a sensitive job's selector can match.
- **Capability.** The run needs the `hostcompat` capability only when the flag is set and it changes the routing: the pod would be Kubernetes-only without the flag (this includes empty droppable keys). Host agents with a container runtime advertise it, and the controller adds it to every Kubernetes agent, so Kubernetes agents need no upgrade. If only host agents that predate it are registered, the run stays `Queued` with `no registered agent provides capability hostcompat; upgrade the host agents to run jobs that set podTemplate.hostCompatible`. See [Capabilities and routing](../../operator-manual/agents.md#capabilities-and-routing).
- **Web UI.** The job page lists the settings a host agent would ignore under "On a host agent these settings are ignored:". The same list is the `ignoredOnHost` field of `GET /api/v1/jobs/{name}/schedulability`.

For a full example, see `examples/jobs/host-compatible.yaml`.

### Snapshot semantics

The controller looks up `podTemplate.name` when it creates a run (a manual trigger, a webhook, a schedule or a `call:` step) and copies the template into the run. From then on:

- **Re-applying or deleting the template affects new runs only.** A run that already exists, queued or running, keeps the definition it was created with.
- **A replay keeps the snapshot.** [Replaying](../../reference/cli.md#run-replay) a run builds the same pod as the original run, even if the template has changed since. A rerun that goes through the job again (for example Edit & rerun) is a new run and resolves the name again.
- A job that names a template that does not exist fails at run creation with `PodTemplate "<name>" is not declared`.
- With the template visible to the controller, a step's `container:` is checked at run creation: it must name `job`, a container of the template, or a container the job's `override` or a `uses:` template adds.

The job's `override` replaces a template container or volume with the same name, or appends a new one. `uses:` templates fill gaps on the job's side and never change the template itself. See [Templates and Reuse](../writing-jobs/templates-and-reuse.md) and [Isolation and Containers](../writing-jobs/isolation-and-containers.md#podtemplate-fields).

`podTemplate.name` and `podTemplate.spec` cannot be set together on a job (use `override` to patch a named template); `apply` refuses it with `podTemplate.name and podTemplate.spec cannot both be set; use podTemplate.override to patch a named template`.

### Do not put secrets in a template

!!! warning "Template content is not secret"
    Every holder of `podtemplate.read` (the viewer role and above) can read the whole template through the API and the Web UI. The controller also copies the template into the spec of every run that uses it, and anyone with `job.read` on the job can read that copy. The copy stays in the run's stored spec for as long as the run exists, even after you edit or delete the template (runs are kept forever unless the operator sets `UNIFIED_RUN_RETENTION_DAYS`).

    Never put a secret value in `env[].value`, or anywhere else in the template. Reference a Kubernetes Secret instead: `env[].valueFrom.secretKeyRef`, `envFrom[].secretRef` or a Secret volume. These are Kubernetes-only fields, and the [`podTemplatePolicy`](../../operator-manual/kubernetes-integration.md#pod-template-policy), which the agent operator sets, must allow the Secret (`allowSecrets`). Or use [unified-cd secrets](../secrets.md) in the job.

### Who may use a template, and what protects the cluster

Any job may name any template. There is no per-template allowlist: the gate is the Kubernetes agent's `podTemplatePolicy`, which is checked against the whole template before the pod is built. Its zero value is the most restrictive policy, so a template with a `serviceAccountName`, a Secret, a `hostPath` volume and so on is refused unless the agent operator allowed it. See [Pod template policy](../../operator-manual/kubernetes-integration.md#pod-template-policy). A host agent trusts the template, because only portable fields, which carry no host privilege, ever reach it.

!!! warning "A synced template is written as the system"
    An [AppSource](app-source.md) can sync `PodTemplate` documents. They are applied without a `podtemplate.write` check, so anyone who can push to the synced path can create or change templates, including templates with `serviceAccountName`. `podTemplatePolicy` on the Kubernetes agent is the control that still applies. Protect the template directory with branch protection or CODEOWNERS.

### Applying and managing

```bash
unified-cli apply -f golang-template.yaml
# => pod template applied: golang (kubernetes-only)

unified-cli podtemplate list
unified-cli podtemplate get golang
unified-cli podtemplate delete golang
```

- `GET /api/v1/pod-templates` lists the templates, `GET /api/v1/pod-templates/{name}` returns one with the number of applied jobs that name it, and `DELETE /api/v1/pod-templates/{name}` removes one.
- **Deleting is not blocked by jobs that use the template.** After a delete (or a rename), the next run of each job that names it fails at creation with `PodTemplate "<name>" is not declared`, schedules and webhooks included. `unified-cli podtemplate delete` counts the applied jobs that name the template and, when the count is not zero, refuses unless you pass `--yes`. The API itself does not block.
- An AppSource can sync `PodTemplate` documents. A template managed by an AppSource cannot be changed or deleted directly (HTTP 409), unless the AppSource allows manual override.
- `unified-cli export` writes templates to the `pod-templates/` directory.
- Reading templates needs `podtemplate.read` (viewer and above); applying or deleting needs `podtemplate.write` (admin). Changes are recorded in the [audit log](../../operator-manual/audit.md) as `podtemplate.apply` and `podtemplate.delete`.

### Seeing templates in the Web UI

The **Pod templates** page (`#/pod-templates`, in the top navigation) lists every template with its class (and, for a Kubernetes-only template, the first field that made it so), its containers, its service account and when it was last updated. It is read-only: templates are edited as YAML. It needs `podtemplate.read`.

### Moving from agent-config templates

Named templates used to be declared under `podTemplates:` in the Kubernetes agent's config. That key is no longer supported. See [Migrating to controller-declared pod templates](../../operator-manual/migrations/2026-12-09-controller-declared-pod-templates.md).
