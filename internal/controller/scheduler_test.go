package controller

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/eirueimi/unified-cd/internal/api"
	"github.com/eirueimi/unified-cd/internal/gittemplate"
	"github.com/eirueimi/unified-cd/internal/store"
	"github.com/eirueimi/unified-cd/internal/store/storetest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestScheduler_MovesPendingToQueued(t *testing.T) {
	pg := storetest.NewTestPostgres(t)
	_, _ = pg.UpsertJob(t.Context(), "j", "unified-cd/v1", []byte(`{}`), store.JobMeta{})
	_, _ = pg.CreateRun(t.Context(), "j", nil, []byte(`{}`), nil, nil, "", "", store.RunOrigin{})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go RunScheduler(ctx, pg, 50*time.Millisecond)

	require.Eventually(t, func() bool {
		runs, _ := pg.ListRunsByJob(ctx, "j", 10)
		return len(runs) == 1 && runs[0].Status == api.RunQueued
	}, 3*time.Second, 100*time.Millisecond)
}

func TestScheduler_OnlyOneLeaderQueues(t *testing.T) {
	pg := storetest.NewTestPostgres(t)
	_, _ = pg.UpsertJob(t.Context(), "j", "unified-cd/v1", []byte(`{}`), store.JobMeta{})
	_, _ = pg.CreateRun(t.Context(), "j", nil, []byte(`{}`), nil, nil, "", "", store.RunOrigin{})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go RunScheduler(ctx, pg, 30*time.Millisecond)
	go RunScheduler(ctx, pg, 30*time.Millisecond)

	require.Eventually(t, func() bool {
		runs, _ := pg.ListRunsByJob(ctx, "j", 10)
		return len(runs) == 1 && runs[0].Status == api.RunQueued
	}, 3*time.Second, 100*time.Millisecond)

	runs, _ := pg.ListRunsByJob(ctx, "j", 10)
	require.Equal(t, 1, len(runs))
}

func TestRunCacheCleanup_SkipsOnNilObj(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	// Returns immediately when obj is nil (does not panic).
	RunCacheCleanup(ctx, nil, nil)
}

func TestRunCacheCleanup_SkipsOnNilSt(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	// Returns immediately when st is nil (does not panic).
	RunCacheCleanup(ctx, nil, nil)
}

func TestResolveGitPendingRuns_DeterministicErrorFailsRun(t *testing.T) {
	pg := storetest.NewTestPostgres(t)
	_, _ = pg.UpsertJob(t.Context(), "j", "unified-cd/v1", []byte(`{}`), store.JobMeta{})
	specJSON := []byte(`{"steps":[{"name":"tpl","uses":{"job":"git://github.com/org/repo/job.yaml@v1"}}]}`)
	run, err := pg.CreateRun(t.Context(), "j", nil, specJSON, nil, nil, "", "", store.RunOrigin{})
	require.NoError(t, err)

	resolver := gittemplate.NewResolver(badYAMLFetcher{}, nil)
	bo := newFailureBackoff(time.Minute, time.Hour, 10_000)
	resolveGitPendingRuns(t.Context(), pg, resolver, nil, bo, time.Hour)

	got, err := pg.GetRun(t.Context(), run.ID)
	require.NoError(t, err)
	assert.Equal(t, api.RunFailed, got.Status)
}

func TestResolveGitPendingRuns_TransientErrorKeepsPending(t *testing.T) {
	pg := storetest.NewTestPostgres(t)
	_, _ = pg.UpsertJob(t.Context(), "j", "unified-cd/v1", []byte(`{}`), store.JobMeta{})
	specJSON := []byte(`{"steps":[{"name":"tpl","uses":{"job":"git://github.com/org/repo/job.yaml@v1"}}]}`)
	run, err := pg.CreateRun(t.Context(), "j", nil, specJSON, nil, nil, "", "", store.RunOrigin{})
	require.NoError(t, err)

	resolver := gittemplate.NewResolver(erroringFetcher{}, nil)
	bo := newFailureBackoff(time.Minute, time.Hour, 10_000)
	resolveGitPendingRuns(t.Context(), pg, resolver, nil, bo, time.Hour)

	got, err := pg.GetRun(t.Context(), run.ID)
	require.NoError(t, err)
	assert.Equal(t, api.RunPending, got.Status)
}

