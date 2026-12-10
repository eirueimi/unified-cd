package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/eirueimi/unified-cd/internal/agent"
	"github.com/eirueimi/unified-cd/internal/config"
)

// defaultRunnerImage is the default primary container image for isolated jobs
// that do not supply their own podTemplate job container.
//
// It is derived from the agent's own stamped version (agent.VersionedImage), so
// an agent of release vX.Y.Z pulls the runner published alongside it. It is
// deliberately NOT digest-pinned: a digest of an image built from this
// repository can only be recorded in a commit made after the image is pushed,
// so a pin could only ever name the PREVIOUS release's runner and would need a
// manual rotation on every release. Operators who need an immutable reference
// set runnerImage explicitly to a digest. A build that carries no release
// version (a plain `go build`, a `make` build) falls back to :latest.
func defaultRunnerImage() string {
	return agent.DefaultRunnerImage()
}

// defaultPauseImage is DELIBERATELY the odd one out: it stays pinned to a
// digest while the unified-cd images above are version-derived. Do not "make it
// consistent". busybox is a third-party image with no unified-cd release
// identity, so there is no release it could be in lockstep with and no version
// to derive a tag from; nothing in this tree is published together with it, and
// so there is no per-release rotation chore attached to it. The digest costs
// nothing here (it is a stable, externally published reference, changed only
// when busybox itself is deliberately bumped) and keeps a mutable tag from
// letting a registry compromise run code in the pause container of every claim
// pod. Dropping it would be a supply-chain posture change that buys nothing.
// TestDefaultPauseImageStaysDigestPinned catches the digest being dropped and
// the image being made version-derived; a deliberate busybox digest bump
// passes it, as it should.
const defaultPauseImage = "busybox:1.36@sha256:73aaf090f3d85aa34ee199857f03fa3a95c8ede2ffd4cc2cdb5b94e566b11662"

// orDefault returns s if it is non-empty, otherwise def. Used to give
// image flags a built-in default when neither env, config file, nor an
// explicit flag supplied one.
func orDefault(s, def string) string {
	if s != "" {
		return s
	}
	return def
}

