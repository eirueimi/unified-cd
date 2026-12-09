package agent

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/eirueimi/unified-cd/internal/dsl"
	crt "github.com/eirueimi/unified-cd/internal/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// podFakeRT records Create/Exec/Remove calls. Mirror the existing fakeRT in
// scope_test.go but capture CreateSpec per call and return handle IDs "c0",
// "c1", ... in order.
type podFakeRT struct {
	created []crt.CreateSpec
	execs   []struct {
		id     string
		script string
	}
	// execSpecs mirrors execs but keeps the full ExecSpec (notably Shell),
	// for tests asserting on shell-argv threading (claim_pod_shim_test.go).
	execSpecs []crt.ExecSpec
	removed   []string

	// PodRuntime state (reused by later pod-lifecycle tests): containers
	// created or seeded, their running flags, and image IDs by reference.
	containers map[string]crt.ContainerInfo
	running    map[string]bool
	imageIDs   map[string]string
	logTimes   map[string]time.Time
}

func (f *podFakeRT) ImageID(_ context.Context, image string) (string, bool, error) {
	id, ok := f.imageIDs[image]
	return id, ok, nil
}
func (f *podFakeRT) ContainerRunning(_ context.Context, h crt.ContainerHandle) (bool, error) {
	return f.running[h.ID], nil
}
func (f *podFakeRT) ListContainers(_ context.Context, labels map[string]string) ([]crt.ContainerInfo, error) {
	var out []crt.ContainerInfo
	for _, c := range f.containers {
		match := true
		for k, v := range labels {
			if c.Labels[k] != v {
				match = false
			}
		}
		if match {
			out = append(out, c)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Handle.ID < out[j].Handle.ID })
	return out, nil
}
func (f *podFakeRT) LogsSince(context.Context, crt.ContainerHandle, time.Time, io.Writer, io.Writer) error {
	return nil
}

// logTimes are the runtime-clock timestamps LastLogTime reports per container.
func (f *podFakeRT) LastLogTime(_ context.Context, h crt.ContainerHandle) (time.Time, error) {
	return f.logTimes[h.ID], nil
}

func (f *podFakeRT) Name() string    { return "fake" }
func (f *podFakeRT) Available() bool { return true }
func (f *podFakeRT) Pull(_ context.Context, image string) error {
	// A successful pull makes the image present, as on a real runtime.
	if f.imageIDs == nil {
		f.imageIDs = map[string]string{}
	}
	if _, ok := f.imageIDs[image]; !ok {
		f.imageIDs[image] = "pulled-" + image
	}
	return nil
}
func (f *podFakeRT) Run(context.Context, crt.RunSpec, io.Writer, io.Writer) (int, error) {
	return 0, nil
}
func (f *podFakeRT) Create(_ context.Context, s crt.CreateSpec) (crt.ContainerHandle, error) {
	f.created = append(f.created, s)
	h := crt.ContainerHandle{ID: fmtID(len(f.created) - 1)}
	if f.containers == nil {
		f.containers = map[string]crt.ContainerInfo{}
	}
	f.containers[h.ID] = crt.ContainerInfo{Handle: h, Labels: s.Labels}
	return h, nil
}
func (f *podFakeRT) Exec(_ context.Context, h crt.ContainerHandle, s crt.ExecSpec, _, _ io.Writer) (int, error) {
	f.execs = append(f.execs, struct{ id, script string }{h.ID, s.Script})
	f.execSpecs = append(f.execSpecs, s)
	return 0, nil
}
func (f *podFakeRT) CopyIn(context.Context, crt.ContainerHandle, string, string) error  { return nil }
func (f *podFakeRT) CopyOut(context.Context, crt.ContainerHandle, string, string) error { return nil }
func (f *podFakeRT) Remove(_ context.Context, h crt.ContainerHandle) error {
	f.removed = append(f.removed, h.ID)
	delete(f.containers, h.ID)
	return nil
}
func (f *podFakeRT) Logs(context.Context, crt.ContainerHandle, io.Writer, io.Writer) error {
	return nil
}
func (f *podFakeRT) ExitCode(context.Context, crt.ContainerHandle) (int, error) { return 0, nil }
func fmtID(i int) string                                                        { return "c" + string(rune('0'+i)) }

