package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/eirueimi/unified-cd/internal/api"
	"github.com/eirueimi/unified-cd/internal/dsl"
	"github.com/eirueimi/unified-cd/internal/store"
	"github.com/eirueimi/unified-cd/internal/store/storetest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const durableTestAgent = "k8s:c1:ns:uid1"

func TestTakeoverGroup(t *testing.T) {
	g, ok := takeoverGroup("k8s:c1:ns:uid", "ci")
	assert.True(t, ok)
	assert.Equal(t, "k8s:c1:ns:ci", g)

	for _, c := range []struct{ id, name string }{
		{"host-1", "ci"},
		{"k8s:c1:ns:uid", ""},
		{"k8s:c1:ns:uid", "Bad_Name"},
		{"k8s:c1:ns", "ci"},
	} {
		_, ok := takeoverGroup(c.id, c.name)
		assert.False(t, ok, "%+v", c)
	}
}

func agentReq(t *testing.T, s *Server, token, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var rd *bytes.Reader
	if body != nil {
		b, err := json.Marshal(body)
		require.NoError(t, err)
		rd = bytes.NewReader(b)
	} else {
		rd = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, rd)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	return rec
}

func TestRegister_StoresTakeoverGroup(t *testing.T) {
	s, pg := newTestServer(t)
	token := issueAgentAccessForTest(t, pg, durableTestAgent, nil, nil)
	rec := agentReq(t, s, token, http.MethodPost, "/api/v1/agents/register", api.AgentRegisterRequest{
		AgentID: durableTestAgent, Hostname: "h", OS: "linux", AgentName: "ci",
		Capabilities: []string{"pod", "container", "podtemplate", "durable"},
	})
	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
	// The group is not exposed by the API; a durable claim without an
	// agentName shows the registration stored it (durable needs a group).
	resp := claimOver(t, s, pg, durableTestAgent, "dj", api.ClaimRequest{
		Capabilities: []string{"pod", "container", "podtemplate", "durable"},
	})
	assert.True(t, resp.Durable)
}

func TestRegister_DurableCapabilityAccepted(t *testing.T) {
	s, pg := newTestServer(t)
	token := issueAgentAccessForTest(t, pg, "a1", nil, nil)
	rec := agentReq(t, s, token, http.MethodPost, "/api/v1/agents/register", api.AgentRegisterRequest{
		AgentID: "a1", Hostname: "h", OS: "linux", Capabilities: []string{"pod", "container", "podtemplate", "durable"},
	})
	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
}

