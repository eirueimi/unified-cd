package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/eirueimi/unified-cd/internal/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newRunningRun creates a job and a run claimed by agent "a1" (a plain host
// agent), leaving the run Running.
func newRunningRun(t *testing.T, pg *Postgres) string {
	t.Helper()
	ctx := context.Background()
	_, err := pg.UpsertJob(ctx, "j", "unified-cd/v1", []byte(`{}`), JobMeta{})
	require.NoError(t, err)
	run, err := pg.CreateRun(ctx, "j", nil, []byte(`{}`), nil, nil, "", "", RunOrigin{})
	require.NoError(t, err)
	_, err = pg.TransitionPendingToQueued(ctx, 10)
	require.NoError(t, err)
	require.NoError(t, pg.UpsertAgent(ctx, "a1", "h", "linux", "dev", nil, nil, nil, nil))
	claimed, err := pg.ClaimNextRun(ctx, "a1", nil, nil)
	require.NoError(t, err)
	require.NotNil(t, claimed)
	require.Equal(t, run.ID, claimed.ID)
	return run.ID
}

func je(seq int64, key, kind, payload string) JournalEntry {
	return JournalEntry{Seq: seq, Key: key, Kind: kind, Payload: []byte(payload)}
}

func TestAppendRunJournal_SeqMustBeContiguous(t *testing.T) {
	pg := NewTestPostgres(t)
	ctx := context.Background()
	id := newRunningRun(t, pg)

	require.NoError(t, pg.AppendRunJournal(ctx, id, 1, []JournalEntry{je(0, "claim", "claim", `{}`)}))
	err := pg.AppendRunJournal(ctx, id, 1, []JournalEntry{je(2, "k2", "decision", `{}`)})
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrJournalSeq), "got %v", err)

	_, entries, err := pg.GetRunJournal(ctx, id)
	require.NoError(t, err)
	assert.Len(t, entries, 1)
}

func TestAppendRunJournal_FirstEntryMustBeSeqZero(t *testing.T) {
	pg := NewTestPostgres(t)
	ctx := context.Background()
	id := newRunningRun(t, pg)

	err := pg.AppendRunJournal(ctx, id, 1, []JournalEntry{je(1, "k", "decision", `{}`)})
	assert.True(t, errors.Is(err, ErrJournalSeq), "got %v", err)
}

func TestAppendRunJournal_SameKeySamePayloadIsIdempotent(t *testing.T) {
	pg := NewTestPostgres(t)
	ctx := context.Background()
	id := newRunningRun(t, pg)

	require.NoError(t, pg.AppendRunJournal(ctx, id, 1, []JournalEntry{je(0, "claim", "claim", `{}`)}))
	e := je(1, "k", "decision", `{"a":1}`)
	require.NoError(t, pg.AppendRunJournal(ctx, id, 1, []JournalEntry{e}))
	// jsonb equality ignores whitespace and key order.
	e.Payload = []byte(`{ "a": 1 }`)
	require.NoError(t, pg.AppendRunJournal(ctx, id, 1, []JournalEntry{e}))

	_, entries, err := pg.GetRunJournal(ctx, id)
	require.NoError(t, err)
	assert.Len(t, entries, 2)
}

func TestAppendRunJournal_SameKeyDifferentPayloadConflicts(t *testing.T) {
	pg := NewTestPostgres(t)
	ctx := context.Background()
	id := newRunningRun(t, pg)

	require.NoError(t, pg.AppendRunJournal(ctx, id, 1, []JournalEntry{je(0, "claim", "claim", `{}`)}))
	require.NoError(t, pg.AppendRunJournal(ctx, id, 1, []JournalEntry{je(1, "k", "decision", `{"a":1}`)}))
	err := pg.AppendRunJournal(ctx, id, 1, []JournalEntry{je(1, "k", "decision", `{"a":2}`)})
	assert.True(t, errors.Is(err, ErrJournalConflict), "got %v", err)
}

