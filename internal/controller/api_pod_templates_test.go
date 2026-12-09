package controller

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/eirueimi/unified-cd/internal/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const podTemplateGolangYAML = `apiVersion: unified-cd/v1
kind: PodTemplate
metadata:
  name: golang
spec:
  template:
    serviceAccountName: builder
    containers:
      - name: go
        image: golang:1.22
`

func podTemplateReq(t *testing.T, s *Server, token, method, path, yaml string) *httptest.ResponseRecorder {
	t.Helper()
	var req *http.Request
	if method == http.MethodPost {
		body, err := json.Marshal(api.ApplyPodTemplateRequest{YAML: yaml})
		require.NoError(t, err)
		req = httptest.NewRequest(method, path, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
	} else {
		req = httptest.NewRequest(method, path, nil)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	return rec
}

func TestPodTemplateAPI_ApplyListGetDelete(t *testing.T) {
	s, _ := newTestServer(t)

	rec := podTemplateReq(t, s, "secret", http.MethodPost, "/api/v1/pod-templates", podTemplateGolangYAML)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var meta api.PodTemplateMeta
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &meta))
	assert.Equal(t, "golang", meta.Name)
	assert.Equal(t, "kubernetes-only", meta.Class)
	assert.Equal(t, `podTemplate "golang" sets serviceAccountName`, meta.Reason)

	rec = podTemplateReq(t, s, "secret", http.MethodGet, "/api/v1/pod-templates", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var list []api.PodTemplateMeta
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &list))
	require.Len(t, list, 1)
	assert.Nil(t, list[0].UsedByJobs)

	rec = podTemplateReq(t, s, "secret", http.MethodGet, "/api/v1/pod-templates/golang", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var got api.PodTemplateMeta
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	require.NotNil(t, got.UsedByJobs)
	assert.Equal(t, 0, *got.UsedByJobs)

	rec = podTemplateReq(t, s, "secret", http.MethodDelete, "/api/v1/pod-templates/golang", "")
	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
	rec = podTemplateReq(t, s, "secret", http.MethodGet, "/api/v1/pod-templates/golang", "")
	assert.Equal(t, http.StatusNotFound, rec.Code)
}

func TestPodTemplateAPI_PortableClass(t *testing.T) {
	s, _ := newTestServer(t)
	y := "apiVersion: unified-cd/v1\nkind: PodTemplate\nmetadata:\n  name: plain\nspec:\n  template:\n    containers:\n      - name: tools\n        image: alpine\n"
	rec := podTemplateReq(t, s, "secret", http.MethodPost, "/api/v1/pod-templates", y)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var meta api.PodTemplateMeta
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &meta))
	assert.Equal(t, "portable", meta.Class)
	assert.Empty(t, meta.Reason)
}

func TestPodTemplateAPI_InvalidYAML400(t *testing.T) {
	s, _ := newTestServer(t)
	y := "apiVersion: unified-cd/v1\nkind: PodTemplate\nmetadata:\n  name: bad\nspec:\n  template:\n    containers:\n      - name: ucd-shim\n        image: x\n"
	rec := podTemplateReq(t, s, "secret", http.MethodPost, "/api/v1/pod-templates", y)
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "is reserved")
}

func TestPodTemplateAPI_SizeCap400(t *testing.T) {
	s, _ := newTestServer(t)
	y := "apiVersion: unified-cd/v1\nkind: PodTemplate\nmetadata:\n  name: big\nspec:\n  template:\n    containers:\n      - name: tools\n        image: x\n        env:\n          - name: BIG\n            value: " + strings.Repeat("a", 70*1024) + "\n"
	rec := podTemplateReq(t, s, "secret", http.MethodPost, "/api/v1/pod-templates", y)
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "the limit is 65536 (64 KiB)")
}

func TestPodTemplateAPI_Authz(t *testing.T) {
	s, pg := newTestServer(t)
	makeRolePAT(t, s, pg, "pt_view", "viewer")
	makeRolePAT(t, s, pg, "pt_dev", "developer")
	makeRolePAT(t, s, pg, "pt_admin", "admin")
	body, err := json.Marshal(api.ApplyPodTemplateRequest{YAML: podTemplateGolangYAML})
	require.NoError(t, err)

	assert.Equal(t, http.StatusOK, doReq(t, s, http.MethodGet, "/api/v1/pod-templates", "pt_view", nil))
	assert.Equal(t, http.StatusForbidden, doReq(t, s, http.MethodDelete, "/api/v1/pod-templates/golang", "pt_view", nil))
	assert.Equal(t, http.StatusUnauthorized, doReq(t, s, http.MethodGet, "/api/v1/pod-templates", "", nil))
	assert.Equal(t, http.StatusForbidden, doReq(t, s, http.MethodPost, "/api/v1/pod-templates", "pt_view", body))
	assert.Equal(t, http.StatusForbidden, doReq(t, s, http.MethodPost, "/api/v1/pod-templates", "pt_dev", body))
	assert.Equal(t, http.StatusForbidden, doReq(t, s, http.MethodDelete, "/api/v1/pod-templates/golang", "pt_dev", nil))
	assert.Equal(t, http.StatusOK, doReq(t, s, http.MethodPost, "/api/v1/pod-templates", "pt_admin", body))
	assert.Equal(t, http.StatusOK, doReq(t, s, http.MethodGet, "/api/v1/pod-templates/golang", "pt_view", nil))
}