// claimDurable queues one job and has agentID claim it over HTTP.
func claimOver(t *testing.T, s *Server, pg store.Store, agentID, job string, req api.ClaimRequest) api.ClaimResponse {
	t.Helper()
	putNamedJob(t, pg, job, "", nil)
	triggerAndQueue(t, s, job)
	_, err := pg.TransitionPendingToQueued(t.Context(), 10)
	require.NoError(t, err)
	token := issueAgentAccessForTest(t, pg, agentID, nil, nil)
	rec := agentReq(t, s, token, http.MethodPost, "/api/v1/agents/"+agentID+"/claim?timeout=2s", req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var resp api.ClaimResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.NotEmpty(t, resp.RunID, rec.Body.String())
	return resp
}

func TestClaim_DurableWritesClaimSnapshot(t *testing.T) {
	s, pg := newTestServer(t)
	s.cfg.MatrixMaxCombinations = 77
	resp := claimOver(t, s, pg, durableTestAgent, "dj", api.ClaimRequest{
		AgentName: "ci", Capabilities: []string{"pod", "container", "podtemplate", "durable"},
	})
	assert.True(t, resp.Durable)
	assert.Equal(t, 1, resp.ClaimEpoch, "the first claim advances the epoch from 0")

	epoch, entries, err := pg.GetRunJournal(t.Context(), resp.RunID)
	require.NoError(t, err)
	assert.Equal(t, 1, epoch)
	require.Len(t, entries, 1)
	assert.Equal(t, int64(0), entries[0].Seq)
	assert.Equal(t, "claim", entries[0].Key)
	assert.Equal(t, "claim", entries[0].Kind)
	var snap api.ClaimResponse
	require.NoError(t, json.Unmarshal(entries[0].Payload, &snap))
	assert.Equal(t, resp, snap)
	assert.Equal(t, 77, snap.MatrixMaxCombinations)
}

func TestClaim_NonDurableWritesNoJournal(t *testing.T) {
	s, pg := newTestServer(t)
	resp := claimOver(t, s, pg, "plain-1", "pj", api.ClaimRequest{Capabilities: []string{"native", "container"}})
	assert.False(t, resp.Durable)
	_, entries, err := pg.GetRunJournal(t.Context(), resp.RunID)
	require.NoError(t, err)
	assert.Empty(t, entries)
}

func journalPath(agent, run string) string {
	return "/api/v1/agents/" + agent + "/runs/" + run + "/journal"
}

func TestAppendJournal_StatusCodes(t *testing.T) {
	s, pg := newTestServer(t)
	resp := claimOver(t, s, pg, durableTestAgent, "dj", api.ClaimRequest{
		AgentName: "ci", Capabilities: []string{"pod", "container", "podtemplate", "durable"},
	})
	owner := issueAgentAccessForTest(t, pg, durableTestAgent, nil, nil)
	other := issueAgentAccessForTest(t, pg, "k8s:c1:ns:uid2", nil, nil)
	run := resp.RunID
	e := func(seq int64, key, payload string) api.JournalEntry {
		return api.JournalEntry{Seq: seq, Key: key, Kind: "k", Payload: json.RawMessage(payload)}
	}
	post := func(tok, agent string, epoch int, entries ...api.JournalEntry) *httptest.ResponseRecorder {
		return agentReq(t, s, tok, http.MethodPost, journalPath(agent, run), api.JournalAppendRequest{ClaimEpoch: epoch, Entries: entries})
	}

	assert.Equal(t, http.StatusNoContent, post(owner, durableTestAgent, 1, e(1, "a", `{"x":1}`)).Code)
	assert.Equal(t, http.StatusUnprocessableEntity, post(owner, durableTestAgent, 1, e(5, "gap", `{}`)).Code)
	assert.Equal(t, http.StatusUnprocessableEntity, post(owner, durableTestAgent, 1, e(2, "a", `{"x":2}`)).Code)
	assert.Equal(t, http.StatusConflict, post(owner, durableTestAgent, 2, e(2, "b", `{}`)).Code)
	assert.Equal(t, http.StatusForbidden, post(other, "k8s:c1:ns:uid2", 1, e(2, "b", `{}`)).Code)

	// Limits: 400.
	many := make([]api.JournalEntry, 101)
	for i := range many {
		many[i] = e(int64(i+2), "m"+strings.Repeat("x", i), `{}`)
	}
	assert.Equal(t, http.StatusBadRequest, post(owner, durableTestAgent, 1, many...).Code)
	big := `"` + strings.Repeat("a", 64*1024) + `"`
	assert.Equal(t, http.StatusBadRequest, post(owner, durableTestAgent, 1, e(2, "big", big)).Code)

	rec := agentReq(t, s, owner, http.MethodPost, "/api/v1/agents/"+durableTestAgent+"/runs/"+run+"/finish", map[string]string{"status": "Succeeded"})
	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
	rec = post(owner, durableTestAgent, 1, e(2, "late", `{}`))
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), `"alreadyFinalized":true`)
}

