package dsl

import (
	"bytes"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
	"k8s.io/apimachinery/pkg/api/resource"
)

const SupportedAPIVersion = "unified-cd/v1"

var orLockNameRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
var matrixDimNameRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// stepNameRe constrains step names to valid Go identifiers so they are
// addressable via Go-template dot-notation (e.g. {{ .Steps.<name>.ChildRunID }}).
// A hyphenated or otherwise non-identifier name cannot be referenced with
// dot-notation at all. Same rule as orLockNameRe/matrixDimNameRe, which are
// likewise surfaced into templates.
var stepNameRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// identifierRe constrains param names (spec.params.inputs[].name,
// spec.params.outputs[].name) and step outputs: map keys to valid Go
// identifiers. Both are surfaced into Go-template dot-notation
// ({{ .Params.<name> }}, {{ .Steps.<call>.Outputs.<name> }}) and CEL
// if: expressions (steps.<step>.outputs.<key>), which can only address a
// valid identifier — same rule and pattern as stepNameRe/orLockNameRe/
// matrixDimNameRe.
var identifierRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// validShellArgv validates the shell: field's runtime shape: nil (unset) is
// valid — the field falls through to the resolution chain's next tier — but
// once set, it must be a non-empty array of non-empty strings. v1 accepts
// the array form only; a bare scalar (`shell: bash`) fails at YAML decode
// time (type mismatch against []string) before this function ever runs.
func validShellArgv(argv []string) error {
	if argv == nil {
		return nil
	}
	if len(argv) == 0 {
		return fmt.Errorf("shell must be a non-empty array of non-empty strings")
	}
	for i, s := range argv {
		if s == "" {
			return fmt.Errorf("shell[%d] must not be empty", i)
		}
	}
	return nil
}

// validateArtifactName rejects artifact names that could be used for path
// traversal (or otherwise corrupt the object-store key) once they reach
// internal/artifact's artifactKey. It intentionally rejects "/", "\\", "..",
// leading/trailing whitespace, and control characters rather than trying to
// allow-list every safe character, so it stays permissive for ordinary names
// while closing the traversal vector reported in #26.
func validateArtifactName(name string) error {
	if name == "" {
		return fmt.Errorf("must not be empty")
	}
	if strings.TrimSpace(name) != name {
		return fmt.Errorf("must not have leading or trailing whitespace")
	}
	if strings.Contains(name, "..") {
		return fmt.Errorf("must not contain \"..\"")
	}
	if strings.ContainsAny(name, "/\\") {
		return fmt.Errorf("must not contain \"/\" or \"\\\"")
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("must not contain control characters")
		}
	}
	return nil
}

func Parse(r io.Reader) (*Job, error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}
	// Check for removed fields before struct decode so users get a clear error.
	if err := checkForbiddenJobFields(data); err != nil {
		return nil, err
	}
	var job Job
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&job); err != nil {
		return nil, err
	}
	if err := job.Validate(); err != nil {
		return nil, err
	}
	return &job, nil
}

func checkForbiddenJobFields(data []byte) error {
	var raw map[string]any
	if err := yaml.Unmarshal(data, &raw); err != nil {
		return nil // let the typed unmarshal report the error
	}
	spec, _ := raw["spec"].(map[string]any)
	if spec == nil {
		return nil
	}
	if _, ok := spec["failFast"]; ok {
		return fmt.Errorf("spec.failFast is no longer supported: remove it (all started steps run to completion)")
	}
	if err := CheckRemovedWorkspacePVC(spec["podTemplate"], "spec.podTemplate"); err != nil {
		return err
	}
	steps, _ := spec["steps"].([]any)
	if err := checkNeedsInEntries(steps, "spec.steps"); err != nil {
		return err
	}
	finally, _ := spec["finally"].([]any)
	if err := checkNeedsInEntries(finally, "spec.finally"); err != nil {
		return err
	}
	return nil
}

