package agent

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"

	"github.com/eirueimi/unified-cd/internal/dsl"
	crt "github.com/eirueimi/unified-cd/internal/runtime"
	"k8s.io/apimachinery/pkg/api/resource"
)

// containerDef is the host-supported subset of a podTemplate container: the
// fields the host agent can honor when backing a runsIn.container step or a
// claim pod sidecar. Every other k8s container field is ignored with a WARN
// in parseContainerDef.
type containerDef struct {
	Name     string
	Image    string
	Env      []string // KEY=VALUE
	CPULimit string   // cores, e.g. "0.5" (CreateSpec.CPULimit); empty = no limit
	MemLimit string   // bytes, e.g. "268435456" (CreateSpec.MemLimit); empty = no limit
	// Entrypoint is the podTemplate container's command (ENTRYPOINT override,
	// CreateSpec.Entrypoint); nil = use the image's ENTRYPOINT. Args is its
	// args (CMD override, CreateSpec.Args); nil = use the image's CMD. A
	// service sidecar (mysql, redis, ...) that sets neither runs its image's
	// own entrypoint. claimPodManager.Start forces the primary "job"
	// container's Entrypoint to ucd-sh pause regardless of what the
	// podTemplate set, so it stays alive as an exec target.
	Entrypoint []string
	Args       []string
	// Security is the container's effective identity after pod/container
	// precedence (dsl.ResolveSecurity). Zero when no securityContext is set.
	Security dsl.EffectiveSecurity
	// EmptyDirMounts are the container's mounts of the pod's emptyDir volumes.
	// They carry no host path (that is per run), so the pool fingerprint, which
	// encodes this struct, depends only on the mount layout.
	EmptyDirMounts []emptyDirMount
}

// emptyDirMount is one container volumeMount of an emptyDir volume.
type emptyDirMount struct {
	Volume, MountPath string
	ReadOnly          bool
}

// emptyDirPrefix names the per-claim directory holding a pod's emptyDir
// volumes, created under the workspace base. The startup scratch reaper removes
// stale ones (reapStagingDirs).
const emptyDirPrefix = ".ucd-emptydir-"

// emptyDirPauseRoot is where the pause container mounts every emptyDir (as
// <emptyDirPauseRoot>/<name>), so the fsGroup helper can chown them.
const emptyDirPauseRoot = "/.ucd-emptydir"

