package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/eirueimi/unified-cd/internal/api"
	"github.com/eirueimi/unified-cd/internal/artifact"
	"github.com/eirueimi/unified-cd/internal/cache"
	"github.com/eirueimi/unified-cd/internal/dsl"
	"github.com/eirueimi/unified-cd/internal/objtransfer"
	crt "github.com/eirueimi/unified-cd/internal/runtime"
	"github.com/eirueimi/unified-cd/internal/secrets"
)

// runStepFn / runStepWithShellFn are indirected for testability, mirroring
// this codebase's existing exec-seam pattern (e.g. runtime.execCommand,
// runtime.lookPath): hostBackend's native-path dispatch tests (nil step.Shell
// -> RunStep, non-nil -> RunStepWithShell with the declared argv) swap these
// to observe which path was taken and with what arguments, without spawning
// a real host process.
var runStepFn = RunStep
var runStepWithShellFn = RunStepWithShell

// hostBackend is the ExecBackend implementation for the host (bare-process)
// agent. It owns the claim-scoped scopeManager (uses-scope containers), created
// lazily on first use, plus the secret masker used by StepLogWriters.
//
// pod is the claim pod backing an ISOLATED claim (nil for native: true). When
// set, every default step execs into its primary "job" container, container:
// steps exec into the named container, DefaultAgentOS reports "linux", and
// non-scoped cache paths resolve against the claim workspace (the bind mount
// makes the host workDir and the in-container mountPath the same tree). When
// nil, the backend keeps today's native behavior exactly: default steps run as
// host processes, container: steps error, DefaultAgentOS is runtime.GOOS, and
// non-scoped cache paths are left as authored.
type hostBackend struct {
	a     *Agent
	runID string
	// jobName is the claim's qualified job name (e.g. "team-a/build"), used to
	// namespace cache entries (cache.Save/cache.Restore's jobName parameter)
	// so one job can never plant or restore another job's cache entry.
	jobName string
	workDir string
	pod     *claimPodManager
	// claimSince, when non-zero, bounds sidecar log streaming to output after
	// the claim started (a reused pod's containers predate the run).
	claimSince time.Time

	// poolKey, when set, is where CloseScopes releases the claim pod instead of
	// removing it (podTemplate.reuse). execInterrupted records that an exec in
	// the pod was cut off by context cancellation: the client-side kill leaves
	// the exec's process running inside the container, so such a pod is never
	// reused.
	poolKey         *hostPoolKey
	execInterrupted atomic.Bool

	// mountPath is the in-container path the host workspace is bind-mounted
	// at for an isolated claim's pod containers (pod.mountPath, itself
	// computed via hostNamedMountPath at pod construction time). Empty for a
	// native claim (pod == nil), where it is unused. Set once at
	// construction so WorkspacePath can report it without touching pod.
	mountPath string

	scopesMu sync.Mutex
	scopes   *scopeManager

	masker      *secrets.Masker
	sidecarPump *sidecarLogPump

	// volumePaths maps each mounted volume's alias to the path a step sees it
	// at: a host path for a native claim, a container path for an isolated one
	// (mountVolumes / isolatedVolumeMounts). Empty when the job mounts none.
	volumePaths map[string]string

	// volumeRefs are the volumes this claim mounts at a path inside the
	// workspace (relativeVolumeMounts). The host directory at such a path is an
	// empty mountpoint (isolated) or a link (native), so artifact and cache
	// paths inside one are resolved to the volume's own host directory
	// (resolveInVolumeMount), and an archive of an ancestor leaves it out
	// (excludeVolumes).
	volumeRefs []volumeMountRef

	// objects is the claim's presign client for caches (see cacheRemote).
	objectsOnce sync.Once
	objects     *objtransfer.Client
}

// newHostBackend constructs the ExecBackend for one claim's executeRun call.
// jobName is the claim's qualified job name, threaded into cache.Save/
// cache.Restore for per-job namespacing. pod is the claim pod for an isolated
// claim, or nil for a native (native: true) claim.
func newHostBackend(a *Agent, runID, jobName, workDir string, pod *claimPodManager) *hostBackend {
	b := &hostBackend{a: a, runID: runID, jobName: jobName, workDir: workDir, pod: pod}
	if pod != nil {
		b.mountPath = pod.mountPath
	}
	return b
}