func TestAppendRunJournal_EpochMismatch(t *testing.T) {
	pg := NewTestPostgres(t)
	ctx := context.Background()
	id := newRunningRun(t, pg)

	err := pg.AppendRunJournal(ctx, id, 0, []JournalEntry{je(0, "claim", "claim", `{}`)})
	assert.True(t, errors.Is(err, ErrJournalEpoch), "got %v", err)
}

func TestAppendRunJournal_BatchIsAtomic(t *testing.T) {
	pg := NewTestPostgres(t)
	ctx := context.Background()
	id := newRunningRun(t, pg)

	require.NoError(t, pg.AppendRunJournal(ctx, id, 1, []JournalEntry{je(0, "claim", "claim", `{}`)}))
	err := pg.AppendRunJournal(ctx, id, 1, []JournalEntry{
		je(1, "k1", "decision", `{}`),
		je(3, "k3", "decision", `{}`),
	})
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrJournalSeq), "got %v", err)

	_, entries, err := pg.GetRunJournal(ctx, id)
	require.NoError(t, err)
	assert.Len(t, entries, 1, "a failing batch must add no rows")
}

func TestAppendRunJournal_BatchAppendsInOrder(t *testing.T) {
	pg := NewTestPostgres(t)
	ctx := context.Background()
	id := newRunningRun(t, pg)

	require.NoError(t, pg.AppendRunJournal(ctx, id, 1, []JournalEntry{
		je(0, "claim", "claim", `{"x":1}`),
		je(1, "k1", "decision", `{}`),
		je(2, "k2", "decision", `[1,2]`),
	}))
	epoch, entries, err := pg.GetRunJournal(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, 1, epoch)
	require.Len(t, entries, 3)
	assert.Equal(t, int64(2), entries[2].Seq)
	assert.Equal(t, "k2", entries[2].Key)
	assert.Equal(t, "decision", entries[2].Kind)
	assert.JSONEq(t, `[1,2]`, string(entries[2].Payload))
}

func TestAppendRunJournal_TerminalRunRejected(t *testing.T) {
	pg := NewTestPostgres(t)
	ctx := context.Background()
	id := newRunningRun(t, pg)

	_, err := pg.FinishRun(ctx, id, api.RunSucceeded)
	require.NoError(t, err)
	err = pg.AppendRunJournal(ctx, id, 1, []JournalEntry{je(0, "claim", "claim", `{}`)})
	assert.True(t, errors.Is(err, ErrRunFinalized), "got %v", err)
}

func TestGetRunJournal_UnknownRun(t *testing.T) {
	pg := NewTestPostgres(t)
	_, _, err := pg.GetRunJournal(context.Background(), "00000000-0000-0000-0000-000000000000")
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrRunNotFound), "got %v", err)
}

func TestFinishRun_DeletesJournal(t *testing.T) {
	pg := NewTestPostgres(t)
	ctx := context.Background()
	id := newRunningRun(t, pg)

	require.NoError(t, pg.AppendRunJournal(ctx, id, 1, []JournalEntry{je(0, "claim", "claim", `{}`), je(1, "k", "decision", `{}`)}))
	_, err := pg.AppendLogs(ctx, []LogAppend{{RunID: id, Stream: "stdout", Timestamp: time.Now(), Line: "x", StreamKey: "k/stdout", EndOffset: 5}})
	require.NoError(t, err)
	updated, err := pg.FinishRun(ctx, id, api.RunFailed)
	require.NoError(t, err)
	require.True(t, updated)

	_, entries, err := pg.GetRunJournal(ctx, id)
	require.NoError(t, err)
	assert.Empty(t, entries)
	offs, err := pg.GetLogOffsets(ctx, id)
	require.NoError(t, err)
	assert.Empty(t, offs)
}

