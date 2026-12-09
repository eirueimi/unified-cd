package dsl

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// named builds a named pod template whose snapshot holds tmpl.
func named(name string, tmpl map[string]any) *JobPodTemplate {
	return &JobPodTemplate{Name: name, Resolved: &ResolvedPodTemplate{Template: tmpl}}
}

func TestKubernetesOnlyReason_Table(t *testing.T) {
	cacheVol := map[string]any{"name": "cache", "emptyDir": map[string]any{}}
	mountCache := map[string]any{"name": "cache", "mountPath": "/cache"}
	jobWith := func(extra map[string]any) map[string]any {
		c := map[string]any{"name": "job", "image": "x"}
		for k, v := range extra {
			c[k] = v
		}
		return c
	}
	withVol := func(v map[string]any, c map[string]any) map[string]any {
		return map[string]any{"volumes": []any{v}, "containers": []any{c}}
	}

	cases := []struct {
		name string
		pt   *JobPodTemplate
		want string
	}{
		{"nil", nil, ""},
		{"named serviceAccountName", named("deploy", map[string]any{"serviceAccountName": "ci-deployer"}),
			`podTemplate "deploy" sets serviceAccountName`},
		{"inline nodeSelector", &JobPodTemplate{Spec: map[string]any{"nodeSelector": map[string]any{"disk": "ssd"}}},
			`podTemplate.spec sets nodeSelector`},
		{"pod securityContext pinned", named("deploy", map[string]any{"securityContext": map[string]any{"sysctls": []any{}}}),
			`podTemplate "deploy" sets securityContext`},
		{"pod-level keys are reported in sorted order",
			named("deploy", map[string]any{"tolerations": []any{}, "affinity": map[string]any{}}),
			`podTemplate "deploy" sets affinity`},
		{"emptyDir mounted by a job container is portable",
			named("deploy", withVol(cacheVol, jobWith(map[string]any{"volumeMounts": []any{mountCache}}))), ""},
		{"emptyDir mounted readOnly is portable",
			named("deploy", withVol(cacheVol, jobWith(map[string]any{"volumeMounts": []any{
				map[string]any{"name": "cache", "mountPath": "/cache", "readOnly": true}}}))), ""},
		{"emptyDir sizeLimit",
			named("deploy", withVol(map[string]any{"name": "cache", "emptyDir": map[string]any{"sizeLimit": "1Gi"}}, jobWith(nil))),
			`podTemplate "deploy" sets volumes[cache].emptyDir.sizeLimit`},
		{"emptyDir medium",
			named("deploy", withVol(map[string]any{"name": "cache", "emptyDir": map[string]any{"medium": "Memory"}}, jobWith(nil))),
			`podTemplate "deploy" sets volumes[cache].emptyDir.medium`},
		{"hostPath volume",
			named("deploy", withVol(map[string]any{"name": "cache", "hostPath": map[string]any{"path": "/x"}}, jobWith(nil))),
			`podTemplate "deploy" sets volumes[cache].hostPath`},
		{"override container with ports",
			&JobPodTemplate{Name: "deploy", Resolved: &ResolvedPodTemplate{Template: map[string]any{
				"containers": []any{jobWith(nil)}}},
				Override: &PodSpecPatch{Containers: []map[string]any{{"name": "db", "image": "pg", "ports": []any{}}}}},
			`podTemplate.override sets containers[db].ports`},
		{"snapshot container with ports",
			named("deploy", map[string]any{"containers": []any{map[string]any{"name": "db", "image": "pg", "ports": []any{}}}}),
			`podTemplate "deploy" sets containers[db].ports`},
		{"override volume hostPath",
			&JobPodTemplate{Name: "deploy", Resolved: &ResolvedPodTemplate{Template: map[string]any{}},
				Override: &PodSpecPatch{Volumes: []map[string]any{{"name": "h", "hostPath": map[string]any{}}}}},
			`podTemplate.override sets volumes[h].hostPath`},
		{"mount with subPath",
			named("deploy", withVol(cacheVol, jobWith(map[string]any{"volumeMounts": []any{
				map[string]any{"name": "cache", "mountPath": "/cache", "subPath": "a"}}}))),
			`podTemplate "deploy" sets containers[job].volumeMounts[cache]`},
		{"mount of an undeclared volume",
			named("deploy", map[string]any{"containers": []any{jobWith(map[string]any{"volumeMounts": []any{mountCache}})}}),
			`podTemplate "deploy" sets containers[job].volumeMounts[cache]`},
		{"mount of a non-emptyDir volume",
			named("deploy", withVol(map[string]any{"name": "cache", "secret": map[string]any{}},
				jobWith(map[string]any{"volumeMounts": []any{mountCache}}))),
			`podTemplate "deploy" sets volumes[cache].secret`},
		{"mount at a protected path",
			named("deploy", withVol(cacheVol, jobWith(map[string]any{"volumeMounts": []any{
				map[string]any{"name": "cache", "mountPath": "/etc"}}}))),
			`podTemplate "deploy" sets containers[job].volumeMounts[cache]`},
		{"workspaceSizeLimit",
			&JobPodTemplate{Name: "deploy", Resolved: &ResolvedPodTemplate{WorkspaceSizeLimit: "40Gi",
				Template: map[string]any{"serviceAccountName": "x"}}},
			`podTemplate "deploy" sets workspaceSizeLimit`},
		{"resources.requests",
			named("deploy", map[string]any{"containers": []any{jobWith(map[string]any{
				"resources": map[string]any{"requests": map[string]any{"cpu": "1"}}})}}),
			`podTemplate "deploy" sets containers[job].resources.requests`},
		{"env valueFrom",
			named("deploy", map[string]any{"containers": []any{jobWith(map[string]any{
				"env": []any{map[string]any{"name": "FOO", "valueFrom": map[string]any{}}}})}}),
			`podTemplate "deploy" sets containers[job].env[FOO].valueFrom`},
		{"container securityContext",
			named("deploy", map[string]any{"containers": []any{jobWith(map[string]any{
				"securityContext": map[string]any{"privileged": true}})}}),
			`podTemplate "deploy" sets containers[job].securityContext`},
		{"container fields are reported in sorted order",
			named("deploy", map[string]any{"containers": []any{jobWith(map[string]any{
				"ports": []any{}, "envFrom": []any{}})}}),
			`podTemplate "deploy" sets containers[job].envFrom`},
		{"override without a name",
			&JobPodTemplate{Override: &PodSpecPatch{Containers: []map[string]any{{"name": "x", "image": "y"}}}},
			`podTemplate.override is set without podTemplate.name`},
		{"volumes that is not a list", named("deploy", map[string]any{"volumes": "x"}),
			`podTemplate "deploy" sets volumes`},
		{"volume entry that is not a map", named("deploy", map[string]any{"volumes": []any{"x"}}),
			`podTemplate "deploy" sets volumes[0]`},
		{"nameless emptyDir volume", named("deploy", map[string]any{"volumes": []any{map[string]any{"emptyDir": map[string]any{}}}}),
			`podTemplate "deploy" sets volumes[0].name`},
		{"volumeMounts that is not a list",
			named("deploy", map[string]any{"containers": []any{jobWith(map[string]any{"volumeMounts": "x"})}}),
			`podTemplate "deploy" sets containers[job].volumeMounts`},
		{"nameless mount of a nameless emptyDir",
			named("deploy", map[string]any{
				"volumes":    []any{map[string]any{"emptyDir": map[string]any{}}},
				"containers": []any{jobWith(map[string]any{"volumeMounts": []any{map[string]any{"mountPath": "/c"}}})}}),
			`podTemplate "deploy" sets volumes[0].name`},
		{"a name without a snapshot is an empty base", &JobPodTemplate{Name: "deploy"}, ""},
		{"containers as a map is malformed",
			named("deploy", map[string]any{"containers": map[string]any{}}),
			`podTemplate "deploy" sets containers`},
		{"containers entry that is not a map is malformed",
			named("deploy", map[string]any{"containers": []any{"job"}}),
			`podTemplate "deploy" sets containers[0]`},
		{"inline containers as a string is malformed",
			&JobPodTemplate{Spec: map[string]any{"containers": "job"}},
			`podTemplate.spec sets containers`},
		{"null containers is unset", named("deploy", map[string]any{"containers": nil}), ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, KubernetesOnlyReason(tc.pt))
			assert.Equal(t, tc.want != "", PodTemplateNeedsKubernetes(tc.pt))
		})
	}
}