// WorkspacePVCRemovedMessage is the tail of the error every surface (job
// parsing, template parsing, the Kubernetes agent's config) returns for a
// workspace.pvc block. It names the migration guide so the error is actionable
// on its own.
const WorkspacePVCRemovedMessage = "workspace.pvc was removed: the workspace is now ephemeral on every agent, and persistence comes from a named volume (declare it on the controller with kind: AgentVolume and mount it with spec.volumes); see docs/operator-manual/migrations/2026-10-20-named-volumes.md"

// CheckRemovedWorkspacePVC returns an error if the raw (untyped) podTemplate
// carries a workspace.pvc block. It exists because the field is gone from the
// types: without this check the strict decoder would reject it with a bare
// "field pvc not found in type dsl.WorkspaceConfig", which says nothing about
// what to do instead, and a lenient decoder (the Kubernetes agent's config)
// would drop it silently and quietly turn a persistent workspace into an
// ephemeral one. where is the path of podTemplate in the document, for the
// message.
func CheckRemovedWorkspacePVC(podTemplate any, where string) error {
	pt, _ := podTemplate.(map[string]any)
	ws, _ := pt["workspace"].(map[string]any)
	if _, ok := ws["pvc"]; ok {
		return fmt.Errorf("%s.workspace.pvc: %s", where, WorkspacePVCRemovedMessage)
	}
	return nil
}

// checkNeedsInEntries scans a raw list of step entries (from spec.steps or
// spec.finally) and returns an error if any entry — or any inner parallel
// sub-entry — contains a forbidden needs: key.
func checkNeedsInEntries(entries []any, prefix string) error {
	for i, s := range entries {
		sm, _ := s.(map[string]any)
		if sm == nil {
			continue
		}
		if _, ok := sm["needs"]; ok {
			return fmt.Errorf("%s[%d]: needs: is no longer supported — use parallel: blocks for concurrent execution", prefix, i)
		}
		// Also check inside parallel blocks
		parallel, _ := sm["parallel"].([]any)
		for j, ps := range parallel {
			pm, _ := ps.(map[string]any)
			if pm == nil {
				continue
			}
			if _, ok := pm["needs"]; ok {
				return fmt.Errorf("%s[%d].parallel[%d]: needs: is no longer supported", prefix, i, j)
			}
		}
	}
	return nil
}

// specDefersContainerValidation reports whether spec's container: references
// cannot be validated at apply time and must defer to a later stage. True when:
//   - any step (or parallel sub-step) in Steps or Finally is a uses: step — the
//     template's pod-shape merge may satisfy references at resolution time, so
//     validation defers to the controller's post-resolution sweeper; or
//   - podTemplate names a PodTemplate resource (podTemplate.name) — its
//     containers come from the controller's snapshot taken at run creation, so
//     validation defers to the post-resolution check on the resolved run.
func specDefersContainerValidation(spec Spec) bool {
	// A named podTemplate's containers are only known once the run's snapshot exists.
	if spec.PodTemplate != nil && spec.PodTemplate.Name != "" {
		return true
	}

	scan := func(entries []StepEntry) bool {
		for _, e := range entries {
			if e.Uses != nil {
				return true
			}
			for _, p := range e.Parallel {
				if p.Uses != nil {
					return true
				}
			}
		}
		return false
	}
	return scan(spec.Steps) || scan(spec.Finally)
}

