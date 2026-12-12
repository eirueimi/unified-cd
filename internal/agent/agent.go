package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/eirueimi/unified-cd/internal/api"
	"github.com/eirueimi/unified-cd/internal/config"
	"github.com/eirueimi/unified-cd/internal/dsl"
	"github.com/eirueimi/unified-cd/internal/objectstore"
	crt "github.com/eirueimi/unified-cd/internal/runtime"
	"github.com/eirueimi/unified-cd/internal/shim/embedded"
)

// ApprovalPollInterval is how often WaitForApproval polls the controller for a
// human decision. It is an exported var (not a const) so tests — in this
// package and in the k8s agent, which used to own its own unexported
// approvalPollInterval before this loop was shared — can shorten it.
var ApprovalPollInterval = 3 * time.Second

// heartbeatInterval is the interval Run uses when starting the liveness
// heartbeat. It is a var (not a const) so tests can shorten it; production code
// leaves it at DefaultHeartbeatInterval.
var heartbeatInterval = DefaultHeartbeatInterval

// postHookEntry is a post-processing entry executed after a step completes.
// scope carries the owning step's scope handle, if any, so the post script
// runs inside the same isolated environment the step body ran in rather than
// on the host workspace. The scope container is still alive when hookStack is
// drained (see RunClaim's drainHooks in orchestrator.go: both drains — the
// one after the main DAG and the one after `finally` — run before the
// deferred backend.CloseScopes). container carries the step's RunsIn.Container (empty
// for a plain/scoped/image step) so a runsIn.container step's post hook is
// routed into the same named container the step body ran in, mirroring
// pre-refactor k8s routing; the host backend ignores it (a runsIn.container
// step errors on host, so its hook never queues there). stepIndex carries the
// owning step's ClaimStep.Index, so the hookStack drain can open log writers
// (ExecBackend.StepLogWriters) attributed to that step: a post hook's
// stdout/stderr is shipped as more output appended to the OWNING step's log,
// not a separate pseudo-step, since post: is documented as cleanup for that
// step rather than an independent unit of work. shell is the hook's
// effective interpreter argv, resolved once when the entry is appended (see
// makeStepRunner in orchestrator.go): post.Shell if the post: hook declared
// its own, else the owning step's effective ClaimStep.Shell — nil/empty
// means "apply the shim default" at exec time, same as every step.
// deferredHook is one entry on RunClaim's cache-save queue: the work itself,
// plus a short human label naming what it would save.
//
// The label exists so a drain truncated by its finallyTimeout budget can say
// WHICH save was cut off and which never started, rather than only that some
// save in the phase was. It is the answer to the only question the truncation
// record is there to answer — a job with three `cache:` steps otherwise leaves
// the operator unable to tell which cache is now stale. `post:` hooks carry
// the same information already, on postHookEntry.stepName/stepIndex.
//
// It is written to the RUN's log, so it must be safe to put there: it names
// the owning step and its expanded cache key, and the key is passed through
// the claim's masker before it ships (see recordPhaseTruncated). A cache key
// that holds a secret value is refused before it gets here (cacheRestore);
// the masking is defence in depth for a form the masker only matches here.
type deferredHook struct {
	label string
	fn    func(context.Context)
	// regSeq is the registration sequence number (journaled when the run is
	// durable): drains run saves in ascending order, so a replaying agent
	// repeats the order of the original.
	regSeq int64
}

type postHookEntry struct {
	stepName  string
	post      api.PostStep
	scope     ScopeHandle
	container string
	stepIndex int
	shell     []string
	// regSeq is the registration sequence number: post hooks drain in
	// descending order (last registered, first run).
	regSeq int64
}

// Agent represents an agent that communicates with the master server to execute jobs.
type Agent struct {
	ID            string
	Labels        []string // agent labels used for ClaimNextRun filtering
	ExposeEnv     []string
	Client        *Client
	// cacheStoreOverride is a test seam: when set, caches go straight to this
	// store instead of through the controller's presign endpoint.
	cacheStoreOverride objectstore.ObjectStore
	MaxConcurrent int
	// MaxDetachedConcurrent caps detached-run claims in a pool separate from
	// MaxConcurrent. 0/unset defaults to 16; a negative value disables the pool.
	// Used by Run (see the detached claim pool). Wired from --max-detached-concurrent.
	MaxDetachedConcurrent int
	WorkspaceDir          string
	// CleanWorkspace is the agent-wide --clean-workspace flag. It no longer
	// has any effect (see runLoop): ordinary workspaces are always cleaned and
	// a volume is only wiped by a job's own cleanWorkspace. Kept for config
	// compatibility.
	CleanWorkspace bool
	DrainTimeout   time.Duration

	// MinFreeDisk is the minimum free space required on the workspace
	// filesystem for this agent to keep claiming runs (a percentage or an
	// absolute size). Off or unset disables the check. Host-only: k8s agents
	// use pod volumes instead.
	MinFreeDisk config.DiskThreshold

	// WorkspaceRetentionDays is the age (in days) after which an inactive
	// per-job workspace directory (working<slot>/<job>) becomes eligible
	// for removal by the opt-in workspace GC (see workspace_gc.go). Zero
	// (the default) disables the GC. A workspace is emptied before and after
	// every run, so this only reclaims what an agent crash left behind; it is
	// an explicit opt-in. Host-only.
	WorkspaceRetentionDays int

	// Volumes owns the agent's named volumes: the set of AgentVolumes the
	// controller delivers in each heartbeat answer (see onHeartbeat).
	// cmd/unified-cd-agent builds it with NewVolumeManager before Run. Nil
	// means the agent offers none and ignores delivered sets.
	// Host-only: the k8s agent provisions PVCs instead.
	Volumes *VolumeManager

	// volumeStatus is what the last Apply reported, sent on the next beat.
	// volumesKnown becomes true after the first Apply: from then on the claim
	// says its (possibly empty) volume list is authoritative. volumeRevision
	// is the last delivered set's revision, for the "changed" log line.
	volumeMu       sync.Mutex
	volumeStatus   []api.AgentVolumeStatus
	volumesKnown   bool
	volumeRevision string

	// diskStatsFn reports available and total bytes for the filesystem
	// containing the given path. Defaults to diskStats (the platform-specific
	// syscall implementation); overridable so tests can inject a fake without
	// touching the real filesystem.
	diskStatsFn func(string) (uint64, uint64, error)

	// blockedSlots counts the claim slots currently declining to claim because
	// free space is below MinFreeDisk (see runLoop). The heartbeat goroutine
	// reads it while the slots write it, hence the atomic. It is a count, not a
	// flag, so slots that disagree (one checked just before space was freed,
	// another just after) cannot overwrite each other.
	blockedSlots atomic.Int32

	// sampler is the background filesystem sampler Run starts; the claim loops
	// read named-volume headroom from it, never by statfs (rulings #8). It is
	// set before any claim loop starts and nil outside Run, in which case no
	// volume is gated.
	sampler *storageSampler
	// volGate de-duplicates the volume gate's log lines across claim slots.
	volGate volumeGate
	// wsGate de-duplicates the workspace gate's log lines across claim slots
	// (normal and detached): the gate state is agent-wide.
	wsGate workspaceGate

	// DisableNative turns off host-process (native) execution: the agent does not
	// advertise the native capability and fails any native step that still
	// reaches it. Default false (native allowed).
	DisableNative bool

	// NoNativeShell records that no native step shell (git bash on Windows,
	// bash elsewhere) was found at startup. The agent then behaves as if
	// DisableNative were set (no native capability) but keeps running for
	// isolated jobs. cmd/unified-cd-agent sets it from NativeShellPath().
	NoNativeShell bool

	// RuntimePref selects the container runtime for runsIn.image steps
	// (docker|podman|nerdctl|wslc|container); empty = auto-detect.
	RuntimePref string

	// PauseImage / RunnerImage back isolated claims' pods: PauseImage holds
	// the claim netns; RunnerImage is the injected "job" primary when the
	// podTemplate defines none (host twin of the k8s fallback image).
	PauseImage  string
	RunnerImage string

	// PodPullTimeout bounds the claim pod's image-pull step and
	// PodStartTimeout bounds creating/starting its containers after the pull.
	// Values <= 0 use defaultPodPullTimeout / defaultPodStartTimeout.
	PodPullTimeout  time.Duration
	PodStartTimeout time.Duration

	// PoolIdleTimeout is how long an idle pooled claim pod (podTemplate.reuse:
	// true) is kept before it is removed; 0 never evicts by age. PoolMaxIdle
	// caps the idle pods the agent holds (the oldest is removed first); 0
	// disables pooling, so every claim pod is removed when its run ends.
	// cmd/unified-cd-agent defaults them to 30m and 4.
	PoolIdleTimeout time.Duration
	PoolMaxIdle     int
	// hostPool holds the idle pooled pods; created by Run (nil outside it, in
	// which case nothing is pooled).
	hostPool *hostPodPool

	// ToolsDir is the host directory holding the embedded ucd-sh shim
	// (written by InstallShim, INSIDE the workspace base — see that func's
	// doc comment for why it must not be a sibling of the workspace dir),
	// bind-mounted read-only at /.ucd into every container this agent
	// creates (claim-pod containers, uses-scope containers, the
	// workspace-cleanup container). cmd/unified-cd-agent sets this by calling
	// InstallShim before Run — NOT called from Run
	// itself, so tests that drive Run()/executeRun() directly without a
	// container runtime (native-only claims) are unaffected by whether the
	// committed internal/shim/embedded/ucd-sh-<arch> bytes, generated by `go
	// generate`, populated internal/shim/embedded. Empty means "no shim
	// mount" (see claim_pod.go's ucdToolsMount) — a real deployed agent
	// always has this set.
	ToolsDir string

	resolvedRuntime crt.ContainerRuntime
	runtimeErr      error
	runtimeOnce     sync.Once

	// probeRes is the result of the startup securityContext probe, computed
	// once by securityContextProbe.
	probeRes  probeResult
	probeOnce sync.Once
}