func TestClaimNextRun_DurableOnlyWithCapabilityAndGroup(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name  string
		caps  []string
		group string
		want  bool
	}{
		{"capability and group", []string{"pod", "container", "durable"}, "k8s:c:ns:a", true},
		{"capability without group", []string{"pod", "container", "durable"}, "", false},
		{"group without capability", []string{"pod", "container"}, "k8s:c:ns:a", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pg := NewTestPostgres(t)
			_, err := pg.UpsertJob(ctx, "j", "unified-cd/v1", []byte(`{}`), JobMeta{})
			require.NoError(t, err)
			run, err := pg.CreateRun(ctx, "j", nil, []byte(`{}`), nil, nil, "", "", RunOrigin{})
			require.NoError(t, err)
			_, err = pg.TransitionPendingToQueued(ctx, 10)
			require.NoError(t, err)
			require.NoError(t, pg.UpsertAgent(ctx, "k1", "h", "linux", "dev", nil, tc.caps, nil, nil))
			require.NoError(t, pg.SetAgentTakeoverGroup(ctx, "k1", tc.group))

			claimed, err := pg.ClaimNextRun(ctx, "k1", nil, nil)
			require.NoError(t, err)
			require.NotNil(t, claimed)
			assert.Equal(t, tc.want, claimed.Durable)
			got, err := pg.GetRun(ctx, run.ID)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got.Durable)
			assert.Equal(t, 1, got.ClaimEpoch, "a claim advances the epoch")
			assert.Nil(t, got.TakeoverAfter)
		})
	}
}

func TestSetAgentTakeoverGroup_EmptyStoresNull(t *testing.T) {
	pg := NewTestPostgres(t)
	ctx := context.Background()
	require.NoError(t, pg.UpsertAgent(ctx, "k1", "h", "linux", "dev", nil, nil, nil, nil))

	read := func() *string {
		var g *string
		require.NoError(t, pg.pool.QueryRow(ctx, `SELECT takeover_group FROM agents WHERE id = 'k1'`).Scan(&g))
		return g
	}
	assert.Nil(t, read())
	require.NoError(t, pg.SetAgentTakeoverGroup(ctx, "k1", "k8s:c:ns:a"))
	if g := read(); assert.NotNil(t, g) {
		assert.Equal(t, "k8s:c:ns:a", *g)
	}
	require.NoError(t, pg.SetAgentTakeoverGroup(ctx, "k1", ""))
	assert.Nil(t, read())
	// An unknown agent is a no-op, not an error.
	require.NoError(t, pg.SetAgentTakeoverGroup(ctx, "nobody", "g"))
}

func TestRequeueClaimedRun_ResetsDurableState(t *testing.T) {
	pg := NewTestPostgres(t)
	ctx := context.Background()
	_, err := pg.UpsertJob(ctx, "j", "unified-cd/v1", []byte(`{}`), JobMeta{})
	require.NoError(t, err)
	run, err := pg.CreateRun(ctx, "j", nil, []byte(`{}`), nil, nil, "", "", RunOrigin{})
	require.NoError(t, err)
	_, err = pg.TransitionPendingToQueued(ctx, 10)
	require.NoError(t, err)
	require.NoError(t, pg.UpsertAgent(ctx, "k1", "h", "linux", "dev", nil, []string{"pod", "container", "durable"}, nil, nil))
	require.NoError(t, pg.SetAgentTakeoverGroup(ctx, "k1", "k8s:c:ns:a"))
	claimed, err := pg.ClaimNextRun(ctx, "k1", nil, nil)
	require.NoError(t, err)
	require.NotNil(t, claimed)
	require.True(t, claimed.Durable)

	require.NoError(t, pg.AppendRunJournal(ctx, run.ID, 1, []JournalEntry{je(0, "claim", "claim", `{}`), je(1, "k", "decision", `{}`)}))
	_, err = pg.pool.Exec(ctx, `UPDATE runs SET claim_epoch = 2, takeover_after = NOW() WHERE id = $1`, run.ID)
	require.NoError(t, err)

	requeued, err := pg.RequeueClaimedRun(ctx, run.ID, "k1")
	require.NoError(t, err)
	require.True(t, requeued)

	got, err := pg.GetRun(ctx, run.ID)
	require.NoError(t, err)
	assert.Equal(t, api.RunQueued, got.Status)
	assert.False(t, got.Durable)
	assert.Equal(t, 3, got.ClaimEpoch, "a requeue advances the epoch, never resets it")
	assert.Nil(t, got.TakeoverAfter)
	var group *string
	require.NoError(t, pg.pool.QueryRow(ctx, `SELECT takeover_group FROM runs WHERE id = $1`, run.ID).Scan(&group))
	assert.Nil(t, group)
	_, entries, err := pg.GetRunJournal(ctx, run.ID)
	require.NoError(t, err)
	assert.Empty(t, entries)
}