// parseContainerDef extracts a containerDef from a raw podTemplate container
// map, keeping only host-supported fields. command/args are parsed into
// Entrypoint/Args respectively (see the containerDef.Entrypoint/Args doc
// comment); they are listed in dsl.HostSupportedContainerFields, so a
// podTemplate that sets them is host-supported and is no longer forced onto
// a Kubernetes agent by PodTemplateNeedsKubernetes. volumeMounts is listed
// there too: claimContainerDefs turns the mounts of the pod's emptyDir volumes
// into containerDef.EmptyDirMounts and rejects any other volumeMount (the
// controller routes those jobs to Kubernetes agents). Job named volumes
// (spec.volumes) reach containers through claimPodManager.volumeMounts, never
// through a container's own volumeMounts. Other host-unsupported fields (ports,
// envFrom, ...) never get here: the claim is refused first, because
// dsl.KubernetesOnlyReason reports them (agent.go) and nothing is dropped.
func parseContainerDef(name string, c map[string]any) (containerDef, error) {
	def := containerDef{Name: name}
	def.Image, _ = c["image"].(string)

	for k := range c {
		// securityContext is consumed by claimContainerDefs (def.Security) and
		// the claim pod builder, so it is not ignored here.
		if k == "securityContext" {
			continue
		}
		if !dsl.HostSupportedContainerFields[k] {
			slog.Warn("podTemplate container field is not supported on the host agent and is ignored",
				"container", name, "field", k)
		}
	}

	def.Entrypoint = stringSlice(c["command"])
	def.Args = stringSlice(c["args"])

	if envs, ok := c["env"].([]any); ok {
		for _, raw := range envs {
			e, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			en, _ := e["name"].(string)
			if en == "" {
				continue
			}
			rawVal, present := e["value"]
			if !present {
				// valueFrom / fieldRef etc. — not resolvable on the host.
				//
				// Unreachable for any run created after the routing predicate
				// (dsl.PodTemplateNeedsKubernetes / containerNeedsKubernetes) started
				// looking inside env: such a container now requires the "pod"
				// capability, which a standard agent never advertises
				// (agentCapabilities in agent.go), and the controller treats an
				// agent with no recorded capabilities as advertising only native
				// and container, so no standard agent can claim this run. The
				// warning, and the ones below, are left in place as defence in
				// depth for a run created before that change, or for this builder
				// being reached by some other path — do not delete as dead code.
				slog.Warn("podTemplate container env without a literal value is ignored on the host agent",
					"container", name, "env", en)
				continue
			}
			ev, ok := rawVal.(string)
			if !ok {
				// A malformed job: k8s hard-errors on this (json.Unmarshal into
				// EnvVar{Value string}); the host matches instead of silently dropping.
				return containerDef{}, fmt.Errorf("podTemplate container %q env %q: value must be a string (got %T); quote the value", name, en, rawVal)
			}
			def.Env = append(def.Env, en+"="+ev)
		}
	}

	if res, ok := c["resources"].(map[string]any); ok {
		if lim, ok := res["limits"].(map[string]any); ok {
			cpu, _ := lim["cpu"].(string)
			mem, _ := lim["memory"].(string)
			def.CPULimit, def.MemLimit = limitStrings(cpu, mem)
			for k := range lim {
				if k == "cpu" || k == "memory" {
					continue
				}
				// Unreachable for any run created after the routing predicate
				// (dsl.PodTemplateNeedsKubernetes / containerNeedsKubernetes) started
				// looking inside resources.limits: a limits key other than cpu/memory
				// (an extended resource, ephemeral-storage, hugepages-*, ...) now
				// requires the "pod" capability, which a standard agent never
				// advertises (agentCapabilities in agent.go) and which the controller
				// never credits to an agent with no recorded capabilities, so no
				// standard agent can claim this run. Left in place as defence in
				// depth for a run created before that change, or for this builder
				// being reached by some other path — do not delete as dead code.
				slog.Warn("podTemplate container resources.limits key is not supported on the host agent "+
					"(only cpu/memory are mapped) and is ignored; route to a Kubernetes agent",
					"container", name, "key", k)
			}
		}
		if reqs, ok := res["requests"].(map[string]any); ok && len(reqs) > 0 {
			// Unreachable for any run created after the routing predicate
			// (dsl.PodTemplateNeedsKubernetes / containerNeedsKubernetes) started
			// looking inside resources: such a container now requires the "pod"
			// capability, which a standard agent never advertises
			// (agentCapabilities in agent.go), and the controller treats an agent
			// with no recorded capabilities as advertising only native and
			// container, so no standard agent can claim this run. This warning is
			// left in place as defence in depth for a run created before that
			// change, or for this builder being reached by some other path — do
			// not delete as dead code.
			slog.Warn("podTemplate container resources.requests is not supported on the host agent "+
				"(docker/podman have no request concept) and is ignored; use resources.limits or route to a Kubernetes agent",
				"container", name)
		}
	}
	return def, nil
}

