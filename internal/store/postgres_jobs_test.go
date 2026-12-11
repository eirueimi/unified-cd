package store

import (
	"context"
	"testing"

	"github.com/eirueimi/unified-cd/internal/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPostgres_UpsertAndGetJob(t *testing.T) {
	pg := NewTestPostgres(t)
	ctx := context.Background()

	spec := []byte(`{"steps":[{"name":"s","run":"echo x"}]}`)
	job, err := pg.UpsertJob(ctx, "hello", "unified-cd/v1", spec, JobMeta{})
	require.NoError(t, err)
	assert.Equal(t, "hello", job.Name)
	assert.NotEmpty(t, job.ID)

	got, err := pg.GetJob(ctx, "hello")
	require.NoError(t, err)
	assert.Equal(t, "hello", got.Name)
	assert.JSONEq(t, string(spec), string(got.Spec))

	spec2 := []byte(`{"steps":[{"name":"s","run":"echo y"}]}`)
	_, err = pg.UpsertJob(ctx, "hello", "unified-cd/v1", spec2, JobMeta{})
	require.NoError(t, err)

	got2, err := pg.GetJob(ctx, "hello")
	require.NoError(t, err)
	assert.JSONEq(t, string(spec2), string(got2.Spec))
}

func TestPostgres_ListJobs(t *testing.T) {
	pg := NewTestPostgres(t)
	ctx := context.Background()

	_, _ = pg.UpsertJob(ctx, "a", "unified-cd/v1", []byte(`{}`), JobMeta{})
	_, _ = pg.UpsertJob(ctx, "b", "unified-cd/v1", []byte(`{}`), JobMeta{})

	jobs, err := pg.ListJobs(ctx)
	require.NoError(t, err)
	require.Len(t, jobs, 2)
}

func TestPostgres_LastRunsByJob(t *testing.T) {
	pg := NewTestPostgres(t)
	ctx := context.Background()

	for _, n := range []string{"a", "b", "c"} {
		_, err := pg.UpsertJob(ctx, n, "unified-cd/v1", []byte(`{}`), JobMeta{})
		require.NoError(t, err)
	}

	// Job b: one run, claimed and finished.
	bRun, err := pg.CreateRun(ctx, "b", nil, []byte(`{}`), nil, nil, "", "", RunOrigin{})
	require.NoError(t, err)
	_, err = pg.TransitionPendingToQueued(ctx, 10)
	require.NoError(t, err)
	claimed, err := pg.ClaimNextRun(ctx, "agent-1", nil, nil)
	require.NoError(t, err)
	require.NotNil(t, claimed)
	require.Equal(t, bRun.ID, claimed.ID)
	updated, err := pg.FinishRun(ctx, bRun.ID, api.RunSucceeded)
	require.NoError(t, err)
	require.True(t, updated)

	// Job a: two runs, the later one must win. Job c never runs.
	_, err = pg.CreateRun(ctx, "a", nil, []byte(`{}`), nil, nil, "", "", RunOrigin{})
	require.NoError(t, err)
	aNew, err := pg.CreateRun(ctx, "a", nil, []byte(`{}`), nil, nil, "", "", RunOrigin{})
	require.NoError(t, err)
	_, err = pg.TransitionPendingToQueued(ctx, 10)
	require.NoError(t, err)

	got, err := pg.LastRunsByJob(ctx)
	require.NoError(t, err)
	assert.Len(t, got, 2)
	assert.NotContains(t, got, "c")

	a := got["a"]
	assert.Equal(t, aNew.ID, a.ID)
	assert.Equal(t, api.RunQueued, a.Status)
	assert.False(t, a.CreatedAt.IsZero())
	assert.Nil(t, a.StartedAt)
	assert.Nil(t, a.FinishedAt)

	b := got["b"]
	assert.Equal(t, bRun.ID, b.ID)
	assert.Equal(t, api.RunSucceeded, b.Status)
	require.NotNil(t, b.StartedAt)
	require.NotNil(t, b.FinishedAt)
	assert.False(t, b.FinishedAt.Before(*b.StartedAt))
}
