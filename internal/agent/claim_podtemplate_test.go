package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/eirueimi/unified-cd/internal/api"
	"github.com/eirueimi/unified-cd/internal/dsl"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAgentCapabilities_PodTemplate(t *testing.T) {
	assert.Equal(t, []string{"native", "container", "podtemplate", "hostcompat"}, agentCapabilities(true, false))
	assert.Equal(t, []string{"native"}, agentCapabilities(false, false))
}

func goTemplateClaim(runID string, resolved *dsl.ResolvedPodTemplate) api.ClaimResponse {
	return api.ClaimResponse{
		RunID:       runID,
		JobName:     "named-job",
		PodTemplate: &dsl.JobPodTemplate{Name: "golang", Resolved: resolved},
		Stages: []api.ClaimStage{
			{Step: &api.ClaimStep{Index: 0, Name: "s1", Run: "echo hi"}},
		},
	}
}

// systemLogContains reports whether the run's system log (step -1) holds a line
// containing want.
func systemLogContains(h *isolatedHarness, want string) bool {
	for _, l := range h.logsByStep[-1] {
		if strings.Contains(l.Line, want) {
			return true
		}
	}
	return false
}

func TestHostClaim_NamedTemplateUsesResolved(t *testing.T) {
	const agentID = "named-resolved-agent"
	h := newIsolatedHarness()
	srv := newIsolatedServer(t, agentID, h)

	f := &podFakeRT{}
	a := &Agent{ID: agentID, Client: NewClient(srv.URL, "tok"), PauseImage: "pause:img", RunnerImage: "runner:img"}
	a.runtimeOnce.Do(func() {})
	a.resolvedRuntime = f

	claim := goTemplateClaim("run-named-resolved", &dsl.ResolvedPodTemplate{Template: map[string]any{
		"containers": []any{
			map[string]any{"name": "job", "image": "golang:1.24"},
			map[string]any{"name": "db", "image": "postgres:16"},
		},
	}})
	a.executeRun(context.Background(), claim, t.TempDir())

	require.Len(t, f.created, 3, "pause + job + db")
	assert.Equal(t, "golang:1.24", f.created[1].Image)
	assert.Equal(t, "postgres:16", f.created[2].Image)

	h.mu.Lock()
	defer h.mu.Unlock()
	assert.Equal(t, "Succeeded", h.finishStatus)
}

func TestHostClaim_UnresolvedFails(t *testing.T) {
	const agentID = "named-unresolved-agent"
	h := newIsolatedHarness()
	srv := newIsolatedServer(t, agentID, h)

	f := &podFakeRT{}
	a := &Agent{ID: agentID, Client: NewClient(srv.URL, "tok"), PauseImage: "pause:img", RunnerImage: "runner:img"}
	a.runtimeOnce.Do(func() {})
	a.resolvedRuntime = f

	a.executeRun(context.Background(), goTemplateClaim("run-unresolved", nil), t.TempDir())

	assert.Empty(t, f.created, "no container may be created")
	h.mu.Lock()
	defer h.mu.Unlock()
	assert.Equal(t, "Failed", h.finishStatus)
	assert.True(t, systemLogContains(h, "controller did not resolve podTemplate golang; upgrade the controller"), "%+v", h.logsByStep[-1])
}

func TestHostClaim_KubernetesOnlyFails(t *testing.T) {
	const agentID = "named-k8sonly-agent"
	h := newIsolatedHarness()
	srv := newIsolatedServer(t, agentID, h)

	f := &podFakeRT{}
	a := &Agent{ID: agentID, Client: NewClient(srv.URL, "tok"), PauseImage: "pause:img", RunnerImage: "runner:img"}
	a.runtimeOnce.Do(func() {})
	a.resolvedRuntime = f

	claim := goTemplateClaim("run-k8sonly", &dsl.ResolvedPodTemplate{Template: map[string]any{
		"serviceAccountName": "deployer",
		"containers":         []any{map[string]any{"name": "job", "image": "golang:1.24"}},
	}})
	a.executeRun(context.Background(), claim, t.TempDir())

	assert.Empty(t, f.created, "no container may be created")
	h.mu.Lock()
	defer h.mu.Unlock()
	assert.Equal(t, "Failed", h.finishStatus)
	assert.True(t, systemLogContains(h, `podTemplate "golang" sets serviceAccountName`), "%+v", h.logsByStep[-1])
}

