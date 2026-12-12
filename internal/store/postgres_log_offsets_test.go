package store

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/eirueimi/unified-cd/internal/api"
	"github.com/eirueimi/unified-cd/internal/dsl"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func keyed(runID, key string, end int64, line string) LogAppend {
	return LogAppend{RunID: runID, StepIndex: 0, Stream: "stdout", Timestamp: time.Now(), Line: line, StreamKey: key, EndOffset: end}
}

func countLogs(t *testing.T, pg *Postgres, runID string) int {
	t.Helper()
	var n int
	require.NoError(t, pg.pool.QueryRow(context.Background(), `SELECT count(*) FROM logs WHERE run_id=$1`, runID).Scan(&n))
	return n
}

func TestAppendLogs_OffsetDedupe(t *testing.T) {
	pg := NewTestPostgres(t)
	ctx := context.Background()
	id := newRunningRun(t, pg)

	seqs, err := pg.AppendLogs(ctx, []LogAppend{keyed(id, "k/stdout", 10, "a"), keyed(id, "k/stdout", 20, "b")})
	require.NoError(t, err)
	require.Len(t, seqs, 2)
	assert.Greater(t, seqs[0], int64(0))
	assert.Greater(t, seqs[1], seqs[0])

	seqs, err = pg.AppendLogs(ctx, []LogAppend{keyed(id, "k/stdout", 10, "a"), keyed(id, "k/stdout", 20, "b"), keyed(id, "k/stdout", 30, "c")})
	require.NoError(t, err)
	require.Len(t, seqs, 3)
	assert.Equal(t, LogSeqDuplicate, seqs[0])
	assert.Equal(t, LogSeqDuplicate, seqs[1])
	assert.Greater(t, seqs[2], int64(0))
	assert.Equal(t, 3, countLogs(t, pg, id))

	offs, err := pg.GetLogOffsets(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, int64(30), offs["k/stdout"])
}

func TestAppendLogs_OffsetPerKey(t *testing.T) {
	pg := NewTestPostgres(t)
	ctx := context.Background()
	id := newRunningRun(t, pg)
	_, err := pg.AppendLogs(ctx, []LogAppend{keyed(id, "k/stdout", 50, "a")})
	require.NoError(t, err)
	seqs, err := pg.AppendLogs(ctx, []LogAppend{keyed(id, "k/stderr", 5, "b"), keyed(id, "k/stdout", 40, "dup")})
	require.NoError(t, err)
	assert.Greater(t, seqs[0], int64(0))
	assert.Equal(t, LogSeqDuplicate, seqs[1])
	offs, err := pg.GetLogOffsets(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, map[string]int64{"k/stdout": 50, "k/stderr": 5}, offs)
}

func TestAppendLogs_NoStreamKeyUnchanged(t *testing.T) {
	pg := NewTestPostgres(t)
	ctx := context.Background()
	id := newRunningRun(t, pg)
	lines := []LogAppend{
		{RunID: id, Stream: "stdout", Timestamp: time.Now(), Line: "x"},
		{RunID: id, Stream: "stdout", Timestamp: time.Now(), Line: "y"},
	}
	for i := 0; i < 2; i++ {
		seqs, err := pg.AppendLogs(ctx, lines)
		require.NoError(t, err)
		for _, s := range seqs {
			assert.Greater(t, s, int64(0))
		}
	}
	assert.Equal(t, 4, countLogs(t, pg, id))
	offs, err := pg.GetLogOffsets(ctx, id)
	require.NoError(t, err)
	assert.Empty(t, offs)
}

func TestFinishRun_DeletesLogOffsets(t *testing.T) {
	pg := NewTestPostgres(t)
	ctx := context.Background()
	id := newRunningRun(t, pg)
	_, err := pg.AppendLogs(ctx, []LogAppend{keyed(id, "k/stdout", 10, "a")})
	require.NoError(t, err)
	updated, err := pg.FinishRun(ctx, id, api.RunSucceeded)
	require.NoError(t, err)
	require.True(t, updated)
	offs, err := pg.GetLogOffsets(ctx, id)
	require.NoError(t, err)
	assert.Empty(t, offs)
}