// A requeue undoes the claim completely: the keyed log offsets go with the
// journal, so a re-run of the same step (whose stream keys are the same) is
// not cut below the old offsets.
func TestRequeueClaimedRun_DeletesLogOffsets(t *testing.T) {
	pg := NewTestPostgres(t)
	ctx := context.Background()
	id := durableRun(t, pg, "j1", "k1", "G", false)
	require.NoError(t, pg.AppendRunJournal(ctx, id, 1, []JournalEntry{je(0, "claim", "claim", `{}`)}))
	_, err := pg.AppendLogs(ctx, []LogAppend{{RunID: id, StepIndex: 0, Stream: "stdout", Timestamp: time.Now(), Line: "x", StreamKey: "s/stdout", EndOffset: 9}})
	require.NoError(t, err)

	requeued, err := pg.RequeueClaimedRun(ctx, id, "k1")
	require.NoError(t, err)
	require.True(t, requeued)
	offs, err := pg.GetLogOffsets(ctx, id)
	require.NoError(t, err)
	assert.Empty(t, offs)
}

// Ruling T4c, enforced: once the journal records the run's pod as ready, steps
// may have produced output, so the run can no longer be requeued.
func TestRequeueClaimedRun_RefusedAfterPodReady(t *testing.T) {
	pg := NewTestPostgres(t)
	ctx := context.Background()
	id := durableRun(t, pg, "j1", "k1", "G", false)
	require.NoError(t, pg.AppendRunJournal(ctx, id, 1, []JournalEntry{
		je(0, "claim", "claim", `{}`), je(1, "run/pod-ready", "run", `{}`),
	}))
	requeued, err := pg.RequeueClaimedRun(ctx, id, "k1")
	assert.ErrorIs(t, err, ErrRequeueAfterPodReady)
	assert.False(t, requeued)
	got, err := pg.GetRun(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, api.RunRunning, got.Status)
	_, entries, err := pg.GetRunJournal(ctx, id)
	require.NoError(t, err)
	assert.Len(t, entries, 2, "a refused requeue changes nothing")
}

// A requeue undoes the claim completely: the Pods bound to the run go with it.
func TestRequeueClaimedRun_DeletesPodBindings(t *testing.T) {
	pg := NewTestPostgres(t)
	ctx := context.Background()
	id := durableRun(t, pg, "j1", "k1", "G", false)
	require.NoError(t, pg.AppendRunJournal(ctx, id, 1, []JournalEntry{je(0, "claim", "claim", `{}`)}))
	require.NoError(t, pg.ReplaceRunPodBindings(ctx, id, []RunPodBinding{{PodName: "p1", PodUID: "u1"}, {PodName: "p2", PodUID: "u2"}}))

	requeued, err := pg.RequeueClaimedRun(ctx, id, "k1")
	require.NoError(t, err)
	require.True(t, requeued)
	b, err := pg.ListRunPodBindings(ctx, id)
	require.NoError(t, err)
	assert.Empty(t, b)
}

// The durable-only requeue enforces durable inside its CAS; the plain one
// (the claim handler's undo) still requeues a non-durable run.
func TestRequeueClaimedDurableRun_RefusesNonDurable(t *testing.T) {
	pg := NewTestPostgres(t)
	ctx := context.Background()
	id := durableRun(t, pg, "j1", "k1", "G", false)
	_, err := pg.pool.Exec(ctx, `UPDATE runs SET durable = false WHERE id = $1`, id)
	require.NoError(t, err)

	requeued, err := pg.RequeueClaimedDurableRun(ctx, id, "k1")
	require.NoError(t, err)
	assert.False(t, requeued)
	got, err := pg.GetRun(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, api.RunRunning, got.Status)

	requeued, err = pg.RequeueClaimedRun(ctx, id, "k1")
	require.NoError(t, err)
	assert.True(t, requeued)
}
