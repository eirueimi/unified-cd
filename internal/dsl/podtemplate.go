package dsl

import (
	"fmt"
	"maps"
	"slices"
)

// HostSupportedContainerFields lists the podTemplate container keys the host
// (standard) agent's claim pod honors. command/args are honored: the host
// claim-pod builder (parseContainerDef in internal/agent/claim_pod.go) carries
// them into containerDef.Entrypoint/Args (ENTRYPOINT/CMD override,
// respectively), which become the container's argv. securityContext is
// honoured in PART: containerFieldReason (via containerSecurityNeedsKubernetes)
// pins any key or value the host does not honour. volumeMounts is honoured in
// part too: only a mount of an emptyDir volume of the merged pod, with just
// name, mountPath and readOnly, is portable (see portableMount). Every other
// key on a container (ports, envFrom, ...) is not honoured by the host
// backend, so its presence means the job can only run correctly on a
// Kubernetes agent. This is the single source of truth for that set: the host
// claim-pod builder (internal/agent/claim_pod.go) and the controller's routing
// predicate (KubernetesOnlyReason) both read it.
var HostSupportedContainerFields = map[string]bool{
	"name": true, "image": true, "env": true, "resources": true,
	"command": true, "args": true,
	"securityContext": true,
	"volumeMounts":    true,
}

// PodTemplateNeedsKubernetes reports whether the pod pt builds uses any
// feature the host agent's claim pod cannot honor, so a run carrying it must
// be pinned to a Kubernetes agent. It is KubernetesOnlyReason(pt) != "".
func PodTemplateNeedsKubernetes(pt *JobPodTemplate) bool {
	return KubernetesOnlyReason(pt) != ""
}

