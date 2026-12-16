package cli

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// logsToolsServer fakes the log view endpoints over a fixed set of lines.
// Lines have seq 1..n; line i has stepIndex steps[i-1]. It records requests.
type logsToolsServer struct {
	*httptest.Server
	mu       sync.Mutex
	requests []string
}

func (s *logsToolsServer) reqs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.requests...)
}

func newLogsToolsServer(t *testing.T, texts []string, steps []int, status string) *logsToolsServer {
	t.Helper()
	ls := &logsToolsServer{}
	view := func(r *http.Request) (idx []int) {
		want := map[string]bool{}
		if v := r.URL.Query().Get("steps"); v != "" {
			for _, p := range strings.Split(v, ",") {
				want[p] = true
			}
		}
		for i := range texts {
			if len(want) == 0 || want[fmt.Sprint(steps[i])] {
				idx = append(idx, i)
			}
		}
		return idx
	}
	lineJSON := func(i int) string {
		return fmt.Sprintf(`{"seq":%d,"stepIndex":%d,"line":%q,"timestamp":"2026-07-14T10:24:01Z"}`, i+1, steps[i], texts[i])
	}
	ls.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ls.mu.Lock()
		ls.requests = append(ls.requests, r.URL.RequestURI())
		ls.mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer tok" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		p := r.URL.Path
		switch {
		case strings.HasSuffix(p, "/steps"):
			fmt.Fprint(w, onlyStepSteps)
		case strings.HasSuffix(p, "/logs/stats"):
			v := view(r)
			max := 0
			if len(v) > 0 {
				max = v[len(v)-1] + 1
			}
			fmt.Fprintf(w, `{"count":%d,"minSeq":1,"maxSeq":%d}`, len(v), max)
		case strings.HasSuffix(p, "/logs/range"):
			v := view(r)
			var off, lim int
			fmt.Sscan(r.URL.Query().Get("offset"), &off)
			fmt.Sscan(r.URL.Query().Get("limit"), &lim)
			var parts []string
			for k := off; k < len(v) && k < off+lim; k++ {
				parts = append(parts, lineJSON(v[k]))
			}
			fmt.Fprintf(w, "[%s]", strings.Join(parts, ","))
		case strings.HasSuffix(p, "/logs/search"):
			q := strings.ToLower(r.URL.Query().Get("q"))
			var parts []string
			total := 0
			for row, i := range view(r) {
				if strings.Contains(strings.ToLower(texts[i]), q) {
					total++
					parts = append(parts, fmt.Sprintf(`{"row":%d,"seq":%d,"stepIndex":%d}`, row, i+1, steps[i]))
				}
			}
			fmt.Fprintf(w, `{"total":%d,"matches":[%s]}`, total, strings.Join(parts, ","))
		case strings.HasSuffix(p, "/logs"):
			var after int
			fmt.Sscan(r.URL.Query().Get("after"), &after)
			var parts []string
			for i := range texts {
				if i+1 > after {
					parts = append(parts, lineJSON(i))
				}
			}
			fmt.Fprintf(w, "[%s]", strings.Join(parts, ","))
		default:
			fmt.Fprintf(w, `{"id":"r1","status":%q}`, status)
		}
	}))
	t.Cleanup(ls.Close)
	return ls
}

func runLogsTools(t *testing.T, srvURL string, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	cfg := Config{Server: srvURL, Token: "tok"}
	cmd := newLogsCmd(func() (Config, error) { return cfg, nil })
	cmd.SetArgs(append([]string{"r1"}, args...))
	var out, errb bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errb)
	err = cmd.Execute()
	return out.String(), errb.String(), err
}

// steps by line: seq1 sys(-1), 2 build(0), 3 test(1), 4 build(0), 5 deploy(2), 6 test(1)
var (
	ltTexts = []string{"boot", "compile ERROR one", "ok", "Error two", "shipping", "all good"}
	ltSteps = []int{-1, 0, 1, 0, 2, 1}
)

func TestLogsTail_LastN(t *testing.T) {
	srv := newLogsToolsServer(t, ltTexts, ltSteps, "Succeeded")
	out, _, err := runLogsTools(t, srv.URL, "--tail", "2")
	require.NoError(t, err)
	assert.Equal(t, "shipping\nall good\n", out)
}

func TestLogsTail_MoreThanAvailable(t *testing.T) {
	srv := newLogsToolsServer(t, ltTexts, ltSteps, "Succeeded")
	out, _, err := runLogsTools(t, srv.URL, "--tail", "100")
	require.NoError(t, err)
	assert.Equal(t, "boot\ncompile ERROR one\nok\nError two\nshipping\nall good\n", out)
}

