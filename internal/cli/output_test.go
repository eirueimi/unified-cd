package cli

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eirueimi/unified-cd/internal/api"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return string(b)
}

func TestOutputFlag_ReadCommands(t *testing.T) {
	at := time.Date(2026, 7, 5, 10, 30, 0, 0, time.UTC)
	exit := 0
	run := api.Run{ID: "r1", JobName: "build", Status: "Succeeded", TriggeredBy: "alice", CreatedAt: at, UpdatedAt: at}
	steps := []api.StepReport{{Index: 0, Name: "compile", Status: "Succeeded", ExitCode: &exit}}
	routes := map[string]string{
		"/api/v1/jobs":              mustJSON(t, []api.Job{{Name: "build", ID: "j1", UpdatedAt: at}}),
		"/api/v1/runs":              mustJSON(t, []api.Run{run}),
		"/api/v1/runs/r1":           mustJSON(t, run),
		"/api/v1/runs/r1/steps":     mustJSON(t, steps),
		"/api/v1/agents":            mustJSON(t, []api.AgentInfo{{ID: "a1", Hostname: "h", OS: "linux", Labels: []string{"x"}, LastSeenAt: at}}),
		"/api/v1/secrets/":          mustJSON(t, []api.SecretMeta{{ID: "s1", Name: "TOKEN", CreatedAt: at}}),
		"/api/v1/audit":             mustJSON(t, []api.AuditLog{{ID: 1, OccurredAt: at, Actor: "alice", Action: "job.apply", Resource: "build", Status: 200}}),
		"/api/v1/runs/r1/artifacts": mustJSON(t, []api.ArtifactInfo{{Name: "dist"}}),
	}
	// want is the JSON the command must print for -o json.
	want := func(path string) string { return routes[path] }
	runShowWant := `{"run":` + routes["/api/v1/runs/r1"] + `,"steps":` + routes["/api/v1/runs/r1/steps"] + `}`

	cases := []struct {
		name      string
		build     func(resolve func() (Config, error), c *http.Client) *cobra.Command
		args      []string
		wantJSON  string
		wantTable string // substring of the default output
	}{
		{"jobs list", func(r func() (Config, error), c *http.Client) *cobra.Command { return newJobsCmdWithClient(r, c) },
			[]string{"list"}, want("/api/v1/jobs"), "build\t(2026-07-05)"},
		{"run list", func(r func() (Config, error), c *http.Client) *cobra.Command { return newRunCmdWithClient(r, c) },
			[]string{"list", "--job", "build"}, want("/api/v1/runs"), "r1\tSucceeded\t2026-07-05\talice"},
		{"run show", func(r func() (Config, error), c *http.Client) *cobra.Command { return newRunCmdWithClient(r, c) },
			[]string{"show", "r1"}, runShowWant, "Status:      Succeeded"},
		{"agent list", func(r func() (Config, error), c *http.Client) *cobra.Command { return newAgentCmdWithClient(r, c) },
			[]string{"list"}, want("/api/v1/agents"), "a1\th\tlinux\tx\t"},
		{"secret list", func(r func() (Config, error), c *http.Client) *cobra.Command { return newSecretCmd(r) },
			[]string{"list"}, want("/api/v1/secrets/"), "TOKEN\t(2026-07-05)"},
		{"audit list", func(r func() (Config, error), c *http.Client) *cobra.Command { return newAuditCmdWithClient(r, c) },
			[]string{"list"}, want("/api/v1/audit"), "job.apply"},
		{"artifact list", func(r func() (Config, error), c *http.Client) *cobra.Command { return newArtifactCmdWithClient(r, c) },
			[]string{"list", "r1"}, want("/api/v1/runs/r1/artifacts"), "dist\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				body, ok := routes[r.URL.Path]
				if !ok {
					http.NotFound(w, r)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(body))
			}))
			defer srv.Close()
			resolve := func() (Config, error) { return Config{Server: srv.URL, Token: "tok"}, nil }
			exec := func(extra ...string) (string, error) {
				cmd := tc.build(resolve, srv.Client())
				var out strings.Builder
				cmd.SetOut(&out)
				cmd.SetErr(&out)
				cmd.SetArgs(append(append([]string{}, tc.args...), extra...))
				err := cmd.Execute()
				return out.String(), err
			}

			// table is the default and is not JSON.
			def, err := exec()
			require.NoError(t, err)
			assert.Contains(t, def, tc.wantTable)
			explicit, err := exec("-o", "table")
			require.NoError(t, err)
			assert.Equal(t, def, explicit)

			// json parses and equals the server's data.
			out, err := exec("-o", "json")
			require.NoError(t, err)
			var got, wantV any
			require.NoError(t, json.Unmarshal([]byte(out), &got), out)
			require.NoError(t, json.Unmarshal([]byte(tc.wantJSON), &wantV))
			assert.Equal(t, wantV, got)
			out, err = exec("--output", "json")
			require.NoError(t, err)
			require.NoError(t, json.Unmarshal([]byte(out), &got), out)
			assert.Equal(t, wantV, got)

			// yaml parses and carries the same data.
			out, err = exec("-o", "yaml")
			require.NoError(t, err)
			asJSON, err := yaml.YAMLToJSON([]byte(out))
			require.NoError(t, err, out)
			require.NoError(t, json.Unmarshal(asJSON, &got))
			assert.Equal(t, wantV, got)

			// an unknown value fails before any request.
			requests.Store(0)
			_, err = exec("-o", "xml")
			require.Error(t, err)
			assert.Contains(t, err.Error(), `unsupported output format "xml"`)
			assert.Zero(t, requests.Load(), "no request must be made for an invalid -o")
		})
	}
}