func (j *Job) Validate() error {
	if j.APIVersion != SupportedAPIVersion {
		return fmt.Errorf("unsupported apiVersion %q (want %q)", j.APIVersion, SupportedAPIVersion)
	}
	if j.Kind != "Job" {
		return fmt.Errorf("unsupported kind %q (want \"Job\")", j.Kind)
	}
	if j.Metadata.Name == "" {
		return fmt.Errorf("metadata.name is required")
	}
	if err := ValidateName(j.Metadata.Name); err != nil {
		return fmt.Errorf("metadata.name %w", err)
	}
	if len(j.Spec.Steps) == 0 {
		return fmt.Errorf("spec.steps must contain at least one step")
	}
	if err := validShellArgv(j.Spec.Shell); err != nil {
		return fmt.Errorf("spec.shell: %w", err)
	}

	if j.Spec.Native {
		if j.Spec.PodTemplate != nil {
			return fmt.Errorf("spec.native: true is incompatible with spec.podTemplate — a native job runs host processes only")
		}
	}

	if pt := j.Spec.PodTemplate; pt != nil && pt.Name != "" && pt.Spec != nil {
		return fmt.Errorf("podTemplate.name and podTemplate.spec cannot both be set; use podTemplate.override to patch a named template")
	}
	if pt := j.Spec.PodTemplate; pt != nil && pt.Name != "" {
		// A PodTemplate resource name is a DNS-1123 label; anything else can
		// never resolve, so fail at apply rather than at run creation.
		if err := ValidateDNS1123Label(pt.Name); err != nil {
			return fmt.Errorf("podTemplate.name is invalid: %w", err)
		}
	}
	if err := validatePodTemplateSecurityContext(j.Spec.PodTemplate); err != nil {
		return err
	}
	if err := validatePodTemplateImages(j.Spec.PodTemplate); err != nil {
		return err
	}
	if err := validatePodTemplateNames(j.Spec.PodTemplate); err != nil {
		return err
	}

	if err := validateStepTargetedWorkingDir(j.Spec); err != nil {
		return err
	}

	if err := validateWorkspaceMountPath(j.Spec); err != nil {
		return err
	}

	if err := ValidateVolumes(j.Spec); err != nil {
		return err
	}

	if err := ValidateVarKeys(j.Spec.Vars); err != nil {
		return fmt.Errorf("spec.vars: %w", err)
	}

	// Collect step names for duplicate detection across steps and finally.
	nameSet := map[string]bool{}
	if err := validateStepEntries(j.Spec.Steps, "spec.steps", nameSet, true, j.Spec.Native); err != nil {
		return err
	}
	if err := validateStepEntries(j.Spec.Finally, "spec.finally", nameSet, false, j.Spec.Native); err != nil {
		return err
	}
	if err := validateJobMetrics(j.Spec); err != nil {
		return err
	}

	// Runs after validateStepEntries so a forbidden step target gets the
	// spec.steps[i] (name) error form. Plain (uses-free, inline-podTemplate)
	// non-native jobs get container-reference validation at apply time;
	// uses-bearing specs defer to the controller's post-resolution check and
	// named-podTemplate specs defer to pod build on the agent (see
	// specDefersContainerValidation).
	// Native jobs have no containers, so skip this check.
	if !specDefersContainerValidation(j.Spec) && !j.Spec.Native {
		if err := ValidateContainerReferences(j.Spec); err != nil {
			return err
		}
	}

	for i, p := range j.Spec.Params.Inputs {
		if p.Name == "" {
			return fmt.Errorf("spec.params.inputs[%d].name is required", i)
		}
		// An input name is referenced as {{ .Params.<name> }}, a Go-template
		// dot-notation selector, so it must be a valid identifier (same rule as
		// step names / orLock names / matrix dimension names).
		if !identifierRe.MatchString(p.Name) {
			return fmt.Errorf("spec.params.inputs[%d].name %q must match %s", i, p.Name, identifierRe.String())
		}
		validTypes := map[string]bool{"string": true, "bool": true, "int": true, "array": true}
		if !validTypes[p.Type] {
			return fmt.Errorf("spec.params.inputs[%d].type %q is invalid (want string|bool|int|array)", i, p.Type)
		}
		if p.Choices != nil {
			if p.Type == "bool" {
				return fmt.Errorf("spec.params.inputs[%d].choices is set but type is \"bool\": a bool already has exactly two values, so choices is meaningless here", i)
			}
			if p.Type == "array" {
				return fmt.Errorf("spec.params.inputs[%d].choices is set but type is \"array\": choices on a multi-value array is ambiguous (per-element or whole-array?) and cannot be rendered as a plain <select>; use pattern: instead", i)
			}
			if p.Pattern != "" {
				return fmt.Errorf("spec.params.inputs[%d]: choices and pattern are mutually exclusive (choices is already a strict allow-list, stronger than any regex)", i)
			}
			if len(p.Choices) == 0 {
				return fmt.Errorf("spec.params.inputs[%d].choices is declared but empty: a whitelist with no entries can never be satisfied", i)
			}
			seenChoices := map[string]bool{}
			for _, c := range p.Choices {
				if seenChoices[c] {
					return fmt.Errorf("spec.params.inputs[%d].choices: duplicate value %q", i, c)
				}
				seenChoices[c] = true
			}
			if p.Default != nil {
				defaultStr := fmt.Sprintf("%v", p.Default)
				if !seenChoices[defaultStr] {
					return fmt.Errorf("spec.params.inputs[%d].default %q is not one of choices %v", i, defaultStr, p.Choices)
				}
			}
		}
	}
	for i, o := range j.Spec.Params.Outputs {
		if o.Name == "" {
			return fmt.Errorf("spec.params.outputs[%d].name is required", i)
		}
		// An output name is referenced as a job output and as
		// {{ .Steps.<call>.Outputs.<name> }}, so it must be a valid identifier.
		if !identifierRe.MatchString(o.Name) {
			return fmt.Errorf("spec.params.outputs[%d].name %q must match %s", i, o.Name, identifierRe.String())
		}
		if o.Type == "" {
			return fmt.Errorf("spec.params.outputs[%d].type is required", i)
		}
	}
	if j.Spec.Concurrency != nil {
		for i, nl := range j.Spec.Concurrency.Semaphores {
			if nl.Pool == "" {
				return fmt.Errorf("spec.concurrency.semaphores[%d].pool is required", i)
			}
			if nl.Capacity <= 0 {
				return fmt.Errorf("spec.concurrency.semaphores[%d].capacity must be > 0", i)
			}
		}
		seenOrLockNames := map[string]bool{}
		for i, ol := range j.Spec.Concurrency.OrLocks {
			if ol.Name == "" {
				return fmt.Errorf("spec.concurrency.orLocks[%d].name is required", i)
			}
			if !orLockNameRe.MatchString(ol.Name) {
				return fmt.Errorf("spec.concurrency.orLocks[%d].name %q must match %s", i, ol.Name, orLockNameRe.String())
			}
			if seenOrLockNames[ol.Name] {
				return fmt.Errorf("spec.concurrency.orLocks[%d].name %q is duplicated", i, ol.Name)
			}
			seenOrLockNames[ol.Name] = true
			hasLiteral := len(ol.In.Literal) > 0
			hasExpr := ol.In.Expr != ""
			if !hasLiteral && !hasExpr {
				return fmt.Errorf("spec.concurrency.orLocks[%d].in is required", i)
			}
			if hasLiteral && hasExpr {
				return fmt.Errorf("spec.concurrency.orLocks[%d].in: cannot set both a list and an expression", i)
			}
		}
	}
	return nil
}

