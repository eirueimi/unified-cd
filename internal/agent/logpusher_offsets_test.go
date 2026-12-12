package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/eirueimi/unified-cd/internal/api"
	"github.com/eirueimi/unified-cd/internal/secrets"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// offsetCapture records every bulk log request the pusher sends.
type offsetCapture struct {
	mu   sync.Mutex
	reqs []api.LogAppendRequest
}

func (c *offsetCapture) lines() []api.LogAppendRequest {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]api.LogAppendRequest(nil), c.reqs...)
}

func newOffsetPusher(t *testing.T) (*LogPusher, *offsetCapture) {
	t.Helper()
	cap := &offsetCapture{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var reqs []api.LogAppendRequest
		_ = json.NewDecoder(r.Body).Decode(&reqs)
		cap.mu.Lock()
		cap.reqs = append(cap.reqs, reqs...)
		cap.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)
	return NewLogPusher(newStreamClient(srv.URL, "t"), "a1", "r1", 0, "stdout"), cap
}

func TestLogPusher_TrackOffsetsEndOffsets(t *testing.T) {
	p, cap := newOffsetPusher(t)
	p.TrackOffsets("k/stdout", 100)
	_, _ = p.Write([]byte("ab\ncd\n"))
	p.Flush(context.Background())

	got := cap.lines()
	require.Len(t, got, 2)
	assert.Equal(t, "ab", got[0].Line)
	assert.Equal(t, "k/stdout", got[0].StreamKey)
	assert.Equal(t, int64(103), got[0].EndOffset)
	assert.Equal(t, "cd", got[1].Line)
	assert.Equal(t, int64(106), got[1].EndOffset)
}

func TestLogPusher_TrackOffsetsAcrossFlushesAndPartialTail(t *testing.T) {
	p, cap := newOffsetPusher(t)
	p.TrackOffsets("k", 0)
	_, _ = p.Write([]byte("ab\ncd"))
	p.mu.Lock()
	p.flushCompleteLinesLocked(context.Background())
	p.mu.Unlock()
	_, _ = p.Write([]byte("ef\ngh"))
	p.Flush(context.Background())

	got := cap.lines()
	require.Len(t, got, 3)
	assert.Equal(t, int64(3), got[0].EndOffset)
	assert.Equal(t, "cdef", got[1].Line)
	assert.Equal(t, int64(8), got[1].EndOffset)
	// Final no-newline flush ends at the bytes consumed.
	assert.Equal(t, "gh", got[2].Line)
	assert.Equal(t, int64(10), got[2].EndOffset)
}

func TestLogPusher_OffsetsCountRawBytesNotMasked(t *testing.T) {
	p, cap := newOffsetPusher(t)
	p.SetMasker(secrets.NewMasker([]string{"SECRET"}))
	p.TrackOffsets("k", 50)
	_, _ = p.Write([]byte("x SECRET\n"))
	p.Flush(context.Background())

	got := cap.lines()
	require.Len(t, got, 1)
	assert.Equal(t, "x ***", got[0].Line)
	assert.Equal(t, int64(59), got[0].EndOffset)
}

func TestLogPusher_UntrackedWritesCarryNoOffset(t *testing.T) {
	p, cap := newOffsetPusher(t)
	p.TrackOffsets("k", 10)
	_, _ = p.Write([]byte("a\n"))
	_, _ = p.Untracked().Write([]byte("diag\n"))
	_, _ = p.Write([]byte("b\n"))
	p.Flush(context.Background())

	got := cap.lines()
	require.Len(t, got, 3)
	assert.Equal(t, "a", got[0].Line)
	assert.Equal(t, int64(12), got[0].EndOffset)
	assert.Equal(t, "diag", got[1].Line)
	assert.Empty(t, got[1].StreamKey)
	assert.Zero(t, got[1].EndOffset)
	assert.Equal(t, "b", got[2].Line)
	assert.Equal(t, "k", got[2].StreamKey)
	assert.Equal(t, int64(14), got[2].EndOffset)
}

func TestUntrackedWriter(t *testing.T) {
	p, _ := newOffsetPusher(t)
	var plain nopWriter
	assert.Equal(t, plain, UntrackedWriter(plain))
	_, isPusher := UntrackedWriter(p).(*LogPusher)
	assert.False(t, isPusher)
}

type nopWriter struct{}

func (nopWriter) Write(b []byte) (int, error) { return len(b), nil }

func TestLogPusher_FlushShipsUnterminatedUntrackedLine(t *testing.T) {
	p, cap := newOffsetPusher(t)
	p.TrackOffsets("k", 10)
	_, _ = p.Untracked().Write([]byte("diag"))
	assert.Empty(t, cap.lines())
	p.Flush(context.Background())

	got := cap.lines()
	require.Len(t, got, 1)
	assert.Equal(t, "diag", got[0].Line)
	assert.Empty(t, got[0].StreamKey)
	assert.Zero(t, got[0].EndOffset)
}