// hostScopeHandle is the concrete payload behind ScopeHandle on the host
// backend: the claim's scopeManager plus the specific scope container handle
// resolved for one step.
type hostScopeHandle struct {
	sm *scopeManager
	h  crt.ContainerHandle
}

func wrapHostScope(sm *scopeManager, h crt.ContainerHandle) ScopeHandle {
	if sm == nil {
		return ScopeHandle{}
	}
	return ScopeHandle{opaque: hostScopeHandle{sm: sm, h: h}}
}

func unwrapHostScope(sh ScopeHandle) (*scopeManager, crt.ContainerHandle, bool) {
	if sh.IsZero() {
		return nil, crt.ContainerHandle{}, false
	}
	hs, ok := sh.opaque.(hostScopeHandle)
	if !ok {
		return nil, crt.ContainerHandle{}, false
	}
	return hs.sm, hs.h, true
}

// getScopes returns the claim's scopeManager, creating it lazily on first use.
// See scopeManager's doc comment for the concurrency rationale (parallel:
// stages may call this from multiple goroutines at once).
func (b *hostBackend) getScopes() (*scopeManager, error) {
	b.scopesMu.Lock()
	defer b.scopesMu.Unlock()
	if b.scopes != nil {
		return b.scopes, nil
	}
	rt, err := b.a.containerRuntime()
	if err != nil {
		return nil, fmt.Errorf("uses-scope requires a container runtime: %w", err)
	}
	b.scopes = newScopeManager(rt, b.a.ToolsDir)
	b.scopes.agentID = b.a.ID
	return b.scopes, nil
}

// RunDefault runs a default step: for an isolated claim it execs into the
// pod's primary ("job") container (with step.Shell threaded through, nil
// meaning the shim default); for a native claim it runs directly on the host
// workspace — today's bash path (RunStep) when step.Shell is unset, or the
// declared interpreter argv (RunStepWithShell) when set.
func (b *hostBackend) RunDefault(ctx context.Context, step api.ClaimStep, script string, env []string, stdout, stderr io.Writer) (int, error) {
	if b.pod != nil {
		return b.podExec(ctx, "", script, step.Shell, env, stdout, stderr)
	}
	if len(step.Shell) > 0 {
		return runStepWithShellFn(ctx, step.Shell, script, stdout, stderr, env, b.a.ExposeEnv, b.workDir)
	}
	return runStepFn(ctx, script, stdout, stderr, env, b.a.ExposeEnv, b.workDir)
}

// hostNamedMountPath is the in-container path the host workspace is bind-mounted
// at for the claim pod's containers. It mirrors the k8s workspace mount
// (podbuilder.injectWorkspace): /workspace unless the podTemplate overrides it.
func hostNamedMountPath(pt *dsl.JobPodTemplate) string {
	if pt != nil && pt.Workspace != nil && pt.Workspace.MountPath != "" {
		return pt.Workspace.MountPath
	}
	return "/workspace"
}

// RunNamedContainer runs a container: step in the claim pod's named container,
// defined in the claim's podTemplate and sharing the workspace via the pod
// bind mount. This is the host counterpart to the k8s agent's
// exec-into-named-pod-container behavior. A native claim has no pod, so a
// container: step is an error there (no silent host fallback).
func (b *hostBackend) RunNamedContainer(ctx context.Context, step api.ClaimStep, container, script string, env []string, stdout, stderr io.Writer) (int, error) {
	if b.pod == nil {
		return -1, fmt.Errorf("container: %q requires an isolated job (this claim is native)", container)
	}
	return b.podExec(ctx, container, script, step.Shell, env, stdout, stderr)
}

// podExec runs an exec in the claim pod and notes when the context cut it off.
func (b *hostBackend) podExec(ctx context.Context, container, script string, shell, env []string, stdout, stderr io.Writer) (int, error) {
	code, err := b.pod.Exec(ctx, container, script, shell, env, stdout, stderr)
	if ctx.Err() != nil {
		b.execInterrupted.Store(true)
	}
	return code, err
}

// EnsureScope provisions (or reuses) the step's uses-scope container.
func (b *hostBackend) EnsureScope(ctx context.Context, step api.ClaimStep, env []string) (ScopeHandle, error) {
	sm, err := b.getScopes()
	if err != nil {
		return ScopeHandle{}, err
	}
	h, err := sm.ensure(ctx, step, env)
	if err != nil {
		return ScopeHandle{}, err
	}
	return wrapHostScope(sm, h), nil
}