// TestResolveGitPendingRuns_TransientErrorRecordsBackoffFailure verifies a
// transient resolve failure is recorded against the backoff tracker, so a
// subsequent call with the same backoff instance excludes the run from the
// candidate batch (it is not re-resolved every tick while poisoned).
func TestResolveGitPendingRuns_TransientErrorRecordsBackoffFailure(t *testing.T) {
	pg := storetest.NewTestPostgres(t)
	_, _ = pg.UpsertJob(t.Context(), "j", "unified-cd/v1", []byte(`{}`), store.JobMeta{})
	specJSON := []byte(`{"steps":[{"name":"tpl","uses":{"job":"git://github.com/org/repo/job.yaml@v1"}}]}`)
	run, err := pg.CreateRun(t.Context(), "j", nil, specJSON, nil, nil, "", "", store.RunOrigin{})
	require.NoError(t, err)

	resolver := gittemplate.NewResolver(erroringFetcher{}, nil)
	bo := newFailureBackoff(time.Minute, time.Hour, 10_000)
	resolveGitPendingRuns(t.Context(), pg, resolver, nil, bo, time.Hour)

	excluded := bo.Excluded(time.Now())
	assert.Contains(t, excluded, run.ID, "a transient failure must be recorded against the backoff tracker")
}

// TestResolveGitPendingRuns_DeadlineExceededFailsRun verifies a run whose
// git-template resolution has kept failing longer than the deadline is
// Failed (instead of staying Pending forever) with a system log line
// explaining why.
func TestResolveGitPendingRuns_DeadlineExceededFailsRun(t *testing.T) {
	pg := storetest.NewTestPostgres(t)
	_, _ = pg.UpsertJob(t.Context(), "j", "unified-cd/v1", []byte(`{}`), store.JobMeta{})
	specJSON := []byte(`{"steps":[{"name":"tpl","uses":{"job":"git://github.com/org/repo/job.yaml@v1"}}]}`)
	run, err := pg.CreateRun(t.Context(), "j", nil, specJSON, nil, nil, "", "", store.RunOrigin{})
	require.NoError(t, err)

	resolver := gittemplate.NewResolver(erroringFetcher{}, nil)

	// First call: within the deadline, the run stays Pending and the
	// failure is recorded against the backoff tracker.
	bo := newFailureBackoff(time.Minute, time.Hour, 10_000)
	resolveGitPendingRuns(t.Context(), pg, resolver, nil, bo, time.Hour)

	got, err := pg.GetRun(t.Context(), run.ID)
	require.NoError(t, err)
	assert.Equal(t, api.RunPending, got.Status)

	// Backdate created_at past the deadline and retry with a FRESH backoff
	// (a real restart would also start fresh) so the run isn't excluded by
	// the first call's recorded failure.
	require.NoError(t, storetest.BackdateRunCreatedAt(t.Context(), pg, run.ID, 2*time.Hour))
	bo2 := newFailureBackoff(time.Minute, time.Hour, 10_000)
	resolveGitPendingRuns(t.Context(), pg, resolver, nil, bo2, time.Hour)

	got, err = pg.GetRun(t.Context(), run.ID)
	require.NoError(t, err)
	assert.Equal(t, api.RunFailed, got.Status)

	logs, err := pg.TailLogs(t.Context(), run.ID, 0, 100)
	require.NoError(t, err)
	found := false
	for _, l := range logs {
		if strings.Contains(l.Line, "git template resolution failed for more than") {
			found = true
			break
		}
	}
	assert.True(t, found, "expected a system log line about the exceeded resolve deadline, got: %+v", logs)
}

// contentFetcher returns fixed YAML for any URI (a valid template, unlike
// badYAMLFetcher which returns malformed YAML).
type contentFetcher struct{ yaml []byte }

func (c contentFetcher) Fetch(ctx context.Context, uri gittemplate.URI, cred gittemplate.Credential) ([]byte, error) {
	return c.yaml, nil
}