func TestLogsTail_OnlyStepPassesResolvedIndices(t *testing.T) {
	srv := newLogsToolsServer(t, ltTexts, ltSteps, "Succeeded")
	out, _, err := runLogsTools(t, srv.URL, "--tail", "1", "--only-step", "build,test")
	require.NoError(t, err)
	assert.Equal(t, "all good\n", out)
	var sawSteps bool
	for _, r := range srv.reqs() {
		if strings.Contains(r, "/logs/stats") || strings.Contains(r, "/logs/range") {
			assert.Contains(t, r, "steps=0%2C1")
			sawSteps = true
		}
	}
	assert.True(t, sawSteps)
}

func TestLogsTail_WithTimestampsAndStep(t *testing.T) {
	srv := newLogsToolsServer(t, ltTexts, ltSteps, "Succeeded")
	out, _, err := runLogsTools(t, srv.URL, "--tail", "1", "--step")
	require.NoError(t, err)
	assert.Equal(t, "[test] all good\n", out)
}

func TestLogsTail_FollowContinuesFromLastSeq(t *testing.T) {
	srv := newLogsToolsServer(t, ltTexts, ltSteps, "Succeeded")
	out, _, err := runLogsTools(t, srv.URL, "--tail", "2", "-f")
	require.NoError(t, err)
	// Run is already terminal: prints the tail once, then the follow pass
	// finds nothing newer than the last seq and exits without duplicates.
	assert.Equal(t, "shipping\nall good\n", out)
	var after []string
	for _, r := range srv.reqs() {
		if strings.Contains(r, "/logs?after=") {
			after = append(after, r)
		}
	}
	require.NotEmpty(t, after)
	assert.Contains(t, after[0], "after=6")
}

func TestLogsTail_InvalidValues(t *testing.T) {
	srv := newLogsToolsServer(t, ltTexts, ltSteps, "Succeeded")
	for _, v := range []string{"0", "-3"} {
		_, _, err := runLogsTools(t, srv.URL, "--tail", v)
		require.Error(t, err, v)
		assert.Contains(t, err.Error(), "--tail must be at least 1")
	}
	assert.Empty(t, srv.reqs())
}

func TestLogsTail_UnknownStepErrors(t *testing.T) {
	srv := newLogsToolsServer(t, ltTexts, ltSteps, "Succeeded")
	_, _, err := runLogsTools(t, srv.URL, "--tail", "3", "--only-step", "nope")
	require.Error(t, err)
	assert.Contains(t, err.Error(), `no step matches "nope"`)
}

func TestLogsTail_ServerErrorSurfaces(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "log archive unavailable: boom", http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	_, _, err := runLogsTools(t, srv.URL, "--tail", "5")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "log archive unavailable: boom")
}

func TestLogsGrep_PrintsMatchingLines(t *testing.T) {
	srv := newLogsToolsServer(t, ltTexts, ltSteps, "Succeeded")
	out, _, err := runLogsTools(t, srv.URL, "--grep", "error")
	require.NoError(t, err)
	assert.Equal(t, "compile ERROR one\nError two\n", out)
	for _, r := range srv.reqs() {
		if strings.Contains(r, "/logs/search") {
			assert.Contains(t, r, "q=error")
		}
	}
}

func TestLogsGrep_QueryIsEscaped(t *testing.T) {
	srv := newLogsToolsServer(t, ltTexts, ltSteps, "Succeeded")
	_, _, err := runLogsTools(t, srv.URL, "-g", "a&b=c d")
	require.NoError(t, err)
	var found bool
	for _, r := range srv.reqs() {
		if strings.Contains(r, "/logs/search") {
			assert.Contains(t, r, "q=a%26b%3Dc+d")
			found = true
		}
	}
	assert.True(t, found)
}

func TestLogsGrep_OnlyStepAndFormatting(t *testing.T) {
	srv := newLogsToolsServer(t, ltTexts, ltSteps, "Succeeded")
	out, _, err := runLogsTools(t, srv.URL, "--grep", "error", "--only-step", "build", "--step")
	require.NoError(t, err)
	assert.Equal(t, "[build] compile ERROR one\n[build] Error two\n", out)
	out, _, err = runLogsTools(t, srv.URL, "--grep", "error", "--only-step", "test")
	require.NoError(t, err)
	assert.Equal(t, "", out)
}

func TestLogsGrep_Timestamps(t *testing.T) {
	srv := newLogsToolsServer(t, ltTexts, ltSteps, "Succeeded")
	out, _, err := runLogsTools(t, srv.URL, "--grep", "shipping", "-t")
	require.NoError(t, err)
	assert.Regexp(t, `^\d\d:\d\d:\d\d shipping\n$`, out)
}

