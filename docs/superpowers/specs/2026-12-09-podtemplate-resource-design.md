# Controller-declared pod templates (`kind: PodTemplate`)

Status: approved by owner (2026-12-09)

## Intent

Operators want one named pod shape ("golang", "deploy", ...) that a job selects with
`podTemplate.name` and that behaves the same whichever agent runs the job. Today named templates
live only in the Kubernetes agent's config (`podTemplates:`). Naming one pins the job to a
Kubernetes agent (`dsl.PodTemplateNeedsKubernetes` returns true for any `Name`), and every agent that
should offer a template needs its own copy of the definition.

This change moves named templates to the controller as a resource, `kind: PodTemplate`, following
the precedent of `kind: AgentVolume` (2026-11-18). Both the host agent and the Kubernetes agent run
jobs that name a template. The Kubernetes agent keeps the final say over privileged pod content
through a new agent-side policy.

## Goals

- One definition, applied once with `unified-cli apply`, used by both agent kinds.
- A template may define the primary `job` container, sidecar containers, volumes and
  `serviceAccountName` (owner requirement), plus workspace settings.
- A job that names a template runs on a host agent whenever the host can honour every field of
  the resolved pod; otherwise it runs only on a Kubernetes agent. Nothing is silently ignored
  (owner decision "A": binary rule, simplest to maintain and predict).
- The Kubernetes agent checks template content against `podTemplatePolicy` before it builds a pod
  (owner decision "B": the agent operator has the final say; a controller compromise cannot widen
  what reaches the cluster beyond what the agent operator allowed).
- The chart stays one-place-to-configure for service accounts.

## Non-goals

- No change to how a job writes an inline `podTemplate.spec` or an `override`; `jobPodPolicy`
  still governs the job's own content.
- No Kubernetes-only features on the host agent (Secrets, ConfigMaps, PVCs, init containers).
- No per-agent variants of a template. A name means one definition everywhere.
- No `agentSelector` on a template (owner decision). Placement stays on the job's
  `spec.agentSelector`; the template only decides host-capable versus Kubernetes-only (rule "A").

## Anti-goals

- A template silently losing a field on a host agent. Any field the host cannot honour pins the
  run to Kubernetes agents.
- A run whose pod shape changes between run creation and claim because someone re-applied the
  template.

## Approaches considered

1. **Host agent reads its own `podTemplates:` config.** Smallest change, but every agent carries a
   copy and copies drift; it does not meet "one definition". Rejected.
2. **Controller resource, delivered to agents on the heartbeat (AgentVolume style).** Agents resolve
   names locally from the delivered set. Needs per-agent template sets and readiness tracking for
   no benefit: a template has no per-agent state.
3. **Controller resource, resolved by the controller and snapshotted into the run (chosen).** The
   controller looks the name up when the run is created, stores the template content in the run,
   routes on the resolved content, and sends it in the claim. Agents never look names up.

Owner picked a dedicated resource; trust model "B" (agent-side policy); host agent support under
a binary rule (rule "A": host-honourable or Kubernetes-only, no ignored fields); templates may carry
containers, sidecars, volumes and `serviceAccountName`.

## Design

### The resource