// RunInScope executes script inside the scope container identified by h.
func (b *hostBackend) RunInScope(ctx context.Context, h ScopeHandle, script string, shell []string, env []string, stdout, stderr io.Writer) (int, error) {
	sm, handle, ok := unwrapHostScope(h)
	if !ok {
		return -1, fmt.Errorf("RunInScope: no scope handle")
	}
	return sm.exec(ctx, handle, script, shell, env, stdout, stderr)
}

// CloseScopes tears down every scope container opened during the claim and, for
// an isolated claim, the claim pod (all containers plus the pause netns owner).
func (b *hostBackend) CloseScopes(ctx context.Context) {
	if b.sidecarPump != nil {
		b.sidecarPump.Stop(ctx)
	}

	b.scopesMu.Lock()
	scopes := b.scopes
	b.scopesMu.Unlock()
	if scopes != nil {
		scopes.closeAll(ctx)
	}

	if b.pod == nil {
		return
	}
	if b.poolKey == nil || b.a.hostPool == nil {
		b.pod.CloseAll(ctx)
		return
	}
	// Pooled: the pod outlives the run only if nothing in it can still be
	// running this run's work and every container is up.
	healthy := !b.execInterrupted.Load() && !b.pod.interrupted.Load()
	if healthy {
		pr, ok := b.pod.rt.(crt.PodRuntime)
		healthy = ok && podRunning(ctx, pr, b.pod)
	}
	b.a.hostPool.Release(ctx, b.poolKey.workDir, b.poolKey.jobName, b.poolKey.fingerprint, b.pod, healthy)
}

// cacheRemote returns this claim's cache: presigned URLs (or the controller's
// streaming routes with objectTransfer: controller). The controller derives the
// cache namespace from the run's job, so no job name is sent.
func (b *hostBackend) cacheRemote() cache.Remote {
	if b.a.cacheStoreOverride != nil {
		return &cache.StoreRemote{Store: b.a.cacheStoreOverride, JobName: b.jobName}
	}
	// One client per claim, so a controller-mode fallback learned from one
	// presign answer applies to every later cache operation of the claim.
	b.objectsOnce.Do(func() { b.objects = b.a.Client.ObjectsFor(b.runID) })
	return b.objects.Caches()
}

// CacheRestore restores a cache entry into path (host workspace path, or
// scope-container path when scope is non-zero), reporting a cache hit.
func (b *hostBackend) CacheRestore(ctx context.Context, scope ScopeHandle, key string, restoreKeys []string, path string) (bool, error) {
	sm, h, ok := unwrapHostScope(scope)
	if !ok {
		var written artifact.Written
		exclude := b.excludeVolumes(ctx, "cache restore", path)
		var hit bool
		var skipped int
		var err error
		if root, ok := b.confineRootOf(path); ok {
			hit, skipped, err = cache.RestoreInWritten(ctx, b.cacheRemote(), absOrSelf(root), absOrSelf(path), key, restoreKeys, exclude, &written)
		} else {
			hit, skipped, err = cache.RestoreWritten(ctx, b.cacheRemote(), path, key, restoreKeys, exclude, &written)
		}
		if err != nil && !errors.Is(err, cache.ErrCacheMiss) {
			return false, err
		}
		b.warnSkippedLinks(ctx, skipped)
		if hit {
			if err := b.chownAgentWrite(ctx, &written); err != nil {
				return false, err
			}
		}
		return hit, nil
	}
	hostDir, err := os.MkdirTemp("", "ucd-scope-cache-restore-")
	if err != nil {
		return false, err
	}
	defer os.RemoveAll(hostDir)
	hit, skipped, err := cache.RestoreWritten(ctx, b.cacheRemote(), hostDir, key, restoreKeys, nil, nil)
	if err != nil && !errors.Is(err, cache.ErrCacheMiss) {
		return false, err
	}
	b.warnSkippedLinks(ctx, skipped)
	if !hit {
		return false, nil
	}
	if err := sm.copyIn(ctx, h, hostDir, path); err != nil {
		return false, err
	}
	return true, nil
}

// warnSkippedLinks tells the run log that a cache restore skipped link
// entries, on the same stream and with the same text as the k8s sidecar's.
func (b *hostBackend) warnSkippedLinks(ctx context.Context, n int) {
	if n <= 0 {
		return
	}
	p := NewLogPusher(b.a.Client, b.a.ID, b.runID, dsl.ArtifactLogIndex, "stderr")
	p.SetMasker(b.masker)
	fmt.Fprintln(p, artifact.SkippedLinksWarning(n))
	p.Flush(ctx)
}