// KubernetesOnlyReason classifies the merged pod of pt (the controller's
// snapshot with the job's override applied, see effectivePod). It returns ""
// when every field is one the host agent honours, so the pod is portable to
// any agent. Otherwise it returns "<origin> sets <path>" for the first
// offending field, so a job author learns which field forced a Kubernetes
// agent. Nothing is silently ignored: a field is either honoured on the host
// or it is Kubernetes-only.
//
// The check order is deterministic: the snapshot's workspaceSizeLimit, then
// pod-level keys in sorted order, then volumes in declared order, then
// containers in declared order with their fields in sorted order.
//
// The origin is `podTemplate "<name>"` for a field that came from the
// snapshot, `podTemplate.override` for a container or volume the job's
// override names, and `podTemplate.spec` for an inline spec. An override
// without a template name has no pod to patch and is reported on its own.
// A named template that carries no snapshot (Resolved == nil) is an empty
// base: it is portable, and CheckPodTemplateResolved is what rejects it
// before an agent builds a pod.
func KubernetesOnlyReason(pt *JobPodTemplate) string {
	if pt == nil {
		return ""
	}
	if pt.Name == "" && pt.Override != nil {
		return "podTemplate.override is set without podTemplate.name"
	}
	base := "podTemplate.spec"
	if pt.Name != "" {
		base = fmt.Sprintf("podTemplate %q", pt.Name)
		if pt.Resolved != nil && pt.Resolved.WorkspaceSizeLimit != "" {
			return base + " sets workspaceSizeLimit"
		}
	}
	var overrideContainers, overrideVolumes []map[string]any
	if pt.Override != nil {
		overrideContainers, overrideVolumes = pt.Override.Containers, pt.Override.Volumes
	}
	originOf := func(patch []map[string]any, name string) string {
		if name != "" {
			for _, d := range patch {
				if DefName(d) == name {
					return "podTemplate.override"
				}
			}
		}
		return base
	}

	pod := effectivePod(pt)
	if pod == nil {
		return ""
	}

	for _, key := range slices.Sorted(maps.Keys(pod.Spec)) {
		switch key {
		case "containers":
			// Checked entry by entry below; a shape the host cannot read is
			// Kubernetes-only rather than silently ignored.
			if raw := pod.Spec[key]; raw != nil {
				list, ok := raw.([]any)
				if !ok {
					return base + " sets containers"
				}
				for i, e := range list {
					if _, ok := e.(map[string]any); !ok {
						return fmt.Sprintf("%s sets containers[%d]", base, i)
					}
				}
			}
		case "volumes":
			// Checked entry by entry below; a shape the host cannot read is
			// Kubernetes-only rather than silently ignored.
			if raw := pod.Spec[key]; raw != nil {
				list, ok := raw.([]any)
				if !ok {
					return base + " sets volumes"
				}
				for i, e := range list {
					if _, ok := e.(map[string]any); !ok {
						return fmt.Sprintf("%s sets volumes[%d]", base, i)
					}
				}
			}
		case "securityContext":
			// Honoured in part: identity and fsGroup yes, the rest per the
			// decision tables in securitycontext.go. A value that is not a map
			// (other than an unset null) is malformed and stays pinned.
			if raw := pod.Spec[key]; raw != nil {
				sc, ok := raw.(map[string]any)
				if !ok || podSecurityNeedsKubernetes(sc) {
					return base + " sets securityContext"
				}
			}
		default:
			// nodeSelector, affinity, initContainers, tolerations,
			// serviceAccountName, ... — all host-unsupported. With
			// hostCompatible, the scheduling keys in hostDroppablePodKeys
			// are dropped by the host instead (empty or not).
			if pt.HostCompatible && hostDroppablePodKeys[key] {
				continue
			}
			return base + " sets " + key
		}
	}

	// emptyDirs is the set of volumes a container may mount portably.
	emptyDirs := map[string]bool{}
	for _, v := range PodTemplateVolumes(pod) {
		if _, ok := v["emptyDir"].(map[string]any); ok {
			emptyDirs[DefName(v)] = true
		}
	}
	for i, v := range PodTemplateVolumes(pod) {
		name := DefName(v)
		if name == "" {
			return fmt.Sprintf("%s sets volumes[%d].name", originOf(overrideVolumes, name), i)
		}
		if sub := volumeReason(v); sub != "" {
			return originOf(overrideVolumes, name) + " sets volumes[" + name + "]" + sub
		}
	}
	for i, c := range PodTemplateContainers(pod) {
		name := DefName(c)
		label := name
		if label == "" {
			label = fmt.Sprint(i)
		}
		origin := originOf(overrideContainers, name)
		for _, field := range slices.Sorted(maps.Keys(c)) {
			if !HostSupportedContainerFields[field] {
				return origin + " sets containers[" + label + "]." + field
			}
			if field == "volumeMounts" {
				if c[field] != nil {
					if _, ok := c[field].([]any); !ok {
						return origin + " sets containers[" + label + "].volumeMounts"
					}
				}
				mounts, _ := c[field].([]any)
				for _, raw := range mounts {
					if !portableMount(raw, emptyDirs) {
						return origin + " sets containers[" + label + "].volumeMounts[" + mountName(raw) + "]"
					}
				}
				continue
			}
			if sub := containerFieldReason(field, c, pt.HostCompatible); sub != "" {
				return origin + " sets containers[" + label + "]." + sub
			}
		}
	}
	return ""
}

// declaresPodVolumes reports whether pt's pod has any volumes entry or any
// container volumeMounts entry: the pod schema a pre-podtemplate host agent
// drops silently.
func declaresPodVolumes(pt *JobPodTemplate) bool {
	if pt == nil {
		return false
	}
	if len(PodTemplateVolumes(pt)) > 0 {
		return true
	}
	for _, c := range PodTemplateContainers(pt) {
		if mounts, _ := c["volumeMounts"].([]any); len(mounts) > 0 {
			return true
		}
	}
	return false
}

// effectivePod is the pod a run builds, for classification and capability
// routing. It is EffectivePodTemplate, except that a named template without a
// snapshot is an empty base with the job's override merged in, so the
// override's containers are still classified.
func effectivePod(pt *JobPodTemplate) *JobPodTemplate {
	if pt == nil || pt.Name == "" || pt.Resolved != nil {
		return EffectivePodTemplate(pt)
	}
	spec := map[string]any{}
	if pt.Override != nil {
		mergeNamedList(spec, "containers", pt.Override.Containers)
		mergeNamedList(spec, "volumes", pt.Override.Volumes)
	}
	return &JobPodTemplate{Name: pt.Name, Spec: spec}
}