func mysqlTemplate() *dsl.JobPodTemplate {
	return &dsl.JobPodTemplate{Spec: map[string]any{
		"containers": []any{
			map[string]any{"name": "mysql", "image": "mysql:8"},
		},
	}}
}

func TestClaimPod_StartPauseFirstThenEager(t *testing.T) {
	f := &podFakeRT{}
	m := newClaimPodManager(f, "/host/w", "/workspace", "pause:img", "runner:img", "")
	require.NoError(t, m.Start(context.Background(), mysqlTemplate()))

	require.Len(t, f.created, 3) // pause, mysql, injected "job"
	pause := f.created[0]
	assert.Equal(t, "pause:img", pause.Image)
	assert.Empty(t, pause.NetworkContainer)
	assert.Equal(t, []crt.Mount{{HostPath: "/host/w", ContainerPath: "/workspace"}}, pause.Mounts,
		"pause carries the workspace mount and no /.ucd mount when toolsDir is empty (this test's newClaimPodManager call)")
	assert.Equal(t, []string{"/.ucd/ucd-sh", "pause"}, pause.Entrypoint,
		"pause container must be kept alive explicitly or the netns it owns collapses")

	for _, spec := range f.created[1:] {
		assert.Equal(t, "c0", spec.NetworkContainer, "every claim container joins the pause netns")
		require.Len(t, spec.Mounts, 1)
		assert.Equal(t, "/host/w", spec.Mounts[0].HostPath)
		assert.Equal(t, "/workspace", spec.Mounts[0].ContainerPath)
		assert.Equal(t, "/workspace", spec.WorkDir)
	}
	assert.Equal(t, "mysql:8", f.created[1].Image)
	assert.Nil(t, f.created[1].Entrypoint,
		"a sidecar with no podTemplate command must run its image's default entrypoint (mysqld), not the pause keep-alive")
	assert.Nil(t, f.created[1].Args,
		"a sidecar with no podTemplate args must run its image's default CMD")
	assert.Equal(t, "runner:img", f.created[2].Image, "job container injected from runner image")
	assert.Equal(t, []string{"/.ucd/ucd-sh", "pause"}, f.created[2].Entrypoint,
		"the primary job container is the exec target and must always be kept alive")
	assert.Nil(t, f.created[2].Args, "keep-alive is Entrypoint-only, no trailing Args")
}

// TestClaimPod_SidecarCommandHonored covers a podTemplate sidecar with an
// explicit command/args: the claim pod must run the sidecar's own
// command/args (via containerDef.Entrypoint/Args), not sleep infinity and
// not the image's default entrypoint.
func TestClaimPod_SidecarCommandHonored(t *testing.T) {
	f := &podFakeRT{}
	pt := &dsl.JobPodTemplate{Spec: map[string]any{
		"containers": []any{
			map[string]any{
				"name":    "redis",
				"image":   "redis:7",
				"command": []any{"redis-server"},
				"args":    []any{"--port", "6380"},
			},
		},
	}}
	m := newClaimPodManager(f, "/host/w", "/workspace", "pause:img", "runner:img", "")
	require.NoError(t, m.Start(context.Background(), pt))

	require.Len(t, f.created, 3) // pause, redis, injected "job"
	assert.Equal(t, "redis:7", f.created[1].Image)
	assert.Equal(t, []string{"redis-server"}, f.created[1].Entrypoint,
		"sidecar's own podTemplate command must be honored, not dropped or replaced")
	assert.Equal(t, []string{"--port", "6380"}, f.created[1].Args,
		"sidecar's own podTemplate args must be honored, not dropped or replaced")
}