// TestResolveGitPendingRuns_FailsOnDanglingContainer: a uses spec that resolves
// to a step referencing a container defined nowhere (neither caller nor template)
// is failed deterministically at resolution, not persisted as runnable.
func TestResolveGitPendingRuns_FailsOnDanglingContainer(t *testing.T) {
	pg := storetest.NewTestPostgres(t)
	_, _ = pg.UpsertJob(t.Context(), "j", "unified-cd/v1", []byte(`{}`), store.JobMeta{})
	specJSON := []byte(`{"steps":[{"name":"tpl","uses":{"job":"git://github.com/org/repo/job.yaml@v1"}}]}`)
	run, err := pg.CreateRun(t.Context(), "j", nil, specJSON, nil, nil, "", "", store.RunOrigin{})
	require.NoError(t, err)

	// Template step targets `ghost`, which no podTemplate (caller or template) defines.
	tmpl := []byte("apiVersion: unified-cd/v1\nkind: JobTemplate\nmetadata: {name: tmpl}\nspec:\n  steps:\n    - {name: s, container: ghost, run: echo hi}\n")
	resolver := gittemplate.NewResolver(contentFetcher{yaml: tmpl}, nil)
	bo := newFailureBackoff(time.Minute, time.Hour, 10_000)
	resolveGitPendingRuns(t.Context(), pg, resolver, nil, bo, time.Hour)

	got, err := pg.GetRun(t.Context(), run.ID)
	require.NoError(t, err)
	assert.Equal(t, api.RunFailed, got.Status, "a dangling container reference must fail the run at resolution")
}

// TestResolveGitPendingRuns_FailsOnForbiddenContainerTarget: a stored spec
// (applied before apply-time validation existed) whose step targets the
// artifact sidecar is failed at resolution even when the caller has a named
// podTemplate (which defers the dangling-container check), and the System log
// carries the reason. A forbidden step inside the fetched template is already
// rejected by the resolver's own template validation.
func TestResolveGitPendingRuns_FailsOnForbiddenContainerTarget(t *testing.T) {
	pg := storetest.NewTestPostgres(t)
	_, _ = pg.UpsertJob(t.Context(), "j", "unified-cd/v1", []byte(`{}`), store.JobMeta{})
	specJSON := []byte(`{"podTemplate":{"name":"golang"},"steps":[{"name":"up","container":"unified-artifact","run":"env"},{"name":"tpl","uses":{"job":"git://github.com/org/repo/job.yaml@v1"}}]}`)
	run, err := pg.CreateRun(t.Context(), "j", nil, specJSON, nil, nil, "", "", store.RunOrigin{})
	require.NoError(t, err)

	tmpl := []byte("apiVersion: unified-cd/v1\nkind: JobTemplate\nmetadata: {name: tmpl}\nspec:\n  steps:\n    - {name: s, run: echo hi}\n")
	resolver := gittemplate.NewResolver(contentFetcher{yaml: tmpl}, nil)
	bo := newFailureBackoff(time.Minute, time.Hour, 10_000)
	resolveGitPendingRuns(t.Context(), pg, resolver, nil, bo, time.Hour)

	got, err := pg.GetRun(t.Context(), run.ID)
	require.NoError(t, err)
	assert.Equal(t, api.RunFailed, got.Status, "a forbidden container target must fail the run at resolution")

	logs, err := pg.TailLogs(t.Context(), run.ID, 0, 100)
	require.NoError(t, err)
	var all string
	for _, l := range logs {
		all += l.Line + "\n"
	}
	assert.Contains(t, all, `container "unified-artifact" is reserved for the agent's artifact sidecar`)
}

