package controller

import (
	"testing"

	"github.com/eirueimi/unified-cd/internal/api"
	"github.com/eirueimi/unified-cd/internal/dsl"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func agent(caps, labels []string) api.AgentInfo {
	return api.AgentInfo{Capabilities: caps, Labels: labels}
}

func TestEvaluateSchedulability(t *testing.T) {
	host := agent([]string{"native", "container"}, []string{"kind:docker", "hostname:h1"})
	k8s := agent([]string{"pod", "container"}, []string{"kind:k8s", "kubernetes"})

	// native job, only a k8s agent online -> unsatisfiable by cap
	s := EvaluateSchedulability(dsl.Spec{Native: true}, []api.AgentInfo{k8s}, nil)
	assert.False(t, s.Satisfiable)
	assert.Contains(t, s.Reason, "native")

	// native job, host agent online -> satisfiable
	s = EvaluateSchedulability(dsl.Spec{Native: true}, []api.AgentInfo{host, k8s}, nil)
	assert.True(t, s.Satisfiable)

	// label no agent has -> unsatisfiable by label
	s = EvaluateSchedulability(dsl.Spec{Native: true, AgentSelector: []string{"kind:macos"}}, []api.AgentInfo{host}, nil)
	assert.False(t, s.Satisfiable)
	assert.Contains(t, s.Reason, "kind:macos")

	// param-templated selector -> don't warn; flag it
	s = EvaluateSchedulability(dsl.Spec{Native: true, AgentSelector: []string{"hostname:{{ .Params.agent }}"}}, []api.AgentInfo{host}, nil)
	assert.True(t, s.SelectorDependsOnParams)
	assert.True(t, s.Satisfiable) // cap part is satisfiable; label part deferred
}

// An agent with no recorded capabilities is held to the same legacy host
// baseline the claim query uses ({native, container}), so the unschedulable
// banner never reports satisfiable a pod job that the claim would never hand it.
func TestEvaluateSchedulability_NullCapabilitiesAgentIsAHostAgent(t *testing.T) {
	legacy := agent(nil, nil)
	podSpec := dsl.Spec{PodTemplate: &dsl.JobPodTemplate{Name: "k8s-template", Resolved: &dsl.ResolvedPodTemplate{
		Template: map[string]any{"serviceAccountName": "ci"},
	}}}
	require.Equal(t, []string{dsl.CapPod, dsl.CapPodTemplate}, dsl.RequiredCaps(podSpec))

	s := EvaluateSchedulability(podSpec, []api.AgentInfo{legacy}, nil)
	assert.False(t, s.Satisfiable)
	assert.Contains(t, s.Reason, "pod")

	assert.True(t, EvaluateSchedulability(dsl.Spec{Native: true}, []api.AgentInfo{legacy}, nil).Satisfiable)
	assert.True(t, EvaluateSchedulability(dsl.Spec{}, []api.AgentInfo{legacy}, nil).Satisfiable)
}

// A job requiring securitycontext is satisfiable by a new host agent and by
// an old Kubernetes agent (pod implies securitycontext), but not by an old host
// agent or a NULL-capabilities agent, which would silently drop the fields.
func TestEvaluateSchedulability_SecurityContext(t *testing.T) {
	spec := dsl.Spec{PodTemplate: &dsl.JobPodTemplate{Spec: map[string]any{
		"securityContext": map[string]any{"runAsUser": 1000},
		"containers":      []any{map[string]any{"name": "job", "image": "x"}},
	}}}
	require.Equal(t, []string{dsl.CapContainer, dsl.CapSecurityContext}, dsl.RequiredCaps(spec))

	oldHost := agent([]string{"native", "container"}, nil)
	newHost := agent([]string{"native", "container", "securitycontext"}, nil)
	oldK8s := agent([]string{"pod", "container"}, nil)

	assert.False(t, EvaluateSchedulability(spec, []api.AgentInfo{oldHost}, nil).Satisfiable)
	assert.False(t, EvaluateSchedulability(spec, []api.AgentInfo{agent(nil, nil)}, nil).Satisfiable)
	assert.True(t, EvaluateSchedulability(spec, []api.AgentInfo{newHost}, nil).Satisfiable)
	assert.True(t, EvaluateSchedulability(spec, []api.AgentInfo{oldK8s}, nil).Satisfiable,
		"an agent stored before normalization existed must still count")
}

// A pod that sets a Kubernetes-only field is pinned to a Kubernetes agent; when
// only host agents are registered the reason names the field.
func TestSchedulability_K8sOnlyReason(t *testing.T) {
	spec := dsl.Spec{PodTemplate: &dsl.JobPodTemplate{Name: "deploy", Resolved: &dsl.ResolvedPodTemplate{
		Template: map[string]any{"serviceAccountName": "deployer"},
	}}}
	host := agent([]string{"native", "container", "securitycontext", "podtemplate"}, nil)

	s := EvaluateSchedulability(spec, []api.AgentInfo{host}, nil)
	assert.False(t, s.Satisfiable)
	assert.Equal(t, `requires a Kubernetes agent: podTemplate "deploy" sets serviceAccountName`, s.Reason)
}

func TestSchedulability_InlineK8sOnlyReason(t *testing.T) {
	spec := dsl.Spec{PodTemplate: &dsl.JobPodTemplate{Spec: map[string]any{
		"nodeSelector": map[string]any{"disk": "ssd"},
		"containers":   []any{map[string]any{"name": "job", "image": "x"}},
	}}}
	host := agent([]string{"native", "container", "securitycontext", "podtemplate"}, nil)

	s := EvaluateSchedulability(spec, []api.AgentInfo{host}, nil)
	assert.False(t, s.Satisfiable)
	assert.Equal(t, "requires a Kubernetes agent: podTemplate.spec sets nodeSelector", s.Reason)
}

// Agents that predate the podtemplate capability cannot run a job that names a
// template, even a portable one; the reason says to upgrade them.
func TestSchedulability_OldAgentsNeedUpgrade(t *testing.T) {
	spec := dsl.Spec{PodTemplate: &dsl.JobPodTemplate{Name: "build", Resolved: &dsl.ResolvedPodTemplate{
		Template: map[string]any{"containers": []any{map[string]any{"name": "job", "image": "x"}}},
	}}}
	require.Equal(t, []string{dsl.CapContainer, dsl.CapPodTemplate}, dsl.RequiredCaps(spec))
	old := agent([]string{"native", "container"}, nil)

	s := EvaluateSchedulability(spec, []api.AgentInfo{old}, nil)
	assert.False(t, s.Satisfiable)
	assert.Equal(t, "no registered agent provides capability podtemplate; upgrade the agents to run jobs that name a podTemplate or declare pod volumes", s.Reason)
}

// A Kubernetes-only named template with only an old Kubernetes agent registered
// (pod, no podtemplate): the agent exists, it is just too old, so the reason
// reports the missing capability rather than "requires a Kubernetes agent".
func TestSchedulability_OldK8sAgentReportsMissingPodTemplate(t *testing.T) {
	spec := dsl.Spec{PodTemplate: &dsl.JobPodTemplate{Name: "deploy", Resolved: &dsl.ResolvedPodTemplate{
		Template: map[string]any{"serviceAccountName": "deployer"},
	}}}
	require.Equal(t, []string{dsl.CapPod, dsl.CapPodTemplate}, dsl.RequiredCaps(spec))
	oldK8s := agent([]string{"pod", "container", "securitycontext"}, nil)

	s := EvaluateSchedulability(spec, []api.AgentInfo{oldK8s}, nil)
	assert.False(t, s.Satisfiable)
	assert.Equal(t, "no registered agent provides capability podtemplate; upgrade the agents to run jobs that name a podTemplate or declare pod volumes", s.Reason)
}

// An inline pod with emptyDir volumes needs the podtemplate capability too, so
// an old host agent reports the upgrade reason.
func TestSchedulability_InlineVolumesNeedUpgrade(t *testing.T) {
	spec := dsl.Spec{PodTemplate: &dsl.JobPodTemplate{Spec: map[string]any{
		"volumes":    []any{map[string]any{"name": "cache", "emptyDir": map[string]any{}}},
		"containers": []any{map[string]any{"name": "job", "image": "x"}},
	}}}
	require.Equal(t, []string{dsl.CapContainer, dsl.CapPodTemplate}, dsl.RequiredCaps(spec))
	old := agent([]string{"native", "container"}, nil)
	s := EvaluateSchedulability(spec, []api.AgentInfo{old}, nil)
	assert.False(t, s.Satisfiable)
	assert.Contains(t, s.Reason, "capability podtemplate")
}

func hostCompatSpec(flag bool) dsl.Spec {
	return dsl.Spec{PodTemplate: &dsl.JobPodTemplate{HostCompatible: flag, Spec: map[string]any{
		"nodeSelector": map[string]any{"disk": "ssd"},
		"containers":   []any{map[string]any{"name": "job", "image": "x"}},
	}}}
}

// A hostCompatible pod needs the hostcompat capability on a host agent; a host
// agent that predates it is reported with an upgrade reason, and the paths a host
// agent would ignore are listed whatever the verdict.
func TestSchedulability_HostCompat(t *testing.T) {
	spec := hostCompatSpec(true)
	require.Contains(t, dsl.RequiredCaps(spec), dsl.CapHostCompat)
	oldHost := agent([]string{"native", "container", "podtemplate"}, nil)
	newHost := agent([]string{"native", "container", "podtemplate", "hostcompat"}, nil)
	k8s := agent(dsl.NormalizeCapabilities([]string{"pod", "container", "podtemplate"}), nil)

	s := EvaluateSchedulability(spec, []api.AgentInfo{oldHost}, nil)
	assert.False(t, s.Satisfiable)
	assert.Equal(t, "no registered agent provides capability hostcompat; upgrade the host agents to run jobs that set podTemplate.hostCompatible", s.Reason)
	assert.Equal(t, dsl.HostDroppedPaths(spec.PodTemplate), s.IgnoredOnHost)
	assert.NotEmpty(t, s.IgnoredOnHost)

	s = EvaluateSchedulability(spec, []api.AgentInfo{newHost}, nil)
	assert.True(t, s.Satisfiable)
	assert.NotEmpty(t, s.IgnoredOnHost)

	assert.True(t, EvaluateSchedulability(spec, []api.AgentInfo{k8s}, nil).Satisfiable)
}

func TestSchedulability_HostCompatOffHasNoIgnoredPaths(t *testing.T) {
	spec := hostCompatSpec(false)
	host := agent([]string{"native", "container", "securitycontext", "podtemplate"}, nil)
	s := EvaluateSchedulability(spec, []api.AgentInfo{host}, nil)
	assert.False(t, s.Satisfiable)
	assert.Empty(t, s.IgnoredOnHost)
	assert.Equal(t, "requires a Kubernetes agent: podTemplate.spec sets nodeSelector", s.Reason)
}

// A flagged pod whose droppable key is empty still needs hostcompat: a host agent
// from before the flag would classify it without the flag and refuse it. Nothing
// is dropped, so nothing is listed as ignored.
func TestSchedulability_HostCompatEmptyKeyNeedsCapability(t *testing.T) {
	spec := dsl.Spec{PodTemplate: &dsl.JobPodTemplate{HostCompatible: true, Spec: map[string]any{
		"nodeSelector": map[string]any{},
		"containers":   []any{map[string]any{"name": "job", "image": "x"}},
	}}}
	require.Contains(t, dsl.RequiredCaps(spec), dsl.CapHostCompat)
	oldHost := agent([]string{"native", "container", "podtemplate"}, nil)
	newHost := agent([]string{"native", "container", "podtemplate", "hostcompat"}, nil)

	s := EvaluateSchedulability(spec, []api.AgentInfo{oldHost}, nil)
	assert.False(t, s.Satisfiable)
	assert.Equal(t, "no registered agent provides capability hostcompat; upgrade the host agents to run jobs that set podTemplate.hostCompatible", s.Reason)
	assert.Empty(t, s.IgnoredOnHost)
	assert.True(t, EvaluateSchedulability(spec, []api.AgentInfo{newHost}, nil).Satisfiable)
}

// A flagged pod that a never-droppable field pins to Kubernetes cannot run on a
// host, so it reports nothing as ignored on a host.
func TestSchedulability_HostCompatPinnedReportsNoIgnored(t *testing.T) {
	spec := dsl.Spec{PodTemplate: &dsl.JobPodTemplate{HostCompatible: true, Spec: map[string]any{
		"nodeSelector": map[string]any{"a": "b"},
		"hostNetwork":  true,
		"containers":   []any{map[string]any{"name": "job", "image": "x"}},
	}}}
	s := EvaluateSchedulability(spec, nil, nil)
	assert.Equal(t, []string{dsl.CapPod}, s.RequiredCaps)
	assert.Empty(t, s.IgnoredOnHost)
}