// stringSlice converts a raw podTemplate container's "command" or "args"
// value (decoded as []any of strings, mirroring k8s' []string fields) to
// []string, skipping non-string entries. A missing/wrong-typed key or an
// empty list yields nil. Used by parseContainerDef.
func stringSlice(raw any) []string {
	items, ok := raw.([]any)
	if !ok {
		return nil
	}
	var out []string
	for _, item := range items {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// limitStrings converts k8s quantity strings (e.g. "500m", "256Mi") to the
// CreateSpec representation: CPU in cores ("0.5") and memory in bytes
// ("268435456"). An empty or unparseable input yields an empty output (no
// limit). Used by parseContainerDef.
func limitStrings(cpu, mem string) (cpuCores, memBytes string) {
	if cpu != "" {
		if q, err := resource.ParseQuantity(cpu); err == nil {
			cpuCores = strconv.FormatFloat(float64(q.MilliValue())/1000.0, 'g', -1, 64)
		}
	}
	if mem != "" {
		if q, err := resource.ParseQuantity(mem); err == nil {
			memBytes = strconv.FormatInt(q.Value(), 10)
		}
	}
	return cpuCores, memBytes
}

const primaryContainerName = "job"

// podVolumes returns the pod's declared volumes by name: true for an emptyDir,
// false for any other type.
func podVolumes(pt *dsl.JobPodTemplate) map[string]bool {
	out := map[string]bool{}
	if pt == nil {
		return out
	}
	vols, _ := pt.Spec["volumes"].([]any)
	for _, raw := range vols {
		v, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		name, _ := v["name"].(string)
		if name == "" {
			continue
		}
		_, isEmptyDir := v["emptyDir"]
		out[name] = isEmptyDir
	}
	return out
}

// podEmptyDirNames returns the pod's emptyDir volume names in declaration order.
func podEmptyDirNames(pt *dsl.JobPodTemplate) []string {
	if pt == nil {
		return nil
	}
	var out []string
	seen := map[string]bool{}
	vols, _ := pt.Spec["volumes"].([]any)
	for _, raw := range vols {
		v, _ := raw.(map[string]any)
		name, _ := v["name"].(string)
		if _, ok := v["emptyDir"]; ok && name != "" && !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	return out
}

// emptyDirMountsOf extracts the container's mounts of emptyDir volumes. Any
// other mount is an error (defensive: the controller's classifier pins a mount
// of a non-emptyDir or undeclared volume, a non-map entry, or one carrying keys
// other than name/mountPath/readOnly to Kubernetes agents, so none reaches a
// host agent).
func emptyDirMountsOf(name string, c map[string]any, vols map[string]bool) ([]emptyDirMount, error) {
	var out []emptyDirMount
	mounts, _ := c["volumeMounts"].([]any)
	for _, raw := range mounts {
		m, ok := raw.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("container %q: volumeMount is not an object; the controller routes such jobs to Kubernetes agents", name)
		}
		vol, _ := m["name"].(string)
		isEmptyDir := vols[vol]
		if !isEmptyDir {
			return nil, fmt.Errorf("container %q: volumeMount %q is not an emptyDir volume; the controller routes such jobs to Kubernetes agents", name, vol)
		}
		path, _ := m["mountPath"].(string)
		if path == "" {
			return nil, fmt.Errorf("container %q: volumeMount %q has no mountPath", name, vol)
		}
		for k := range m {
			if k != "name" && k != "mountPath" && k != "readOnly" {
				return nil, fmt.Errorf("container %q: volumeMount %q sets %q, which the host agent does not honour; the controller routes such jobs to Kubernetes agents", name, vol, k)
			}
		}
		ro := false
		if rv, present := m["readOnly"]; present {
			if ro, ok = rv.(bool); !ok {
				return nil, fmt.Errorf("container %q: volumeMount %q readOnly must be a boolean", name, vol)
			}
		}
		out = append(out, emptyDirMount{Volume: vol, MountPath: path, ReadOnly: ro})
	}
	return out, nil
}

// claimContainerDefs returns every container the claim pod must run, in
// podTemplate order, injecting the default runner as the "job" (primary)
// container when the template does not define one. A nil podTemplate yields
// just the injected primary — the host twin of k8s defaultPodSpec.
//
// A podTemplate with two containers sharing the same name is malformed, but
// is not rejected at apply time (k8s itself would reject it as a Pod spec,
// but the host agent parses the raw map itself). Rather than silently
// letting a later duplicate overwrite an earlier container's handle (which
// would leak the first container — started, but no longer reachable via
// Exec's name lookup, and never torn down by name), the first definition
// for a given name wins and every later duplicate is dropped with a WARN.
func claimContainerDefs(pt *dsl.JobPodTemplate, runnerImage string) ([]containerDef, error) {
	var defs []containerDef
	seen := map[string]bool{}
	podSC := podSecurityContext(pt)
	vols := podVolumes(pt)
	if pt != nil {
		containers, _ := pt.Spec["containers"].([]any)
		for idx, raw := range containers {
			c, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			name, _ := c["name"].(string)
			if name == "" {
				return nil, fmt.Errorf("podTemplate container at index %d has no name", idx)
			}
			if seen[name] {
				slog.Warn("podTemplate has more than one container with the same name; keeping the first and dropping the duplicate", "container", name)
				continue
			}
			seen[name] = true
			def, err := parseContainerDef(name, c)
			if err != nil {
				return nil, err
			}
			if def.EmptyDirMounts, err = emptyDirMountsOf(name, c, vols); err != nil {
				return nil, err
			}
			ctrSC, _ := c["securityContext"].(map[string]any)
			if def.Security, err = dsl.ResolveSecurity(podSC, ctrSC); err != nil {
				return nil, fmt.Errorf("container %q: %w", name, err)
			}
			defs = append(defs, def)
		}
	}
	for _, d := range defs {
		if d.Name == primaryContainerName {
			return defs, nil
		}
	}
	primary := containerDef{Name: primaryContainerName, Image: runnerImage}
	var err error
	if primary.Security, err = dsl.ResolveSecurity(podSC, nil); err != nil {
		return nil, fmt.Errorf("container %q: %w", primaryContainerName, err)
	}
	return append(defs, primary), nil
}

// claimNeedsRunnerImage reports whether building the claim pod for pt would
// inject the default primary "job" container backed by RunnerImage. It mirrors
// claimContainerDefs' injection rule: false when pt already defines a container
// named primaryContainerName, in which case RunnerImage is unused and may be
// empty.
func claimNeedsRunnerImage(pt *dsl.JobPodTemplate) bool {
	if pt == nil {
		return true
	}
	containers, _ := pt.Spec["containers"].([]any)
	for _, raw := range containers {
		c, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if name, _ := c["name"].(string); name == primaryContainerName {
			return false
		}
	}
	return true
}

// claimPodManager emulates a k8s pod on the host runtime for one claim: a
// pause container owns the network namespace; every podTemplate container
// (plus the injected "job" primary) joins it via --network container: and
// bind-mounts the claim workspace. Sidecars are therefore reachable on
// localhost from every step, and two concurrent claims can never collide on
// ports (separate netns, nothing published).
type claimPodManager struct {
	rt          crt.ContainerRuntime
	workDir     string
	mountPath   string
	pauseImage  string
	runnerImage string
	// toolsDir is the host directory the agent wrote the embedded ucd-sh
	// shim into at startup (see Agent.InstallShim). Every container the
	// claim pod creates bind-mounts it read-only at /.ucd (ucdToolsMount),
	// so the shim is available as the exec target for the shell argv
	// default and as the pause/keep-alive binary. Empty means "no shim
	// mount" — used by tests that never exec anything shim-dependent; a
	// real agent (via cmd/unified-cd-agent's InstallShim wiring) always sets it.
	toolsDir string

	// emptyDirBase is the directory Start creates emptyDirRoot in (the agent's
	// workspace base); it must be set for a pod that declares an emptyDir, and
	// Start fails when it is empty. emptyDirRoot holds one
	// 0777 subdirectory per emptyDir volume of the podTemplate, bind-mounted into
	// the containers that mount it. Start creates it (only when the pod declares
	// an emptyDir) and closeAllLocked removes it, so a pooled pod keeps it, as an
	// emptyDir lives as long as its pod.
	emptyDirBase string
	emptyDirRoot string

	// volumeMounts are the named volumes bind-mounted into every container
	// beside the workspace (isolatedVolumeMounts). A volume at the workspace
	// root is not among them: it replaces the workspace mount's host path.
	volumeMounts []crt.Mount

	// maxMappedID is the highest container ID the runtime's user namespace
	// maps (the rootless limit, design 5.4); 0 means no limit. Set before
	// Start. runLog receives helper output (fsgroup warnings) for the run log.
	maxMappedID int64
	runLog      func(lines []string)

	// agentID labels every container of the pod (claimPodLabels) so the
	// startup sweep can find them after a crash. Empty = no labels.
	agentID string

	// interrupted records that an exec run through the pause container was cut
	// off by context cancellation (see execHelper); hostBackend.CloseScopes
	// then discards the pod instead of pooling it.
	interrupted atomic.Bool

	mu    sync.Mutex
	pause crt.ContainerHandle
	open  map[string]crt.ContainerHandle // container name → handle

	// podTemplate is the pt Start was called with, retained so SidecarHandles
	// can enumerate sidecar ordinals via dsl.SidecarContainerNames — the SAME
	// helper the controller and the k8s agent use. Deriving order any other
	// way (e.g. from claimContainerDefs, which de-dups same-named containers)
	// would let the host's ordinals diverge from the controller's for a
	// malformed podTemplate with duplicate container names.
	podTemplate *dsl.JobPodTemplate
}

func newClaimPodManager(rt crt.ContainerRuntime, workDir, mountPath, pauseImage, runnerImage, toolsDir string) *claimPodManager {
	return &claimPodManager{rt: rt, workDir: workDir, mountPath: mountPath,
		pauseImage: pauseImage, runnerImage: runnerImage, toolsDir: toolsDir, open: map[string]crt.ContainerHandle{}}
}

// ucdShPause is the Go keep-alive: it replaces "sleep infinity" for every
// container that must stay running as an exec target rather than run its
// image's own entrypoint (see crt.CreateSpec.Entrypoint) — the pause container
// (owns the claim pod's netns for its whole lifetime) and the primary "job"
// container (the exec target for container:-less steps). Unlike sleep
// infinity it requires no binary in the target image (it IS the shim,
// bind-mounted read-only at /.ucd — see ucdToolsMount), reaps zombies as
// PID 1, and exits promptly on SIGTERM instead of having to be killed.
var ucdShPause = []string{"/.ucd/ucd-sh", "pause"}

// ucdDefaultShell is the effective shell argv a container-targeted exec uses
// when the step carries no ClaimStep.Shell (the controller never writes
// this path itself — see api.ClaimStep.Shell's doc comment — so the agent
// applies it here, the one place that knows about /.ucd).
var ucdDefaultShell = []string{"/.ucd/ucd-sh", "-c"}

// effectiveShell returns shell if non-empty, else the shim default. Shared
// by every host exec path (claim pod, scope containers) so "nil/empty Shell
// means the shim default" is decided in exactly one place.
func effectiveShell(shell []string) []string {
	if len(shell) > 0 {
		return shell
	}
	return ucdDefaultShell
}

// ucdToolsMount returns the read-only /.ucd bind mount for toolsDir, or nil
// when toolsDir is empty (see claimPodManager.toolsDir's doc comment).
func ucdToolsMount(toolsDir string) []crt.Mount {
	if toolsDir == "" {
		return nil
	}
	return []crt.Mount{{HostPath: toolsDir, ContainerPath: "/.ucd", ReadOnly: true}}
}

// containerMounts returns the mounts every claim-pod container gets, pause
// included: the workspace, the named volumes and the read-only /.ucd shim.
func (m *claimPodManager) containerMounts() []crt.Mount {
	mounts := append([]crt.Mount{{HostPath: m.workDir, ContainerPath: m.mountPath}}, m.volumeMounts...)
	return append(mounts, ucdToolsMount(m.toolsDir)...)
}

// emptyDirMountsFor returns the binds of the emptyDir volumes def mounts.
func (m *claimPodManager) emptyDirMountsFor(def containerDef) []crt.Mount {
	var out []crt.Mount
	for _, em := range def.EmptyDirMounts {
		out = append(out, crt.Mount{HostPath: filepath.Join(m.emptyDirRoot, em.Volume), ContainerPath: em.MountPath, ReadOnly: em.ReadOnly})
	}
	return out
}

// pauseEmptyDirMounts returns the pause container's mounts of every emptyDir,
// at emptyDirPauseRoot/<name>.
func (m *claimPodManager) pauseEmptyDirMounts(names []string) []crt.Mount {
	var out []crt.Mount
	for _, n := range names {
		out = append(out, crt.Mount{HostPath: filepath.Join(m.emptyDirRoot, n), ContainerPath: emptyDirPauseRoot + "/" + n})
	}
	return out
}

// createEmptyDirs creates emptyDirRoot with one world-writable subdirectory per
// name (Kubernetes emptyDir is 0777 too; fsGroup narrows ownership later).
func (m *claimPodManager) createEmptyDirs(names []string) error {
	// There is no fallback to a directory beside the workspace: that one is
	// walked by workspace GC, which would delete a live emptyDir.
	base := m.emptyDirBase
	if base == "" {
		return fmt.Errorf("create emptyDir root: the agent's workspace base directory is unknown")
	}
	root, err := os.MkdirTemp(base, emptyDirPrefix)
	if err != nil {
		return fmt.Errorf("create emptyDir root: %w", err)
	}
	m.emptyDirRoot = root
	// The root stays 0700 (MkdirTemp): the volume directories below are
	// world-writable, and the runtime bind-mounts them directly, so containers
	// never traverse the root.
	for _, n := range names {
		if n != filepath.Base(n) || n == "." || n == ".." {
			return fmt.Errorf("emptyDir volume name %q is not a valid directory name", n)
		}
		d := filepath.Join(root, n)
		if err := os.Mkdir(d, 0o777); err != nil {
			return fmt.Errorf("create emptyDir %q: %w", n, err)
		}
		if err := os.Chmod(d, 0o777); err != nil { // Mkdir applies the umask
			return fmt.Errorf("create emptyDir %q: %w", n, err)
		}
	}
	return nil
}

// Start builds the claim pod eagerly: pause first (netns owner), then every
// container def. Sidecars must be listening before any step runs, which is
// why this is claim-start eager, not step-time lazy.
//
// Create-time audit (what a reused pod may carry from its first run). Every
// crt.CreateSpec input below is part of the pool fingerprint
// (hostPodFingerprint): Image (resolved per run, because the controller expands
// the podTemplate's images with the run's params and vars, so the fingerprint
// holds the expanded reference and its image ID), Env (the podTemplate's
// literal values), CPU/memory limits, WorkDir (the mountPath) and Mounts
// (workDir, toolsDir; volumeMounts are empty for a poolable claim; the emptyDir
// binds are fingerprinted as containerDef.EmptyDirMounts, without the per-run
// host directory), User (image
// user plus security context), GroupAdd, Cap*, NoNewPrivileges, ReadOnlyRootfs,
// Entrypoint/Args, and the pause image.
// Run-specific values never reach Create: step env, secrets and credentials
// travel in crt.ExecSpec.Env at Exec time. runLog and the fsGroup chown are
// per start and are re-applied on a pool hit. Nothing else needs moving;
// TestClaimPod_CreateSpecsCarryNoRunSpecificValues locks this in.
func (m *claimPodManager) Start(ctx context.Context, pt *dsl.JobPodTemplate) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.podTemplate = pt
	defs, err := claimContainerDefs(pt, m.runnerImage)
	if err != nil {
		return fmt.Errorf("claim pod: %w", err)
	}
	podEff, err := dsl.ResolveSecurity(podSecurityContext(pt), nil)
	if err != nil {
		return fmt.Errorf("claim pod: %w", err)
	}
	// An ID the rootless runtime cannot map fails the claim before anything
	// is created (design 5.4).
	if err := checkMappedRange(podEff, m.maxMappedID); err != nil {
		return fmt.Errorf("claim pod: %w", err)
	}
	for _, def := range defs {
		if err := checkMappedRange(def.Security, m.maxMappedID); err != nil {
			return fmt.Errorf("claim pod: container %q: %w", def.Name, err)
		}
	}
	emptyDirs := podEmptyDirNames(pt)
	if len(emptyDirs) > 0 {
		if err := m.createEmptyDirs(emptyDirs); err != nil {
			m.removeEmptyDirRoot(ctx)
			return fmt.Errorf("claim pod: %w", err)
		}
	}
	// The pause container owns the netns and is the agent's root helper
	// (design 6.2): --user 0:0 whatever the pause image's USER, with the same
	// workspace, volume and /.ucd mounts as the job containers so one path
	// names the same inode everywhere. It must outlive the whole claim:
	// without an explicit keep-alive it would run its image's default
	// entrypoint and could exit immediately, collapsing the netns every other
	// claim container shares. ucdShPause IS the shim binary (/.ucd), not
	// something the pause image is expected to provide.
	pause, err := m.rt.Create(ctx, crt.CreateSpec{
		Image:      m.pauseImage,
		Entrypoint: ucdShPause,
		User:       "0:0",
		Mounts:     append(m.containerMounts(), m.pauseEmptyDirMounts(emptyDirs)...),
		Labels:     claimPodLabels(m.agentID),
	})
	if err != nil {
		m.removeEmptyDirRoot(ctx)
		return fmt.Errorf("claim pod: start pause container (image %q): %w", m.pauseImage, err)
	}
	m.pause = pause
	// fsGroup runs before any job or sidecar container exists (design 6.2).
	if podEff.FSGroup != nil {
		if err := m.applyFSGroup(ctx, *podEff.FSGroup, podEff.FSGroupChangePolicy); err != nil {
			m.closeAllLocked(ctx)
			return fmt.Errorf("claim pod: %w", err)
		}
	}
	// runAsNonRoot and image-user checks for every container, before the first
	// one is created: a sidecar running its own entrypoint must never start as
	// root first.
	users := make([]string, len(defs))
	for i, def := range defs {
		u, err := m.resolveUser(ctx, def)
		if err != nil {
			m.closeAllLocked(ctx)
			return fmt.Errorf("claim pod: %w", err)
		}
		users[i] = u
	}
	for i, def := range defs {
		// A service sidecar runs its own entrypoint/CMD (Entrypoint/Args from
		// its podTemplate); the primary "job" container is forced to the
		// ucd-sh pause keep-alive via Entrypoint (clearing whatever ENTRYPOINT
		// its image declares) so it stays alive as the step exec target.
		entrypoint, cargs := def.Entrypoint, def.Args
		if def.Name == primaryContainerName {
			entrypoint, cargs = ucdShPause, nil
		}
		h, err := m.rt.Create(ctx, crt.CreateSpec{
			Image:            def.Image,
			Env:              def.Env,
			CPULimit:         def.CPULimit,
			MemLimit:         def.MemLimit,
			WorkDir:          m.mountPath,
			Mounts:           append(m.containerMounts(), m.emptyDirMountsFor(def)...),
			User:             users[i],
			GroupAdd:         groupAdd(def.Security),
			CapDrop:          def.Security.CapDrop,
			CapAdd:           def.Security.CapAdd,
			NoNewPrivileges:  def.Security.NoNewPrivileges,
			ReadOnlyRootfs:   def.Security.ReadOnlyRootfs,
			NetworkContainer: pause.ID,
			Entrypoint:       entrypoint,
			Args:             cargs,
			Labels:           claimPodLabels(m.agentID),
		})
		if err != nil {
			m.closeAllLocked(ctx)
			return fmt.Errorf("claim pod: start container %q (image %q): %w", def.Name, def.Image, err)
		}
		m.open[def.Name] = h
	}
	return nil
}

// SidecarHandles returns the live user sidecar containers (every non-"job"
// container), each tagged with its ordinal so the caller can compute its log
// index via dsl.SidecarLogIndex. Ordinals are derived from
// dsl.SidecarContainerNames(m.podTemplate) — the SAME helper the controller
// (planned_steps.go) and the k8s agent use — rather than from
// claimContainerDefs' de-duplicated order, so a malformed podTemplate with a
// duplicate container name still yields ordinals the controller agrees with:
// a duplicate name here produces two SidecarHandle entries (ordinals k and
// k+1) that both resolve to the single open handle claimContainerDefs
// actually created (it keeps the first and drops the duplicate with a WARN —
// see claimContainerDefs' doc comment). Names with no open handle (should not
// happen in practice, since claimContainerDefs creates one for every name
// SidecarContainerNames returns) are skipped.
func (m *claimPodManager) SidecarHandles() []SidecarHandle {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []SidecarHandle
	for k, name := range dsl.SidecarContainerNames(m.podTemplate) {
		if h, ok := m.open[name]; ok {
			out = append(out, SidecarHandle{Name: name, Ordinal: k, Handle: h})
		}
	}
	return out
}

// Exec runs script in the named claim-pod container; "" targets the primary
// ("job") container, mirroring k8s exec's empty-container fallback
// (internal/k8sagent/executor.go). shell is the step's effective interpreter
// argv (nil/empty resolves to the shim default — see effectiveShell); it is
// always set explicitly here so the runtime layer stays dumb (crt.ExecSpec's
// own fallback is only for callers outside the agent).
func (m *claimPodManager) Exec(ctx context.Context, container, script string, shell, env []string, stdout, stderr io.Writer) (int, error) {
	if container == "" {
		container = primaryContainerName
	}
	m.mu.Lock()
	h, ok := m.open[container]
	m.mu.Unlock()
	if !ok {
		return -1, fmt.Errorf("container %q is not defined in the job's podTemplate", container)
	}
	return m.rt.Exec(ctx, h, crt.ExecSpec{Script: script, Shell: effectiveShell(shell), Env: env}, stdout, stderr)
}

func (m *claimPodManager) CloseAll(ctx context.Context) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.closeAllLocked(ctx)
}