// TestResolveGitPendingRuns_MergedTemplateContainerResolvesOK: a template that
// defines its own container AND targets it resolves + validates successfully
// (the container is merged into the caller), so the run is NOT failed.
func TestResolveGitPendingRuns_MergedTemplateContainerResolvesOK(t *testing.T) {
	pg := storetest.NewTestPostgres(t)
	_, _ = pg.UpsertJob(t.Context(), "j", "unified-cd/v1", []byte(`{}`), store.JobMeta{})
	specJSON := []byte(`{"steps":[{"name":"tpl","uses":{"job":"git://github.com/org/repo/job.yaml@v1"}}]}`)
	run, err := pg.CreateRun(t.Context(), "j", nil, specJSON, nil, nil, "", "", store.RunOrigin{})
	require.NoError(t, err)

	tmpl := []byte("apiVersion: unified-cd/v1\nkind: JobTemplate\nmetadata: {name: tmpl}\nspec:\n  podTemplate:\n    spec:\n      containers: [{name: tools, image: alpine:3}]\n  steps:\n    - {name: s, container: tools, run: echo hi}\n")
	resolver := gittemplate.NewResolver(contentFetcher{yaml: tmpl}, nil)
	bo := newFailureBackoff(time.Minute, time.Hour, 10_000)
	resolveGitPendingRuns(t.Context(), pg, resolver, nil, bo, time.Hour)

	got, err := pg.GetRun(t.Context(), run.ID)
	require.NoError(t, err)
	assert.NotEqual(t, api.RunFailed, got.Status, "a merged-container uses job must resolve successfully")
}

// TestResolveGitPendingRuns_NamedPodTemplateContainerFromSnapshotResolvesOK: a
// caller spec with a NAMED podTemplate whose run snapshot defines "builder",
// plus a step targeting it, is validated against the snapshot and not failed.
func TestResolveGitPendingRuns_NamedPodTemplateContainerFromSnapshotResolvesOK(t *testing.T) {
	pg := storetest.NewTestPostgres(t)
	_, _ = pg.UpsertJob(t.Context(), "j", "unified-cd/v1", []byte(`{}`), store.JobMeta{})
	specJSON := []byte(`{"podTemplate":{"name":"golang","resolved":{"template":{"containers":[{"name":"builder","image":"golang:1"}]}}},"steps":[{"name":"build","container":"builder","run":"go build"},{"name":"tpl","uses":{"job":"git://github.com/org/repo/job.yaml@v1"}}]}`)
	run, err := pg.CreateRun(t.Context(), "j", nil, specJSON, nil, nil, "", "", store.RunOrigin{})
	require.NoError(t, err)

	// Steps-only template: it supplies no containers; "builder" comes from the
	// named podTemplate's resolved snapshot.
	tmpl := []byte("apiVersion: unified-cd/v1\nkind: JobTemplate\nmetadata: {name: tmpl}\nspec:\n  steps:\n    - {name: s, run: echo hi}\n")
	resolver := gittemplate.NewResolver(contentFetcher{yaml: tmpl}, nil)
	bo := newFailureBackoff(time.Minute, time.Hour, 10_000)
	resolveGitPendingRuns(t.Context(), pg, resolver, nil, bo, time.Hour)

	got, err := pg.GetRun(t.Context(), run.ID)
	require.NoError(t, err)
	assert.NotEqual(t, api.RunFailed, got.Status, "a step targeting a container in the resolved snapshot must not fail at resolution")
}

// TestResolveGitPendingRuns_OverrideContainerNotFailed: a caller spec with an
// INLINE podTemplate whose override.containers defines a real container
// (merged at pod build time, see internal/k8sagent/podbuilder.go
// mergeContainers) plus a uses: step, and a step targeting that
// override-defined container, must NOT be failed by the post-resolution
// container-reference sweep — ValidateContainerReferences must see
// override.containers, not just spec.containers.
func TestResolveGitPendingRuns_OverrideContainerNotFailed(t *testing.T) {
	pg := storetest.NewTestPostgres(t)
	_, _ = pg.UpsertJob(t.Context(), "j", "unified-cd/v1", []byte(`{}`), store.JobMeta{})
	specJSON := []byte(`{"podTemplate":{"override":{"containers":[{"name":"sidecar","image":"img"}]},"spec":{"containers":[{"name":"job","image":"img"}]}},"steps":[{"name":"build","container":"sidecar","run":"go build"},{"name":"tpl","uses":{"job":"git://github.com/org/repo/job.yaml@v1"}}]}`)
	run, err := pg.CreateRun(t.Context(), "j", nil, specJSON, nil, nil, "", "", store.RunOrigin{})
	require.NoError(t, err)

	tmpl := []byte("apiVersion: unified-cd/v1\nkind: JobTemplate\nmetadata: {name: tmpl}\nspec:\n  steps:\n    - {name: s, run: echo hi}\n")
	resolver := gittemplate.NewResolver(contentFetcher{yaml: tmpl}, nil)
	bo := newFailureBackoff(time.Minute, time.Hour, 10_000)
	resolveGitPendingRuns(t.Context(), pg, resolver, nil, bo, time.Hour)

	got, err := pg.GetRun(t.Context(), run.ID)
	require.NoError(t, err)
	assert.NotEqual(t, api.RunFailed, got.Status, "a step targeting an override-defined container must resolve successfully")
}

