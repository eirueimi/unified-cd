# podTemplate.hostCompatible Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** A job opts in with `podTemplate.hostCompatible: true` so that Kubernetes scheduling/sizing settings no longer pin its pod to Kubernetes agents; host agents drop them and say so in the run log.

**Architecture:** The DSL classifier (`KubernetesOnlyReason`) reads the flag from the `JobPodTemplate` it already receives, skips a fixed set of droppable paths, and a new `HostDroppedPaths` lists them. `RequiredCaps` adds a new `hostcompat` capability when something would be dropped; new host agents advertise it, and `pod` implies it. The host claim path reuses the classifier and writes one run-log line per dropped path; the controller exposes the list in the schedulability report and the Web UI shows it.

**Tech Stack:** Go, Svelte 4 + Vitest.

**Spec:** `docs/superpowers/specs/2026-12-11-podtemplate-host-compatible-design.md`

## Global Constraints

- Field: `podTemplate.hostCompatible` (bool, YAML/JSON `hostCompatible`, omitempty) on `dsl.JobPodTemplate`. Default false; without it behaviour is byte-for-byte as today.
- Capability string: `hostcompat`, constant `dsl.CapHostCompat`.
- Droppable, pod level (key directly under the merged pod spec): `nodeSelector`, `affinity`, `tolerations`, `serviceAccountName`, `priorityClassName`, `topologySpreadConstraints`.
- Droppable, container level: `resources.requests` (non-empty), and any `resources.limits` entry the host cannot map: a key other than `cpu`/`memory`, or a non-string `cpu`/`memory` value.
- Never droppable (flag or not): every other pod-level key, `resources.claims` and any other `resources` key, container fields outside `HostSupportedContainerFields`, `env[].valueFrom`, non-emptyDir volumes and their mounts, `workspaceSizeLimit`, unhonoured securityContext.
- Dropped-path wording matches `KubernetesOnlyReason`: `<origin> sets <path>` (for example `podTemplate "gpu" sets nodeSelector`, `podTemplate.spec sets containers[build].resources.requests`). Values are never printed.
- `hostcompat` is required only when the flag is set AND `HostDroppedPaths` is non-empty.
- `podTemplateClass` (PodTemplate resource class) is unchanged.
- No Kubernetes preference: with no `agentSelector`, either kind of agent may claim.
- `docs/reference/field-reference.md` and `schemas/unified-cd.schema.json` are generated: run `go generate ./...`, never hand-edit.
- English only.

## Review Focus

- Flag set on a pod that also has a never-droppable field: still Kubernetes-only, and the reason names the never-droppable field, not a droppable one that sorts earlier (Task 1 test: `nodeSelector` + `initContainers` → reason mentions `initContainers`).
- Droppable field arriving via `podTemplate.override` containers (job override on a named template): origin is `podTemplate.override` (Task 1 test).
- A host agent whose runtime is missing (no `container`) must not advertise `hostcompat` alone in a way that matters; advertise it only alongside `container` (Task 2 test).
- A flagged run reaching an old controller path that recomputes caps (scheduler.go recomputes `RequiredCaps`): stays consistent because the function is shared (Task 1 covers `RequiredCaps`; no extra work).
- Flagged job where every droppable value is empty (`nodeSelector: {}` / `resources.requests: {}`): today `requests: {}` is not a reason; keep empty maps non-droppable-and-harmless so `HostDroppedPaths` is empty and no `hostcompat` is required (Task 1 test).

---

### Task 1: DSL field, classification, capability

**Files:**
- Modify: `internal/dsl/types.go` (`JobPodTemplate`), `internal/dsl/podtemplate.go`, `internal/dsl/capabilities.go`
- Generated: `docs/reference/field-reference.md`, `schemas/unified-cd.schema.json` (via `go generate ./...`)
- Test: `internal/dsl/podtemplate_needs_k8s_test.go` (or a new `podtemplate_hostcompat_test.go`), `internal/dsl/capabilities_test.go`

