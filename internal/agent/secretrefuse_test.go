package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/eirueimi/unified-cd/internal/api"
	"github.com/eirueimi/unified-cd/internal/dsl"
	"github.com/eirueimi/unified-cd/internal/objectstore"
	"github.com/eirueimi/unified-cd/internal/secrets"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A secret with JSON-special and URL-special characters and no whitespace (it
// is also used as a matrix item, so no "/").
const specialSecret = `p"a\ss<w&rd=é`

func TestRefuseSecret(t *testing.T) {
	m := secrets.NewMasker([]string{specialSecret})
	assert.NoError(t, refuseSecret(m, "cache key", "deps-v1"))
	assert.NoError(t, refuseSecret(m, "cache key", ""))
	assert.NoError(t, refuseSecret(nil, "cache key", specialSecret), "a nil masker detects nothing")
	assert.NoError(t, refuseSecret(secrets.NoOpMasker, "cache key", specialSecret), "NoOpMasker is a no-op")

	err := refuseSecret(m, "cache key", "deps-"+specialSecret)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cache key contains a secret value")
	assert.NotContains(t, err.Error(), specialSecret)
	// The URL-escaped form is detected too (the masker registers it).
	assert.Error(t, refuseSecret(m, "cache key", "deps-p%22a%5Css%3Cw%26rd%3D%C3%A9"))
}

// recordingServer is a fake controller that records every request body and
// serves the minimum a run needs. Any child-run or object-transfer request is
// visible in paths.
type recordingServer struct {
	mu     sync.Mutex
	paths  []string
	bodies []string
	secret map[string]string
}

func newRecordingServer(t *testing.T, agentID string, secretVals map[string]string) (*recordingServer, *httptest.Server) {
	t.Helper()
	rs := &recordingServer{secret: secretVals}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		rs.mu.Lock()
		rs.paths = append(rs.paths, r.Method+" "+r.URL.RequestURI())
		rs.bodies = append(rs.bodies, string(b))
		rs.mu.Unlock()
		switch {
		case strings.HasSuffix(r.URL.Path, "/secrets/fetch"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(api.AgentFetchSecretsResponse{Secrets: rs.secret})
		case strings.HasSuffix(r.URL.Path, "/children"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(api.Run{ID: "child-1", Status: api.RunSucceeded})
		case strings.HasPrefix(r.URL.Path, "/api/v1/runs/"):
			w.Header().Set("Content-Type", "application/json")
			if strings.HasSuffix(r.URL.Path, "/outputs") {
				_ = json.NewEncoder(w).Encode(api.RunOutputs{Outputs: map[string]string{}})
			} else {
				_ = json.NewEncoder(w).Encode(api.Run{ID: "child-1", Status: api.RunSucceeded})
			}
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	t.Cleanup(srv.Close)
	return rs, srv
}

func (rs *recordingServer) sawPath(substr string) bool {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	for _, p := range rs.paths {
		if strings.Contains(p, substr) {
			return true
		}
	}
	return false
}

// assertNeverSent fails when the secret (raw, JSON-escaped or URL-escaped)
// appears in any request the controller saw.
func (rs *recordingServer) assertNeverSent(t *testing.T, secret string) {
	t.Helper()
	esc, _ := json.Marshal(secret)
	rs.mu.Lock()
	defer rs.mu.Unlock()
	for i, b := range rs.bodies {
		assert.NotContains(t, b, secret, "request %s", rs.paths[i])
		assert.NotContains(t, b, strings.Trim(string(esc), `"`), "request %s", rs.paths[i])
		assert.NotContains(t, rs.paths[i], secret)
	}
}

func (rs *recordingServer) logLines() []string {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	var out []string
	for i, p := range rs.paths {
		if !strings.Contains(p, "/logs/bulk") {
			continue
		}
		var reqs []api.LogAppendRequest
		if json.Unmarshal([]byte(rs.bodies[i]), &reqs) == nil {
			for _, r := range reqs {
				out = append(out, r.Line)
			}
		}
	}
	return out
}

func (rs *recordingServer) finishStatus() string {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	for i, p := range rs.paths {
		if strings.Contains(p, "/finish") {
			var body struct {
				Status string `json:"status"`
			}
			_ = json.Unmarshal([]byte(rs.bodies[i]), &body)
			return body.Status
		}
	}
	return ""
}

func hasLine(lines []string, fragment string) bool {
	for _, l := range lines {
		if strings.Contains(l, fragment) {
			return true
		}
	}
	return false
}

// callStepWith builds a call step whose param "key" is tpl.
func callStepWith(tpl string) api.ClaimStep {
	return api.ClaimStep{Index: 1, Name: "deploy", Call: &api.ClaimCallStep{Job: "child-job", Params: map[string]string{"key": tpl}}}
}

func secretStepsData(secret string) dsl.TemplateData {
	return dsl.TemplateData{Steps: map[string]dsl.StepData{"tok": {Outputs: map[string]any{"t": secret}}}}
}

func TestExecuteCallStep_RefusesSecretParam(t *testing.T) {
	const agentID = "refuse-call-agent"
	m := secrets.NewMasker([]string{specialSecret})

	for _, idem := range []string{"", "main/s1/call"} {
		t.Run("idempotencyKey="+idem, func(t *testing.T) {
			rs, srv := newRecordingServer(t, agentID, nil)
			client := NewClient(srv.URL, "tok")
			_, childID, err := ExecuteCallStepKeyed(context.Background(), client, agentID, "run-1",
				callStepWith("v-{{ .Steps.tok.Outputs.t }}"), secretStepsData(specialSecret), idem, m)
			require.Error(t, err)
			assert.Empty(t, childID)
			assert.Contains(t, err.Error(), `call param "key" contains a secret value`)
			assert.NotContains(t, err.Error(), specialSecret)
			assert.False(t, rs.sawPath("/children"), "no child run is created")
			rs.assertNeverSent(t, specialSecret)
		})
	}
}

func TestExecuteCallStep_NoSecretUnchanged(t *testing.T) {
	const agentID = "refuse-call-clean-agent"
	m := secrets.NewMasker([]string{specialSecret})
	rs, srv := newRecordingServer(t, agentID, nil)
	_, childID, err := ExecuteCallStepKeyed(context.Background(), NewClient(srv.URL, "tok"), agentID, "run-1",
		callStepWith("v-{{ .Steps.tok.Outputs.t }}"), secretStepsData("plain"), "", m)
	require.NoError(t, err)
	assert.Equal(t, "child-1", childID)
	assert.True(t, rs.sawPath("/children"))
}

func TestExecuteCallStep_NoOpMaskerAndNilMaskerAllow(t *testing.T) {
	const agentID = "refuse-call-noop-agent"
	for name, m := range map[string]*secrets.Masker{"noop": secrets.NoOpMasker, "nil": nil} {
		t.Run(name, func(t *testing.T) {
			rs, srv := newRecordingServer(t, agentID, nil)
			_, _, err := ExecuteCallStepKeyed(context.Background(), NewClient(srv.URL, "tok"), agentID, "run-1",
				callStepWith("{{ .Steps.tok.Outputs.t }}"), secretStepsData(specialSecret), "", m)
			require.NoError(t, err)
			assert.True(t, rs.sawPath("/children"))
		})
	}
}

func TestExecuteCacheStep_RefusesSecret(t *testing.T) {
	m := secrets.NewMasker([]string{specialSecret})
	data := dsl.TemplateData{
		Secrets: map[string]string{"TOK": specialSecret},
		Steps:   map[string]dsl.StepData{"tok": {Outputs: map[string]any{"t": specialSecret}}},
	}
	cases := []struct {
		name string
		cs   dsl.CacheStep
		want string
	}{
		{"key from step output (index form)", dsl.CacheStep{Key: `k-{{ index .Steps.tok.Outputs "t" }}`, Path: "p"}, "cache key contains a secret value"},
		{"key from step output", dsl.CacheStep{Key: "k-{{ .Steps.tok.Outputs.t }}", Path: "p"}, "cache key contains a secret value"},
		{"path from step output", dsl.CacheStep{Key: "k", Path: "d-{{ .Steps.tok.Outputs.t }}"}, "cache path contains a secret value"},
		{"restoreKeys", dsl.CacheStep{Key: "k", Path: "p", RestoreKeys: []string{"r-{{ .Steps.tok.Outputs.t }}"}}, "cache restoreKeys contains a secret value"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := newCacheTestAgent(t)
			store := t.TempDir()
			a.cacheStoreOverride = objectstore.NewLocalObjectStore(store)
			sctx := &safeStepCtx{data: data}
			var mu sync.Mutex
			var hooks []deferredHook
			cs := tc.cs
			err := executeCacheStep(context.Background(), a.Client, a.ID, cacheClaimStep(&cs), "r1", sctx, &mu, &hooks,
				newHostBackend(a, "r1", "test-job", t.TempDir(), nil), ScopeHandle{}, m)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
			assert.NotContains(t, err.Error(), specialSecret)
			assert.Empty(t, hooks, "no save is registered")
			entries, _ := os.ReadDir(store)
			assert.Empty(t, entries, "nothing is stored")
		})
	}
}

func TestExecuteCacheStep_NoSecretAndNoOpMaskerUnchanged(t *testing.T) {
	data := dsl.TemplateData{Secrets: map[string]string{"TOK": specialSecret},
		Steps: map[string]dsl.StepData{"tok": {Outputs: map[string]any{"t": specialSecret}}}}
	for name, m := range map[string]*secrets.Masker{
		"no secret in the key": secrets.NewMasker([]string{specialSecret}),
		"NoOpMasker":           secrets.NoOpMasker,
	} {
		t.Run(name, func(t *testing.T) {
			a := newCacheTestAgent(t)
			key := "deps-v1"
			if name == "NoOpMasker" {
				key = "k-{{ .Steps.tok.Outputs.t }}"
			}
			var mu sync.Mutex
			var hooks []deferredHook
			require.NoError(t, executeCacheStep(context.Background(), a.Client, a.ID,
				cacheClaimStep(&dsl.CacheStep{Key: key, Path: "p"}), "r1", &safeStepCtx{data: data}, &mu, &hooks,
				newHostBackend(a, "r1", "test-job", t.TempDir(), nil), ScopeHandle{}, m))
			assert.Len(t, hooks, 1)
		})
	}
}

func matrixOver(expr string) api.ClaimStep {
	return api.ClaimStep{Index: 0, Name: "deploy", Run: "x", Matrix: &api.ClaimMatrixDef{Dimensions: []api.ClaimMatrixDimension{
		{Name: "env", Source: api.ClaimForeachSource{Expr: expr}},
	}}}
}

func TestRunPipeline_RefusesSecretMatrixValue(t *testing.T) {
	m := secrets.NewMasker([]string{specialSecret})
	data := dsl.TemplateData{
		Secrets: map[string]string{"TOK": specialSecret},
		Steps:   map[string]dsl.StepData{"gen": {Outputs: map[string]any{"k": "a " + specialSecret}}},
	}
	for _, expr := range []string{"{{ .Steps.gen.Outputs.k }}", `{{ index .Steps.gen.Outputs "k" }}`} {
		for _, durable := range []bool{false, true} {
			name := expr
			if durable {
				name += " durable"
			}
			t.Run(name, func(t *testing.T) {
				var j *Journal
				ft := &fakeJournalTransport{}
				if durable {
					j, _ = newTestJournal(t, ft, nil)
					j.SetMasker(secrets.NoOpMasker) // only the agent-side refusal is under test
				}
				ran := false
				err := runPipelineJ(context.Background(), j, PhaseMain, []api.ClaimStage{{Step: ptrStep(matrixOver(expr))}},
					func() dsl.TemplateData { return data }, 0, m, Sequential,
					func(context.Context, api.ClaimStep) error { ran = true; return nil })
				require.Error(t, err)
				assert.Contains(t, err.Error(), `matrix expansion for step "deploy": dimension "env" contains a secret value`)
				assert.NotContains(t, err.Error(), specialSecret)
				assert.False(t, ran, "no variant runs")
				assert.Empty(t, ft.snapshot(), "nothing is journaled")
			})
		}
	}
}

func TestRunPipeline_MatrixWithoutSecretUnchanged(t *testing.T) {
	m := secrets.NewMasker([]string{specialSecret})
	data := dsl.TemplateData{Steps: map[string]dsl.StepData{"gen": {Outputs: map[string]any{"k": "a b"}}}}
	var mu sync.Mutex
	var got []string
	require.NoError(t, runPipelineJ(context.Background(), nil, "", []api.ClaimStage{{Step: ptrStep(matrixOver("{{ .Steps.gen.Outputs.k }}"))}},
		func() dsl.TemplateData { return data }, 0, m, Sequential,
		func(_ context.Context, s api.ClaimStep) error {
			mu.Lock()
			defer mu.Unlock()
			got = append(got, s.MatrixValues["env"])
			return nil
		}))
	assert.Equal(t, []string{"a", "b"}, got)
	// NoOpMasker never refuses.
	require.NoError(t, runPipelineJ(context.Background(), nil, "", []api.ClaimStage{{Step: ptrStep(matrixOver("{{ .Steps.gen.Outputs.k }}"))}},
		func() dsl.TemplateData { return dsl.TemplateData{Steps: map[string]dsl.StepData{"gen": {Outputs: map[string]any{"k": specialSecret}}}} }, 0, secrets.NoOpMasker, Sequential,
		func(context.Context, api.ClaimStep) error { return nil }))
}

func ptrStep(s api.ClaimStep) *api.ClaimStep { return &s }

func TestMatrixVariants_JournalSecretStringsListsOnlyValues(t *testing.T) {
	got := matrixVariants{{Key: "prod", Values: map[string]string{"env": "prod"}}}.JournalSecretStrings()
	assert.Equal(t, []string{"prod"}, got)
}

// Secrets that the foreach split would break into fragments (whitespace,
// comma) or that the "/" separator validation would reject and echo.
var splitSecrets = map[string]string{
	"space":      "correct horse battery staple",
	"comma":      "a1,b2,c3",
	"slash":      "ab/cd+ef/gh",
	"multi-line": "line one has spaces\nline two, also",
}

func TestRunPipeline_RefusesSecretMatrixValueBeforeSplit(t *testing.T) {
	for name, sec := range splitSecrets {
		m := secrets.NewMasker([]string{sec})
		data := dsl.TemplateData{
			Secrets: map[string]string{"TOK": sec},
			Steps:   map[string]dsl.StepData{"gen": {Outputs: map[string]any{"k": sec}}},
		}
		for _, expr := range []string{"{{ .Steps.gen.Outputs.k }}", `{{ index .Steps.gen.Outputs "k" }}`} {
			t.Run(name+" "+expr, func(t *testing.T) {
				ran := false
				err := runPipelineJ(context.Background(), nil, PhaseMain, []api.ClaimStage{{Step: ptrStep(matrixOver(expr))}},
					func() dsl.TemplateData { return data }, 0, m, Sequential,
					func(context.Context, api.ClaimStep) error { ran = true; return nil })
				require.Error(t, err)
				assert.Contains(t, err.Error(), `matrix expansion for step "deploy": dimension "env" contains a secret value`)
				assert.NotContains(t, err.Error(), sec)
				assert.NotContains(t, err.Error(), "must not contain", "the separator error must not come first")
				assert.False(t, ran)
			})
		}
	}
}

// TestRunClaim_RefusesSecretMatrixInMainAndFinally runs the claim end to end:
// the refusal is in the System log, the run fails, and neither the controller
// requests nor the agent process log (slog) ever see the secret.
func TestRunClaim_RefusesSecretMatrixInMainAndFinally(t *testing.T) {
	const agentID = "refuse-matrix-agent"
	for name, sec := range splitSecrets {
		for _, phase := range []string{"main", "finally"} {
			t.Run(name+"/"+phase, func(t *testing.T) {
				var logBuf syncBuffer
				old := slog.Default()
				slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})))
				t.Cleanup(func() { slog.SetDefault(old) })

				rs, srv := newRecordingServer(t, agentID, map[string]string{"TOK": sec})
				a := &Agent{ID: agentID, Client: NewClient(srv.URL, "tok")}
				mx := matrixOver("{{ .Steps.tok.Outputs.t }}")
				claim := api.ClaimResponse{Native: true, RunID: "run-matrix", JobName: "refuse-job", SecretsNeeded: []string{"TOK"},
					Stages: []api.ClaimStage{{Step: &api.ClaimStep{Index: 0, Name: "tok", Run: "echo hi", Outputs: map[string]string{"t": "{{ .Secrets.TOK }}"}}}}}
				if phase == "main" {
					mx.Index, mx.StageIndex = 1, 1
					claim.Stages = append(claim.Stages, api.ClaimStage{Step: &mx})
				} else {
					mx.Index, mx.StageIndex = 1, 0
					claim.Finally = []api.ClaimStage{{Step: &mx}}
				}
				a.executeRun(context.Background(), claim, t.TempDir())

				assert.Equal(t, "Failed", rs.finishStatus())
				assert.True(t, hasLine(rs.logLines(), `matrix expansion for step "deploy": dimension "env" contains a secret value`),
					"run log must explain the refusal: %v", rs.logLines())
				rs.assertNeverSent(t, sec)
				assert.NotContains(t, logBuf.String(), sec, "the agent process log must not print the secret")
				quoted := fmt.Sprintf("%q", sec)
				assert.NotContains(t, logBuf.String(), quoted[1:len(quoted)-1], "nor its quoted form")
			})
		}
	}
}

type syncBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// TestRunClaim_RefusesSecretValues drives the non-durable host path end to end
// (real orchestrator and host backend, fake controller): the step fails with a
// message naming the field, and neither the run log nor any request the
// controller saw contains the secret.
func TestRunClaim_RefusesSecretValues(t *testing.T) {
	const agentID = "refuse-e2e-agent"
	producer := api.ClaimStep{Index: 0, Name: "tok", Run: "echo hi", Outputs: map[string]string{"t": "{{ .Secrets.TOK }}"}}
	cases := []struct {
		name string
		step api.ClaimStep
		want string
		hit  string // a request path that must never be seen
	}{
		{"call param from output", api.ClaimStep{Index: 1, StageIndex: 1, Name: "deploy",
			Call: &api.ClaimCallStep{Job: "child-job", Params: map[string]string{"key": "{{ .Steps.tok.Outputs.t }}"}}},
			`step "deploy": call param "key" contains a secret value`, "/children"},
		{"cache key from output", api.ClaimStep{Index: 1, StageIndex: 1, Name: "deps",
			Cache: &dsl.CacheStep{Key: "k-{{ .Steps.tok.Outputs.t }}", Path: "p"}},
			`step "deps": cache key contains a secret value`, "/objects"},
		{"cache path", api.ClaimStep{Index: 1, StageIndex: 1, Name: "deps",
			Cache: &dsl.CacheStep{Key: "k", Path: "d-{{ .Steps.tok.Outputs.t }}"}},
			`step "deps": cache path contains a secret value`, "/objects"},
		{"matrix from output", func() api.ClaimStep {
			s := matrixOver("{{ .Steps.tok.Outputs.t }}")
			s.Index, s.StageIndex = 1, 1
			return s
		}(), `matrix expansion for step "deploy": dimension "env" contains a secret value`, "/runs/run-refuse/steps/1/outputs"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rs, srv := newRecordingServer(t, agentID, map[string]string{"TOK": specialSecret})
			a := &Agent{ID: agentID, Client: NewClient(srv.URL, "tok"), cacheStoreOverride: objectstore.NewLocalObjectStore(t.TempDir())}
			claim := api.ClaimResponse{
				Native: true, RunID: "run-refuse", JobName: "refuse-job", SecretsNeeded: []string{"TOK"},
				Stages: []api.ClaimStage{{Step: &producer}, {Step: &tc.step}},
			}
			a.executeRun(context.Background(), claim, t.TempDir())

			assert.Equal(t, "Failed", rs.finishStatus())
			assert.True(t, hasLine(rs.logLines(), tc.want), "run log must explain the refusal: %v", rs.logLines())
			assert.False(t, rs.sawPath(tc.hit), "no request to %s", tc.hit)
			rs.assertNeverSent(t, specialSecret)
		})
	}
}

