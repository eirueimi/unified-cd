# Controller-declared pod templates (`kind: PodTemplate`) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Move named pod templates from the Kubernetes agent's `podTemplates:` config to a controller resource, `kind: PodTemplate`. The controller resolves the template at run creation, stores a snapshot in the run, and routes on it. Both agent kinds run from the snapshot, and the Kubernetes agent checks the snapshot against a new `podTemplatePolicy`.

**Architecture:** A new resource (table `pod_templates`, API `/api/v1/pod-templates`, CLI, AppSource, Web UI) follows the `AgentVolume` pattern. At run creation the controller copies the template into the run spec as `podTemplate.resolved` (`dsl.ResolvedPodTemplate`). One classifier in `internal/dsl` (`KubernetesOnlyReason`) decides whether the merged pod (snapshot + override + `uses:` contributions) is host-runnable. `RequiredCaps` adds the new `podtemplate` capability whenever a template is named. Agents never look names up: the Kubernetes agent builds from `Resolved` and checks it with `podTemplatePolicy`; the host agent builds its claim pod from `dsl.EffectivePodTemplate` and gains `emptyDir` volumes with container `volumeMounts`.

**Tech Stack:** Go (controller, agents, CLI, `k8s.io/api` in the k8s agent), PostgreSQL migrations, chi, cobra, Svelte + Vite + vitest, Helm chart (Go render tests in `internal/helmchart`), mkdocs.

**Spec:** `docs/superpowers/specs/2026-12-09-podtemplate-resource-design.md` (owner-approved; read it together with this plan). Read the whole spec, including the commits titled "no agentSelector on PodTemplate" and "AppSource syncs PodTemplate".

## Global Constraints

- Everything written to the repo is English (AGENTS.md). Do not put PII in any file.
- Never read `secrets/` or `.env*`.
- `docs/reference/field-reference.md` and `schemas/unified-cd.schema.json` are generated. Never hand-edit them; run `go generate ./...` and commit the diff.
- Resource: `apiVersion: unified-cd/v1`, `kind: PodTemplate`, `metadata.name` is a DNS-1123 label. `spec` has `workspace`, `workspaceSizeLimit` and `template`. There is no `agentSelector` (owner decision).
- Table `pod_templates (name text PK, spec jsonb NOT NULL, created_at, updated_at)` in migration `042_pod_templates`. Same shape as `agent_volume_defs`.
- API: `POST /api/v1/pod-templates` (apply/upsert), `GET /api/v1/pod-templates`, `GET /api/v1/pod-templates/{name}`, `DELETE /api/v1/pod-templates/{name}`.
- Permissions: `podtemplate.read` in the viewer bundle (and so in every built-in role); `podtemplate.write` only in the admin bundle.
- Capability constant `dsl.CapPodTemplate = "podtemplate"`. Every run whose spec names a template requires it, together with `container` or `pod`.
- A template's `spec` is capped at 64 KiB (65536 bytes) of JSON at apply time.
- Verbatim strings:
  - `PodTemplate "<name>" is not declared`
  - `requires a Kubernetes agent: podTemplate "deploy" sets serviceAccountName` (inline: `requires a Kubernetes agent: podTemplate.spec sets ...`)
  - `controller did not resolve podTemplate <name>; upgrade the controller`
- The k8s agent refuses to start when its config still has a `podTemplates` key, using the same pattern as `errVolumesKeyRemoved`.
- Migration guide path: `docs/operator-manual/migrations/2026-12-09-controller-declared-pod-templates.md`. Every error string that points at the guide uses this path.
- Version skew: upgrade the controller first, then apply the `PodTemplate` resources, then upgrade the agents.
- Commit with `git -c user.name=eirueimi -c user.email="128969149+eirueimi@users.noreply.github.com" commit`. The message ends with these two lines:
  `Co-Authored-By: Claude Opus 5.5 <noreply@anthropic.com>`
  `Claude-Session: https://claude.ai/code/session_01G3NWwwXnjYtSfzJjZYTrnV`
- Store, controller and helm tests that start PostgreSQL need a running Docker daemon.

## Decisions this plan fixes (spec "left to the builder" plus gaps)

- **Type naming.** The schema generator takes a root kind's value from its Go struct name (`internal/dslschema/dslschema.go` `deriveRoots`). The job field type `dsl.PodTemplate` is therefore renamed to `dsl.JobPodTemplate` (Task 1), and the new resource struct takes the name `dsl.PodTemplate`. JSON and YAML tags do not change, so the wire format is the same.
- **Snapshot type.** `dsl.ResolvedPodTemplate{Workspace *WorkspaceConfig; WorkspaceSizeLimit string; Template map[string]any; UpdatedAt time.Time}`. The JSON keys are `workspace`, `workspaceSizeLimit`, `template` and `updatedAt`. It is stored on `JobPodTemplate.Resolved` with tags `yaml:"-" json:"resolved,omitempty"`, so a job's YAML cannot set it (KnownFields rejects it). The controller always overwrites it at run creation, and clears it when `name` is empty.
- **Merge rule.** `dsl.EffectivePodTemplate` starts from `Resolved.Template`. Override containers and volumes replace a same-name entry in place, or are appended (the same rule as `applyPatch`). `Workspace` is the job's own value, falling back to `Resolved.Workspace`. `Override` applies only to a named template, as today.
- **`workspaceSizeLimit` pins to Kubernetes.** A template that sets it is Kubernetes-only, with the reason `podTemplate "<name>" sets workspaceSizeLimit`. The spec's anti-goal is that a host agent never silently drops a field. See gap 2.
- **`podTemplate.name` together with `podTemplate.spec`** is rejected when a Job is applied: `podTemplate.name and podTemplate.spec cannot both be set; use podTemplate.override to patch a named template`. Today the spec is silently ignored. The migration guide lists the new error.
- **Replay** (`POST /runs/{id}/replay`) keeps the stored `resolved` snapshot, because it is the point-in-time counterpart. Trigger, webhook, schedule, `call:` and the web Rerun create new runs and resolve again.
- **Schedule with a missing template.** The fire is skipped with a Warn log and `last_fired_at` is left alone. This follows the existing param-validation precedent: the schedule fires on the first tick after the template is applied.
- **Templated images in `Resolved`.** `ExpandPodTemplateImages` expands them like the job's own images.
- **Pool hash.** The k8s pool key marshals the job template with `Resolved.UpdatedAt` zeroed, so it covers the snapshot's content but not its timestamp.
- **Host `emptyDir` lifecycle.**
  - Each claim pod creates one directory with `os.MkdirTemp(filepath.Dir(workDir), ".ucd-emptydir-")`. Each volume gets a subdirectory with mode `0777`, matching the Kubernetes `emptyDir` default.
  - The directory is removed in `closeAllLocked` and kept while the pod is pooled.
  - The fingerprint records the volume name, mount path and readOnly flag, never the host path.
  - At agent startup, `.ucd-emptydir-*` directories are swept together with orphaned claim-pod containers.

## Review Focus

1. **Stale or injected `resolved`.**
   - Input: a stored job spec or a replayed run whose JSON carries a `podTemplate.resolved` while `name` is empty.
   - Expected: the controller clears it on every creation path except replay. Agents never use a `Resolved` whose `Name` is empty.
   - Pinned by: Task 8 `TestResolveRunPodTemplate_ClearsResolvedWithoutName`; Task 3 `TestEffectivePodTemplate_IgnoresResolvedWithoutName`.
2. **Override replaces a template container that has a Kubernetes-only field with a portable one.**
   - Expected: the merged pod is portable. Classifying the template and the override separately would wrongly pin the run.
   - Pinned by: Task 4 `TestKubernetesOnlyReason_OverrideReplacesK8sOnlyContainer`.
3. **Sidecar log ordinals for a named template.**
   - Background: today `SidecarContainerNames` returns nothing for a named template.
   - Expected: the controller's planned steps, the k8s backend and the host claim pod derive the same ordinals from the merged pod, including override-appended sidecars.
   - Pinned by: Task 3 `TestSidecarContainerNames_NamedTemplateMergedOrder`; Task 13 `TestBuildPod_ContainerOrderMatchesSidecarNames`.
4. **A `uses:` contribution on a job that names a template.**
   - Background: today `mergeContribution` writes into `podTemplate.spec`, which a named template ignores.
   - Expected: the contribution joins the override. If it differs from a same-name template container, run creation fails.
   - Pinned by: Task 9 `TestMergeContribution_NamedTemplateGoesToOverride` and `TestMergeContribution_NamedTemplateConflictIsResolveError`.