// CacheSave archives path (host workspace path, or scope-container path when
// scope is non-zero) under key.
func (b *hostBackend) CacheSave(ctx context.Context, scope ScopeHandle, key, path string, ttlDays int) error {
	sm, h, ok := unwrapHostScope(scope)
	if !ok {
		return b.readWithFallback(ctx, "cache save", path, func(root, p string, exclude []string) error {
			if root != "" {
				return cache.SaveIn(ctx, b.cacheRemote(), root, p, key, ttlDays, exclude)
			}
			return cache.SaveExcluding(ctx, b.cacheRemote(), p, key, ttlDays, exclude)
		})
	}
	hostPath, cleanup, err := sm.copyOutToTemp(ctx, h, path)
	if err != nil {
		return err
	}
	defer cleanup()
	return cache.Save(ctx, b.cacheRemote(), hostPath, key, ttlDays)
}

// UploadArtifact uploads the file/dir at path (host or scope-container path)
// to the master server as an artifact named name.
func (b *hostBackend) UploadArtifact(ctx context.Context, scope ScopeHandle, runID, name, path string) error {
	sm, h, ok := unwrapHostScope(scope)
	if !ok {
		return b.readWithFallback(ctx, "artifact", path, func(root, p string, exclude []string) error {
			if root != "" {
				return b.a.Client.UploadArtifactIn(ctx, runID, name, root, p, exclude)
			}
			return b.a.Client.UploadArtifactExcluding(ctx, runID, name, p, exclude)
		})
	}
	artifactPath, cleanup, err := sm.copyOutToTemp(ctx, h, path)
	if err != nil {
		return fmt.Errorf("copy from scope: %w", err)
	}
	defer cleanup()
	return b.a.Client.UploadArtifact(ctx, runID, name, artifactPath)
}

// DownloadArtifact downloads the artifact named name into destDir (host or
// scope-container path).
func (b *hostBackend) DownloadArtifact(ctx context.Context, scope ScopeHandle, runID, name, destDir string) error {
	sm, h, ok := unwrapHostScope(scope)
	if !ok {
		var written artifact.Written
		exclude := b.excludeVolumes(ctx, "artifact download", destDir)
		var derr error
		if root, ok := b.confineRootOf(destDir); ok {
			derr = b.a.Client.DownloadArtifactIn(ctx, b.runID, runID, name, absOrSelf(root), absOrSelf(destDir), exclude, &written)
		} else {
			derr = b.a.Client.DownloadArtifactWritten(ctx, b.runID, runID, name, destDir, exclude, &written)
		}
		if err := derr; err != nil {
			return err
		}
		return b.chownAgentWrite(ctx, &written)
	}
	tmp, err := os.MkdirTemp("", "ucd-scope-download-")
	if err != nil {
		return fmt.Errorf("create temp dir: %w", err)
	}
	defer os.RemoveAll(tmp)
	if err := b.a.Client.DownloadArtifact(ctx, b.runID, runID, name, tmp); err != nil {
		return err
	}
	if err := sm.copyIn(ctx, h, tmp, destDir); err != nil {
		return fmt.Errorf("copy into scope: %w", err)
	}
	return nil
}

// ResolveArtifactPath resolves p against the host workDir (non-scoped) or the
// scope container's fixed working directory (scoped), mirroring the
// pre-refactor resolveWorkspacePath/resolveScopePath pair. An absolute or
// escaping p is rejected (see ContainWithinOS/ContainWithinSlash). On an
// isolated claim, a non-scoped p inside a volume's mount path resolves to that
// volume's host directory, so the step reads what the container wrote there.
func (b *hostBackend) ResolveArtifactPath(scope ScopeHandle, p string) (string, error) {
	if !scope.IsZero() {
		return resolveScopePath(p)
	}
	resolved, err := resolveWorkspacePath(b.workDir, p)
	if err != nil {
		return "", err
	}
	vol, mapped := matchVolumeMount(b.workDir, resolved, b.volumeRefs)
	if root, ok := b.confineRoot(vol); ok {
		// Isolated claim: the job controls this tree from inside the claim pod, so
		// the path must not lead out of the workspace (or of the volume it maps
		// into) through a symlink. A native claim has no boundary to protect: the
		// job already runs as the agent user, and may deliberately link a
		// directory outside the workspace.
		confined, err := ConfineSymlinksOS(root, mapped)
		if err != nil {
			return "", err
		}
		mapped = confined
	}
	return mapped, nil
}