// statfs returns the function that measures a filesystem: diskStatsFn, or the
// platform diskStats when none was injected.
func (a *Agent) statfs() func(string) (uint64, uint64, error) {
	if a.diskStatsFn != nil {
		return a.diskStatsFn
	}
	return diskStats
}

// buildHeartbeat makes the per-beat request: the common providers plus the
// status the last Apply reported.
func (a *Agent) buildHeartbeat(activeRunIDs func() []string, storage func() *api.AgentStorage) func() *api.HeartbeatRequest {
	base := BuildHeartbeat(activeRunIDs, nil, storage)
	return func() *api.HeartbeatRequest {
		req := base()
		if req == nil {
			return nil
		}
		a.volumeMu.Lock()
		req.VolumeStatus = append([]api.AgentVolumeStatus(nil), a.volumeStatus...)
		a.volumeMu.Unlock()
		return req
	}
}

// onHeartbeat applies the AgentVolumes a heartbeat answer delivered. It is
// called only with a successfully decoded answer (StartHeartbeat guarantees
// that): Apply with an empty set reclaims every Delete volume, so it must never
// run on an error, an empty 204, or before the first answer.
func (a *Agent) onHeartbeat(resp *api.HeartbeatResponse) {
	if resp == nil || a.Volumes == nil {
		return
	}
	statuses := a.Volumes.Apply(resp.Volumes)
	a.volumeMu.Lock()
	changed := resp.Revision != a.volumeRevision
	a.volumeRevision = resp.Revision
	a.volumeStatus = statuses
	a.volumesKnown = true
	a.volumeMu.Unlock()
	if changed {
		slog.Info("volume set changed", "revision", resp.Revision, "volumes", len(resp.Volumes))
	}
}

// claimRequest says what this agent is holding (BusyVolumes) and offers
// (Volumes). VolumesKnown stays false until the first heartbeat answer was
// applied, so a claim sent before then (or while the controller is down after a
// restart) cannot wipe the volume list the controller stored for this agent.
func (a *Agent) claimRequest() api.ClaimRequest {
	busy := a.Volumes.Busy()
	if a.sampler != nil {
		gated := a.volGate.names(a.Volumes, a.sampler, a.MinFreeDisk)
		// Hand the same list to the volume manager, so an entry that
		// lists a gated and a healthy volume is assigned the healthy one.
		a.Volumes.SetGated(gated)
		busy = withGated(busy, gated)
	}
	return api.ClaimRequest{
		BusyVolumes:  busy,
		Volumes:      a.Volumes.Names(),
		VolumesKnown: a.isVolumesKnown(),
		Capabilities: a.capabilities(),
	}
}

func (a *Agent) isVolumesKnown() bool {
	a.volumeMu.Lock()
	defer a.volumeMu.Unlock()
	return a.volumesKnown
}

// storagePaths lists every filesystem the heartbeat reports on: the workspace
// and each live volume's directory (retiring ones too: runs still use them).
func (a *Agent) storagePaths(wsBase string) []string {
	return append([]string{wsBase}, a.Volumes.Paths()...)
}

// storageReading assembles one heartbeat's storage reading from what sampler
// last published; it measures nothing itself (see storageSampler for why the
// heartbeat must never call statfs). agentName becomes the agent_name metric
// label; Run passes the hostname, the closest thing a host agent has to a name.
//
// A host agent always reports MinFreeDiskBytes and ClaimBlockedByDisk, even
// when MinFreeDisk is unset: nil would mean "this agent has no such setting"
// (a Kubernetes agent), and an unset threshold is the disabled case, which an
// operator needs to see as a 0, not as nothing.
//
// A filesystem the sampler has no fresh measurement of (it failed, never
// answered, or its last answer is stale) is omitted rather than reported as
// zeros or as an old number: either reads as headroom the agent does not
// know it has, and a false reassurance is worse than a missing series. The
// filesystems that did measure are still reported.
func (a *Agent) storageReading(sampler *storageSampler, wsBase, agentName string) *api.AgentStorage {
	wsFree, wsTotal, _, wsOK := sampler.read(wsBase) // one read: threshold and total share a sample
	blocked := a.blockedSlots.Load() > 0
	out := &api.AgentStorage{
		AgentName:          agentName,
		ClaimBlockedByDisk: &blocked,
	}
	// nil when a percentage cannot be resolved yet (no workspace sample): 0
	// would read as "disabled" (design D8).
	if t := a.MinFreeDisk; wsOK || t.Off || t.Bytes != 0 || t.Percent <= 0 {
		minFree := t.Resolve(wsTotal)
		out.MinFreeDiskBytes = &minFree
	}
	if wsOK {
		out.Workspace = &api.FilesystemStats{FreeBytes: wsFree, TotalBytes: wsTotal}
	}
	gated, _ := gatedVolumes(a.Volumes, sampler, a.MinFreeDisk)
	for _, name := range a.Volumes.Names() {
		free, total, at, ok := sampler.read(a.Volumes.PathOf(name))
		if !ok {
			continue
		}
		if out.Volumes == nil {
			out.Volumes = make(map[string]api.VolumeStats)
		}
		out.Volumes[name] = api.VolumeStats{
			FilesystemStats: api.FilesystemStats{FreeBytes: free, TotalBytes: total},
			MeasuredAt:      at.UTC(),
			ClaimBlocked:    slices.Contains(gated, name),
		}
	}
	return out
}

// detectRuntime is the container-runtime auto-detection used by
// containerRuntime. It is a package-level variable only as a test seam: unit
// tests replace it so they never probe or invoke a real host runtime binary.
var detectRuntime = crt.Detect

// containerRuntime resolves (once) the container runtime for runsIn.image
// steps, honoring RuntimePref. A missing runtime is a hard error surfaced to
// the step (no silent host fallback).
func (a *Agent) containerRuntime() (crt.ContainerRuntime, error) {
	a.runtimeOnce.Do(func() {
		a.resolvedRuntime, a.runtimeErr = detectRuntime(a.RuntimePref)
	})
	return a.resolvedRuntime, a.runtimeErr
}

// nativeDisabledMsg is the run failure for a native job that reaches an agent
// started with native execution disabled.
const nativeDisabledMsg = "native execution is disabled on this agent (disableNative / --disable-native); route the job to an agent that allows native execution, or remove native: true so it runs isolated"

// nativeNoShellMsg is the run failure for a native job that reaches an agent
// that found no native shell at startup.
const nativeNoShellMsg = "native execution is unavailable on this agent: no native shell (bash) was found at startup; route the job to an agent that has one, or remove native: true so it runs isolated"

// nativeOff reports whether this agent refuses native steps, either because the
// operator disabled them or because no native shell was found.
func (a *Agent) nativeOff() bool { return a.DisableNative || a.NoNativeShell }

// nativeRefusal is the run failure message for a refused native claim.
func (a *Agent) nativeRefusal() string {
	if a.DisableNative {
		return nativeDisabledMsg
	}
	return nativeNoShellMsg
}

// agentCapabilities reports what this standard agent can execute: always
// native (host process; Agent.capabilities drops it under DisableNative), plus container when a container runtime is present,
// plus securitycontext when the startup probe showed that runtime honours a
// claim's securityContext (secCtx; meaningless without a runtime), plus
// podtemplate (named PodTemplate resources) and hostcompat (drops the
// Kubernetes-only scheduling and sizing settings of a podTemplate.hostCompatible
// pod) whenever a runtime is present.
func agentCapabilities(runtimeAvailable, secCtx bool) []string {
	caps := []string{dsl.CapNative}
	if runtimeAvailable {
		caps = append(caps, dsl.CapContainer)
		if secCtx {
			caps = append(caps, dsl.CapSecurityContext)
		}
		// The claim carries the controller's snapshot of a named PodTemplate and
		// the agent builds the pod from it, wherever a container runtime exists.
		caps = append(caps, dsl.CapPodTemplate, dsl.CapHostCompat)
	}
	return caps
}

// capabilities is the set this agent advertises, at registration and on every
// claim poll. The container runtime is resolved once (containerRuntime caches
// it), so the two always agree and the claim poll costs nothing.
func (a *Agent) capabilities() []string {
	_, rtErr := a.containerRuntime()
	if rtErr != nil {
		return a.filterNative(agentCapabilities(false, false))
	}
	return a.filterNative(agentCapabilities(true, a.securityContextProbe().OK))
}

// filterNative drops the native capability when native execution is off
// (DisableNative, or no native shell found), so the controller never routes a
// native job to this agent.
func (a *Agent) filterNative(caps []string) []string {
	if !a.nativeOff() {
		return caps
	}
	out := make([]string, 0, len(caps))
	for _, c := range caps {
		if c != dsl.CapNative {
			out = append(out, c)
		}
	}
	return out
}

// Capabilities returns the capability set this agent advertises. The result is
// cached by the first call (runtime detection and the securityContext probe
// each run once), so a caller that needs the set before Run, such as cloud
// enrollment, sees the same list that Run registers. ToolsDir, PauseImage,
// WorkspaceDir and RuntimePref must be set first.
func (a *Agent) Capabilities() []string {
	return a.capabilities()
}

// logRegistration records what the agent registered as. Without it a host whose
// container runtime was not found (docker not on PATH, or started after the
// agent) silently registers as native-only: isolated jobs route elsewhere or
// stay Queued, and nothing in this host's log says why. Detection runs once per
// process, so the warning also says a restart is needed to pick the runtime up.
func logRegistration(id string, caps []string, rtErr error, probe probeResult) {
	if rtErr != nil {
		slog.Warn("no container runtime: this agent will not run isolated (container) jobs; restart the agent once a runtime is available",
			"agentId", id, "error", rtErr)
	} else if !probe.OK {
		slog.Warn(fmt.Sprintf("container runtime cannot honour securityContext (%s); jobs that set securityContext will not be routed to this agent", probe.Reason),
			"agentId", id)
	}
	slog.Info("agent registered", "agentId", id, "capabilities", caps)
}

// New creates a new agent with the given ID and client.
func New(id string, client *Client) *Agent {
	return &Agent{ID: id, Client: client, diskStatsFn: diskStats}
}

