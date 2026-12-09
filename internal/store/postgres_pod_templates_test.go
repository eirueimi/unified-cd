package store

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/eirueimi/unified-cd/internal/dsl"
)

func TestPodTemplateCRUD(t *testing.T) {
	pg := NewTestPostgres(t)
	ctx := context.Background()

	require.NoError(t, pg.UpsertPodTemplate(ctx, "zeta", []byte(`{"containers":[{"name":"z"}]}`)))
	require.NoError(t, pg.UpsertPodTemplate(ctx, "alpha", []byte(`{"containers":[{"name":"a"}]}`)))

	got, err := pg.ListPodTemplates(ctx)
	require.NoError(t, err)
	require.Len(t, got, 2)
	assert.Equal(t, "alpha", got[0].Name, "sorted by name")
	assert.Equal(t, "zeta", got[1].Name)
	first := got[0].UpdatedAt
	assert.False(t, first.IsZero())

	// Re-upserting replaces the spec and bumps UpdatedAt.
	require.NoError(t, pg.UpsertPodTemplate(ctx, "alpha", []byte(`{"containers":[{"name":"b"}]}`)))
	one, err := pg.GetPodTemplate(ctx, "alpha")
	require.NoError(t, err)
	require.NotNil(t, one)
	assert.JSONEq(t, `{"containers":[{"name":"b"}]}`, string(one.Spec))
	assert.True(t, one.UpdatedAt.After(first), "UpdatedAt must advance on re-upsert")
	got, err = pg.ListPodTemplates(ctx)
	require.NoError(t, err)
	require.Len(t, got, 2)

	absent, err := pg.GetPodTemplate(ctx, "nope")
	require.NoError(t, err)
	assert.Nil(t, absent)

	require.NoError(t, pg.DeletePodTemplate(ctx, "alpha"))
	require.NoError(t, pg.DeletePodTemplate(ctx, "alpha"), "deleting an absent template is not an error")
	got, err = pg.ListPodTemplates(ctx)
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, "zeta", got[0].Name)
}

func TestCountJobsUsingPodTemplate(t *testing.T) {
	pg := NewTestPostgres(t)
	ctx := context.Background()

	mk := func(s dsl.Spec) string {
		b, err := json.Marshal(s)
		require.NoError(t, err)
		return string(b)
	}
	for name, spec := range map[string]string{
		"j1": mk(dsl.Spec{PodTemplate: &dsl.JobPodTemplate{Name: "golang"}}),
		"j2": mk(dsl.Spec{PodTemplate: &dsl.JobPodTemplate{Name: "golang", Reuse: true}}),
		"j3": mk(dsl.Spec{PodTemplate: &dsl.JobPodTemplate{Name: "other"}}),
		"j4": mk(dsl.Spec{PodTemplate: &dsl.JobPodTemplate{Spec: map[string]any{"containers": []any{}}}}), // inline
		"j5": mk(dsl.Spec{}),
	} {
		_, err := pg.pool.Exec(ctx, `INSERT INTO jobs(name, api_version, spec) VALUES ($1, 'v1', $2)`, name, spec)
		require.NoError(t, err)
	}

	n, err := pg.CountJobsUsingPodTemplate(ctx, "golang")
	require.NoError(t, err)
	assert.Equal(t, 2, n)
	n, err = pg.CountJobsUsingPodTemplate(ctx, "missing")
	require.NoError(t, err)
	assert.Equal(t, 0, n)
}
