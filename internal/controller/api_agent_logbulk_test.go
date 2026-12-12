package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/eirueimi/unified-cd/internal/api"
	"github.com/eirueimi/unified-cd/internal/metrics"
	"github.com/eirueimi/unified-cd/internal/store"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// countingLogBulkStore wraps a real store.Store (so auth, ownership guard,
// and every other call the request path needs still work against Postgres)
// and overrides only the two log-append entry points, to prove which one the
// handler actually uses and how many times.
//
// Unlike fakeQueuedReaperStore (queuedrun_reaper_test.go), which embeds
// store.Store as a nil interface and relies on the reaper calling nothing
// else, this handler goes through the full HTTP stack — agent auth, the
// ownership-guard pass, etc. — so the embedded Store must be a working
// implementation, not nil, or any uncounted call panics.
type countingLogBulkStore struct {
	store.Store

	appendLogsCalls int
	appendLogCalls  int
	lastBatch       []store.LogAppend

	// allDropped makes AppendLogs report every line dropped (seq 0), as it
	// would for a sealed run, without a real per-run seal check.
	allDropped bool
	// allDuplicate makes AppendLogs report every line as LogSeqDuplicate.
	allDuplicate bool
	nextSeq      int64
}

func (f *countingLogBulkStore) AppendLogs(ctx context.Context, lines []store.LogAppend) ([]int64, error) {
	f.appendLogsCalls++
	f.lastBatch = append([]store.LogAppend(nil), lines...)
	seqs := make([]int64, len(lines))
	if f.allDuplicate {
		for i := range seqs {
			seqs[i] = store.LogSeqDuplicate
		}
	} else if !f.allDropped {
		for i := range lines {
			f.nextSeq++
			seqs[i] = f.nextSeq
		}
	}
	return seqs, nil
}

func (f *countingLogBulkStore) AppendLog(ctx context.Context, runID string, stepIndex int, stream string, ts time.Time, line string) (int64, error) {
	f.appendLogCalls++
	f.nextSeq++
	return f.nextSeq, nil
}

// claimRunForAgentLogBulkTest creates a job, a run, and claims it for
// agentID, mirroring sealRun's setup (api_agent_seal_test.go) minus the
// finish/archive steps — the bulk handler's ownership guard only checks
// ClaimedBy, since it calls agentRunGuard with rejectTerminal=false.
func claimRunForAgentLogBulkTest(t *testing.T, st store.Store, agentID string) string {
	t.Helper()
	ctx := context.Background()
	_, err := st.UpsertJob(ctx, "j-bulk", "unified-cd/v1", []byte(`{}`), store.JobMeta{})
	require.NoError(t, err)
	run, err := st.CreateRun(ctx, "j-bulk", nil, []byte(`{}`), nil, nil, "", "", store.RunOrigin{})
	require.NoError(t, err)
	_, err = st.TransitionPendingToQueued(ctx, 10)
	require.NoError(t, err)
	claimed, err := st.ClaimNextRun(ctx, agentID, nil, nil)
	require.NoError(t, err)
	require.Equal(t, run.ID, claimed.ID)
	return run.ID
}

// TestHandleAgentLogBulk_OneBatchCall is the specific regression this change
// exists to prevent recurring: the agent batches, and the controller must not
// unbatch. A counting fake proves the handler makes ONE store call for a
// request carrying many lines, not one per line.
func TestHandleAgentLogBulk_OneBatchCall(t *testing.T) {
	s, pg := newTestServer(t)
	fake := &countingLogBulkStore{Store: pg}
	s.store = fake
	agentID := "bulk-agent"
	runID := claimRunForAgentLogBulkTest(t, pg, agentID)
	token := issueAgentAccessForTest(t, pg, agentID, nil, nil)

	const n = 25
	lines := make([]api.LogAppendRequest, n)
	for i := range lines {
		lines[i] = api.LogAppendRequest{RunID: runID, StepIndex: 0, Stream: "stdout", Line: "line"}
	}
	body, _ := json.Marshal(lines)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/"+agentID+"/runs/"+runID+"/steps/0/logs/bulk", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)

	assert.Equal(t, 1, fake.appendLogsCalls, "handler must batch, not loop")
	assert.Equal(t, 0, fake.appendLogCalls, "handler must not use the single-line path")
	assert.Len(t, fake.lastBatch, n)
	assert.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
}

// TestHandleAgentLogBulk_SealedRunDropped: when the store reports every line
// dropped, the handler still returns 204 and counts the drops.
func TestHandleAgentLogBulk_SealedRunDropped(t *testing.T) {
	s, pg := newTestServer(t)
	fake := &countingLogBulkStore{Store: pg, allDropped: true}
	s.store = fake
	agentID := "bulk-agent-sealed"
	runID := claimRunForAgentLogBulkTest(t, pg, agentID)
	token := issueAgentAccessForTest(t, pg, agentID, nil, nil)

	lines := []api.LogAppendRequest{
		{RunID: runID, StepIndex: 0, Stream: "stdout", Line: "late 1"},
		{RunID: runID, StepIndex: 0, Stream: "stderr", Line: "late 2"},
	}
	body, _ := json.Marshal(lines)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/"+agentID+"/runs/"+runID+"/steps/0/logs/bulk", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)

	// nothing is asserted about the log line itself; the point is that an
	// all-dropped batch is not an error
	assert.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
	assert.Equal(t, 1, fake.appendLogsCalls)
}