func (m *claimPodManager) closeAllLocked(ctx context.Context) {
	for name, h := range m.open {
		if err := m.rt.Remove(ctx, h); err != nil {
			slog.Warn("claim pod teardown: container remove failed", "container", name, "error", err)
		}
	}
	m.open = map[string]crt.ContainerHandle{}
	if m.pause.ID != "" {
		if err := m.rt.Remove(ctx, m.pause); err != nil {
			slog.Warn("claim pod teardown: pause remove failed", "error", err)
		}
		m.pause = crt.ContainerHandle{}
	}
	m.removeEmptyDirRoot(ctx)
}

// removeEmptyDirRoot removes the pod's emptyDir directories. It runs after the
// containers are gone; files a container running as another user left behind
// are removed through the cleanup container (wipeDir).
func (m *claimPodManager) removeEmptyDirRoot(ctx context.Context) {
	if m.emptyDirRoot == "" {
		return
	}
	rtFn := func() (crt.ContainerRuntime, error) { return m.rt, nil }
	if err := wipeDir(ctx, m.emptyDirRoot, false, rtFn, m.toolsDir); err != nil {
		slog.Warn("claim pod teardown: emptyDir remove failed", "dir", m.emptyDirRoot, "error", err)
		return
	}
	m.emptyDirRoot = ""
}