// TestClaimPod_PrimaryJobIgnoresTemplateCommand covers a podTemplate that
// defines its own "job" container with an explicit (non-keep-alive) command:
// the primary container is always forced to the ucd-sh pause keep-alive
// regardless, since it is the exec target for every container:-less step.
func TestClaimPod_PrimaryJobIgnoresTemplateCommand(t *testing.T) {
	f := &podFakeRT{}
	pt := &dsl.JobPodTemplate{Spec: map[string]any{
		"containers": []any{
			map[string]any{"name": "job", "image": "golang:1.22", "command": []any{"go", "version"}},
		},
	}}
	m := newClaimPodManager(f, "/w", "/workspace", "pause:img", "runner:img", "")
	require.NoError(t, m.Start(context.Background(), pt))

	require.Len(t, f.created, 2) // pause + job (no injection)
	assert.Equal(t, "golang:1.22", f.created[1].Image)
	assert.Equal(t, []string{"/.ucd/ucd-sh", "pause"}, f.created[1].Entrypoint,
		"the primary job container must always keep-alive, even if the podTemplate set its own command")
	assert.Nil(t, f.created[1].Args,
		"the primary job container's keep-alive clears any podTemplate args too")
}

func TestClaimPod_JobFromTemplateNotInjected(t *testing.T) {
	f := &podFakeRT{}
	pt := &dsl.JobPodTemplate{Spec: map[string]any{
		"containers": []any{
			map[string]any{"name": "job", "image": "golang:1.22"},
		},
	}}
	m := newClaimPodManager(f, "/w", "/workspace", "pause:img", "runner:img", "")
	require.NoError(t, m.Start(context.Background(), pt))
	require.Len(t, f.created, 2) // pause + job (no injection)
	assert.Equal(t, "golang:1.22", f.created[1].Image)
}

func TestClaimPod_NilTemplateGetsDefaultJob(t *testing.T) {
	f := &podFakeRT{}
	m := newClaimPodManager(f, "/w", "/workspace", "pause:img", "runner:img", "")
	require.NoError(t, m.Start(context.Background(), nil))
	require.Len(t, f.created, 2) // pause + injected job
	assert.Equal(t, "runner:img", f.created[1].Image)
}

func TestClaimPod_ExecTargets(t *testing.T) {
	f := &podFakeRT{}
	m := newClaimPodManager(f, "/w", "/workspace", "p", "r", "")
	require.NoError(t, m.Start(context.Background(), mysqlTemplate()))

	_, err := m.Exec(context.Background(), "", "echo default", nil, nil, io.Discard, io.Discard)
	require.NoError(t, err)
	_, err = m.Exec(context.Background(), "mysql", "echo sidecar", nil, nil, io.Discard, io.Discard)
	require.NoError(t, err)
	_, err = m.Exec(context.Background(), "nope", "x", nil, nil, io.Discard, io.Discard)
	require.Error(t, err, "unknown container name")

	// default targeted the injected job container (created 3rd → id c2),
	// sidecar targeted mysql (id c1)
	assert.Equal(t, "c2", f.execs[0].id)
	assert.Equal(t, "c1", f.execs[1].id)
}

func TestClaimPod_CloseAllRemovesContainersThenPause(t *testing.T) {
	f := &podFakeRT{}
	m := newClaimPodManager(f, "/w", "/workspace", "p", "r", "")
	require.NoError(t, m.Start(context.Background(), mysqlTemplate()))
	m.CloseAll(context.Background())
	require.Len(t, f.removed, 3)
	assert.Equal(t, "c0", f.removed[len(f.removed)-1], "pause removed last")
}

// TestClaimPod_SidecarHandlesMatchesSidecarContainerNamesOrder covers Fix 1:
// SidecarHandles must derive ordinals from dsl.SidecarContainerNames — the
// SAME helper the controller (planned_steps.go) and the k8s agent
// (dsl.SidecarContainerNames(c.PodTemplate)) use — not from a host-only order
// tracked separately, so the two sides can never compute different indices
// for the same podTemplate.
func TestClaimPod_SidecarHandlesMatchesSidecarContainerNamesOrder(t *testing.T) {
	f := &podFakeRT{}
	pt := &dsl.JobPodTemplate{Spec: map[string]any{
		"containers": []any{
			map[string]any{"name": "mysql", "image": "mysql:8"},
			map[string]any{"name": "redis", "image": "redis:7"},
		},
	}}
	m := newClaimPodManager(f, "/w", "/workspace", "p", "r", "")
	require.NoError(t, m.Start(context.Background(), pt))

	names := dsl.SidecarContainerNames(pt)
	require.Equal(t, []string{"mysql", "redis"}, names)

	handles := m.SidecarHandles()
	require.Len(t, handles, len(names))
	for k, name := range names {
		assert.Equal(t, name, handles[k].Name)
		assert.Equal(t, k, handles[k].Ordinal, "ordinal must match dsl.SidecarContainerNames' index for %q", name)
	}
}

