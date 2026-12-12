package store

import (
	"testing"

	"github.com/eirueimi/unified-cd/internal/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// mustCreateRun creates a job named jobName (if not already present) and a Run
// for it, returning the new run's ID. Mirrors the UpsertJob+CreateRun pattern
// used throughout the other store tests.
func mustCreateRun(t *testing.T, p *Postgres, jobName string) string {
	t.Helper()
	ctx := t.Context()

	_, err := p.UpsertJob(ctx, jobName, "unified-cd/v1", []byte(`{}`), JobMeta{})
	require.NoError(t, err)

	run, err := p.CreateRun(ctx, jobName, nil, []byte(`{}`), nil, nil, "", "", RunOrigin{})
	require.NoError(t, err)
	return run.ID
}

func TestStepReport_ChildRunLink(t *testing.T) {
	if testing.Short() {
		t.Skip("requires postgres")
	}
	p := NewTestPostgres(t)
	ctx := t.Context()

	// a parent run whose step calls a child, and the child run itself
	parent := mustCreateRun(t, p, "parent-job")
	child := mustCreateRun(t, p, "child-job")

	// report the call step with the child link
	require.NoError(t, dropFirstTerminal(p.UpsertStepReport(ctx, parent, 0, 0, "call-child", "", "Succeeded", nil, nil, nil, child, "child-job")))

	// forward: parent's steps carry the child link
	steps, err := p.GetRunSteps(ctx, parent)
	require.NoError(t, err)
	require.Len(t, steps, 1)
	assert.Equal(t, child, steps[0].ChildRunID)
	assert.Equal(t, "child-job", steps[0].CallJobName)

	// reverse: the child resolves its caller
	cb, err := p.GetRunParent(ctx, child)
	require.NoError(t, err)
	require.NotNil(t, cb)
	assert.Equal(t, parent, cb.ParentRunID)
	assert.Equal(t, "parent-job", cb.ParentJobName)
	assert.Equal(t, "call-child", cb.StepName)

	// a run not created by a call has no parent
	cbNone, err := p.GetRunParent(ctx, parent)
	require.NoError(t, err)
	assert.Nil(t, cbNone)
}

func TestStepReport_ChildRunStatusIsAuthoritative(t *testing.T) {
	if testing.Short() {
		t.Skip("requires postgres")
	}
	p := NewTestPostgres(t)
	ctx := t.Context()

	parent := mustCreateRun(t, p, "status-parent-job")
	child := mustCreateRun(t, p, "status-child-job")

	require.NoError(t, dropFirstTerminal(p.UpsertStepReport(
		ctx, parent, 0, 0, "call-child", "", "Running",
		nil, nil, nil, child, "status-child-job",
	)))
	require.NoError(t, dropFirstTerminal(p.UpsertStepReport(
		ctx, parent, 1, 1, "plain-step", "", "Succeeded",
		nil, nil, nil, "", "",
	)))

	steps, err := p.GetRunSteps(ctx, parent)
	require.NoError(t, err)
	require.Len(t, steps, 2)
	assert.Equal(t, "Pending", steps[0].Status)
	assert.Equal(t, "Succeeded", steps[1].Status)

	require.NoError(t, p.MarkRunRunning(ctx, child))
	steps, err = p.GetRunSteps(ctx, parent)
	require.NoError(t, err)
	assert.Equal(t, "Running", steps[0].Status)

	require.NoError(t, p.MarkRunFinished(ctx, child, api.RunFailed))
	steps, err = p.GetRunSteps(ctx, parent)
	require.NoError(t, err)
	assert.Equal(t, "Failed", steps[0].Status)
}

func TestStepReport_MissingChildRunFallsBackToStoredStatus(t *testing.T) {
	if testing.Short() {
		t.Skip("requires postgres")
	}
	p := NewTestPostgres(t)
	ctx := t.Context()

	parent := mustCreateRun(t, p, "missing-child-status-parent-job")
	missingChildID := "00000000-0000-4000-8000-000000000001"
	require.NoError(t, dropFirstTerminal(p.UpsertStepReport(
		ctx, parent, 0, 0, "call-missing-child", "", "Running",
		nil, nil, nil, missingChildID, "missing-child-status-job",
	)))

	steps, err := p.GetRunSteps(ctx, parent)
	require.NoError(t, err)
	require.Len(t, steps, 1)
	assert.Equal(t, missingChildID, steps[0].ChildRunID)
	assert.Equal(t, "Running", steps[0].Status)
}

func TestCreateRun_ChildIdempotencyKeyUnique(t *testing.T) {
	if testing.Short() {
		t.Skip("requires postgres")
	}
	p := NewTestPostgres(t)
	ctx := t.Context()
	parent := mustCreateRun(t, p, "parent-job")
	_, err := p.UpsertJob(ctx, "child-job", "unified-cd/v1", []byte(`{}`), JobMeta{})
	require.NoError(t, err)

	origin := RunOrigin{Call: CallIdempotency{ParentRunID: parent, Key: "step-3"}}
	first, err := p.CreateRun(ctx, "child-job", nil, []byte(`{}`), nil, nil, "", "", origin)
	require.NoError(t, err)

	_, err = p.CreateRun(ctx, "child-job", nil, []byte(`{}`), nil, nil, "", "", origin)
	require.ErrorIs(t, err, ErrDuplicateChildRun)

	got, err := p.GetChildRunByIdempotencyKey(ctx, parent, "step-3")
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, first.ID, got.ID)

	none, err := p.GetChildRunByIdempotencyKey(ctx, parent, "other")
	require.NoError(t, err)
	assert.Nil(t, none)

	// Runs without a key are unaffected.
	_, err = p.CreateRun(ctx, "child-job", nil, []byte(`{}`), nil, nil, "", "", RunOrigin{})
	require.NoError(t, err)
	_, err = p.CreateRun(ctx, "child-job", nil, []byte(`{}`), nil, nil, "", "", RunOrigin{})
	require.NoError(t, err)
}
