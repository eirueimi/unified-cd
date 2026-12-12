package controller

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/eirueimi/unified-cd/internal/api"
	"github.com/eirueimi/unified-cd/internal/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func postChild(t *testing.T, s *Server, token, parentID string, body api.CreateChildRunRequest) api.Run {
	t.Helper()
	b, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/a1/runs/"+parentID+"/children", bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var run api.Run
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &run))
	return run
}

func childSetup(t *testing.T) (*Server, store.Store, string, string) {
	t.Helper()
	s, pg := newTestServer(t)
	_, _ = pg.UpsertJob(t.Context(), "parent-job", "unified-cd/v1", []byte(`{}`), store.JobMeta{})
	_, _ = pg.UpsertJob(t.Context(), "child-job", "unified-cd/v1", []byte(`{"native":true}`), store.JobMeta{})
	parent, err := pg.CreateRun(t.Context(), "parent-job", nil, []byte(`{}`), nil, nil, "", "", store.RunOrigin{})
	require.NoError(t, err)
	claimRunForTest(t, pg, "a1", parent.ID)
	return s, pg, parent.ID, issueAgentAccessForTest(t, pg, "a1", nil, nil)
}

func TestCreateChildRun_IdempotencyKeyReturnsExisting(t *testing.T) {
	s, pg, parentID, token := childSetup(t)
	body := api.CreateChildRunRequest{
		TriggerRunRequest: api.TriggerRunRequest{JobName: "child-job"},
		StepIndex:         3, StepName: "call-child", IdempotencyKey: "main/s3/call",
	}
	first := postChild(t, s, token, parentID, body)
	second := postChild(t, s, token, parentID, body)
	assert.Equal(t, first.ID, second.ID)

	runs, err := pg.ListRunsByJob(t.Context(), "child-job", 10)
	require.NoError(t, err)
	assert.Len(t, runs, 1)

	cb, err := pg.GetRunParent(t.Context(), first.ID)
	require.NoError(t, err)
	require.NotNil(t, cb)
	assert.Equal(t, parentID, cb.ParentRunID)
}

func TestCreateChildRun_NoKeyCreatesEachTime(t *testing.T) {
	s, _, parentID, token := childSetup(t)
	body := api.CreateChildRunRequest{TriggerRunRequest: api.TriggerRunRequest{JobName: "child-job"}}
	first := postChild(t, s, token, parentID, body)
	second := postChild(t, s, token, parentID, body)
	assert.NotEqual(t, first.ID, second.ID)
}
