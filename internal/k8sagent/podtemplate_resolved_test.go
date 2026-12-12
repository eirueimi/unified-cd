package k8sagent

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/eirueimi/unified-cd/internal/api"
	"github.com/eirueimi/unified-cd/internal/dsl"
)

// resolvedTmpl is a named podTemplate with the controller's snapshot: a service
// account, a job container and a db sidecar.
func resolvedTmpl() *dsl.JobPodTemplate {
	return &dsl.JobPodTemplate{Name: "deploy", Resolved: &dsl.ResolvedPodTemplate{
		UpdatedAt: time.Unix(1000, 0),
		Template: map[string]any{
			"serviceAccountName": "ci-deployer",
			"containers": []any{
				map[string]any{"name": "job", "image": "alpine:3.20"},
				map[string]any{"name": "db", "image": "postgres:15"},
			},
		},
	}}
}

func TestBuildPod_NamedFromResolved(t *testing.T) {
	jt := resolvedTmpl()
	jt.Override = &dsl.PodSpecPatch{Containers: []map[string]any{{"name": "db", "image": "postgres:16"}}}
	pod, err := BuildPod("run-1", "ci", jt, "ubuntu:22.04", SidecarSpec{}, testShimImage, nil)
	require.NoError(t, err)
	assert.Equal(t, "ci-deployer", pod.Spec.ServiceAccountName)
	images := map[string]string{}
	for _, c := range pod.Spec.Containers {
		images[c.Name] = c.Image
	}
	assert.Equal(t, "postgres:16", images["db"])
	assert.Equal(t, "alpine:3.20", images["job"])
}

func TestBuildPod_NamedWithoutResolvedFails(t *testing.T) {
	pod, err := BuildPod("run-1", "ci", &dsl.JobPodTemplate{Name: "deploy"}, "ubuntu:22.04", SidecarSpec{}, testShimImage, nil)
	require.EqualError(t, err, "controller did not resolve podTemplate deploy; upgrade the controller")
	require.Nil(t, pod)
}

func TestBuildPod_ContainerOrderMatchesSidecarNames(t *testing.T) {
	jt := resolvedTmpl()
	jt.Override = &dsl.PodSpecPatch{Containers: []map[string]any{
		{"name": "db", "image": "postgres:16"},
		{"name": "cache", "image": "redis:7"},
	}}
	pod, err := BuildPod("run-1", "ci", jt, "ubuntu:22.04", SidecarSpec{}, testShimImage, nil)
	require.NoError(t, err)
	var got []string
	for _, c := range pod.Spec.Containers {
		if c.Name != "job" {
			got = append(got, c.Name)
		}
	}
	assert.Equal(t, dsl.SidecarContainerNames(jt), got)
}

func TestBuildPod_WorkspaceFromResolved(t *testing.T) {
	jt := resolvedTmpl()
	jt.Resolved.Workspace = &dsl.WorkspaceConfig{MountPath: "/ws-tmpl"}
	assert.Equal(t, "/ws-tmpl", resolveWorkspaceConfig(jt).MountPath)
	jt.Workspace = &dsl.WorkspaceConfig{MountPath: "/ws-job"}
	assert.Equal(t, "/ws-job", resolveWorkspaceConfig(jt).MountPath, "the job's own value wins")
	assert.Nil(t, resolveWorkspaceConfig(nil))
	assert.Nil(t, resolveWorkspaceConfig(&dsl.JobPodTemplate{}))
}

func TestPoolKey_IgnoresResolvedUpdatedAt(t *testing.T) {
	a, b := resolvedTmpl(), resolvedTmpl()
	b.Resolved.UpdatedAt = time.Unix(2000, 0)
	assert.Equal(t,
		poolKey(a, "fb", SidecarSpec{}, testShimImage),
		poolKey(b, "fb", SidecarSpec{}, testShimImage))
	// The caller's snapshot is not mutated by the key computation.
	assert.Equal(t, time.Unix(2000, 0), b.Resolved.UpdatedAt)
}

func TestPoolKey_ChangesWithResolvedContent(t *testing.T) {
	a, b := resolvedTmpl(), resolvedTmpl()
	b.Resolved.Template["serviceAccountName"] = "someone-else"
	assert.NotEqual(t,
		poolKey(a, "fb", SidecarSpec{}, testShimImage),
		poolKey(b, "fb", SidecarSpec{}, testShimImage))
	c := resolvedTmpl()
	c.Resolved.Workspace = &dsl.WorkspaceConfig{MountPath: "/w"}
	assert.NotEqual(t,
		poolKey(a, "fb", SidecarSpec{}, testShimImage),
		poolKey(c, "fb", SidecarSpec{}, testShimImage))
}

func TestWorkspaceSizeLimitFor_Resolved(t *testing.T) {
	c := Config{WorkspaceSizeLimit: "20Gi"}
	jt := resolvedTmpl()
	jt.Resolved.WorkspaceSizeLimit = "40Gi"
	q, ok, err := c.WorkspaceSizeLimitFor(jt)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, "40Gi", q.String())

	q, ok, err = c.WorkspaceSizeLimitFor(resolvedTmpl())
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, "20Gi", q.String(), "no snapshot limit: the global value")

	jt.Resolved.WorkspaceSizeLimit = "lots"
	_, _, err = c.WorkspaceSizeLimitFor(jt)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `PodTemplate "deploy".spec.workspaceSizeLimit`)

	_, ok, err = (&Config{}).WorkspaceSizeLimitFor(nil)
	require.NoError(t, err)
	assert.False(t, ok)
}

