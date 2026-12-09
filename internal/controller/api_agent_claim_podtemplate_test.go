package controller

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/eirueimi/unified-cd/internal/api"
	"github.com/eirueimi/unified-cd/internal/dsl"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The claim carries the run's podTemplate snapshot under podTemplate.resolved,
// with container images expanded against the run's params, and leaves the
// job-owned override untouched.
func TestClaim_PodTemplateResolvedDelivered(t *testing.T) {
	s, pg := newTestServer(t)
	putPodTemplate(t, pg, "golang", map[string]any{
		"containers": jobContainers("golang:{{ .Params.v }}"),
	})
	putNamedJob(t, pg, "claimjob", "golang", func(sp *dsl.Spec) {
		sp.Params = dsl.Params{Inputs: []dsl.Input{{Name: "v", Type: "string", Required: true, Unvalidated: true}}}
		sp.PodTemplate.Override = &dsl.PodSpecPatch{Containers: []map[string]any{{"name": "side", "image": "busybox"}}}
	})
	b, _ := json.Marshal(api.TriggerRunRequest{JobName: "claimjob", Params: map[string]string{"v": "1.24"}})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/runs", bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer secret")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	require.Equal(t, 200, rec.Code, rec.Body.String())
	_, err := pg.TransitionPendingToQueued(t.Context(), 10)
	require.NoError(t, err)

	require.NoError(t, pg.UpsertAgent(t.Context(), "a1", "h1", "linux", "", nil, []string{"native", "container", "podtemplate"}, nil, nil))
	claimed, err := pg.ClaimNextRun(t.Context(), "a1", nil, nil)
	require.NoError(t, err)
	require.NotNil(t, claimed)
	resp, err := buildClaimResponse(claimed, nil)
	require.NoError(t, err)

	require.NotNil(t, resp.PodTemplate)
	assert.Equal(t, "golang", resp.PodTemplate.Name)
	require.NotNil(t, resp.PodTemplate.Resolved)
	cs := resp.PodTemplate.Resolved.Template["containers"].([]any)
	assert.Equal(t, "golang:1.24", cs[0].(map[string]any)["image"])
	require.NotNil(t, resp.PodTemplate.Override)
	assert.Equal(t, "busybox", resp.PodTemplate.Override.Containers[0]["image"])
}

// The claim handler's wire JSON carries the snapshot under podTemplate.resolved:
// the cross-part contract both agents decode. Pinned on the marshalled HTTP
// response, not on the Go struct buildClaimResponse returns.
func TestClaimHandler_PodTemplateResolvedJSONKey(t *testing.T) {
	s, pg := newTestServer(t)
	putPodTemplate(t, pg, "golang", map[string]any{"containers": jobContainers("golang:1.24")})
	putNamedJob(t, pg, "wirejob", "golang", nil)
	triggerAndQueue(t, s, "wirejob")
	_, err := pg.TransitionPendingToQueued(t.Context(), 10)
	require.NoError(t, err)

	token := issueAgentAccessForTest(t, pg, "a1", nil, nil)
	body, _ := json.Marshal(api.ClaimRequest{Capabilities: []string{"native", "container", "podtemplate"}})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/a1/claim?timeout=2s", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var raw map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &raw))
	pt, ok := raw["podTemplate"].(map[string]any)
	require.True(t, ok, "claim response must carry a podTemplate object: %s", rec.Body.String())
	assert.Equal(t, "golang", pt["name"])
	resolved, ok := pt["resolved"].(map[string]any)
	require.True(t, ok, "podTemplate must carry the snapshot under the key resolved: %s", rec.Body.String())
	tmpl, ok := resolved["template"].(map[string]any)
	require.True(t, ok, "resolved must carry the template: %v", resolved)
	assert.NotEmpty(t, tmpl["containers"])
}

// A run that names a PodTemplate requires the podtemplate capability: an agent
// advertising only [native container] gets nothing, one with podtemplate added
// gets the run.
func TestClaim_PodTemplateRequiresCapability(t *testing.T) {
	s, pg := newTestServer(t)
	putPodTemplate(t, pg, "golang", map[string]any{"containers": jobContainers("golang:1.24")})
	putNamedJob(t, pg, "capjob", "golang", nil)
	triggerAndQueue(t, s, "capjob")
	_, err := pg.TransitionPendingToQueued(t.Context(), 10)
	require.NoError(t, err)

	require.NoError(t, pg.UpsertAgent(t.Context(), "old", "h1", "linux", "", nil, []string{"native", "container"}, nil, nil))
	require.NoError(t, pg.UpsertAgent(t.Context(), "new", "h2", "linux", "", nil, []string{"native", "container", "podtemplate"}, nil, nil))

	got, err := pg.ClaimNextRun(t.Context(), "old", nil, nil)
	require.NoError(t, err)
	assert.Nil(t, got, "an agent without the podtemplate capability must not claim the run")

	got, err = pg.ClaimNextRun(t.Context(), "new", nil, nil)
	require.NoError(t, err)
	assert.NotNil(t, got, "an agent advertising podtemplate must claim the run")
}