// TestClaimPod_SidecarHandlesDuplicateName_MatchesControllerOrdinals is the
// Fix 1 regression case: a malformed podTemplate with two containers sharing
// a name. claimContainerDefs (container CREATION) keeps only the first and
// drops the duplicate with a WARN, so only one container is actually running
// — but SidecarHandles must still enumerate two entries (ordinals 0 and 1,
// both resolving to that single open handle), because that's what the
// controller does too (it emits two pseudo-steps from the un-deduplicated
// dsl.SidecarContainerNames list). Agent and controller must agree on
// ordinals even though the input is malformed.
func TestClaimPod_SidecarHandlesDuplicateName_MatchesControllerOrdinals(t *testing.T) {
	f := &podFakeRT{}
	pt := &dsl.JobPodTemplate{Spec: map[string]any{
		"containers": []any{
			map[string]any{"name": "tools", "image": "node:18"},
			map[string]any{"name": "tools", "image": "node:20"},
		},
	}}
	m := newClaimPodManager(f, "/w", "/workspace", "p", "r", "")
	require.NoError(t, m.Start(context.Background(), pt))

	// Only one "tools" container was actually created (the duplicate was
	// dropped by claimContainerDefs): pause + tools + injected job.
	require.Len(t, f.created, 3)

	handles := m.SidecarHandles()
	require.Len(t, handles, 2, "two ordinals for the two declared names, even though only one container exists")
	assert.Equal(t, "tools", handles[0].Name)
	assert.Equal(t, 0, handles[0].Ordinal)
	assert.Equal(t, "tools", handles[1].Name)
	assert.Equal(t, 1, handles[1].Ordinal)
	assert.Equal(t, handles[0].Handle, handles[1].Handle, "both ordinals resolve to the single open handle")
}

// TestClaimContainerDefs_InjectsJobWhenAbsent covers claimContainerDefs
// directly: no "job" container in the template → injected primary appended.
func TestClaimContainerDefs_InjectsJobWhenAbsent(t *testing.T) {
	defs, err := claimContainerDefs(mysqlTemplate(), "runner:img")
	require.NoError(t, err)
	require.Len(t, defs, 2)
	assert.Equal(t, "mysql", defs[0].Name)
	assert.Equal(t, containerDef{Name: "job", Image: "runner:img"}, defs[1])
}

// TestClaimContainerDefs_NilTemplate covers the nil-podTemplate case: just
// the injected primary, the host twin of k8s defaultPodSpec.
func TestClaimContainerDefs_NilTemplate(t *testing.T) {
	defs, err := claimContainerDefs(nil, "runner:img")
	require.NoError(t, err)
	require.Len(t, defs, 1)
	assert.Equal(t, containerDef{Name: "job", Image: "runner:img"}, defs[0])
}

// TestClaimContainerDefs_JobPresentNotDuplicated covers a template that
// already defines "job": it is used as-is and not duplicated with the
// injected default.
func TestClaimContainerDefs_JobPresentNotDuplicated(t *testing.T) {
	pt := &dsl.JobPodTemplate{Spec: map[string]any{
		"containers": []any{
			map[string]any{"name": "job", "image": "golang:1.22"},
		},
	}}
	defs, err := claimContainerDefs(pt, "runner:img")
	require.NoError(t, err)
	require.Len(t, defs, 1)
	assert.Equal(t, "golang:1.22", defs[0].Image)
}

// TestClaimContainerDefs_DuplicateNameKeepsFirst covers a malformed
// podTemplate that defines two containers with the same name: the first
// definition wins (deterministic) and the later duplicate is dropped with a
// WARN, rather than silently overwriting the earlier container's handle.
func TestClaimContainerDefs_DuplicateNameKeepsFirst(t *testing.T) {
	pt := &dsl.JobPodTemplate{Spec: map[string]any{
		"containers": []any{
			map[string]any{"name": "tools", "image": "node:18"},
			map[string]any{"name": "tools", "image": "node:20"},
		},
	}}
	defs, err := claimContainerDefs(pt, "runner:img")
	require.NoError(t, err)
	// tools (first def kept) + injected "job" primary.
	require.Len(t, defs, 2)
	assert.Equal(t, "tools", defs[0].Name)
	assert.Equal(t, "node:18", defs[0].Image, "first definition for a duplicate name must win")
	assert.Equal(t, containerDef{Name: "job", Image: "runner:img"}, defs[1])
}