// NewWithLabels creates a new agent with the given labels.
func NewWithLabels(id string, labels []string, client *Client) *Agent {
	return &Agent{ID: id, Labels: labels, Client: client, diskStatsFn: diskStats}
}

// collectEnv collects and returns PATH/PWD/HOME/HOSTNAME and any variables listed in exposeEnv.
func collectEnv(exposeEnv []string) map[string]string {
	keys := append([]string{"PATH", "PWD", "HOME", "HOSTNAME"}, exposeEnv...)
	env := make(map[string]string, len(keys))
	for _, k := range keys {
		if v, ok := os.LookupEnv(k); ok {
			env[k] = v
		}
	}
	return env
}

// Run executes the agent's main loop.
// After registering with the master server, it continuously claims and executes Runs using N goroutines.
// When ctx (claimCtx) is cancelled, new claims are stopped (cordon) and the agent waits for in-flight Runs to complete before exiting (drain).
func (a *Agent) Run(ctx context.Context) error {
	host, _ := os.Hostname()
	// Run the securityContext probe now, bound to ctx, so a SIGTERM during it
	// is honoured; capabilities() below then reads the cached result.
	if _, rtErr := a.containerRuntime(); rtErr == nil {
		a.securityContextProbeCtx(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	caps := a.capabilities()
	if len(caps) == 0 {
		// An empty set would be omitted from the registration and the controller
		// would then treat the agent as a legacy host agent (native + container),
		// defeating DisableNative. Refuse to start instead.
		if a.NoNativeShell && !a.DisableNative {
			return errors.New("no native shell (bash) and no container runtime are available: the agent would have no capabilities; " + nativeShellHint() + ", or install a container runtime")
		}
		return errors.New("native execution is disabled (disableNative) and no container runtime is available: the agent would have no capabilities; install a container runtime or allow native execution")
	}
	if a.NoNativeShell && !a.DisableNative {
		slog.Warn("no native shell: this agent will not run native (host process) jobs; "+nativeShellHint()+" and restart the agent to enable them",
			"agentId", a.ID)
	}
	req := api.AgentRegisterRequest{
		AgentID:      a.ID,
		Hostname:     host,
		OS:           runtime.GOOS,
		Labels:       a.Labels,
		Version:      Version,
		Env:          collectEnv(a.ExposeEnv),
		Capabilities: caps,
		// No volumes and VolumesKnown false: the controller has not told this
		// agent its set yet; the first heartbeat follows immediately.
	}
	var registerErr error
	retryUntilSuccess(ctx, func(ctx context.Context) error {
		registerErr = a.Client.Register(ctx, req)
		return registerErr
	})
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if registerErr != nil {
		return registerErr
	}
	_, rtErr := a.containerRuntime()
	logRegistration(a.ID, req.Capabilities, rtErr, a.securityContextProbe())

	// Fail runs a previous process incarnation left behind BEFORE claiming
	// anything. A restarted agent re-registers under the same ID and resumes
	// heartbeating immediately, so the stuck-run reaper never sees those runs
	// as orphaned — without this they stay Running forever. Retried until it
	// succeeds: starting to claim with unreconciled orphans would leave the
	// hole open.
	retryUntilSuccess(ctx, func(ctx context.Context) error {
		count, err := a.Client.ReconcileRuns(ctx, a.ID)
		if err != nil {
			return err
		}
		if count > 0 {
			slog.Warn("failed orphaned runs left by previous agent process", "count", count)
		}
		return nil
	})
	if ctx.Err() != nil {
		return ctx.Err()
	}

	n := a.MaxConcurrent
	if n <= 0 {
		n = 1
	}

	wsBase, err := ResolveWorkspaceDir(a.WorkspaceDir)
	if err != nil {
		return err
	}
	for i := 0; i < n; i++ {
		dir := filepath.Join(wsBase, fmt.Sprintf("working%d", i))
		if mkErr := ensurePrivateDir(dir); mkErr != nil {
			return fmt.Errorf("create workspace %s: %w", dir, mkErr)
		}
	}

	// Scratch directories a crashed process left under wsBase (the probe's, the
	// root copy's): GC never walks them.
	for _, d := range reapStagingDirs(ctx, wsBase, time.Now(), a.containerRuntime, a.ToolsDir) {
		slog.Info("removed a stale scratch directory", "dir", d)
	}

	// Claim-pod and scope containers a previous process of this agent ID left
	// behind (crash, OOM, reboot): no claim of this process exists yet, so
	// everything carrying this agent's label is an orphan.
	if rt, rtErr := a.containerRuntime(); rtErr != nil {
		slog.Info("runtime unavailable; startup container sweep skipped", "error", rtErr)
	} else if removed := sweepOrphanContainers(ctx, rt, a.ID); len(removed) > 0 {
		slog.Info("removed orphaned containers from a previous agent process", "count", len(removed))
	}

	// The pool of idle claim pods (podTemplate.reuse). It starts empty: pods of
	// a previous process were removed by the sweep above. A runtime that is not
	// available leaves it nil, and nothing is pooled.
	if a.PoolMaxIdle > 0 {
		if rt, rtErr := a.containerRuntime(); rtErr == nil {
			a.hostPool = newHostPodPool(rt, a.PoolIdleTimeout, a.PoolMaxIdle)
		}
	}

	// Every volume is free at this point: the agent has lost all the runs it
	// was executing, and the controller's lost-claim reconcile (above) has
	// failed them. Remove the links they left, before any claim can mount one.
	if err := sweepStaleVolumeLinks(a.Volumes); err != nil {
		slog.Warn("could not remove all stale volume links", "error", err)
	}
	a.Volumes.sweepStaleVolumeLocks()

	// runCtx: continues even after claimCtx is cancelled. If DrainTimeout is set,
	// it will be cancelled DrainTimeout after ctx is cancelled.
	runCtx, runCancel := context.WithCancel(context.Background())
	defer runCancel()
	if a.hostPool != nil {
		a.hostPool.StartEviction(runCtx)
	}
	if a.DrainTimeout > 0 {
		go func() {
			<-ctx.Done()
			timer := time.NewTimer(a.DrainTimeout)
			defer timer.Stop()
			select {
			case <-timer.C:
				runCancel()
			case <-runCtx.Done():
			}
		}()
	}

	// Heartbeat is bound to runCtx, NOT claimCtx. claimCtx is cancelled the instant
	// a drain (SIGTERM/cordon) begins, but an in-flight run keeps executing under
	// runCtx for up to DrainTimeout. Binding to claimCtx would stop heartbeats the
	// moment a drain starts, so after staleAfter the stuck-run reaper would Fail a
	// perfectly healthy draining run. runCtx outlives claimCtx during drain and is
	// cancelled on full shutdown (defer runCancel / DrainTimeout), so heartbeats
	// continue through the whole drain window and stop cleanly on shutdown — no leak.
	// activeRuns tracks the run IDs this process currently has in flight, so
	// the heartbeat below can report them to the controller (foundation for
	// the controller's lost-claim reconcile). Shared across every slot
	// goroutine.
	activeRuns := NewRunSet()

	// activeWorkDirs tracks every working<slot>/<job> directory this process
	// currently has a claim executing in, keyed by the same wsBase-derived
	// path runLoop computes via claimWorkDir — a second, workDir-keyed RunSet
	// enrolled/retired alongside activeRuns (see runLoop). It exists purely to
	// feed gcWorkspaces' active-set parameter; see workspace_gc.go's doc
	// comment for why a workDir path (not a run ID or bare job name) is the
	// safe key. Always constructed (cheap), even when the GC is disabled, so
	// runLoop's signature doesn't need to branch on WorkspaceRetentionDays.
	activeWorkDirs := NewRunSet()

	// The sampler measures the workspace and every volume in the background and
	// the heartbeat only reads what it published, so a statfs stuck on a dead
	// mount can never stall a beat. It stops with runCtx, like the heartbeat; an
	// abandoned measurement is not waited for.
	sampler := newStorageSampler(a.statfs(), heartbeatInterval)
	a.sampler = sampler // before any claim loop starts
	go sampler.run(runCtx, func() []string { return a.storagePaths(wsBase) })

	hbDone := StartHeartbeat(runCtx, a.Client, a.ID, heartbeatInterval, a.buildHeartbeat(activeRuns.Snapshot, func() *api.AgentStorage { return a.storageReading(sampler, wsBase, host) }), a.onHeartbeat)

	// gcDone is closed once workspaceGCLoop has fully stopped, so Run can join
	// it (like hbDone) and guarantee no sweep outlives Run. nil when the GC is
	// disabled — a receive on a nil channel blocks forever, so it is only
	// joined below when non-nil.
	var gcDone <-chan struct{}
	if a.WorkspaceRetentionDays > 0 {
		retention := time.Duration(a.WorkspaceRetentionDays) * 24 * time.Hour
		// Startup sweep: activeWorkDirs is necessarily empty here (nothing has
		// been claimed yet in this process), which is safe — any dir genuinely
		// in use by ANOTHER live agent process sharing this wsBase would have
		// to be younger than retention (days-scale) to survive anyway, since a
		// truly stuck/abandoned dir is exactly what this GC exists to reclaim.
		if removed, err := gcWorkspaces(runCtx, wsBase, retention, gcActiveSet(activeWorkDirs.Snapshot, a.hostPool), time.Now(), a.containerRuntime, a.ToolsDir); err != nil {
			slog.Warn("workspace gc: startup sweep failed", "error", err)
		} else if len(removed) > 0 {
			slog.Info("workspace gc: startup sweep removed aged workspace dirs", "count", len(removed), "dirs", removed)
		}
		done := make(chan struct{})
		gcDone = done
		go func() {
			defer close(done)
			a.workspaceGCLoop(runCtx, wsBase, retention, activeWorkDirs)
		}()
	}

	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(slot int) {
			defer wg.Done()
			a.runLoop(ctx, runCtx, slot, wsBase, activeRuns, activeWorkDirs, false)
		}(i)
	}

	// Detached claim pool: separate from the MaxConcurrent slots so a detached
	// (spec.detached) orchestrator run — which mostly issues call: steps and
	// waits — does not occupy a normal execution slot. 0/unset defaults to 16 so
	// detached jobs are claimable out of the box; a negative value disables the
	// pool (an agent that must not host detached runs).
	d := a.MaxDetachedConcurrent
	if d == 0 {
		d = 16
	}
	if d < 0 {
		d = 0
	}
	for i := 0; i < d; i++ {
		wg.Add(1)
		go func(slot int) {
			defer wg.Done()
			a.runLoop(ctx, runCtx, slot, wsBase, activeRuns, activeWorkDirs, true)
		}(i)
	}

	wg.Wait()

	// All slots are done: remove the idle pooled claim pods (and stop their
	// eviction). Context-detached, because ctx is already cancelled on a drain
	// and the containers must not outlive the agent process.
	if a.hostPool != nil {
		poolCtx, poolCancel := context.WithTimeout(context.Background(), 30*time.Second)
		a.hostPool.Close(poolCtx)
		if poolCtx.Err() != nil {
			slog.Warn("shutdown: removing idle pooled claim pods exceeded its 30s budget; some containers may be left behind (the next start's sweep removes them)")
		}
		poolCancel()
	}

	// All slots are done: stop the heartbeat and GC loop and JOIN them before
	// returning, so neither a beat nor a sweep can outlive Run. runCancel is
	// deferred too, but that only signals the goroutines asynchronously —
	// without these joins a late tick could fire after Run returned (a leak
	// the drain regression test observes).
	runCancel()
	<-hbDone
	if gcDone != nil {
		<-gcDone
	}

	// ctx is already cancelled, so use a new context for deregistration.
	deregCtx, deregCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer deregCancel()
	if err := a.Client.Deregister(deregCtx, a.ID); err != nil {
		slog.Warn("deregister failed", "agentId", a.ID, "error", err)
	} else {
		slog.Info("agent deregistered", "agentId", a.ID)
	}
	return nil
}

// runLoop runs the claim loop for a single slot. Both activeRuns (keyed by
// run ID, feeding the heartbeat) and activeWorkDirs (keyed by the claim's
// wsBase-derived workDir path, feeding the workspace GC) are enrolled BEFORE
// prepareWorkspace runs, and both are retired (via defer, LIFO) only after
// executeRun returns. This matters for two independent reasons:
//
//   - activeWorkDirs: prepareWorkspace (and executeRun) populate this
//     directory, and a job resuming after being idle past retention is
//     exactly the dir the periodic sweep would find aged. Enrolling only
//     after prepareWorkspace succeeded would leave a window where a
//     concurrent workspaceGCLoop snapshot could os.RemoveAll a live run's
//     workspace mid-populate (data loss).
//   - activeRuns: the claim already marked the run Running (claimed_at =
//     now) in the DB before runLoop ever sees it. prepareWorkspace can run
//     long (e.g. CleanWorkspace: true doing os.RemoveAll on a multi-GB
//     workspace) — if activeRuns.Add happened only after prepareWorkspace
//     succeeded, the run would sit Running in the DB but absent from this
//     agent's reported active set for that whole window, and the next
//     heartbeat's ListReconcilableRunIDsByAgent (claimed >60s ago, not
//     reported) would incorrectly reconcile-fail a perfectly healthy
//     run that is still preparing.
//
// The claim/prepare path (claimWorkDir, prepareWorkspace) runs with no
// recover of its own — unlike executeRun, which recovers its own panics
// (see its doc comment) — so the closure below wraps it in an outer recover
// that fails only this run via failRun, mirroring k8sagent/agent.go's
// dispatch guard. Because defers run LIFO, that recover is deferred FIRST
// (so it runs LAST): both active-set entries are retired by the defers
// below it before the recover's failRun runs, so a panicking claim is never
// left in either active set.
func (a *Agent) runLoop(claimCtx, runCtx context.Context, slot int, wsBase string, activeRuns, activeWorkDirs *RunSet, detached bool) {
	// slotBlocked is this slot's own view of the claim-time disk gate and is
	// touched only by this goroutine; setBlocked folds each change into
	// a.blockedSlots, the one atomic the heartbeat reads. The gate is retired
	// on return, so a slot that exits while declining cannot leave the agent
	// reported as blocked for good.
	slotBlocked := false
	setBlocked := func(b bool) {
		if b == slotBlocked {
			return
		}
		slotBlocked = b
		if b {
			a.blockedSlots.Add(1)
		} else {
			a.blockedSlots.Add(-1)
		}
	}
	defer setBlocked(false)
	for {
		if claimCtx.Err() != nil {
			return
		}
		if t := a.MinFreeDisk; !t.Off && (t.Bytes > 0 || t.Percent > 0) {
			free, total, err := a.statfs()(wsBase)
			if err != nil {
				// Can't determine free space; log and proceed rather than
				// wedging the agent on a stat failure.
				slog.Warn("free disk space check failed, proceeding with claim", "error", err, "slot", slot)
				setBlocked(false)
				a.wsGate.ok()
			} else if t.Below(free, total) {
				attrs := []any{"freeBytes", free, "thresholdBytes", t.Resolve(total), "minFreeDisk", t.String()}
				if t.Percent > 0 {
					attrs = append(attrs, "thresholdPercent", t.Percent, "totalBytes", total)
				}
				a.wsGate.below(attrs...)
				setBlocked(true)
				select {
				case <-claimCtx.Done():
					return
				case <-time.After(workspaceGateWait):
				}
				continue
			} else {
				setBlocked(false)
				a.wsGate.ok()
			}
		}
		var resp api.ClaimResponse
		var err error
		if detached {
			resp, err = a.Client.ClaimDetached(claimCtx, a.ID, "30s", a.Labels)
		} else {
			// Tell the controller what this agent is holding, so it does not
			// hand out a run that needs it (only an optimisation: the
			// reservation below is what enforces exclusion), and what it
			// declares, so a row the claim recreates still routes volume jobs.
			// The capability set rides along for the same reason: a heartbeat
			// can recreate the row without it, and the claim poll is what
			// restores it, so the agent is not left to the legacy baseline
			// (never pod) until it restarts.
			//
			// A volume below minFreeDisk is listed as busy too, so the controller
			// skips only the runs that need it. Computed once per iteration from
			// the sampler, never by an inline statfs on a volume.
			resp, err = a.Client.Claim(claimCtx, a.ID, "30s", a.Labels, a.claimRequest())
		}
		if err != nil {
			slog.Error("claim", "error", err, "slot", slot, "detached", detached)
			select {
			case <-claimCtx.Done():
				return
			case <-time.After(2 * time.Second):
			}
			continue
		}
		if resp.RunID == "" {
			continue
		}
		workDir := claimWorkDir(wsBase, slot, resp.JobName)
		if detached {
			// Detached runs get a per-run workspace, decoupled from the slot-keyed
			// working<slot>/<job> pool, so a detached claim never contends on a
			// normal slot's workspace. It is removed after the run finishes below
			// (detached runs have no cross-run workspace reuse).
			workDir = detachedWorkDir(wsBase, resp.RunID)
		}
		// Protect workDir from the workspace GC BEFORE prepareWorkspace, not
		// after: prepareWorkspace (and executeRun) populate this directory,
		// and a job resuming after being idle past retention is exactly the
		// dir the periodic sweep would find aged. If activeWorkDirs.Add ran
		// only after prepareWorkspace, a concurrent workspaceGCLoop snapshot
		// taken in the window between claimWorkDir and the Add could
		// os.RemoveAll a live run's workspace mid-populate (data loss). Adding
		// here — with the retire deferred immediately — means the dir is
		// covered for the entire lifetime of this claim.
		activeWorkDirs.Add(workDir)
		activeRuns.Add(resp.RunID)
		func() {
			// Recover any panic in the claim/prepare path (executeRun recovers its
			// own). Registered first so it runs LAST — after the Remove defers below
			// retire this claim's active-set entries — then fails only this run
			// instead of crashing the whole agent process (audit item 4 outer guard;
			// mirrors k8sagent/agent.go's dispatch guard).
			defer func() {
				if r := recover(); r != nil {
					slog.Error("panic in claim/prepare path; failing run",
						"runId", resp.RunID, "slot", slot, "panic", r, "stack", string(debug.Stack()))
					// An inner recover so a panic INSIDE failRun (e.g. a nil client)
					// can't re-crash this goroutine and defeat the guard.
					defer func() { _ = recover() }()
					a.failRun(runCtx, resp.RunID, fmt.Sprintf("agent panic before run execution: %v", r))
				}
			}()
			if detached {
				// Per-run workspace: remove it once the run is done (after the
				// active-set retires below, via LIFO), so detached dirs do not
				// accumulate. Registered before the Remove defers so it runs after them.
				defer os.RemoveAll(workDir)
			}
			defer activeWorkDirs.Remove(workDir)
			defer activeRuns.Remove(resp.RunID)

			// Refuse before anything touches the host: reserving volumes and preparing
			// the workspace (which can wipe a root volume) must not run for a claim
			// this agent will not execute. executeRun re-checks as defence in depth.
			if resp.Native && a.nativeOff() {
				a.failRun(runCtx, resp.RunID, a.nativeRefusal())
				return
			}
			if reuseWithVolumes(resp) {
				a.failRun(runCtx, resp.RunID, hostReuseWithVolumesMsg)
				return
			}
			mode := "isolated"
			if resp.Native {
				mode = "native"
			}
			// Hold the run's volumes before touching the workspace. The
			// controller's busy filter only makes this rarely wait; if another
			// run on this agent holds one, wait here (the run is already claimed
			// and there is no way to hand it back) until it frees or the agent
			// drains. Released once, after the run and its unmounts are done.
			if len(resp.Volumes) > 0 {
				release, err := a.reserveClaimVolumes(claimCtx, runCtx, &resp)
				if errors.Is(err, errRunTerminal) {
					// Cancelled (or reaped) while waiting: already final on the
					// controller, so there is no result to report.
					slog.Info("run ended while waiting for its volumes", "runId", resp.RunID)
					return
				}
				if err != nil {
					a.failRun(runCtx, resp.RunID, err.Error())
					return
				}
				defer release()
			}
			clean := ClaimWantsClean(resp)
			// A volume at the workspace root IS the workspace (executeRun runs
			// in its directory), and is the one thing that persists between
			// runs. Its mode marker lives under wsBase, outside the volume, and
			// nothing resets it unless clean is set. Any other workspace is
			// ephemeral: emptied before the run, and swept again after it.
			prepDir := workDir
			var vol *volumeWorkspace
			if volDir := workspaceVolumeDir(resp.Volumes, a.Volumes); volDir != "" {
				name := workspaceVolumeName(resp.Volumes)
				vol = &volumeWorkspace{Name: name, ModeMarker: volumeModeMarker(wsBase, name)}
				prepDir = volDir
			}
			// Registered before prepareWorkspace so a half-prepared workspace is
			// swept too; runs after executeRun and its unmounts, and before the
			// active-set entries and the volume reservation are released.
			// A poolable claim's pod (and its bind mount of workDir) outlives the
			// run, so its workspace directory must keep its inode: it is emptied
			// in place, never removed.
			opts := claimOpts{Poolable: !detached}
			keepDir := claimPoolable(resp, opts)
			defer finishWorkspace(runCtx, workDir, vol, keepDir, a.containerRuntime, a.ToolsDir)
			if err := prepareWorkspaceFn(runCtx, prepDir, mode, vol, clean, keepDir, a.containerRuntime, a.ToolsDir); err != nil {
				// The claim is ours but its workspace could not be prepared, so the
				// run can never start. Fail it on the controller (retried until it
				// lands) rather than leaving it Running until the stuck-run reaper
				// trips — the same failure path executeRun uses.
				a.failRun(runCtx, resp.RunID, fmt.Sprintf("prepare workspace failed: %v", err))
				return
			}
			// Re-verify the ucd-sh shim before each claim: a native step's
			// cwd is inside wsBase, so it can reach toolsDir by relative
			// traversal and tamper with the shell every later containerized
			// job on this agent will run (see EnsureShimIntact's doc
			// comment). Checking here — once per claim, right before the
			// run that just claimed this slot executes — catches tampering
			// left behind by an earlier run and repairs it before the next
			// claim starts, so it cannot persist indefinitely across the
			// agent's lifetime.
			//
			// This does NOT bound tampering to "a single run" when
			// MaxConcurrent > 1: every slot shares this same a.ToolsDir, and
			// the /.ucd mount each claim pod gets is a LIVE bind mount of
			// it, not a copy taken at pod start. A native step here can
			// tamper with the on-disk shim while another slot's isolated
			// job is already running, and that job sees the tampered bytes
			// on its very next ucd-sh invocation — before this per-claim
			// check ever fires again (see EnsureShimIntact's doc comment
			// for the full picture). A check/repair failure is logged and
			// must never fail the run; this is best-effort hardening, not
			// the primary control.
			if a.ToolsDir != "" {
				if repaired, err := EnsureShimIntact(a.ToolsDir); err != nil {
					slog.Error("shim integrity check failed", "error", err, "toolsDir", a.ToolsDir, "runId", resp.RunID)
				} else if repaired {
					slog.Error("ucd-sh shim was modified on disk and has been restored; a previous step on this agent may have tampered with it",
						"toolsDir", a.ToolsDir, "runId", resp.RunID)
				}
			}
			a.executeRunWith(runCtx, resp, prepDir, opts)
		}()
	}
}

// workspaceGCInterval is the periodic sweep cadence for the opt-in workspace
// GC (see workspaceGCLoop). It mirrors the k8s agent's runPodGC in shape (a
// ticker-driven periodic sweep started alongside the startup one) but on a
// much coarser cadence: runPodGC deals with short-lived per-run pods and
// needs a tight minute-scale loop, whereas workspace retention is
// expressed and reasoned about in whole days (WorkspaceRetentionDays), so
// hourly is frequent enough to reclaim space promptly without adding
// meaningful overhead. A var (not a const) only so tests can shorten it; no
// production path mutates it.
var workspaceGCInterval = time.Hour

// workspaceGCLoop periodically sweeps aged, inactive per-job workspace
// directories under wsBase (see gcWorkspaces) until ctx is done. Only
// started by Run when WorkspaceRetentionDays > 0. activeWorkDirs is
// snapshotted fresh on every tick so the sweep always sees the
// currently-in-flight set of claims across all slots.
func (a *Agent) workspaceGCLoop(ctx context.Context, wsBase string, retention time.Duration, activeWorkDirs *RunSet) {
	ticker := time.NewTicker(workspaceGCInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		removed, err := gcWorkspaces(ctx, wsBase, retention, gcActiveSet(activeWorkDirs.Snapshot, a.hostPool), time.Now(), a.containerRuntime, a.ToolsDir)
		if err != nil {
			slog.Warn("workspace gc: sweep failed", "error", err)
			continue
		}
		if len(removed) > 0 {
			slog.Info("workspace gc: removed aged workspace dirs", "count", len(removed), "dirs", removed)
		}
	}
}

// executeRun is the host agent's thin wrapper over the shared orchestration
// loop (RunClaim, internal/agent/orchestrator.go). It branches on the claim
// kind before handing off:
//
//   - native (c.Native): no pod is built; the backend runs default steps as
//     host processes exactly as before.
//   - isolated: it resolves the container runtime and eagerly builds the claim
//     pod (pause netns owner + every podTemplate container + the injected
//     "job" primary), which becomes the execution target for every default and
//     container: step. A missing runtime or a failed pod build fails the run
//     fast (the isolated job cannot run without its pod).
//
// Everything else — secrets fetch, cancellation, step dispatch, finally,
// output promotion, FinishRun — is delegated to RunClaim via hostBackend.
//
// The whole body is wrapped in a recover: runOne (pipeline.go) already turns
// a panic INSIDE a step into a normal step failure, but a panic ABOVE the
// step level (claim-pod construction, backend wiring, or anywhere else in
// this function's call graph) would otherwise crash the process and leave
// every other in-flight run stuck. This defense-in-depth guard converts such
// a panic into the same failRun path executeRun already uses for its other
// unrecoverable-claim errors, so the run is marked Failed instead of hanging
// as Running until the stuck-run reaper trips.
func (a *Agent) executeRun(ctx context.Context, c api.ClaimResponse, workDir string) {
	a.executeRunWith(ctx, c, workDir, claimOpts{})
}

// claimOpts carries what runLoop knows about a claim beyond the claim itself.
type claimOpts struct {
	// Poolable is false for claims that must never share a pod: detached
	// runs, whose workspace and pod are per run.
	Poolable bool
}

// claimPoolable reports whether the claim's pod may outlive the run and serve
// a later one: an isolated claim whose podTemplate asks for reuse, with no
// volumes (a volume is the job's own persistence and is mounted per run), that
// runLoop marked poolable.
func claimPoolable(c api.ClaimResponse, o claimOpts) bool {
	return o.Poolable && !c.Native && c.PodTemplate != nil && c.PodTemplate.Reuse && len(c.Volumes) == 0
}

// claimWillPool reports whether the claim's pod is released into the pool when
// its run ends. A claim that asked for podTemplate.reuse but is not pooled logs
// one Info line naming why: a detached run (its workspace is per run), a
// runtime that cannot inspect containers (no crt.PodRuntime), or pooling being
// disabled (poolMaxIdle 0).
func (a *Agent) claimWillPool(c api.ClaimResponse, o claimOpts, rt crt.ContainerRuntime) bool {
	if c.Native || c.PodTemplate == nil || !c.PodTemplate.Reuse {
		return false
	}
	reason := ""
	switch _, hasPod := rt.(crt.PodRuntime); {
	case !o.Poolable:
		reason = "detached runs never share a pod"
	case !hasPod:
		reason = "the container runtime does not support pod reuse (no container inspection)"
	case a.PoolMaxIdle <= 0:
		reason = "pooling is disabled (poolMaxIdle is 0)"
	case a.hostPool == nil:
		reason = "the container runtime was unavailable when the agent started, so no pod pool was created"
	}
	if reason != "" {
		slog.Info("podTemplate.reuse: claim pod not pooled", "runId", c.RunID, "reason", reason)
		return false
	}
	return true
}

// executeRunWith is executeRun with the claim's options; see executeRun for
// the full contract.
func (a *Agent) executeRunWith(ctx context.Context, c api.ClaimResponse, workDir string, o claimOpts) {
	defer func() {
		if r := recover(); r != nil {
			slog.Error("agent panic in executeRun", "runId", c.RunID, "panic", r, "stack", string(debug.Stack()))
			// An inner recover so a panic INSIDE failRun (e.g. a nil client)
			// can't re-crash this goroutine and defeat the guard.
			defer func() { _ = recover() }()
			a.failRun(ctx, c.RunID, fmt.Sprintf("agent panic: %v", r))
		}
	}()

	failClaim := func(msg string, err error) {
		a.failRun(ctx, c.RunID, fmt.Sprintf("%s: %v", msg, err))
	}

	// Defence in depth: a disabled-native agent does not advertise the capability,
	// but a claim can still arrive (stale routing, an older controller).
	if c.Native && a.nativeOff() {
		a.failRun(ctx, c.RunID, a.nativeRefusal())
		return
	}
	if reuseWithVolumes(c) {
		a.failRun(ctx, c.RunID, hostReuseWithVolumesMsg)
		return
	}

	// The pod this claim builds is the controller's snapshot of the named
	// template with the job's override merged in. From here on the claim path
	// uses pt and never c.PodTemplate for pod building. A native claim builds no
	// pod, so its podTemplate is not inspected.
	pt := c.PodTemplate
	if !c.Native {
		if err := dsl.CheckPodTemplateResolved(c.PodTemplate); err != nil {
			a.failRun(ctx, c.RunID, err.Error())
			return
		}
		pt = dsl.EffectivePodTemplate(c.PodTemplate)
		if r := dsl.KubernetesOnlyReason(c.PodTemplate); r != "" {
			a.failRun(ctx, c.RunID, "host agent cannot run this pod: "+r+"; the controller routes such runs to Kubernetes agents (is the controller older than this agent?)")
			return
		}
		// The guard passed with the hostCompatible flag set: the droppable
		// settings are ignored on this agent. Say so, once per path, never with
		// the values.
		for _, p := range dsl.HostDroppedPaths(c.PodTemplate) {
			a.logRun(ctx, c.RunID, p+": ignored on host agent")
		}
	}

	// workDir is where the run works, already resolved by runLoop: the volume's
	// directory when a volume is mounted at the workspace root (that volume IS
	// the workspace), the per-run directory otherwise. It is passed in rather
	// than recomputed here so the directory runLoop prepares and sweeps can
	// never differ from the one the run uses. Every other mount is made
	// relative to it.
	// Native volume mounts are links, made here and removed when the run ends.
	// An isolated run's host side is just its mountpoint directories; the
	// bind mounts themselves are added to the claim pod below.
	volumePaths, unmount, err := mountVolumes(workDir, c.Volumes, a.Volumes, c.Native)
	if err != nil {
		failClaim("volume mount failed", err)
		return
	}
	defer func() {
		if err := unmount(); err != nil {
			slog.Error("could not remove volume links", "runId", c.RunID, "error", err)
		}
	}()

	// The volumes mounted below the workspace root, for resolving artifact and
	// cache paths: a native run reaches them through links, an isolated one
	// through bind mounts, and both leave the workspace path itself empty.
	containerRoot := hostNamedMountPath(pt)
	if c.Native {
		containerRoot = ""
	}
	refs, err := relativeVolumeMounts(c.Volumes, a.Volumes, containerRoot)
	if err != nil {
		failClaim("volume mount failed", err)
		return
	}

	var pod *claimPodManager
	var claimSince time.Time
	var poolKey *hostPoolKey
	if !c.Native {
		rt, err := a.containerRuntime()
		if err != nil {
			failClaim("isolated job requires a container runtime (docker/podman/nerdctl); mark the job native: true or route it via agentSelector", err)
			return
		}
		// The claim pod needs a pause image to hold the netns. cmd/unified-cd-agent
		// defaults it, but an Agent built directly (agent.New) leaves it empty;
		// starting a container with an empty image only surfaces as a cryptic
		// `docker run -d: exit status 125`, so fail fast with an actionable
		// reason instead.
		if a.PauseImage == "" {
			a.failRun(ctx, c.RunID, "isolated job requires the agent's pause image to be configured (set --pause-image / config pauseImage) or mark the job native: true")
			return
		}
		// The injected primary "job" container is backed by RunnerImage — but
		// only when the podTemplate doesn't supply its own "job" container.
		// Guard the empty-image case with the same actionable reason.
		if a.RunnerImage == "" && claimNeedsRunnerImage(pt) {
			a.failRun(ctx, c.RunID, `isolated job requires the agent's runner image to be configured (set --runner-image / config runnerImage), or supply a "job" container in the podTemplate, or mark the job native: true`)
			return
		}
		pod = newClaimPodManager(rt, workDir, hostNamedMountPath(pt), a.PauseImage, a.RunnerImage, a.ToolsDir)
		pod.agentID = a.ID
		// The emptyDir root lives beside the workspaces but outside the
		// GC-walked working<N> directories, so the base must resolve; there is
		// no fallback to a GC-walked directory.
		wsBase, wsErr := ResolveWorkspaceDir(a.WorkspaceDir)
		if wsErr != nil {
			failClaim("workspace base directory could not be resolved", wsErr)
			return
		}
		pod.emptyDirBase = wsBase
		if len(c.Volumes) > 0 {
			// workDir is already the root volume's directory if there is one,
			// so only the other volumes are added as mounts.
			rootHost, extra, resolved, verr := isolatedVolumeMounts(hostNamedMountPath(pt), c.Volumes, a.Volumes)
			if verr != nil {
				failClaim("volume mount failed", verr)
				return
			}
			// The pod's workspace mount uses workDir, which runLoop resolved to
			// the root volume's directory. When the claim has a root volume, the
			// two computations of its host directory must agree, or the
			// container would mount a different directory than the host side
			// reads and writes.
			if rootHost != "" && rootHost != workDir {
				failClaim("volume mount failed", fmt.Errorf("internal error: the root volume resolves to %q for the pod but %q for the host workspace", rootHost, workDir))
				return
			}
			pod.volumeMounts = extra
			volumePaths = resolved
		}
		// fsgroup helper output goes to the run log (step -1, like failRun).
		pod.runLog = func(lines []string) {
			now := time.Now().UTC()
			reqs := make([]api.LogAppendRequest, len(lines))
			for i, line := range lines {
				reqs[i] = api.LogAppendRequest{RunID: c.RunID, StepIndex: -1, Stream: "stderr", Timestamp: now, Line: line}
			}
			_ = a.Client.AppendLogBulk(ctx, a.ID, c.RunID, -1, reqs)
		}
		pod.maxMappedID = a.securityContextProbe().MaxMappedID // 0 = no limit (rootful, or the probe did not run)
		defs, err := claimContainerDefs(pt, a.RunnerImage)
		if err != nil {
			failClaim("claim pod construction failed", fmt.Errorf("claim pod: %w", err))
			return
		}
		// The watcher covers the pull and start phases, where RunClaim's own
		// cancel poller does not exist yet. stop() is idempotent: the defer
		// covers every early return, and the explicit call below hands over
		// to RunClaim's poller before the steps start.
		wctx, terminal, stop := startClaimCancelWatch(ctx, a.Client, c.RunID, CancelPollInterval)
		defer stop()
		// abandon handles an error that coincides with the run going terminal:
		// the controller already owns the final status, so no FinishRun is
		// sent. Partial containers are removed with a context that survives
		// the cancellation.
		abandon := func() bool {
			if !terminal() {
				return false
			}
			pod.CloseAll(context.WithoutCancel(ctx))
			slog.Info("run became terminal during claim pod start; abandoning", "runId", c.RunID)
			return true
		}
		poolable := a.claimWillPool(c, o, rt)
		pullD := a.podPullTimeout()
		pullCtx, cancelPull := context.WithTimeoutCause(wctx, pullD, errPullTimeout)
		imageIDs, perr := pullClaimImages(pullCtx, rt, claimImages(defs, a.PauseImage))
		timedOut := context.Cause(pullCtx) == errPullTimeout
		cancelPull()
		if perr != nil {
			if abandon() {
				return
			}
			if timedOut {
				a.failRun(ctx, c.RunID, pullTimeoutMsg(pullD))
			} else {
				failClaim("claim pod image pull failed", perr)
			}
			return
		}
		startD := a.podStartTimeout()
		reused := false
		if poolable {
			podEff, err := dsl.ResolveSecurity(podSecurityContext(pt), nil)
			if err != nil {
				failClaim("claim pod construction failed", fmt.Errorf("claim pod: %w", err))
				return
			}
			// Defs hold the per-run expanded images (the controller expands the
			// podTemplate with the run's params and vars), and imageIDs what
			// those references resolve to now.
			fp, err := hostPodFingerprint(hostPodFingerprintInput{
				JobName: c.JobName, WorkDir: workDir, MountPath: pod.mountPath,
				Defs: defs, EmptyDirs: podEmptyDirNames(pt), PodSecurity: podEff, ImageIDs: imageIDs,
				PauseImage: a.PauseImage, RunnerImage: a.RunnerImage, ToolsDir: a.ToolsDir,
				MaxMappedID: pod.maxMappedID,
			})
			if err != nil {
				failClaim("claim pod construction failed", err)
				return
			}
			poolKey = &hostPoolKey{workDir: workDir, jobName: c.JobName, fingerprint: fp}
			// Acquire inspects the pooled pod's containers and may remove it, so
			// it runs under the start phase's context: a wedged daemon is
			// bounded by podStartTimeout and a cancelled run interrupts it.
			hitCtx, cancelHit := context.WithTimeoutCause(wctx, startD, errStartTimeout)
			if m, ok := a.hostPool.Acquire(hitCtx, workDir, c.JobName, fp); ok {
				m.runLog, m.maxMappedID = pod.runLog, pod.maxMappedID
				// The sidecar log boundary is read before the workspace is
				// emptied and before any step runs.
				since, herr := m.sidecarLogBoundary(hitCtx)
				if herr == nil {
					herr = m.prepareReuse(hitCtx, pt)
				}
				cancelHit()
				if herr == nil {
					pod, claimSince, reused = m, since, true
				} else {
					m.CloseAll(context.WithoutCancel(ctx))
					if terminal() {
						slog.Info("run became terminal during claim pod start; abandoning", "runId", c.RunID)
						return
					}
					slog.Info("reused claim pod could not be prepared; creating a fresh one", "runId", c.RunID, "error", herr)
				}
			} else {
				cancelHit()
			}
		}
		if !reused {
			startCtx, cancelStart := context.WithTimeoutCause(wctx, startD, errStartTimeout)
			serr := pod.Start(startCtx, pt)
			timedOut = context.Cause(startCtx) == errStartTimeout
			cancelStart()
			if serr != nil {
				if abandon() {
					return
				}
				pod.CloseAll(context.WithoutCancel(ctx))
				if timedOut {
					a.failRun(ctx, c.RunID, startTimeoutMsg(startD))
				} else {
					failClaim("claim pod construction failed", serr)
				}
				return
			}
		}
		stop()
	}
	backend := newHostBackend(a, c.RunID, c.JobName, workDir, pod)
	backend.poolKey = poolKey
	backend.volumePaths = volumePaths
	backend.volumeRefs = refs
	// Zero for a fresh pod: its sidecars' whole log belongs to this run. A
	// reused pod sets the claim start so earlier runs' output is not replayed.
	backend.claimSince = claimSince
	runClaimFn(ctx, a.Client, a.ID, c, backend)
}

// runClaimFn indirects the call to RunClaim so tests can substitute a stub
// that panics, exercising executeRun's outer panic-recovery guard above
// without needing a genuine crash somewhere in the real orchestration path.
// Production code always leaves this as RunClaim.
var runClaimFn = RunClaim

// prepareWorkspaceFn indirects the call to prepareWorkspace so tests can
// substitute a stub that panics, exercising runLoop's claim/prepare-path
// panic-recovery guard (see runLoop's doc comment) without needing a genuine
// crash somewhere in the real workspace-prep code. Mirrors runClaimFn above.
// Production code always leaves this as prepareWorkspace.
var prepareWorkspaceFn = prepareWorkspace

// ClaimWantsClean reports whether the job itself asked for a clean workspace:
// spec.cleanWorkspace (any job, and the only way for a native one, which has no
// podTemplate) or podTemplate.cleanWorkspace.
//
// The agent-wide --clean-workspace flag (Agent.CleanWorkspace) is deliberately
// not consulted. It is an operator hygiene default meant to keep a job from
// inheriting another run's leftovers, which an ordinary workspace now
// guarantees unconditionally. Applied to a volume it would destroy, every run,
// what the job declared it wants to keep. And a volume is never wiped AFTER a
// run even when this is true: that would destroy exactly what the run produced.
func ClaimWantsClean(c api.ClaimResponse) bool {
	return c.CleanWorkspace || (c.PodTemplate != nil && c.PodTemplate.CleanWorkspace)
}

// warnRun is failRun's non-fatal twin: it records reason in the agent log and
// in the run's own log (the same step -1 "run level" stream), and leaves the
// run's status alone. For a condition the user must see that is not, by design,
// run-failing. Best-effort, like failRun's log line.
func (a *Agent) warnRun(ctx context.Context, runID, reason string) {
	slog.Warn(reason, "runId", runID)
	a.logRun(ctx, runID, reason)
}

// logRun appends reason to the run's own log only (step -1, stderr), with no
// agent-log line. Best-effort. The hostCompatible "ignored on host agent" lines
// use it: they are for the job author, and the agent log gets no new warnings.
func (a *Agent) logRun(ctx context.Context, runID, reason string) {
	_ = a.Client.AppendLogBulk(ctx, a.ID, runID, -1, []api.LogAppendRequest{{
		RunID:     runID,
		StepIndex: -1,
		Stream:    "stderr",
		Timestamp: time.Now().UTC(),
		Line:      reason,
	}})
}

// failRun fails a claim that could not even begin executing (workspace
// preparation failed, the isolated job's container runtime is missing, or its
// claim pod failed to start). reason is surfaced into the run's own logs
// (stepIndex -1, rendered as "System" in the UI) via AppendLogBulk — the same
// mechanism the orchestrator's warnSkippedOutput uses (see
// internal/agent/orchestrator.go) — before FinishRun(Failed), so the actual
// cause isn't limited to the agent's local slog. Both calls are best-effort /
// retried-until-success respectively: the log line is fire-and-forget (a
// missing system log line must not block failing the run), while FinishRun is
// retried until it lands so the run never sits stuck as Running.
func (a *Agent) failRun(ctx context.Context, runID, reason string) {
	slog.Error(reason, "runId", runID)
	_ = a.Client.AppendLogBulk(ctx, a.ID, runID, -1, []api.LogAppendRequest{{
		RunID:     runID,
		StepIndex: -1,
		Stream:    "stderr",
		Timestamp: time.Now().UTC(),
		Line:      reason,
	}})
	retryUntilSuccess(ctx, func(cc context.Context) error {
		return a.Client.FinishRun(cc, a.ID, runID, api.RunFailed)
	})
}

// resolveScope returns the ScopeHandle for a scoped step's cache/artifact
// operations, creating the claim's scope container on first use via backend.
// For non-scoped steps it returns the zero ScopeHandle so callers can branch
// on IsZero(). A scoped step that cannot obtain a runtime or container is a
// hard error (no silent fallback to the host workspace).
func resolveScope(ctx context.Context, step api.ClaimStep, backend ExecBackend) (ScopeHandle, error) {
	if !isScopedStep(step) {
		return ScopeHandle{}, nil
	}
	// nil env, deliberately, and it is FIRST-CALLER-WINS. The run-step path
	// (orchestrator.go) calls EnsureScope with the fully expanded extraEnv;
	// this path has no extraEnv to give — it is built later in the run-step
	// branch, after the cache:/artifact: branches have already returned — so
	// the scope gets only the backend's own image defaults. Both backends
	// create the scope once per (ScopeID, MatrixKey) and keep whichever
	// caller got there first, so a parallel: block mixing a cache: step and a
	// run: step on one ScopeID resolves the scope's env by scheduling.
	// Tolerated: the shape predates concurrent step execution and is
	// identical on both backends (see scope.go's scopeManager.ensure and
	// internal/k8sagent/backend.go's ensureScopePod, where the full rationale
	// lives). What concurrency changed is only the tie-break — declaration
	// order became goroutine scheduling.
	return backend.EnsureScope(ctx, step, nil)
}

// resolveWorkspacePath joins a relative path against the run's workspace working
// directory (the same directory ExecStep/shell steps use as their cwd, e.g.
// "<workspaceDir>/working<N>"). An absolute or escaping path is rejected.
func resolveWorkspacePath(workDir, p string) (string, error) {
	return ContainWithinOS(workDir, p)
}

// resolveScopePath joins a relative CONTAINER-side path against scopeWorkDir
// (the scope container's working directory, see scope.go), so it is always
// absolute before being handed to scopeManager.copyIn/copyOut. This mirrors
// the k8s agent's path.Join(mountPath, dest) (internal/k8sagent/agent.go).
// A relative container path passed straight to `docker cp` is rejected
// ("destination path must be absolute") — this is the fix for that class of
// failure. Uses forward-slash joining (ContainWithinSlash), not
// "path/filepath": the scope container is always Linux regardless of the
// host OS. An absolute or escaping container path is rejected.
func resolveScopePath(p string) (string, error) {
	return ContainWithinSlash(scopeWorkDir, p)
}

// ResolveWorkspaceDir resolves the workspace base used by the standard agent.
// An empty value means the process's current working directory. Explicit
// values retain the existing leading "~/" expansion and relative-path
// semantics.
func ResolveWorkspaceDir(workspaceDir string) (string, error) {
	if workspaceDir == "" {
		cwd, err := os.Getwd()
		if err != nil {
			return "", fmt.Errorf("resolve default workspace-dir from current directory: %w", err)
		}
		return cwd, nil
	}
	p, err := expandHome(workspaceDir)
	if err != nil {
		return "", err
	}
	// Absolute, so every path derived from it (workspace, staging copies,
	// confined transfer roots) means the same thing whatever the cwd.
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", fmt.Errorf("resolve workspace-dir %q: %w", workspaceDir, err)
	}
	return abs, nil
}