// validateStepEntries validates a list of StepEntry (steps or finally),
// accumulating step names into nameSet for duplicate detection across the
// whole job. pathPrefix is "spec.steps" or "spec.finally".
// allowApproval controls whether approval: is permitted; pass false for
// finally entries — a manual gate belongs in the main DAG, never in the
// cleanup phase that has to run unattended after a failure or a cancellation.
//
// cache: and post: used to be rejected here for finally entries too, because
// the agent drained its deferred-hook stacks BEFORE running finally and so
// silently dropped anything a finally step registered. That was never a real
// gate — a `uses:` template inlined into finally: (documented as supported)
// carries its own steps' post:/cache: straight past this check, and the
// resolved spec is not re-validated (see resolveGitPendingRuns in
// internal/controller/scheduler.go, which only re-checks container
// references). The agent now drains a second time after the finally pipeline
// (drainHooks in internal/agent/orchestrator.go), so both forms execute, and
// the restriction is gone rather than half-enforced.
//
// native mirrors spec.native: when true, no step in this job may set
// container: (a native job runs host processes only, with no podTemplate).
func validateStepEntries(entries []StepEntry, pathPrefix string, nameSet map[string]bool, allowApproval bool, native bool) error {
	for i, entry := range entries {
		if len(entry.Parallel) > 0 {
			if entry.Name != "" || entry.Run != "" || entry.Call != nil || entry.Uses != nil {
				return fmt.Errorf("%s[%d]: parallel: block must not have name, run, call, or uses fields", pathPrefix, i)
			}
			for j2, st := range entry.Parallel {
				subPath := fmt.Sprintf("%s[%d].parallel[%d]", pathPrefix, i, j2)
				if err := ValidateStepEnv(st.Name, st.Env); err != nil {
					return err
				}
				if !allowApproval && st.Approval != nil {
					return fmt.Errorf("%s: approval: is not supported in finally steps", subPath)
				}
				if st.Uses != nil {
					return fmt.Errorf("%s: uses: is not supported inside parallel: (a uses template expands to a sequence of steps); move it to a top-level step", subPath)
				}
				if err := validateStepFull(st.Name, st.Run, st.Call, st.Uses, st.Cache, st.Approval, st.Foreach, st.Matrix, subPath, nameSet, st.UploadArtifact, st.DownloadArtifact, st.Outputs); err != nil {
					return err
				}
				if err := validateCacheStep(st.Name, st.Cache); err != nil {
					return err
				}
				if err := validateUsesStep(st.Name, st.Uses, st.Call); err != nil {
					return err
				}
				if err := validShellArgv(st.Shell); err != nil {
					return fmt.Errorf("%s (%s): shell: %w", subPath, st.Name, err)
				}
				if st.Post != nil && st.Post.Run == "" {
					return fmt.Errorf("step %q: post.run is required when post is specified", st.Name)
				}
				if st.Post != nil {
					if err := validShellArgv(st.Post.Shell); err != nil {
						return fmt.Errorf("%s (%s): post.shell: %w", subPath, st.Name, err)
					}
				}
				if IsForbiddenStepContainer(st.Container) {
					return ForbiddenStepContainerError(subPath, st.Name, st.Container)
				}
				if err := checkStepExecTarget(st.Container, st.RunsIn, st.Uses != nil, subPath, st.Name); err != nil {
					return err
				}
				if err := validateRetry(st.Name, subPath, st.Retry, st.Run != ""); err != nil {
					return err
				}
				if err := ValidateConditionExpr(st.If); err != nil {
					return fmt.Errorf("%s (%s): %w", subPath, st.Name, err)
				}
				if native && st.Container != "" {
					return fmt.Errorf("%s (%s): container: requires an isolated job — remove spec.native", subPath, st.Name)
				}
			}
		} else {
			if entry.Name == "" {
				return fmt.Errorf("%s[%d]: name is required (or use parallel: for a parallel block)", pathPrefix, i)
			}
			entryPath := fmt.Sprintf("%s[%d]", pathPrefix, i)
			if err := ValidateStepEnv(entry.Name, entry.Env); err != nil {
				return err
			}
			if !allowApproval && entry.Approval != nil {
				return fmt.Errorf("%s: approval: is not supported in finally steps", entryPath)
			}
			if err := validateStepFull(entry.Name, entry.Run, entry.Call, entry.Uses, entry.Cache, entry.Approval, entry.Foreach, entry.Matrix, entryPath, nameSet, entry.UploadArtifact, entry.DownloadArtifact, entry.Outputs); err != nil {
				return err
			}
			if err := validateCacheStep(entry.Name, entry.Cache); err != nil {
				return err
			}
			if err := validateUsesStep(entry.Name, entry.Uses, entry.Call); err != nil {
				return err
			}
			if err := validShellArgv(entry.Shell); err != nil {
				return fmt.Errorf("%s (%s): shell: %w", entryPath, entry.Name, err)
			}
			if entry.Post != nil && entry.Post.Run == "" {
				return fmt.Errorf("step %q: post.run is required when post is specified", entry.Name)
			}
			if entry.Post != nil {
				if err := validShellArgv(entry.Post.Shell); err != nil {
					return fmt.Errorf("%s (%s): post.shell: %w", entryPath, entry.Name, err)
				}
			}
			if IsForbiddenStepContainer(entry.Container) {
				return ForbiddenStepContainerError(entryPath, entry.Name, entry.Container)
			}
			if err := checkStepExecTarget(entry.Container, entry.RunsIn, entry.Uses != nil, entryPath, entry.Name); err != nil {
				return err
			}
			if err := validateRetry(entry.Name, entryPath, entry.Retry, entry.Run != ""); err != nil {
				return err
			}
			// An if: that does not compile FAILS the step on the agent (fail
			// closed), so catching it here is the only place the author still
			// has the file open. See ValidateConditionExpr for why this stops
			// at "does it compile" and cannot reject a working condition.
			if err := ValidateConditionExpr(entry.If); err != nil {
				return fmt.Errorf("%s (%s): %w", entryPath, entry.Name, err)
			}
			if native && entry.Container != "" {
				return fmt.Errorf("%s (%s): container: requires an isolated job — remove spec.native", entryPath, entry.Name)
			}
		}
	}
	return nil
}

