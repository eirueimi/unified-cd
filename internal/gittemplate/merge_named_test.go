package gittemplate

import (
	"testing"

	"github.com/eirueimi/unified-cd/internal/dsl"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func namedSpec(containers ...any) dsl.Spec {
	return dsl.Spec{PodTemplate: &dsl.JobPodTemplate{
		Name: "golang",
		Resolved: &dsl.ResolvedPodTemplate{
			Template: map[string]any{"containers": containers},
		},
	}}
}

func TestMergeContribution_NamedTemplateGoesToOverride(t *testing.T) {
	spec := namedSpec(map[string]any{"name": "build", "image": "golang:1"})
	err := mergeContribution(&spec, podContribution{containers: []map[string]any{{"name": "db", "image": "postgres:16"}}})
	require.NoError(t, err)
	require.NotNil(t, spec.PodTemplate.Override)
	require.Len(t, spec.PodTemplate.Override.Containers, 1)
	assert.Equal(t, "db", dsl.DefName(spec.PodTemplate.Override.Containers[0]))
	assert.Nil(t, spec.PodTemplate.Spec, "a named template's contributions must not land in Spec")
}

func TestMergeContribution_NamedTemplateConflictIsResolveError(t *testing.T) {
	spec := namedSpec(map[string]any{"name": "db", "image": "postgres:16"})
	err := mergeContribution(&spec, podContribution{containers: []map[string]any{{"name": "db", "image": "postgres:15"}}})
	require.Error(t, err)
	assert.True(t, IsResolveError(err))
	assert.Contains(t, err.Error(), `container "db" is defined differently`)
}

func TestMergeContribution_NamedTemplateIdenticalDedup(t *testing.T) {
	spec := namedSpec(map[string]any{"name": "db", "image": "postgres:16"})
	err := mergeContribution(&spec, podContribution{containers: []map[string]any{{"name": "db", "image": "postgres:16"}}})
	require.NoError(t, err)
	assert.True(t, spec.PodTemplate.Override == nil || len(spec.PodTemplate.Override.Containers) == 0)
}

func TestMergeContribution_NamedTemplateAgainstExistingOverride(t *testing.T) {
	spec := namedSpec()
	spec.PodTemplate.Override = &dsl.PodSpecPatch{Containers: []map[string]any{{"name": "db", "image": "postgres:16"}}}
	// identical to the caller's override: dedup
	require.NoError(t, mergeContribution(&spec, podContribution{containers: []map[string]any{{"name": "db", "image": "postgres:16"}}}))
	assert.Len(t, spec.PodTemplate.Override.Containers, 1)
	// different: conflict
	err := mergeContribution(&spec, podContribution{containers: []map[string]any{{"name": "db", "image": "postgres:15"}}})
	assert.True(t, IsResolveError(err))
	// volumes append to the override too
	require.NoError(t, mergeContribution(&spec, podContribution{volumes: []map[string]any{{"name": "cache"}}}))
	assert.Len(t, spec.PodTemplate.Override.Volumes, 1)
}