// TestParseContainerDef_UndeclaredVolumeMountErrors: a container volumeMount
// that does not name an emptyDir volume of the pod is an error, not something
// dropped. It is exercised through claimContainerDefs, the path the claim pod
// takes. (Fields the host does not honour at all never reach here: the claim is
// refused earlier, see dsl.KubernetesOnlyReason.)
func TestParseContainerDef_UndeclaredVolumeMountErrors(t *testing.T) {
	pt := &dsl.JobPodTemplate{Spec: map[string]any{
		"containers": []any{
			map[string]any{
				"name":         "tools",
				"image":        "node:20",
				"volumeMounts": []any{map[string]any{"name": "x", "mountPath": "/x"}},
			},
		},
	}}
	_, err := claimContainerDefs(pt, "runner:img")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "is not an emptyDir volume")
}

// TestParseContainerDef_CommandAndArgsCarried is the regression test for the
// sidecar-sleep-infinity fix's parseContainerDef change: command/args are no
// longer host-unsupported/WARN-dropped fields — they are parsed into
// containerDef.Entrypoint (command) and containerDef.Args (args) so a
// sidecar's own entrypoint override can be honored by claimPodManager.Start.
func TestParseContainerDef_CommandAndArgsCarried(t *testing.T) {
	def, err := parseContainerDef("redis", map[string]any{
		"name":    "redis",
		"image":   "redis:7",
		"command": []any{"redis-server"},
		"args":    []any{"--port", "6380"},
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"redis-server"}, def.Entrypoint)
	assert.Equal(t, []string{"--port", "6380"}, def.Args)
}

// TestParseContainerDef_CommandOnlyNoArgs covers the command-with-no-args
// shape (the common sidecar override case): Entrypoint is set, Args is nil.
func TestParseContainerDef_CommandOnlyNoArgs(t *testing.T) {
	def, err := parseContainerDef("tools", map[string]any{
		"name":    "tools",
		"image":   "node:20",
		"command": []any{"/bin/sh", "-c", "node server.js"},
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"/bin/sh", "-c", "node server.js"}, def.Entrypoint)
	assert.Nil(t, def.Args)
}

// TestParseContainerDef_NoCommandIsNil covers the default (most common
// sidecar) case: no command/args set at all means both Entrypoint and Args
// are nil, so CreateSpec.Entrypoint/Args stay nil and the image's default
// entrypoint+CMD run unmodified.
func TestParseContainerDef_NoCommandIsNil(t *testing.T) {
	def, err := parseContainerDef("mysql", map[string]any{"name": "mysql", "image": "mysql:8"})
	require.NoError(t, err)
	assert.Nil(t, def.Entrypoint)
	assert.Nil(t, def.Args)
}

// TestParseContainerDef_CommandArgsSplit covers a podTemplate container that
// sets both command and args: they land in separate fields (ENTRYPOINT
// override vs CMD override), not merged into one slice.
func TestParseContainerDef_CommandArgsSplit(t *testing.T) {
	def, err := parseContainerDef("web", map[string]any{
		"image":   "nginx",
		"command": []any{"nginx"},
		"args":    []any{"-g", "daemon off;"},
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"nginx"}, def.Entrypoint)
	assert.Equal(t, []string{"-g", "daemon off;"}, def.Args)
}

// TestParseContainerDef_ArgsOnly covers args-only: Entrypoint stays nil (the
// image's own ENTRYPOINT is used), Args carries the CMD override.
func TestParseContainerDef_ArgsOnly(t *testing.T) {
	def, err := parseContainerDef("web", map[string]any{"image": "nginx", "args": []any{"-t"}})
	require.NoError(t, err)
	assert.Nil(t, def.Entrypoint)
	assert.Equal(t, []string{"-t"}, def.Args)
}