func TestGetSidecarLogSince_MaxPerIndex(t *testing.T) {
	pg := NewTestPostgres(t)
	ctx := context.Background()
	id := newRunningRun(t, pg)
	base := time.Now().UTC().Truncate(time.Millisecond)
	_, err := pg.AppendLogs(ctx, []LogAppend{
		{RunID: id, StepIndex: 0, Stream: "stdout", Timestamp: base.Add(time.Hour), Line: "step"},
		{RunID: id, StepIndex: dsl.SidecarLogIndexBase, Stream: "stdout", Timestamp: base, Line: "s0a"},
		{RunID: id, StepIndex: dsl.SidecarLogIndexBase, Stream: "stdout", Timestamp: base.Add(2 * time.Second), Line: "s0b"},
		{RunID: id, StepIndex: dsl.SidecarLogIndexBase + 1, Stream: "stdout", Timestamp: base.Add(time.Second), Line: "s1"},
	})
	require.NoError(t, err)
	got, err := pg.GetSidecarLogSince(ctx, id)
	require.NoError(t, err)
	require.Len(t, got, 2)
	assert.True(t, got[dsl.SidecarLogIndexBase].Equal(base.Add(2*time.Second)))
	assert.True(t, got[dsl.SidecarLogIndexBase+1].Equal(base.Add(time.Second)))
}

// TestAppendLogs_DuplicatesAreNotNotified: the NOTIFY that drives log SSE is
// published by the store. An all-duplicate keyed batch must not notify; a
// mixed batch notifies once, with the last kept (real) seq.
func TestAppendLogs_DuplicatesAreNotNotified(t *testing.T) {
	pg := NewTestPostgres(t)
	ctx := context.Background()
	id := newRunningRun(t, pg)

	lctx, cancel := context.WithCancel(ctx)
	global := make(chan string, 10)
	perRun := make(chan string, 10)
	done := make(chan struct{}, 2)
	go func() {
		_ = pg.ListenForNotify(lctx, LogAppendedChannel, func(p string) { global <- p })
		done <- struct{}{}
	}()
	go func() {
		_ = pg.ListenForNotify(lctx, "log_appended:"+id, func(p string) { perRun <- p })
		done <- struct{}{}
	}()
	defer func() { cancel(); <-done; <-done }()
	time.Sleep(500 * time.Millisecond) // let both LISTENs register

	// Control: a fresh line notifies, proving the listeners are live.
	_, err := pg.AppendLogs(ctx, []LogAppend{keyed(id, "k/stdout", 10, "a")})
	require.NoError(t, err)
	select {
	case p := <-global:
		assert.Equal(t, id, p)
	case <-time.After(5 * time.Second):
		t.Fatal("no global notification for a fresh line")
	}
	select {
	case <-perRun:
	case <-time.After(5 * time.Second):
		t.Fatal("no per-run notification for a fresh line")
	}

	// All duplicates: no notification on either channel.
	seqs, err := pg.AppendLogs(ctx, []LogAppend{keyed(id, "k/stdout", 10, "a")})
	require.NoError(t, err)
	require.Equal(t, []int64{LogSeqDuplicate}, seqs)
	select {
	case p := <-global:
		t.Fatalf("unexpected global notification %q for an all-duplicate batch", p)
	case p := <-perRun:
		t.Fatalf("unexpected per-run notification %q for an all-duplicate batch", p)
	case <-time.After(1 * time.Second):
	}

	// Mixed: exactly one notification per channel; the per-run payload is the
	// last kept seq, never LogSeqDuplicate.
	seqs, err = pg.AppendLogs(ctx, []LogAppend{keyed(id, "k/stdout", 10, "a"), keyed(id, "k/stdout", 20, "b")})
	require.NoError(t, err)
	require.Equal(t, LogSeqDuplicate, seqs[0])
	select {
	case p := <-global:
		assert.Equal(t, id, p)
	case <-time.After(5 * time.Second):
		t.Fatal("no global notification for a mixed batch")
	}
	select {
	case p := <-perRun:
		assert.Equal(t, fmt.Sprintf("%d", seqs[1]), p)
		assert.NotEqual(t, "-1", p)
	case <-time.After(5 * time.Second):
		t.Fatal("no per-run notification for a mixed batch")
	}
	select {
	case p := <-global:
		t.Fatalf("second global notification %q", p)
	case p := <-perRun:
		t.Fatalf("second per-run notification %q", p)
	case <-time.After(500 * time.Millisecond):
	}
}