// TestHandleAgentLogBulk_EmptyBatch covers the request body `[]`: the
// handler still returns 204. It is not asserted here whether AppendLogs is
// called for a zero-length batch — that is whatever the handler does
// naturally with an empty decoded slice.
func TestHandleAgentLogBulk_EmptyBatch(t *testing.T) {
	s, pg := newTestServer(t)
	fake := &countingLogBulkStore{Store: pg}
	s.store = fake
	agentID := "bulk-agent-empty"
	runID := claimRunForAgentLogBulkTest(t, pg, agentID)
	token := issueAgentAccessForTest(t, pg, agentID, nil, nil)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/"+agentID+"/runs/"+runID+"/steps/0/logs/bulk", bytes.NewReader([]byte("[]")))
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)

	assert.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
	assert.Equal(t, 0, fake.appendLogCalls, "an empty batch must never fall through to the single-line path")
	// The handler has no early-return for an empty decoded slice: it still
	// builds a zero-length batch and calls AppendLogs once with it, rather
	// than skipping the store call entirely. Documenting that here so a
	// future change to add an early return is a deliberate choice, not a
	// silent behaviour drift.
	assert.Equal(t, 1, fake.appendLogsCalls)
	assert.Empty(t, fake.lastBatch)
}

func postLogBulk(t *testing.T, s *Server, token, agentID, runID string, lines []api.LogAppendRequest) {
	t.Helper()
	body, _ := json.Marshal(lines)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/"+agentID+"/runs/"+runID+"/steps/0/logs/bulk", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
}

// TestLogBulk_OffsetDedupe: a resend of already-stored offsets stores nothing
// new, and duplicates count as neither ingested nor sealed-dropped.
func TestLogBulk_OffsetDedupe(t *testing.T) {
	s, pg := newTestServer(t)
	m := metrics.New()
	s.SetMetrics(m)
	agentID := "bulk-agent-dedupe"
	runID := claimRunForAgentLogBulkTest(t, pg, agentID)
	token := issueAgentAccessForTest(t, pg, agentID, nil, nil)

	mk := func(line string, end int64) api.LogAppendRequest {
		return api.LogAppendRequest{RunID: runID, Stream: "stdout", Line: line, StreamKey: "e/stdout", EndOffset: end}
	}
	postLogBulk(t, s, token, agentID, runID, []api.LogAppendRequest{mk("a", 5), mk("b", 9)})
	postLogBulk(t, s, token, agentID, runID, []api.LogAppendRequest{mk("a", 5), mk("b", 9), mk("c", 14)})

	logs, err := pg.ListLogsRange(t.Context(), runID, nil, 0, 100)
	require.NoError(t, err)
	require.Len(t, logs, 3)
	assert.Equal(t, "a", logs[0].Line)
	assert.Equal(t, "b", logs[1].Line)
	assert.Equal(t, "c", logs[2].Line)

	assert.Equal(t, 3.0, testutil.ToFloat64(m.LogLinesForTest("accepted")), "duplicates must not count as ingested")
	assert.Equal(t, 0.0, testutil.ToFloat64(m.LogLinesForTest("dropped")), "duplicates must not count as sealed-dropped")
}

// TestLogBulk_DuplicateNotCounted: a batch that is entirely duplicates reports
// LogSeqDuplicate for every line; none of it is counted. NOTIFY publishing
// happens in the store; see TestAppendLogs_DuplicatesAreNotNotified in
// internal/store.
func TestLogBulk_DuplicateNotCounted(t *testing.T) {
	s, pg := newTestServer(t)
	m := metrics.New()
	s.SetMetrics(m)
	fake := &countingLogBulkStore{Store: pg, allDuplicate: true}
	s.store = fake
	agentID := "bulk-agent-alldup"
	runID := claimRunForAgentLogBulkTest(t, pg, agentID)
	token := issueAgentAccessForTest(t, pg, agentID, nil, nil)

	postLogBulk(t, s, token, agentID, runID, []api.LogAppendRequest{
		{RunID: runID, Stream: "stdout", Line: "a", StreamKey: "e/stdout", EndOffset: 5},
	})
	assert.Equal(t, 0.0, testutil.ToFloat64(m.LogLinesForTest("accepted")))
	assert.Equal(t, 0.0, testutil.ToFloat64(m.LogLinesForTest("dropped")))
	assert.Equal(t, "e/stdout", fake.lastBatch[0].StreamKey, "stream key must be passed through")
	assert.Equal(t, int64(5), fake.lastBatch[0].EndOffset)
}
