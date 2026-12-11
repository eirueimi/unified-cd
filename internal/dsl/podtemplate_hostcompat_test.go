package dsl

import (
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// hcPod builds an inline pod with one "job" container merged with extra pod
// keys, and the host-compatible flag as given.
func hcPod(flag bool, podKeys map[string]any, container map[string]any) *JobPodTemplate {
	c := map[string]any{"name": "job", "image": "x"}
	for k, v := range container {
		c[k] = v
	}
	spec := map[string]any{"containers": []any{c}}
	for k, v := range podKeys {
		spec[k] = v
	}
	return &JobPodTemplate{HostCompatible: flag, Spec: spec}
}

func TestHostCompat_DroppablePodKeys(t *testing.T) {
	keys := map[string]any{
		"nodeSelector":              map[string]any{"disk": "ssd"},
		"affinity":                  map[string]any{"nodeAffinity": map[string]any{}},
		"tolerations":               []any{map[string]any{"key": "gpu"}},
		"serviceAccountName":        "ci",
		"priorityClassName":         "high",
		"topologySpreadConstraints": []any{map[string]any{"maxSkew": 1}},
	}
	for key, val := range keys {
		t.Run(key, func(t *testing.T) {
			without := hcPod(false, map[string]any{key: val}, nil)
			assert.Equal(t, "podTemplate.spec sets "+key, KubernetesOnlyReason(without))
			assert.Nil(t, HostDroppedPaths(without))

			with := hcPod(true, map[string]any{key: val}, nil)
			assert.Equal(t, "", KubernetesOnlyReason(with))
			assert.Equal(t, []string{"podTemplate.spec sets " + key}, HostDroppedPaths(with))
		})
	}
}

func TestHostCompat_DroppableContainerResources(t *testing.T) {
	cases := []struct {
		name      string
		resources map[string]any
		path      string
	}{
		{"requests", map[string]any{"requests": map[string]any{"cpu": "1"}}, "containers[job].resources.requests"},
		{"extended limit", map[string]any{"limits": map[string]any{"nvidia.com/gpu": "1"}}, "containers[job].resources.limits"},
		{"numeric cpu limit", map[string]any{"limits": map[string]any{"cpu": 1}}, "containers[job].resources.limits"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			without := hcPod(false, nil, map[string]any{"resources": tc.resources})
			assert.Equal(t, "podTemplate.spec sets "+tc.path, KubernetesOnlyReason(without))

			with := hcPod(true, nil, map[string]any{"resources": tc.resources})
			assert.Equal(t, "", KubernetesOnlyReason(with))
			logged := tc.path
			if strings.HasSuffix(tc.path, "resources.limits") {
				logged += " (unmappable entries)"
			}
			assert.Equal(t, []string{"podTemplate.spec sets " + logged}, HostDroppedPaths(with))
		})
	}
}

func TestHostCompat_RequestsAndLimitsBothReported(t *testing.T) {
	pt := hcPod(true, map[string]any{"nodeSelector": map[string]any{"a": "b"}}, map[string]any{
		"resources": map[string]any{
			"limits":   map[string]any{"cpu": "1", "nvidia.com/gpu": "1"},
			"requests": map[string]any{"cpu": "1"},
		},
	})
	assert.Equal(t, "", KubernetesOnlyReason(pt))
	assert.Equal(t, []string{
		"podTemplate.spec sets nodeSelector",
		"podTemplate.spec sets containers[job].resources.requests",
		"podTemplate.spec sets containers[job].resources.limits (unmappable entries)",
	}, HostDroppedPaths(pt))
}

func TestHostCompat_HostMappableLimitsNotDropped(t *testing.T) {
	pt := hcPod(true, nil, map[string]any{
		"resources": map[string]any{"limits": map[string]any{"cpu": "1", "memory": "2Gi"}},
	})
	assert.Equal(t, "", KubernetesOnlyReason(pt))
	assert.Empty(t, HostDroppedPaths(pt))
}

