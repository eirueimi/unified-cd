package dsl

// Agent capability vocabulary. An agent advertises the subset it can do; the
// controller infers a run's required capability from its spec (RequiredCaps)
// and only an agent whose capabilities are a superset may claim the run.
const (
	CapNative    = "native"    // run a step as a host process (standard agent)
	CapContainer = "container" // run a step in an isolated container (docker/podman/k8s)
	CapPod       = "pod"       // build a Kubernetes Pod (k8s agent only)
	// CapSecurityContext: the agent can honour a job's securityContext
	// (runAsUser, fsGroup, ...). A host agent advertises it only after its
	// startup probe proved its container runtime delivers those semantics;
	// a Kubernetes agent has it by construction (pod implies it, see
	// NormalizeCapabilities).
	CapSecurityContext = "securitycontext"
	// CapPodTemplate: the job selects a named PodTemplate resource. The
	// controller resolves the template and sends the snapshot in the claim, so
	// only an agent that understands the snapshot may claim the run; an older
	// agent would ignore it and build the wrong pod.
	CapPodTemplate = "podtemplate"
)

// NormalizeCapabilities returns caps with the implied capabilities added:
// pod implies securitycontext. It returns a fresh slice and never changes
// caps.
func NormalizeCapabilities(caps []string) []string {
	out := append([]string(nil), caps...)
	hasPod, hasSC := false, false
	for _, c := range out {
		switch c {
		case CapPod:
			hasPod = true
		case CapSecurityContext:
			hasSC = true
		}
	}
	if hasPod && !hasSC {
		out = append(out, CapSecurityContext)
	}
	return out
}

// LegacyAgentCapabilities is what an agent is taken to be able to run when it
// has never advertised a capability set: {native, container}. An agents row
// with NULL capabilities (or no row at all) can only belong to an agent that
// predates capability advertisement, which was a host agent; the Kubernetes
// agent has always advertised pod. The claim query substitutes this set for the
// NULL so such an agent keeps claiming what it always could, and can never be
// handed a pod run, which a host agent would silently degrade. It returns a
// fresh slice each call.
func LegacyAgentCapabilities() []string {
	return []string{CapNative, CapContainer}
}

// ValidCapability reports whether s is a known capability string.
func ValidCapability(s string) bool {
	return s == CapNative || s == CapContainer || s == CapPod || s == CapSecurityContext || s == CapPodTemplate
}

// RequiredCaps infers the capabilities a run of spec needs from an agent:
//   - native: true                 -> [native] (host process; native takes
//     precedence, a native job never runs in a container/pod)
//   - merged pod is Kubernetes-only -> [pod] (KubernetesOnlyReason)
//   - otherwise                    -> [container], plus securitycontext when
//     the merged pod sets a securityContext (pod or container level): only an
//     agent that proved it delivers those semantics (a host agent after its
//     startup probe, or a Kubernetes agent) may claim it
//   - ... then podtemplate is appended when the job names a PodTemplate
//     resource, whatever the routing above decided.
//
// The merged pod is the controller's snapshot with the job's override applied
// (effectivePod). A named template without a snapshot classifies as an empty
// base and still requires podtemplate.
func RequiredCaps(spec Spec) []string {
	if spec.Native {
		return []string{CapNative}
	}
	pt := spec.PodTemplate
	var caps []string
	switch {
	case KubernetesOnlyReason(pt) != "":
		caps = []string{CapPod}
	case HasSecurityContext(effectivePod(pt)):
		caps = []string{CapContainer, CapSecurityContext}
	default:
		caps = []string{CapContainer}
	}
	if pt != nil && pt.Name != "" {
		caps = append(caps, CapPodTemplate)
	}
	return caps
}

// RequiredVolumes returns the candidate volume names each of a job's volumes
// needs, one set per entry in declaration order. A run needs one free volume
// from every set. It is a second dimension beside RequiredCaps, not a
// capability string. The spec must already be expanded (ExpandVolumes); it
// returns nil when the job declares no volumes. The result shares no memory
// with spec.
func RequiredVolumes(spec Spec) [][]string {
	if len(spec.Volumes) == 0 {
		return nil
	}
	out := make([][]string, len(spec.Volumes))
	for i, v := range spec.Volumes {
		out[i] = append([]string(nil), v.Name...)
	}
	return out
}
