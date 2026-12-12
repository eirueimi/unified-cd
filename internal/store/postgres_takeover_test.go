package store

import (
	"context"
	"testing"
	"time"

	"github.com/eirueimi/unified-cd/internal/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// durableRun creates a job run claimed durably by a new agent agentID in the
// given takeover group (job name is unique per call) and returns the run ID.
func durableRun(t *testing.T, pg *Postgres, job, agentID, group string, detached bool) string {
	t.Helper()
	ctx := context.Background()
	_, err := pg.UpsertJob(ctx, job, "unified-cd/v1", []byte(`{}`), JobMeta{})
	require.NoError(t, err)
	spec := []byte(`{}`)
	if detached {
		spec = []byte(`{"detached":true}`)
	}
	run, err := pg.CreateRun(ctx, job, nil, spec, nil, nil, "", "", RunOrigin{})
	require.NoError(t, err)
	_, err = pg.TransitionPendingToQueued(ctx, 10)
	require.NoError(t, err)
	addDurableAgent(t, pg, agentID, group)
	var claimed *ClaimedRun
	if detached {
		claimed, err = pg.ClaimNextRunDetached(ctx, agentID, nil)
	} else {
		claimed, err = pg.ClaimNextRun(ctx, agentID, nil, nil)
	}
	require.NoError(t, err)
	require.NotNil(t, claimed)
	require.Equal(t, run.ID, claimed.ID)
	require.True(t, claimed.Durable)
	return run.ID
}

func addDurableAgent(t *testing.T, pg *Postgres, agentID, group string) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, pg.UpsertAgent(ctx, agentID, "h", "linux", "dev", nil, []string{"pod", "container", "durable"}, nil, nil))
	require.NoError(t, pg.SetAgentTakeoverGroup(ctx, agentID, group))
}

func TestMarkRunAwaitingTakeover_OnlyDurableRunning(t *testing.T) {
	pg := NewTestPostgres(t)
	ctx := context.Background()
	id := durableRun(t, pg, "j1", "k1", "G", false)

	durable, err := pg.MarkRunAwaitingTakeover(ctx, id)
	require.NoError(t, err)
	assert.True(t, durable)
	got, err := pg.GetRun(ctx, id)
	require.NoError(t, err)
	require.NotNil(t, got.TakeoverAfter)
	first := *got.TakeoverAfter

	time.Sleep(20 * time.Millisecond)
	durable, err = pg.MarkRunAwaitingTakeover(ctx, id)
	require.NoError(t, err)
	assert.True(t, durable)
	got, err = pg.GetRun(ctx, id)
	require.NoError(t, err)
	require.NotNil(t, got.TakeoverAfter)
	assert.True(t, first.Equal(*got.TakeoverAfter), "timestamp must not move")

	plain := newRunningRunNamed(t, pg, "plain", "h1")
	durable, err = pg.MarkRunAwaitingTakeover(ctx, plain)
	require.NoError(t, err)
	assert.False(t, durable)
}

// newRunningRunNamed is newRunningRun with a caller-chosen job and agent.
func newRunningRunNamed(t *testing.T, pg *Postgres, job, agentID string) string {
	t.Helper()
	ctx := context.Background()
	_, err := pg.UpsertJob(ctx, job, "unified-cd/v1", []byte(`{}`), JobMeta{})
	require.NoError(t, err)
	run, err := pg.CreateRun(ctx, job, nil, []byte(`{}`), nil, nil, "", "", RunOrigin{})
	require.NoError(t, err)
	_, err = pg.TransitionPendingToQueued(ctx, 10)
	require.NoError(t, err)
	require.NoError(t, pg.UpsertAgent(ctx, agentID, "h", "linux", "dev", nil, nil, nil, nil))
	claimed, err := pg.ClaimNextRun(ctx, agentID, nil, nil)
	require.NoError(t, err)
	require.NotNil(t, claimed)
	return run.ID
}

func TestListStuckRuns_SkipsAwaitingTakeover(t *testing.T) {
	pg := NewTestPostgres(t)
	ctx := context.Background()
	id := durableRun(t, pg, "j1", "k1", "G", false)
	_, err := pg.pool.Exec(ctx, `UPDATE agents SET last_seen_at = NOW() - interval '5 minutes' WHERE id = 'k1'`)
	require.NoError(t, err)
	_, err = pg.pool.Exec(ctx, `UPDATE runs SET claimed_at = NOW() - interval '5 minutes' WHERE id = $1`, id)
	require.NoError(t, err)

	stuck, err := pg.ListStuckRuns(ctx, time.Minute, time.Minute)
	require.NoError(t, err)
	require.Len(t, stuck, 1, "stale agent run is stuck before being marked")

	_, err = pg.MarkRunAwaitingTakeover(ctx, id)
	require.NoError(t, err)
	stuck, err = pg.ListStuckRuns(ctx, time.Minute, time.Minute)
	require.NoError(t, err)
	assert.Empty(t, stuck)
}