func main() {
	// --version answers before anything else so it works in an image with no
	// config file and no controller to register against: the version the
	// agent reports to the controller is the same string.
	if config.VersionRequested(os.Args[1:]) {
		fmt.Println(agent.Version)
		return
	}

	// Pre-scan os.Args for -f so we can load the config file before defining
	// other flags. This gives priority: env vars → config file → CLI flags.
	configFile := config.FindFlag(os.Args[1:], "f")
	if configFile == "" {
		if _, err := os.Stat("unified-agent.yaml"); err == nil {
			configFile = "unified-agent.yaml"
		}
	}

	eff, err := config.AgentEffective(configFile)
	if err != nil {
		slog.Error("config file", "error", err)
		os.Exit(1)
	}

	// Register flags with merged (env+file) defaults. Explicit flags override.
	f := flag.String("f", configFile, "config file path (YAML) (default: unified-agent.yaml if exists)")
	// Handled by the pre-scan above; registered so it appears in -h output
	// and doesn't trip "flag provided but not defined".
	_ = flag.Bool("version", false, "print the agent version and exit")
	server := flag.String("server", eff.Server, "master base URL (https://, or http:// only for loopback or with --allow-insecure-http)")
	allowInsecureHTTP := flag.Bool("allow-insecure-http", eff.AllowInsecureHTTP, "allow an http:// controller URL for a non-loopback host; credentials then cross the network unencrypted (env: UNIFIED_ALLOW_INSECURE_HTTP)")
	credentialFile := flag.String("credential-file", eff.CredentialFile, "path to persistent VM refresh credentials (env: UNIFIED_AGENT_CREDENTIAL_FILE)")
	enrollmentTokenFile := flag.String("enrollment-token-file", eff.EnrollmentTokenFile, "path to one-time enrollment token (env: UNIFIED_AGENT_ENROLLMENT_TOKEN_FILE)")
	enrollmentToken := flag.String("enrollment-token", eff.EnrollmentToken, "one-time enrollment token value; use - to read from stdin (env: UNIFIED_AGENT_ENROLLMENT_TOKEN)")
	// id is optional: when omitted, the effective agent ID is resolved at
	// startup from the enrollment response or persisted credential (see
	// EnsureIdentity below) rather than defaulting to the hostname.
	id := flag.String("id", eff.ID, "agent ID (optional; defaults to the identity bound to the enrollment token / persisted credential)")
	enrollmentProvider := flag.String("enrollment-provider", eff.EnrollmentProvider, "enroll with a cloud instance identity: aws, gcp or azure; requires --enrollment-policy and --enrollment-audience (env: UNIFIED_AGENT_ENROLLMENT_PROVIDER)")
	enrollmentPolicy := flag.String("enrollment-policy", eff.EnrollmentPolicy, "controller enrollment policy to use with --enrollment-provider (env: UNIFIED_AGENT_ENROLLMENT_POLICY)")
	enrollmentAudience := flag.String("enrollment-audience", eff.EnrollmentAudience, "audience the cloud identity proof is issued for; must match the policy (env: UNIFIED_AGENT_ENROLLMENT_AUDIENCE)")
	labelsStr := flag.String("labels", eff.LabelsString(), "comma-separated agent labels (env: UNIFIED_AGENT_LABELS)")
	exposeEnvStr := flag.String("expose-env", strings.Join(eff.ExposeEnv, ","), "comma-separated environment variable names to expose (env: UNIFIED_AGENT_EXPOSE_ENV)")
	objects := registerObjectSettingsFlags(flag.CommandLine, eff)
	maxConcurrentDefault := eff.MaxConcurrent
	if maxConcurrentDefault == 0 {
		maxConcurrentDefault = 1
	}
	maxConcurrent := flag.Int("max-concurrent", maxConcurrentDefault, "maximum number of runs that can execute concurrently")
	maxDetachedConcurrent := flag.Int("max-detached-concurrent", eff.MaxDetachedConcurrent, "max concurrent detached (spec.detached) runs, separate from --max-concurrent; 0/unset=default 16, negative=off (env: UNIFIED_AGENT_MAX_DETACHED)")
	disableNative := flag.Bool("disable-native", eff.DisableNative, "disable native (host process, no isolation) execution: the agent does not advertise the native capability and fails any native step that still reaches it. Default false (env: UNIFIED_AGENT_DISABLE_NATIVE, config: disableNative)")
	cleanWorkspace := flag.Bool("clean-workspace", eff.CleanWorkspace, "no longer has any effect: an ordinary workspace is always emptied before and after every run, and a volume used as the workspace is never wiped by this flag (only a job's own spec.cleanWorkspace or podTemplate.cleanWorkspace wipes it); kept so existing agent configs still start")
	workspaceDir := flag.String("workspace-dir", eff.WorkspaceDir, "base directory for run workspaces (default: current directory at agent startup) (env: UNIFIED_AGENT_WORKSPACE_DIR)")
	drainTimeout := flag.Duration("drain-timeout", eff.DrainTimeout, "maximum drain wait time after SIGTERM (0=wait indefinitely). Applies to running steps; post-hooks such as cache saves are never cut short by THIS timeout, but they are bounded by --finally-timeout (default 10m) like every other post-DAG cleanup phase")
	finallyTimeout := flag.Duration("finally-timeout", eff.FinallyTimeout, "ceiling on EACH of a run's four post-DAG cleanup phases: the post:/cache: hook drain after the main steps, the spec.finally pipeline, the hook drain after finally, and scope/claim-pod teardown. Per phase, not a shared total, so size a rollout's grace period against 4x this value (40m at the default). 0/unset=default 10m (env: UNIFIED_AGENT_FINALLY_TIMEOUT)")
	logLevel := flag.String("log-level", os.Getenv("UNIFIED_AGENT_LOG_LEVEL"), "log level: debug, info, warn, error (env: UNIFIED_AGENT_LOG_LEVEL)")
	containerRuntime := flag.String("container-runtime", "", "container runtime for runsIn.image steps; empty = auto-detect (docker|podman|nerdctl|wslc). Apple's 'container' is explicit-only (not auto-detected) and cannot run isolated/claim-pod jobs")
	pauseImage := flag.String("pause-image", orDefault(eff.PauseImage, defaultPauseImage), "image for the claim pod's pause (netns-holder) container")
	runnerImage := flag.String("runner-image", orDefault(eff.RunnerImage, defaultRunnerImage()), "default primary container image for isolated jobs without a podTemplate job container")
	podPullTimeout := flag.Duration("pod-pull-timeout", eff.PodPullTimeout, "maximum time for the claim pod's image-pull step (isolated jobs); 0/unset=default 30m (host agent only) (env: UNIFIED_AGENT_POD_PULL_TIMEOUT, config: podPullTimeout)")
	podStartTimeout := flag.Duration("pod-start-timeout", eff.PodStartTimeout, "maximum time to create and start the claim pod's containers after the pull (isolated jobs); 0/unset=default 5m (host agent only) (env: UNIFIED_AGENT_POD_START_TIMEOUT, config: podStartTimeout)")
	poolIdleTimeout := flag.Duration("pool-idle-timeout", eff.PoolIdleTimeoutOrDefault(), "how long an idle pooled claim pod (podTemplate.reuse: true) is kept before it is removed; 0 never evicts by age; default 30m (host agent only; the Kubernetes agent's default differs) (env: UNIFIED_AGENT_POOL_IDLE_TIMEOUT, config: poolIdleTimeout)")
	poolMaxIdle := flag.Int("pool-max-idle", eff.PoolMaxIdleOrDefault(), "maximum idle pooled claim pods the agent keeps; the oldest is removed first; 0 disables pooling; default 4 (host agent only) (env: UNIFIED_AGENT_POOL_MAX_IDLE, config: poolMaxIdle)")
	minFreeDisk := flag.String("min-free-disk", eff.MinFreeDisk.String(), "minimum free space on the workspace filesystem required to keep claiming runs: a percentage of the filesystem (1%), a size (10GiB) or a byte count; 0 disables the check; default 1% (host agent only) (env: UNIFIED_AGENT_MIN_FREE_DISK)")
	workspaceRetentionDays := flag.Int("workspace-retention-days", eff.WorkspaceRetentionDays, "age in days after which an inactive per-job workspace directory becomes eligible for removal by the opt-in workspace GC; 0 disables it (default; workspaces are already emptied around every run, so this only reclaims what an agent crash left behind) (host agent only) (env: UNIFIED_AGENT_WORKSPACE_RETENTION_DAYS)")
	flag.Parse()
	_ = f // registered to prevent "flag provided but not defined" error

	if *poolIdleTimeout < 0 || *poolMaxIdle < 0 {
		slog.Error("invalid pool setting: --pool-idle-timeout and --pool-max-idle must not be negative (0 never evicts by age / disables pooling)",
			"poolIdleTimeout", poolIdleTimeout.String(), "poolMaxIdle", *poolMaxIdle)
		os.Exit(1)
	}
	if err := objects.validate(); err != nil {
		slog.Error(err.Error())
		os.Exit(1)
	}

	minFreeDiskThreshold, err := parseMinFreeDiskFlag(*minFreeDisk)
	if err != nil {
		slog.Error("invalid minimum free disk setting", "error", err)
		os.Exit(1)
	}

	tokenValue := *enrollmentToken
	if tokenValue == "-" {
		b, err := io.ReadAll(os.Stdin)
		if err != nil {
			slog.Error("read enrollment token from stdin", "error", err)
			os.Exit(1)
		}
		tokenValue = strings.TrimSpace(string(b))
	}
	if tokenValue != "" && *enrollmentTokenFile != "" {
		slog.Error("specify only one of --enrollment-token / UNIFIED_AGENT_ENROLLMENT_TOKEN or --enrollment-token-file")
		os.Exit(1)
	}

	level, err := config.ParseLogLevel(*logLevel)
	if err != nil {
		slog.Error("invalid --log-level", "error", err)
		os.Exit(1)
	}
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: level}))
	slog.SetDefault(logger)

	if err := validateCloudEnrollmentFlags(cloudEnrollmentFlags{
		provider: *enrollmentProvider, policy: *enrollmentPolicy, audience: *enrollmentAudience,
		token: tokenValue, tokenFile: *enrollmentTokenFile, credentialFile: *credentialFile, id: *id,
	}); err != nil {
		slog.Error(err.Error())
		os.Exit(1)
	}

	if *server == "" {
		slog.Error("--server is required")
		os.Exit(1)
	}
	if err := config.ValidateAgentServer(*server, *allowInsecureHTTP); err != nil {
		slog.Error("invalid --server", "error", err)
		os.Exit(1)
	}
	// Headers and header commands are file-only settings (no flag or env var).
	// The clients are built after the logger is installed so command failures
	// are logged through it.
	controllerHTTP, err := newControllerClients(*server, eff.Headers, eff.HeaderCommands, slog.Default())
	if err != nil {
		slog.Error("invalid headers / headerCommands", "error", err)
		os.Exit(1)
	}
	resolvedWorkspaceDir, err := agent.ResolveWorkspaceDir(*workspaceDir)
	if err != nil {
		slog.Error("resolve workspace directory", "error", err)
		os.Exit(1)
	}

	// InstallShim writes the embedded ucd-sh binary into the agent's tools
	// dir (a ".ucd-tools" subdirectory INSIDE --workspace-dir, so it shares
	// whatever mount makes --workspace-dir visible to a possibly-remote
	// container runtime), which every claim-pod/uses-scope/cleanup
	// container this agent creates afterward bind-mounts read-only at
	// /.ucd. Called here (not inside agent.Run) so unit tests driving
	// Run() directly are unaffected by whether the committed
	// internal/shim/embedded/ucd-sh-<arch> bytes, generated by `go
	// generate`, populated internal/shim/embedded — see agent.InstallShim's
	// doc comment. A zero-byte embed is a hard, actionable startup failure.
	toolsDir, err := agent.InstallShim(resolvedWorkspaceDir)
	if err != nil {
		slog.Error("install ucd-sh shim failed", "error", err)
		os.Exit(1)
	}

	// The volume manager starts empty: the controller delivers the AgentVolumes
	// this agent offers in its heartbeat answers (agent.Agent applies them).
	volumes, err := agent.NewVolumeManager(resolvedWorkspaceDir)
	if err != nil {
		slog.Error("create volume manager", "error", err)
		os.Exit(1)
	}

	var labels []string
	if *labelsStr != "" {
		for _, l := range strings.Split(*labelsStr, ",") {
			if l = strings.TrimSpace(l); l != "" {
				labels = append(labels, l)
			}
		}
	}
	var exposeEnv []string
	if *exposeEnvStr != "" {
		for _, e := range strings.Split(*exposeEnvStr, ",") {
			if e = strings.TrimSpace(e); e != "" {
				exposeEnv = append(exposeEnv, e)
			}
		}
	}

	// The agent is created before its identity is known so cloud enrollment can
	// ask it which capabilities it advertises (the same set Run registers); ID,
	// Labels and Client are filled in once the identity is resolved.
	a := agent.NewWithLabels("", labels, nil)
	a.RuntimePref = *containerRuntime
	a.DisableNative = *disableNative
	// A missing native shell is not fatal: the agent drops the native capability
	// (like --disable-native) and still runs isolated jobs.
	a.NoNativeShell = agent.NativeShellPath() == ""
	a.PauseImage = *pauseImage
	a.RunnerImage = *runnerImage
	a.PodPullTimeout = *podPullTimeout
	a.PodStartTimeout = *podStartTimeout
	a.PoolIdleTimeout = *poolIdleTimeout
	a.PoolMaxIdle = *poolMaxIdle
	a.ToolsDir = toolsDir
	a.WorkspaceDir = resolvedWorkspaceDir

	var cli *agent.Client
	var agentID string
	// Capability detection can run the securityContext probe (up to 90s, and it
	// may pull the pause image), so it happens before the 30s identity budget
	// starts: only the enrollment exchange itself runs under resolveCtx.
	var caps []string
	if *enrollmentProvider != "" {
		caps = a.Capabilities()
	}
	resolveCtx, resolveCancel := context.WithTimeout(context.Background(), 30*time.Second)
	if *enrollmentProvider != "" {
		// Cloud instance-identity enrollment: the controller assigns the
		// agent ID and authorizes the labels, so both come from the source.
		cloudSource, err := agent.NewCloudCredentialSource(agent.CloudCredentialSourceConfig{
			Server: *server, Provider: *enrollmentProvider, Policy: *enrollmentPolicy, Audience: *enrollmentAudience,
			Labels: labels, Capabilities: caps, HTTPClient: controllerHTTP.API,
		})
		if err != nil {
			resolveCancel()
			slog.Error("cloud enrollment", "error", err)
			os.Exit(1)
		}
		if _, err := cloudSource.Token(resolveCtx); err != nil {
			resolveCancel()
			slog.Error("resolve agent identity", "error", err)
			os.Exit(1)
		}
		agentID = cloudSource.AgentID()
		labels = cloudSource.Labels()
		cli = agent.NewClientWithTokenSource(*server, cloudSource, controllerHTTP.API)
	} else {
		source := agent.NewCredentialManager(agent.CredentialManagerConfig{
			Server: *server, AgentID: *id, CredentialFile: *credentialFile, EnrollmentTokenFile: *enrollmentTokenFile, EnrollmentToken: tokenValue,
			HTTPClient: controllerHTTP.API,
		})
		cli = agent.NewClientWithTokenSource(*server, source, controllerHTTP.API)

		// Resolve the effective agent ID before building the run loop. With --id
		// set this is a no-op assertion; with --id omitted it is adopted from the
		// persisted credential (no network call) or, on a genuinely first run,
		// from the enrollment response.
		agentID, err = source.EnsureIdentity(resolveCtx)
		if err != nil {
			resolveCancel()
			slog.Error("resolve agent identity", "error", err)
			os.Exit(1)
		}
	}
	resolveCancel()
	cli.ObjectsHTTP = controllerHTTP.Objects
	slog.Info("agent identity resolved", "agentId", agentID)

	// First SIGINT/SIGTERM begins a graceful shutdown (drain in-flight runs up to
	// DrainTimeout); a second signal forces an immediate shutdown. On the force
	// path, best-effort report the abandoned in-flight runs so the controller
	// fails them immediately instead of waiting for the stuck-run reaper.
	ctx, cancel := agent.ShutdownContext(func() {
		fctx, fcancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer fcancel()
		if n, err := cli.ReconcileRuns(fctx, agentID); err != nil {
			slog.Warn("force shutdown: reconcile runs failed", "error", err)
		} else if n > 0 {
			slog.Warn("force shutdown: reported abandoned in-flight runs", "count", n)
		}
	})
	defer cancel()
	a.ID = agentID
	a.Labels = labels
	a.Client = cli
	a.ExposeEnv = exposeEnv
	a.MaxConcurrent = *maxConcurrent
	a.MaxDetachedConcurrent = *maxDetachedConcurrent
	a.CleanWorkspace = *cleanWorkspace
	a.DrainTimeout = *drainTimeout
	a.MinFreeDisk = minFreeDiskThreshold.OrDefault()
	slog.Info("disk gate: " + minFreeDiskLogValue(minFreeDiskThreshold))
	a.WorkspaceRetentionDays = *workspaceRetentionDays
	a.Volumes = volumes

	// The finally/cleanup-phase ceiling lives on the shared orchestration loop
	// (agent.RunClaim), which both agent binaries call and which has no
	// per-agent config struct of its own — so it is set here, once, before any
	// claim starts. A non-positive value is ignored by RunClaim in favour of
	// agent.DefaultFinallyBudget.
	if *finallyTimeout > 0 {
		agent.FinallyBudget = *finallyTimeout
	}

	cli.SetObjectTransferController(*objects.objectTransfer == config.ObjectTransferController)

	if err := a.Run(ctx); err != nil && ctx.Err() == nil {
		slog.Error("agent run", "error", err)
		os.Exit(1)
	}
}

