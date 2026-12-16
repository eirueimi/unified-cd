package cli

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRunList_EscapesJobName verifies special characters in the job name
// reach the server intact instead of corrupting the query string.
func TestRunList_EscapesJobName(t *testing.T) {
	const job = "a&b c+d#e"
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.URL.Query().Get("jobName")
		fmt.Fprint(w, `[]`)
	}))
	defer srv.Close()
	cfg := Config{Server: srv.URL, Token: "tok"}
	cmd := newRunListCmd(func() (Config, error) { return cfg, nil }, srv.Client())
	cmd.SetArgs([]string{"--job", job})
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	require.NoError(t, cmd.Execute())
	assert.Equal(t, job, got)
}