func TestGetJournal_OwnerOnly(t *testing.T) {
	s, pg := newTestServer(t)
	resp := claimOver(t, s, pg, durableTestAgent, "dj", api.ClaimRequest{
		AgentName: "ci", Capabilities: []string{"pod", "container", "podtemplate", "durable"},
	})
	owner := issueAgentAccessForTest(t, pg, durableTestAgent, nil, nil)
	other := issueAgentAccessForTest(t, pg, "k8s:c1:ns:uid2", nil, nil)
	rec := agentReq(t, s, owner, http.MethodPost, journalPath(durableTestAgent, resp.RunID), api.JournalAppendRequest{
		ClaimEpoch: 1, Entries: []api.JournalEntry{{Seq: 1, Key: "a", Kind: "k", Payload: json.RawMessage(`{"x":1}`)}},
	})
	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())

	rec = agentReq(t, s, owner, http.MethodGet, journalPath(durableTestAgent, resp.RunID), nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var got api.JournalResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	assert.Equal(t, 1, got.ClaimEpoch)
	require.Len(t, got.Entries, 2)
	assert.Equal(t, "claim", got.Entries[0].Key)
	assert.JSONEq(t, `{"x":1}`, string(got.Entries[1].Payload))

	rec = agentReq(t, s, other, http.MethodGet, journalPath("k8s:c1:ns:uid2", resp.RunID), nil)
	assert.Equal(t, http.StatusForbidden, rec.Code)
}

// countingGetRunStore counts GetRun calls on top of a real store.
type countingGetRunStore struct {
	store.Store
	calls int
}

func (c *countingGetRunStore) GetRun(ctx context.Context, id string) (*api.Run, error) {
	c.calls++
	return c.Store.GetRun(ctx, id)
}

func TestAgentRunGuard_DurableRunOwnershipNotCached(t *testing.T) {
	s, pg := newTestServer(t)
	caps := []string{"pod", "container", "podtemplate", "durable"}
	resp := claimOver(t, s, pg, durableTestAgent, "dj", api.ClaimRequest{AgentName: "ci", Capabilities: caps})
	require.True(t, resp.Durable)
	run := resp.RunID
	other := "k8s:c1:ns:uid2"
	require.NoError(t, pg.UpsertAgent(t.Context(), other, "h", "linux", "", nil, caps, nil, nil))
	require.NoError(t, pg.SetAgentTakeoverGroup(t.Context(), other, "k8s:c1:ns:ci"))

	ctx := t.Context()
	v, err := s.agentRunGuard(ctx, durableTestAgent, run, false)
	require.NoError(t, err)
	assert.Equal(t, runWriteOK, v)

	ok, err := pg.MarkRunAwaitingTakeover(ctx, run)
	require.NoError(t, err)
	require.True(t, ok)
	_, won, err := pg.TakeoverRun(ctx, run, other, nil)
	require.NoError(t, err)
	require.True(t, won)

	v, err = s.agentRunGuard(ctx, durableTestAgent, run, false)
	require.NoError(t, err)
	assert.Equal(t, runWriteNotOwned, v)
	v, err = s.agentRunGuard(ctx, other, run, false)
	require.NoError(t, err)
	assert.Equal(t, runWriteOK, v)
}

func TestAgentRunGuard_NonDurableRunStillCached(t *testing.T) {
	s, pg := newTestServer(t)
	resp := claimOver(t, s, pg, "plain-1", "pj", api.ClaimRequest{Capabilities: []string{"native", "container"}})
	cs := &countingGetRunStore{Store: pg}
	s.store = cs
	for i := 0; i < 2; i++ {
		v, err := s.agentRunGuard(t.Context(), "plain-1", resp.RunID, false)
		require.NoError(t, err)
		assert.Equal(t, runWriteOK, v)
	}
	assert.Equal(t, 1, cs.calls)
}

var durableCaps = []string{"pod", "container", "podtemplate", "durable"}

// registerGroupAgent registers agentID in takeover group "k8s:c1:ns:ci" and
// returns its access token.
func registerGroupAgent(t *testing.T, pg store.Store, agentID string) string {
	t.Helper()
	require.NoError(t, pg.UpsertAgent(t.Context(), agentID, "h", "linux", "", nil, durableCaps, nil, nil))
	require.NoError(t, pg.SetAgentTakeoverGroup(t.Context(), agentID, "k8s:c1:ns:ci"))
	return issueAgentAccessForTest(t, pg, agentID, nil, nil)
}

func claimDurable(t *testing.T, s *Server, pg store.Store, job string) string {
	t.Helper()
	resp := claimOver(t, s, pg, durableTestAgent, job, api.ClaimRequest{AgentName: "ci", Capabilities: durableCaps})
	require.True(t, resp.Durable)
	return resp.RunID
}

