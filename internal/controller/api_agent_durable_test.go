package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/eirueimi/unified-cd/internal/api"
	"github.com/eirueimi/unified-cd/internal/store"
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
	assert.Equal(t, 0, resp.ClaimEpoch)

	epoch, entries, err := pg.GetRunJournal(t.Context(), resp.RunID)
	require.NoError(t, err)
	assert.Equal(t, 0, epoch)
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

	assert.Equal(t, http.StatusNoContent, post(owner, durableTestAgent, 0, e(1, "a", `{"x":1}`)).Code)
	assert.Equal(t, http.StatusUnprocessableEntity, post(owner, durableTestAgent, 0, e(5, "gap", `{}`)).Code)
	assert.Equal(t, http.StatusUnprocessableEntity, post(owner, durableTestAgent, 0, e(2, "a", `{"x":2}`)).Code)
	assert.Equal(t, http.StatusConflict, post(owner, durableTestAgent, 1, e(2, "b", `{}`)).Code)
	assert.Equal(t, http.StatusForbidden, post(other, "k8s:c1:ns:uid2", 0, e(2, "b", `{}`)).Code)

	// Limits: 400.
	many := make([]api.JournalEntry, 101)
	for i := range many {
		many[i] = e(int64(i+2), "m"+strings.Repeat("x", i), `{}`)
	}
	assert.Equal(t, http.StatusBadRequest, post(owner, durableTestAgent, 0, many...).Code)
	big := `"` + strings.Repeat("a", 64*1024) + `"`
	assert.Equal(t, http.StatusBadRequest, post(owner, durableTestAgent, 0, e(2, "big", big)).Code)

	rec := agentReq(t, s, owner, http.MethodPost, "/api/v1/agents/"+durableTestAgent+"/runs/"+run+"/finish", map[string]string{"status": "Succeeded"})
	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
	rec = post(owner, durableTestAgent, 0, e(2, "late", `{}`))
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
		Entries: []api.JournalEntry{{Seq: 1, Key: "a", Kind: "k", Payload: json.RawMessage(`{"x":1}`)}},
	})
	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())

	rec = agentReq(t, s, owner, http.MethodGet, journalPath(durableTestAgent, resp.RunID), nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var got api.JournalResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	assert.Equal(t, 0, got.ClaimEpoch)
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
	_, won, err := pg.TakeoverRun(ctx, run, other)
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