func TestRunClaim_NoSecretInValuesSucceeds(t *testing.T) {
	const agentID = "refuse-e2e-clean-agent"
	rs, srv := newRecordingServer(t, agentID, map[string]string{"TOK": specialSecret})
	a := &Agent{ID: agentID, Client: NewClient(srv.URL, "tok"), cacheStoreOverride: objectstore.NewLocalObjectStore(t.TempDir())}
	call := api.ClaimStep{Index: 2, StageIndex: 2, Name: "deploy",
		Call: &api.ClaimCallStep{Job: "child-job", Params: map[string]string{"key": "{{ .Steps.tok.Outputs.clean }}"}}}
	cacheStep := api.ClaimStep{Index: 1, StageIndex: 1, Name: "deps", Cache: &dsl.CacheStep{Key: "deps-v1", Path: filepath.Join("p")}}
	claim := api.ClaimResponse{
		Native: true, RunID: "run-clean", JobName: "refuse-job", SecretsNeeded: []string{"TOK"},
		Stages: []api.ClaimStage{
			{Step: &api.ClaimStep{Index: 0, Name: "tok", Run: "echo hi", Outputs: map[string]string{"clean": "hello"}}},
			{Step: &cacheStep}, {Step: &call},
		},
	}
	a.executeRun(context.Background(), claim, t.TempDir())
	assert.Equal(t, "Succeeded", rs.finishStatus())
	assert.True(t, rs.sawPath("/children"))
}