5. **Re-applying an identical template.**
   - Expected: pooled Kubernetes pods stay reusable (the pool key ignores `updatedAt`). A changed template gets a new key.
   - Pinned by: Task 13 `TestPoolKey_IgnoresResolvedUpdatedAt` and `TestPoolKey_ChangesWithResolvedContent`.

---

### Task 1: Rename the job field type `dsl.PodTemplate` → `dsl.JobPodTemplate`

Mechanical rename that frees the struct name `PodTemplate` for the new root kind. It changes no behaviour and no wire format.

**Files:**
- Modify: `internal/dsl/types.go:557` and every reference in the repo (44 files, about 160 references; gopls updates all of them)
- Regenerate: `schemas/unified-cd.schema.json`, `docs/reference/field-reference.md`

**Interfaces:**
- Produces: `type JobPodTemplate struct` (same fields and tags as today's `PodTemplate`). `Spec.PodTemplate` keeps its field name and has type `*JobPodTemplate`.

- [ ] **Step 1: Rename with gopls**

Run: `gopls rename -w internal/dsl/types.go:557:6 JobPodTemplate` (point at the `PodTemplate` identifier of `type PodTemplate struct`; check the line first with `grep -n "^type PodTemplate struct" internal/dsl/types.go`).
Expected: `grep -rwn "dsl.PodTemplate\b" --include=*.go .` returns no type references. `Spec.PodTemplate` and `ClaimResponse.PodTemplate` fields are unchanged.

- [ ] **Step 2: Fix comments that name the type** where they read `PodTemplate` as a type (for example `PodTemplateNeedsKubernetes` docs). Leave function names alone.

- [ ] **Step 3: Regenerate and build**

Run: `go generate ./... && go build ./... && go vet ./...`
Expected: success. The schema definition `PodTemplate` is now named `JobPodTemplate` and the field reference heading changes with it.

- [ ] **Step 4: Run the affected tests**

Run: `go test -count=1 ./internal/dsl/... ./cmd/... ./internal/agent/... ./internal/k8sagent/... ./internal/gittemplate/...`
Expected: PASS.

- [ ] **Step 5: Commit** — `refactor(dsl): rename job podTemplate type to JobPodTemplate`

---

### Task 2: DSL resource `kind: PodTemplate` (types, parse, validation, example)

**Files:**
- Create: `internal/dsl/podtemplate_types.go`, `internal/dsl/podtemplate_parse.go`, `internal/dsl/podtemplate_resource_test.go`, `examples/resources/podtemplate.yaml`
- Modify: `internal/dslschema/dslschema.go:38-46` (add `"PodTemplate"` after `"AgentVolume"` in `rootDisplayOrder`), `internal/dsl/examples_parse_test.go` (route `kind: PodTemplate` to `ParsePodTemplate`, as is done for AgentVolume)
- Regenerate: schema and field reference

**Interfaces:**
- Produces:
  - `type PodTemplate struct { APIVersion, Kind string; Metadata Metadata; Spec PodTemplateSpec }`. Document it like `AgentVolume`.
  - `type PodTemplateSpec struct { Workspace *WorkspaceConfig; WorkspaceSizeLimit string; Template map[string]any }`. The YAML and JSON keys are `workspace`, `workspaceSizeLimit` and `template`, all omitempty.
  - `const MaxPodTemplateSpecBytes = 64 << 10`
  - `func ParsePodTemplate(r io.Reader) (*PodTemplate, error)` (strict decoder, like `ParseAgentVolume`)
  - `func (t *PodTemplate) Validate() error`

- [ ] **Step 1: Write failing tests** in `podtemplate_resource_test.go`

```go
func TestParsePodTemplate_Valid(t *testing.T)                // the spec's golang example parses; Spec.Template["serviceAccountName"]=="ci-deployer"
func TestPodTemplate_Validate_Errors(t *testing.T) {         // table; each case asserts require.ErrorContains
	// kind "Job"                          -> `unsupported kind "Job" (want "PodTemplate")`
	// metadata.name "Bad_Name"            -> "metadata.name is invalid"
	// two containers named job            -> `spec.template.containers: more than one container named "job"`
	// container "unified-artifact"        -> `spec.template.containers: name "unified-artifact" is reserved`
	// container "ucd-shim"                -> reserved
	// volume "workspace" / "ucd-tools"    -> `spec.template.volumes: name "workspace" is reserved`
	// volumeMounts name "cache" w/o volume-> `spec.template.containers[job].volumeMounts: volume "cache" is not declared in spec.template.volumes`
	// container name "Bad"                -> DNS-1123 error (ValidateDNS1123Label)
	// workspaceSizeLimit "-1Gi" / "abc"   -> "spec.workspaceSizeLimit"
	// workspace.mountPath "relative"      -> same message as a job's podTemplate.workspace.mountPath check
	// spec JSON of 70000 bytes            -> `spec is 7xxxx bytes of JSON; the limit is 65536 (64 KiB)`
	// unknown top-level key "agentSelector" in spec -> decode error (KnownFields)
}
func TestPodTemplate_Validate_NoJobContainerIsValid(t *testing.T) // sidecar-only template passes
```

- [ ] **Step 2: Run the tests and confirm they fail**

Run: `go test -count=1 ./internal/dsl/ -run 'PodTemplate_|ParsePodTemplate'`
Expected: FAIL (undefined: ParsePodTemplate).

- [ ] **Step 3: Implement the types and `Validate`.**
  - Reuse `validatePodTemplateSecurityContext`, `validatePodTemplateImages` and `validatePodTemplateNames` by wrapping the template as `&JobPodTemplate{Spec: t.Spec.Template, Workspace: t.Spec.Workspace}`.
  - Reuse the job's mount-path rule from `mountpath.go`. If needed, factor `validateWorkspaceMountPath`'s per-config check into `validateWorkspaceConfig(ws *WorkspaceConfig, path string) error` so both callers use it.
  - Check the size with `json.Marshal(t.Spec)`.

- [ ] **Step 4: Write `examples/resources/podtemplate.yaml`** (the spec's example, with a header comment on how to apply it), and register it in `TestExamplesParse`.

- [ ] **Step 5: Regenerate and test**

Run: `go generate ./... && go test -count=1 ./internal/dsl/... ./cmd/... ./internal/dslschema/... && go vet ./...`
Expected: PASS. The schema has a `PodTemplate` root whose `kind` const is `"PodTemplate"`, and the field reference has a `## PodTemplate` section.

- [ ] **Step 6: Commit** — `feat(dsl): kind: PodTemplate resource`

---

### Task 3: Snapshot field, effective pod, sidecar order, image expansion, name/spec exclusivity

**Files:**
- Modify: `internal/dsl/types.go` (`JobPodTemplate.Resolved`), `internal/dsl/podtemplate_types.go` (`ResolvedPodTemplate`), `internal/dsl/podtemplate.go` (`EffectivePodTemplate`), `internal/dsl/sidecar_logs.go:29`, `internal/dsl/image_template.go:~110-149` (`mapPodTemplateImages`), `internal/dsl/parse.go` (`Job.Validate`)
- Test: `internal/dsl/podtemplate_effective_test.go`, `internal/dsl/sidecar_logs_test.go`, `internal/dsl/image_template_test.go`, `internal/dsl/parse_test.go`

**Interfaces:**
- Produces:
  - `type ResolvedPodTemplate struct { Workspace *WorkspaceConfig \`json:"workspace,omitempty"\`; WorkspaceSizeLimit string \`json:"workspaceSizeLimit,omitempty"\`; Template map[string]any \`json:"template,omitempty"\`; UpdatedAt time.Time \`json:"updatedAt"\` }`. Give it the same `yaml` tags as `json`, because schemagen scans `*_types.go` and the type is reached only via a `yaml:"-"` field.
  - `JobPodTemplate.Resolved *ResolvedPodTemplate \`yaml:"-" json:"resolved,omitempty"\``
  - `func EffectivePodTemplate(pt *JobPodTemplate) *JobPodTemplate`:
    - When `pt == nil`, or `pt.Name == ""`, or `pt.Resolved == nil`, it returns `pt` itself, after setting `Resolved = nil` on a shallow copy when `Name == ""`.
    - Otherwise it returns a new value with `Name` kept, `Spec` set to a deep copy of `Resolved.Template` with the override merged in, `Workspace` set to the job's own value or else `Resolved.Workspace`, and `Reuse`/`CleanWorkspace` copied. `Override` and `Resolved` are nil.
    - It never mutates `pt`.
  - `func CheckPodTemplateResolved(pt *JobPodTemplate) error` returns `fmt.Errorf("controller did not resolve podTemplate %s; upgrade the controller", pt.Name)` when `pt != nil && pt.Name != "" && pt.Resolved == nil`, and nil otherwise.
  - `SidecarContainerNames(pt)` now reads `EffectivePodTemplate(pt).Spec["containers"]`.

- [ ] **Step 1: Write failing tests**

```go
func TestEffectivePodTemplate_MergesOverrideByName(t *testing.T)  // Resolved containers [job, db]; Override containers [db(image x), cache]; result containers names == [job, db, cache], db image == x; volumes merged the same way
func TestEffectivePodTemplate_WorkspaceJobWins(t *testing.T)      // job Workspace /w beats Resolved /r; nil job Workspace -> /r
func TestEffectivePodTemplate_DoesNotMutateInput(t *testing.T)    // Resolved.Template unchanged after call (deep compare)
func TestEffectivePodTemplate_IgnoresResolvedWithoutName(t *testing.T) // Name "" + Resolved set -> result.Resolved == nil, Spec untouched
func TestCheckPodTemplateResolved(t *testing.T)                   // Name "golang", Resolved nil -> EqualError "controller did not resolve podTemplate golang; upgrade the controller"
func TestSidecarContainerNames_NamedTemplateMergedOrder(t *testing.T) // == []string{"db","cache"} for the merge case above
func TestExpandPodTemplateImages_ExpandsResolved(t *testing.T)    // Resolved container image "img:{{ .Params.v }}" -> "img:1"; input not mutated
func TestJobValidate_NameAndSpecRejected(t *testing.T)            // ErrorContains "podTemplate.name and podTemplate.spec cannot both be set; use podTemplate.override to patch a named template"
func TestParse_ResolvedKeyRejected(t *testing.T)                  // job YAML with podTemplate.resolved -> decode error
```

- [ ] **Step 2: Confirm they fail** — `go test -count=1 ./internal/dsl/ -run 'Effective|CheckPodTemplateResolved|SidecarContainerNames|ExpandsResolved|NameAndSpec|ResolvedKey'` → FAIL.

- [ ] **Step 3: Implement.**
  - `mapPodTemplateImages` treats `Resolved.Template["containers"]` the way it treats `Spec`, copying on write. Its error prefix is `podTemplate "<name>" container`.

- [ ] **Step 4: Run** `go generate ./... && go test -count=1 -race ./internal/dsl/... && go vet ./...` → PASS. The generated schema must not gain a `resolved` property on `JobPodTemplate`.

- [ ] **Step 5: Commit** — `feat(dsl): podTemplate.resolved snapshot and effective pod`

---

### Task 4: Classifier, `podtemplate` capability, `RequiredCaps`, container-reference validation

**Files:**
- Modify: `internal/dsl/podtemplate.go`, `internal/dsl/capabilities.go`, `internal/dsl/container.go:230` (`ValidateContainerReferences`)
- Test: `internal/dsl/podtemplate_classify_test.go`, `internal/dsl/capabilities_test.go`, `internal/dsl/podtemplate_needs_k8s_test.go` (update)

**Interfaces:**
- Consumes: `EffectivePodTemplate` (Task 3).
- Produces:
  - `const CapPodTemplate = "podtemplate"`. `ValidCapability` accepts it. `NormalizeCapabilities` does not change.
  - `HostSupportedContainerFields` gains `"volumeMounts": true`. A mount is portable only if:
    - its `name` is an `emptyDir` volume of the merged pod;
    - its keys are only `name`, `mountPath` and `readOnly`;
    - `mountPath` passes `CheckContainerMountPath`.
  - `func KubernetesOnlyReason(pt *JobPodTemplate) string` returns "" when the merged pod is portable. Otherwise it returns `"<origin> sets <path>"` for the first offending field, in this deterministic order:
    1. `workspaceSizeLimit` of the snapshot.
    2. Pod-level keys in sorted order.
    3. Volumes in declared order.
    4. Containers in declared order; within a container, fields in sorted order.

    Origin:
    - `podTemplate "<name>"` for a snapshot field or a container/volume that came from the snapshot.
    - `podTemplate.override` for a container/volume whose name appears in `Override`.
    - `podTemplate.spec` for an inline spec.
    - An override set without a name gives the reason `podTemplate.override is set without podTemplate.name` (today's pin, kept).

    Paths: `serviceAccountName`, `volumes[cache].hostPath`, `volumes[cache].emptyDir.sizeLimit`, `volumes[cache].emptyDir.medium`, `containers[db].ports`, `containers[job].resources.requests`, `containers[job].env[FOO].valueFrom`, `containers[job].securityContext`, `containers[job].volumeMounts[x]`, `securityContext`.
  - `PodTemplateNeedsKubernetes(pt) bool` stays as `KubernetesOnlyReason(pt) != ""`.
  - `RequiredCaps(spec)`:
    - `native` → `[native]`.
    - Otherwise `[pod]` if the merged pod is Kubernetes-only. If not, `[container]`, plus `securitycontext` when `HasSecurityContext(EffectivePodTemplate(pt))`.
    - Then append `podtemplate` when `pt.Name != ""`.
    - A non-empty `Name` with `Resolved == nil` classifies as an empty base (portable) and still gets `podtemplate`.
  - `ValidateContainerReferences(spec)` collects names from `EffectivePodTemplate(spec.PodTemplate)` containers, plus `Override.Containers` when the template is unresolved.

- [ ] **Step 1: Write failing tests**

```go
func TestKubernetesOnlyReason_Table(t *testing.T) {
	// named "deploy", template {serviceAccountName: ci-deployer}           -> `podTemplate "deploy" sets serviceAccountName`
	// inline spec {nodeSelector: {...}}                                     -> `podTemplate.spec sets nodeSelector`
	// named, template volumes [{name: cache, emptyDir: {}}], job mounts it  -> ""
	// emptyDir {sizeLimit: 1Gi}                                             -> `podTemplate "deploy" sets volumes[cache].emptyDir.sizeLimit`
	// emptyDir {medium: Memory}                                             -> `... volumes[cache].emptyDir.medium`
	// volume hostPath                                                       -> `... volumes[cache].hostPath`
	// override container db with ports                                      -> `podTemplate.override sets containers[db].ports`
	// volumeMounts subPath                                                  -> `... containers[job].volumeMounts[cache]`
	// Resolved.WorkspaceSizeLimit "40Gi"                                    -> `podTemplate "deploy" sets workspaceSizeLimit`
	// resources.requests / env valueFrom keep today's pins with the new wording
}
func TestKubernetesOnlyReason_OverrideReplacesK8sOnlyContainer(t *testing.T) // template db has ports; override db without ports -> ""
func TestRequiredCaps_Named(t *testing.T) {
	// portable named          -> [container podtemplate]
	// portable named + secCtx -> [container securitycontext podtemplate]
	// k8s-only named          -> [pod podtemplate]
	// inline k8s-only         -> [pod] (no podtemplate)
	// inline emptyDir+mounts  -> [container]   (behaviour change; listed in migration guide)
}
func TestValidCapability_PodTemplate(t *testing.T)
func TestValidateContainerReferences_UsesResolved(t *testing.T) // step container "db" ok when Resolved defines db; "nope" -> `step "s" references container "nope", which is not defined in the job's podTemplate`
```

- [ ] **Step 2: Confirm they fail** — `go test -count=1 ./internal/dsl/ -run 'KubernetesOnlyReason|RequiredCaps|ValidCapability|ValidateContainerReferences'` → FAIL.

- [ ] **Step 3: Implement.**
  - Reuse `containerNeedsKubernetes`, `podSecurityNeedsKubernetes` and `containerSecurityNeedsKubernetes`. Give them reason-returning siblings, or wrap them, so the bool and reason forms cannot disagree.
  - Update the routing comments at `RequiredCaps` and in `HostSupportedContainerFields`.

- [ ] **Step 4: Run** `go test -count=1 -race ./internal/dsl/... ./internal/controller/ -run 'Schedulab|RequiredCaps' && go vet ./...` → PASS. Fix any expectation in `internal/controller` or `internal/paritycases` that only spelled out old capability sets, and say so in the commit body.

- [ ] **Step 5: Commit** — `feat(dsl): field classifier, podtemplate capability and routing`

---

### Task 5: Store — migration 042 and PodTemplate CRUD

**Files:**
- Create: `internal/store/migrations/042_pod_templates.up.sql`, `042_pod_templates.down.sql`, `internal/store/postgres_pod_templates_test.go`
- Modify: `internal/store/store.go` (record type and interface, next to the AgentVolume block at `:152` and `:591`), `internal/store/postgres.go` (methods after `DeleteAgentVolume`, about `:2975`)

**Interfaces:**
- Produces:
  - `type PodTemplateRecord struct { Name string; Spec []byte; UpdatedAt time.Time }`
  - `UpsertPodTemplate(ctx, name string, specJSON []byte) error`
  - `ListPodTemplates(ctx) ([]PodTemplateRecord, error)` (sorted by name)
  - `GetPodTemplate(ctx, name string) (*PodTemplateRecord, error)` ((nil, nil) when absent)
  - `DeletePodTemplate(ctx, name string) error` (deleting an absent name is not an error)
  - `CountJobsUsingPodTemplate(ctx, name string) (int, error)` — `SELECT count(*) FROM jobs WHERE spec->'podTemplate'->>'name' = $1`

- [ ] **Step 1: Write failing tests** `TestPodTemplateCRUD` (upsert two, list order, re-upsert bumps `UpdatedAt`, get absent → nil/nil, delete twice → no error) and `TestCountJobsUsingPodTemplate` (two jobs name `golang`, one names `other` → 2).
- [ ] **Step 2: Confirm they fail** — `go test -count=1 ./internal/store/ -run 'PodTemplate'` → FAIL.
- [ ] **Step 3: Write the migration** (`CREATE TABLE public.pod_templates (... CONSTRAINT pod_templates_pkey PRIMARY KEY (name))`; the down migration drops it) and the methods, copying the AgentVolume ones.
- [ ] **Step 4: Run** `go test -count=1 -race ./internal/store/ -run 'PodTemplate|Migrat' && go vet ./...` → PASS.
- [ ] **Step 5: Commit** — `feat(store): pod_templates table`

---

### Task 6: API, authorization and AppSource sync

**Files:**
- Create: `internal/controller/api_pod_templates.go`, `internal/controller/api_pod_templates_test.go`
- Modify:
  - `internal/api/types.go` (after the agent-volumes block, about `:566`)
  - `internal/controller/server.go:612-619` (new route block)
  - `internal/controller/authz_routes.go:170-172`
  - `internal/authz/catalogue.go` (constants, catalogue, viewer bundle) and `internal/authz/catalogue_test.go`
  - `internal/controller/appsource_apply.go` (`applyResource` and `deleteResource`; second pass with AgentVolume) and `internal/controller/appsource_apply_test.go`

**Interfaces:**
- Consumes: Task 2 `ParsePodTemplate`, Task 4 `KubernetesOnlyReason`, Task 5 store methods.
- Produces:
  - `api.ApplyPodTemplateRequest{YAML string \`json:"yaml"\`}`
  - `api.PodTemplateMeta`:
    - `Name string \`json:"name"\``
    - `Spec dsl.PodTemplateSpec \`json:"spec"\``
    - `Class string \`json:"class"\`` (`"portable"` or `"kubernetes-only"`)
    - `Reason string \`json:"reason,omitempty"\``
    - `UsedByJobs *int \`json:"usedByJobs,omitempty"\`` (GET by name only)
    - `UpdatedAt time.Time \`json:"updatedAt"\``
  - `func podTemplateClass(name string, spec dsl.PodTemplateSpec) (class, reason string)` classifies `&JobPodTemplate{Name: name, Resolved: &ResolvedPodTemplate{...spec}}`. It is recomputed on every read (Clarification 5).
  - `authz.PodTemplateRead = "podtemplate.read"` and `authz.PodTemplateWrite = "podtemplate.write"`, appended at the end of `catalogue` (positions 30-31, after `ServiceAccountToken`). Update the position comments.
  - Handlers: `handleApplyPodTemplate`, `handleListPodTemplates`, `handleGetPodTemplate`, `handleDeletePodTemplate`. Apply and delete call `s.guardManagedResource(ctx, "PodTemplate", name)`.

- [ ] **Step 1: Write failing tests**

```go
func TestPodTemplateAPI_ApplyListGetDelete(t *testing.T) // POST spec example -> 200, Meta.Class=="kubernetes-only", Reason==`podTemplate "golang" sets serviceAccountName`; GET list len 1; GET /golang UsedByJobs==0; DELETE -> 204; GET /golang -> 404
func TestPodTemplateAPI_InvalidYAML400(t *testing.T)     // reserved container name -> 400, body contains "is reserved"
func TestPodTemplateAPI_SizeCap400(t *testing.T)         // 70 KiB env value -> 400, body contains "the limit is 65536 (64 KiB)"
func TestPodTemplateAPI_Authz(t *testing.T)              // viewer: GET 200, POST 403; developer: POST 403; admin: POST 200
func TestApplyResource_PodTemplate(t *testing.T)         // add a PodTemplate doc to TestApplyResource_EachKind; deleteResource("PodTemplate", name) removes it
// catalogue_test: all[30]==PodTemplateRead, all[31]==PodTemplateWrite; viewer bundle contains "podtemplate.read"; developer lacks "podtemplate.write"
```

- [ ] **Step 2: Confirm they fail** — `go test -count=1 ./internal/authz/ ./internal/controller/ -run 'PodTemplate|Catalogue|Bundle|ApplyResource'` → FAIL.
- [ ] **Step 3: Implement.** Routes use `r.With(s.authorize)` like agent-volumes, so audit rows are written the same way. `TestEveryRegisteredRouteIsClassified` must pass.
- [ ] **Step 4: Run** `go test -count=1 -race ./internal/authz/... ./internal/controller/ -run 'PodTemplate|Route|Catalogue|Bundle|ApplyResource|AppSource' && go vet ./...` → PASS.
- [ ] **Step 5: Commit** — `feat(controller): PodTemplate API, permissions and AppSource sync`

---

### Task 7: CLI — `apply`, `export`, `podtemplate list|get|delete`

**Files:**
- Create: `internal/cli/podtemplate.go`, `internal/cli/podtemplate_test.go`
- Modify:
  - `internal/cli/apply.go` (`case "PodTemplate"` at the three switch sites, about `:130`, `:188` and `:246`)
  - `internal/cli/export.go` (`exportKindDir["PodTemplate"] = "pod-templates"`, an export block after AgentVolumes, the `Long` help text)
  - `internal/cli/root.go:100-123` (`root.AddCommand(newPodTemplateCmd(resolve))`)
  - `internal/cli/export_kind_completeness_test.go` (should now pass with PodTemplate as a schema root)

**Interfaces:**
- Produces:
  - `newPodTemplateCmd(resolve func() (Config, error)) *cobra.Command`, with subcommands:
    - `list`: table of NAME, CLASS, UPDATED.
    - `get <name>`: YAML of the resource, plus `# class: <class> (<reason>)` and `# used by N job(s)`.
    - `delete <name> [--yes]`: reads `UsedByJobs`. When it is non-zero and `--yes` is not set, the command exits non-zero with `PodTemplate "<name>" is named by N applied job(s); their next run will fail with: PodTemplate "<name>" is not declared. Re-run with --yes to delete it anyway`. Otherwise it deletes.
  - The export doc is `kind: PodTemplate` with `spec` from `Meta.Spec`, and it must round-trip through `ParsePodTemplate`.

- [ ] **Step 1: Write failing tests**
  - `TestPodTemplateDelete_RequiresYesWhenUsed`, with an httptest server returning `usedByJobs: 2`. Assert that no DELETE request is made and that the error contains `named by 2 applied job(s)`.
  - `TestPodTemplateDelete_UnusedDeletes`.
  - `TestPodTemplateList_PrintsClass`.
  - `TestApply_PodTemplateEndpoint` (POST to `/api/v1/pod-templates/`).
  - `TestExport_PodTemplateRoundTrip`.
- [ ] **Step 2: Confirm they fail** — `go test -count=1 ./internal/cli/ -run 'PodTemplate|ExportKind'` → FAIL.
- [ ] **Step 3: Implement**, following `appsource.go`'s list, get and delete commands.
- [ ] **Step 4: Run** `go test -count=1 -race ./internal/cli/... && go vet ./...` → PASS.
- [ ] **Step 5: Commit** — `feat(cli): podtemplate commands, apply and export`

---

### Task 8: Controller — resolve at run creation (all creation paths) and schedulability

**Files:**
- Create: `internal/controller/podtemplate_resolve.go`, `internal/controller/podtemplate_resolve_test.go`
- Modify:
  - `internal/controller/api_runs.go:55-96` (`createRunFromJob`; covers trigger and `call:` at `api_agent.go:1388`)
  - `internal/controller/api_webhooks.go:~314-326`
  - `internal/controller/scheduler.go:~180-195` (schedule fire)
  - `internal/controller/api_runs.go:~107-170` (`handleReplayRun`: leave the snapshot as stored; only routing is recomputed)
  - `internal/controller/api_jobs.go:241-266` (`serveJobSchedulability`)

**Interfaces:**
- Consumes: Task 3 types, Task 4 `RequiredCaps` and `ValidateContainerReferences`, Task 5 `GetPodTemplate`.
- Produces:
  - `type podTemplateNotDeclaredError struct{ Name string }` whose `Error()` returns exactly `PodTemplate "<name>" is not declared`.
  - `func (s *Server) resolveRunPodTemplate(ctx context.Context, runSpec []byte, spec *dsl.Spec) ([]byte, error)`:
    - When `spec.PodTemplate.Name != ""`, it loads the template. If none is found it returns `*podTemplateNotDeclaredError`.
    - Otherwise it sets `spec.PodTemplate.Resolved` and writes the same object under `podTemplate.resolved` in `runSpec`. Edit the JSON as a map with `UseNumber`, as `prepareRunSpec` does.
    - When `Name == ""`, it deletes any `podTemplate.resolved` from both.
    - When the spec has no `uses:` step, it then runs `dsl.ValidateContainerReferences(*spec)` and returns that error.
    - Callers compute `RequiredCaps(*spec)` after it.
  - HTTP mapping:
    - Trigger, `call:` and webhook return 400 with the error text. The webhook counts the event as `"error"`.
    - The schedule logs a Warn with the error, skips the fire, and leaves `last_fired_at` unchanged.
  - Schedulability: `serveJobSchedulability` resolves the template the same way. A missing template returns `Satisfiable:false, Reason: PodTemplate "<name>" is not declared`.

- [ ] **Step 1: Write failing tests** (controller tests use `storetest.NewTestPostgres`)

```go
func TestResolveRunPodTemplate_SnapshotStored(t *testing.T)        // apply template, trigger job naming it; GetRunSpec contains podTemplate.resolved.template.containers[0].image; run.RequiredCaps == [pod podtemplate] for the SA template
func TestResolveRunPodTemplate_NotDeclared400(t *testing.T)        // POST /api/v1/runs -> 400 body == `PodTemplate "missing" is not declared`
func TestResolveRunPodTemplate_ReapplyAffectsNewRunsOnly(t *testing.T) // run1 snapshot image a; re-apply image b; run1 spec still a, run2 b
func TestResolveRunPodTemplate_ClearsResolvedWithoutName(t *testing.T) // stored job spec JSON with resolved but no name -> run spec has no "resolved"
func TestResolveRunPodTemplate_InvalidContainerRef400(t *testing.T)    // step container "nope" with named template lacking it -> 400 containing `references container "nope"`
func TestWebhook_PodTemplateNotDeclared(t *testing.T)               // 400 + same text
func TestScheduleFire_PodTemplateNotDeclaredSkips(t *testing.T)     // no run created, last_fired_at unchanged
func TestReplay_KeepsSnapshot(t *testing.T)                          // re-apply template, replay -> new run spec has old snapshot
func TestJobSchedulability_PodTemplateNotDeclared(t *testing.T)
```

- [ ] **Step 2: Confirm they fail** — `go test -count=1 ./internal/controller/ -run 'ResolveRunPodTemplate|PodTemplateNotDeclared|Replay_KeepsSnapshot|JobSchedulability_PodTemplate'` → FAIL.
- [ ] **Step 3: Implement**, and update the routing comments at the three `RequiredCaps` call sites.
- [ ] **Step 4: Run** `go test -count=1 -race ./internal/controller/ && go vet ./...` → PASS.
- [ ] **Step 5: Commit** — `feat(controller): resolve and snapshot podTemplate at run creation`

---

### Task 9: `uses:` merge into the override, and post-resolution container validation for named templates

**Files:**
- Modify: `internal/gittemplate/resolve.go:302-358` (`mergeContribution`, `mergeDefs`), `internal/controller/scheduler.go:~410-423` (remove the named-template skip and validate on the resolved spec), `internal/dsl/parse.go:~180-192` (update the `specDefersContainerValidation` comment: named templates still defer at apply, now to run creation)
- Test: `internal/gittemplate/resolve_test.go`, `internal/controller/scheduler_test.go` (or the existing resolver test file)

**Interfaces:**
- Produces: `mergeContribution(spec *dsl.Spec, contrib podContribution) error`.
  - When `spec.PodTemplate.Name != ""`, contributions gap-fill into `spec.PodTemplate.Override` (created if nil), compared against the effective set (`EffectivePodTemplate` containers and volumes plus the existing override).
  - A name that is present with an equal definition is deduplicated.
  - A name that is present with a different definition gives the existing `newResolveError("%s %q is defined differently by the caller (or another uses template) and a uses template; ...")`.
  - A new name is appended to `Override`.
  - Inline specs keep today's behaviour.

- [ ] **Step 1: Write failing tests**
  - `TestMergeContribution_NamedTemplateGoesToOverride`: `Override.Containers` gains `db` and `Spec` stays nil.
  - `TestMergeContribution_NamedTemplateConflictIsResolveError`: the template defines `db:postgres:16` and the contribution `db:postgres:15`, so `IsResolveError` is true.
  - `TestMergeContribution_NamedTemplateIdenticalDedup`.
  - `TestResolveGitPendingRuns_ValidatesNamedTemplateRefs`: a resolved run naming a template without container `x` and a step `container: x` is Failed, with a System log containing `references container "x"`.
- [ ] **Step 2: Confirm they fail** — `go test -count=1 ./internal/gittemplate/ ./internal/controller/ -run 'MergeContribution_Named|ValidatesNamedTemplateRefs'` → FAIL.
- [ ] **Step 3: Implement.** `UpdateRunSpec` already recomputes `required_caps` from the merged spec (`postgres.go:~3443`). Add a store test assertion only if none covers the named case.
- [ ] **Step 4: Run** `go test -count=1 -race ./internal/gittemplate/... ./internal/controller/ && go vet ./...` → PASS.
- [ ] **Step 5: Commit** — `feat(gittemplate): uses: contributions join the override of a named template`

---

### Task 10: Queued reason names the Kubernetes-only field and the missing `podtemplate` capability

**Files:**
- Modify: `internal/controller/schedulability.go:37-62,180-226`
- Test: `internal/controller/schedulability_test.go`

**Interfaces:**
- Produces: `reasonNoAgent(agents []api.AgentInfo, req, sel []string, vols [][]string, declaredVolumes map[string]bool, podReason string) string`. `EvaluateSchedulability` passes `dsl.KubernetesOnlyReason(spec.PodTemplate)`. After the volume reasons, when no agent covers `req`:
  - If `req` contains `pod` and `podReason != ""`, the reason is `"requires a Kubernetes agent: " + podReason`.
  - Else if `req` contains `podtemplate` and some agent covers `req` without `podtemplate`, the reason is `no registered agent provides capability podtemplate; upgrade the agents to run jobs that name a podTemplate`.
  - Otherwise the reason is today's `no registered agent provides capability %v`.

- [ ] **Step 1: Write failing tests**
  - `TestSchedulability_K8sOnlyReason`: only host agents are registered and the template sets the SA, so Reason is `requires a Kubernetes agent: podTemplate "deploy" sets serviceAccountName`.
  - `TestSchedulability_InlineK8sOnlyReason` (`podTemplate.spec sets nodeSelector`).
  - `TestSchedulability_OldAgentsNeedUpgrade`: agents advertise `[native container]` and the portable named template needs `[container podtemplate]`, so the reason is the upgrade text.
- [ ] **Step 2: Confirm they fail** — `go test -count=1 ./internal/controller/ -run 'Schedulability_'` → FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** `go test -count=1 -race ./internal/controller/ -run 'Schedulab' && go vet ./...` → PASS.
- [ ] **Step 5: Commit** — `feat(controller): queued reason names the Kubernetes-only field`

---

### Task 11: Claim payload carries `resolved`

**Files:**
- Modify: `internal/controller/api_agent.go:~645-661` (comment only, unless the test shows a gap), `internal/api/types.go:283` (doc comment: `PodTemplate.Resolved` is operator content, the rest is job content)
- Test: `internal/controller/api_agent_claim_test.go` (or the existing claim test file)

**Interfaces:**
- Produces: `api.ClaimResponse.PodTemplate.Resolved` arrives as stored in the run, with images expanded (Task 3). There is no new field: `Resolved` travels inside `podTemplate` as `"resolved"`.

- [ ] **Step 1: Write failing tests**
  - `TestClaim_PodTemplateResolvedDelivered`: create a run naming a template whose image is `golang:{{ .Params.v }}` and claim it. Assert `resp.PodTemplate.Name=="golang"`, `resp.PodTemplate.Resolved.Template` container image `golang:1.24`, and `resp.PodTemplate.Override` unchanged.
  - `TestClaim_PodTemplateRequiresCapability`: an agent claiming with caps `[native container]` gets no run; one with `[native container podtemplate]` gets it.
- [ ] **Step 2: Run** `go test -count=1 ./internal/controller/ -run 'Claim_PodTemplate'`. These may already pass after Tasks 3, 4 and 8; if so, keep them as regression tests and note that in the commit.
- [ ] **Step 3: Fix any gap** found by the tests (for example, an image-expansion error prefix).
- [ ] **Step 4: Run** `go test -count=1 -race ./internal/controller/ && go vet ./...` → PASS.
- [ ] **Step 5: Commit** — `test(controller): claim delivers the podTemplate snapshot`

---

### Task 12: k8s agent — `podTemplatePolicy` and the controller-too-old check

**Files:**
- Modify: `internal/k8sagent/config.go` (field, strict decode and `validate` beside `jobPodPolicy`), `internal/k8sagent/podpolicy.go:180-298`, `internal/k8sagent/agent.go:~365-379`
- Test: `internal/k8sagent/podpolicy_test.go`, `internal/k8sagent/config_test.go`, `internal/k8sagent/agent_test.go` (claim path)

**Interfaces:**
- Consumes: `dsl.CheckPodTemplateResolved`, `JobPodTemplate.Resolved`.
- Produces:
  - `Config.PodTemplatePolicy JobPodPolicy \`yaml:"podTemplatePolicy,omitempty"\``. Its zero value is the most restrictive policy. It is strictly decoded with `rejectUnknownPodTemplatePolicyKeys` (generalize the jobPodPolicy helper to take the key) and validated with `podTemplatePolicy: %w`.
  - `JobPodPolicyError` gains `Policy string` (`"jobPodPolicy"` or `"podTemplatePolicy"`) and `Template string`. `PodPolicyViolation.String()` writes `(allow with <Policy>.<Allow> in the k8s-agent config)`.
  - The podTemplatePolicy message is `k8s: pod template policy: PodTemplate "<name>" sets N field(s) this agent does not allow: <violations>; see "Pod template policy" in docs/operator-manual/kubernetes-integration.md`.
  - The jobPodPolicy message keeps its prefix. It drops the sentence about agent-side podTemplates and says instead `Controller-declared PodTemplates are checked by podTemplatePolicy`.
  - Violation paths in the snapshot start with `PodTemplate "<name>".spec.template`.
  - `func (a *K8sAgent) checkClaimPodPolicy(pt *dsl.JobPodTemplate) error` runs in this order:
    1. `dsl.CheckPodTemplateResolved(pt)`.
    2. `podTemplatePolicy` on `podSpecFromMap(pt.Resolved.Template)` (all of it is checked; nothing is trusted).
    3. `jobPodPolicy.checkOverride(base=snapshot, pt.Override, reserved)`, or the inline-spec check when `Name == ""`.

    It replaces the `checkJobPodTemplate(a.cfg.PodTemplates, ...)` call at `agent.go:370`. The exported `CheckJobPodTemplate` loses its `agentTmpls` parameter.
  - `CheckJobMountPaths` receives `dsl.EffectivePodTemplate(c.PodTemplate)`.

- [ ] **Step 1: Write failing tests**

```go
func TestPodTemplatePolicy_ZeroValueRefusesServiceAccount(t *testing.T) // snapshot SA ci-deployer -> *JobPodPolicyError, Policy=="podTemplatePolicy", Error() contains `PodTemplate "deploy".spec.template.serviceAccountName` and "podTemplatePolicy.allowServiceAccounts"
func TestPodTemplatePolicy_AllowsListedServiceAccount(t *testing.T)
func TestPodTemplatePolicy_OverrideStillJobPolicy(t *testing.T)    // allowed snapshot + override adding hostPath volume -> error Policy=="jobPodPolicy", path podTemplate.override.volumes[0]
func TestCheckClaimPodPolicy_Unresolved(t *testing.T)               // Name set, Resolved nil -> EqualError "controller did not resolve podTemplate golang; upgrade the controller"
func TestLoadConfig_PodTemplatePolicyUnknownKey(t *testing.T)       // podTemplatePolicy: {allowServiceAcounts: [x]} -> error containing "podTemplatePolicy"
```

- [ ] **Step 2: Confirm they fail** — `go test -count=1 ./internal/k8sagent/ -run 'PodTemplatePolicy|CheckClaimPodPolicy'` → FAIL.
- [ ] **Step 3: Implement.** In the claim path, a refusal calls `a.failRun(ctx, c.RunID, err.Error())` before the pool or any volume lock, as today.
- [ ] **Step 4: Run** `go test -count=1 -race ./internal/k8sagent/... && go vet ./...` → PASS.
- [ ] **Step 5: Commit** — `feat(k8sagent): podTemplatePolicy checks the controller-declared template`

---

### Task 13: k8s agent — build from `Resolved`, pool key, workspace limit, remove `podTemplates`, advertise `podtemplate`

**Files:**
- Modify:
  - `internal/k8sagent/podbuilder.go:157-210,557-570` (`BuildPod`, `resolveWorkspaceConfig`)
  - `internal/k8sagent/pool.go:60-101,~205-265`
  - `internal/k8sagent/volumes.go:599,655`
  - `internal/k8sagent/workspace_limit.go:100-120`
  - `internal/k8sagent/config.go` (delete `PodTemplates`, `AgentPodTemplate`, the template loop in `Validate`, `rejectRemovedWorkspacePVC`; change `WorkspaceSizeLimitFor`; add `errPodTemplatesKeyRemoved`)
  - `internal/k8sagent/agent.go:105,113,~405-412`
- Test: `podbuilder_test.go`, `pool_test.go`, `config_test.go`, `workspace_limit_test.go`, `volumes_agent_test.go` (update callers)

**Interfaces:**
- Produces:
  - `func BuildPod(runID, namespace string, jobTmpl *dsl.JobPodTemplate, fallbackImage string, sidecar SidecarSpec, shimImage string, vols []PodVolume) (*corev1.Pod, error)`. The named branch uses `podSpecFromMap(jobTmpl.Resolved.Template)` plus `applyPatch(Override)`. A nil `Resolved` returns the `CheckPodTemplateResolved` error.
  - `func resolveWorkspaceConfig(jobTmpl *dsl.JobPodTemplate) *dsl.WorkspaceConfig` (the job's own value, else `Resolved.Workspace`).
  - `func poolKey(jobTmpl *dsl.JobPodTemplate, fallbackImage string, sidecar SidecarSpec, shimImage string) string` and `poolKeyWithLimit(..., workspaceLimit string)`. They drop `templateName`, `agentTmpls` and the `AgentTemplate` field, and marshal a copy with `Resolved.UpdatedAt` zeroed.
  - `PodPool.ClaimPod(ctx, runID string, jobTmpl *dsl.JobPodTemplate, fallbackImage string, sidecar SidecarSpec, shimImage string)`. `limitFor` becomes `func(jobTmpl *dsl.JobPodTemplate) (resource.Quantity, bool)`.
  - `func (c *Config) WorkspaceSizeLimitFor(jobTmpl *dsl.JobPodTemplate) (resource.Quantity, bool, error)` uses `Resolved.WorkspaceSizeLimit` (field label `PodTemplate "<name>".spec.workspaceSizeLimit`) before the global value.
  - `var errPodTemplatesKeyRemoved = errors.New(\`k8s agent config: "podTemplates" is no longer supported; declare pod templates on the controller with kind: PodTemplate (see docs/operator-manual/migrations/2026-12-09-controller-declared-pod-templates.md)\`)`. A `rejectPodTemplatesKey` with the same shape as `rejectVolumesKey` is called from `LoadConfig`.
  - `k8sAgentCapabilities()` returns `[pod container podtemplate]`. Update its comment: a new agent against an old controller fails registration with `unknown capability: podtemplate`, which enforces "upgrade the controller first".
  - `newK8sBackend(..., dsl.SidecarContainerNames(c.PodTemplate), ...)` already uses the merged order (Task 3).

- [ ] **Step 1: Write failing tests**

```go
func TestBuildPod_NamedFromResolved(t *testing.T)                 // Resolved SA ci-deployer + override db image -> pod.Spec.ServiceAccountName=="ci-deployer", db image overridden
func TestBuildPod_ContainerOrderMatchesSidecarNames(t *testing.T) // non-job container names of pod (before sidecar injection) == dsl.SidecarContainerNames(jobTmpl)
func TestBuildPod_WorkspaceFromResolved(t *testing.T)
func TestPoolKey_IgnoresResolvedUpdatedAt(t *testing.T)
func TestPoolKey_ChangesWithResolvedContent(t *testing.T)
func TestWorkspaceSizeLimitFor_Resolved(t *testing.T)             // Resolved 40Gi beats global 20Gi
func TestLoadConfig_PodTemplatesKeyRemoved(t *testing.T)          // `podTemplates: {}` and a populated map -> errors.Is(err, errPodTemplatesKeyRemoved)
func TestK8sAgentCapabilities_PodTemplate(t *testing.T)
```

- [ ] **Step 2: Confirm they fail** — `go test -count=1 ./internal/k8sagent/ -run 'BuildPod_Named|ContainerOrder|WorkspaceFromResolved|PoolKey_|WorkspaceSizeLimitFor_Resolved|PodTemplatesKeyRemoved|Capabilities_PodTemplate'` → FAIL.
- [ ] **Step 3: Implement and update every existing caller and test.** Check with `grep -rn "PodTemplates\|AgentPodTemplate\|agentTmpls" internal/k8sagent cmd`: zero hits must remain.
- [ ] **Step 4: Run** `go build ./... && go test -count=1 -race ./internal/k8sagent/... ./cmd/... && go vet ./...` → PASS.
- [ ] **Step 5: Commit** — `feat(k8sagent): build pods from the resolved template; remove podTemplates config`

---

### Task 14: Host agent — `emptyDir` volumes and container `volumeMounts` in the claim pod

**Files:**
- Modify:
  - `internal/agent/claim_pod.go` (`containerDef`, `parseContainerDef`, `claimContainerDefs`, `claimPodManager` fields, `Start`, `closeAllLocked`)
  - `internal/agent/claim_pod_security.go:~200-215` (fsGroup over emptyDir dirs)
  - `internal/agent/pool_host.go` (fingerprint covers the mounts via `Defs`)
  - The orphan claim-pod sweep at agent startup (find it with `grep -rn "claimPodLabels" internal/agent`)
- Test: `internal/agent/claim_pod_test.go`, `internal/agent/pool_host_test.go`

**Interfaces:**
- Produces:
  - `type emptyDirMount struct { Volume, MountPath string; ReadOnly bool }`. `containerDef.EmptyDirMounts []emptyDirMount` is JSON-encoded in the fingerprint and carries no host path.
  - `claimContainerDefs(pt *dsl.JobPodTemplate, runnerImage string) ([]containerDef, error)` reads `pt.Spec["volumes"]` and keeps only `emptyDir` volumes. A mount of anything else returns `claim pod: container "<c>": volumeMount "<v>" is not an emptyDir volume; the controller routes such jobs to Kubernetes agents` (defensive). `parseContainerDef` no longer warns on `volumeMounts`.
  - `claimPodManager.emptyDirRoot string` is created in `Start` (see the Decisions section), with one `0777` subdirectory per declared emptyDir. Each container's `Mounts` is `containerMounts()` plus its own emptyDir binds. The pause container also mounts every emptyDir at `/.ucd-emptydir/<name>`, so the fsGroup helper can chown them. `closeAllLocked` removes `emptyDirRoot` after the containers.
  - The startup sweep removes `<workspace parent>/.ucd-emptydir-*` directories that no live pooled pod owns.

- [ ] **Step 1: Write failing tests** (fake runtime, as in the existing claim pod tests)

```go
func TestClaimPod_EmptyDirSharedBetweenContainers(t *testing.T) // job and db mount "cache" at /cache and /data -> both CreateSpecs carry a Mount with the SAME HostPath under emptyDirRoot, ContainerPath /cache and /data
func TestClaimPod_EmptyDirRemovedOnClose(t *testing.T)          // after CloseAll the emptyDirRoot no longer exists
func TestClaimPod_EmptyDirReadOnly(t *testing.T)                // readOnly: true -> Mount.ReadOnly
func TestClaimPod_NonEmptyDirMountFails(t *testing.T)           // hostPath volume mounted -> error contains "is not an emptyDir volume"
func TestHostPodFingerprint_EmptyDirNoHostPath(t *testing.T)    // two managers with different emptyDirRoot, same template -> equal fingerprints
func TestClaimPod_EmptyDirKeptWhenPooled(t *testing.T)          // released to pool -> dir still exists; reuse -> same HostPath
```

- [ ] **Step 2: Confirm they fail** — `go test -count=1 ./internal/agent/ -run 'EmptyDir|NonEmptyDirMount'` → FAIL.
- [ ] **Step 3: Implement.** Keep `TestClaimPod_CreateSpecsCarryNoRunSpecificValues` green, and update the "Create-time audit" comment on `Start`.
- [ ] **Step 4: Run** `go test -count=1 -race ./internal/agent/... && go vet ./...` → PASS. On Windows, run `go vet` for `GOOS=linux` too: `GOOS=linux go vet ./internal/agent/...`.
- [ ] **Step 5: Commit** — `feat(agent): emptyDir volumes and volumeMounts in the host claim pod`

---

### Task 15: Host agent — run from `Resolved`, defensive checks, advertise `podtemplate`

**Files:**
- Modify: `internal/agent/agent.go:~385-400` (`agentCapabilities`), `internal/agent/agent.go:~1150-1300` (claim path: compute the effective template once and use it for `claimNeedsRunnerImage`, `hostNamedMountPath`, `newClaimPodManager`, `claimContainerDefs`, `podSecurityContext`, `Start`, `prepareReuse`)
- Test: `internal/agent/agent_test.go` (or the claim-path test file), `internal/agent/capabilities_test.go`

**Interfaces:**
- Produces:
  - `agentCapabilities(runtimeAvailable, secCtx bool) []string` adds `dsl.CapPodTemplate` whenever `runtimeAvailable` is true.
  - At claim start for a non-native claim:
    1. `if err := dsl.CheckPodTemplateResolved(c.PodTemplate); err != nil { a.failRun(ctx, c.RunID, err.Error()); return }`
    2. `pt := dsl.EffectivePodTemplate(c.PodTemplate)`
    3. `if r := dsl.KubernetesOnlyReason(c.PodTemplate); r != "" { a.failRun(ctx, c.RunID, "host agent cannot run this pod: "+r+"; the controller routes such runs to Kubernetes agents (is the controller older than this agent?)"); return }`

    From then on the claim path uses `pt` and never `c.PodTemplate`. That holds for pod building, the pool fingerprint and `SidecarHandles`, which already call `SidecarContainerNames`.

- [ ] **Step 1: Write failing tests**
  - `TestAgentCapabilities_PodTemplate`: `(true,false)` gives `[native container podtemplate]` and `(false,false)` gives `[native]`.
  - `TestHostClaim_NamedTemplateUsesResolved`: the claim names `golang` with `Resolved` containers `job` (image `golang:1.24`) and `db`, so the fake runtime creates `golang:1.24` and `db`.
  - `TestHostClaim_UnresolvedFails`: the run fails with `controller did not resolve podTemplate golang; upgrade the controller`.
  - `TestHostClaim_KubernetesOnlyFails`: `Resolved` sets the SA, so the run fails with a message containing `podTemplate "golang" sets serviceAccountName`.
- [ ] **Step 2: Confirm they fail** — `go test -count=1 ./internal/agent/ -run 'AgentCapabilities_PodTemplate|HostClaim_'` → FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** `go test -count=1 -race ./internal/agent/... ./cmd/unified-cd-agent/... && go vet ./...` → PASS.
- [ ] **Step 5: Commit** — `feat(agent): run named templates from the controller snapshot`

---

### Task 16: Web UI — read-only Pod templates page

**Files:**
- Create: `web/src/routes/PodTemplateList.svelte`, `web/src/routes/PodTemplateList.test.js`
- Modify: `web/src/App.svelte:22,33,78` (import, route `"/pod-templates": PodTemplateList`, nav link `Pod templates` gated by `allows($grants, 'podtemplate.read')`)

**Interfaces:**
- Consumes: `GET /api/v1/pod-templates` → `PodTemplateMeta[]` (Task 6).
- Produces:
  - The page lists Name, Class (`Portable`, or `Kubernetes-only` with `reason` beneath it), Containers (names from `spec.template.containers`, `job` first when present), Service account (`spec.template.serviceAccountName` or `—`), and Updated.
  - It has no write actions, so `ui-actions.json` is unchanged.
  - The empty state reads `No pod templates. Apply one with unified-cli apply -f podtemplate.yaml.`

- [ ] **Step 1: Write failing tests**, modelled on `AgentVolumeList.test.js`:
  - It renders two rows. The Kubernetes-only row shows the reason text `podTemplate "deploy" sets serviceAccountName`.
  - The empty state text appears for an empty list.
  - A fetch error shows the error banner.
  - `App` hides the nav link without `podtemplate.read`.
- [ ] **Step 2: Confirm they fail** — `cd web && npx vitest run src/routes/PodTemplateList.test.js` → FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** `cd web && npm test && npm run build` → PASS, and the build succeeds.
- [ ] **Step 5: Commit** — `feat(web): Pod templates page`

---

### Task 17: Helm chart — service accounts from `podTemplatePolicy`; reject `podTemplates`

**Files:**
- Modify:
  - `charts/unified-cd/templates/_helpers.tpl:98-124` (`unified-cd.storeServiceAccounts`) and the validation block (`:~185-230`)
  - `charts/unified-cd/values.yaml:~75-85` (comments)
  - `charts/unified-cd/values.schema.json` (only if it enumerates `agent.config` keys)
  - `charts/unified-cd/README.md`
- Test: `internal/helmchart/policy_test.go` (or `agent_test.go`)

**Interfaces:**
- Produces:
  - `storeServiceAccounts` returns `default`, plus `agent.config.podTemplatePolicy.allowServiceAccounts`, plus `agent.config.jobPodPolicy.allowServiceAccounts`, sorted and de-duplicated.
  - A config that sets `agent.config.podTemplates` fails rendering with: `agent.config.podTemplates is no longer supported; declare pod templates with kind: PodTemplate and list their service accounts in agent.config.podTemplatePolicy.allowServiceAccounts (see docs/operator-manual/migrations/2026-12-09-controller-declared-pod-templates.md)`

- [ ] **Step 1: Write failing tests**
  - `TestStoreServiceAccounts_PodTemplatePolicy`: `podTemplatePolicy.allowServiceAccounts: [ci-deployer]` and `jobPodPolicy.allowServiceAccounts: [builder]`. The rendered store-credential policy lists `[builder ci-deployer default]`.
  - `TestRender_PodTemplatesKeyFails`: the render error contains `agent.config.podTemplates is no longer supported`.
  - Update or remove existing tests that fed `podTemplates`.
- [ ] **Step 2: Confirm they fail** — `go test -count=1 ./internal/helmchart/ -run 'PodTemplate'` → FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** `go test -count=1 ./internal/helmchart/... && helm lint charts/unified-cd && helm template t charts/unified-cd -f charts/unified-cd/bundles/install.values.yaml >/dev/null` → PASS.
- [ ] **Step 5: Commit** — `feat(chart): store service accounts from podTemplatePolicy; reject podTemplates`

---

### Task 18: Docs, examples, migration guide, README

**Files:**
- Create:
  - `docs/user-guide/resources/pod-template.md`. It covers:
    - the resource;
    - the field classes table from the spec;
    - the routing rules;
    - the snapshot semantics (re-apply affects new runs only, replay keeps the snapshot);
    - the delete behaviour and `--yes`;
    - the 64 KiB cap;
    - the Web UI page;
    - that there is no `agentSelector`.
  - `docs/operator-manual/migrations/2026-12-09-controller-declared-pod-templates.md`. It contains:
    - an upgrade-order section;
    - a before→after YAML table (`podTemplates.<name>.spec` → `spec.template`; `workspace` and `workspaceSizeLimit` unchanged; SA → `podTemplatePolicy.allowServiceAccounts`);
    - the behaviour changes: an inline `emptyDir` with `volumeMounts` becomes host-runnable; `name` and `spec` together are rejected; `workspaceSizeLimit` pins to Kubernetes;
    - the error strings, verbatim: `"podTemplates" is no longer supported`, the chart error, `PodTemplate "<name>" is not declared`, `controller did not resolve podTemplate <name>; upgrade the controller`, `unknown capability: podtemplate`, the podTemplatePolicy refusal, and the name+spec error.
- Modify:
  - `mkdocs.yml` (nav entries next to AgentVolume at `:118`, plus the migrations list)
  - `docs/user-guide/resources/index.md`
  - `docs/user-guide/resources/app-source.md`: add `PodTemplate` to the kind list (about `:140`) and to the second pass (`:141`). Add a warning that names PodTemplate: a pusher can create templates, including ones with `serviceAccountName`; `podTemplatePolicy` is the gate; protect the template directory with branch protection or CODEOWNERS.
  - `docs/user-guide/writing-jobs/isolation-and-containers.md`, `job-structure.md`, `templates-and-reuse.md` (`uses:` with a named template joins the override)
  - `docs/reference/configuration.md` (remove k8s `podTemplates`; add `podTemplatePolicy`)
  - `docs/operator-manual/agents.md`, `kubernetes-integration.md` (new "Pod template policy" section, which the error message points at), `authorization.md` (permission rows, bundles, route rows like `:37`, `:61`, `:87`)
  - `docs/reference/cli.md` (or wherever `unified-cli` commands are listed)
  - `docs/troubleshooting/runs-and-scheduling.md` (not declared; `requires a Kubernetes agent: ...`; the upgrade-agents reason), `docs/troubleshooting/agents-and-enrollment.md` (`unknown capability: podtemplate`; the controller-too-old message; the `podTemplates` startup error), `docs/troubleshooting/steps-and-execution.md` (policy refusal)
  - `docs/getting-started/quickstart.md` (check only)
  - `examples/config/k8s-agent.yaml` (drop `podTemplates`; add a commented `podTemplatePolicy`), `examples/jobs/k8s/pod-named.yaml` (point at `examples/resources/podtemplate.yaml`)
  - `charts/unified-cd/README.md` (if Task 17 did not already cover it)
  - `README.md` (feature summary)

- [ ] **Step 1: Write and edit the docs listed above.** Old migration guides that mention `podTemplates:` are historical; leave them, but add a one-line pointer to the new guide in `2026-10-26-k8s-job-pod-field-policy.md`.
- [ ] **Step 2: Sweep for stale wording**

Run: `grep -rn "podTemplates" docs examples templates README.md charts | grep -v "docs/superpowers" | grep -v "migrations/2026-1[01]-"`
Expected: hits only in the new migration guide (the before column) and in the chart error text.
Run: `grep -rn "agent-side template\|agent config template\|named template.*agent config" docs examples README.md | grep -v docs/superpowers` → no hits that describe current behaviour.

- [ ] **Step 3: Verify**

Run: `go generate ./... && git diff --exit-code schemas docs/reference/field-reference.md` (no drift), then `go test -count=1 ./internal/dsl/ -run 'Templates|Examples'` → PASS, then `mkdocs build --strict` → success.

- [ ] **Step 4: Full regression**

Run: `go vet ./... && go test -count=1 ./... && cd web && npm test && npm run build` → PASS.

- [ ] **Step 5: Commit** — `docs: controller-declared pod templates`
