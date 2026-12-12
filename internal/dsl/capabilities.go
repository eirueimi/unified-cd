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
	// CapPodTemplate: the agent understands this release's pod schema: named
	// PodTemplate snapshots and pod volumes (emptyDir) with container
	// volumeMounts. A run that names a template, or whose pod declares
	// volumes or volumeMounts, requires it; an older host agent would ignore
	// those fields and build the wrong pod.
	CapPodTemplate = "podtemplate"
	// CapHostCompat: the agent drops the Kubernetes-only scheduling and sizing
	// fields of a podTemplate that sets hostCompatible, and logs each one. A run
	// whose hostCompatible pod has something to drop requires it; an older host
	// agent would not know the flag and would not log the drop. pod implies it.
	CapHostCompat = "hostcompat"
	// CapDurable: the Kubernetes agent journals its run state with the
	// controller so another agent of the same takeover group can resume the
	// run. Advertised by the agent, never required by a job.
	CapDurable = "durable"
)

// NormalizeCapabilities returns caps with the implied capabilities added:
// pod implies securitycontext and hostcompat. It returns a fresh slice and never changes
// caps.
func NormalizeCapabilities(caps []string) []string {
	out := append([]string(nil), caps...)
	hasPod, hasSC, hasHC := false, false, false
	for _, c := range out {
		switch c {
		case CapPod:
			hasPod = true
		case CapSecurityContext:
			hasSC = true
		case CapHostCompat:
			hasHC = true
		}
	}
	if hasPod && !hasSC {
		out = append(out, CapSecurityContext)
	}
	if hasPod && !hasHC {
		out = append(out, CapHostCompat)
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
	return s == CapNative || s == CapContainer || s == CapPod || s == CapSecurityContext || s == CapPodTemplate || s == CapHostCompat || s == CapDurable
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
//     resource (whatever the routing above decided), or when a pod routed to
//     [container] declares any volumes or container volumeMounts.
//   - ... then hostcompat is appended last when the pod sets hostCompatible,
//     is not routed to [pod], and classifying it without the flag would pin it
//     to a Kubernetes agent (this includes droppable keys that are present but
//     empty, which drop nothing but would fail a pre-hostcompat host agent's
//     guard). A Kubernetes agent has hostcompat by construction, so it adds
//     nothing there.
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
	needsPodTemplate := pt != nil && pt.Name != ""
	switch {
	case KubernetesOnlyReason(pt) != "":
		caps = []string{CapPod}
	case HasSecurityContext(effectivePod(pt)):
		caps = []string{CapContainer, CapSecurityContext}
	default:
		caps = []string{CapContainer}
	}
	// A pod routed to a container agent that declares volumes or volumeMounts
	// also needs the new pod schema: a host agent from before this release
	// advertises container but drops them silently.
	if caps[0] == CapContainer && declaresPodVolumes(effectivePod(pt)) {
		needsPodTemplate = true
	}
	if needsPodTemplate {
		caps = append(caps, CapPodTemplate)
	}
	// hostcompat is required whenever the flag changed the classification: a
	// host agent from before the flag drops hostCompatible when it decodes the
	// run and classifies without it, so it must never claim a pod that
	// classification pins to Kubernetes. That includes droppable keys that are
	// present but empty or null (they drop nothing and are not logged, but the
	// older agent would still refuse them).
	if pt != nil && pt.HostCompatible && caps[0] != CapPod {
		without := *pt
		without.HostCompatible = false
		if KubernetesOnlyReason(&without) != "" {
			caps = append(caps, CapHostCompat)
		}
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
