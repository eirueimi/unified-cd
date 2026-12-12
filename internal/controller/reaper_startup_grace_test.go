package controller

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eirueimi/unified-cd/internal/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Each reaper sweep takes the advisory lock first, so counting acquisitions
// counts sweeps.
type sweepCountingStuckStore struct {
	fakeReaperStore
	sweeps atomic.Int64
}

func (s *sweepCountingStuckStore) AcquireAdvisoryLock(ctx context.Context, key int64) (func(), error) {
	s.sweeps.Add(1)
	return s.fakeReaperStore.AcquireAdvisoryLock(ctx, key)
}

type sweepCountingQueuedStore struct {
	fakeQueuedReaperStore
	sweeps atomic.Int64
}

func (s *sweepCountingQueuedStore) AcquireAdvisoryLock(ctx context.Context, key int64) (func(), error) {
	s.sweeps.Add(1)
	return s.fakeQueuedReaperStore.AcquireAdvisoryLock(ctx, key)
}

// reaperCase abstracts the two reapers: start launches the reaper with the given
// staleAfter (interval is tiny so sweeps are only gated by the startup grace).
type reaperCase struct {
	name   string
	sweeps func() int64
	start  func(ctx context.Context, staleAfter time.Duration, done chan<- struct{})
}

func reaperCases() []reaperCase {
	stuck := &sweepCountingStuckStore{fakeReaperStore: fakeReaperStore{lockAcquired: true}}
	queued := &sweepCountingQueuedStore{fakeQueuedReaperStore: fakeQueuedReaperStore{refs: []store.QueuedRunRef{}}}
	return []reaperCase{
		{"stuck-run", stuck.sweeps.Load, func(ctx context.Context, staleAfter time.Duration, done chan<- struct{}) {
			RunStuckRunReaper(ctx, stuck, 10*time.Millisecond, staleAfter, time.Second, time.Minute)
			close(done)
		}},
		{"queued-run", queued.sweeps.Load, func(ctx context.Context, staleAfter time.Duration, done chan<- struct{}) {
			RunQueuedRunReaper(ctx, queued, 10*time.Millisecond, time.Second, staleAfter)
			close(done)
		}},
	}
}

// After a full controller outage the agents' last_seen_at values are frozen; the
// reaper must not judge liveness until agents had a full staleAfter window to
// reach the restarted controller.
func TestReapers_NoSweepBeforeStaleAfterThenSweep(t *testing.T) {
	for _, c := range reaperCases() {
		t.Run(c.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan struct{})
			const staleAfter = 600 * time.Millisecond
			start := time.Now()
			go c.start(ctx, staleAfter, done)

			time.Sleep(staleAfter / 2) // Many intervals elapse; none may sweep.
			assert.Zero(t, c.sweeps(), "swept before staleAfter elapsed")

			require.Eventually(t, func() bool { return c.sweeps() > 0 }, 5*time.Second, 10*time.Millisecond)
			assert.GreaterOrEqual(t, time.Since(start), staleAfter, "first sweep earlier than staleAfter")

			// Sweeping continues at interval afterwards.
			require.Eventually(t, func() bool { return c.sweeps() >= 3 }, 5*time.Second, 10*time.Millisecond)
		})
	}
}

func TestReapers_CancelDuringStartupWaitReturnsPromptly(t *testing.T) {
	for _, c := range reaperCases() {
		t.Run(c.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go c.start(ctx, time.Hour, done)
			time.Sleep(50 * time.Millisecond)
			cancel()
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("reaper did not return after ctx cancel during the startup wait")
			}
			assert.Zero(t, c.sweeps())
		})
	}
}