// TestParseContainerDef_Neither_BothNil covers the no-command-no-args shape:
// both fields nil, image default entrypoint+CMD run unmodified.
func TestParseContainerDef_Neither_BothNil(t *testing.T) {
	def, err := parseContainerDef("db", map[string]any{"image": "mysql:8"})
	require.NoError(t, err)
	assert.Nil(t, def.Entrypoint)
	assert.Nil(t, def.Args)
}

// TestParseContainerDef_ResourcesRequestsWarnsIgnored covers parity fix #2:
// resources.requests has no docker/podman equivalent, so it is WARN-logged
// and ignored (not an error) while resources.limits is still honored.
func TestParseContainerDef_ResourcesRequestsWarnsIgnored(t *testing.T) {
	// requests present → parsed OK (no error), limits still applied, requests ignored.
	def, err := parseContainerDef("web", map[string]any{
		"image": "nginx",
		"resources": map[string]any{
			"requests": map[string]any{"cpu": "500m", "memory": "256Mi"},
			"limits":   map[string]any{"cpu": "1", "memory": "512Mi"},
		},
	})
	require.NoError(t, err)
	assert.NotEmpty(t, def.CPULimit) // limits honored
	assert.NotEmpty(t, def.MemLimit)
}

// TestParseContainerDef_NonStringEnvValueErrors covers parity fix #3: a
// non-string env value (e.g. an unquoted number) hard-errors on the host,
// matching k8s' json.Unmarshal-into-string behavior, instead of being
// silently dropped.
func TestParseContainerDef_NonStringEnvValueErrors(t *testing.T) {
	_, err := parseContainerDef("web", map[string]any{
		"image": "nginx",
		"env":   []any{map[string]any{"name": "PORT", "value": 8080}}, // number, not string
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "value must be a string")
}

// TestParseContainerDef_MissingEnvValueStillSkipsNoError covers the
// valueFrom-style case (no "value" key at all): still WARN+skip, NOT an
// error — distinct from the non-string-value hard error above.
func TestParseContainerDef_MissingEnvValueStillSkipsNoError(t *testing.T) {
	// No `value` key at all (valueFrom-style) → still WARN+skip, NOT an error.
	def, err := parseContainerDef("web", map[string]any{
		"image": "nginx",
		"env":   []any{map[string]any{"name": "SECRET"}},
	})
	require.NoError(t, err)
	assert.Empty(t, def.Env)
}

// TestClaimContainerDefs_UnnamedContainerErrors covers parity fix #5: an
// unnamed podTemplate container hard-errors at pod-build time on the host,
// matching the k8s side (BuildPod), instead of being silently skipped.
func TestClaimContainerDefs_UnnamedContainerErrors(t *testing.T) {
	pt := &dsl.JobPodTemplate{Spec: map[string]any{"containers": []any{
		map[string]any{"image": "nginx"}, // no name
	}}}
	_, err := claimContainerDefs(pt, "runner:latest")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no name")
}

func TestClaimPod_LabelsOnEveryContainer(t *testing.T) {
	f := &podFakeRT{}
	m := newClaimPodManager(f, "/host/w", "/workspace", "pause:img", "runner:img", "")
	m.agentID = "a1"
	require.NoError(t, m.Start(context.Background(), mysqlTemplate()))
	require.Len(t, f.created, 3) // pause, mysql, job
	for _, spec := range f.created {
		assert.Equal(t, map[string]string{"unified-cd/agent-id": "a1", "unified-cd/claim-pod": "true"}, spec.Labels)
	}
}

func TestClaimPod_NoLabelsWithoutAgentID(t *testing.T) {
	f := &podFakeRT{}
	m := newClaimPodManager(f, "/host/w", "/workspace", "pause:img", "runner:img", "")
	require.NoError(t, m.Start(context.Background(), mysqlTemplate()))
	for _, spec := range f.created {
		assert.Nil(t, spec.Labels)
	}
}

// emptyDirTemplate declares one emptyDir volume "cache", mounted by the job
// container at /cache and by a "db" sidecar at /data.
func emptyDirTemplate(readOnlyInDB bool) *dsl.JobPodTemplate {
	return &dsl.JobPodTemplate{Spec: map[string]any{
		"volumes": []any{map[string]any{"name": "cache", "emptyDir": map[string]any{}}},
		"containers": []any{
			map[string]any{"name": "job", "image": "job:1", "volumeMounts": []any{
				map[string]any{"name": "cache", "mountPath": "/cache"},
			}},
			map[string]any{"name": "db", "image": "mysql:8", "volumeMounts": []any{
				map[string]any{"name": "cache", "mountPath": "/data", "readOnly": readOnlyInDB},
			}},
		},
	}}
}

func emptyDirManager(t *testing.T, f *podFakeRT) *claimPodManager {
	t.Helper()
	m := newClaimPodManager(f, t.TempDir(), "/workspace", "pause:img", "runner:img", "")
	m.emptyDirBase = t.TempDir()
	return m
}

// With no emptyDir base the claim pod fails instead of falling back to a
// directory beside the workspace, which workspace GC walks.
func TestClaimPod_EmptyDirWithoutBaseFails(t *testing.T) {
	f := &podFakeRT{}
	work := t.TempDir()
	m := newClaimPodManager(f, work, "/workspace", "pause:img", "runner:img", "")
	err := m.Start(context.Background(), emptyDirTemplate(false))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "emptyDir")
	entries, _ := os.ReadDir(filepath.Dir(work))
	for _, e := range entries {
		assert.False(t, strings.HasPrefix(e.Name(), ".ucd-emptydir-"), "no emptyDir root may be created beside the workspace: %s", e.Name())
	}
}

