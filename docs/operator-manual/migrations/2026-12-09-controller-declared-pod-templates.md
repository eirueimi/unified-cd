# Migrating to controller-declared pod templates (`kind: PodTemplate`)

Named pod templates used to live in the Kubernetes agent's own config file (`podTemplates:`), and
naming one pinned the job to a Kubernetes agent. They are now a controller resource,
`kind: PodTemplate`: you apply one definition with `unified-cli apply`, the controller resolves the
name when it creates a run, and both host agents and Kubernetes agents can run the job. Nothing
about how a job selects a template changes: it still writes `podTemplate.name`. See
[`PodTemplate`](../../user-guide/resources/pod-template.md) for the resource and
[Pod template policy](../kubernetes-integration.md#pod-template-policy) for the agent-side check.

This is a **breaking change for Kubernetes agents and for the Helm chart values**: an agent whose
config still has a `podTemplates:` key refuses to start, and a chart values file that sets
`agent.config.podTemplates` fails to render. Jobs do not need to change.

| Before | After |
|---|---|
| Templates are listed under `podTemplates:` in each Kubernetes agent's config file. | Each template is a `kind: PodTemplate` applied to the controller (`unified-cli apply -f`). |
| Every agent that should offer a template needs its own copy, and the copies can drift. | One definition; a name means the same pod everywhere. |
| `podTemplates.<name>.spec` is the PodSpec. | `spec.template` is the PodSpec. `workspace` and `workspaceSizeLimit` keep their names and move under `spec`. |
| A job that names a template runs only on a Kubernetes agent. | It runs on a host agent too when the host can honour every field of the pod (see below); otherwise only on a Kubernetes agent. |
| Agent templates are operator-written and **never** filtered by the agent. | The agent checks the whole template against its `podTemplatePolicy` before it builds the Pod. The default is the most restrictive policy. |
| A service account in a template needs nothing on the agent, and in the Helm chart it was read from `agent.config.podTemplates.<name>.spec.serviceAccountName`. | List it in `podTemplatePolicy.allowServiceAccounts` (chart: `agent.config.podTemplatePolicy.allowServiceAccounts`). The chart feeds that one list to the agent check and to the controller's object-store credential policy. |
| A missing template failed at claim time on the agent (`pod template "<name>" not found in agent config`). | Run creation fails with `PodTemplate "<name>" is not declared`. |
| A job that set both `podTemplate.name` and `podTemplate.spec` was accepted, and `spec` was silently ignored. | `apply` refuses it. |
| A run held in the queue by a Kubernetes-only template said `no registered agent provides capability [pod]`. | It says which field did it, for example `requires a Kubernetes agent: podTemplate "deploy" sets serviceAccountName`. |
| No permission for templates. | `podtemplate.read` (viewer and above) and `podtemplate.write` (admin bundle only); the catalogue has 32 permissions. |

## Before you apply: move literal secrets out of the old templates

Templates in an agent config were visible only to whoever could read that config. A `PodTemplate` is stored on the controller: every user with `podtemplate.read` (viewer and above) can read it, and the controller copies it into every run spec, readable with `job.read`, where it stays for as long as the run exists (forever unless `UNIFIED_RUN_RETENTION_DAYS` is set) even after the template changes. Before you apply a template, check the old agent templates for literal secret values (for example `env[].value` holding a password or token) and replace them with a Kubernetes Secret reference (`env[].valueFrom.secretKeyRef`, `envFrom[].secretRef` or a Secret volume, allowed by the agent operator's `podTemplatePolicy.allowSecrets`) or with unified-cd secrets in the job. If a literal secret was already applied, rotate it: the run history keeps a copy.

## Upgrade order

1. **Upgrade the controller first.** It runs the new database migration (`042`, the `pod_templates`
   table) and starts resolving template names when it creates runs.
2. **Apply a `PodTemplate` for every template** in your agent configs (steps below), and add the
   service accounts they use to `podTemplatePolicy`. Until you do, jobs that name a template fail at
   run creation with `PodTemplate "<name>" is not declared`.
3. **Then upgrade the agents** and remove `podTemplates:` from their config. A Kubernetes agent
   refuses to start while the key is present.

Why this order. A run that names a template, or whose pod declares `volumes` or container
`volumeMounts`, needs the new `podtemplate` capability, which only an upgraded agent advertises, so an
old agent never claims it: during the rollout, such runs wait in the queue until an upgraded agent is
available (the reason says
`no registered agent provides capability podtemplate; upgrade the agents to run jobs that name a podTemplate or declare pod volumes`).
An old agent that is already running keeps working for everything else. The second case matters
because an old host agent drops pod `volumes` and `volumeMounts` silently; keeping those runs off it is
what stops a job that used to be pinned to Kubernetes from losing its volumes on an old host agent.

A **new agent against an old controller** is refused at registration. The controller answers
`400 unknown capability: podtemplate`, but the text is only in the HTTP response body, which the
agents discard: the standard (host) agent logs a `permanent error, giving up retry` line with
`status=400` and `error="response omitted"`, and the Kubernetes agent (no retry wrapper) logs
`k8s agent run` with `error="http 400: response omitted"` and exits. Neither log names the
capability, and the controller does not log the rejection either; see
[An agent exits after an upgrade](../../troubleshooting/agents-and-enrollment.md#an-agent-exits-after-an-upgrade-with-status400-and-unknown-capability-podtemplate). Upgrade the
controller and restart the agent. An agent that does get a claim for a template name with no snapshot (a run
created before the controller upgrade and claimed after) fails the run with:

```
controller did not resolve podTemplate golang; upgrade the controller
```

**Runs created before the upgrade that name a template fail on new agents** with that message,
because their stored spec has no snapshot. Trigger them again after the upgrade.

## Step by step

For each entry under `podTemplates:` in a Kubernetes agent's config:

1. **Write a `PodTemplate`** with the same name. `podTemplates.<name>.spec` becomes `spec.template`;
   `workspace` and `workspaceSizeLimit` are unchanged but move under `spec`.

   ```yaml
   # before: in the Kubernetes agent config
   podTemplates:
     golang:
       workspace:
         mountPath: /workspace
       workspaceSizeLimit: 40Gi
       spec:
         serviceAccountName: ci-deployer
         containers:
           - name: job
             image: golang:1.24-alpine
           - name: db
             image: postgres:16

   # after: applied to the controller
   apiVersion: unified-cd/v1
   kind: PodTemplate
   metadata:
     name: golang
   spec:
     workspace:
       mountPath: /workspace
     workspaceSizeLimit: 40Gi
     template:
       serviceAccountName: ci-deployer
       containers:
         - name: job
           image: golang:1.24-alpine
         - name: db
           image: postgres:16
   ```

   `metadata.name` must be a DNS-1123 label (lowercase letters, digits and `-`). There is no
   `agentSelector` on a template: where a job runs is still decided by the job's own
   `spec.agentSelector`, and the template only decides whether a host agent can run it.
2. **Allow what the template needs on the agent.** The agent no longer trusts a template. Anything
   that `jobPodPolicy` gates for a job's own content is now gated for the template by
   `podTemplatePolicy`, which has the same keys and the same most restrictive default. For the
   example above the agent needs the service account:

   ```yaml
   # k8s-agent config
   podTemplatePolicy:
     allowServiceAccounts: [ci-deployer]
   ```

   Do the same for every `serviceAccountName`, Secret, PVC, `hostPath`, `privileged` container
   or other gated field in your old templates. With the Helm chart, put the service accounts under
   `agent.config.podTemplatePolicy.allowServiceAccounts`; the chart also adds them to the
   controller's object-store credential policy, so you list each account once. The namespace's Pod
   Security level (`baseline` in the shipped `ci` namespace) still applies on top of the policy.
3. **Apply the resources**: `unified-cli apply -f pod-templates.yaml`. See
   [`examples/resources/podtemplate.yaml`](https://github.com/eirueimi/unified-cd/blob/main/examples/resources/podtemplate.yaml).
   The controller checks each one when you apply it, which the agent config never did:
   container names `unified-artifact` and `ucd-shim` and volume names `workspace` and `ucd-tools`
   are reserved, a container name may appear only once, every `volumeMounts[].name` must refer to a
   volume declared in `spec.template.volumes`, and `spec` may be at most 64 KiB of JSON.
4. **Remove `podTemplates:` from the agent config** (or `agent.config.podTemplates` from the Helm
   values) and **restart the agent** on the new version.
5. **Check** `unified-cli podtemplate list`: it shows each template's class (`portable` or
   `kubernetes-only`) and when it was last updated. Trigger a job that names a template.

There is no conversion command. If you keep your definitions in Git, point an
[AppSource](../../user-guide/resources/app-source.md) at the directory: it syncs `PodTemplate`
documents like any other resource.

## What changes for jobs

A job that names a template keeps its YAML. Four things about how it runs change.

- **A named template no longer forces a Kubernetes agent by itself.** The controller classifies the
  pod the run will build (the template, the job's `override` and any `uses:` contribution). If a host
  agent can honour every field, the run needs `container` and `podtemplate` and either kind of agent
  can claim it. If not (a `serviceAccountName`, a `nodeSelector`, a volume that is not a plain
  `emptyDir`, and so on), it needs `pod` and `podtemplate` and only a Kubernetes agent can claim it.
  Add an `agentSelector` if you want to keep a job on one kind of agent.
- **An inline `emptyDir` with `volumeMounts` is now host-runnable.** A job whose inline
  `podTemplate.spec` declares only `emptyDir` volumes and mounts them used to require a Kubernetes agent
  (a `volumeMounts` field was Kubernetes-only). It now requires `container` and `podtemplate`, so a host
  agent with a container runtime that has been upgraded can claim it, and the agent mounts a per-run
  directory for each `emptyDir`. A host agent that predates this release does not advertise `podtemplate`,
  so it never claims such a run (it would drop the volumes without saying so).
  An `emptyDir` with `sizeLimit` or `medium: Memory` is still Kubernetes-only. If such a job must stay on
  Kubernetes, select it with an `agentSelector` such as `kind:kubernetes`.
- **`podTemplate.name` and `podTemplate.spec` together are rejected.** `apply` refuses it with:

  ```
  podTemplate.name and podTemplate.spec cannot both be set; use podTemplate.override to patch a named template
  ```

  Previously the agent used the named template and ignored the inline `spec`. Remove one of them;
  use `override` to change a named template for one job.
- **`workspaceSizeLimit` pins a template to Kubernetes.** A host agent has no equivalent of the
  workspace `sizeLimit`, so a template that sets it (as the old per-template value did) runs only on
  Kubernetes agents.

Re-applying or deleting a template affects **new runs only**: a run keeps the definition it was
created with, and a replay keeps it too. Deleting a template that jobs still name makes the next
run of each of them fail with `PodTemplate "<name>" is not declared`; `unified-cli podtemplate delete`
warns and asks for `--yes` when applied jobs name it, and prints how many applied jobs named the
template once it is deleted.

## What you will see

A Kubernetes agent whose config still has `podTemplates:` (logged as `load config`; the agent exits):

```
k8s agent config: "podTemplates" is no longer supported; declare pod templates on the controller with kind: PodTemplate (see docs/operator-manual/migrations/2026-12-09-controller-declared-pod-templates.md)
```

A Helm values file that still sets `agent.config.podTemplates` (the render fails):

```
agent.config.podTemplates is no longer supported; declare pod templates with kind: PodTemplate and list their service accounts in agent.config.podTemplatePolicy.allowServiceAccounts (see docs/operator-manual/migrations/2026-12-09-controller-declared-pod-templates.md)
```

A job that names a template that is not applied (HTTP 400 on trigger and webhook, logged for a
schedule, and the reason in the job's schedulability report):

```
PodTemplate "golang" is not declared
```

A Kubernetes agent whose `podTemplatePolicy` does not allow what the template sets (the first line of
the run's log; the run fails before any Pod exists):

```
k8s: pod template policy: PodTemplate "golang" sets 1 field(s) this agent does not allow: PodTemplate "golang".spec.template.serviceAccountName: selects ServiceAccount "ci-deployer" (allow with podTemplatePolicy.allowServiceAccounts: ["ci-deployer"] in the k8s-agent config); see "Pod template policy" in docs/operator-manual/kubernetes-integration.md
```

A new agent against a controller that does not know the resource (the agent exits; the text is in
the controller's response body):

```
unknown capability: podtemplate
```

A run that names a template and is claimed by a new agent when the controller sent no snapshot:

```
controller did not resolve podTemplate golang; upgrade the controller
```

A job that sets both `name` and `spec`:

```
podTemplate.name and podTemplate.spec cannot both be set; use podTemplate.override to patch a named template
```

While agents are being upgraded, or when no Kubernetes agent is registered, a run stays `Queued`
with one of these reasons (see [Run stays Queued: `requires a Kubernetes
agent`](../../troubleshooting/runs-and-scheduling.md#run-stays-queued-requires-a-kubernetes-agent)):

```
requires a Kubernetes agent: podTemplate "deploy" sets serviceAccountName
no registered agent provides capability podtemplate; upgrade the agents to run jobs that name a podTemplate or declare pod volumes
```

The second reason also covers a Kubernetes-only template when the only Kubernetes agent registered is
too old to advertise `podtemplate`.

Each has its own troubleshooting entry: [Agents and
enrollment](../../troubleshooting/agents-and-enrollment.md#a-kubernetes-agent-fails-at-startup-with-podtemplates-is-no-longer-supported),
[Runs and scheduling](../../troubleshooting/runs-and-scheduling.md#run-creation-fails-podtemplate-is-not-declared)
and [Steps and execution](../../troubleshooting/steps-and-execution.md#run-fails-immediately-on-kubernetes-k8s-pod-template-policy).

## Who can create templates

`podtemplate.write` is in the admin bundle only, and `podtemplate.read` is in every built-in role.
A custom role or service account that has to apply templates needs `podtemplate.write` listed
explicitly. A template synced from an AppSource is written as the system, so that permission is not
consulted: anyone who can push to the synced path can create or change templates, including ones
with `serviceAccountName`. `podTemplatePolicy` is the gate that remains, so keep
`allowServiceAccounts` short, and protect the template directory with branch protection or
CODEOWNERS (see [AppSource](../../user-guide/resources/app-source.md)).

## What did not change

- A job still selects a template with `podTemplate.name`, and `override`, `reuse`, `cleanWorkspace`
  and `workspace.mountPath` on the job work as before. `jobPodPolicy` still governs a job's own
  inline `spec` and `override`.
- A job's `spec.volumes` (named volumes, `kind: AgentVolume`) and a template's own `volumes`
  are independent.
- The default image for the primary `job` container is still the agent's `podImage` (Kubernetes) or
  `runnerImage` (host) when the template has no container named `job`.
