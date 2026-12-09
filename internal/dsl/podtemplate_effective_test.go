package dsl

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func resolvedFixture() *JobPodTemplate {
	return &JobPodTemplate{
		Name: "golang",
		Resolved: &ResolvedPodTemplate{
			Workspace: &WorkspaceConfig{MountPath: "/r"},
			Template: map[string]any{
				"containers": []any{
					map[string]any{"name": "job", "image": "golang"},
					map[string]any{"name": "db", "image": "postgres:15"},
				},
				"volumes": []any{
					map[string]any{"name": "cache", "emptyDir": map[string]any{}},
				},
			},
		},
		Override: &PodSpecPatch{
			Containers: []map[string]any{
				{"name": "db", "image": "x"},
				{"name": "cache", "image": "redis"},
			},
			Volumes: []map[string]any{
				{"name": "cache", "emptyDir": map[string]any{"medium": "Memory"}},
				{"name": "extra", "emptyDir": map[string]any{}},
			},
		},
	}
}

func containerNamesOf(t *testing.T, spec map[string]any, key string) []string {
	t.Helper()
	list, _ := spec[key].([]any)
	var names []string
	for _, raw := range list {
		m, ok := raw.(map[string]any)
		require.True(t, ok)
		names = append(names, m["name"].(string))
	}
	return names
}

func TestEffectivePodTemplate_MergesOverrideByName(t *testing.T) {
	eff := EffectivePodTemplate(resolvedFixture())
	require.NotNil(t, eff)
	assert.Equal(t, "golang", eff.Name)
	assert.Nil(t, eff.Override)
	assert.Nil(t, eff.Resolved)
	assert.Equal(t, []string{"job", "db", "cache"}, containerNamesOf(t, eff.Spec, "containers"))
	containers := eff.Spec["containers"].([]any)
	assert.Equal(t, "x", containers[1].(map[string]any)["image"])
	assert.Equal(t, []string{"cache", "extra"}, containerNamesOf(t, eff.Spec, "volumes"))
	vols := eff.Spec["volumes"].([]any)
	assert.Equal(t, map[string]any{"medium": "Memory"}, vols[0].(map[string]any)["emptyDir"])
}

func TestEffectivePodTemplate_WorkspaceJobWins(t *testing.T) {
	pt := resolvedFixture()
	pt.Workspace = &WorkspaceConfig{MountPath: "/w"}
	assert.Equal(t, "/w", EffectivePodTemplate(pt).Workspace.MountPath)

	pt.Workspace = nil
	assert.Equal(t, "/r", EffectivePodTemplate(pt).Workspace.MountPath)
}

func TestEffectivePodTemplate_CopiesReuseAndCleanWorkspace(t *testing.T) {
	pt := resolvedFixture()
	pt.Reuse = true
	pt.CleanWorkspace = true
	eff := EffectivePodTemplate(pt)
	assert.True(t, eff.Reuse)
	assert.True(t, eff.CleanWorkspace)
}

func TestEffectivePodTemplate_DoesNotMutateInput(t *testing.T) {
	pt := resolvedFixture()
	want := resolvedFixture()
	eff := EffectivePodTemplate(pt)
	// Mutate the result deeply; the input must not change.
	eff.Spec["containers"].([]any)[0].(map[string]any)["image"] = "mutated"
	eff.Spec["added"] = true
	assert.Equal(t, want, pt)
}

func TestEffectivePodTemplate_IgnoresResolvedWithoutName(t *testing.T) {
	pt := &JobPodTemplate{
		Spec:     map[string]any{"containers": []any{map[string]any{"name": "job", "image": "a"}}},
		Resolved: &ResolvedPodTemplate{Template: map[string]any{"containers": []any{}}},
	}
	eff := EffectivePodTemplate(pt)
	require.NotNil(t, eff)
	assert.Nil(t, eff.Resolved)
	assert.Equal(t, pt.Spec, eff.Spec)
	assert.NotNil(t, pt.Resolved, "input must not be mutated")
}

func TestEffectivePodTemplate_PassThrough(t *testing.T) {
	assert.Nil(t, EffectivePodTemplate(nil))
	pt := &JobPodTemplate{Name: "golang"}
	assert.Same(t, pt, EffectivePodTemplate(pt))
}

func TestCheckPodTemplateResolved(t *testing.T) {
	err := CheckPodTemplateResolved(&JobPodTemplate{Name: "golang"})
	assert.EqualError(t, err, "controller did not resolve podTemplate golang; upgrade the controller")
	assert.NoError(t, CheckPodTemplateResolved(nil))
	assert.NoError(t, CheckPodTemplateResolved(&JobPodTemplate{}))
	assert.NoError(t, CheckPodTemplateResolved(resolvedFixture()))
}

func TestSidecarContainerNames_NamedTemplateMergedOrder(t *testing.T) {
	assert.Equal(t, []string{"db", "cache"}, SidecarContainerNames(resolvedFixture()))
}

func TestExpandPodTemplateImages_ExpandsResolved(t *testing.T) {
	pt := &JobPodTemplate{
		Name: "golang",
		Resolved: &ResolvedPodTemplate{Template: map[string]any{
			"containers": []any{map[string]any{"name": "job", "image": "img:{{ .Params.v }}"}},
		}},
	}
	out, err := ExpandPodTemplateImages(pt, map[string]string{"v": "1"}, nil)
	require.NoError(t, err)
	got := out.Resolved.Template["containers"].([]any)[0].(map[string]any)["image"]
	assert.Equal(t, "img:1", got)
	orig := pt.Resolved.Template["containers"].([]any)[0].(map[string]any)["image"]
	assert.Equal(t, "img:{{ .Params.v }}", orig)
}

func TestExpandPodTemplateImages_ResolvedErrorNamesTemplate(t *testing.T) {
	pt := &JobPodTemplate{
		Name: "golang",
		Resolved: &ResolvedPodTemplate{Template: map[string]any{
			"containers": []any{map[string]any{"name": "job", "image": "img:{{ .Params.missing }}"}},
		}},
	}
	_, err := ExpandPodTemplateImages(pt, nil, nil)
	require.Error(t, err)
	assert.True(t, strings.HasPrefix(err.Error(), `podTemplate "golang" container "job"`), err.Error())
}

func TestJobValidate_NameAndSpecRejected(t *testing.T) {
	_, err := Parse(strings.NewReader(`apiVersion: unified-cd/v1
kind: Job
metadata:
  name: j
spec:
  podTemplate:
    name: golang
    spec:
      containers:
        - name: job
          image: golang
  steps:
    - run: echo hi
`))
	require.Error(t, err)
	assert.ErrorContains(t, err, "podTemplate.name and podTemplate.spec cannot both be set; use podTemplate.override to patch a named template")
}

func TestParse_ResolvedKeyRejected(t *testing.T) {
	_, err := Parse(strings.NewReader(`apiVersion: unified-cd/v1
kind: Job
metadata:
  name: j
spec:
  podTemplate:
    name: golang
    resolved:
      template: {}
  steps:
    - run: echo hi
`))
	require.Error(t, err)
}
