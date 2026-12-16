package cli

import (
	"bytes"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

func TestJobsSchedulability_OutputJSONKeepsExitStatus(t *testing.T) {
	body := `{"requiredCaps":["pod"],"satisfiable":false,"reason":"no agent"}`
	tr := &captureTransport{responseFor: func(path string) (int, []byte) {
		return http.StatusOK, []byte(body)
	}}
	cmd, out := newTestJobsCmd(t, tr, "http://fake")
	cmd.SetArgs([]string{"schedulability", "build", "-o", "json"})
	cmd.SetErr(&bytes.Buffer{})
	err := cmd.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not schedulable")
	assert.JSONEq(t, body, out.String())
}

func TestJobsSchedulability_OutputYAML(t *testing.T) {
	tr := &captureTransport{responseFor: func(path string) (int, []byte) {
		return http.StatusOK, []byte(`{"satisfiable":true}`)
	}}
	cmd, out := newTestJobsCmd(t, tr, "http://fake")
	cmd.SetArgs([]string{"schedulability", "build", "-o", "yaml"})
	require.NoError(t, cmd.Execute())
	var got map[string]any
	require.NoError(t, yaml.Unmarshal([]byte(out.String()), &got))
	assert.Equal(t, true, got["satisfiable"])
}

func TestWhoami_OutputJSON(t *testing.T) {
	body := `{"name":"alice","kind":"pat","role":"","permissions":{"global":["jobs.read"]}}`
	tr := &captureTransport{responseFor: func(path string) (int, []byte) {
		return http.StatusOK, []byte(body)
	}}
	out, run := newTestWhoamiCmd(tr)
	require.NoError(t, run("-o", "json"))
	var got map[string]any
	require.NoError(t, json.Unmarshal([]byte(out.String()), &got))
	assert.JSONEq(t, body, out.String())
}

func TestWhoami_InvalidOutputMakesNoRequest(t *testing.T) {
	tr := &captureTransport{responseFor: func(path string) (int, []byte) {
		return http.StatusOK, []byte(`{}`)
	}}
	_, run := newTestWhoamiCmd(tr)
	require.Error(t, run("-o", "xml"))
	assert.Empty(t, tr.records)
}