// absOrSelf makes p absolute against the cwd (the frame the agent's paths are
// in), leaving "" and unresolvable paths alone. The confined archivers read a
// relative path as relative to their root, so a cwd-relative workspace path
// must not reach them as is.
func absOrSelf(p string) string {
	if p == "" {
		return p
	}
	if abs, err := filepath.Abs(p); err == nil {
		return abs
	}
	return p
}

// confineRoot reports the directory an isolated claim's artifact or cache path
// is confined to: the volume it maps into, else the workspace. vol is the
// matching volume mount (nil for none). ok is false for a native claim.
func (b *hostBackend) confineRoot(vol *volumeMountRef) (string, bool) {
	if b.pod == nil {
		return "", false
	}
	if vol != nil {
		return vol.HostPath, true
	}
	return b.workDir, true
}

// confineRootOf is confineRoot for an already-resolved host path: the volume
// host directory it lies in (the deepest), else the workspace.
func (b *hostBackend) confineRootOf(p string) (string, bool) {
	if b.pod == nil {
		return "", false
	}
	var best *volumeMountRef
	for i := range b.volumeRefs {
		r := &b.volumeRefs[i]
		if rel, err := filepath.Rel(r.HostPath, p); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			if best == nil || len(r.HostPath) > len(best.HostPath) {
				best = r
			}
		}
	}
	return b.confineRoot(best)
}

// mountedVolumes lists the claim's volumes mounted inside the workspace, each at
// the place the job put it: Location is the mount point in workspace coordinates.
// This is the frame an archive is judged in and the run log speaks in, so that
// an archive of "." reads "excludes dir" and "excludes dir/inner" however the
// bytes of the inner volume are laid out on this host.
func (b *hostBackend) mountedVolumes() []MountedVolume {
	vols := make([]MountedVolume, 0, len(b.volumeRefs))
	for _, r := range b.volumeRefs {
		vols = append(vols, MountedVolume{Volume: r.Volume, MountPath: r.MountPath, Location: filepath.Join(b.workDir, filepath.FromSlash(r.Rel))})
	}
	return vols
}

// physicalLocation is where v's mount point actually is on this host. A mount
// point inside another volume's mount is in that volume's directory, not in the
// workspace, so an archiver walking that volume is told to skip it there. It is
// resolved through every OTHER mount, never v's own (which would map the mount
// point to its own volume).
func (b *hostBackend) physicalLocation(v MountedVolume) string {
	others := make([]volumeMountRef, 0, len(b.volumeRefs))
	for _, r := range b.volumeRefs {
		if filepath.Join(b.workDir, filepath.FromSlash(r.Rel)) != v.Location {
			others = append(others, r)
		}
	}
	return resolveInVolumeMount(b.workDir, v.Location, others)
}

// shownPath is resolved, an artifact or cache path as ResolveArtifactPath
// returned it, written as the job would: relative to the workspace, with a path
// inside a volume given under its mount path.
func (b *hostBackend) shownPath(resolved string) string {
	for _, r := range b.volumeRefs {
		if rel, err := filepath.Rel(r.HostPath, resolved); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return path.Clean(path.Join(r.Rel, filepath.ToSlash(rel)))
		}
	}
	if rel, err := filepath.Rel(b.workDir, resolved); err == nil {
		return path.Clean(filepath.ToSlash(rel))
	}
	return filepath.ToSlash(resolved)
}

// excludeVolumes returns what an archive of resolved must leave out: the mount
// point of every volume strictly below it. It announces each in the run log, so
// that a smaller-than-expected archive is explained rather than puzzling.
//
// "Below" is judged, and announced, in the job's own coordinates: the path as
// the job wrote it (shownPath) against the mount points where the job put them.
// Only the returned exclusions are physical (physicalLocation), because that is
// where the archiver will meet them.
func (b *hostBackend) excludeVolumes(ctx context.Context, kind, resolved string) []string {
	shown := b.shownPath(resolved)
	logical := filepath.Join(b.workDir, filepath.FromSlash(shown))
	below := VolumesBelow(logical, b.mountedVolumes())
	exclude := make([]string, 0, len(below))
	for _, v := range below {
		b.a.warnRun(ctx, b.runID, VolumeExclusionNotice(kind, shown, v))
		exclude = append(exclude, b.physicalLocation(v))
	}
	return exclude
}