func TestTakeoverRun_SameGroupWinsOnce(t *testing.T) {
	pg := NewTestPostgres(t)
	ctx := context.Background()
	id := durableRun(t, pg, "j1", "k1", "G", false)
	addDurableAgent(t, pg, "k2", "G")
	addDurableAgent(t, pg, "k3", "G")
	before, err := pg.GetRun(ctx, id)
	require.NoError(t, err)
	_, err = pg.MarkRunAwaitingTakeover(ctx, id)
	require.NoError(t, err)

	var oks int
	var winner string
	for _, a := range []string{"k2", "k3"} {
		epoch, ok, err := pg.TakeoverRun(ctx, id, a, nil)
		require.NoError(t, err)
		if ok {
			oks++
			winner = a
			assert.Equal(t, 2, epoch)
		}
	}
	require.Equal(t, 1, oks)

	got, err := pg.GetRun(ctx, id)
	require.NoError(t, err)
	assert.Nil(t, got.TakeoverAfter)
	assert.Equal(t, 2, got.ClaimEpoch)
	var claimedBy string
	var claimedAt time.Time
	require.NoError(t, pg.pool.QueryRow(ctx, `SELECT claimed_by, claimed_at FROM runs WHERE id=$1`, id).Scan(&claimedBy, &claimedAt))
	assert.Equal(t, winner, claimedBy)
	var origAt time.Time
	require.NoError(t, pg.pool.QueryRow(ctx, `SELECT claimed_at FROM runs WHERE id=$1`, before.ID).Scan(&origAt))
	assert.True(t, origAt.Equal(claimedAt))
}

func TestTakeoverRun_ClaimedAtUnchanged(t *testing.T) {
	pg := NewTestPostgres(t)
	ctx := context.Background()
	id := durableRun(t, pg, "j1", "k1", "G", false)
	addDurableAgent(t, pg, "k2", "G")
	var before time.Time
	require.NoError(t, pg.pool.QueryRow(ctx, `SELECT claimed_at FROM runs WHERE id=$1`, id).Scan(&before))
	_, err := pg.MarkRunAwaitingTakeover(ctx, id)
	require.NoError(t, err)
	_, ok, err := pg.TakeoverRun(ctx, id, "k2", nil)
	require.NoError(t, err)
	require.True(t, ok)
	var after time.Time
	require.NoError(t, pg.pool.QueryRow(ctx, `SELECT claimed_at FROM runs WHERE id=$1`, id).Scan(&after))
	assert.True(t, before.Equal(after))
}

func TestTakeoverRun_OtherGroupRefused(t *testing.T) {
	pg := NewTestPostgres(t)
	ctx := context.Background()
	id := durableRun(t, pg, "j1", "k1", "G", false)
	addDurableAgent(t, pg, "h1", "H")
	_, err := pg.MarkRunAwaitingTakeover(ctx, id)
	require.NoError(t, err)
	_, ok, err := pg.TakeoverRun(ctx, id, "h1", nil)
	require.NoError(t, err)
	assert.False(t, ok)
}

func TestTakeoverRun_NotAwaitingRefused(t *testing.T) {
	pg := NewTestPostgres(t)
	ctx := context.Background()
	id := durableRun(t, pg, "j1", "k1", "G", false)
	addDurableAgent(t, pg, "k2", "G")
	_, ok, err := pg.TakeoverRun(ctx, id, "k2", nil)
	require.NoError(t, err)
	assert.False(t, ok)
}

