package controller

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/eirueimi/unified-cd/internal/api"
	"github.com/eirueimi/unified-cd/internal/dsl"
	"github.com/eirueimi/unified-cd/internal/gittemplate"
	"github.com/eirueimi/unified-cd/internal/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// putPodTemplate stores a PodTemplate whose template is the given PodSpec map.
func putPodTemplate(t *testing.T, pg store.Store, name string, tmpl map[string]any) {
	t.Helper()
	raw, err := json.Marshal(dsl.PodTemplateSpec{Template: tmpl})
	require.NoError(t, err)
	require.NoError(t, pg.UpsertPodTemplate(t.Context(), name, raw))
}

func jobContainers(images ...string) []any {
	out := make([]any, 0, len(images))
	for i, img := range images {
		name := "job"
		if i > 0 {
			name = "c" + string(rune('0'+i))
		}
		out = append(out, map[string]any{"name": name, "image": img})
	}
	return out
}

// putNamedJob stores a job that names a PodTemplate. Fixtures are built with
// json.Marshal(dsl.Spec) because dsl.Spec has no JSON tags.
func putNamedJob(t *testing.T, pg store.Store, jobName, tplName string, mutate func(*dsl.Spec)) {
	t.Helper()
	spec := dsl.Spec{
		PodTemplate: &dsl.JobPodTemplate{Name: tplName},
		Steps:       []dsl.StepEntry{{Name: "s", Run: "echo hi"}},
	}
	if mutate != nil {
		mutate(&spec)
	}
	raw, err := json.Marshal(spec)
	require.NoError(t, err)
	_, err = pg.UpsertJob(t.Context(), jobName, "unified-cd/v1", raw, store.JobMeta{})
	require.NoError(t, err)
}

func postTrigger(t *testing.T, s *Server, job string) *httptest.ResponseRecorder {
	t.Helper()
	b, _ := json.Marshal(api.TriggerRunRequest{JobName: job})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/runs", bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer secret")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	return rec
}

func runSpecOf(t *testing.T, pg store.Store, runID string) dsl.Spec {
	t.Helper()
	raw, err := pg.GetRunSpec(t.Context(), runID)
	require.NoError(t, err)
	var spec dsl.Spec
	require.NoError(t, json.Unmarshal(raw, &spec))
	return spec
}

func resolvedImage(t *testing.T, spec dsl.Spec) string {
	t.Helper()
	require.NotNil(t, spec.PodTemplate)
	require.NotNil(t, spec.PodTemplate.Resolved)
	cs, _ := spec.PodTemplate.Resolved.Template["containers"].([]any)
	require.NotEmpty(t, cs)
	c, _ := cs[0].(map[string]any)
	img, _ := c["image"].(string)
	return img
}

func triggerOK(t *testing.T, s *Server, job string) api.Run {
	t.Helper()
	rec := postTrigger(t, s, job)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var run api.Run
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &run))
	return run
}

// claimOnlyBy asserts that the single queued run is refused to an agent with
// refusedCaps and claimed by an agent with allowedCaps, proving required_caps.
func claimOnlyBy(t *testing.T, pg store.Store, runID string, refusedCaps, allowedCaps []string) {
	t.Helper()
	ctx := t.Context()
	require.NoError(t, pg.UpsertAgent(ctx, "refused", "h1", "linux", "", nil, refusedCaps, nil, nil))
	require.NoError(t, pg.UpsertAgent(ctx, "allowed", "h2", "linux", "", nil, allowedCaps, nil, nil))
	_, err := pg.TransitionPendingToQueued(ctx, 10)
	require.NoError(t, err)
	got, err := pg.ClaimNextRun(ctx, "refused", nil, nil)
	require.NoError(t, err)
	assert.Nil(t, got, "agent with caps %v must not claim", refusedCaps)
	got, err = pg.ClaimNextRun(ctx, "allowed", nil, nil)
	require.NoError(t, err)
	require.NotNil(t, got, "agent with caps %v must claim", allowedCaps)
	assert.Equal(t, runID, got.ID)
}