func TestHostCompat_NeverDroppableStillPins(t *testing.T) {
	cases := []struct {
		name    string
		podKeys map[string]any
		cont    map[string]any
		volumes []any
		want    string
	}{
		{"initContainers", map[string]any{"initContainers": []any{map[string]any{"name": "i"}}}, nil, nil, "podTemplate.spec sets initContainers"},
		{"hostNetwork", map[string]any{"hostNetwork": true}, nil, nil, "podTemplate.spec sets hostNetwork"},
		{"resources.claims", nil, map[string]any{"resources": map[string]any{"claims": []any{map[string]any{"name": "g"}}}}, nil, "podTemplate.spec sets containers[job].resources.claims"},
		{"ports", nil, map[string]any{"ports": []any{map[string]any{"containerPort": 80}}}, nil, "podTemplate.spec sets containers[job].ports"},
		{"env valueFrom", nil, map[string]any{"env": []any{map[string]any{"name": "A", "valueFrom": map[string]any{}}}}, nil, "podTemplate.spec sets containers[job].env[A].valueFrom"},
		{"pvc volume", nil, nil, []any{map[string]any{"name": "d", "persistentVolumeClaim": map[string]any{"claimName": "c"}}}, "podTemplate.spec sets volumes[d].persistentVolumeClaim"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pk := map[string]any{}
			for k, v := range tc.podKeys {
				pk[k] = v
			}
			if tc.volumes != nil {
				pk["volumes"] = tc.volumes
			}
			pt := hcPod(true, pk, tc.cont)
			assert.Equal(t, tc.want, KubernetesOnlyReason(pt))
		})
	}
}

func TestHostCompat_ReasonNamesNeverDroppableNotEarlierDroppable(t *testing.T) {
	// affinity sorts before and nodeSelector after initContainers: neither may
	// be named when initContainers pins the pod.
	pt := hcPod(true, map[string]any{
		"affinity":       map[string]any{"x": "y"},
		"nodeSelector":   map[string]any{"a": "b"},
		"initContainers": []any{map[string]any{"name": "i"}},
	}, nil)
	assert.Contains(t, KubernetesOnlyReason(pt), "initContainers")

	pt2 := hcPod(true, map[string]any{
		"nodeSelector": map[string]any{"a": "b"},
		"zzzUnknown":   "v",
	}, nil)
	assert.Contains(t, KubernetesOnlyReason(pt2), "zzzUnknown")

	// A droppable container field must not mask a later never-droppable one.
	pt3 := hcPod(true, nil, map[string]any{
		"resources": map[string]any{"requests": map[string]any{"cpu": "1"}},
		"ports":     []any{map[string]any{"containerPort": 80}},
	})
	assert.Contains(t, KubernetesOnlyReason(pt3), "ports")
}

func TestHostCompat_OverrideOrigin(t *testing.T) {
	pt := &JobPodTemplate{
		Name:           "gpu",
		HostCompatible: true,
		Resolved: &ResolvedPodTemplate{Template: map[string]any{
			"nodeSelector": map[string]any{"gpu": "true"},
			"containers":   []any{map[string]any{"name": "job", "image": "x"}},
		}},
		Override: &PodSpecPatch{Containers: []map[string]any{
			{"name": "extra", "image": "y", "resources": map[string]any{"requests": map[string]any{"cpu": "1"}}},
		}},
	}
	assert.Equal(t, "", KubernetesOnlyReason(pt))
	assert.Equal(t, []string{
		`podTemplate "gpu" sets nodeSelector`,
		"podTemplate.override sets containers[extra].resources.requests",
	}, HostDroppedPaths(pt))
}

func TestHostCompat_EmptyValuesNotReported(t *testing.T) {
	pt := hcPod(true, map[string]any{"nodeSelector": map[string]any{}}, map[string]any{
		"resources": map[string]any{"requests": map[string]any{}},
	})
	assert.Equal(t, "", KubernetesOnlyReason(pt))
	assert.Empty(t, HostDroppedPaths(pt))

	// Without the flag an empty pod-level key still pins, as today.
	pt.HostCompatible = false
	assert.Equal(t, "podTemplate.spec sets nodeSelector", KubernetesOnlyReason(pt))
}

func TestHostDroppedPaths_NilAndFlagOff(t *testing.T) {
	assert.Nil(t, HostDroppedPaths(nil))
	assert.Nil(t, HostDroppedPaths(hcPod(false, map[string]any{"nodeSelector": map[string]any{"a": "b"}}, nil)))
	assert.Nil(t, HostDroppedPaths(hcPod(true, nil, nil)))
}

