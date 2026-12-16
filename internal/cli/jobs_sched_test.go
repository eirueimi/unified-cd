package cli

import (
	"bytes"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestJobsSchedulability_Schedulable(t *testing.T) {
	tr := &captureTransport{responseFor: func(path string) (int, []byte) {
		return http.StatusOK, []byte(`{"requiredCaps":["container"],"selector":["gpu=true"],"satisfiable":true,"requiredVolumes":[["cache"],["a","b"]],"selectorDependsOnParams":true,"ignoredOnHost":["podTemplate x sets nodeSelector"]}`)
	}}
	cmd, out := newTestJobsCmd(t, tr, "http://fake")
	cmd.SetArgs([]string{"schedulability", "build"})
	require.NoError(t, cmd.Execute())
	require.Len(t, tr.records, 1)
	assert.Equal(t, "/api/v1/jobs/build/schedulability", tr.records[0].path)
	assert.Equal(t, "Bearer tok", tr.records[0].authorization)
	s := out.String()
	assert.Contains(t, s, "Job build: schedulable")
	assert.Contains(t, s, "Capabilities:  container")
	assert.Contains(t, s, "Agent labels:  gpu=true")
	assert.Contains(t, s, "Volumes:       cache, (a | b)")
	assert.Contains(t, s, "only resolved when a run is triggered")
	assert.Contains(t, s, "podTemplate x sets nodeSelector")
}

func TestJobsSchedulability_NotSchedulableExitsNonZero(t *testing.T) {
	tr := &captureTransport{responseFor: func(path string) (int, []byte) {
		return http.StatusOK, []byte(`{"requiredCaps":["pod"],"selector":null,"satisfiable":false,"reason":"no registered agent provides capability pod"}`)
	}}
	cmd, out := newTestJobsCmd(t, tr, "http://fake")
	cmd.SetArgs([]string{"schedulability", "build"})
	cmd.SetErr(&bytes.Buffer{})
	err := cmd.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not schedulable")
	assert.Contains(t, out.String(), "NOT schedulable")
	assert.Contains(t, out.String(), "Reason:        no registered agent provides capability pod")
	assert.Contains(t, out.String(), "Agent labels:  (none)")
}

func TestJobsSchedulability_EscapesNameSegments(t *testing.T) {
	tr := &captureTransport{responseFor: func(path string) (int, []byte) {
		return http.StatusOK, []byte(`{"satisfiable":true}`)
	}}
	cmd, _ := newTestJobsCmd(t, tr, "http://fake")
	cmd.SetArgs([]string{"schedulability", "team a/build?x#y"})
	require.NoError(t, cmd.Execute())
	assert.Equal(t, "/api/v1/jobs/team%20a/build%3Fx%23y/schedulability", tr.records[0].path)
}

func TestJobsSchedulability_NotFound(t *testing.T) {
	tr := &captureTransport{responseFor: func(path string) (int, []byte) {
		return http.StatusNotFound, []byte("job not found\n")
	}}
	cmd, _ := newTestJobsCmd(t, tr, "http://fake")
	cmd.SetArgs([]string{"schedulability", "nope"})
	cmd.SetErr(&bytes.Buffer{})
	err := cmd.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "job not found")
}

func TestJobsSchedulability_RequiresName(t *testing.T) {
	tr := &captureTransport{responseFor: func(path string) (int, []byte) { return http.StatusOK, []byte("{}") }}
	cmd, _ := newTestJobsCmd(t, tr, "http://fake")
	cmd.SetArgs([]string{"schedulability"})
	cmd.SetErr(&bytes.Buffer{})
	require.Error(t, cmd.Execute())
	assert.Empty(t, tr.records)
}

func TestJobsSchedulability_BadJSON(t *testing.T) {
	tr := &captureTransport{responseFor: func(path string) (int, []byte) { return http.StatusOK, []byte("not json") }}
	cmd, _ := newTestJobsCmd(t, tr, "http://fake")
	cmd.SetArgs([]string{"schedulability", "x"})
	cmd.SetErr(&bytes.Buffer{})
	require.Error(t, cmd.Execute())
}