type badYAMLFetcher struct{}

func (badYAMLFetcher) Fetch(ctx context.Context, uri gittemplate.URI, cred gittemplate.Credential) ([]byte, error) {
	return []byte("not a job manifest"), nil
}

type erroringFetcher struct{}

func (erroringFetcher) Fetch(ctx context.Context, uri gittemplate.URI, cred gittemplate.Credential) ([]byte, error) {
	return nil, fmt.Errorf("network unreachable")
}

// TestResolveGitPendingRuns_FailsOnSecretsInCacheKey: a stored spec (applied
// before the static rule existed) whose cache key reads {{ .Secrets.* }} is
// failed at resolution with the reason in the System log. A run whose fetched
// template does the same is failed too, by the resolver's own template
// validation (which, as for any invalid template, writes no System-log line).
func TestResolveGitPendingRuns_FailsOnSecretsInCacheKey(t *testing.T) {
	cleanTmpl := []byte("apiVersion: unified-cd/v1\nkind: JobTemplate\nmetadata: {name: tmpl}\nspec:\n  steps:\n    - {name: s, run: echo hi}\n")
	secretTmpl := []byte("apiVersion: unified-cd/v1\nkind: JobTemplate\nmetadata: {name: tmpl}\nspec:\n  steps:\n    - name: c\n      cache: {key: 'k-{{ .Secrets.TOK }}', path: p}\n")
	cases := []struct {
		name    string
		spec    string
		tmpl    []byte
		wantLog bool
	}{
		{"stored caller step", `{"steps":[{"name":"c","cache":{"key":"k-{{ .Secrets.TOK }}","path":"p"}},{"name":"tpl","uses":{"job":"git://github.com/org/repo/job.yaml@v1"}}]}`, cleanTmpl, true},
		{"fetched template step", `{"steps":[{"name":"tpl","uses":{"job":"git://github.com/org/repo/job.yaml@v1"}}]}`, secretTmpl, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pg := storetest.NewTestPostgres(t)
			_, _ = pg.UpsertJob(t.Context(), "j", "unified-cd/v1", []byte(`{}`), store.JobMeta{})
			run, err := pg.CreateRun(t.Context(), "j", nil, []byte(tc.spec), nil, nil, "", "", store.RunOrigin{})
			require.NoError(t, err)

			resolver := gittemplate.NewResolver(contentFetcher{yaml: tc.tmpl}, nil)
			bo := newFailureBackoff(time.Minute, time.Hour, 10_000)
			resolveGitPendingRuns(t.Context(), pg, resolver, nil, bo, time.Hour)

			got, err := pg.GetRun(t.Context(), run.ID)
			require.NoError(t, err)
			assert.Equal(t, api.RunFailed, got.Status, "a secret in a cache key must fail the run at resolution")

			logs, err := pg.TailLogs(t.Context(), run.ID, 0, 100)
			require.NoError(t, err)
			var all string
			for _, l := range logs {
				all += l.Line + "\n"
			}
			if tc.wantLog {
				assert.Contains(t, all, "cache.key must not reference {{ .Secrets.* }}")
			}
			assert.NotContains(t, all, "TOK }}")
		})
	}
}