// removedCacheFlagUsage is the usage of the cache store flags that no longer
// do anything; they stay registered so that an old command line gets the
// explanatory startup error instead of "flag provided but not defined".
const removedCacheFlagUsage = "removed; see docs/operator-manual/migrations/2026-11-20-run-scoped-object-access.md"

// objectSettings are the flags that choose how the agent reaches the object
// store: the objectTransfer mode, and the removed cache store flags.
type objectSettings struct {
	cacheEndpoint, cacheKey, cacheSecret, cacheBucket *string
	objectTransfer                                    *string
}

// registerObjectSettingsFlags registers the object-store flags on fs, with the
// merged env and config-file values as defaults so that an explicit flag
// overrides them and a removed setting is seen wherever it was given.
func registerObjectSettingsFlags(fs *flag.FlagSet, eff *config.AgentConfig) objectSettings {
	return objectSettings{
		cacheEndpoint:  fs.String("cache-endpoint", eff.CacheEndpoint, removedCacheFlagUsage),
		cacheKey:       fs.String("cache-key", eff.CacheKey, removedCacheFlagUsage),
		cacheSecret:    fs.String("cache-secret", eff.CacheSecret, removedCacheFlagUsage),
		cacheBucket:    fs.String("cache-bucket", eff.CacheBucket, removedCacheFlagUsage),
		objectTransfer: fs.String("object-transfer", orDefault(eff.ObjectTransfer, config.ObjectTransferDirect), "how artifacts and caches reach the object store: direct (presigned URLs; the agent must reach the store endpoint) or controller (streamed through the controller) (env: UNIFIED_OBJECT_TRANSFER, config: objectTransfer)"),
	}
}