func TestStuckRunReaper_DurableRunAwaitsTakeover(t *testing.T) {
	s, pg := newTestServer(t)
	ctx := t.Context()
	durableRun := claimDurable(t, s, pg, "dj")
	plain := claimOver(t, s, pg, "plain-1", "pj", api.ClaimRequest{Capabilities: []string{"native", "container"}}).RunID
	pgc := pg.(*store.Postgres)
	_, err := pg.UpsertStepReport(ctx, durableRun, 0, 0, "s", "", "Running", nil, nil, nil, "", "")
	require.NoError(t, err)
	require.NoError(t, storetest.Exec(ctx, pgc, `UPDATE agents SET last_seen_at = NOW() - INTERVAL '10 minutes'`))
	require.NoError(t, storetest.BackdateRunClaimedAt(ctx, pgc, durableRun, 10*time.Minute))
	require.NoError(t, storetest.BackdateRunClaimedAt(ctx, pgc, plain, 10*time.Minute))

	runStuckRunReaperOnce(ctx, pg, 90*time.Second, 60*time.Second, 10*time.Minute, map[string]time.Time{})

	got, err := pg.GetRun(ctx, durableRun)
	require.NoError(t, err)
	assert.Equal(t, api.RunRunning, got.Status)
	assert.NotNil(t, got.TakeoverAfter)
	got, err = pg.GetRun(ctx, plain)
	require.NoError(t, err)
	assert.Equal(t, api.RunFailed, got.Status, "non-durable control run is failed")
	steps, err := pg.GetRunSteps(ctx, durableRun)
	require.NoError(t, err)
	require.Len(t, steps, 1)
	assert.Equal(t, "Running", steps[0].Status, "no step of the awaiting run is interrupted")
}

func TestStuckRunReaper_ExpiredTakeoverFails(t *testing.T) {
	s, pg := newTestServer(t)
	ctx := t.Context()
	run := claimDurable(t, s, pg, "dj")
	ok, err := pg.MarkRunAwaitingTakeover(ctx, run)
	require.NoError(t, err)
	require.True(t, ok)
	pgc := pg.(*store.Postgres)

	runStuckRunReaperOnce(ctx, pg, 90*time.Second, 60*time.Second, 10*time.Minute, map[string]time.Time{})
	got, err := pg.GetRun(ctx, run)
	require.NoError(t, err)
	assert.Equal(t, api.RunRunning, got.Status, "within the takeover timeout")

	require.NoError(t, storetest.Exec(ctx, pgc, `UPDATE runs SET takeover_after = NOW() - INTERVAL '11 minutes' WHERE id = $1`, run))
	runStuckRunReaperOnce(ctx, pg, 90*time.Second, 60*time.Second, 10*time.Minute, map[string]time.Time{})
	got, err = pg.GetRun(ctx, run)
	require.NoError(t, err)
	assert.Equal(t, api.RunFailed, got.Status)
	logs, err := pg.TailLogs(ctx, run, 0, 100)
	require.NoError(t, err)
	var text []string
	for _, l := range logs {
		text = append(text, l.Line)
	}
	assert.Contains(t, strings.Join(text, "\n"), takeoverExpiredReason)
}