```yaml
apiVersion: unified-cd/v1
kind: PodTemplate
metadata:
  name: golang            # DNS-1123 label
spec:
  workspace:
    mountPath: /workspace # optional
  workspaceSizeLimit: 40Gi # optional; Kubernetes agent only (as today)
  template:               # a Kubernetes PodSpec subset (below)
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

- Stored in a new table `pod_templates` (name, spec jsonb, created_at, updated_at), migration 042,
  same shape as `agent_volume_defs`.
- API `/api/v1/pod-templates`: POST (apply/upsert), GET (list), GET `/{name}`, DELETE `/{name}`.
  Audited like AgentVolume.
- Permissions `podtemplate.read` (viewer and above) and `podtemplate.write` (admin bundle only).
- CLI: `apply`/`export` support the kind; `unified-cli podtemplate list|get|delete`.
- DSL type in `internal/dsl/podtemplate_types.go` so schemagen/docgen pick it up; parse-time
  validation: names are DNS-1123, exactly one container named `job` or none (none = the agent's
  default image as today), reserved names (`unified-artifact`, `ucd-shim`, volumes `workspace`,
  `ucd-tools`) refused, every `volumeMounts[].name` refers to a declared volume.
- Web UI: a read-only list page like `AgentVolumeList.svelte` (my call; editing stays in YAML).
- AppSource syncs `PodTemplate` like `AgentVolume` and `Vars` (owner decision): `applyResource` /
  `deleteResource` in `internal/controller/appsource_apply.go` gain the kind, and the AppSource
  docs list it. A synced template is written as the system, so `podtemplate.write` is not
  consulted; anyone who can push to the repository can create or change templates, including ones
  with `serviceAccountName`. `podTemplatePolicy` on the Kubernetes agent remains the gate. The
  AppSource "push access places resources" warning names PodTemplate and recommends branch
  protection / CODEOWNERS for the template directory.

### Field classes

The controller classifies pod content with one rule, used for named templates (stored class shown
in list/get), inline `podTemplate.spec`, overrides and `uses:` contributions alike:

| Class | Fields | Host agent | Kubernetes agent |
|---|---|---|---|
| Portable | containers using only host-honoured fields (`HostSupportedContainerFields` today, plus the new `volumeMounts`), pod `securityContext` (host-honoured subset as today), `volumes` of type `emptyDir` without `sizeLimit`/`medium`, workspace, `reuse` | honoured | honoured |
| Kubernetes-only | everything else: `serviceAccountName`, `nodeSelector`, `tolerations`, `affinity`, `runtimeClassName`, `imagePullSecrets`, `initContainers`, any non-`emptyDir` volume, container fields outside the portable set, `resources.requests`, `env[].valueFrom`, ... | never routed here | honoured (subject to `podTemplatePolicy` / `jobPodPolicy`) |

Routing: a run whose merged pod (resolved template + the job's override + `uses:` contributions) is
Portable requires `container` (plus `securitycontext` when set) and `podtemplate` when a template
is named; a Kubernetes-only one requires `pod` (plus `podtemplate` when named).
`dsl.RequiredCaps` changes accordingly; a non-empty `Name` no longer forces `pod` by itself.
Unknown or future Kubernetes fields are Kubernetes-only by construction (allowlist).

Behaviour change for existing jobs: none for inline specs (the rule is today's rule plus the new
portable `emptyDir`/`volumeMounts`). An inline spec using only `emptyDir` volumes and `volumeMounts`
becomes host-runnable; the migration guide lists this.

Queued reason: when no agent can claim a run because it is Kubernetes-only, the reason names the
first field that made it so, for example
`requires a Kubernetes agent: podTemplate "deploy" sets serviceAccountName` (inline:
`podTemplate.spec sets ...`). This replaces the bare `no registered agent provides capability [pod]`
for that case and is computed by the same classifier.

### Host agent support for volumes

New on the host claim pod: pod-level `emptyDir` volumes and container `volumeMounts` that refer to
them. Each `emptyDir` becomes a per-run directory under the run's workspace area, bind-mounted into
every container that mounts it, removed with the claim pod (and kept with a pooled pod for
`reuse: true`, matching Kubernetes emptyDir lifetime). `emptyDir.sizeLimit` and `medium: Memory`
are Kubernetes-only. `volumeMounts` to the job's named volumes (AgentVolume, `spec.volumes`) keep
working as today.

### Resolution and snapshot

- Run creation (manual trigger, webhook, schedule, `call:`) looks up `podTemplate.name`. A missing
  template fails run creation with `PodTemplate "<name>" is not declared`.
- The resolved template content is copied into the run's stored spec as a new field
  `podTemplate.resolved` (the template's `workspace`, `workspaceSizeLimit`, `template`, and its
  resource version/updated_at for display). Re-applying or deleting the template affects new runs
  only. Reruns resolve again (they are new runs); "Edit & rerun" shows the name, not the snapshot.
- `uses:` resolution (gittemplate) merges JobTemplate containers/volumes into the job's own
  contribution (the override side), never into the resolved template, so provenance is kept.
- With the template visible to the controller, `ValidateContainerReferences` no longer skips named
  templates (scheduler.go ~420): a step `container:` that names neither `job` nor a container of
  the resolved template (or the override) fails run creation.

### Claim and agent-side checks

- `api.ClaimResponse.PodTemplate` carries `Name`, the job's `Override`/`Spec`/`Workspace`/`Reuse`
  as today, plus `Resolved` (the snapshot). Provenance stays separate: `Resolved` is operator
  content, everything else is job content.
- Kubernetes agent:
  - `podTemplatePolicy` (new config block, same type as `jobPodPolicy`) is applied to `Resolved`.
    Zero value is the most restrictive policy, as with `jobPodPolicy`.
  - `jobPodPolicy` keeps applying to the job's override exactly as `checkOverride` does today,
    with the resolved template as the base.
  - `BuildPod` and the pool key take the resolved template instead of `agentTmpls[name]`; the pool
    hash covers the snapshot content.
  - A refusal fails the run with the policy error naming `podTemplatePolicy` and the field.
- Host agent: builds the claim pod from `Resolved` plus the override. It never receives a
  Kubernetes-only pod (routing), and fails the run defensively if it does.

### Removing `agent.config.podTemplates`

- The Kubernetes agent refuses to start when its config still has `podTemplates:`, with an error
  pointing at the migration guide (same pattern as `errVolumesKeyRemoved`).
- Version skew: upgrade the controller first, apply `PodTemplate` resources, then agents. Runs
  naming a template require the new `podtemplate` capability (Clarification 2), so old agents never
  claim them. A new agent against an old controller gets no `Resolved` for a named template and
  fails the run with "controller did not resolve podTemplate <name>; upgrade the controller".
- `unified-cli` gains no conversion command; the migration guide shows the YAML mapping
  (`podTemplates.<name>.spec` → `spec.template`, `workspace` and `workspaceSizeLimit` unchanged).

### Helm chart

- `agent.config.podTemplates` is removed from the chart docs; rendering a config that still sets
  it fails with a pointer to the guide.
- `unified-cd.storeServiceAccounts` takes `default` plus `agent.config.podTemplatePolicy.allowServiceAccounts`
  plus `agent.config.jobPodPolicy.allowServiceAccounts`. The operator lists a service account once
  in `podTemplatePolicy.allowServiceAccounts`; the chart feeds both the agent check and the
  controller's presign policy.
- No RBAC change: the agent Role already creates pods, and Kubernetes does not require RBAC on a
  ServiceAccount to run a pod under it.

Sequencing (owner decision): this PodTemplate work ships first. Binding a unified-cd service
account to a Kubernetes ServiceAccount as a run identity (`runAs`, with host agents receiving a
short-lived token) is a separate, later design; when it lands, `serviceAccountName` in templates
is expected to give way to it.

## Clarifications (after the builder check)

1. **Agent choice for a template with a service account.** `serviceAccountName` is Kubernetes-only
   (rule "A"), so such a template runs only on Kubernetes agents. A later `runAs` feature may give
   host agents a cluster identity. [owner]
2. **Capability and version skew (my call).** New agents advertise a new capability `podtemplate`.
   A run whose spec names a template requires `podtemplate` in addition to `container` or `pod`,
   so an old agent (host or Kubernetes) never claims it. This replaces the "old Kubernetes agent
   resolves from its own config" path above: during an upgrade, runs naming a template wait in the
   queue until an upgraded agent is available, and the queued reason says so.
3. **Who may name a template.** Any job may name any template, as with agent-config templates
   today; the agent policy (`podTemplatePolicy`) is the gate. No per-template allowlist. [owner]
4. **Host agent trust (my call).** The host agent trusts `Resolved` content: only Portable fields
   reach it, and those carry no host privilege. No host-side policy.
5. **Stored class (my call).** The class stored at apply time is advisory (shown by `podtemplate
   list/get` and the Web UI). Routing is always recomputed by `RequiredCaps` on the merged result
   (snapshot + override + `uses:` contributions) at run creation and after `uses:` resolution. A
   later classifier change needs no backfill; the stored class is recomputed on read.
6. **Delete and re-apply (my call).** No reference check. Deleting or renaming a template that
   jobs use makes their next run fail creation with `PodTemplate "<name>" is not declared`
   (schedules and webhooks included). `unified-cli podtemplate delete` prints the number of
   applied jobs whose spec names it and asks for `--yes` when it is not zero; the API does not
   block.
7. **Override and `uses:` merge (my call).** Unchanged semantics: the job's `override` replaces a
   template container or volume with the same name, or appends a new one (today's `applyPatch`);
   `jobPodPolicy` checks the override as `checkOverride` does today, with the snapshot as the base.
   `uses:` contributions are gap-fill only and a differing same-name definition is a run-creation
   error, as today; they join the override side. Reserved names stay reserved on both sides.
8. **Size (my call).** A template's `spec` is capped at 64 KiB of JSON at apply time. The snapshot
   is stored per run (no versioned-row indirection).

## Docs to update

`docs/user-guide/resources/pod-template.md` (new), resources index, `isolation-and-containers.md`,
`job-structure.md`, `templates-and-reuse.md` (uses: merge with a named template),
`docs/reference/configuration.md` (remove k8s `podTemplates`, add `podTemplatePolicy`),
`operator-manual/agents.md`, `kubernetes-integration.md`, `authorization.md` (new permissions),
`cli.md`, troubleshooting (not declared, policy refusal, controller-too-old), chart README and
values comments, `examples/config/k8s-agent.yaml`, `examples/jobs/k8s/pod-named.yaml`,
`examples/resources/podtemplate.yaml` (new), generated field reference and JSON schema, migration
guide `docs/operator-manual/migrations/2026-12-xx-controller-declared-pod-templates.md`, README.

## Left to the builder

Exact package layout, the classifier's code shape, the CLI subcommand wording, the Web UI page
details, and the pool-hash encoding of the snapshot.