// ResolveCachePath is identical to ResolveArtifactPath: a non-scoped cache
// path resolves against the claim workspace in every mode (native included).
// The pre-fix native branch left it unresolved, which tarred the agent
// process CWD instead of the workspace (G1).
func (b *hostBackend) ResolveCachePath(scope ScopeHandle, p string) (string, error) {
	return b.ResolveArtifactPath(scope, p)
}

// HostWorkspaceRoot is the host directory of the non-scoped job workspace, for
// agent-side template functions (hashFile). A scoped step has no host workspace.
func (b *hostBackend) HostWorkspaceRoot(scope ScopeHandle) string {
	if !scope.IsZero() {
		return ""
	}
	return b.workDir
}

// WorkspacePath reports the cwd workspace root a step sees on this backend,
// for UNIFIED_WORKSPACE: the scope container's fixed working directory when
// scope is non-zero (regardless of native/isolated), else the in-container
// bind-mount path for an isolated claim (b.pod != nil) or the host working
// directory for a native claim (also the step cwd — see RunDefault).
func (b *hostBackend) WorkspacePath(scope ScopeHandle) string {
	if !scope.IsZero() {
		return scopeWorkDir
	}
	if b.pod != nil {
		return b.mountPath // isolated: the in-container bind-mount path
	}
	return b.workDir // native: the host working directory (also the step cwd)
}

// VolumePaths reports where each mounted volume is for a step in this scope,
// for UNIFIED_VOLUME_<ALIAS>. A scoped step runs in its own scope container,
// which mounts no volume, so it gets none. The map is the one mountVolumes
// (native) or isolatedVolumeMounts (isolated) produced; it is read-only after
// the backend is constructed.
func (b *hostBackend) VolumePaths(scope ScopeHandle) map[string]string {
	if !scope.IsZero() {
		return nil
	}
	return b.volumePaths
}

// DefaultAgentOS reports "linux" for an isolated claim (its default steps exec
// inside the Linux claim pod, mirroring the k8s agent) and the host process's
// own OS for a native claim (its default steps run directly on the host).
func (b *hostBackend) DefaultAgentOS() string {
	if b.pod != nil {
		return "linux"
	}
	return runtime.GOOS
}

// RunPostHook runs a step's post: script after the step succeeds. A scoped step
// runs its post inside the same scope container. For an isolated claim every
// other post runs in the claim pod — into the step's named container
// (container != "") or the primary "job" container (container == ""), matching
// k8s where every default exec targets the primary; the container is still
// alive (the pod is torn down only at claim end). For a native claim a
// non-scoped post runs on the host workspace. stdout/stderr are the owning
// step's shipping writers (see ExecBackend.RunPostHook's doc comment) — every
// path below feeds the script's real output into them instead of discarding
// it.
func (b *hostBackend) RunPostHook(ctx context.Context, scope ScopeHandle, container, script string, shell []string, env []string, stdout, stderr io.Writer) error {
	if sm, h, ok := unwrapHostScope(scope); ok {
		_, err := sm.exec(ctx, h, script, shell, env, stdout, stderr)
		return err
	}
	if b.pod != nil {
		_, err := b.podExec(ctx, container, script, shell, env, stdout, stderr)
		return err
	}
	if len(shell) > 0 {
		_, err := runStepWithShellFn(ctx, shell, script, stdout, stderr, env, b.a.ExposeEnv, b.workDir)
		return err
	}
	_, err := runStepFn(ctx, script, stdout, stderr, env, b.a.ExposeEnv, b.workDir)
	return err
}

// SetMasker installs the secret masker used by subsequently-created log
// writers (see StepLogWriters).
func (b *hostBackend) SetMasker(m *secrets.Masker) {
	b.masker = m
	if b.pod != nil {
		b.sidecarPump = newSidecarLogPump(b.pod.rt, b.a.Client, b.a.ID, b.runID, b.masker, b.pod.SidecarHandles(), b.claimSince)
		b.sidecarPump.Start(context.Background())
	}
}