// expandHome expands a leading "~/" using os.UserHomeDir().
func expandHome(path string) (string, error) {
	if !strings.HasPrefix(path, "~/") {
		return path, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("expand ~ in workspace-dir: %w", err)
	}
	return filepath.Join(home, path[2:]), nil
}

// shimBytes is indirected for testability: InstallShim's unit tests fake a
// non-empty payload without needing the committed
// internal/shim/embedded/ucd-sh-<arch> bytes, generated by `go generate`, to
// be populated first.
var shimBytes = embedded.Bytes

// InstallShim writes the embedded ucd-sh binary into a tools directory
// derived from workspaceDir (the same current-directory default/expansion Run
// applies to a.WorkspaceDir — see ResolveWorkspaceDir): a dot-prefixed subdirectory
// INSIDE it, <expanded workspaceDir>/.ucd-tools/ucd-sh, mode 0755. It returns
// the tools directory so the caller can set Agent.ToolsDir, which every
// container-creating path (claim_pod.go, scope.go, workspace.go) reads to
// bind-mount /.ucd read-only.
//
// toolsDir MUST live under wsBase, not beside it. This agent's container
// runtime (crt.ContainerRuntime) may be a REMOTE docker daemon (e.g.
// DOCKER_HOST=tcp://...) whose filesystem is not the agent's — the only
// reason any bind mount this agent creates works at all is that wsBase is a
// volume/mount SHARED between the agent and that daemon (the same invariant
// the per-claim workspace bind mount relies on). A toolsDir computed as a
// sibling of wsBase (e.g. filepath.Dir(wsBase)/tools) is only guaranteed
// visible to the agent's own filesystem; against a remote daemon it silently
// bind-mounts an empty directory at /.ucd (no error — docker happily creates
// the missing host path), and every container's ucd-sh keep-alive/entrypoint
// then fails with "exit status 127" (binary not found). Placing toolsDir
// inside wsBase inherits the same shared-mount guarantee the workspace
// itself depends on. The ".ucd-tools" name is dot-prefixed so it can never
// collide with a job workspace directory (claimWorkDir only ever creates
// "working<slot>/<job>" segments directly under wsBase) and is never swept
// by prepareWorkspace's cleanup, which only os.RemoveAll's a specific
// per-job workDir, never wsBase itself (see workspace.go).
//
// Called once at startup by cmd/unified-cd-agent's main() —
// deliberately NOT from Agent.Run, so unit tests driving Run()/executeRun()
// directly (native claims, or isolated claims against a fake runtime) are
// unaffected by whether internal/shim/embedded holds the committed
// internal/shim/embedded/ucd-sh-<arch> bytes, generated by `go generate`
// (see that package's doc comment).
//
// A zero-length shimBytes() is a hard, actionable error: since the default
// container step shell is now /.ucd/ucd-sh -c and every keep-alive is
// /.ucd/ucd-sh pause, an agent that starts without the shim would fail every
// isolated job's first exec with an opaque "no such file" — better to refuse
// to start and name the fix.
func InstallShim(workspaceDir string) (toolsDir string, err error) {
	payload := shimBytes()
	if len(payload) == 0 {
		return "", fmt.Errorf("ucd-sh shim is not embedded in this agent binary (0 bytes): the committed internal/shim/embedded/ucd-sh-<arch> is missing or empty — run `go generate ./internal/shim/embedded/` and rebuild before starting the agent")
	}
	wsBase, err := ResolveWorkspaceDir(workspaceDir)
	if err != nil {
		return "", err
	}
	toolsDir = filepath.Join(wsBase, ".ucd-tools")
	if err := os.MkdirAll(toolsDir, 0o755); err != nil {
		return "", fmt.Errorf("create tools dir %s: %w", toolsDir, err)
	}
	shimPath := filepath.Join(toolsDir, "ucd-sh")
	// Write via a temp file + atomic rename rather than an in-place
	// os.WriteFile: EnsureShimIntact tightens an installed shim to 0o555
	// (read-only) on every tamper check, so on a re-run the existing ucd-sh
	// cannot be reopened for writing (EACCES / "Access is denied"). The rename
	// only needs toolsDir writable and also sidesteps ETXTBSY against an
	// already-executing shim.
	if err := writeShimAtomic(toolsDir, shimPath, payload, 0o755); err != nil {
		return "", err
	}
	return toolsDir, nil
}