func TestResolveRunPodTemplate_SnapshotStored(t *testing.T) {
	s, pg := newTestServer(t)
	putPodTemplate(t, pg, "sa", map[string]any{"serviceAccountName": "builder", "containers": jobContainers("img-a")})
	putNamedJob(t, pg, "build", "sa", nil)

	run := triggerOK(t, s, "build")

	raw, err := pg.GetRunSpec(t.Context(), run.ID)
	require.NoError(t, err)
	var generic map[string]any
	require.NoError(t, json.Unmarshal(raw, &generic))
	pt := generic["PodTemplate"].(map[string]any)
	res := pt["resolved"].(map[string]any)
	tmpl := res["template"].(map[string]any)
	assert.Equal(t, "img-a", tmpl["containers"].([]any)[0].(map[string]any)["image"])
	assert.NotEmpty(t, res["updatedAt"])

	// A serviceAccountName is Kubernetes-only: required caps are [pod podtemplate].
	claimOnlyBy(t, pg, run.ID, []string{"container", "podtemplate"}, []string{"pod", "podtemplate"})
}

func TestResolveRunPodTemplate_NotDeclared400(t *testing.T) {
	s, pg := newTestServer(t)
	putNamedJob(t, pg, "build", "missing", nil)

	rec := postTrigger(t, s, "build")
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Equal(t, `PodTemplate "missing" is not declared`, strings.TrimSpace(rec.Body.String()))

	_, status, msg := s.createRunFromJob(t.Context(), "build", nil, "agent:a", api.TriggerCall)
	assert.Equal(t, http.StatusBadRequest, status)
	assert.Equal(t, `PodTemplate "missing" is not declared`, msg)
}

func TestResolveRunPodTemplate_ReapplyAffectsNewRunsOnly(t *testing.T) {
	s, pg := newTestServer(t)
	putPodTemplate(t, pg, "tpl", map[string]any{"containers": jobContainers("img-a")})
	putNamedJob(t, pg, "build", "tpl", nil)

	run1 := triggerOK(t, s, "build")
	putPodTemplate(t, pg, "tpl", map[string]any{"containers": jobContainers("img-b")})
	run2 := triggerOK(t, s, "build")

	assert.Equal(t, "img-a", resolvedImage(t, runSpecOf(t, pg, run1.ID)))
	assert.Equal(t, "img-b", resolvedImage(t, runSpecOf(t, pg, run2.ID)))
}

func TestResolveRunPodTemplate_ClearsResolvedWithoutName(t *testing.T) {
	s, pg := newTestServer(t)
	putNamedJob(t, pg, "build", "", func(sp *dsl.Spec) {
		sp.PodTemplate = &dsl.JobPodTemplate{
			Spec:     map[string]any{"containers": jobContainers("inline")},
			Resolved: &dsl.ResolvedPodTemplate{Template: map[string]any{"containers": jobContainers("stale")}},
		}
	})
	stored, err := pg.GetJob(t.Context(), "build")
	require.NoError(t, err)
	require.Contains(t, string(stored.Spec), `"resolved"`, "fixture must carry a stray snapshot")

	run := triggerOK(t, s, "build")

	raw, err := pg.GetRunSpec(t.Context(), run.ID)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), `"resolved"`)
	assert.Nil(t, runSpecOf(t, pg, run.ID).PodTemplate.Resolved)
}

func TestResolveRunPodTemplate_InvalidContainerRef400(t *testing.T) {
	s, pg := newTestServer(t)
	putPodTemplate(t, pg, "tpl", map[string]any{"containers": jobContainers("img-a")})
	putNamedJob(t, pg, "build", "tpl", func(sp *dsl.Spec) {
		sp.Steps = []dsl.StepEntry{{Name: "s", Run: "echo hi", Container: "nope"}}
	})

	rec := postTrigger(t, s, "build")
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Contains(t, rec.Body.String(), `references container "nope"`)
}

func TestResolveRunPodTemplate_UsesJobWithPortableTemplateRoutesAsContainer(t *testing.T) {
	s, pg := newTestServer(t)
	putPodTemplate(t, pg, "tpl", map[string]any{"containers": jobContainers("img-a")})
	putNamedJob(t, pg, "build", "tpl", func(sp *dsl.Spec) {
		sp.Steps = []dsl.StepEntry{{Name: "tpl", Uses: &dsl.UsesStep{Job: "git://github.com/org/repo/job.yaml@v1"}}}
	})
	run := triggerOK(t, s, "build")

	tmpl := []byte("apiVersion: unified-cd/v1\nkind: JobTemplate\nmetadata: {name: tmpl}\nspec:\n  steps:\n    - {name: s, run: echo hi}\n")
	resolver := gittemplate.NewResolver(contentFetcher{yaml: tmpl}, nil)
	bo := newFailureBackoff(time.Minute, time.Hour, 10_000)
	resolveGitPendingRuns(t.Context(), pg, resolver, nil, bo, time.Hour)

	// UpdateRunSpec recomputed required_caps from a spec that still carries the
	// snapshot: [container podtemplate], not [pod] or [container] alone.
	assert.Equal(t, "img-a", resolvedImage(t, runSpecOf(t, pg, run.ID)))
	claimOnlyBy(t, pg, run.ID, []string{"container"}, []string{"container", "podtemplate"})
}