func TestHostCompat_RequiredCaps(t *testing.T) {
	ns := map[string]any{"nodeSelector": map[string]any{"a": "b"}}

	assert.Equal(t, []string{"container", "hostcompat"}, RequiredCaps(Spec{PodTemplate: hcPod(true, ns, nil)}))
	assert.Equal(t, []string{"container"}, RequiredCaps(Spec{PodTemplate: hcPod(true, nil, nil)}))
	assert.Equal(t, []string{"pod"}, RequiredCaps(Spec{PodTemplate: hcPod(false, ns, nil)}))
	assert.Equal(t, []string{"native"}, RequiredCaps(Spec{Native: true, PodTemplate: hcPod(true, ns, nil)}))

	// hostcompat is appended last, after podtemplate.
	named := &JobPodTemplate{
		Name:           "gpu",
		HostCompatible: true,
		Resolved: &ResolvedPodTemplate{Template: map[string]any{
			"nodeSelector": map[string]any{"gpu": "true"},
			"containers":   []any{map[string]any{"name": "job", "image": "x"}},
		}},
	}
	assert.Equal(t, []string{"container", "podtemplate", "hostcompat"}, RequiredCaps(Spec{PodTemplate: named}))

	// A never-droppable field still routes to pod; hostcompat adds nothing there.
	pinned := hcPod(true, map[string]any{"nodeSelector": map[string]any{"a": "b"}, "hostNetwork": true}, nil)
	assert.Equal(t, []string{"pod"}, RequiredCaps(Spec{PodTemplate: pinned}))
}

func TestHostCompat_Capability(t *testing.T) {
	assert.Equal(t, "hostcompat", CapHostCompat)
	assert.True(t, ValidCapability("hostcompat"))
	got := NormalizeCapabilities([]string{"pod"})
	require.Contains(t, got, "hostcompat")
	assert.Contains(t, got, "securitycontext")
	assert.NotContains(t, NormalizeCapabilities([]string{"container"}), "hostcompat")
	assert.Equal(t, []string{"pod", "securitycontext", "hostcompat"}, NormalizeCapabilities([]string{"pod", "securitycontext", "hostcompat"}))
}

// A droppable pod key that is present but empty or null drops nothing, yet
// without the flag it would pin the pod to Kubernetes. A host agent that
// predates the flag classifies without it and would refuse the run, so such a
// pod must still require hostcompat.
func TestHostCompat_EmptyDroppableKeysStillRequireHostCompat(t *testing.T) {
	cases := map[string]map[string]any{
		"empty map":    {"nodeSelector": map[string]any{}},
		"empty list":   {"tolerations": []any{}},
		"empty string": {"serviceAccountName": ""},
		"null":         {"affinity": nil},
	}
	for name, keys := range cases {
		t.Run(name, func(t *testing.T) {
			pt := hcPod(true, keys, nil)
			assert.Empty(t, HostDroppedPaths(pt), "nothing is dropped, so nothing is logged")
			assert.Equal(t, []string{"container", "hostcompat"}, RequiredCaps(Spec{PodTemplate: pt}))
			off := hcPod(false, keys, nil)
			assert.Equal(t, []string{"pod"}, RequiredCaps(Spec{PodTemplate: off}))
		})
	}
}

// Invariant: whenever the flag turns a Kubernetes-only classification into a
// host-runnable one, the run requires hostcompat.
func TestHostCompat_FlagChangedClassificationRequiresHostCompat(t *testing.T) {
	pods := []map[string]any{
		{"nodeSelector": map[string]any{"a": "b"}},
		{"nodeSelector": map[string]any{}},
		{"tolerations": []any{}},
		{"serviceAccountName": ""},
		{"affinity": nil},
		{"hostNetwork": true},
		{"initContainers": []any{map[string]any{"name": "i", "image": "x"}}, "nodeSelector": map[string]any{}},
		nil,
	}
	for _, keys := range pods {
		on, off := hcPod(true, keys, nil), hcPod(false, keys, nil)
		caps := RequiredCaps(Spec{PodTemplate: on})
		changed := KubernetesOnlyReason(off) != "" && KubernetesOnlyReason(on) == ""
		assert.Equal(t, changed, slices.Contains(caps, CapHostCompat), "%v", keys)
	}
}