// volumeReason returns the path suffix, relative to volumes[<name>], of the
// first field of v the host cannot honour, or "". Only a plain emptyDir (no
// sizeLimit, no medium) is portable.
func volumeReason(v map[string]any) string {
	for _, key := range slices.Sorted(maps.Keys(v)) {
		switch key {
		case "name":
		case "emptyDir":
			ed, ok := v[key].(map[string]any)
			if !ok {
				return "." + key
			}
			for _, k := range slices.Sorted(maps.Keys(ed)) {
				if ed[k] != nil {
					return ".emptyDir." + k
				}
			}
		default:
			return "." + key
		}
	}
	return ""
}

// mountName returns the name of a volumeMounts entry, for a reason path.
func mountName(raw any) string {
	m, _ := raw.(map[string]any)
	n, _ := m["name"].(string)
	return n
}

// portableMount reports whether a volumeMounts entry is one the host honours:
// it names an emptyDir volume of the merged pod, carries only name, mountPath
// and readOnly, and its mountPath passes CheckContainerMountPath.
func portableMount(raw any, emptyDirs map[string]bool) bool {
	m, ok := raw.(map[string]any)
	if !ok {
		return false
	}
	for k := range m {
		switch k {
		case "name", "mountPath", "readOnly":
		default:
			return false
		}
	}
	name, _ := m["name"].(string)
	if !emptyDirs[name] {
		return false
	}
	mp, _ := m["mountPath"].(string)
	return CheckContainerMountPath(mp) == nil
}

// containerFieldReason reports the path suffix of the part of one container
// field the host cannot honor, or "". It covers the fields whose NAME is
// host-supported but whose sub-keys split across the backend boundary:
//
//   - resources: the host maps resources.limits but drops resources.requests,
//     because docker/podman have no request concept.
//   - env: the host honors a literal value but cannot resolve valueFrom, which
//     needs a Kubernetes API to dereference.
//   - securityContext: the host honors identity (runAsUser, runAsGroup,
//     runAsNonRoot) and, per containerSecurityNeedsKubernetes, the allowlisted
//     hardening values; any other key or value is dropped there.
//
// Without this check a container carrying only the unsupported half is
// classified host-runnable, routes to a standard agent, and is silently
// degraded there — see the ignore warnings in internal/agent/claim_pod.go,
// whose remedy ("route to a Kubernetes agent") is advice at a point where
// routing has already been decided. volumeMounts depends on the pod's volumes
// and is checked by KubernetesOnlyReason itself.
//
// With hostCompatible, the resources parts listed by hostDroppedResources are
// not reasons: the host drops them and reports it (HostDroppedPaths).
//
// Any future addition to HostSupportedContainerFields must state whether the
// host honors the whole field or only part of it.
func containerFieldReason(field string, c map[string]any, hostCompatible bool) string {
	switch field {
	case "resources":
		res, ok := c["resources"].(map[string]any)
		if !ok {
			return ""
		}
		// An empty requests map requests nothing, so it is not a reason to
		// force kubernetes.
		// With hostCompatible a non-empty requests is dropped by the host
		// instead (see hostDroppedResources).
		if reqs, ok := res["requests"].(map[string]any); ok && len(reqs) > 0 && !hostCompatible {
			return "resources.requests"
		}
		// resources itself splits the same way its own sub-keys do: the host
		// builder (claim_pod.go parseContainerDef) only ever looks at
		// res["limits"] and res["requests"]. Any other top-level resources
		// key — "claims" (DRA) chief among them — has no host mapping at
		// all, so its presence alone means the container needs Kubernetes.
		for _, key := range slices.Sorted(maps.Keys(res)) {
			if key != "limits" && key != "requests" {
				return "resources." + key
			}
		}
		// resources.limits is host-honored only for a strict subset of one
		// sub-key: the host builder reads exactly res["limits"]["cpu"] and
		// res["limits"]["memory"], asserts each to a string, and silently
		// drops everything else in the map — any extended resource
		// (nvidia.com/gpu, ephemeral-storage, hugepages-*, ...), and a
		// cpu/memory value that isn't a string (bare `cpu: 1` is valid k8s
		// Quantity syntax the host's `.(string)` assertion just drops).
		if !hostCompatible && unmappableLimits(res) {
			return "resources.limits"
		}
	case "securityContext":
		if raw := c["securityContext"]; raw != nil {
			sc, ok := raw.(map[string]any)
			if !ok || containerSecurityNeedsKubernetes(sc) {
				return "securityContext"
			}
		}
	case "env":
		env, _ := c["env"].([]any)
		for _, raw := range env {
			e, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			// Mirror the host builder's order exactly (claim_pod.go): an entry
			// with no name is skipped before its value is ever considered, so
			// it is not a valueFrom the host drops — it is an entry neither
			// backend uses.
			name, _ := e["name"].(string)
			if name == "" {
				continue
			}
			// A missing "value" KEY is unresolvable on the host; value: "" is a
			// literal empty string it honors. claim_pod.go makes the same
			// distinction with `rawVal, present := e["value"]`.
			if _, present := e["value"]; !present {
				return "env[" + name + "].valueFrom"
			}
		}
	}
	return ""
}