// checkStepExecTarget enforces the post-2026-07-08 rules: a plain step may
// use container: (canonical); step-level runsIn: is removed. A uses: entry
// may carry runsIn.image (the template's isolated scope) but nothing else.
func checkStepExecTarget(container string, runsIn *RunsIn, isUses bool, path, name string) error {
	if runsIn == nil {
		return nil
	}
	if !isUses {
		return fmt.Errorf("%s (%s): step-level runsIn: is no longer supported — use container: <podTemplate container name>, or move image isolation to the job's podTemplate or a uses: template", path, name)
	}
	if runsIn.Container != "" {
		return fmt.Errorf("%s (%s): runsIn.container is not valid on a uses: step — set container: on the template's steps instead", path, name)
	}
	if runsIn.Image == "" {
		return fmt.Errorf("%s (%s): uses runsIn: requires image:", path, name)
	}
	if err := ValidateImageTemplate(runsIn.Image); err != nil {
		return fmt.Errorf("%s (%s): runsIn.image: %w", path, name, err)
	}
	if container != "" {
		return fmt.Errorf("%s (%s): cannot set both container: and runsIn:", path, name)
	}
	if runsIn.Resources != nil {
		if err := validateResources(runsIn.Resources); err != nil {
			return fmt.Errorf("%s (%s): %w", path, name, err)
		}
	}
	return nil
}

