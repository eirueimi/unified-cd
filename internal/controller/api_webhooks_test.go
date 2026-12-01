package controller

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/eirueimi/unified-cd/internal/api"
	"github.com/eirueimi/unified-cd/internal/dsl"
	"github.com/eirueimi/unified-cd/internal/metrics"
	"github.com/eirueimi/unified-cd/internal/store"
	"github.com/eirueimi/unified-cd/internal/store/storetest"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newTestServerWithConfig is like newTestServer but lets the caller supply a
// non-default Config (e.g. a custom WebhookMaxBodyBytes for the body-limit
// tests below).
func newTestServerWithConfig(t *testing.T, cfg Config) (*Server, store.Store) {
	t.Helper()
	pg := storetest.NewTestPostgres(t)
	s := newServerWithAdminPAT(t, pg, cfg)
	t.Cleanup(s.Close) // see newTestServer's identical cleanup for why (api_jobs_test.go)
	return s, pg
}

const testWebhookYAML = `
apiVersion: unified-cd/v1
kind: WebhookReceiver
metadata:
  name: test-hook
spec:
  trigger:
    job: build
  auth:
    type: none
    allowUnauthenticated: true
`

func TestAPI_ApplyWebhook(t *testing.T) {
	s, pg := newTestServer(t)
	_, _ = pg.UpsertJob(t.Context(), "build", "unified-cd/v1", []byte(`{"steps":[{"name":"s","run":"echo x"}]}`), store.JobMeta{})

	body, _ := json.Marshal(api.ApplyWebhookRequest{YAML: testWebhookYAML})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer secret")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var meta api.WebhookReceiverMeta
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &meta))
	assert.Equal(t, "test-hook", meta.Name)
}

func TestAPI_ListWebhooks(t *testing.T) {
	s, pg := newTestServer(t)
	spec, _ := json.Marshal(map[string]any{"trigger": map[string]any{"job": "build"}, "auth": map[string]any{"type": "none"}})
	_, _ = pg.UpsertWebhookReceiver(t.Context(), "hook1", spec)

	req := httptest.NewRequest(http.MethodGet, "/api/v1/webhooks", nil)
	req.Header.Set("Authorization", "Bearer secret")
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)
	var list []api.WebhookReceiverMeta
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &list))
	assert.Len(t, list, 1)
}