// hostDroppablePodKeys is the single source of truth for the pod-level keys
// (directly under the merged pod spec) that a host agent drops when the job
// sets podTemplate.hostCompatible: Kubernetes scheduling hints with no meaning
// to a container runtime on a host. KubernetesOnlyReason skips them and
// HostDroppedPaths reports them. Container-level droppables are the resources
// parts returned by hostDroppedResources.
var hostDroppablePodKeys = map[string]bool{
	"nodeSelector": true, "affinity": true, "tolerations": true,
	"serviceAccountName": true, "priorityClassName": true,
	"topologySpreadConstraints": true,
}

// unmappableLimits reports whether resources.limits holds an entry the host
// builder cannot map: a key other than cpu/memory, or a non-string cpu/memory
// value (bare `cpu: 1` is valid Quantity syntax that the host's string
// assertion drops).
func unmappableLimits(res map[string]any) bool {
	lim, ok := res["limits"].(map[string]any)
	if !ok {
		return false
	}
	for key, val := range lim {
		switch key {
		case "cpu", "memory":
			if _, ok := val.(string); !ok {
				return true
			}
		default:
			return true
		}
	}
	return false
}

// hostDroppedResources returns the path suffixes, relative to the container,
// of the resources parts a host drops under hostCompatible: a non-empty
// resources.requests, then resources.limits when it holds an entry the host
// cannot map. Empty maps request nothing and are not reported.
func hostDroppedResources(c map[string]any) []string {
	res, ok := c["resources"].(map[string]any)
	if !ok {
		return nil
	}
	var out []string
	if reqs, ok := res["requests"].(map[string]any); ok && len(reqs) > 0 {
		out = append(out, "resources.requests")
	}
	if unmappableLimits(res) {
		// The host still applies the cpu/memory entries it can map; only the
		// rest is lost, so the log line says so.
		out = append(out, "resources.limits (unmappable entries)")
	}
	return out
}

// isEmptyValue reports whether a decoded YAML value sets nothing: nil, or an
// empty map, list or string.
func isEmptyValue(v any) bool {
	switch x := v.(type) {
	case nil:
		return true
	case map[string]any:
		return len(x) == 0
	case []any:
		return len(x) == 0
	case string:
		return x == ""
	}
	return false
}

// HostDroppedPaths lists the fields of pt's merged pod that a host agent drops
// because the job sets podTemplate.hostCompatible, as "<origin> sets <path>"
// (the wording KubernetesOnlyReason uses; values are never printed). The order
// is deterministic and matches KubernetesOnlyReason's walk: pod-level keys
// sorted, then containers in declared order with their parts in a fixed
// order. Empty values are not reported. It returns nil when pt is nil, the flag
// is false, or nothing would be dropped.
func HostDroppedPaths(pt *JobPodTemplate) []string {
	if pt == nil || !pt.HostCompatible {
		return nil
	}
	if pt.Name == "" && pt.Override != nil {
		return nil
	}
	base := "podTemplate.spec"
	if pt.Name != "" {
		base = fmt.Sprintf("podTemplate %q", pt.Name)
	}
	var overrideContainers []map[string]any
	if pt.Override != nil {
		overrideContainers = pt.Override.Containers
	}
	pod := effectivePod(pt)
	if pod == nil {
		return nil
	}
	var out []string
	for _, key := range slices.Sorted(maps.Keys(pod.Spec)) {
		if hostDroppablePodKeys[key] && !isEmptyValue(pod.Spec[key]) {
			out = append(out, base+" sets "+key)
		}
	}
	for i, c := range PodTemplateContainers(pod) {
		name := DefName(c)
		label := name
		if label == "" {
			label = fmt.Sprint(i)
		}
		origin := base
		if name != "" {
			for _, d := range overrideContainers {
				if DefName(d) == name {
					origin = "podTemplate.override"
					break
				}
			}
		}
		for _, sub := range hostDroppedResources(c) {
			out = append(out, origin+" sets containers["+label+"]."+sub)
		}
	}
	return out
}