// validateResources parses every non-empty cpu/memory quantity, rejecting
// malformed values at apply time. runsIn.resources.requests is rejected
// outright: neither execution backend can honor a request on a scope
// container/pod (the host has no request concept at all, and wiring routing
// for k8s would be a bigger, separate decision — see docs/user-guide/
// resources/job.md). podTemplate already supports requests, with capability
// routing that pins the job to a Kubernetes agent — point the author there
// instead of silently dropping the field, which is the defect this check
// exists to prevent.
func validateResources(rs *ResourceSpec) error {
	if rs.Requests != nil {
		return fmt.Errorf("runsIn.resources.requests is not supported (the host agent has no request concept, and this scope has no pod to route to Kubernetes); use podTemplate.spec.containers[].resources.requests instead, which is honored on a Kubernetes agent")
	}
	if rs.Limits == nil {
		return nil
	}
	for field, v := range map[string]string{"cpu": rs.Limits.CPU, "memory": rs.Limits.Memory} {
		if v == "" {
			continue
		}
		if _, err := resource.ParseQuantity(v); err != nil {
			return fmt.Errorf("invalid resources %s quantity %q: %w", field, v, err)
		}
	}
	return nil
}

// validateRetry checks a step's retry: block. retry is only valid on a run:
// step (Run != ""); attempts must be >= 1 and backoff must parse as a duration.
func validateRetry(name, path string, retry *RetrySpec, isRunStep bool) error {
	if retry == nil {
		return nil
	}
	if !isRunStep {
		return fmt.Errorf("%s (%s): retry: is only valid on a run: step", path, name)
	}
	if retry.Attempts < 1 {
		return fmt.Errorf("%s (%s): retry.attempts must be >= 1 (1 = no retry)", path, name)
	}
	if retry.Backoff != "" {
		if _, err := time.ParseDuration(retry.Backoff); err != nil {
			return fmt.Errorf("%s (%s): retry.backoff %q is not a valid duration: %w", path, name, retry.Backoff, err)
		}
	}
	return nil
}

