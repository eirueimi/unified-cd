package cli

import (
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestWhoamiCmd(tr *captureTransport) (*strings.Builder, func(args ...string) error) {
	cfg := Config{Server: "http://fake", Token: "s3cr3t-token-value"}
	cmd := newWhoamiCmdWithClient(func() (Config, error) { return cfg, nil }, &http.Client{Transport: tr})
	var out strings.Builder
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	return &out, func(args ...string) error { cmd.SetArgs(args); return cmd.Execute() }
}

func TestWhoami_PrintsIdentityAndPermissions(t *testing.T) {
	tr := &captureTransport{responseFor: func(path string) (int, []byte) {
		return http.StatusOK, []byte(`{"name":"alice@example.com","kind":"session","role":"developer","sub":"abc123","email":"alice@example.com","accountId":"acc-1","permissions":{"global":["job.read","run.trigger"],"folders":{"team/b":["job.apply"],"team/a":["job.delete","job.apply"]}}}`)
	}}
	out, run := newTestWhoamiCmd(tr)
	require.NoError(t, run())
	require.Len(t, tr.records, 1)
	assert.Equal(t, "/api/v1/auth/me", tr.records[0].path)
	assert.Equal(t, "Bearer s3cr3t-token-value", tr.records[0].authorization)
	s := out.String()
	assert.Contains(t, s, "Name:         alice@example.com")
	assert.Contains(t, s, "Auth method:  session")
	assert.Contains(t, s, "Role:         developer")
	assert.Contains(t, s, "Subject:      abc123")
	assert.Contains(t, s, "Account ID:   acc-1")
	assert.Contains(t, s, "global\tjob.read, run.trigger")
	assert.Contains(t, s, "folder team/a\tjob.delete, job.apply")
	assert.Less(t, strings.Index(s, "folder team/a"), strings.Index(s, "folder team/b"))
	assert.NotContains(t, s, "s3cr3t-token-value")
}

func TestWhoami_MinimalPAT(t *testing.T) {
	tr := &captureTransport{responseFor: func(path string) (int, []byte) {
		return http.StatusOK, []byte(`{"name":"ci","kind":"pat","role":"","permissions":{"global":[],"folders":{}}}`)
	}}
	out, run := newTestWhoamiCmd(tr)
	require.NoError(t, run())
	s := out.String()
	assert.Contains(t, s, "Role:         -")
	assert.Contains(t, s, "global\t-")
	assert.NotContains(t, s, "Email:")
	assert.NotContains(t, s, "s3cr3t-token-value")
}

func TestWhoami_Unauthorized(t *testing.T) {
	tr := &captureTransport{responseFor: func(path string) (int, []byte) {
		return http.StatusUnauthorized, []byte("unauthorized\n")
	}}
	_, run := newTestWhoamiCmd(tr)
	err := run()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unauthorized")
	assert.NotContains(t, err.Error(), "s3cr3t-token-value")
}

func TestWhoami_RejectsArgs(t *testing.T) {
	tr := &captureTransport{responseFor: func(path string) (int, []byte) { return http.StatusOK, []byte("{}") }}
	_, run := newTestWhoamiCmd(tr)
	require.Error(t, run("extra"))
	assert.Empty(t, tr.records)
}

func TestWhoami_RegisteredOnRoot(t *testing.T) {
	root := NewRoot()
	c, _, err := root.Find([]string{"whoami"})
	require.NoError(t, err)
	assert.Equal(t, "whoami", c.Name())
}