func TestOutputFlag_SecretListNeverPrintsValues(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`[{"id":"s1","name":"TOKEN","createdAt":"2026-07-05T10:30:00Z","value":"hunter2"}]`))
	}))
	defer srv.Close()
	cmd := newSecretCmd(func() (Config, error) { return Config{Server: srv.URL, Token: "tok"}, nil })
	var out strings.Builder
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"list", "-o", "json"})
	require.NoError(t, cmd.Execute())
	assert.NotContains(t, out.String(), "hunter2")
	assert.Contains(t, out.String(), "TOKEN")
}

func TestOutputFlag_AppSourceNeverPrintsCredentials(t *testing.T) {
	tr := &captureTransport{
		responseFor: func(path string) (int, []byte) {
			m := api.AppSourceMeta{Name: "p", RepoURL: leakyRepoURL, TargetRevision: "main"}
			if path == "/api/v1/appsources" {
				return http.StatusOK, []byte(mustJSON(t, []api.AppSourceMeta{m}))
			}
			return http.StatusOK, []byte(mustJSON(t, m))
		},
	}
	for _, args := range [][]string{{"list", "-o", "json"}, {"get", "p", "-o", "yaml"}} {
		cmd, out := newTestAppSourceCmd(t, tr, "http://fake")
		cmd.SetArgs(args)
		require.NoError(t, cmd.Execute())
		assert.NotContains(t, out.String(), "s3cr3t", args)
		assert.Contains(t, out.String(), "https://github.com/acme/pipelines")
	}
}

func TestOutputFlag_RunShowToleratesBadSteps(t *testing.T) {
	assert.JSONEq(t, `{"run":{"id":"r1"},"steps":[]}`, string(combineRunShow([]byte(`{"id":"r1"}`), []byte(`not json`))))
	assert.JSONEq(t, `{"run":{"id":"r1"},"steps":[]}`, string(combineRunShow([]byte(`{"id":"r1"}`), []byte(`null`))))
}

func TestOutputFlag_NullListPrintsEmptyList(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("null"))
	}))
	defer srv.Close()
	resolve := func() (Config, error) { return Config{Server: srv.URL, Token: "tok"}, nil }
	c := srv.Client()
	builders := map[string]struct {
		build func() *cobra.Command
		args  []string
	}{
		"jobs list":     {func() *cobra.Command { return newJobsCmdWithClient(resolve, c) }, []string{"list"}},
		"run list":      {func() *cobra.Command { return newRunCmdWithClient(resolve, c) }, []string{"list", "--job", "j"}},
		"run active":    {func() *cobra.Command { return newRunCmdWithClient(resolve, c) }, []string{"list-active"}},
		"agent list":    {func() *cobra.Command { return newAgentCmdWithClient(resolve, c) }, []string{"list"}},
		"secret list":   {func() *cobra.Command { return newSecretCmd(resolve) }, []string{"list"}},
		"audit list":    {func() *cobra.Command { return newAuditCmdWithClient(resolve, c) }, []string{"list"}},
		"token list":    {func() *cobra.Command { return newTokenCmdWithClient(resolve, c) }, []string{"list"}},
		"artifact list": {func() *cobra.Command { return newArtifactCmdWithClient(resolve, c) }, []string{"list", "r1"}},
	}
	for name, b := range builders {
		for format, want := range map[string]string{"json": "[]\n", "yaml": "[]\n"} {
			cmd := b.build()
			var out strings.Builder
			cmd.SetOut(&out)
			cmd.SetArgs(append(append([]string{}, b.args...), "-o", format))
			require.NoError(t, cmd.Execute(), name)
			assert.Equal(t, want, out.String(), name+" "+format)
		}
	}
}