**Interfaces:**
- Produces:
  - `JobPodTemplate.HostCompatible bool \`yaml:"hostCompatible,omitempty" json:"hostCompatible,omitempty"\`` with a doc comment (it feeds the generated field reference): what it does and the droppable list.
  - `const CapHostCompat = "hostcompat"`; `ValidCapability` accepts it; `NormalizeCapabilities` adds it when `pod` is present (alongside the existing `securitycontext` rule).
  - `func HostDroppedPaths(pt *JobPodTemplate) []string` — droppable paths present in the merged pod (`effectivePod`), in the same deterministic order `KubernetesOnlyReason` walks (pod keys sorted, then containers in order, fields sorted); nil when `pt == nil`, when the flag is false, or when none are present.
  - `KubernetesOnlyReason(pt)` — when `pt.HostCompatible`, droppable paths are skipped; otherwise unchanged.
  - `RequiredCaps(spec)` — appends `CapHostCompat` when `len(HostDroppedPaths(spec.PodTemplate)) > 0` and the result is not `[native]`.

- [ ] **Step 1: Tests (table-driven).** For each droppable pod key and each droppable container case (`requests: {cpu: "1"}`, `limits: {nvidia.com/gpu: "1"}`, `limits: {cpu: 1}` numeric): without flag `KubernetesOnlyReason != ""` (today's behaviour, assert unchanged string); with flag `== ""` and `HostDroppedPaths` contains the expected `<origin> sets <path>` string. Never-droppable with flag still pins: `initContainers`, `hostNetwork`, `resources.claims`, container `ports`, `env valueFrom`, a PVC volume. Combined `nodeSelector` + `initContainers` with flag → reason mentions `initContainers`. Override origin: named template (with `Resolved`) whose job `Override` adds a container with `resources.requests` → path starts with `podTemplate.override`. Empty maps (`requests: {}`, `nodeSelector: {}`) with flag → `HostDroppedPaths` empty. `RequiredCaps`: flag + droppable → `[container, hostcompat]`; flag + nothing droppable → `[container]`; no flag + droppable → `[pod]`; flag + droppable + named template → `[container, podtemplate, hostcompat]` (assert exact order you choose and keep it stable); `native: true` + flag → `[native]`. `NormalizeCapabilities([pod])` contains `hostcompat`; `ValidCapability("hostcompat")`.
  - Note on `nodeSelector: {}`: today any pod-level key outside containers/volumes/securityContext pins, even empty. With the flag, an empty droppable key is neither pinning nor reported. Without the flag, keep today's behaviour.
- [ ] **Step 2:** `go test ./internal/dsl -run 'HostCompat|KubernetesOnly|RequiredCaps|Normalize'` → fails.
- [ ] **Step 3: Implement.** Keep one source of truth for the droppable set (for example `hostDroppablePodKeys` map plus a helper for the resources split) used by both `KubernetesOnlyReason` and `HostDroppedPaths`, so the two cannot disagree.
- [ ] **Step 4:** tests pass; `go test ./internal/dsl/...` all green.
- [ ] **Step 5:** `go generate ./...`; confirm the diff touches only the field reference and schema for `hostCompatible`.
- [ ] **Step 6:** Commit `feat(dsl): podTemplate.hostCompatible drops Kubernetes-only scheduling fields on host agents`.

### Task 2: Host agent

**Files:**
- Modify: `internal/agent/agent.go` (`agentCapabilities`, claim guard near the `KubernetesOnlyReason` call, run-log notice)
- Test: `internal/agent/claim_capabilities_test.go`, `internal/agent/claim_podtemplate_test.go` (or `claim_pod_test.go`)

**Interfaces:**
- Consumes: `dsl.CapHostCompat`, `dsl.HostDroppedPaths`, flag-aware `dsl.KubernetesOnlyReason` (Task 1).

- [ ] **Step 1: Tests.**
  - `agentCapabilities(true, false)` contains `hostcompat`; `agentCapabilities(false, false)` does not.
  - A claim whose `PodTemplate` has `HostCompatible: true`, a resolved template with `nodeSelector` and `serviceAccountName`, and a container with `resources.requests`: the claim is NOT failed by the guard, and the run log receives exactly one stepIndex -1 line per dropped path, of the form `<path>: ignored on host agent` (e.g. `podTemplate "gpu" sets serviceAccountName: ignored on host agent`), and no line contains the values used in the test (pick distinctive values like `sa-secret-name` and assert absence). Use the fake client/log capture the existing claim tests use.
  - Same claim without the flag still fails with today's "host agent cannot run this pod" message.
- [ ] **Step 2:** run the new tests → fail.
- [ ] **Step 3: Implement.** Add `dsl.CapHostCompat` next to `CapPodTemplate` (only when a runtime is present). After the guard passes and before the pod is built, for each `dsl.HostDroppedPaths(c.PodTemplate)` call `a.warnRun(ctx, c.RunID, path+": ignored on host agent")`. Update the `agentCapabilities` doc comment.
- [ ] **Step 4:** `go test ./internal/agent/...` green (skip-by-environment tests may skip).
- [ ] **Step 5:** Commit `feat(agent): run hostCompatible pods on host agents and log dropped fields`.

### Task 3: Controller schedulability and Web UI

**Files:**
- Modify: `internal/controller/schedulability.go` (`Schedulability`, `EvaluateSchedulability`, `reasonNoAgent`), `internal/controller/api_jobs.go` (early-return Schedulability literal)
- Modify: `web/src/routes/JobDetail.svelte`
- Test: `internal/controller/schedulability_test.go`, `web/src/routes/JobDetail.test.js`

**Interfaces:**
- Produces: `Schedulability.IgnoredOnHost []string \`json:"ignoredOnHost,omitempty"\`` = `dsl.HostDroppedPaths(spec.PodTemplate)`, set on every return path including the not-declared early return in `api_jobs.go`.

- [ ] **Step 1: Tests.**
  - Flagged spec with droppable fields + only an old host agent (caps `[native, container, podtemplate]`, no `hostcompat`) → not satisfiable; reason is exactly `no registered agent provides capability hostcompat; upgrade the host agents to run jobs that set podTemplate.hostCompatible`; `IgnoredOnHost` lists the paths.
  - Same spec + new host agent (with `hostcompat`) → satisfiable.
  - Same spec + Kubernetes agent caps `[pod, container, podtemplate]` (normalized) → satisfiable.
  - Unflagged spec with droppable fields → `IgnoredOnHost` empty, reason unchanged from today (`requires a Kubernetes agent: …`).
  - Web: `JobDetail` with a schedulability response carrying `ignoredOnHost: ["podTemplate \"gpu\" sets nodeSelector"]` shows a notice listing it (text `On a host agent these settings are ignored:` followed by the paths); no notice when absent.
- [ ] **Step 2:** run → fail.
- [ ] **Step 3: Implement.** In `reasonNoAgent`, mirror the existing `CapPodTemplate` branch: when `req` contains `hostcompat` and some agent covers `req` minus `hostcompat`, return the reason above. Order: keep the `podtemplate` branch first. Web: a neutral (not warning) notice under the tab bar, shown whether or not the job is satisfiable.
- [ ] **Step 4:** `go test ./internal/controller -run Schedulab` and `cd web && npx vitest run` pass; `npm run build` succeeds.
- [ ] **Step 5:** Commit `feat(controller,web): show settings a host agent would ignore`.

### Task 4: Documentation and example

**Files:**
- Modify: `docs/user-guide/resources/pod-template.md`, `docs/user-guide/writing-jobs/isolation-and-containers.md`, `docs/operator-manual/kubernetes-integration.md`, `docs/operator-manual/agents.md`, `docs/operator-manual/migrations/podtemplate-subfield-routing.md` (only where they state these fields always pin to Kubernetes or list capabilities)
- Create: `examples/jobs/host-compatible.yaml` (or the matching subdirectory convention under `examples/jobs/`)

- [ ] **Step 1:** `grep -rn -i "kubernetes-only\|nodeSelector\|tolerations\|serviceAccountName\|requires a Kubernetes agent\|capabilit" docs/user-guide docs/operator-manual` and list every statement that becomes wrong or incomplete.
- [ ] **Step 2:** Write the docs: what `hostCompatible` does; the droppable list and the never-droppable list (from Global Constraints); that dropped settings appear in the run log; that without `agentSelector` either agent kind may run the job, so a job that needs `serviceAccountName` should select a Kubernetes agent; the new `hostcompat` capability and "upgrade host agents" in the capability list; the Web UI notice.
- [ ] **Step 3:** Example job using a named PodTemplate with `nodeSelector` and `hostCompatible: true`, plus an `agentSelector` comment. Validate it the way other examples are validated (grep `examples/` in `*_test.go` for an examples test; if one exists, run it).
- [ ] **Step 4:** `mkdocs`-free check: every new relative link resolves (`grep -o '](.*\.md' ` and test paths exist).
- [ ] **Step 5:** Commit `docs: podTemplate.hostCompatible`.