// StepLogWriters returns LogPushers for stdout/stderr, auto-flushing every
// logPusherAutoFlushEvery until finish is called. finish stops the auto-flush
// goroutine and does a final Flush of both streams.
func (b *hostBackend) StepLogWriters(ctx context.Context, stepIndex int) (stdout, stderr io.Writer, finish func(ctx context.Context)) {
	stderrPusher := NewLogPusher(b.a.Client, b.a.ID, b.runID, stepIndex, "stderr")
	stderrPusher.SetMasker(b.masker)
	stdoutPusher := NewLogPusher(b.a.Client, b.a.ID, b.runID, stepIndex, "stdout")
	stdoutPusher.SetMasker(b.masker)
	flushCtx, stopAutoFlush := context.WithCancel(ctx)
	stderrPusher.StartAutoFlush(flushCtx, logPusherAutoFlushEvery)
	stdoutPusher.StartAutoFlush(flushCtx, logPusherAutoFlushEvery)

	finish = func(finishCtx context.Context) {
		stopAutoFlush()
		stderrPusher.Flush(finishCtx)
		stdoutPusher.Flush(finishCtx)
	}
	return stdoutPusher, stderrPusher, finish
}

// ConcurrencyMode reports how the host agent runs parallel-group / matrix
// members: concurrently, as goroutines (its historical behavior).
func (b *hostBackend) ConcurrencyMode() ConcurrencyMode {
	return Concurrent
}

var _ ExecBackend = (*hostBackend)(nil)

// containerPathOf maps a host path inside the claim (the workspace, or a
// volume mounted below it) to the path the claim pod's containers, pause
// included, see it at. It inverts resolveInVolumeMount, which turns a mount
// path into the volume's host directory: the deepest volume wins, then the
// workspace. false for a native claim or a path outside both.
func (b *hostBackend) containerPathOf(hostPath string) (string, bool) {
	if b.pod == nil {
		return "", false
	}
	inside := func(base, p string) (string, bool) {
		rel, err := filepath.Rel(base, p)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return "", false
		}
		return path.Clean(filepath.ToSlash(rel)), true
	}
	var best *volumeMountRef
	for i := range b.volumeRefs {
		r := &b.volumeRefs[i]
		if _, ok := inside(r.HostPath, hostPath); ok && (best == nil || len(r.HostPath) > len(best.HostPath)) {
			best = r
		}
	}
	if best != nil {
		rel, _ := inside(best.HostPath, hostPath)
		return path.Join(b.mountPath, best.Rel, rel), true
	}
	if rel, ok := inside(b.workDir, hostPath); ok {
		return path.Join(b.mountPath, rel), true
	}
	return "", false
}

// chownAgentWrite re-owns what an extraction just wrote (artifact download,
// cache restore) as the unified-artifact sidecar would have on Kubernetes
// (design 6.4). Only the entries the extraction wrote are touched: the
// sidecar never changes ownership of what was already at the destination, and
// the destination directory (the workspace root for ".") is full of the job's
// own files. A no-op for a native claim and for a claim whose pod sets no
// identity field.
func (b *hostBackend) chownAgentWrite(ctx context.Context, w *artifact.Written) error {
	if b.pod == nil {
		return nil
	}
	var cps []string
	for _, hp := range w.Roots() {
		if cp, ok := b.containerPathOf(hp); ok {
			cps = append(cps, cp)
		}
	}
	if len(cps) == 0 {
		return nil
	}
	return b.pod.ChownAsAgentWrite(ctx, cps)
}

