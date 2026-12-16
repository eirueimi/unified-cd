package cli

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const onlyStepSteps = `[{"index":0,"name":"build"},{"index":1,"name":"test","variant":"a"},{"index":1,"name":"test","variant":"b"},{"index":2,"name":"deploy"}]`

const onlyStepLogs = `[` +
	`{"seq":1,"stepIndex":-1,"line":"sys","timestamp":"2026-07-14T10:24:01Z"},` +
	`{"seq":2,"stepIndex":0,"line":"b1","timestamp":"2026-07-14T10:24:01Z"},` +
	`{"seq":3,"stepIndex":1,"line":"t1","timestamp":"2026-07-14T10:24:01Z"},` +
	`{"seq":4,"stepIndex":2,"line":"d1","timestamp":"2026-07-14T10:24:01Z"}]`

func runOnlyStep(t *testing.T, srvURL string, args ...string) (string, error) {
	t.Helper()
	cfg := Config{Server: srvURL, Token: "tok"}
	cmd := newLogsCmd(func() (Config, error) { return cfg, nil })
	cmd.SetArgs(append([]string{"r1"}, args...))
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	err := cmd.Execute()
	return out.String(), err
}

func onlyStepServer(steps string) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/steps"):
			fmt.Fprint(w, steps)
		case strings.Contains(r.URL.Path, "/logs"):
			fmt.Fprint(w, onlyStepLogs)
		default:
			fmt.Fprint(w, `{"id":"r1","status":"Succeeded"}`)
		}
	}))
}

func TestLogsOnlyStep_Name(t *testing.T) {
	srv := onlyStepServer(onlyStepSteps)
	defer srv.Close()
	out, err := runOnlyStep(t, srv.URL, "--only-step", "build")
	require.NoError(t, err)
	assert.Equal(t, "b1\n", out)
}

func TestLogsOnlyStep_IndexAndRepeatAndComma(t *testing.T) {
	srv := onlyStepServer(onlyStepSteps)
	defer srv.Close()
	out, err := runOnlyStep(t, srv.URL, "--only-step", "2", "--only-step", "build,System")
	require.NoError(t, err)
	assert.Equal(t, "sys\nb1\nd1\n", out)
}

func TestLogsOnlyStep_System(t *testing.T) {
	srv := onlyStepServer(onlyStepSteps)
	defer srv.Close()
	out, err := runOnlyStep(t, srv.URL, "--only-step", "system")
	require.NoError(t, err)
	assert.Equal(t, "sys\n", out)
}

func TestLogsOnlyStep_MatrixVariantsShareIndex(t *testing.T) {
	srv := onlyStepServer(onlyStepSteps)
	defer srv.Close()
	out, err := runOnlyStep(t, srv.URL, "--only-step", "test", "--step")
	require.NoError(t, err)
	assert.Equal(t, "[test] t1\n", out)
}

func TestLogsOnlyStep_UnknownNameListsSteps(t *testing.T) {
	srv := onlyStepServer(onlyStepSteps)
	defer srv.Close()
	out, err := runOnlyStep(t, srv.URL, "--only-step", "nope")
	require.Error(t, err)
	assert.Empty(t, out)
	assert.Contains(t, err.Error(), `"nope"`)
	assert.Contains(t, err.Error(), "build, deploy, test")
}

func TestLogsOnlyStep_StepsFetchFailureIsError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	_, err := runOnlyStep(t, srv.URL, "--only-step", "build")
	require.Error(t, err)
}

func TestLogsOnlyStep_FollowAdvancesAfterPastFilteredLines(t *testing.T) {
	var afters []string
	var polls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/steps"):
			fmt.Fprint(w, onlyStepSteps)
		case strings.Contains(r.URL.Path, "/logs"):
			afters = append(afters, r.URL.Query().Get("after"))
			if polls.Add(1) == 1 {
				fmt.Fprint(w, onlyStepLogs)
			} else {
				fmt.Fprint(w, `[]`)
			}
		default:
			status := "Running"
			if polls.Load() >= 2 {
				status = "Succeeded"
			}
			fmt.Fprintf(w, `{"id":"r1","status":%q}`, status)
		}
	}))
	defer srv.Close()
	out, err := runOnlyStep(t, srv.URL, "-f", "--only-step", "build")
	require.NoError(t, err)
	assert.Equal(t, "b1\n", out)
	require.GreaterOrEqual(t, len(afters), 2)
	assert.Equal(t, "4", afters[1], "after must advance past filtered-out lines")
}

func TestLogsOnlyStep_FollowPendingResolvesLater(t *testing.T) {
	var stepCalls atomic.Int32
	var logCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/steps"):
			if stepCalls.Add(1) < 3 {
				fmt.Fprint(w, `[]`)
			} else {
				fmt.Fprint(w, onlyStepSteps)
			}
		case strings.Contains(r.URL.Path, "/logs"):
			if logCalls.Add(1) < 3 {
				fmt.Fprint(w, `[]`)
			} else {
				fmt.Fprint(w, onlyStepLogs)
			}
		default:
			status := "Running"
			if logCalls.Load() >= 3 {
				status = "Succeeded"
			}
			fmt.Fprintf(w, `{"id":"r1","status":%q}`, status)
		}
	}))
	defer srv.Close()
	out, err := runOnlyStep(t, srv.URL, "-f", "--only-step", "build")
	require.NoError(t, err)
	assert.Equal(t, "b1\n", out)
}

func TestLogsOnlyStep_FollowPendingErrorsAtTerminal(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/steps"):
			fmt.Fprint(w, `[]`)
		case strings.Contains(r.URL.Path, "/logs"):
			fmt.Fprint(w, `[]`)
		default:
			fmt.Fprint(w, `{"id":"r1","status":"Failed"}`)
		}
	}))
	defer srv.Close()
	_, err := runOnlyStep(t, srv.URL, "-f", "--only-step", "build")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "none reported")
}