func TestListOrphanedRuns_FiltersGroupAndKind(t *testing.T) {
	pg := NewTestPostgres(t)
	ctx := context.Background()
	a := durableRun(t, pg, "ja", "ka", "G", false)
	b := durableRun(t, pg, "jb", "kb", "G", true)
	c := durableRun(t, pg, "jc", "kc", "H", false)
	for _, id := range []string{a, b, c} {
		_, err := pg.MarkRunAwaitingTakeover(ctx, id)
		require.NoError(t, err)
	}
	addDurableAgent(t, pg, "kz", "G")

	refs, err := pg.ListOrphanedRuns(ctx, "kz", nil, false, 10)
	require.NoError(t, err)
	require.Len(t, refs, 1)
	assert.Equal(t, a, refs[0].ID)
	assert.False(t, refs[0].Detached)
	assert.False(t, refs[0].TakeoverAfter.IsZero())

	refs, err = pg.ListOrphanedRuns(ctx, "kz", nil, true, 10)
	require.NoError(t, err)
	require.Len(t, refs, 1)
	assert.Equal(t, b, refs[0].ID)
	assert.True(t, refs[0].Detached)
}

func TestListExpiredTakeovers(t *testing.T) {
	pg := NewTestPostgres(t)
	ctx := context.Background()
	old := durableRun(t, pg, "ja", "ka", "G", false)
	recent := durableRun(t, pg, "jb", "kb", "G", false)
	_, err := pg.pool.Exec(ctx, `UPDATE runs SET takeover_after = NOW() - interval '11 minutes' WHERE id = $1`, old)
	require.NoError(t, err)
	_, err = pg.pool.Exec(ctx, `UPDATE runs SET takeover_after = NOW() - interval '9 minutes' WHERE id = $1`, recent)
	require.NoError(t, err)

	ids, err := pg.ListExpiredTakeovers(ctx, 10*time.Minute)
	require.NoError(t, err)
	assert.Equal(t, []string{old}, ids)
}

// durableRunWith is durableRun for a run with the given agent selector and
// required capabilities, claimed by agentID with the given labels.
func durableRunWith(t *testing.T, pg *Postgres, job, agentID, group string, selector, caps, agentLabels []string) string {
	t.Helper()
	ctx := context.Background()
	_, err := pg.UpsertJob(ctx, job, "unified-cd/v1", []byte(`{}`), JobMeta{})
	require.NoError(t, err)
	run, err := pg.CreateRun(ctx, job, nil, []byte(`{}`), selector, caps, "", "", RunOrigin{})
	require.NoError(t, err)
	_, err = pg.TransitionPendingToQueued(ctx, 10)
	require.NoError(t, err)
	addDurableAgent(t, pg, agentID, group)
	claimed, err := pg.ClaimNextRun(ctx, agentID, agentLabels, nil)
	require.NoError(t, err)
	require.NotNil(t, claimed)
	require.Equal(t, run.ID, claimed.ID)
	require.True(t, claimed.Durable)
	return run.ID
}

// A takeover applies the claim's eligibility predicate: an agent of the same
// group whose authorized labels do not satisfy the run's selector, or that
// lacks a required capability, can neither list nor take the run over.
func TestTakeoverRun_AppliesClaimEligibility(t *testing.T) {
	pg := NewTestPostgres(t)
	ctx := context.Background()
	id := durableRunWith(t, pg, "j1", "k1", "G", []string{"env:prod"}, []string{"pod"}, []string{"env:prod"})
	_, err := pg.MarkRunAwaitingTakeover(ctx, id)
	require.NoError(t, err)

	addDurableAgent(t, pg, "wrong-labels", "G")
	refs, err := pg.ListOrphanedRuns(ctx, "wrong-labels", []string{"env:pr"}, false, 10)
	require.NoError(t, err)
	assert.Empty(t, refs, "an agent outside the run's labels must not see it")
	_, ok, err := pg.TakeoverRun(ctx, id, "wrong-labels", []string{"env:pr"})
	require.NoError(t, err)
	assert.False(t, ok, "an agent outside the run's labels must not take it over")

	require.NoError(t, pg.UpsertAgent(ctx, "no-pod", "h", "linux", "dev", nil, []string{"container", "durable"}, nil, nil))
	require.NoError(t, pg.SetAgentTakeoverGroup(ctx, "no-pod", "G"))
	refs, err = pg.ListOrphanedRuns(ctx, "no-pod", []string{"env:prod"}, false, 10)
	require.NoError(t, err)
	assert.Empty(t, refs, "an agent lacking a required capability must not see it")
	_, ok, err = pg.TakeoverRun(ctx, id, "no-pod", []string{"env:prod"})
	require.NoError(t, err)
	assert.False(t, ok, "an agent lacking a required capability must not take it over")

	addDurableAgent(t, pg, "good", "G")
	refs, err = pg.ListOrphanedRuns(ctx, "good", []string{"env:prod", "x"}, false, 10)
	require.NoError(t, err)
	require.Len(t, refs, 1)
	_, ok, err = pg.TakeoverRun(ctx, id, "good", []string{"env:prod", "x"})
	require.NoError(t, err)
	assert.True(t, ok)
}