func findMount(s crt.CreateSpec, containerPath string) (crt.Mount, bool) {
	for _, mt := range s.Mounts {
		if mt.ContainerPath == containerPath {
			return mt, true
		}
	}
	return crt.Mount{}, false
}

func TestClaimPod_EmptyDirSharedBetweenContainers(t *testing.T) {
	f := &podFakeRT{}
	m := emptyDirManager(t, f)
	require.NoError(t, m.Start(context.Background(), emptyDirTemplate(false)))
	require.NotEmpty(t, m.emptyDirRoot)
	assert.True(t, strings.HasPrefix(filepath.Base(m.emptyDirRoot), ".ucd-emptydir-"))

	// created: pause, job, db (template order).
	require.Len(t, f.created, 3)
	jobMnt, ok := findMount(f.created[1], "/cache")
	require.True(t, ok, "job mounts the emptyDir at /cache")
	dbMnt, ok := findMount(f.created[2], "/data")
	require.True(t, ok, "db mounts the emptyDir at /data")
	assert.Equal(t, jobMnt.HostPath, dbMnt.HostPath, "one directory backs both mounts")
	assert.Equal(t, filepath.Join(m.emptyDirRoot, "cache"), jobMnt.HostPath)
	fi, err := os.Stat(jobMnt.HostPath)
	require.NoError(t, err)
	assert.True(t, fi.IsDir())
	if runtime.GOOS != "windows" {
		assert.Equal(t, os.FileMode(0o777), fi.Mode().Perm())
	}
	// A container mounts only the volumes it names, and the workspace stays.
	_, ok = findMount(f.created[1], "/data")
	assert.False(t, ok)
	_, ok = findMount(f.created[1], "/workspace")
	assert.True(t, ok)
	// The pause container mounts every emptyDir for the fsGroup helper.
	pauseMnt, ok := findMount(f.created[0], "/.ucd-emptydir/cache")
	require.True(t, ok)
	assert.Equal(t, jobMnt.HostPath, pauseMnt.HostPath)
}

func TestClaimPod_EmptyDirRemovedOnClose(t *testing.T) {
	f := &podFakeRT{}
	m := emptyDirManager(t, f)
	require.NoError(t, m.Start(context.Background(), emptyDirTemplate(false)))
	root := m.emptyDirRoot
	require.DirExists(t, root)
	m.CloseAll(context.Background())
	assert.NoDirExists(t, root)
}

func TestClaimPod_EmptyDirReadOnly(t *testing.T) {
	f := &podFakeRT{}
	m := emptyDirManager(t, f)
	require.NoError(t, m.Start(context.Background(), emptyDirTemplate(true)))
	jobMnt, _ := findMount(f.created[1], "/cache")
	dbMnt, _ := findMount(f.created[2], "/data")
	assert.False(t, jobMnt.ReadOnly)
	assert.True(t, dbMnt.ReadOnly)
}