// shimPayload returns the exact embedded ucd-sh bytes InstallShim writes,
// via the same shimBytes indirection (so tests can fake it) — the single
// source of truth both InstallShim and EnsureShimIntact read from, so the
// two can never drift apart. shimBytes itself already resolves to the
// architecture this agent binary was compiled for (see
// internal/shim/embedded: embed_amd64.go / embed_arm64.go pick the payload
// via build tags at compile time), so no arch selection happens here.
func shimPayload() []byte {
	return shimBytes()
}

// EnsureShimIntact re-verifies the on-disk ucd-sh shim at
// <toolsDir>/ucd-sh against the embedded payload InstallShim writes, and
// repairs it if the two differ or the file is missing, reporting whether a
// repair was needed.
//
// Why this exists: ucd-sh is the default shell and keep-alive entrypoint for
// every containerized job step (see InstallShim's doc comment on the
// shared-mount invariant that requires toolsDir to live under wsBase). A
// NATIVE step runs as the agent user with its cwd inside wsBase, so it can
// reach toolsDir by relative traversal (e.g. `cp evil ../../.ucd-tools/ucd-sh`)
// and backdoor the shell of every containerized job that later runs on this
// agent — jobs that specifically chose container isolation to avoid the
// host. The control is repair-on-next-claim: re-verifying before EACH claim
// (see the call in runLoop) detects tampering left by an earlier run and
// repairs it via an atomic same-directory rename (see below) before the next
// claim starts, so tampering cannot persist indefinitely across the agent's
// lifetime.
//
// Repair writes the replacement payload to a temp file in toolsDir (the same
// directory as the shim, so the following rename is same-filesystem and
// therefore atomic) and renames it over the shim path, rather than
// os.WriteFile(shimPath, ...) truncating the existing file in place. Two
// reasons:
//
//  1. ETXTBSY: on Linux, opening a binary for writing while ANY process is
//     currently executing it fails with ETXTBSY. With MaxConcurrent > 1,
//     another slot's claim pod holds this exact shim open via the live
//     /.ucd bind mount (its pause keep-alive, or a step exec) for the pod's
//     whole lifetime — so exactly when repair is most needed (concurrent
//     slots, one just tampered), an in-place O_TRUNC write would fail with
//     "text file busy". Rename instead swaps the directory entry: it does
//     not require the target inode to be unreferenced, so it succeeds
//     regardless of who currently has the old file open for exec.
//  2. Torn writes: two slots repairing concurrently against the same
//     O_TRUNC target could interleave, briefly exposing a partial binary
//     (ENOEXEC or exit 127) through the live mount. A rename is a single
//     atomic directory-entry swap, so a concurrent reader always sees either
//     the fully-old or fully-new file, never a partial one.
//
// What this does NOT give: already-running containers keep executing the
// OLD inode until they restart. Rename does not — cannot — reach into a
// process that already has the old file mapped/open; POSIX only guarantees
// the directory entry updates atomically, not that existing file handles are
// invalidated. That is inherent to repairing a live bind mount, not a defect
// here: a native step in one slot that tampers with the on-disk shim mid-run
// is still immediately visible to an isolated job already running in
// another slot, on that job's very next ucd-sh invocation, and this check
// only runs at the START of a new claim, never against claims already in
// flight. Closing that window needs a check independent of claim cadence
// (e.g. periodic re-verification, or verifying before each container-step
// exec rather than each claim); see the design doc's residual/follow-up
// note.
//
// This is best-effort hardening, not the primary control: a failure to read
// or repair the shim is reported to the caller but must never fail the run
// (see runLoop, which logs and continues on error). This function also does
// no locking of its own and, with MaxConcurrent > 1, is now called
// concurrently from every slot against the same file; that is currently
// benign only because every caller writes the identical embedded payload,
// and the rename-based repair below is safe against concurrent repairers by
// construction (each writes its own temp file; the last rename to land
// wins, and it lands the same bytes every other caller would have written).
func EnsureShimIntact(toolsDir string) (repaired bool, err error) {
	shimPath := filepath.Join(toolsDir, "ucd-sh")
	want := shimPayload()
	if len(want) == 0 {
		// A working, intact shim on disk must never be classified "not
		// intact" and truncated to zero bytes because the embedded payload
		// this process was built with is itself empty — that would turn a
		// functioning agent into one that repairs every shim into garbage on
		// its very next claim. InstallShim already refuses to start in this
		// case; this is defense in depth for any path that reaches
		// EnsureShimIntact without having gone through InstallShim first.
		return false, fmt.Errorf("ucd-sh shim payload is empty (0 bytes): refusing to repair %s — this agent binary was built with an empty internal/shim/embedded/ucd-sh (run `go generate ./internal/shim/embedded/` and rebuild)", shimPath)
	}
	got, readErr := os.ReadFile(shimPath)
	intact := readErr == nil && bytes.Equal(got, want)
	if readErr != nil && !os.IsNotExist(readErr) {
		return false, fmt.Errorf("read shim %s: %w", shimPath, readErr)
	}
	if !intact {
		if err := repairShim(toolsDir, shimPath, want); err != nil {
			return false, err
		}
	}
	// Tighten to read-only where the platform allows, on every check (not
	// just on repair): repairShim below already writes the temp file at
	// 0o555 before the rename, so this is a no-op immediately after a
	// repair and only matters if something else loosened the mode since.
	// Not the primary control — the agent user may own the file regardless,
	// so this is defense-in-depth — and a failure here is best-effort and
	// never fatal.
	_ = os.Chmod(shimPath, 0o555)
	return !intact, nil
}