func validateStepFull(name, run string, call *CallStep, uses *UsesStep, cache *CacheStep, approval *ApprovalStep, foreach *ForeachDef, matrix *MatrixDef, path string, nameSet map[string]bool, upload *UploadArtifactStep, download *DownloadArtifactStep, outputs map[string]string) error {
	if nameSet[name] {
		return fmt.Errorf("%s: duplicate step name %q", path, name)
	}
	nameSet[name] = true

	// A named step must be a valid identifier so it is addressable via
	// Go-template dot-notation ({{ .Steps.<name> }}). Empty names are left to
	// the callers' own required-name checks (parallel: children may be
	// anonymous). Hyphens, leading digits, dots and spaces are rejected here.
	if name != "" && !stepNameRe.MatchString(name) {
		return fmt.Errorf("%s: step name %q must match %s (use underscores, e.g. build_app — hyphenated names are not addressable via {{ .Steps.<name> }})", path, name, stepNameRe.String())
	}

	// Each outputs: map key is referenced as {{ .Steps.<name>.Outputs.<key> }}
	// and CEL steps.<name>.outputs.<key>, both dot-notation selectors, so keys
	// must be valid identifiers (same rule as step names).
	for key := range outputs {
		if !identifierRe.MatchString(key) {
			return fmt.Errorf("%s (%s): outputs[%q] must match %s", path, name, key, identifierRe.String())
		}
	}

	actionCount := 0
	if run != "" {
		actionCount++
	}
	if call != nil {
		actionCount++
	}
	if cache != nil {
		actionCount++
	}
	if uses != nil {
		actionCount++
	}
	if approval != nil {
		actionCount++
	}
	if upload != nil {
		actionCount++
	}
	if download != nil {
		actionCount++
	}
	if actionCount == 0 {
		return fmt.Errorf("%s (%s): one of run, call, uses, approval, uploadArtifact, or downloadArtifact is required", path, name)
	}
	if actionCount > 1 {
		return fmt.Errorf("%s (%s): only one of run, call, cache, uses, approval, uploadArtifact, downloadArtifact may be specified", path, name)
	}
	if call != nil && call.Job == "" {
		return fmt.Errorf("%s (%s): call.job is required", path, name)
	}
	if upload != nil {
		if upload.Name == "" {
			return fmt.Errorf("%s (%s): uploadArtifact.name is required", path, name)
		}
		if err := validateArtifactName(upload.Name); err != nil {
			return fmt.Errorf("%s (%s): uploadArtifact.name %q is invalid: %w", path, name, upload.Name, err)
		}
		if upload.Path == "" {
			return fmt.Errorf("%s (%s): uploadArtifact.path is required", path, name)
		}
	}
	if download != nil {
		if download.Name == "" {
			return fmt.Errorf("%s (%s): downloadArtifact.name is required", path, name)
		}
		if err := validateArtifactName(download.Name); err != nil {
			return fmt.Errorf("%s (%s): downloadArtifact.name %q is invalid: %w", path, name, download.Name, err)
		}
	}
	if foreach != nil {
		if foreach.Key == "" {
			return fmt.Errorf("%s (%s): foreach.key is required", path, name)
		}
		// foreach.key is exposed as {{ .Foreach.<key> }}; require an identifier
		// so the reference is a valid template selector (same rule as matrix
		// dimension names — otherwise a hyphenated key renders unresolved).
		if !matrixDimNameRe.MatchString(foreach.Key) {
			return fmt.Errorf("%s (%s): foreach.key %q must match %s", path, name, foreach.Key, matrixDimNameRe.String())
		}
		if len(foreach.Source.Literal) == 0 && foreach.Source.Expr == "" {
			return fmt.Errorf("%s (%s): foreach.in must be a non-empty list or expression", path, name)
		}
	}
	if err := checkStepNoSecretExpansions(path, name, cache, foreach, matrix); err != nil {
		return err
	}
	if foreach != nil && matrix != nil {
		return fmt.Errorf("%s (%s): foreach and matrix are mutually exclusive", path, name)
	}
	if (foreach != nil || matrix != nil) && approval != nil {
		return fmt.Errorf("%s (%s): approval is not supported with matrix/foreach", path, name)
	}
	if matrix != nil {
		if len(matrix.Dimensions) == 0 {
			return fmt.Errorf("%s (%s): matrix requires at least one dimension", path, name)
		}
		dimNames := map[string]bool{}
		for _, d := range matrix.Dimensions {
			if !matrixDimNameRe.MatchString(d.Name) {
				return fmt.Errorf("%s (%s): matrix dimension name %q must match %s", path, name, d.Name, matrixDimNameRe.String())
			}
			if dimNames[d.Name] {
				return fmt.Errorf("%s (%s): duplicate matrix dimension %q", path, name, d.Name)
			}
			dimNames[d.Name] = true
			if len(d.Source.Literal) == 0 && d.Source.Expr == "" {
				return fmt.Errorf("%s (%s): matrix.%s must be a non-empty list or expression", path, name, d.Name)
			}
		}
		for _, ex := range matrix.Exclude {
			for k := range ex {
				if !dimNames[k] {
					return fmt.Errorf("%s (%s): matrix.exclude references unknown dimension %q", path, name, k)
				}
			}
		}
	}
	return nil
}