// validate refuses the removed cache store settings and a bad objectTransfer.
func (o objectSettings) validate() error {
	if err := config.RefuseOldCacheStoreSettings(*o.cacheEndpoint, *o.cacheKey, *o.cacheSecret, *o.cacheBucket); err != nil {
		return err
	}
	return config.ValidateObjectTransfer(*o.objectTransfer)
}

// parseMinFreeDiskFlag parses the effective --min-free-disk value (the flag's
// default is the env/file value, so an explicit flag overrides both). A
// malformed value fails startup rather than silently falling back.
func parseMinFreeDiskFlag(v string) (config.DiskThreshold, error) {
	t, err := config.ParseDiskThreshold(v)
	if err != nil {
		return config.DiskThreshold{}, fmt.Errorf("--min-free-disk: %w", err)
	}
	return t, nil
}

// minFreeDiskLogValue describes the threshold for the startup log line.
func minFreeDiskLogValue(t config.DiskThreshold) string {
	switch {
	case !t.Set:
		return "minFreeDisk=" + config.DefaultDiskThreshold().String() + " (default)"
	case t.Off:
		return "disabled"
	case t.Bytes != 0:
		return fmt.Sprintf("minFreeDisk=%d bytes", t.Bytes)
	default:
		return "minFreeDisk=" + t.String()
	}
}

// cloudEnrollmentFlags carries the effective values that decide whether cloud
// instance-identity enrollment is valid.
type cloudEnrollmentFlags struct {
	provider, policy, audience       string
	token, tokenFile, credentialFile string
	id                               string
}

// validateCloudEnrollmentFlags checks the --enrollment-provider combination.
// With no provider it accepts anything, leaving the existing token and
// credential-file startup path untouched.
func validateCloudEnrollmentFlags(f cloudEnrollmentFlags) error {
	if f.provider == "" {
		return nil
	}
	switch f.provider {
	case "aws", "gcp", "azure":
	default:
		return errors.New("--enrollment-provider must be aws, gcp or azure")
	}
	if f.policy == "" || f.audience == "" {
		return errors.New("--enrollment-provider requires --enrollment-policy and --enrollment-audience")
	}
	if f.token != "" || f.tokenFile != "" || f.credentialFile != "" || f.id != "" {
		return errors.New("--enrollment-provider cannot be combined with --enrollment-token, --enrollment-token-file, --credential-file or --id")
	}
	return nil
}