func TestReconcileRuns_DurableRunAwaitsTakeover(t *testing.T) {
	s, pg := newTestServer(t)
	run := claimDurable(t, s, pg, "dj")
	token := issueAgentAccessForTest(t, pg, durableTestAgent, nil, nil)
	rec := agentReq(t, s, token, http.MethodPost, "/api/v1/agents/"+durableTestAgent+"/runs/reconcile", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var body map[string]int
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	assert.Equal(t, 0, body["failedRuns"])
	got, err := pg.GetRun(t.Context(), run)
	require.NoError(t, err)
	assert.Equal(t, api.RunRunning, got.Status)
	assert.NotNil(t, got.TakeoverAfter)
}

func TestHeartbeatReconcile_DurableRunAwaitsTakeover(t *testing.T) {
	s, pg := newTestServer(t)
	run := claimDurable(t, s, pg, "dj")
	require.NoError(t, storetest.BackdateRunClaimedAt(t.Context(), pg.(*store.Postgres), run, 2*time.Minute))
	token := issueAgentAccessForTest(t, pg, durableTestAgent, nil, nil)
	rec := agentReq(t, s, token, http.MethodPost, "/api/v1/agents/"+durableTestAgent+"/heartbeat", api.HeartbeatRequest{ActiveRunIDs: []string{}})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	got, err := pg.GetRun(t.Context(), run)
	require.NoError(t, err)
	assert.Equal(t, api.RunRunning, got.Status)
	assert.NotNil(t, got.TakeoverAfter)
}

func orphanedPath(agent, query string) string {
	return "/api/v1/agents/" + agent + "/runs/orphaned" + query
}

func TestOrphanedRuns_ListsOwnGroupOnly(t *testing.T) {
	s, pg := newTestServer(t)
	ctx := t.Context()
	run := claimDurable(t, s, pg, "dj")
	ok, err := pg.MarkRunAwaitingTakeover(ctx, run)
	require.NoError(t, err)
	require.True(t, ok)

	same := registerGroupAgent(t, pg, "k8s:c1:ns:uid2")
	list := func(token, agent, query string) []api.OrphanedRun {
		rec := agentReq(t, s, token, http.MethodGet, orphanedPath(agent, query), nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var out []api.OrphanedRun
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
		return out
	}
	got := list(same, "k8s:c1:ns:uid2", "")
	require.Len(t, got, 1)
	assert.Equal(t, run, got[0].RunID)
	assert.False(t, got[0].Detached)
	assert.False(t, got[0].TakeoverAfter.IsZero())
	assert.Empty(t, list(same, "k8s:c1:ns:uid2", "?kind=detached&limit=5"))

	require.NoError(t, pg.UpsertAgent(ctx, "k8s:c1:ns:other", "h", "linux", "", nil, durableCaps, nil, nil))
	require.NoError(t, pg.SetAgentTakeoverGroup(ctx, "k8s:c1:ns:other", "k8s:c1:ns:different"))
	other := issueAgentAccessForTest(t, pg, "k8s:c1:ns:other", nil, nil)
	assert.Empty(t, list(other, "k8s:c1:ns:other", ""), "another group sees nothing")

	require.NoError(t, pg.UpsertAgent(ctx, "plain-9", "h", "linux", "", nil, nil, nil, nil))
	plain := issueAgentAccessForTest(t, pg, "plain-9", nil, nil)
	body := agentReq(t, s, plain, http.MethodGet, orphanedPath("plain-9", ""), nil).Body.String()
	assert.JSONEq(t, `[]`, body, "an agent without a group gets an empty list")
}

func TestTakeover_EndpointRaceOneWinner(t *testing.T) {
	s, pg := newTestServer(t)
	run := claimDurable(t, s, pg, "dj")
	ok, err := pg.MarkRunAwaitingTakeover(t.Context(), run)
	require.NoError(t, err)
	require.True(t, ok)
	ids := []string{"k8s:c1:ns:uidB", "k8s:c1:ns:uidC"}
	tokens := map[string]string{}
	for _, id := range ids {
		tokens[id] = registerGroupAgent(t, pg, id)
	}

	codes := make([]int, len(ids))
	bodies := make([]string, len(ids))
	var wg sync.WaitGroup
	for i, id := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rec := agentReq(t, s, tokens[id], http.MethodPost, "/api/v1/agents/"+id+"/runs/"+run+"/takeover", nil)
			codes[i], bodies[i] = rec.Code, rec.Body.String()
		}()
	}
	wg.Wait()
	assert.ElementsMatch(t, []int{http.StatusOK, http.StatusConflict}, codes)
	for i := range ids {
		if codes[i] == http.StatusOK {
			var resp api.TakeoverResponse
			require.NoError(t, json.Unmarshal([]byte(bodies[i]), &resp))
			assert.Equal(t, api.TakeoverResponse{RunID: run, ClaimEpoch: 2}, resp)
		} else {
			assert.Contains(t, bodies[i], "run is not available for takeover")
		}
	}

	// The previous owner is cut off after the takeover.
	oldToken := issueAgentAccessForTest(t, pg, durableTestAgent, nil, nil)
	rec := agentReq(t, s, oldToken, http.MethodPost, "/api/v1/agents/"+durableTestAgent+"/steps", api.StepReportRequest{RunID: run, StepIndex: 0, Status: "Running"})
	assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
}