// maxCacheTTLDays bounds cache.ttlDays so one entry cannot pin itself (and its
// storage) indefinitely. ttlDays is attacker-controlled input to the cache's
// findBestMatch tie-break (longest remaining TTL wins among prefix matches),
// so an unbounded TTL let an entry outlive any reasonable retention policy
// and dominate that tie-break for years.
const maxCacheTTLDays = 365

func validateCacheStep(name string, cache *CacheStep) error {
	if cache == nil {
		return nil
	}
	if cache.Path == "" {
		return fmt.Errorf("step %q: cache.path is required", name)
	}
	if cache.Key == "" {
		return fmt.Errorf("step %q: cache.key is required", name)
	}
	if cache.TTLDays < 0 {
		return fmt.Errorf("step %q: cache.ttlDays must be non-negative", name)
	}
	if cache.TTLDays > maxCacheTTLDays {
		return fmt.Errorf("step %q: cache.ttlDays %d exceeds the maximum of %d", name, cache.TTLDays, maxCacheTTLDays)
	}
	return nil
}

func validateUsesStep(name string, uses *UsesStep, call *CallStep) error {
	if call != nil && strings.HasPrefix(call.Job, "git://") {
		return fmt.Errorf("step %q: call.job no longer supports git:// URIs; use \"uses\" instead", name)
	}
	if uses == nil {
		return nil
	}
	if uses.Job == "" {
		return fmt.Errorf("step %q: uses.job is required", name)
	}
	if !strings.HasPrefix(uses.Job, "git://") {
		return fmt.Errorf("step %q: uses.job must be a git:// URI (e.g. git://host/org/repo/path@ref)", name)
	}
	if !strings.Contains(uses.Job, "@") {
		return fmt.Errorf("step %q: git URI must contain @ref (e.g. git://host/org/repo/path@v1)", name)
	}
	if strings.Contains(uses.Job, "..") {
		return fmt.Errorf("step %q: git URI must not contain ..", name)
	}
	return nil
}