func TestKubernetesOnlyReason_OverrideReplacesK8sOnlyContainer(t *testing.T) {
	pt := &JobPodTemplate{
		Name: "deploy",
		Resolved: &ResolvedPodTemplate{Template: map[string]any{"containers": []any{
			map[string]any{"name": "db", "image": "pg", "ports": []any{}},
		}}},
		Override: &PodSpecPatch{Containers: []map[string]any{{"name": "db", "image": "pg:16"}}},
	}
	assert.Equal(t, "", KubernetesOnlyReason(pt))
}

func TestRequiredCaps_Named(t *testing.T) {
	plain := map[string]any{"containers": []any{map[string]any{"name": "job", "image": "x"}}}
	secCtx := map[string]any{"containers": []any{map[string]any{"name": "job", "image": "x",
		"securityContext": map[string]any{"runAsUser": 1000}}}}
	k8s := map[string]any{"serviceAccountName": "ci"}

	assert.Equal(t, []string{"container", "podtemplate"}, RequiredCaps(Spec{PodTemplate: named("t", plain)}))
	assert.Equal(t, []string{"container", "securitycontext", "podtemplate"}, RequiredCaps(Spec{PodTemplate: named("t", secCtx)}))
	assert.Equal(t, []string{"pod", "podtemplate"}, RequiredCaps(Spec{PodTemplate: named("t", k8s)}))
	assert.Equal(t, []string{"pod"}, RequiredCaps(Spec{PodTemplate: &JobPodTemplate{Spec: k8s}}))
	assert.Equal(t, []string{"container", "podtemplate"}, RequiredCaps(Spec{PodTemplate: &JobPodTemplate{Name: "t"}}))
	assert.Equal(t, []string{"native"}, RequiredCaps(Spec{Native: true, PodTemplate: named("t", plain)}))

	// Inline emptyDir plus mounts is now portable (behaviour change).
	inline := &JobPodTemplate{Spec: map[string]any{
		"volumes": []any{map[string]any{"name": "cache", "emptyDir": map[string]any{}}},
		"containers": []any{map[string]any{"name": "job", "image": "x", "volumeMounts": []any{
			map[string]any{"name": "cache", "mountPath": "/cache"}}}},
	}}
	// It also requires podtemplate: a pre-podtemplate host agent drops pod
	// volumes and container volumeMounts, so it must never claim such a run.
	assert.Equal(t, []string{"container", "podtemplate"}, RequiredCaps(Spec{PodTemplate: inline}))

	// Volumes without any mount still need the new schema; a pod without
	// volumes or mounts needs only container.
	volOnly := &JobPodTemplate{Spec: map[string]any{
		"volumes":    []any{map[string]any{"name": "cache", "emptyDir": map[string]any{}}},
		"containers": []any{map[string]any{"name": "job", "image": "x"}},
	}}
	assert.Equal(t, []string{"container", "podtemplate"}, RequiredCaps(Spec{PodTemplate: volOnly}))
	noVols := &JobPodTemplate{Spec: map[string]any{
		"containers": []any{map[string]any{"name": "job", "image": "x"}}}}
	assert.Equal(t, []string{"container"}, RequiredCaps(Spec{PodTemplate: noVols}))
	// With a securityContext the capabilities stack in a stable order.
	inlineSC := &JobPodTemplate{Spec: map[string]any{
		"volumes": []any{map[string]any{"name": "cache", "emptyDir": map[string]any{}}},
		"containers": []any{map[string]any{"name": "job", "image": "x",
			"securityContext": map[string]any{"runAsUser": 1000}}},
	}}
	assert.Equal(t, []string{"container", "securitycontext", "podtemplate"}, RequiredCaps(Spec{PodTemplate: inlineSC}))
	// A pod that routes to a Kubernetes agent does not need the extra cap.
	inlineK8s := &JobPodTemplate{Spec: map[string]any{
		"serviceAccountName": "ci",
		"volumes":            []any{map[string]any{"name": "cache", "emptyDir": map[string]any{}}},
	}}
	assert.Equal(t, []string{"pod"}, RequiredCaps(Spec{PodTemplate: inlineK8s}))

	// An override's securityContext counts even before the template resolves.
	unresolved := &JobPodTemplate{Name: "t", Override: &PodSpecPatch{Containers: []map[string]any{
		{"name": "job", "image": "x", "securityContext": map[string]any{"runAsUser": 1000}}}}}
	assert.Equal(t, []string{"container", "securitycontext", "podtemplate"}, RequiredCaps(Spec{PodTemplate: unresolved}))
}