// TestWebhookIngress_NoAuth_RejectsLegacyRowWithoutFlag verifies that a stored
// receiver row with auth.type "none" and no allowUnauthenticated flag (the
// shape of every pre-existing row, and the shape any legacy or hand-crafted
// row bypassing dsl.Validate() would have — its Go zero value is false) is
// rejected at ingress with 401, and — critically — no Run is created. This is
// the live enforcement of the same rule dsl.Validate() applies at parse time;
// the store read path here never re-parses, so the flag must also be checked
// on the ingress path itself.
func TestWebhookIngress_NoAuth_RejectsLegacyRowWithoutFlag(t *testing.T) {
	logs := captureSlog(t)
	s, pg := newTestServer(t)
	_, _ = pg.UpsertJob(t.Context(), "build", "unified-cd/v1",
		[]byte(`{"steps":[{"name":"s","run":"echo x"}]}`), store.JobMeta{})
	// Written directly via the store, bypassing Validate(), exactly like a
	// legacy pre-migration row: type "none", no allowUnauthenticated.
	spec, _ := json.Marshal(map[string]any{
		"trigger":       map[string]any{"job": "build"},
		"auth":          map[string]any{"type": "none"},
		"paramsMapping": map[string]any{"branch": `{{ index .Payload "ref" }}`},
	})
	_, _ = pg.UpsertWebhookReceiver(t.Context(), "test-hook", spec)

	payload, _ := json.Marshal(map[string]any{"ref": "refs/heads/main"})
	req := httptest.NewRequest(http.MethodPost, "/webhook/test-hook", bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	require.Equal(t, http.StatusUnauthorized, rec.Code, rec.Body.String())
	assert.Equal(t, webhookVerifyFailedBody+"\n", rec.Body.String())
	assert.Contains(t, logs.String(), "allowUnauthenticated")

	runs, err := pg.ListRunsByJob(t.Context(), "build", 10)
	require.NoError(t, err)
	assert.Empty(t, runs, "an unauthenticated legacy row must not be allowed to create a run")
}

// TestWebhookIngress_NoAuth_AllowedWithFlag verifies that a stored receiver
// row with auth.type "none" AND allowUnauthenticated: true — the deliberate
// opt-in — is accepted at ingress and creates the Run, same as before this
// fix.
func TestWebhookIngress_NoAuth_AllowedWithFlag(t *testing.T) {
	s, pg := newTestServer(t)
	_, _ = pg.UpsertJob(t.Context(), "build", "unified-cd/v1", []byte(`{
		"params": {"inputs": [{"name": "branch", "type": "string", "pattern": "^[A-Za-z0-9._/-]+$"}]},
		"steps": [{"name": "s", "run": "echo x"}]
	}`), store.JobMeta{})
	spec, _ := json.Marshal(map[string]any{
		"trigger":       map[string]any{"job": "build"},
		"auth":          map[string]any{"type": "none", "allowUnauthenticated": true},
		"paramsMapping": map[string]any{"branch": `{{ index .Payload "ref" }}`},
	})
	_, _ = pg.UpsertWebhookReceiver(t.Context(), "test-hook", spec)

	payload, _ := json.Marshal(map[string]any{"ref": "refs/heads/main"})
	req := httptest.NewRequest(http.MethodPost, "/webhook/test-hook", bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	runs, err := pg.ListRunsByJob(t.Context(), "build", 10)
	require.NoError(t, err)
	require.Len(t, runs, 1)
	assert.Equal(t, "refs/heads/main", runs[0].Params["branch"])
	assert.Equal(t, "webhook:test-hook", runs[0].TriggeredBy)
}

func TestWebhookIngressStoresResolvedSecretNameParameter(t *testing.T) {
	s, pg := newTestServer(t)
	_, err := pg.UpsertJob(t.Context(), "build", "unified-cd/v1", []byte(`{
		"params":{"inputs":[{"name":"token_secret","type":"string","pattern":"^[A-Za-z0-9_-]+$"}]},
		"steps":[{"name":"deploy","env":{"TOKEN":"{{ index .Secrets .Params.token_secret }}"},"run":"true"}]
	}`), store.JobMeta{})
	require.NoError(t, err)
	webhookSpec, err := json.Marshal(map[string]any{
		"trigger":       map[string]any{"job": "build"},
		"auth":          map[string]any{"type": "none", "allowUnauthenticated": true},
		"paramsMapping": map[string]any{"token_secret": `{{ index .Payload "token_secret" }}`},
	})
	require.NoError(t, err)
	_, err = pg.UpsertWebhookReceiver(t.Context(), "test-hook", webhookSpec)
	require.NoError(t, err)

	payload := []byte(`{"token_secret":"webhook-token"}`)
	req := httptest.NewRequest(http.MethodPost, "/webhook/test-hook", bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	runs, err := pg.ListRunsByJob(t.Context(), "build", 10)
	require.NoError(t, err)
	require.Len(t, runs, 1)
	raw, err := pg.GetRunSpec(t.Context(), runs[0].ID)
	require.NoError(t, err)
	var snapshot dsl.Spec
	require.NoError(t, json.Unmarshal(raw, &snapshot))
	require.Len(t, snapshot.Steps, 1)
	assert.Equal(t, `{{ index .Secrets "webhook-token" }}`, snapshot.Steps[0].Env["TOKEN"])
}

func TestWebhookIngressRejectsInvalidStoredJobSpecWithoutCreatingRun(t *testing.T) {
	s, pg := newTestServer(t)
	_, err := pg.UpsertJob(
		t.Context(),
		"build",
		"unified-cd/v1",
		[]byte(`{"steps":"not-an-array"}`),
		store.JobMeta{},
	)
	require.NoError(t, err)
	webhookSpec, err := json.Marshal(map[string]any{
		"trigger": map[string]any{"job": "build"},
		"auth":    map[string]any{"type": "none", "allowUnauthenticated": true},
	})
	require.NoError(t, err)
	_, err = pg.UpsertWebhookReceiver(t.Context(), "test-hook", webhookSpec)
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/webhook/test-hook", bytes.NewReader([]byte(`{}`)))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	s.Router().ServeHTTP(rec, req)

	require.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "invalid stored job spec")
	runs, err := pg.ListRunsByJob(t.Context(), "build", 10)
	require.NoError(t, err)
	assert.Empty(t, runs)
}

// TestWebhookIngress_ExpandsAgentSelectorParams verifies that the agentSelector template
// `{{ .Params.pool }}` is also expanded with the params determined by paramsMapping during webhook ingress.
func TestWebhookIngress_ExpandsAgentSelectorParams(t *testing.T) {
	s, pg := newTestServer(t)
	_, _ = pg.UpsertJob(t.Context(), "build", "unified-cd/v1", []byte(`{
		"agentSelector": ["pool:{{ .Params.pool }}"],
		"params": {"inputs": [{"name": "pool", "type": "string", "pattern": "^[A-Za-z0-9._/-]+$"}]},
		"steps": [{"name": "s", "run": "echo x"}]
	}`), store.JobMeta{})
	spec, _ := json.Marshal(map[string]any{
		"trigger":       map[string]any{"job": "build"},
		"auth":          map[string]any{"type": "none", "allowUnauthenticated": true},
		"paramsMapping": map[string]any{"pool": `{{ index .Payload "pool" }}`},
	})
	_, _ = pg.UpsertWebhookReceiver(t.Context(), "test-hook", spec)

	payload, _ := json.Marshal(map[string]any{"pool": "build"})
	req := httptest.NewRequest(http.MethodPost, "/webhook/test-hook", bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	_, _ = pg.TransitionPendingToQueued(t.Context(), 10)
	claimed, err := pg.ClaimNextRun(t.Context(), "agent-with-label", []string{"pool:build"}, nil)
	require.NoError(t, err)
	require.NotNil(t, claimed, "agent with the expanded label must claim the run")
}

// TestWebhookIngress_MissingRequiredParam verifies that a webhook-triggered
// Run is rejected with 400 when the job declares a required input that the
// webhook's paramsMapping does not supply.
func TestWebhookIngress_MissingRequiredParam(t *testing.T) {
	s, pg := newTestServer(t)
	_, _ = pg.UpsertJob(t.Context(), "build", "unified-cd/v1", []byte(`{
		"params": {"inputs": [{"name": "image", "type": "string", "required": true}]},
		"steps": [{"name": "s", "run": "echo x"}]
	}`), store.JobMeta{})
	spec, _ := json.Marshal(map[string]any{
		"trigger": map[string]any{"job": "build"},
		"auth":    map[string]any{"type": "none", "allowUnauthenticated": true},
	})
	_, _ = pg.UpsertWebhookReceiver(t.Context(), "test-hook", spec)

	payload, _ := json.Marshal(map[string]any{"ref": "refs/heads/main"})
	req := httptest.NewRequest(http.MethodPost, "/webhook/test-hook", bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "image")

	runs, err := pg.ListRunsByJob(t.Context(), "build", 10)
	require.NoError(t, err)
	assert.Empty(t, runs)
}

// TestWebhookIngress_InjectsDefaultParam verifies that a webhook-triggered Run
// gets defaults filled in for inputs the paramsMapping doesn't supply.
func TestWebhookIngress_InjectsDefaultParam(t *testing.T) {
	s, pg := newTestServer(t)
	_, _ = pg.UpsertJob(t.Context(), "build", "unified-cd/v1", []byte(`{
		"params": {"inputs": [{"name": "tag", "type": "string", "default": "latest"}]},
		"steps": [{"name": "s", "run": "echo x"}]
	}`), store.JobMeta{})
	spec, _ := json.Marshal(map[string]any{
		"trigger": map[string]any{"job": "build"},
		"auth":    map[string]any{"type": "none", "allowUnauthenticated": true},
	})
	_, _ = pg.UpsertWebhookReceiver(t.Context(), "test-hook", spec)

	payload, _ := json.Marshal(map[string]any{"ref": "refs/heads/main"})
	req := httptest.NewRequest(http.MethodPost, "/webhook/test-hook", bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	runs, err := pg.ListRunsByJob(t.Context(), "build", 10)
	require.NoError(t, err)
	require.Len(t, runs, 1)
	assert.Equal(t, "latest", runs[0].Params["tag"])
}

// TestWebhookIngress_PayloadMappedParamWithoutPatternRejected verifies that a
// webhook delivery is rejected with 400 (and no Run created) when
// paramsMapping feeds a job input from the request payload but the target
// job's input declares neither pattern: nor unvalidated: true. A valid
// signature only proves the request's origin, not that its content is
// benign — an outside contributor controls payload fields the same way they
// control a GitHub Actions context expression, so this must fail closed.
func TestWebhookIngress_PayloadMappedParamWithoutPatternRejected(t *testing.T) {
	s, pg := newTestServer(t)
	_, _ = pg.UpsertJob(t.Context(), "build", "unified-cd/v1", []byte(`{
		"params": {"inputs": [{"name": "ref", "type": "string"}]},
		"steps": [{"name": "s", "run": "echo x"}]
	}`), store.JobMeta{})
	spec, _ := json.Marshal(map[string]any{
		"trigger":       map[string]any{"job": "build"},
		"auth":          map[string]any{"type": "none", "allowUnauthenticated": true},
		"paramsMapping": map[string]any{"ref": `{{ index .Payload "ref" }}`},
	})
	_, _ = pg.UpsertWebhookReceiver(t.Context(), "test-hook", spec)

	payload, _ := json.Marshal(map[string]any{"ref": "main; rm -rf /"})
	req := httptest.NewRequest(http.MethodPost, "/webhook/test-hook", bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "test-hook")
	assert.Contains(t, rec.Body.String(), "ref")
	assert.Contains(t, rec.Body.String(), "build")

	runs, err := pg.ListRunsByJob(t.Context(), "build", 10)
	require.NoError(t, err)
	assert.Empty(t, runs, "an unvalidated payload-mapped param must not be allowed to create a run")
}

// TestWebhookIngress_PayloadMappedParamWithPatternAccepted verifies the
// counterpart: a job input declaring pattern: accepts a conforming
// payload-mapped value.
func TestWebhookIngress_PayloadMappedParamWithPatternAccepted(t *testing.T) {
	s, pg := newTestServer(t)
	_, _ = pg.UpsertJob(t.Context(), "build", "unified-cd/v1", []byte(`{
		"params": {"inputs": [{"name": "ref", "type": "string", "pattern": "^[A-Za-z0-9._/-]+$"}]},
		"steps": [{"name": "s", "run": "echo x"}]
	}`), store.JobMeta{})
	spec, _ := json.Marshal(map[string]any{
		"trigger":       map[string]any{"job": "build"},
		"auth":          map[string]any{"type": "none", "allowUnauthenticated": true},
		"paramsMapping": map[string]any{"ref": `{{ index .Payload "ref" }}`},
	})
	_, _ = pg.UpsertWebhookReceiver(t.Context(), "test-hook", spec)

	payload, _ := json.Marshal(map[string]any{"ref": "refs/heads/main"})
	req := httptest.NewRequest(http.MethodPost, "/webhook/test-hook", bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	runs, err := pg.ListRunsByJob(t.Context(), "build", 10)
	require.NoError(t, err)
	require.Len(t, runs, 1)
	assert.Equal(t, "refs/heads/main", runs[0].Params["ref"])
}

// TestWebhookIngress_PayloadMappedParamWithUnvalidatedAccepted verifies the
// explicit unvalidated: true opt-out is honored for payload-mapped params.
func TestWebhookIngress_PayloadMappedParamWithUnvalidatedAccepted(t *testing.T) {
	s, pg := newTestServer(t)
	_, _ = pg.UpsertJob(t.Context(), "build", "unified-cd/v1", []byte(`{
		"params": {"inputs": [{"name": "message", "type": "string", "unvalidated": true}]},
		"steps": [{"name": "s", "run": "echo x"}]
	}`), store.JobMeta{})
	spec, _ := json.Marshal(map[string]any{
		"trigger":       map[string]any{"job": "build"},
		"auth":          map[string]any{"type": "none", "allowUnauthenticated": true},
		"paramsMapping": map[string]any{"message": `{{ index .Payload "message" }}`},
	})
	_, _ = pg.UpsertWebhookReceiver(t.Context(), "test-hook", spec)

	payload, _ := json.Marshal(map[string]any{"message": "anything goes here!"})
	req := httptest.NewRequest(http.MethodPost, "/webhook/test-hook", bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
}

// TestWebhookIngress_LiteralParamMappingNeedsNoPattern verifies a paramsMapping
// entry that never references .Payload (a literal, author-controlled value)
// is not subject to the pattern-or-unvalidated requirement.
func TestWebhookIngress_LiteralParamMappingNeedsNoPattern(t *testing.T) {
	s, pg := newTestServer(t)
	_, _ = pg.UpsertJob(t.Context(), "build", "unified-cd/v1", []byte(`{
		"params": {"inputs": [{"name": "image", "type": "string"}]},
		"steps": [{"name": "s", "run": "echo x"}]
	}`), store.JobMeta{})
	spec, _ := json.Marshal(map[string]any{
		"trigger":       map[string]any{"job": "build"},
		"auth":          map[string]any{"type": "none", "allowUnauthenticated": true},
		"paramsMapping": map[string]any{"image": "myapp"},
	})
	_, _ = pg.UpsertWebhookReceiver(t.Context(), "test-hook", spec)

	payload, _ := json.Marshal(map[string]any{"ref": "refs/heads/main"})
	req := httptest.NewRequest(http.MethodPost, "/webhook/test-hook", bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
}

func TestWebhookIngress_FilterRejectsNonMain(t *testing.T) {
	s, pg := newTestServer(t)
	_, _ = pg.UpsertJob(t.Context(), "build", "unified-cd/v1",
		[]byte(`{"steps":[{"name":"s","run":"echo x"}]}`), store.JobMeta{})
	spec, _ := json.Marshal(map[string]any{
		"trigger": map[string]any{"job": "build"},
		"auth":    map[string]any{"type": "none", "allowUnauthenticated": true},
		"filters": []string{`{{ eq (index .Payload "ref") "refs/heads/main" }}`},
	})
	_, _ = pg.UpsertWebhookReceiver(t.Context(), "filter-hook", spec)

	payload, _ := json.Marshal(map[string]any{"ref": "refs/heads/feature"})
	req := httptest.NewRequest(http.MethodPost, "/webhook/filter-hook", bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	assert.Equal(t, http.StatusNoContent, rec.Code, "filtered out — not an error")

	runs, _ := pg.ListRunsByJob(t.Context(), "build", 10)
	assert.Empty(t, runs, "filtered webhook should not create a run")
}

func TestWebhookIngress_HMACVerification(t *testing.T) {
	s, pg := newTestServer(t)
	km := testKeyManager(t)
	s.SetKeyManager(km)

	_, _ = pg.UpsertJob(t.Context(), "build", "unified-cd/v1",
		[]byte(`{"steps":[{"name":"s","run":"echo x"}]}`), store.JobMeta{})

	setBody, _ := json.Marshal(api.SetSecretRequest{Name: "webhook-secret", Value: "mysecret"})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/secrets", bytes.NewReader(setBody))
	req.Header.Set("Authorization", "Bearer secret")
	req.Header.Set("Content-Type", "application/json")
	s.Router().ServeHTTP(httptest.NewRecorder(), req)

	spec, _ := json.Marshal(map[string]any{
		"trigger": map[string]any{"job": "build"},
		"auth":    map[string]any{"type": "hmac-sha256", "secretRef": "webhook-secret"},
	})
	_, _ = pg.UpsertWebhookReceiver(t.Context(), "secured-hook", spec)

	payload := []byte(`{"event":"push"}`)
	mac := hmac.New(sha256.New, []byte("mysecret"))
	mac.Write(payload)
	sig := "sha256=" + hex.EncodeToString(mac.Sum(nil))

	req2 := httptest.NewRequest(http.MethodPost, "/webhook/secured-hook", bytes.NewReader(payload))
	req2.Header.Set("Content-Type", "application/json")
	req2.Header.Set("X-Signature", sig)
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req2)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
}

func TestWebhookIngress_HMACBadSignature(t *testing.T) {
	s, pg := newTestServer(t)
	km := testKeyManager(t)
	s.SetKeyManager(km)

	_, _ = pg.UpsertJob(t.Context(), "build", "unified-cd/v1",
		[]byte(`{"steps":[{"name":"s","run":"echo x"}]}`), store.JobMeta{})
	setBody, _ := json.Marshal(api.SetSecretRequest{Name: "webhook-secret", Value: "mysecret"})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/secrets", bytes.NewReader(setBody))
	req.Header.Set("Authorization", "Bearer secret")
	req.Header.Set("Content-Type", "application/json")
	s.Router().ServeHTTP(httptest.NewRecorder(), req)

	spec, _ := json.Marshal(map[string]any{
		"trigger": map[string]any{"job": "build"},
		"auth":    map[string]any{"type": "hmac-sha256", "secretRef": "webhook-secret"},
	})
	_, _ = pg.UpsertWebhookReceiver(t.Context(), "secured-hook", spec)

	req2 := httptest.NewRequest(http.MethodPost, "/webhook/secured-hook", bytes.NewReader([]byte(`{}`)))
	req2.Header.Set("Content-Type", "application/json")
	req2.Header.Set("X-Signature", "sha256=badsignature")
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req2)
	assert.Equal(t, http.StatusUnauthorized, rec.Code)
}

// TestWebhookIngress_HMACSecretNotFound verifies that a receiver referencing a
// secret that was never created returns a clear "not found" message, not a
// generic signature mismatch.
func TestWebhookIngress_HMACSecretNotFound(t *testing.T) {
	logs := captureSlog(t)
	s, pg := newTestServer(t)
	s.SetKeyManager(testKeyManager(t))

	spec, _ := json.Marshal(map[string]any{
		"trigger": map[string]any{"job": "build"},
		"auth":    map[string]any{"type": "hmac-sha256", "secretRef": "never-set"},
	})
	_, _ = pg.UpsertWebhookReceiver(t.Context(), "secured-hook", spec)

	req := httptest.NewRequest(http.MethodPost, "/webhook/secured-hook", bytes.NewReader([]byte(`{}`)))
	req.Header.Set("X-Signature", "sha256=deadbeef")
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)

	require.Equal(t, http.StatusUnauthorized, rec.Code)
	assert.Equal(t, webhookVerifyFailedBody+"\n", rec.Body.String())
	assert.Contains(t, logs.String(), "never-set", "the operator detail goes to the controller log")
}

// TestWebhookIngress_HMACEmptySecret verifies that an empty stored secret (e.g.
// created by piping an empty value) yields a clear "empty" message rather than a
// generic signature mismatch.
func TestWebhookIngress_HMACEmptySecret(t *testing.T) {
	logs := captureSlog(t)
	s, pg := newTestServer(t)
	s.SetKeyManager(testKeyManager(t))

	setBody, _ := json.Marshal(api.SetSecretRequest{Name: "webhook-secret", Value: ""})
	sreq := httptest.NewRequest(http.MethodPost, "/api/v1/secrets", bytes.NewReader(setBody))
	sreq.Header.Set("Authorization", "Bearer secret")
	sreq.Header.Set("Content-Type", "application/json")
	s.Router().ServeHTTP(httptest.NewRecorder(), sreq)

	spec, _ := json.Marshal(map[string]any{
		"trigger": map[string]any{"job": "build"},
		"auth":    map[string]any{"type": "hmac-sha256", "secretRef": "webhook-secret"},
	})
	_, _ = pg.UpsertWebhookReceiver(t.Context(), "secured-hook", spec)

	req := httptest.NewRequest(http.MethodPost, "/webhook/secured-hook", bytes.NewReader([]byte(`{}`)))
	req.Header.Set("X-Signature", "sha256=deadbeef")
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)

	require.Equal(t, http.StatusUnauthorized, rec.Code)
	assert.Equal(t, webhookVerifyFailedBody+"\n", rec.Body.String())
	assert.Contains(t, logs.String(), "empty")
}

// TestWebhookIngress_GithubMissingSignatureHeader verifies that a github
// receiver that receives no signature header is told which header is missing.
func TestWebhookIngress_GithubMissingSignatureHeader(t *testing.T) {
	logs := captureSlog(t)
	s, pg := newTestServer(t)
	s.SetKeyManager(testKeyManager(t))

	setBody, _ := json.Marshal(api.SetSecretRequest{Name: "gh-secret", Value: "mysecret"})
	sreq := httptest.NewRequest(http.MethodPost, "/api/v1/secrets", bytes.NewReader(setBody))
	sreq.Header.Set("Authorization", "Bearer secret")
	sreq.Header.Set("Content-Type", "application/json")
	s.Router().ServeHTTP(httptest.NewRecorder(), sreq)

	spec, _ := json.Marshal(map[string]any{
		"trigger": map[string]any{"job": "build"},
		"auth":    map[string]any{"type": "github", "secretRef": "gh-secret"},
	})
	_, _ = pg.UpsertWebhookReceiver(t.Context(), "gh-hook", spec)

	req := httptest.NewRequest(http.MethodPost, "/webhook/gh-hook", bytes.NewReader([]byte(`{}`)))
	// no X-Hub-Signature-256 header
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)

	require.Equal(t, http.StatusUnauthorized, rec.Code)
	assert.Equal(t, webhookVerifyFailedBody+"\n", rec.Body.String())
	assert.Contains(t, logs.String(), "X-Hub-Signature-256")
}

// TestWebhookIngress_HMACMismatchMessage verifies that a genuine signature
// mismatch names the secret and points at the secret/body as the cause.
func TestWebhookIngress_HMACMismatchMessage(t *testing.T) {
	logs := captureSlog(t)
	s, pg := newTestServer(t)
	s.SetKeyManager(testKeyManager(t))

	setBody, _ := json.Marshal(api.SetSecretRequest{Name: "webhook-secret", Value: "mysecret"})
	sreq := httptest.NewRequest(http.MethodPost, "/api/v1/secrets", bytes.NewReader(setBody))
	sreq.Header.Set("Authorization", "Bearer secret")
	sreq.Header.Set("Content-Type", "application/json")
	s.Router().ServeHTTP(httptest.NewRecorder(), sreq)

	spec, _ := json.Marshal(map[string]any{
		"trigger": map[string]any{"job": "build"},
		"auth":    map[string]any{"type": "hmac-sha256", "secretRef": "webhook-secret"},
	})
	_, _ = pg.UpsertWebhookReceiver(t.Context(), "secured-hook", spec)

	req := httptest.NewRequest(http.MethodPost, "/webhook/secured-hook", bytes.NewReader([]byte(`{"event":"push"}`)))
	req.Header.Set("X-Signature", "sha256=00000000")
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)

	require.Equal(t, http.StatusUnauthorized, rec.Code)
	assert.Equal(t, webhookVerifyFailedBody+"\n", rec.Body.String())
	assert.Contains(t, logs.String(), "does not match")
	assert.Contains(t, logs.String(), "webhook-secret")
}

// TestWebhookIngress_AppSourceTrigger verifies that a webhook whose trigger
// targets an AppSource forces a re-sync (resets last_commit) instead of creating
// a Run, and returns 202.
func TestWebhookIngress_AppSourceTrigger(t *testing.T) {
	s, pg := newTestServer(t)

	appSpec, _ := json.Marshal(map[string]any{
		"repoURL":        "https://github.com/acme/pipelines",
		"targetRevision": "main",
		"path":           "jobs",
	})
	_, err := pg.UpsertAppSource(t.Context(), "my-pipelines", appSpec)
	require.NoError(t, err)
	// Give it a non-empty last_commit so we can observe the reset.
	require.NoError(t, pg.UpdateAppSourceSyncState(t.Context(), "my-pipelines", "abc123", time.Now(), nil))

	spec, _ := json.Marshal(map[string]any{
		"trigger": map[string]any{"appSource": "my-pipelines"},
		"auth":    map[string]any{"type": "none", "allowUnauthenticated": true},
		"filters": []string{`{{ eq (index .Payload "ref") "refs/heads/main" }}`},
	})
	_, _ = pg.UpsertWebhookReceiver(t.Context(), "gitops-hook", spec)

	payload, _ := json.Marshal(map[string]any{"ref": "refs/heads/main"})
	req := httptest.NewRequest(http.MethodPost, "/webhook/gitops-hook", bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)

	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())

	got, err := pg.GetAppSource(t.Context(), "my-pipelines")
	require.NoError(t, err)
	assert.Equal(t, "", got.LastCommit, "last_commit should be reset to force a re-sync")

	// No run should have been created.
	runs, _ := pg.ListRunsByJob(t.Context(), "my-pipelines", 10)
	assert.Empty(t, runs)
}

// TestWebhookIngress_AppSourceTriggerFilteredOut verifies the filter still
// applies to AppSource triggers (a non-main push does not force a sync).
func TestWebhookIngress_AppSourceTriggerFilteredOut(t *testing.T) {
	s, pg := newTestServer(t)

	appSpec, _ := json.Marshal(map[string]any{"repoURL": "https://github.com/acme/pipelines", "targetRevision": "main", "path": "jobs"})
	_, _ = pg.UpsertAppSource(t.Context(), "my-pipelines", appSpec)
	require.NoError(t, pg.UpdateAppSourceSyncState(t.Context(), "my-pipelines", "abc123", time.Now(), nil))

	spec, _ := json.Marshal(map[string]any{
		"trigger": map[string]any{"appSource": "my-pipelines"},
		"auth":    map[string]any{"type": "none", "allowUnauthenticated": true},
		"filters": []string{`{{ eq (index .Payload "ref") "refs/heads/main" }}`},
	})
	_, _ = pg.UpsertWebhookReceiver(t.Context(), "gitops-hook", spec)

	payload, _ := json.Marshal(map[string]any{"ref": "refs/heads/feature"})
	req := httptest.NewRequest(http.MethodPost, "/webhook/gitops-hook", bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)

	require.Equal(t, http.StatusNoContent, rec.Code)
	got, _ := pg.GetAppSource(t.Context(), "my-pipelines")
	assert.Equal(t, "abc123", got.LastCommit, "filtered-out delivery must not reset last_commit")
}

// TestWebhookIngress_AppSourceNotFound verifies a clear error when the receiver
// references an AppSource that does not exist.
func TestWebhookIngress_AppSourceNotFound(t *testing.T) {
	s, pg := newTestServer(t)

	spec, _ := json.Marshal(map[string]any{
		"trigger": map[string]any{"appSource": "does-not-exist"},
		"auth":    map[string]any{"type": "none", "allowUnauthenticated": true},
	})
	_, _ = pg.UpsertWebhookReceiver(t.Context(), "gitops-hook", spec)

	payload, _ := json.Marshal(map[string]any{"ref": "refs/heads/main"})
	req := httptest.NewRequest(http.MethodPost, "/webhook/gitops-hook", bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)

	require.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Contains(t, rec.Body.String(), "does-not-exist")
}

func TestWebhookIngress_TokenVerification(t *testing.T) {
	s, pg := newTestServer(t)
	km := testKeyManager(t)
	s.SetKeyManager(km)

	_, _ = pg.UpsertJob(t.Context(), "build", "unified-cd/v1",
		[]byte(`{"steps":[{"name":"s","run":"echo x"}]}`), store.JobMeta{})

	setBody, _ := json.Marshal(api.SetSecretRequest{Name: "gl-token", Value: "s3cr3t"})
	sreq := httptest.NewRequest(http.MethodPost, "/api/v1/secrets", bytes.NewReader(setBody))
	sreq.Header.Set("Authorization", "Bearer secret")
	sreq.Header.Set("Content-Type", "application/json")
	s.Router().ServeHTTP(httptest.NewRecorder(), sreq)

	spec, _ := json.Marshal(map[string]any{
		"trigger": map[string]any{"job": "build"},
		"auth":    map[string]any{"type": "token", "secretRef": "gl-token"},
	})
	_, _ = pg.UpsertWebhookReceiver(t.Context(), "gl-hook", spec)

	req := httptest.NewRequest(http.MethodPost, "/webhook/gl-hook", bytes.NewReader([]byte(`{"ref":"refs/heads/main"}`)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Gitlab-Token", "s3cr3t")
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
}

func TestWebhookIngress_TokenBadToken(t *testing.T) {
	s, pg := newTestServer(t)
	km := testKeyManager(t)
	s.SetKeyManager(km)

	_, _ = pg.UpsertJob(t.Context(), "build", "unified-cd/v1",
		[]byte(`{"steps":[{"name":"s","run":"echo x"}]}`), store.JobMeta{})
	setBody, _ := json.Marshal(api.SetSecretRequest{Name: "gl-token", Value: "s3cr3t"})
	sreq := httptest.NewRequest(http.MethodPost, "/api/v1/secrets", bytes.NewReader(setBody))
	sreq.Header.Set("Authorization", "Bearer secret")
	sreq.Header.Set("Content-Type", "application/json")
	s.Router().ServeHTTP(httptest.NewRecorder(), sreq)

	spec, _ := json.Marshal(map[string]any{
		"trigger": map[string]any{"job": "build"},
		"auth":    map[string]any{"type": "token", "secretRef": "gl-token"},
	})
	_, _ = pg.UpsertWebhookReceiver(t.Context(), "gl-hook", spec)

	req := httptest.NewRequest(http.MethodPost, "/webhook/gl-hook", bytes.NewReader([]byte(`{}`)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Gitlab-Token", "wrong")
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	assert.Equal(t, http.StatusUnauthorized, rec.Code)
}

func TestWebhookIngress_TokenMissingHeader(t *testing.T) {
	s, pg := newTestServer(t)
	km := testKeyManager(t)
	s.SetKeyManager(km)

	_, _ = pg.UpsertJob(t.Context(), "build", "unified-cd/v1",
		[]byte(`{"steps":[{"name":"s","run":"echo x"}]}`), store.JobMeta{})
	setBody, _ := json.Marshal(api.SetSecretRequest{Name: "gl-token", Value: "s3cr3t"})
	sreq := httptest.NewRequest(http.MethodPost, "/api/v1/secrets", bytes.NewReader(setBody))
	sreq.Header.Set("Authorization", "Bearer secret")
	sreq.Header.Set("Content-Type", "application/json")
	s.Router().ServeHTTP(httptest.NewRecorder(), sreq)

	spec, _ := json.Marshal(map[string]any{
		"trigger": map[string]any{"job": "build"},
		"auth":    map[string]any{"type": "token", "secretRef": "gl-token"},
	})
	_, _ = pg.UpsertWebhookReceiver(t.Context(), "gl-hook", spec)

	req := httptest.NewRequest(http.MethodPost, "/webhook/gl-hook", bytes.NewReader([]byte(`{}`)))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	assert.Equal(t, http.StatusUnauthorized, rec.Code)
}

func TestWebhookIngress_TokenCustomHeader(t *testing.T) {
	s, pg := newTestServer(t)
	km := testKeyManager(t)
	s.SetKeyManager(km)

	_, _ = pg.UpsertJob(t.Context(), "build", "unified-cd/v1",
		[]byte(`{"steps":[{"name":"s","run":"echo x"}]}`), store.JobMeta{})
	setBody, _ := json.Marshal(api.SetSecretRequest{Name: "gl-token", Value: "s3cr3t"})
	sreq := httptest.NewRequest(http.MethodPost, "/api/v1/secrets", bytes.NewReader(setBody))
	sreq.Header.Set("Authorization", "Bearer secret")
	sreq.Header.Set("Content-Type", "application/json")
	s.Router().ServeHTTP(httptest.NewRecorder(), sreq)

	spec, _ := json.Marshal(map[string]any{
		"trigger": map[string]any{"job": "build"},
		"auth":    map[string]any{"type": "token", "secretRef": "gl-token", "header": "X-Custom-Token"},
	})
	_, _ = pg.UpsertWebhookReceiver(t.Context(), "gl-hook", spec)

	req := httptest.NewRequest(http.MethodPost, "/webhook/gl-hook", bytes.NewReader([]byte(`{}`)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Custom-Token", "s3cr3t")
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
}

// TestWebhookIngress_BodyOverConfiguredLimitRejected verifies that a request
// body larger than the configured WebhookMaxBodyBytes is rejected with 413
// and never creates a Run — instead of being silently truncated by
// io.LimitReader (the historical bug), which would corrupt HMAC verification
// and any DSL-mapped payload fields past the truncation point.
func TestWebhookIngress_BodyOverConfiguredLimitRejected(t *testing.T) {
	s, pg := newTestServerWithConfig(t, Config{WebhookMaxBodyBytes: 16})
	_, _ = pg.UpsertJob(t.Context(), "build", "unified-cd/v1", []byte(`{"steps":[{"name":"s","run":"echo x"}]}`), store.JobMeta{})
	spec, _ := json.Marshal(map[string]any{
		"trigger": map[string]any{"job": "build"},
		"auth":    map[string]any{"type": "none", "allowUnauthenticated": true},
	})
	_, _ = pg.UpsertWebhookReceiver(t.Context(), "test-hook", spec)

	payload := []byte(`{"ref":"refs/heads/main-this-is-longer-than-16-bytes"}`)
	req := httptest.NewRequest(http.MethodPost, "/webhook/test-hook", bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	require.Equal(t, http.StatusRequestEntityTooLarge, rec.Code, rec.Body.String())

	runs, err := pg.ListRunsByJob(t.Context(), "build", 10)
	require.NoError(t, err)
	assert.Empty(t, runs, "an oversized body must not create a run")
}

// TestWebhookIngress_BodyOverLimitSkipsAuthVerification verifies that an
// oversized body is rejected with 413 even when it carries a signature that
// is valid for the full (over-limit) body — proving the reject happens
// before signature verification runs, not that verification merely fails on
// truncated bytes.
func TestWebhookIngress_BodyOverLimitSkipsAuthVerification(t *testing.T) {
	s, pg := newTestServerWithConfig(t, Config{WebhookMaxBodyBytes: 16})
	s.SetKeyManager(testKeyManager(t))
	_, _ = pg.UpsertJob(t.Context(), "build", "unified-cd/v1", []byte(`{"steps":[{"name":"s","run":"echo x"}]}`), store.JobMeta{})

	setBody, _ := json.Marshal(api.SetSecretRequest{Name: "webhook-secret", Value: "mysecret"})
	sreq := httptest.NewRequest(http.MethodPost, "/api/v1/secrets", bytes.NewReader(setBody))
	sreq.Header.Set("Authorization", "Bearer secret")
	sreq.Header.Set("Content-Type", "application/json")
	s.Router().ServeHTTP(httptest.NewRecorder(), sreq)

	spec, _ := json.Marshal(map[string]any{
		"trigger": map[string]any{"job": "build"},
		"auth":    map[string]any{"type": "hmac-sha256", "secretRef": "webhook-secret"},
	})
	_, _ = pg.UpsertWebhookReceiver(t.Context(), "secured-hook", spec)

	payload := []byte(`{"event":"push","extra":"padding-to-exceed-the-limit"}`)
	mac := hmac.New(sha256.New, []byte("mysecret"))
	mac.Write(payload)
	sig := "sha256=" + hex.EncodeToString(mac.Sum(nil))

	req := httptest.NewRequest(http.MethodPost, "/webhook/secured-hook", bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Signature", sig) // valid for the full body; must never be checked
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)

	require.Equal(t, http.StatusRequestEntityTooLarge, rec.Code, rec.Body.String())

	runs, err := pg.ListRunsByJob(t.Context(), "build", 10)
	require.NoError(t, err)
	assert.Empty(t, runs)
}

// TestWebhookIngress_BodyOverLimitRecordsRejectedMetric verifies the reject
// path records the same "rejected" outcome label used by the handler's other
// rejection branches.
func TestWebhookIngress_BodyOverLimitRecordsRejectedMetric(t *testing.T) {
	s, pg := newTestServerWithConfig(t, Config{WebhookMaxBodyBytes: 8})
	m := metrics.New()
	s.SetMetrics(m)
	_, _ = pg.UpsertJob(t.Context(), "build", "unified-cd/v1", []byte(`{"steps":[{"name":"s","run":"echo x"}]}`), store.JobMeta{})
	spec, _ := json.Marshal(map[string]any{
		"trigger": map[string]any{"job": "build"},
		"auth":    map[string]any{"type": "none", "allowUnauthenticated": true},
	})
	_, _ = pg.UpsertWebhookReceiver(t.Context(), "test-hook", spec)

	req := httptest.NewRequest(http.MethodPost, "/webhook/test-hook", strings.NewReader(`{"ref":"main"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	require.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)

	assert.Equal(t, 1.0, testutil.ToFloat64(m.WebhookEventsForTest("test-hook", "rejected")))
}

// TestWebhookIngress_BodyAtConfiguredLimitAccepted verifies a body exactly at
// (or under) the configured limit still succeeds unchanged.
func TestWebhookIngress_BodyAtConfiguredLimitAccepted(t *testing.T) {
	s, pg := newTestServerWithConfig(t, Config{WebhookMaxBodyBytes: 64})
	_, _ = pg.UpsertJob(t.Context(), "build", "unified-cd/v1", []byte(`{"steps":[{"name":"s","run":"echo x"}]}`), store.JobMeta{})
	spec, _ := json.Marshal(map[string]any{
		"trigger": map[string]any{"job": "build"},
		"auth":    map[string]any{"type": "none", "allowUnauthenticated": true},
	})
	_, _ = pg.UpsertWebhookReceiver(t.Context(), "test-hook", spec)

	payload := []byte(`{"ref":"main"}`)
	require.LessOrEqual(t, len(payload), 64)
	req := httptest.NewRequest(http.MethodPost, "/webhook/test-hook", bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	runs, err := pg.ListRunsByJob(t.Context(), "build", 10)
	require.NoError(t, err)
	require.Len(t, runs, 1)
}

// TestWebhookIngress_DefaultBodyLimitAppliesWhenUnconfigured verifies that
// leaving WebhookMaxBodyBytes unset (its Go zero value, 0) still enforces the
// documented 1 MiB default rather than falling back to unlimited or to the
// old silent-truncation behavior.
func TestWebhookIngress_DefaultBodyLimitAppliesWhenUnconfigured(t *testing.T) {
	s, pg := newTestServer(t) // Config{} -> WebhookMaxBodyBytes == 0 -> default 1<<20
	_, _ = pg.UpsertJob(t.Context(), "build", "unified-cd/v1", []byte(`{"steps":[{"name":"s","run":"echo x"}]}`), store.JobMeta{})
	spec, _ := json.Marshal(map[string]any{
		"trigger": map[string]any{"job": "build"},
		"auth":    map[string]any{"type": "none", "allowUnauthenticated": true},
	})
	_, _ = pg.UpsertWebhookReceiver(t.Context(), "test-hook", spec)

	// One byte over the 1 MiB default must be rejected with 413, not truncated.
	oversized := bytes.Repeat([]byte("a"), (1<<20)+1)
	req := httptest.NewRequest(http.MethodPost, "/webhook/test-hook", bytes.NewReader(oversized))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	require.Equal(t, http.StatusRequestEntityTooLarge, rec.Code, rec.Body.String())

	runs, err := pg.ListRunsByJob(t.Context(), "build", 10)
	require.NoError(t, err)
	assert.Empty(t, runs)
}

// TestWebhookIngressMetricOutcomes verifies that handleWebhookIngress records
// one metric outcome per return path: accepted (run created), filtered
// (a filter evaluated false), error (invalid JSON payload), and rejected
// (unknown receiver, recorded under name="unknown").
func TestWebhookIngressMetricOutcomes(t *testing.T) {
	s, pg := newTestServer(t)
	m := metrics.New()
	s.SetMetrics(m)

	_, _ = pg.UpsertJob(t.Context(), "wh-metrics-job", "unified-cd/v1",
		[]byte(`{"steps":[{"name":"s","run":"echo x"}]}`), store.JobMeta{})

	// Receiver with no auth and a filter that only passes ref=="main".
	spec, _ := json.Marshal(map[string]any{
		"trigger": map[string]any{"job": "wh-metrics-job"},
		"auth":    map[string]any{"type": "none", "allowUnauthenticated": true},
		"filters": []string{`{{ eq .Payload.ref "main" }}`},
	})
	_, _ = pg.UpsertWebhookReceiver(t.Context(), "wh-metrics", spec)

	post := func(path, body string) int {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		s.Router().ServeHTTP(rec, req)
		return rec.Code
	}

	assert.Equal(t, http.StatusOK, post("/webhook/wh-metrics", `{"ref":"main"}`))
	assert.Equal(t, http.StatusNoContent, post("/webhook/wh-metrics", `{"ref":"dev"}`))
	assert.Equal(t, http.StatusBadRequest, post("/webhook/wh-metrics", `not-json`))
	assert.Equal(t, http.StatusNotFound, post("/webhook/no-such-receiver", `{}`))

	get := func(name, outcome string) float64 {
		return testutil.ToFloat64(m.WebhookEventsForTest(name, outcome))
	}
	assert.Equal(t, 1.0, get("wh-metrics", "accepted"))
	assert.Equal(t, 1.0, get("wh-metrics", "filtered"))
	assert.Equal(t, 1.0, get("wh-metrics", "error"))
	assert.Equal(t, 1.0, get("unknown", "rejected"))
}

// webhookFailFixture creates an hmac receiver "secured-hook" whose secret is
// "mysecret" and returns the server.
func webhookFailFixture(t *testing.T) *Server {
	t.Helper()
	s, pg := newTestServer(t)
	s.SetKeyManager(testKeyManager(t))
	_, _ = pg.UpsertJob(t.Context(), "build", "unified-cd/v1",
		[]byte(`{"steps":[{"name":"s","run":"echo x"}]}`), store.JobMeta{})
	setBody, _ := json.Marshal(api.SetSecretRequest{Name: "webhook-secret", Value: "mysecret"})
	sreq := httptest.NewRequest(http.MethodPost, "/api/v1/secrets", bytes.NewReader(setBody))
	sreq.Header.Set("Authorization", "Bearer secret")
	sreq.Header.Set("Content-Type", "application/json")
	s.Router().ServeHTTP(httptest.NewRecorder(), sreq)
	spec, _ := json.Marshal(map[string]any{
		"trigger": map[string]any{"job": "build"},
		"auth":    map[string]any{"type": "hmac-sha256", "secretRef": "webhook-secret"},
	})
	_, _ = pg.UpsertWebhookReceiver(t.Context(), "secured-hook", spec)
	return s
}

func webhookDeliver(s *Server, remoteAddr, sig string, payload []byte) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/webhook/secured-hook", bytes.NewReader(payload))
	req.RemoteAddr = remoteAddr
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Signature", sig)
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	return rec
}

func TestWebhookIngress_FailedVerificationsAreRateLimitedPerIPAndReceiver(t *testing.T) {
	s := webhookFailFixture(t)
	payload := []byte(`{"event":"push"}`)
	mac := hmac.New(sha256.New, []byte("mysecret"))
	mac.Write(payload)
	good := "sha256=" + hex.EncodeToString(mac.Sum(nil))

	for i := 0; i < webhookFailBurst; i++ {
		rec := webhookDeliver(s, "203.0.113.7:1111", "sha256=bad", payload)
		require.Equal(t, http.StatusUnauthorized, rec.Code, "attempt %d", i)
	}
	rec := webhookDeliver(s, "203.0.113.7:2222", "sha256=bad", payload)
	assert.Equal(t, http.StatusTooManyRequests, rec.Code)
	assert.NotEmpty(t, rec.Header().Get("Retry-After"))

	// A correctly signed delivery is always accepted, even from the exhausted
	// address; another address is unaffected too.
	assert.Equal(t, http.StatusOK, webhookDeliver(s, "203.0.113.7:3333", good, payload).Code)
	assert.Equal(t, http.StatusOK, webhookDeliver(s, "198.51.100.9:4444", good, payload).Code)
	assert.Equal(t, http.StatusUnauthorized, webhookDeliver(s, "198.51.100.9:4444", "sha256=bad", payload).Code)
}

func TestWebhookIngress_FailureBudgetIsPerReceiver(t *testing.T) {
	s := webhookFailFixture(t)
	spec, _ := json.Marshal(map[string]any{
		"trigger": map[string]any{"job": "build"},
		"auth":    map[string]any{"type": "hmac-sha256", "secretRef": "webhook-secret"},
	})
	_, err := s.store.UpsertWebhookReceiver(t.Context(), "other-hook", spec)
	require.NoError(t, err)
	payload := []byte(`{"event":"push"}`)
	for i := 0; i <= webhookFailBurst; i++ {
		webhookDeliver(s, "203.0.113.7:1111", "sha256=bad", payload)
	}
	require.Equal(t, http.StatusTooManyRequests, webhookDeliver(s, "203.0.113.7:1111", "sha256=bad", payload).Code)

	req := httptest.NewRequest(http.MethodPost, "/webhook/other-hook", bytes.NewReader(payload))
	req.RemoteAddr = "203.0.113.7:1111"
	req.Header.Set("X-Signature", "sha256=bad")
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	assert.Equal(t, http.StatusUnauthorized, rec.Code, "another receiver from the same address is not throttled")
}

func TestWebhookIngress_ValidDeliveriesDoNotSpendTheFailureBudget(t *testing.T) {
	s := webhookFailFixture(t)
	payload := []byte(`{"event":"push"}`)
	mac := hmac.New(sha256.New, []byte("mysecret"))
	mac.Write(payload)
	good := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	for i := 0; i < webhookFailBurst*2; i++ {
		require.Equal(t, http.StatusOK, webhookDeliver(s, "203.0.113.7:1111", good, payload).Code)
	}
	assert.Equal(t, http.StatusUnauthorized, webhookDeliver(s, "203.0.113.7:1111", "sha256=bad", payload).Code)
}

func TestWebhookIngress_UnknownReceiverStays404(t *testing.T) {
	s, _ := newTestServer(t)
	req := httptest.NewRequest(http.MethodPost, "/webhook/nope", bytes.NewReader([]byte(`{}`)))
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	assert.Equal(t, http.StatusNotFound, rec.Code)
}

// A flood of failed deliveries logs one "verification failed" line per
// receiver and reason per interval, with the number of dropped lines on the
// next one; every failure is still counted in the metric and answered.
func TestWebhookIngress_VerificationFailureLogIsRateLimited(t *testing.T) {
	s := webhookFailFixture(t)
	now := time.Unix(2_000_000, 0)
	s.clock = func() time.Time { return now }
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	payload := []byte(`{"event":"push"}`)

	const flood = 50
	for i := 0; i < flood; i++ {
		webhookDeliver(s, "203.0.113.7:1111", "sha256=bad", payload)
	}
	assert.Equal(t, 1, strings.Count(buf.String(), "webhook ingress: verification failed"), buf.String())
	assert.NotContains(t, buf.String(), "suppressed")

	now = now.Add(webhookLogInterval)
	buf.Reset()
	webhookDeliver(s, "203.0.113.7:1111", "sha256=bad", payload)
	assert.Equal(t, 1, strings.Count(buf.String(), "webhook ingress: verification failed"), buf.String())
	assert.Contains(t, buf.String(), "suppressed="+strconv.Itoa(flood-1))
}
