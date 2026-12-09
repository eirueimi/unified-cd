package dsl

import "fmt"

// HostSupportedContainerFields lists the podTemplate container keys the host
// (standard) agent's claim pod honors. command/args are honored: the host
// claim-pod builder (parseContainerDef in internal/agent/claim_pod.go) carries
// them into containerDef.Entrypoint/Args (ENTRYPOINT/CMD override,
// respectively), which become the container's argv. securityContext is
// honoured in PART: containerNeedsKubernetes (via
// containerSecurityNeedsKubernetes) pins any key or value the host does not
// honour. Every other key on a container (volumeMounts, ports, envFrom, ...)
// is silently dropped by the host backend, so its presence means the job can
// only run correctly on a Kubernetes agent. This is the single source of truth for
// that set: the host claim-pod builder (internal/agent/claim_pod.go) and the
// controller's routing predicate (PodTemplateNeedsKubernetes) both read it.
var HostSupportedContainerFields = map[string]bool{
	"name": true, "image": true, "env": true, "resources": true,
	"command": true, "args": true,
	"securityContext": true,
}

// PodTemplateNeedsKubernetes reports whether pt uses any feature the host
// agent's claim pod cannot honor, so a run carrying it must be pinned to a
// Kubernetes agent (capability routing: only a Kubernetes agent advertises
// the capabilities such a pod template requires).
//
// The host claim pod honors workspace.mountPath, and the host agent pools its
// claim pods for reuse, so neither forces kubernetes. Everything
// the host silently drops does: a named agent-side template, an override patch,
// any pod-level spec key beyond "containers" and "securityContext", and any
// container field outside HostSupportedContainerFields. A securityContext (pod
// or container level) pins only when it sets a field or value the host does
// not honour (podSecurityNeedsKubernetes, containerSecurityNeedsKubernetes).
func PodTemplateNeedsKubernetes(pt *JobPodTemplate) bool {
	if pt == nil {
		return false
	}
	// A named agent-side template resolves only in the k8s-agent's config.
	if pt.Name != "" {
		return true
	}
	// The host builder reads only pt.Spec["containers"]; an override patch
	// (extra containers/volumes) would be dropped.
	if pt.Override != nil {
		return true
	}
	for key := range pt.Spec {
		switch key {
		case "containers":
		case "securityContext":
			// Honoured in part: identity and fsGroup yes, the rest per the
			// decision tables in securitycontext.go. A value that is not a map
			// (other than an unset null) is malformed and stays pinned.
			if raw := pt.Spec[key]; raw != nil {
				sc, ok := raw.(map[string]any)
				if !ok || podSecurityNeedsKubernetes(sc) {
					return true
				}
			}
		default:
			// volumes, nodeSelector, affinity, initContainers, tolerations,
			// serviceAccountName, ... — all host-unsupported.
			return true
		}
	}
	containers, _ := pt.Spec["containers"].([]any)
	for _, raw := range containers {
		c, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		for field := range c {
			if !HostSupportedContainerFields[field] {
				return true
			}
		}
		if containerNeedsKubernetes(c) {
			return true
		}
	}
	return false
}

// containerNeedsKubernetes reports whether a container whose every field NAME is
// host-supported still uses a sub-key the host cannot honor.
//
// HostSupportedContainerFields compares field names. Two of those fields have
// sub-keys that split across the backend boundary:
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
// degraded there — see the two ignore warnings in
// internal/agent/claim_pod.go, whose remedy ("route to a Kubernetes agent")
// is advice at a point where routing has already been decided.
//
// Any future addition to HostSupportedContainerFields must state whether the
// host honors the whole field or only part of it.
func containerNeedsKubernetes(c map[string]any) bool {
	if res, ok := c["resources"].(map[string]any); ok {
		// An empty requests map requests nothing, so it is not a reason to
		// force kubernetes.
		if reqs, ok := res["requests"].(map[string]any); ok && len(reqs) > 0 {
			return true
		}
		// resources itself splits the same way its own sub-keys do: the host
		// builder (claim_pod.go parseContainerDef) only ever looks at
		// res["limits"] and res["requests"]. Any other top-level resources
		// key — "claims" (DRA) chief among them — has no host mapping at
		// all, so its presence alone means the container needs Kubernetes.
		for key := range res {
			if key != "limits" && key != "requests" {
				return true
			}
		}
		// resources.limits is host-honored only for a strict subset of one
		// sub-key: the host builder reads exactly res["limits"]["cpu"] and
		// res["limits"]["memory"], asserts each to a string, and silently
		// drops everything else in the map — any extended resource
		// (nvidia.com/gpu, ephemeral-storage, hugepages-*, ...), and a
		// cpu/memory value that isn't a string (bare `cpu: 1` is valid k8s
		// Quantity syntax the host's `.(string)` assertion just drops). So
		// "limits is supported" is true only for cpu/memory spelled as YAML
		// strings — anything else in limits means the container needs the
		// part of the spec the host cannot see.
		if lim, ok := res["limits"].(map[string]any); ok {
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
		}
	}
	if raw := c["securityContext"]; raw != nil {
		sc, ok := raw.(map[string]any)
		if !ok || containerSecurityNeedsKubernetes(sc) {
			return true
		}
	}
	env, _ := c["env"].([]any)
	for _, raw := range env {
		e, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		// Mirror the host builder's order exactly (claim_pod.go): an entry with
		// no name is skipped before its value is ever considered, so it is not
		// a valueFrom the host drops — it is an entry neither backend uses.
		if name, _ := e["name"].(string); name == "" {
			continue
		}
		// A missing "value" KEY is unresolvable on the host; value: "" is a
		// literal empty string it honors. claim_pod.go makes the same
		// distinction with `rawVal, present := e["value"]`.
		if _, present := e["value"]; !present {
			return true
		}
	}
	return false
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