func TestAgentCapabilities_HostCompat(t *testing.T) {
	assert.Contains(t, agentCapabilities(true, false), dsl.CapHostCompat)
	assert.NotContains(t, agentCapabilities(false, false), dsl.CapHostCompat)
	assert.NotContains(t, agentCapabilities(false, true), dsl.CapHostCompat)
}

func hostCompatClaim(runID string, flag bool) api.ClaimResponse {
	c := goTemplateClaim(runID, &dsl.ResolvedPodTemplate{Template: map[string]any{
		"nodeSelector":       map[string]any{"disk": "node-secret-label"},
		"serviceAccountName": "sa-secret-name",
		"containers": []any{map[string]any{
			"name":  "job",
			"image": "golang:1.24",
			"resources": map[string]any{
				"requests": map[string]any{"cpu": "req-secret-cpu"},
			},
		}},
	}})
	c.PodTemplate.Name = "gpu"
	c.PodTemplate.HostCompatible = flag
	return c
}

func TestHostClaim_HostCompatDropsAndLogs(t *testing.T) {
	const agentID = "hostcompat-agent"
	h := newIsolatedHarness()
	srv := newIsolatedServer(t, agentID, h)

	f := &podFakeRT{}
	a := &Agent{ID: agentID, Client: NewClient(srv.URL, "tok"), PauseImage: "pause:img", RunnerImage: "runner:img"}
	a.runtimeOnce.Do(func() {})
	a.resolvedRuntime = f

	a.executeRun(context.Background(), hostCompatClaim("run-hostcompat", true), t.TempDir())

	require.NotEmpty(t, f.created, "the guard must not fail the claim")
	h.mu.Lock()
	defer h.mu.Unlock()
	assert.Equal(t, "Succeeded", h.finishStatus)

	want := []string{
		`podTemplate "gpu" sets nodeSelector: ignored on host agent`,
		`podTemplate "gpu" sets serviceAccountName: ignored on host agent`,
		`podTemplate "gpu" sets containers[job].resources.requests: ignored on host agent`,
	}
	for _, w := range want {
		n := 0
		for _, l := range h.logsByStep[-1] {
			if l.Line == w {
				n++
			}
		}
		assert.Equal(t, 1, n, "line %q", w)
	}
	total := 0
	for _, l := range h.logsByStep[-1] {
		if strings.Contains(l.Line, "ignored on host agent") {
			total++
		}
	}
	assert.Equal(t, 3, total, "exactly one ignored-on-host line per dropped path")
	for _, l := range h.logsByStep[-1] {
		for _, secret := range []string{"sa-secret-name", "node-secret-label", "req-secret-cpu"} {
			assert.NotContains(t, l.Line, secret)
		}
	}
}

func TestHostClaim_WithoutHostCompatStillFails(t *testing.T) {
	const agentID = "nohostcompat-agent"
	h := newIsolatedHarness()
	srv := newIsolatedServer(t, agentID, h)

	f := &podFakeRT{}
	a := &Agent{ID: agentID, Client: NewClient(srv.URL, "tok"), PauseImage: "pause:img", RunnerImage: "runner:img"}
	a.runtimeOnce.Do(func() {})
	a.resolvedRuntime = f

	a.executeRun(context.Background(), hostCompatClaim("run-nohostcompat", false), t.TempDir())

	assert.Empty(t, f.created)
	h.mu.Lock()
	defer h.mu.Unlock()
	assert.Equal(t, "Failed", h.finishStatus)
	assert.True(t, systemLogContains(h, "host agent cannot run this pod"), "%+v", h.logsByStep[-1])
}