func TestClaimPod_NonEmptyDirMountFails(t *testing.T) {
	pt := &dsl.JobPodTemplate{Spec: map[string]any{
		"volumes": []any{map[string]any{"name": "h", "hostPath": map[string]any{"path": "/etc"}}},
		"containers": []any{map[string]any{"name": "job", "image": "j", "volumeMounts": []any{
			map[string]any{"name": "h", "mountPath": "/h"},
		}}},
	}}
	f := &podFakeRT{}
	m := emptyDirManager(t, f)
	err := m.Start(context.Background(), pt)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `container "job": volumeMount "h" is not an emptyDir volume`)
	assert.Empty(t, f.created, "nothing is created for a rejected template")
}

func TestClaimPod_MountOfUndeclaredVolumeFails(t *testing.T) {
	// Job named volumes reach containers through claimPodManager.volumeMounts,
	// never through a container's own volumeMounts, so this is a defensive error.
	pt := &dsl.JobPodTemplate{Spec: map[string]any{
		"containers": []any{map[string]any{"name": "job", "image": "j", "volumeMounts": []any{
			map[string]any{"name": "data", "mountPath": "/data"},
		}}},
	}}
	f := &podFakeRT{}
	m := emptyDirManager(t, f)
	err := m.Start(context.Background(), pt)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `volumeMount "data" is not an emptyDir volume`)
	assert.Empty(t, f.created)
}

func TestClaimPod_UnhonouredMountKeysFail(t *testing.T) {
	for name, mnt := range map[string]any{
		"subPath":      map[string]any{"name": "cache", "mountPath": "/c", "subPath": "x"},
		"readOnly str": map[string]any{"name": "cache", "mountPath": "/c", "readOnly": "true"},
		"not a map":    "cache",
	} {
		t.Run(name, func(t *testing.T) {
			pt := emptyDirTemplate(false)
			pt.Spec["containers"].([]any)[0].(map[string]any)["volumeMounts"] = []any{mnt}
			m := emptyDirManager(t, &podFakeRT{})
			require.Error(t, m.Start(context.Background(), pt))
		})
	}
}

func TestClaimPod_EmptyDirRootIsPrivate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permission bits")
	}
	m := emptyDirManager(t, &podFakeRT{})
	require.NoError(t, m.Start(context.Background(), emptyDirTemplate(false)))
	fi, err := os.Stat(m.emptyDirRoot)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o700), fi.Mode().Perm())
}

func TestClaimPod_EmptyDirKeptWhenPooled(t *testing.T) {
	f := &podFakeRT{}
	m := emptyDirManager(t, f)
	require.NoError(t, m.Start(context.Background(), emptyDirTemplate(false)))
	first, _ := findMount(f.created[1], "/cache")
	require.NoError(t, os.WriteFile(filepath.Join(first.HostPath, "x"), []byte("1"), 0o644))

	// Released to the pool: the pod and its directories stay.
	f.running = map[string]bool{"c0": true, "c1": true, "c2": true}
	pool := newHostPodPool(f, 0, 2)
	pool.Release(context.Background(), m.workDir, "j", "fp", m, true)
	assert.DirExists(t, m.emptyDirRoot)
	got, hit := pool.Acquire(context.Background(), m.workDir, "j", "fp")
	require.True(t, hit)
	assert.Same(t, m, got)
	assert.FileExists(t, filepath.Join(first.HostPath, "x"), "emptyDir contents survive reuse")
	assert.Equal(t, filepath.Join(m.emptyDirRoot, "cache"), first.HostPath, "reuse keeps the same HostPath")
}

func TestClaimPod_FSGroupCoversEmptyDirs(t *testing.T) {
	f := &podFakeRT{}
	m := emptyDirManager(t, f)
	pt := emptyDirTemplate(false)
	pt.Spec["securityContext"] = map[string]any{"fsGroup": int64(2000)}
	require.NoError(t, m.Start(context.Background(), pt))
	require.NotEmpty(t, f.execSpecs)
	argv := append(append([]string{}, f.execSpecs[0].Shell...), f.execSpecs[0].Script)
	assert.Contains(t, argv, "/.ucd-emptydir/cache")
}