// readWithFallback runs op, an archiver reading the host path resolved, and
// when the agent's own user may not read it (files a container wrote as another
// UID) retries once on a copy taken from the root pause container. It is the
// read-side twin of wipeDir's cleanup-container fallback.
//
// Volume exclusions are computed once, on the host paths, and mapped into the
// copy through container coordinates. The pause container sees every volume
// bind-mounted under the workspace, so a copy of a directory that holds a
// volume is taken child by child and never asks for the volume (copyAround);
// when the agent cannot list such a directory the fallback is refused. The
// copy is staged under the workspace base, not the OS temp directory. The copy
// can be MORE than the pod-level user could read on Kubernetes, which the docs
// state (design Q7).
func (b *hostBackend) readWithFallback(ctx context.Context, kind, resolved string, op func(root, path string, exclude []string) error) error {
	exclude := b.excludeVolumes(ctx, kind, resolved)
	root, _ := b.confineRootOf(resolved) // "" for a native claim: not confined
	root, resolved = absOrSelf(root), absOrSelf(resolved)
	err := op(root, resolved, exclude)
	if err == nil || !errors.Is(err, fs.ErrPermission) || b.pod == nil {
		return err
	}
	src, ok := b.containerPathOf(resolved)
	if !ok {
		return err
	}
	// Keep the source's base name: a single-file upload names its archive entry
	// after it, so a generic name here would change what the artifact contains.
	base := path.Base(src)
	if base == "/" || base == "." {
		// A copy named "/" or "." would be the staging directory itself.
		return fmt.Errorf("%w (root copy: refusing to copy %q into a staging directory)", err, src)
	}
	var skip []string // container paths below src that the copy must not contain
	for _, e := range exclude {
		if ce, ok := b.containerPathOf(e); ok && strings.HasPrefix(ce, src+"/") {
			skip = append(skip, ce)
		}
	}
	slog.Warn("read failed on permissions; retrying from a root copy taken in the claim pod", "path", resolved, "error", err)
	stage, terr := b.stagingDir()
	if terr != nil {
		return fmt.Errorf("%w (root copy: %v)", err, terr)
	}
	defer func() {
		if werr := wipeDir(context.WithoutCancel(ctx), stage, false, b.a.containerRuntime, b.a.ToolsDir); werr != nil {
			slog.Warn("could not remove the root copy staging directory; the next agent start removes it", "dir", stage, "error", werr)
		}
	}()
	dst := filepath.Join(stage, base)
	if len(skip) == 0 {
		if cerr := b.pod.CopyOutFromPause(ctx, src, dst); cerr != nil {
			return fmt.Errorf("%w (root copy: %v)", err, cerr)
		}
	} else if cerr := b.copyAround(ctx, resolved, src, dst, skip); cerr != nil {
		return fmt.Errorf("%w (root copy: %v)", err, cerr)
	}
	var copyExclude []string
	for _, ce := range skip {
		rel := strings.TrimPrefix(ce, src+"/")
		copyExclude = append(copyExclude, filepath.Join(dst, filepath.FromSlash(rel)))
	}
	// The copy is job-controlled until it lands here: docker cp copies a symlink
	// source as a link, so a job that swaps the directory for a link between the
	// failed read and the copy would make the host archive whatever it points at.
	// Refuse a link as the top-level entry, and confine the read to the staging
	// directory so no link below it is followed out either.
	if fi, lerr := os.Lstat(dst); lerr != nil {
		return fmt.Errorf("%w (root copy: %v)", err, lerr)
	} else if fi.Mode()&fs.ModeSymlink != 0 {
		return fmt.Errorf("%w (root copy: refusing %q, which is a symbolic link)", err, src)
	}
	return op(absOrSelf(stage), absOrSelf(dst), copyExclude)
}

// stagingDir makes a private scratch directory under the workspace base. The
// name is dot-prefixed, so workspace GC and job paths never touch it, and
// reapStagingDirs removes one an agent crash left behind.
func (b *hostBackend) stagingDir() (string, error) {
	wsBase, err := ResolveWorkspaceDir(b.a.WorkspaceDir)
	if err != nil {
		return "", err
	}
	return os.MkdirTemp(wsBase, rootCopyPrefix)
}

// copyAround copies the container directory srcC (host path hostDir) to dst
// without any of the container paths in skip, which are volumes mounted below
// it: it lists hostDir, copies each child the skip list does not mention, and
// descends into a child that holds one.
func (b *hostBackend) copyAround(ctx context.Context, hostDir, srcC, dst string, skip []string) error {
	entries, err := os.ReadDir(hostDir)
	if err != nil {
		return fmt.Errorf("cannot list %s to copy around the mounted volume(s) below it, and copying the volume(s) too is not allowed: %w", hostDir, err)
	}
	if err := os.MkdirAll(dst, 0o700); err != nil {
		return err
	}
	for _, e := range entries {
		child := path.Join(srcC, e.Name())
		var below []string
		skipped := false
		for _, s := range skip {
			switch {
			case s == child:
				skipped = true
			case strings.HasPrefix(s, child+"/"):
				below = append(below, s)
			}
		}
		switch {
		case skipped:
		case len(below) > 0:
			if err := b.copyAround(ctx, filepath.Join(hostDir, e.Name()), child, filepath.Join(dst, e.Name()), below); err != nil {
				return err
			}
		default:
			if err := b.pod.CopyOutFromPause(ctx, child, filepath.Join(dst, e.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}
