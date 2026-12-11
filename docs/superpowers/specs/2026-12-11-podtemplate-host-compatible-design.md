# podTemplate.hostCompatible: run Kubernetes-tuned pods on host agents

Status: draft for owner review (2026-12-11).

## Intent

Operators write PodTemplates and jobs for the Kubernetes agent, with
scheduling and sizing settings such as `nodeSelector`, `tolerations` or
`resources.requests`. They also want the same job (and the same named
PodTemplate) to run on a host agent.

Today any such setting makes the pod Kubernetes-only
(`dsl.KubernetesOnlyReason`, `internal/dsl/podtemplate.go`). The run then
requires the `pod` capability, and a job whose `agentSelector` points at a
host agent stays Queued forever.

The owner chose an explicit opt-in on the job (approach A below). A job sets
`podTemplate.hostCompatible: true` to say: "on a host agent, drop the
Kubernetes-only scheduling and sizing settings and run anyway."

## Goals

- New job field `podTemplate.hostCompatible` (bool, default false).
- With it set, the following no longer make the pod Kubernetes-only. On a
  Kubernetes agent they apply as today; on a host agent they are dropped.
  - Pod level (`podTemplate.spec` / the named template's spec):
    `nodeSelector`, `affinity`, `tolerations`, `serviceAccountName`,
    `priorityClassName`, `topologySpreadConstraints`.
  - Container level: `resources.requests`, and any `resources.limits` entry
    the host cannot map: keys other than `cpu` and `memory` (for example
    `nvidia.com/gpu`, `ephemeral-storage`), and a non-string `cpu`/`memory`
    value. `resources.claims` still pins the pod, whatever else the
    container sets.
- Everything else keeps today's classification. In particular these stay
  Kubernetes-only even with the flag, because dropping them changes what the
  job does, not only where it runs:
  - non-emptyDir volumes and their mounts, `env[].valueFrom`;
  - `initContainers`, `hostNetwork` and every other pod-level key not listed
    above;
  - container fields outside `HostSupportedContainerFields` (`ports`,
    probes, `workingDir`, …);
  - `resources.claims`, `workspaceSizeLimit`, securityContext values the host
    does not honour.
- With the flag set and only droppable settings present, the run requires
  `container` (plus `securitycontext` / `podtemplate` by today's rules), so
  both host and Kubernetes agents can claim it. `agentSelector` decides which,
  as today. Without an `agentSelector`, whichever eligible agent claims first
  runs it; there is no Kubernetes preference (owner decision). A job that must
  keep `serviceAccountName` and the other settings selects a Kubernetes agent
  with `agentSelector`, and the docs say so.
- When a host agent drops settings, the run log says so: one line per dropped
  setting path (for example
  `podTemplate "gpu-build" sets nodeSelector: ignored on host agent`). It
  does not print values.
- Without the flag, behaviour is byte-for-byte as today.

## Non-goals

- A flag on the PodTemplate resource (approach B). It can be added later on
  the same classifier.
- Automatic dropping without opt-in (approach C).
- Mapping any dropped setting to a host equivalent (for example GPU passthrough
  from `nvidia.com/gpu`).
- Changing the Kubernetes agent's pod building.

## Anti-goals

- A job without the flag must never land on a host agent because of this
  change.
- A host agent from before this change must never claim a run that depends on
  the flag. It would refuse the pod at claim time (`agent.go`, "host agent
  cannot run this pod") and fail the run.
- `serviceAccountName` being dropped must be visible in the run log, because
  the job then runs without that identity.

## Approaches considered

- **A. Opt-in on the job** (chosen). The job author decides whether losing,
  say, the service account is acceptable for that job.
- **B. Opt-in on the PodTemplate.** One switch for every job using the
  template, but the template author cannot judge each job.
- **C. Drop automatically.** No configuration, but existing jobs without an
  `agentSelector` could silently move to host agents and lose their service
  account.

## Design

### Classification

- `KubernetesOnlyReason` gains awareness of the flag. With
  `hostCompatible: true`, the droppable paths above are skipped; the first
  remaining Kubernetes-only path is returned as today.
- A second function lists the droppable paths actually present in the merged
  pod (the same "<origin> sets <path>" wording), for the run log and for the
  schedulability view.
- `podTemplateClass` (the PodTemplate resource's class shown in the API/UI)
  is unchanged: it describes the template alone, without a job's flag.

### Version skew

- New capability `hostcompat` (name left to the builder). New host agents
  advertise it whenever they have a container runtime (a pod run needs one
  anyway; no other probe or config gate). `ValidCapability` accepts it. `NormalizeCapabilities` adds it when `pod` is present, like
  `securitycontext`, so Kubernetes agents need no change.
- `RequiredCaps` appends it when the flag is set, the pod is not routed to
  `pod`, **and** the flag changed the classification: classifying the pod
  without the flag would pin it to Kubernetes. This is wider than "a path is
  dropped": a droppable key that is present but empty or null (`nodeSelector:
  {}`, a bare `affinity:`) drops nothing and is not logged, but a host agent
  from before the flag would classify it without the flag and refuse the run,
  so it still needs the capability. A flagged job with none of these keys needs
  nothing new, so it keeps running on old agents.
- Older host agents lack the capability and therefore never claim such runs.

### Wire

- `HostCompatible` is a plain YAML/JSON field on `dsl.JobPodTemplate`
  (`hostCompatible`), copied onto the claim like the rest of the job's
  `podTemplate`. The agent runs the same `dsl` classification itself; the
  controller does not precompute dropped paths.
- An old controller never sends the flag, but a new host agent with a
  container runtime cannot register with it at all: the controller rejects the
  `hostcompat` capability with `400 unknown capability: hostcompat` and the
  agent exits (controller first, as for `podtemplate`). A new Kubernetes agent
  advertises nothing new and is unaffected.

### Host agent

- The claim-time guard in `internal/agent/agent.go` uses the flag-aware
  classification, so it accepts the run.
- The host pod builder (`internal/agent/claim_pod.go`) already drops these
  settings. Container-level ones (`resources.requests`, extra `limits` keys)
  are logged at WARN in the agent log today; pod-level keys are dropped without
  any log. The run log is the user-facing notice for all of them; existing
  agent-log warnings stay as they are, and no new agent-log warnings are
  added: the "ignored on host agent" lines go to the run log only.

### Validation and visibility

- `hostCompatible` on a job without `podTemplate` (or with `native: true`)
  is accepted and has no effect. (My call: rejecting it would break a shared
  job template that sets it everywhere.)
- `GET /api/jobs/{name}/schedulability` adds `ignoredOnHost []string`, the
  droppable paths that a host agent would drop. It is empty unless the flag is
  set (without the flag nothing is dropped; the pod is Kubernetes-only).
- When a flagged run is unschedulable because the only matching host agents
  lack the new capability, the reason says to upgrade the host agent rather
  than naming the capability alone.
- Generated artefacts (job JSON schema, field reference) come from
  `go generate` per `AGENTS.md`; the builder checks whether the VS Code
  extension or Web UI carry hand-written copies. The Web UI job page shows it
  where it shows the schedulability reason today, if it shows one.

## Documentation

- `docs/reference/` job DSL page: the field, the droppable list, the
  never-droppable list.
- `docs/operator-manual/kubernetes-integration.md` and
  `docs/operator-manual/agents.md`: where they explain Kubernetes-only
  routing, mention the opt-in.
- `docs/operator-manual/migrations/podtemplate-subfield-routing.md` if it
  states that these fields always pin to Kubernetes.
- `examples/`: one job using the flag, if there is an examples directory for
  pod templates.

## Left to the builder

- Capability name and wire field names.
- How the run-log lines are emitted from the claim path.
- Tests at least for: classification with and without the flag for each
  droppable path; a non-droppable path still pinning with the flag;
  `RequiredCaps` with flag + droppable, flag + nothing to drop, no flag;
  `NormalizeCapabilities` adding the capability for `pod`; schedulability with
  an old host agent (unschedulable) and a new one (schedulable); the host
  claim guard accepting a flagged run; run-log lines naming paths without
  values.
