package controller

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/eirueimi/unified-cd/internal/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// sweepLog records the time of every sweep. Each reaper sweep takes the
// advisory lock first, so one lock acquisition is one sweep.
type sweepLog struct {
	mu    sync.Mutex
	times []time.Time
}

func (l *sweepLog) record() {
	l.mu.Lock()
	l.times = append(l.times, time.Now())
	l.mu.Unlock()
}

func (l *sweepLog) snapshot() []time.Time {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]time.Time(nil), l.times...)
}

type sweepCountingStuckStore struct {
	fakeReaperStore
	log sweepLog
}

func (s *sweepCountingStuckStore) AcquireAdvisoryLock(ctx context.Context, key int64) (func(), error) {
	s.log.record()
	return s.fakeReaperStore.AcquireAdvisoryLock(ctx, key)
}

type sweepCountingQueuedStore struct {
	fakeQueuedReaperStore
	log sweepLog
}

func (s *sweepCountingQueuedStore) AcquireAdvisoryLock(ctx context.Context, key int64) (func(), error) {
	s.log.record()
	return s.fakeQueuedReaperStore.AcquireAdvisoryLock(ctx, key)
}

// reaperCase starts one reaper (fresh store per call) and exposes its sweep log.
type reaperCase struct {
	name string
	// run blocks until the reaper returns.
	run func(ctx context.Context, interval, staleAfter time.Duration) *sweepLog
}

func reaperCases() []reaperCase {
	return []reaperCase{
		{"stuck-run", func(ctx context.Context, interval, staleAfter time.Duration) *sweepLog {
			st := &sweepCountingStuckStore{fakeReaperStore: fakeReaperStore{lockAcquired: true}}
			startedLogs <- &st.log
			RunStuckRunReaper(ctx, st, interval, staleAfter, time.Second, time.Minute)
			return &st.log
		}},
		{"queued-run", func(ctx context.Context, interval, staleAfter time.Duration) *sweepLog {
			st := &sweepCountingQueuedStore{fakeQueuedReaperStore: fakeQueuedReaperStore{refs: []store.QueuedRunRef{}}}
			startedLogs <- &st.log
			RunQueuedRunReaper(ctx, st, interval, time.Second, staleAfter)
			return &st.log
		}},
	}
}

// startedLogs hands the running reaper's sweep log to the test goroutine as soon
// as the store exists. Tests in this file are not parallel, so one channel is safe.
var startedLogs = make(chan *sweepLog, 1)

// launch runs the reaper in a goroutine and returns its log, the instant just
// before the goroutine started (so any sweep earlier than start+staleAfter is
// provably early), and a channel closed when the reaper returns.
func launch(ctx context.Context, c reaperCase, interval, staleAfter time.Duration) (log *sweepLog, start time.Time, done chan struct{}) {
	done = make(chan struct{})
	start = time.Now()
	go func() {
		defer close(done)
		c.run(ctx, interval, staleAfter)
	}()
	return <-startedLogs, start, done
}

// After a full controller outage the agents' last_seen_at values are frozen; the
// reaper must not judge liveness until agents had a full staleAfter window to
// reach the restarted controller. The first sweep then happens right after that
// wait (not one interval later), and sweeping continues at interval.
func TestReapers_FirstSweepAtStaleAfterThenEveryInterval(t *testing.T) {
	// A long interval separates "first sweep right after the wait" from "one
	// interval later" by a margin no scheduler stall will close.
	const staleAfter = 300 * time.Millisecond
	const interval = 3 * time.Second
	for _, c := range reaperCases() {
		t.Run(c.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			log, start, _ := launch(ctx, c, interval, staleAfter)

			require.Eventually(t, func() bool { return len(log.snapshot()) >= 2 }, 15*time.Second, 10*time.Millisecond)
			ts := log.snapshot()
			assert.GreaterOrEqual(t, ts[0].Sub(start), staleAfter, "first sweep earlier than staleAfter")
			assert.Less(t, ts[0].Sub(start), staleAfter+interval, "first sweep should follow the wait immediately, not one interval later")
			assert.GreaterOrEqual(t, ts[1].Sub(start), staleAfter+interval, "second sweep earlier than one interval after the first")
		})
	}
}

func TestReapers_NonPositiveStaleAfterSweepsWithoutWaiting(t *testing.T) {
	for _, c := range reaperCases() {
		t.Run(c.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			log, start, _ := launch(ctx, c, time.Hour, 0)
			require.Eventually(t, func() bool { return len(log.snapshot()) >= 1 }, 5*time.Second, 5*time.Millisecond)
			assert.Less(t, log.snapshot()[0].Sub(start), 4*time.Second)
		})
	}
}

func TestReapers_CancelDuringStartupWaitReturnsPromptly(t *testing.T) {
	for _, c := range reaperCases() {
		t.Run(c.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			log, _, done := launch(ctx, c, 10*time.Millisecond, time.Hour)
			time.Sleep(50 * time.Millisecond)
			cancel()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("reaper did not return after ctx cancel during the startup wait")
			}
			assert.Empty(t, log.snapshot())
		})
	}
}

func TestReapers_AlreadyCancelledContextNeverSweeps(t *testing.T) {
	for _, staleAfter := range []time.Duration{0, time.Hour} {
		for _, c := range reaperCases() {
			t.Run(c.name+"/"+staleAfter.String(), func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				log, _, done := launch(ctx, c, 10*time.Millisecond, staleAfter)
				select {
				case <-done:
				case <-time.After(5 * time.Second):
					t.Fatal("reaper did not return for an already-cancelled ctx")
				}
				assert.Empty(t, log.snapshot())
			})
		}
	}
}