// CheckPodTemplateResolved reports an error when pt names a template but
// carries no controller snapshot. An agent calls it before building a pod: a
// controller that predates the PodTemplate resource sends only the name.
func CheckPodTemplateResolved(pt *JobPodTemplate) error {
	if pt != nil && pt.Name != "" && pt.Resolved == nil {
		return fmt.Errorf("controller did not resolve podTemplate %s; upgrade the controller", pt.Name)
	}
	return nil
}

// EffectivePodTemplate returns the pod a run builds: the controller's snapshot
// (pt.Resolved) with the job's override merged in. It returns pt itself when
// there is nothing to merge: a nil pt, an unnamed pt without a snapshot, or a
// named pt without a snapshot. An unnamed pt that carries a snapshot is
// returned as a shallow copy with Resolved cleared. Otherwise the result keeps
// Name, takes a deep copy of the snapshot template as Spec with the override
// containers and volumes merged by name (an override entry replaces the
// same-named entry and new names are appended), prefers the job's own
// Workspace, and copies Reuse and CleanWorkspace. Override and Resolved are
// nil in the result. pt is never mutated.
func EffectivePodTemplate(pt *JobPodTemplate) *JobPodTemplate {
	if pt == nil {
		return nil
	}
	if pt.Name == "" {
		if pt.Resolved == nil {
			return pt
		}
		cp := *pt
		cp.Resolved = nil
		return &cp
	}
	if pt.Resolved == nil {
		return pt
	}
	spec, _ := deepCopyValue(pt.Resolved.Template).(map[string]any)
	if spec == nil {
		spec = map[string]any{}
	}
	if pt.Override != nil {
		mergeNamedList(spec, "containers", pt.Override.Containers)
		mergeNamedList(spec, "volumes", pt.Override.Volumes)
	}
	ws := pt.Workspace
	if ws == nil {
		ws = pt.Resolved.Workspace
	}
	if ws != nil {
		w := *ws
		ws = &w
	}
	return &JobPodTemplate{
		Name:           pt.Name,
		Reuse:          pt.Reuse,
		CleanWorkspace: pt.CleanWorkspace,
		Workspace:      ws,
		Spec:           spec,
	}
}

// mergeNamedList merges patch into spec[key] by "name": a patch entry replaces
// the same-named entry in place, and unmatched entries are appended. Patch
// entries are deep-copied so the result shares nothing with the input.
func mergeNamedList(spec map[string]any, key string, patch []map[string]any) {
	if len(patch) == 0 {
		return
	}
	list, _ := spec[key].([]any)
	for _, p := range patch {
		pc := deepCopyValue(p)
		name := DefName(p)
		replaced := false
		if name != "" {
			for i, raw := range list {
				if m, ok := raw.(map[string]any); ok && DefName(m) == name {
					list[i] = pc
					replaced = true
					break
				}
			}
		}
		if !replaced {
			list = append(list, pc)
		}
	}
	spec[key] = list
}

// deepCopyValue copies the map and slice structure of a decoded YAML or JSON
// value; scalars are shared because they are immutable.
func deepCopyValue(v any) any {
	switch x := v.(type) {
	case map[string]any:
		if x == nil {
			return x
		}
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = deepCopyValue(e)
		}
		return out
	case []any:
		if x == nil {
			return x
		}
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = deepCopyValue(e)
		}
		return out
	case []map[string]any:
		if x == nil {
			return x
		}
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = deepCopyValue(e)
		}
		return out
	default:
		return v
	}
}
