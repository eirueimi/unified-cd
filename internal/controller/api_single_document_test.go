package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestAPI_Apply_RejectsMultipleDocuments checks that every REST apply endpoint
// answers 400 for a request whose YAML holds more than one non-empty document,
// instead of silently applying the first and dropping the rest, and that a
// single document with leading/trailing separators or comment-only extra
// documents is not rejected for its document count.
func TestAPI_Apply_RejectsMultipleDocuments(t *testing.T) {
	s, pg := newTestServer(t)

	job := func(name string) string {
		return "apiVersion: unified-cd/v1\nkind: Job\nmetadata:\n  name: " + name + "\nspec:\n  steps:\n    - name: s\n      run: echo hi\n"
	}
	res := func(kind, name string) string {
		return "apiVersion: unified-cd/v1\nkind: " + kind + "\nmetadata:\n  name: " + name + "\n"
	}
	endpoints := []struct {
		path string
		one  string
		two  string
	}{
		{"/api/v1/jobs", job("a"), job("a") + "---\n" + job("b")},
		{"/api/v1/schedules", res("Schedule", "a"), res("Schedule", "a") + "---\n" + res("Schedule", "b")},
		{"/api/v1/webhooks", res("WebhookReceiver", "a"), res("WebhookReceiver", "a") + "---\n" + res("WebhookReceiver", "b")},
		{"/api/v1/appsources", res("AppSource", "a"), res("AppSource", "a") + "---\n" + res("AppSource", "b")},
		{"/api/v1/vars", res("Vars", "a"), res("Vars", "a") + "---\n" + res("Vars", "b")},
		{"/api/v1/agent-volumes", res("AgentVolume", "a"), res("AgentVolume", "a") + "---\n" + res("AgentVolume", "b")},
		{"/api/v1/pod-templates", res("PodTemplate", "a"), res("PodTemplate", "a") + "---\n" + res("PodTemplate", "b")},
	}
	post := func(path, yamlText string) *httptest.ResponseRecorder {
		body, err := json.Marshal(map[string]string{"yaml": yamlText})
		require.NoError(t, err)
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer secret")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		s.Router().ServeHTTP(rec, req)
		return rec
	}
	for _, e := range endpoints {
		t.Run(strings.TrimPrefix(e.path, "/api/v1/"), func(t *testing.T) {
			rec := post(e.path, e.two)
			assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			assert.Contains(t, rec.Body.String(), "request YAML has 2 documents; send one resource per request")

			for name, in := range map[string]string{
				"leading separator":  "---\n" + e.one,
				"comment-only extra": e.one + "---\n# nothing\n",
			} {
				rec := post(e.path, in)
				assert.NotContains(t, rec.Body.String(), "documents", "%s: %s", name, rec.Body.String())
			}
		})
	}

	// Leading empty documents are ignored; a request with none is rejected.
	rec := post("/api/v1/jobs", "---\n---\n# note\n---\n"+job("lead2"))
	assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	rec = post("/api/v1/jobs", "---\n# nothing\n")
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Contains(t, rec.Body.String(), "contains no YAML document")

	// A well-formed single Job with a leading separator is still applied.
	rec = post("/api/v1/jobs", "---\n"+job("lead"))
	assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	// A syntax error in any document is a 400, not a silent first-document apply:
	// "A --- B --- <broken>" must not drop B.
	broken := "kind: Vars\nmetadata: [unclosed\n"
	for name, in := range map[string]string{
		"error in a later document":  job("ok1") + "---\n" + job("ok2") + "---\n" + broken,
		"error in the only document": broken,
	} {
		rec := post("/api/v1/jobs", in)
		assert.Equal(t, http.StatusBadRequest, rec.Code, "%s: %s", name, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "invalid yaml:", name)
	}
	_, err := pg.GetJob(context.Background(), "ok1")
	assert.Error(t, err, "nothing may be applied from a stream with a syntax error")
}