// repairShim writes want to a fresh temp file created in toolsDir (same
// directory as shimPath, so the rename below is guaranteed same-filesystem)
// and atomically renames it over shimPath. See EnsureShimIntact's doc
// comment for why this replaces a straightforward os.WriteFile(shimPath,
// ...): it sidesteps ETXTBSY against an already-executing shim and closes
// the torn-write window between concurrent repairers. The temp file is
// cleaned up on every error path so a failed repair never leaves debris in
// toolsDir.
func repairShim(toolsDir, shimPath string, want []byte) error {
	if err := writeShimAtomic(toolsDir, shimPath, want, 0o555); err != nil {
		return fmt.Errorf("repair shim %s: %w", shimPath, err)
	}
	return nil
}

// writeShimAtomic writes want to a fresh temp file in toolsDir, sets its final
// mode, and atomically renames it over shimPath. Both InstallShim and
// repairShim go through it so they can never drift: the rename replaces
// shimPath regardless of the existing file's mode (a shim EnsureShimIntact has
// tightened to 0o555 would block an in-place write), needs only toolsDir
// writable, and sidesteps ETXTBSY against an already-executing shim. The mode
// is set on the temp file BEFORE the rename so the file that lands at shimPath
// already has its intended permissions the instant it appears — no window where
// it is briefly more permissive. The temp file is cleaned up on every error
// path so a failed write never leaves debris in toolsDir.
func writeShimAtomic(toolsDir, shimPath string, want []byte, mode os.FileMode) error {
	tmp, err := os.CreateTemp(toolsDir, "ucd-sh.tmp*")
	if err != nil {
		return fmt.Errorf("create temp shim in %s: %w", toolsDir, err)
	}
	tmpPath := tmp.Name()
	succeeded := false
	defer func() {
		if !succeeded {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmp.Write(want); err != nil {
		tmp.Close()
		return fmt.Errorf("write temp shim %s: %w", tmpPath, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp shim %s: %w", tmpPath, err)
	}
	if err := os.Chmod(tmpPath, mode); err != nil {
		return fmt.Errorf("chmod temp shim %s: %w", tmpPath, err)
	}
	if err := renameOverExisting(tmpPath, shimPath); err != nil {
		return fmt.Errorf("write shim %s: %w", shimPath, err)
	}
	succeeded = true
	return nil
}

// renameOverExisting renames src to dst, working around a Windows-specific
// gap: POSIX rename(2) always atomically replaces an existing dst
// regardless of open readers/executors (the exact property repairShim
// relies on to avoid ETXTBSY), but os.Rename on Windows can fail with the
// destination already present — e.g. if some other handle has it open
// non-shared. Try the direct rename first (this is the common, and on
// POSIX the only, path); only on Windows, if that fails, fall back to
// removing the destination and retrying. That fallback is best-effort and
// no longer atomic against a concurrent reader — but it only runs on a
// platform where the atomic path already isn't guaranteed by the OS, so it
// makes the best of what Windows offers rather than regressing anything.
func renameOverExisting(src, dst string) error {
	if err := os.Rename(src, dst); err != nil {
		if runtime.GOOS != "windows" {
			return err
		}
		if rmErr := os.Remove(dst); rmErr != nil && !os.IsNotExist(rmErr) {
			return err
		}
		if err := os.Rename(src, dst); err != nil {
			return err
		}
	}
	return nil
}