func TestLoadConfig_PodTemplatesKeyRemoved(t *testing.T) {
	for name, body := range map[string]string{
		"empty map": "podTemplates: {}\n",
		"populated": "podTemplates:\n  golang:\n    spec:\n      containers: []\n",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := LoadConfig(writeTempYAML(t, "server: https://s\nenrollmentPolicy: p\n"+body))
			require.Error(t, err)
			assert.True(t, errors.Is(err, errPodTemplatesKeyRemoved), "got %v", err)
			assert.Contains(t, err.Error(), "kind: PodTemplate")
		})
	}
}

func TestK8sAgentCapabilities_PodTemplate(t *testing.T) {
	assert.ElementsMatch(t, []string{dsl.CapPod, dsl.CapContainer, dsl.CapPodTemplate}, k8sAgentCapabilities(false))
	assert.Equal(t, "podtemplate", dsl.CapPodTemplate)
}

// Fail closed: the policy never passes a claim BuildPod could read differently.
func TestCheckJobPodTemplate_FailsClosed(t *testing.T) {
	undecodable := &dsl.JobPodTemplate{Name: "x",
		Resolved: &dsl.ResolvedPodTemplate{Template: map[string]any{"containers": "not-a-list"}},
		Override: &dsl.PodSpecPatch{Containers: []map[string]any{{"name": "db", "image": "postgres:16"}}}}
	var p JobPodPolicy
	require.Error(t, p.CheckJobPodTemplate(undecodable), "undecodable snapshot")
	require.Error(t, p.CheckJobPodTemplate(&dsl.JobPodTemplate{Name: "x"}), "named, no snapshot")
	require.Error(t, p.CheckJobPodTemplate(&dsl.JobPodTemplate{Name: "x",
		Override: &dsl.PodSpecPatch{Containers: []map[string]any{{"name": "db"}}}}), "named, no snapshot, with override")
	require.NoError(t, p.CheckJobPodTemplate(resolvedTmpl()))
}

func TestK8sExecuteRun_UndecodableSnapshotWithOverrideBuildsNoPod(t *testing.T) {
	const agentID, runID = "k8s-resolved-1", "run-resolved-1"
	s := newPolicyRunServer(t, agentID, runID)
	pm := &fakePM{}
	a := &K8sAgent{cfg: Config{AgentID: agentID, Namespace: "ci", PodImage: "ubuntu:22.04"}, client: s.client, pm: pm, exec: &fakeExec{}}
	claim := api.ClaimResponse{
		RunID: runID, JobName: "j",
		PodTemplate: &dsl.JobPodTemplate{Name: "x",
			Resolved: &dsl.ResolvedPodTemplate{Template: map[string]any{"containers": "not-a-list"}},
			Override: &dsl.PodSpecPatch{Containers: []map[string]any{{"name": "db", "image": "postgres:16"}}}},
		Stages: []api.ClaimStage{{Step: &api.ClaimStep{Index: 0, StageIndex: 0, Name: "build", Run: "echo hi"}}},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	a.executeRun(ctx, claim)
	require.Equal(t, api.RunFailed, s.waitFinish(t))
	require.Nil(t, pm.created, "no pod for an undecodable snapshot")
}

func TestK8sExecuteRun_UnresolvedNamedClaimFails(t *testing.T) {
	const agentID, runID = "k8s-resolved-2", "run-resolved-2"
	s := newPolicyRunServer(t, agentID, runID)
	pm := &fakePM{}
	a := &K8sAgent{cfg: Config{AgentID: agentID, Namespace: "ci", PodImage: "ubuntu:22.04"}, client: s.client, pm: pm, exec: &fakeExec{}}
	claim := api.ClaimResponse{
		RunID: runID, JobName: "j", PodTemplate: &dsl.JobPodTemplate{Name: "golang"},
		Stages: []api.ClaimStage{{Step: &api.ClaimStep{Index: 0, StageIndex: 0, Name: "build", Run: "echo hi"}}},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	a.executeRun(ctx, claim)
	require.Equal(t, api.RunFailed, s.waitFinish(t))
	require.Nil(t, pm.created)
	lines := s.logLines()
	require.Len(t, lines, 1)
	assert.Contains(t, lines[0], "controller did not resolve podTemplate golang; upgrade the controller")
}

func TestK8sExecuteRun_PodTemplatePolicyRefusalFailsRun(t *testing.T) {
	const agentID, runID = "k8s-resolved-3", "run-resolved-3"
	s := newPolicyRunServer(t, agentID, runID)
	pm := &fakePM{}
	a := &K8sAgent{cfg: Config{AgentID: agentID, Namespace: "ci", PodImage: "ubuntu:22.04"}, client: s.client, pm: pm, exec: &fakeExec{}}
	claim := api.ClaimResponse{
		RunID: runID, JobName: "j", PodTemplate: deployClaim("ci-deployer"),
		Stages: []api.ClaimStage{{Step: &api.ClaimStep{Index: 0, StageIndex: 0, Name: "build", Run: "echo hi"}}},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	a.executeRun(ctx, claim)
	require.Equal(t, api.RunFailed, s.waitFinish(t))
	require.Nil(t, pm.created)
	lines := s.logLines()
	require.Len(t, lines, 1)
	assert.Contains(t, lines[0], "k8s: pod template policy:")
	assert.Contains(t, lines[0], "podTemplatePolicy.allowServiceAccounts")
}