// TestDurableSecretRefusal_CallParam covers the durable path: the refusal
// happens at expansion, before the child-run request, and is logged.
func TestDurableSecretRefusal_CallParam(t *testing.T) {
	h := newDurableHarness(t)
	h.secrets = map[string]string{"TOKEN": specialSecret}
	c := h.begin(simpleDurableClaim("run-call-secret",
		api.ClaimStep{Name: "gen", Run: "emit", Outputs: map[string]string{"t": "{{ .Secrets.TOKEN }}"}},
		api.ClaimStep{Name: "deploy", Call: &api.ClaimCallStep{Job: "child-job", Params: map[string]string{"key": "{{ .Steps.gen.Outputs.t }}"}}}))
	c.SecretsNeeded = []string{"TOKEN"}

	h.resume(c, newFakeDurableBackend())

	assert.Equal(t, []string{"Failed"}, h.finishStatuses())
	assert.Empty(t, h.childRequests(), "no child run is created")
	found := false
	for _, l := range h.systemLines() {
		assert.NotContains(t, l, specialSecret)
		if strings.Contains(l, `step "deploy": call param "key" contains a secret value`) {
			found = true
		}
	}
	assert.True(t, found, "the run log must explain the refusal: %v", h.systemLines())
	assertNoSecretInJournal(t, h, specialSecret)
}