func TestValidCapability_PodTemplate(t *testing.T) {
	assert.True(t, ValidCapability("podtemplate"))
	assert.Equal(t, "podtemplate", CapPodTemplate)
	assert.ElementsMatch(t, []string{"container", "podtemplate"}, NormalizeCapabilities([]string{"container", "podtemplate"}))
}

func TestValidateContainerReferences_UsesResolved(t *testing.T) {
	pt := &JobPodTemplate{
		Name: "t",
		Resolved: &ResolvedPodTemplate{Template: map[string]any{"containers": []any{
			map[string]any{"name": "db", "image": "pg"},
		}}},
		Override: &PodSpecPatch{Containers: []map[string]any{{"name": "cache", "image": "redis"}}},
	}
	ok := Spec{PodTemplate: pt, Steps: []StepEntry{
		{Name: "s", Container: "db", Run: "e"},
		{Name: "c", Container: "cache", Run: "e"},
	}}
	assert.NoError(t, ValidateContainerReferences(ok))

	bad := Spec{PodTemplate: pt, Steps: []StepEntry{{Name: "s", Container: "nope", Run: "e"}}}
	assert.EqualError(t, ValidateContainerReferences(bad),
		`step "s" references container "nope", which is not defined in the job's podTemplate`)

	// Unresolved: the override containers still count.
	unresolved := Spec{PodTemplate: &JobPodTemplate{Name: "t", Override: pt.Override},
		Steps: []StepEntry{{Name: "c", Container: "cache", Run: "e"}}}
	assert.NoError(t, ValidateContainerReferences(unresolved))
}