func TestRequeue_OwnerOnly(t *testing.T) {
	s, pg := newTestServer(t)
	run := claimDurable(t, s, pg, "dj")
	other := issueAgentAccessForTest(t, pg, "k8s:c1:ns:uid2", nil, nil)
	owner := issueAgentAccessForTest(t, pg, durableTestAgent, nil, nil)

	rec := agentReq(t, s, other, http.MethodPost, "/api/v1/agents/k8s:c1:ns:uid2/runs/"+run+"/requeue", nil)
	assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())

	rec = agentReq(t, s, owner, http.MethodPost, "/api/v1/agents/"+durableTestAgent+"/runs/"+run+"/requeue", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.JSONEq(t, `{"requeued":true}`, rec.Body.String())
	got, err := pg.GetRun(t.Context(), run)
	require.NoError(t, err)
	assert.Equal(t, api.RunQueued, got.Status)
	_, entries, err := pg.GetRunJournal(t.Context(), run)
	require.NoError(t, err)
	assert.Empty(t, entries)
}

func TestGetJournal_IncludesLogOffsetsAndSidecarSince(t *testing.T) {
	s, pg := newTestServer(t)
	resp := claimOver(t, s, pg, durableTestAgent, "dj", api.ClaimRequest{
		AgentName: "ci", Capabilities: []string{"pod", "container", "podtemplate", "durable"},
	})
	owner := issueAgentAccessForTest(t, pg, durableTestAgent, nil, nil)
	ts := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	_, err := pg.AppendLogs(t.Context(), []store.LogAppend{
		{RunID: resp.RunID, StepIndex: 0, Stream: "stdout", Timestamp: ts, Line: "a", StreamKey: "e/stdout", EndOffset: 7},
		{RunID: resp.RunID, StepIndex: dsl.SidecarLogIndexBase + 1, Stream: "stdout", Timestamp: ts, Line: "sc"},
	})
	require.NoError(t, err)

	rec := agentReq(t, s, owner, http.MethodGet, journalPath(durableTestAgent, resp.RunID), nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var got api.JournalResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	assert.Equal(t, map[string]int64{"e/stdout": 7}, got.LogOffsets)
	idx := dsl.SidecarLogIndexBase + 1
	require.Contains(t, got.SidecarLogSince, idx)
	assert.True(t, got.SidecarLogSince[idx].Equal(ts))
}

// A takeover is bounded by the same label boundary as a claim: an agent of the
// run's takeover group whose authorized labels exclude the job neither sees the
// orphaned run, nor takes it over, nor reads its journal; a properly authorized
// agent of the group does all three.
func TestTakeover_RequiresClaimAuthorization(t *testing.T) {
	s, pg := newTestServer(t)
	ctx := t.Context()
	putNamedJob(t, pg, "prodjob", "", func(sp *dsl.Spec) { sp.AgentSelector = []string{"env:prod"} })
	triggerAndQueue(t, s, "prodjob")
	_, err := pg.TransitionPendingToQueued(ctx, 10)
	require.NoError(t, err)
	ownerTok := issueAgentAccessForTest(t, pg, durableTestAgent, []string{"env:prod"}, nil)
	rec := agentReq(t, s, ownerTok, http.MethodPost, "/api/v1/agents/"+durableTestAgent+"/claim?timeout=2s",
		api.ClaimRequest{AgentName: "ci", Capabilities: durableCaps})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var claim api.ClaimResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &claim))
	require.NotEmpty(t, claim.RunID, rec.Body.String())
	require.True(t, claim.Durable)
	run := claim.RunID
	ok, err := pg.MarkRunAwaitingTakeover(ctx, run)
	require.NoError(t, err)
	require.True(t, ok)

	groupAgent := func(id string, labels []string) string {
		require.NoError(t, pg.UpsertAgent(ctx, id, "h", "linux", "", nil, durableCaps, nil, nil))
		require.NoError(t, pg.SetAgentTakeoverGroup(ctx, id, "k8s:c1:ns:ci"))
		return issueAgentAccessForTest(t, pg, id, labels, nil)
	}
	list := func(token, agent string) []api.OrphanedRun {
		rec := agentReq(t, s, token, http.MethodGet, orphanedPath(agent, ""), nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var out []api.OrphanedRun
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
		return out
	}

	const pr = "k8s:c1:ns:pr-uid"
	prTok := groupAgent(pr, []string{"env:pr"})
	assert.Empty(t, list(prTok, pr), "an agent outside the job's labels must not see the run")
	rec = agentReq(t, s, prTok, http.MethodPost, "/api/v1/agents/"+pr+"/runs/"+run+"/takeover", nil)
	assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	rec = agentReq(t, s, prTok, http.MethodGet, journalPath(pr, run), nil)
	assert.Equal(t, http.StatusForbidden, rec.Code, "no journal read without a successful takeover")
	got, err := pg.GetRun(ctx, run)
	require.NoError(t, err)
	assert.Equal(t, durableTestAgent, got.ClaimedBy)

	const prod = "k8s:c1:ns:prod-uid2"
	prodTok := groupAgent(prod, []string{"env:prod"})
	require.Len(t, list(prodTok, prod), 1)
	rec = agentReq(t, s, prodTok, http.MethodPost, "/api/v1/agents/"+prod+"/runs/"+run+"/takeover", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	rec = agentReq(t, s, prodTok, http.MethodGet, journalPath(prod, run), nil)
	assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
}

// An owner whose heartbeat was late (a controller outage) while it kept
// driving its run, and that has no free slot to take anything over, keeps the
// run: its next heartbeat reports the run active, which clears the takeover
// flag, so the takeover timeout does not fail the run under its live owner.
func TestHeartbeat_LiveOwnerClearsTakeoverFlag(t *testing.T) {
	s, pg := newTestServer(t)
	ctx := t.Context()
	run := claimDurable(t, s, pg, "dj")
	ok, err := pg.MarkRunAwaitingTakeover(ctx, run)
	require.NoError(t, err)
	require.True(t, ok)
	pgc := pg.(*store.Postgres)
	require.NoError(t, storetest.Exec(ctx, pgc, `UPDATE runs SET takeover_after = NOW() - INTERVAL '11 minutes' WHERE id = $1`, run))

	token := issueAgentAccessForTest(t, pg, durableTestAgent, nil, nil)
	rec := agentReq(t, s, token, http.MethodPost, "/api/v1/agents/"+durableTestAgent+"/heartbeat", api.HeartbeatRequest{ActiveRunIDs: []string{run}})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	got, err := pg.GetRun(ctx, run)
	require.NoError(t, err)
	assert.Nil(t, got.TakeoverAfter, "the live owner's heartbeat un-orphans its run")

	runStuckRunReaperOnce(ctx, pg, 90*time.Second, 60*time.Second, 10*time.Minute, map[string]time.Time{})
	got, err = pg.GetRun(ctx, run)
	require.NoError(t, err)
	assert.Equal(t, api.RunRunning, got.Status, "the reaper must not fail a run its owner still drives")
	assert.Equal(t, durableTestAgent, got.ClaimedBy)

	// Another agent's heartbeat cannot un-orphan a run it does not own.
	ok, err = pg.MarkRunAwaitingTakeover(ctx, run)
	require.NoError(t, err)
	require.True(t, ok)
	other := registerGroupAgent(t, pg, "k8s:c1:ns:uid9")
	rec = agentReq(t, s, other, http.MethodPost, "/api/v1/agents/k8s:c1:ns:uid9/heartbeat", api.HeartbeatRequest{ActiveRunIDs: []string{run}})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	got, err = pg.GetRun(ctx, run)
	require.NoError(t, err)
	assert.NotNil(t, got.TakeoverAfter)
}

// A durable run's finish carries the driver's claim epoch: a driver that a
// later claim superseded (same agent, newer epoch) is refused with 409 and the
// run stays Running; the current driver's finish lands.
func TestFinish_StaleEpochRefused(t *testing.T) {
	s, pg := newTestServer(t)
	ctx := t.Context()
	run := claimDurable(t, s, pg, "dj")
	require.NoError(t, storetest.Exec(ctx, pg.(*store.Postgres), `UPDATE runs SET claim_epoch = 3 WHERE id = $1`, run))
	token := issueAgentAccessForTest(t, pg, durableTestAgent, nil, nil)
	path := "/api/v1/agents/" + durableTestAgent + "/runs/" + run + "/finish"

	rec := agentReq(t, s, token, http.MethodPost, path, map[string]any{"status": "Failed", "claimEpoch": 2})
	assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	got, err := pg.GetRun(ctx, run)
	require.NoError(t, err)
	assert.Equal(t, api.RunRunning, got.Status)

	rec = agentReq(t, s, token, http.MethodPost, path, map[string]any{"status": "Succeeded", "claimEpoch": 3})
	assert.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
	got, err = pg.GetRun(ctx, run)
	require.NoError(t, err)
	assert.Equal(t, api.RunSucceeded, got.Status)

	// After the run is terminal a stale finish is the usual no-op.
	rec = agentReq(t, s, token, http.MethodPost, path, map[string]any{"status": "Failed", "claimEpoch": 0})
	assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "alreadyFinalized")
}

