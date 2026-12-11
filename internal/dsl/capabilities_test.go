package dsl

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestRequiredCaps(t *testing.T) {
	assert.Equal(t, []string{"native"}, RequiredCaps(Spec{Native: true}))
	assert.Equal(t, []string{"container"}, RequiredCaps(Spec{}))

	// host-runnable podTemplate (plain name/image) -> container
	hostPT := &JobPodTemplate{Spec: map[string]any{"containers": []any{
		map[string]any{"name": "mysql", "image": "mysql:8"},
	}}}
	assert.Equal(t, []string{"container"}, RequiredCaps(Spec{PodTemplate: hostPT}))

	// k8s-only podTemplate (a snapshot setting serviceAccountName) -> pod, plus
	// podtemplate because the job names a resource
	k8sPT := &JobPodTemplate{Name: "golang", Resolved: &ResolvedPodTemplate{Template: map[string]any{
		"serviceAccountName": "ci",
	}}}
	assert.Equal(t, []string{"pod", "podtemplate"}, RequiredCaps(Spec{PodTemplate: k8sPT}))

	// podTemplate carrying resources.requests -> pod (the host has no request
	// concept and silently drops it; see PodTemplateNeedsKubernetes).
	requestsPT := &JobPodTemplate{Spec: map[string]any{"containers": []any{
		map[string]any{"name": "job", "image": "python:3.12-slim",
			"resources": map[string]any{"requests": map[string]any{"cpu": "500m"}}},
	}}}
	assert.Equal(t, []string{"pod"}, RequiredCaps(Spec{PodTemplate: requestsPT}))

	// podTemplate carrying only literal env and cpu/memory-as-string
	// resources.limits -> container (both are host-honoured in full).
	hostRunnablePT := &JobPodTemplate{Spec: map[string]any{"containers": []any{
		map[string]any{"name": "job", "image": "python:3.12-slim",
			"env":       []any{map[string]any{"name": "MODE", "value": "fast"}},
			"resources": map[string]any{"limits": map[string]any{"cpu": "1", "memory": "2Gi"}}},
	}}}
	assert.Equal(t, []string{"container"}, RequiredCaps(Spec{PodTemplate: hostRunnablePT}))

	// native takes precedence even if a podTemplate is somehow present
	assert.Equal(t, []string{"native"}, RequiredCaps(Spec{Native: true, PodTemplate: hostPT}))
}

func TestValidCapability(t *testing.T) {
	assert.True(t, ValidCapability("native"))
	assert.True(t, ValidCapability("container"))
	assert.True(t, ValidCapability("pod"))
	assert.False(t, ValidCapability("gpu"))
	assert.False(t, ValidCapability(""))
}

func TestValidCapability_SecurityContext(t *testing.T) {
	assert.True(t, ValidCapability(CapSecurityContext))
	assert.Equal(t, "securitycontext", CapSecurityContext)
}

func TestNormalizeCapabilities_PodImpliesSecurityContext(t *testing.T) {
	assert.ElementsMatch(t, []string{"pod", "securitycontext", "hostcompat"}, NormalizeCapabilities([]string{"pod"}))
	assert.ElementsMatch(t, []string{"native", "pod", "securitycontext", "hostcompat"}, NormalizeCapabilities([]string{"native", "pod"}))
	// Already present: no duplicate.
	assert.ElementsMatch(t, []string{"pod", "securitycontext", "hostcompat"}, NormalizeCapabilities([]string{"pod", "securitycontext"}))
	// No pod: unchanged.
	assert.Equal(t, []string{"native", "container"}, NormalizeCapabilities([]string{"native", "container"}))
	assert.Empty(t, NormalizeCapabilities(nil))
}

func TestNormalizeCapabilities_DoesNotMutateInput(t *testing.T) {
	in := []string{"pod"}
	_ = NormalizeCapabilities(in)
	assert.Equal(t, []string{"pod"}, in)
}

func TestRequiredCaps_SecurityContext(t *testing.T) {
	pod := func(sc map[string]any) *JobPodTemplate {
		return &JobPodTemplate{Spec: map[string]any{
			"securityContext": sc,
			"containers":      []any{map[string]any{"name": "job", "image": "x"}},
		}}
	}
	ctr := func(sc map[string]any) *JobPodTemplate {
		return &JobPodTemplate{Spec: map[string]any{"containers": []any{
			map[string]any{"name": "job", "image": "x", "securityContext": sc},
		}}}
	}

	// honoured pod-level and container-level fields -> container + securitycontext
	assert.Equal(t, []string{"container", "securitycontext"},
		RequiredCaps(Spec{PodTemplate: pod(map[string]any{"runAsUser": 1000, "fsGroup": 1000})}))
	assert.Equal(t, []string{"container", "securitycontext"},
		RequiredCaps(Spec{PodTemplate: ctr(map[string]any{"runAsUser": 1000})}))

	// an empty securityContext sets nothing, so it needs no capability
	assert.Equal(t, []string{"container"}, RequiredCaps(Spec{PodTemplate: pod(map[string]any{})}))

	// a pinned value still means pod
	assert.Equal(t, []string{"pod"},
		RequiredCaps(Spec{PodTemplate: pod(map[string]any{"runAsUser": 1000, "sysctls": []any{}})}))
	assert.Equal(t, []string{"pod"},
		RequiredCaps(Spec{PodTemplate: ctr(map[string]any{"privileged": true})}))

	// native still wins
	assert.Equal(t, []string{"native"},
		RequiredCaps(Spec{Native: true, PodTemplate: pod(map[string]any{"runAsUser": 1000})}))
}