// The run's own owner neither lists nor takes over its own run.
func TestTakeoverRun_SelfRefused(t *testing.T) {
	pg := NewTestPostgres(t)
	ctx := context.Background()
	id := durableRun(t, pg, "j1", "k1", "G", false)
	_, err := pg.MarkRunAwaitingTakeover(ctx, id)
	require.NoError(t, err)
	refs, err := pg.ListOrphanedRuns(ctx, "k1", nil, false, 10)
	require.NoError(t, err)
	assert.Empty(t, refs)
	_, ok, err := pg.TakeoverRun(ctx, id, "k1", nil)
	require.NoError(t, err)
	assert.False(t, ok)
	got, err := pg.GetRun(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, 1, got.ClaimEpoch)
	assert.NotNil(t, got.TakeoverAfter)
}

func TestFinishRunFenced(t *testing.T) {
	pg := NewTestPostgres(t)
	ctx := context.Background()
	id := durableRun(t, pg, "j1", "k1", "G", false)
	_, err := pg.pool.Exec(ctx, `UPDATE runs SET claim_epoch = 2 WHERE id = $1`, id)
	require.NoError(t, err)

	_, err = pg.FinishRunFenced(ctx, id, "k1", 1, api.RunFailed)
	assert.ErrorIs(t, err, ErrJournalEpoch, "a stale epoch is refused")
	_, err = pg.FinishRunFenced(ctx, id, "k2", 2, api.RunFailed)
	assert.ErrorIs(t, err, ErrJournalEpoch, "another agent is refused")
	got, err := pg.GetRun(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, api.RunRunning, got.Status)

	updated, err := pg.FinishRunFenced(ctx, id, "k1", 2, api.RunSucceeded)
	require.NoError(t, err)
	assert.True(t, updated)
	updated, err = pg.FinishRunFenced(ctx, id, "k1", 1, api.RunFailed)
	require.NoError(t, err)
	assert.False(t, updated, "an already-terminal run is the usual no-op")
}

func TestClearTakeoverForOwner(t *testing.T) {
	pg := NewTestPostgres(t)
	ctx := context.Background()
	id := durableRun(t, pg, "j1", "k1", "G", false)
	_, err := pg.MarkRunAwaitingTakeover(ctx, id)
	require.NoError(t, err)

	cleared, err := pg.ClearTakeoverForOwner(ctx, "k2", []string{id})
	require.NoError(t, err)
	assert.Empty(t, cleared, "only the owner clears")
	cleared, err = pg.ClearTakeoverForOwner(ctx, "k1", []string{id, "not-a-uuid"})
	require.NoError(t, err)
	assert.Equal(t, []string{id}, cleared)
	got, err := pg.GetRun(ctx, id)
	require.NoError(t, err)
	assert.Nil(t, got.TakeoverAfter)
}

// claim_epoch never goes back: every claim, takeover and requeue advances it,
// so a driver of an earlier claim of the same run, even by the same agent ID,
// never matches the current epoch again.
func TestClaimEpoch_Monotonic(t *testing.T) {
	pg := NewTestPostgres(t)
	ctx := context.Background()
	id := durableRun(t, pg, "j1", "k1", "G", false)
	epochOf := func() int {
		got, err := pg.GetRun(ctx, id)
		require.NoError(t, err)
		return got.ClaimEpoch
	}
	assert.Equal(t, 1, epochOf(), "a claim advances the epoch")

	addDurableAgent(t, pg, "k2", "G")
	_, err := pg.MarkRunAwaitingTakeover(ctx, id)
	require.NoError(t, err)
	epoch, ok, err := pg.TakeoverRun(ctx, id, "k2", nil)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, 2, epoch)

	requeued, err := pg.RequeueClaimedRun(ctx, id, "k2")
	require.NoError(t, err)
	require.True(t, requeued)
	assert.Equal(t, 3, epochOf(), "a requeue advances the epoch")

	claimed, err := pg.ClaimNextRun(ctx, "k1", nil, nil)
	require.NoError(t, err)
	require.NotNil(t, claimed)
	assert.Equal(t, 4, claimed.ClaimEpoch, "the claim returns the new epoch")
	assert.Equal(t, 4, epochOf())
}