func TestRequeue_RefusedAfterPodReady(t *testing.T) {
	s, pg := newTestServer(t)
	run := claimDurable(t, s, pg, "dj")
	owner := issueAgentAccessForTest(t, pg, durableTestAgent, nil, nil)
	rec := agentReq(t, s, owner, http.MethodPost, journalPath(durableTestAgent, run), api.JournalAppendRequest{
		ClaimEpoch: 1, Entries: []api.JournalEntry{{Seq: 1, Key: "run/pod-ready", Kind: "run", Payload: json.RawMessage(`{}`)}},
	})
	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())

	rec = agentReq(t, s, owner, http.MethodPost, "/api/v1/agents/"+durableTestAgent+"/runs/"+run+"/requeue", nil)
	assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	got, err := pg.GetRun(t.Context(), run)
	require.NoError(t, err)
	assert.Equal(t, api.RunRunning, got.Status)
}

// A non-durable run's owner is cached by the ownership guard on the premise
// that it never changes, so the requeue route refuses such a run.
func TestRequeue_RefusedForNonDurableRun(t *testing.T) {
	s, pg := newTestServer(t)
	resp := claimOver(t, s, pg, "plain-1", "pj", api.ClaimRequest{Capabilities: []string{"native", "container"}})
	require.False(t, resp.Durable)
	tok := issueAgentAccessForTest(t, pg, "plain-1", nil, nil)

	rec := agentReq(t, s, tok, http.MethodPost, "/api/v1/agents/plain-1/runs/"+resp.RunID+"/requeue", nil)
	assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	got, err := pg.GetRun(t.Context(), resp.RunID)
	require.NoError(t, err)
	assert.Equal(t, api.RunRunning, got.Status)
	assert.Equal(t, "plain-1", got.ClaimedBy)
}

// A successful requeue drops the run's pod bindings and any cached owner.
func TestRequeue_DurableDropsBindingsAndCachedOwner(t *testing.T) {
	s, pg := newTestServer(t)
	run := claimDurable(t, s, pg, "dj")
	owner := issueAgentAccessForTest(t, pg, durableTestAgent, nil, nil)
	require.NoError(t, pg.ReplaceRunPodBindings(t.Context(), run, []store.RunPodBinding{{PodName: "p", PodUID: "u"}}))
	s.claimedBy.put(run, durableTestAgent)

	rec := agentReq(t, s, owner, http.MethodPost, "/api/v1/agents/"+durableTestAgent+"/runs/"+run+"/requeue", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.JSONEq(t, `{"requeued":true}`, rec.Body.String())
	b, err := pg.ListRunPodBindings(t.Context(), run)
	require.NoError(t, err)
	assert.Empty(t, b)
	_, cached := s.claimedBy.get(run)
	assert.False(t, cached)
}