func TestLogsGrep_TruncationNote(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/logs/search"):
			fmt.Fprint(w, `{"total":2500,"matches":[{"row":0,"seq":1,"stepIndex":0}]}`)
		default:
			fmt.Fprint(w, `[{"seq":1,"stepIndex":0,"line":"x","timestamp":"2026-07-14T10:24:01Z"}]`)
		}
	}))
	defer srv.Close()
	out, errOut, err := runLogsTools(t, srv.URL, "--grep", "x")
	require.NoError(t, err)
	assert.Equal(t, "x\n", out)
	assert.Contains(t, errOut, "first 1 of 2500")
}

func TestLogsGrep_SparseMatchesUseWindows(t *testing.T) {
	srv := newLogsToolsServer(t, ltTexts, ltSteps, "Succeeded")
	_, _, err := runLogsTools(t, srv.URL, "--grep", "o")
	require.NoError(t, err)
	n := 0
	for _, r := range srv.reqs() {
		if strings.Contains(r, "/logs/range") {
			n++
		}
	}
	assert.Equal(t, 1, n, "matches within one page should be loaded with a single range request")
}

func TestLogsGrep_Conflicts(t *testing.T) {
	srv := newLogsToolsServer(t, ltTexts, ltSteps, "Succeeded")
	for _, args := range [][]string{
		{"--grep", "x", "-f"},
		{"--grep", "x", "--tail", "3"},
		{"--grep", ""},
	} {
		_, _, err := runLogsTools(t, srv.URL, args...)
		require.Error(t, err, args)
	}
	assert.Empty(t, srv.reqs())
}

func TestLogsGrep_ServerError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "q is required", http.StatusBadRequest)
	}))
	defer srv.Close()
	_, _, err := runLogsTools(t, srv.URL, "--grep", "x")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "q is required")
}

func archiveServer(t *testing.T, status int, body string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/runs/r1/logs/archive", r.URL.Path)
		assert.Equal(t, "Bearer tok", r.Header.Get("Authorization"))
		if status != http.StatusOK {
			http.Error(w, body, status)
			return
		}
		w.Header().Set("Content-Type", "application/x-ndjson")
		fmt.Fprint(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestLogsDownload_File(t *testing.T) {
	const nd = "{\"seq\":1}\n{\"seq\":2}\n"
	srv := archiveServer(t, http.StatusOK, nd)
	dest := filepath.Join(t.TempDir(), "out.ndjson")
	out, errOut, err := runLogsTools(t, srv.URL, "--download", dest)
	require.NoError(t, err)
	assert.Empty(t, out)
	assert.Contains(t, errOut, "wrote 20 bytes")
	got, err := os.ReadFile(dest)
	require.NoError(t, err)
	assert.Equal(t, nd, string(got))
	entries, _ := os.ReadDir(filepath.Dir(dest))
	assert.Len(t, entries, 1, "no temp file left behind")
}

func TestLogsDownload_Stdout(t *testing.T) {
	srv := archiveServer(t, http.StatusOK, "{\"seq\":1}\n")
	out, _, err := runLogsTools(t, srv.URL, "--download", "-")
	require.NoError(t, err)
	assert.Equal(t, "{\"seq\":1}\n", out)
}

func TestLogsDownload_NotArchivedYet(t *testing.T) {
	srv := archiveServer(t, http.StatusNotFound, "log archive not available yet")
	dir := t.TempDir()
	dest := filepath.Join(dir, "out.ndjson")
	_, _, err := runLogsTools(t, srv.URL, "--download", dest)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no log archive for run r1 yet")
	entries, _ := os.ReadDir(dir)
	assert.Empty(t, entries, "no file or temp file created on 404")
}

func TestLogsDownload_ServerError(t *testing.T) {
	srv := archiveServer(t, http.StatusNotImplemented, "object store not configured")
	_, _, err := runLogsTools(t, srv.URL, "--download", filepath.Join(t.TempDir(), "x"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "object store not configured")
}

func TestLogsDownload_Conflicts(t *testing.T) {
	srv := archiveServer(t, http.StatusOK, "x")
	for _, args := range [][]string{
		{"--download", "f", "-f"},
		{"--download", "f", "--tail", "3"},
		{"--download", "f", "--grep", "x"},
		{"--download", "f", "--only-step", "build"},
		{"--download", "f", "-t"},
		{"--download", ""},
	} {
		_, _, err := runLogsTools(t, srv.URL, args...)
		require.Error(t, err, args)
	}
}
