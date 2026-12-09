package controller

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/eirueimi/unified-cd/internal/api"
	"github.com/eirueimi/unified-cd/internal/dsl"
	"github.com/eirueimi/unified-cd/internal/gittemplate"
	"github.com/eirueimi/unified-cd/internal/store"
	"github.com/eirueimi/unified-cd/internal/store/storetest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestResolveGitPendingRuns_ValidatesNamedTemplateRefs: a resolved run naming a
// PodTemplate that lacks container "x" fails at resolution when a step targets x.
func TestResolveGitPendingRuns_ValidatesNamedTemplateRefs(t *testing.T) {
	pg := storetest.NewTestPostgres(t)
	_, _ = pg.UpsertJob(t.Context(), "j", "unified-cd/v1", []byte(`{}`), store.JobMeta{})
	spec := dsl.Spec{
		PodTemplate: &dsl.JobPodTemplate{Name: "golang", Resolved: &dsl.ResolvedPodTemplate{
			Template: map[string]any{"containers": []any{map[string]any{"name": "builder", "image": "golang:1"}}},
		}},
		Steps: []dsl.StepEntry{
			{Name: "bad", Container: "x", Run: "echo hi"},
			{Name: "tpl", Uses: &dsl.UsesStep{Job: "git://github.com/org/repo/job.yaml@v1"}},
		},
	}
	specJSON, err := json.Marshal(spec)
	require.NoError(t, err)
	run, err := pg.CreateRun(t.Context(), "j", nil, specJSON, nil, nil, "", "", store.RunOrigin{})
	require.NoError(t, err)

	tmpl := []byte("apiVersion: unified-cd/v1\nkind: JobTemplate\nmetadata: {name: tmpl}\nspec:\n  steps:\n    - {name: s, run: echo hi}\n")
	resolver := gittemplate.NewResolver(contentFetcher{yaml: tmpl}, nil)
	bo := newFailureBackoff(time.Minute, time.Hour, 10_000)
	resolveGitPendingRuns(t.Context(), pg, resolver, nil, bo, time.Hour)

	got, err := pg.GetRun(t.Context(), run.ID)
	require.NoError(t, err)
	assert.Equal(t, api.RunFailed, got.Status)
	logs, err := pg.TailLogs(t.Context(), run.ID, 0, 100)
	require.NoError(t, err)
	var all string
	for _, l := range logs {
		all += l.Line + "\n"
	}
	assert.Contains(t, all, `references container "x"`)
}