func TestWebhook_PodTemplateNotDeclared(t *testing.T) {
	s, pg := newTestServer(t)
	putNamedJob(t, pg, "build", "missing", nil)
	hook, _ := json.Marshal(map[string]any{
		"trigger": map[string]any{"job": "build"},
		"auth":    map[string]any{"type": "none", "allowUnauthenticated": true},
	})
	_, err := pg.UpsertWebhookReceiver(t.Context(), "pt-hook", hook)
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodPost, "/webhook/pt-hook", bytes.NewReader([]byte(`{}`)))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)

	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Equal(t, `PodTemplate "missing" is not declared`, strings.TrimSpace(rec.Body.String()))
	runs, err := pg.ListRunsByJob(t.Context(), "build", 10)
	require.NoError(t, err)
	assert.Empty(t, runs)
}

func TestScheduleFire_PodTemplateNotDeclaredSkips(t *testing.T) {
	_, pg := newTestServer(t)
	ctx := t.Context()
	putNamedJob(t, pg, "build", "missing", nil)
	now := time.Date(2026, 7, 29, 12, 3, 0, 0, time.UTC)
	_, err := pg.UpsertSchedule(ctx, "pt-sched", "*/5 * * * *", "build", nil)
	require.NoError(t, err)
	last := now.Add(-4 * time.Minute)
	require.NoError(t, pg.UpdateScheduleLastFiredAt(ctx, "pt-sched", last))

	checkAndFireSchedules(ctx, pg, now)

	runs, err := pg.ListRunsByJob(ctx, "build", 10)
	require.NoError(t, err)
	assert.Empty(t, runs)
	sc, err := pg.GetSchedule(ctx, "pt-sched")
	require.NoError(t, err)
	require.NotNil(t, sc.LastFiredAt)
	assert.True(t, last.Equal(*sc.LastFiredAt), "last_fired_at must stay %s, got %s", last, *sc.LastFiredAt)

	// Once the template is declared, the next tick fires.
	putPodTemplate(t, pg, "missing", map[string]any{"containers": jobContainers("img-a")})
	checkAndFireSchedules(ctx, pg, now)
	runs, err = pg.ListRunsByJob(ctx, "build", 10)
	require.NoError(t, err)
	require.Len(t, runs, 1)
	assert.Equal(t, "img-a", resolvedImage(t, runSpecOf(t, pg, runs[0].ID)))
}

func TestReplay_KeepsSnapshot(t *testing.T) {
	s, pg := newTestServer(t)
	putPodTemplate(t, pg, "tpl", map[string]any{"containers": jobContainers("img-a")})
	putNamedJob(t, pg, "build", "tpl", nil)
	orig := triggerOK(t, s, "build")

	putPodTemplate(t, pg, "tpl", map[string]any{"containers": jobContainers("img-b")})
	replay := replayRun(t, s, orig.ID)

	assert.Equal(t, "img-a", resolvedImage(t, runSpecOf(t, pg, replay.ID)))
}

func TestJobSchedulability_PodTemplateNotDeclared(t *testing.T) {
	s, pg := newTestServer(t)
	putNamedJob(t, pg, "build", "missing", nil)

	get := func() Schedulability {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/jobs/build/schedulability", nil)
		req.Header.Set("Authorization", "Bearer secret")
		rec := httptest.NewRecorder()
		s.Router().ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var got Schedulability
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
		return got
	}
	got := get()
	assert.False(t, got.Satisfiable)
	assert.Equal(t, `PodTemplate "missing" is not declared`, got.Reason)

	// Declared: the report classifies the snapshot (a service account needs a pod agent).
	putPodTemplate(t, pg, "missing", map[string]any{"serviceAccountName": "b", "containers": jobContainers("img-a")})
	require.NoError(t, pg.UpsertAgent(t.Context(), "k8s", "h", "linux", "", nil, []string{"pod", "container", "podtemplate"}, nil, nil))
	got = get()
	assert.True(t, got.Satisfiable, got.Reason)
	assert.Equal(t, []string{"pod", "podtemplate"}, got.RequiredCaps)
}
