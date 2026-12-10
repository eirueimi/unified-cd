package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/eirueimi/unified-cd/internal/agentid"
	"github.com/eirueimi/unified-cd/internal/headercmd"
	"gopkg.in/yaml.v3"
)

// DefaultAgentCredentialFile returns the default persistent refresh-credential
// path for an agent whose canonical ID is id:
// $HOME/.unified-cd/<id>/credential.json. It is used when no credential file is
// configured via flag, env, or the config file. The agent ID is part of the
// path so multiple agents sharing a host (and $HOME) never share a credential
// file. An ID is required to derive this path.
func DefaultAgentCredentialFile(id string) (string, error) {
	if strings.TrimSpace(id) == "" {
		return "", fmt.Errorf("agent ID is required to derive the default credential file path")
	}
	if err := agentid.ValidatePortable(id); err != nil {
		return "", err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory for default credential file: %w", err)
	}
	return filepath.Join(home, ".unified-cd", id, "credential.json"), nil
}

// DiscoverDefaultAgentCredentialFile finds the only ID-scoped default
// credential file, if one exists.
func DiscoverDefaultAgentCredentialFile() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory for default credential discovery: %w", err)
	}
	return discoverAgentCredentialFile(filepath.Join(home, ".unified-cd"))
}

func discoverAgentCredentialFile(root string) (string, error) {
	entries, err := os.ReadDir(root)
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read default agent credential directory: %w", err)
	}
	var candidates []string
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		path := filepath.Join(root, entry.Name(), "credential.json")
		if _, err := os.Stat(path); err == nil {
			if err := agentid.ValidatePortable(entry.Name()); err != nil {
				return "", err
			}
			candidates = append(candidates, path)
		} else if !os.IsNotExist(err) {
			return "", fmt.Errorf("inspect default agent credential file: %w", err)
		}
	}
	switch len(candidates) {
	case 0:
		return "", nil
	case 1:
		return candidates[0], nil
	default:
		return "", fmt.Errorf("multiple default agent credential files found; set --id or --credential-file")
	}
}

// AgentConfig holds all configuration for the agent binary.
// Populated from a YAML file via LoadAgent; zero-value fields mean "not set".
type AgentConfig struct {
	Server string `yaml:"server"`
	// AllowInsecureHTTP permits an http:// controller URL for a non-loopback
	// host. By default the agent refuses it because the enrollment token and
	// the refresh/access credentials would cross the network in cleartext.
	// Env: UNIFIED_ALLOW_INSECURE_HTTP.
	AllowInsecureHTTP   bool   `yaml:"allowInsecureHTTP"`
	CredentialFile      string `yaml:"credentialFile"`
	EnrollmentTokenFile string `yaml:"enrollmentTokenFile"`
	// EnrollmentToken is a one-time secret and is intentionally not a YAML
	// field: it is populated only from the --enrollment-token flag, the
	// UNIFIED_AGENT_ENROLLMENT_TOKEN env var, or stdin, never from a
	// persisted config file.
	EnrollmentToken string `yaml:"-"`
	// EnrollmentProvider selects cloud instance-identity enrollment (aws, gcp
	// or azure). EnrollmentPolicy names the controller enrollment policy and
	// EnrollmentAudience the audience the identity proof is issued for.
	// Env: UNIFIED_AGENT_ENROLLMENT_PROVIDER, UNIFIED_AGENT_ENROLLMENT_POLICY,
	// UNIFIED_AGENT_ENROLLMENT_AUDIENCE.
	EnrollmentProvider string   `yaml:"enrollmentProvider"`
	EnrollmentPolicy   string   `yaml:"enrollmentPolicy"`
	EnrollmentAudience string   `yaml:"enrollmentAudience"`
	ID                 string   `yaml:"id"`
	Labels             []string `yaml:"labels"`
	ExposeEnv          []string `yaml:"exposeEnv"`
	// CacheEndpoint, CacheKey, CacheSecret and CacheBucket are the removed
	// host-agent cache store settings. They are still read so that startup
	// can refuse them (see RefuseOldCacheStoreSettings); they have no effect.
	CacheEndpoint string `yaml:"cacheEndpoint"`
	CacheKey      string `yaml:"cacheKey"`
	CacheSecret   string `yaml:"cacheSecret"`
	CacheBucket   string `yaml:"cacheBucket"`
	// ObjectTransfer selects how the agent moves artifact and cache archives:
	// "direct" (default) uses presigned URLs the controller issues and talks to
	// the object store itself; "controller" streams every transfer through the
	// controller, for agents that cannot reach the store endpoint.
	// Env: UNIFIED_OBJECT_TRANSFER.
	ObjectTransfer string `yaml:"objectTransfer"`
	MaxConcurrent  int    `yaml:"maxConcurrent"`
	// MaxDetachedConcurrent caps how many detached (spec.detached) runs this
	// agent claims concurrently, from a pool separate from MaxConcurrent.
	// 0 / unset -> the agent applies the default (16), so detached jobs are
	// claimable out of the box; a negative value disables detached hosting on
	// this agent; a positive value is the cap.
	MaxDetachedConcurrent int           `yaml:"maxDetachedConcurrent"`
	CleanWorkspace        bool          `yaml:"cleanWorkspace"`
	WorkspaceDir          string        `yaml:"workspaceDir"`
	DrainTimeout          time.Duration `yaml:"drainTimeout"`

	// FinallyTimeout bounds each of a run's post-DAG cleanup phases: the
	// `spec.finally` pipeline, and each of the two `post:`/`cache:` hook
	// drains. Those phases deliberately ignore run cancellation, which also
	// discards the job-level `spec.timeoutMinutes` deadline — this is the
	// ceiling that replaces it, so a wedged cleanup step cannot pin the agent
	// slot forever. Unset or non-positive falls back to
	// agent.DefaultFinallyBudget (10m). Env: UNIFIED_AGENT_FINALLY_TIMEOUT.
	FinallyTimeout time.Duration `yaml:"finallyTimeout"`

	// DisableNative stops the agent from advertising or running native (host
	// process, no isolation) jobs. Default false: native allowed. Env:
	// UNIFIED_AGENT_DISABLE_NATIVE (true|false).
	DisableNative bool `yaml:"disableNative"`

	PauseImage  string `yaml:"pauseImage"`
	RunnerImage string `yaml:"runnerImage"`

	// PodPullTimeout bounds the image-pull step of an isolated claim pod;
	// PodStartTimeout bounds creating and starting the pod's containers after
	// the pull. Unset or non-positive means the agent defaults (30m / 5m).
	// Host-only. Env: UNIFIED_AGENT_POD_PULL_TIMEOUT,
	// UNIFIED_AGENT_POD_START_TIMEOUT.
	PodPullTimeout  time.Duration `yaml:"podPullTimeout"`
	PodStartTimeout time.Duration `yaml:"podStartTimeout"`

	// PoolIdleTimeout is how long an idle pooled claim pod
	// (podTemplate.reuse: true) is kept before it is removed; PoolMaxIdle caps
	// the idle pods the agent holds. Pointers, so that an explicit 0 (never
	// evict by age / pooling off) is told apart from unset: nil means the
	// defaults, 30m and 4 (PoolIdleTimeoutOrDefault, PoolMaxIdleOrDefault).
	// Host-only. Env: UNIFIED_AGENT_POOL_IDLE_TIMEOUT,
	// UNIFIED_AGENT_POOL_MAX_IDLE.
	PoolIdleTimeout *time.Duration `yaml:"poolIdleTimeout"`
	PoolMaxIdle     *int           `yaml:"poolMaxIdle"`

	// MinFreeDisk is the minimum free space required on the workspace
	// filesystem for the host agent to keep claiming runs: a percentage
	// ("1%"), a size ("10GiB"), a byte count, or 0/"off" to disable. Unset
	// means the default (see DefaultDiskThreshold). Host-only: k8s agents use
	// pod volumes.
	MinFreeDisk DiskThreshold `yaml:"minFreeDisk"`

	// WorkspaceRetentionDays is the age (in days) after which an inactive
	// per-job workspace directory (working<slot>/<job>) becomes eligible
	// for removal by the opt-in workspace GC. Zero (the default) disables
	// the GC entirely. A workspace is emptied before and after every run, so
	// the GC only reclaims what an agent crash left behind; it is an explicit
	// opt-in. Host-only.
	WorkspaceRetentionDays int `yaml:"workspaceRetentionDays"`

	// Headers are extra "Name: value" headers sent on every request to the
	// controller (never to other hosts such as cloud metadata servers or
	// presigned object-store URLs), for a controller behind an authenticating
	// proxy. HeaderCommands run a command whose output becomes a header value
	// (for example a Google IAP ID token). Host-only and file-only: no flag or
	// env var, so a credential never lands in a process listing.
	Headers        []string            `yaml:"headers"`
	HeaderCommands []headercmd.Command `yaml:"headerCommands"`
}

// errVolumesKeyRemoved is returned for a host agent config file that still has
// a top-level "volumes" key. Volumes are declared on the controller now.
var errVolumesKeyRemoved = errors.New(`agent config: "volumes" is no longer supported; declare volumes on the controller with kind: AgentVolume (see docs/operator-manual/migrations/2026-11-18-controller-declared-volumes.md)`)

// VolumeConfig is a legacy declaration of one named volume. No agent reads it
// from a config file any more (both reject a "volumes" key, see
// errVolumesKeyRemoved): volumes are AgentVolume resources the controller
// delivers. Only the host agent's tests still build their volume sets with it.
// Name and Mode are the contract a job sees; Size and StorageClassName were the
// operator-only implementation.
type VolumeConfig struct {
	// Name is what jobs refer to. It is a single path segment: the default
	// Path is derived from it.
	Name string `yaml:"name"`
	// Mode is "exclusive" (at most one run on this agent holds the volume at a
	// time) or "shared" (any number of runs may hold it; unified-cd makes no
	// write-safety guarantee).
	Mode string `yaml:"mode"`
	// Path is ignored (volumes live at <workspaceDir>/volumes/<name> on a
	// host agent).
	Path string `yaml:"path"`
	// Size is a capacity such as "200Gi". The host agent does not use it
	// (it is not measured against or enforced). Required by the Kubernetes
	// agent, which provisions a PVC of this size.
	Size string `yaml:"size"`
	// StorageClassName selects the PVC's StorageClass. Kubernetes agent only;
	// ignored by the host agent.
	StorageClassName string `yaml:"storageClassName"`
}

// LoadAgent reads a YAML config file and returns an AgentConfig.
// Unknown fields are rejected.
func LoadAgent(path string) (*AgentConfig, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open agent config: %w", err)
	}
	defer f.Close()

	raw, err := io.ReadAll(f)
	if err != nil {
		return nil, fmt.Errorf("read agent config %s: %w", path, err)
	}
	// Checked before the strict decode, whose generic "field volumes not found"
	// would not tell the operator where volumes went. Any value counts: a list
	// with entries, an empty list, or a bare key.
	var top map[string]yaml.Node
	if yaml.Unmarshal(raw, &top) == nil {
		if _, ok := top["volumes"]; ok {
			return nil, errVolumesKeyRemoved
		}
	}

	var cfg AgentConfig
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("parse agent config %s: %w", path, err)
	}
	if err := validateAgentHeaders(&cfg); err != nil {
		return nil, fmt.Errorf("agent config %s: %w", path, err)
	}
	return &cfg, nil
}

// validateAgentHeaders checks the headers and headerCommands settings: static
// headers parse and avoid reserved names, the command list is valid, and every
// command's executable is on PATH, so a typo fails at startup instead of on the
// first request.
func validateAgentHeaders(cfg *AgentConfig) error {
	static, err := headercmd.ParseStatic(cfg.Headers)
	if err != nil {
		return fmt.Errorf("headers: %w", err)
	}
	for _, h := range static {
		if err := headercmd.ValidateStaticName(h.Name); err != nil {
			return fmt.Errorf("headers: %w", err)
		}
	}
	if err := headercmd.Validate(cfg.HeaderCommands); err != nil {
		return err
	}
	for i, c := range cfg.HeaderCommands {
		if _, err := exec.LookPath(c.Command[0]); err != nil {
			return fmt.Errorf("headerCommands[%d] (%s): command %q not found", i, c.Header, c.Command[0])
		}
	}
	return nil
}

// AgentEffective resolves the effective configuration from env vars and an
// optional YAML file. The returned struct is used as flag defaults so that
// explicit CLI flags can override both env vars and the config file.
//
// Priority (lowest to highest): env vars → config file → CLI flags.
func AgentEffective(filePath string) (*AgentConfig, error) {
	eff := &AgentConfig{
		Server:              os.Getenv("UNIFIED_SERVER"),
		AllowInsecureHTTP:   envBool("UNIFIED_ALLOW_INSECURE_HTTP"),
		CredentialFile:      os.Getenv("UNIFIED_AGENT_CREDENTIAL_FILE"),
		EnrollmentTokenFile: os.Getenv("UNIFIED_AGENT_ENROLLMENT_TOKEN_FILE"),
		EnrollmentToken:     os.Getenv("UNIFIED_AGENT_ENROLLMENT_TOKEN"),
		EnrollmentProvider:  os.Getenv("UNIFIED_AGENT_ENROLLMENT_PROVIDER"),
		EnrollmentPolicy:    os.Getenv("UNIFIED_AGENT_ENROLLMENT_POLICY"),
		EnrollmentAudience:  os.Getenv("UNIFIED_AGENT_ENROLLMENT_AUDIENCE"),
		ID:                  os.Getenv("UNIFIED_AGENT_ID"),
		CacheEndpoint:       os.Getenv("UNIFIED_CACHE_ENDPOINT"),
		CacheKey:            os.Getenv("UNIFIED_CACHE_KEY"),
		CacheSecret:         os.Getenv("UNIFIED_CACHE_SECRET"),
		CacheBucket:         os.Getenv("UNIFIED_CACHE_BUCKET"),
		WorkspaceDir:        os.Getenv("UNIFIED_AGENT_WORKSPACE_DIR"),
		ObjectTransfer:      os.Getenv("UNIFIED_OBJECT_TRANSFER"),
	}
	if labelsEnv := os.Getenv("UNIFIED_AGENT_LABELS"); labelsEnv != "" {
		for _, l := range strings.Split(labelsEnv, ",") {
			if l = strings.TrimSpace(l); l != "" {
				eff.Labels = append(eff.Labels, l)
			}
		}
	}
	if exposeEnvStr := os.Getenv("UNIFIED_AGENT_EXPOSE_ENV"); exposeEnvStr != "" {
		for _, e := range strings.Split(exposeEnvStr, ",") {
			if e = strings.TrimSpace(e); e != "" {
				eff.ExposeEnv = append(eff.ExposeEnv, e)
			}
		}
	}
	if minFreeDiskEnv := os.Getenv("UNIFIED_AGENT_MIN_FREE_DISK"); minFreeDiskEnv != "" {
		v, err := ParseDiskThreshold(minFreeDiskEnv)
		if err != nil {
			return nil, fmt.Errorf("UNIFIED_AGENT_MIN_FREE_DISK: %w", err)
		}
		eff.MinFreeDisk = v
	}
	if retentionEnv := os.Getenv("UNIFIED_AGENT_WORKSPACE_RETENTION_DAYS"); retentionEnv != "" {
		if v, err := strconv.Atoi(retentionEnv); err == nil {
			eff.WorkspaceRetentionDays = v
		}
	}
	if v := os.Getenv("UNIFIED_AGENT_MAX_DETACHED"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			eff.MaxDetachedConcurrent = n
		}
	}
	if v := os.Getenv("UNIFIED_AGENT_DISABLE_NATIVE"); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			eff.DisableNative = b
		}
	}
	if v := os.Getenv("UNIFIED_AGENT_FINALLY_TIMEOUT"); v != "" {
		// Unparseable is ignored rather than fatal, matching every other
		// duration/numeric env override above: the agent falls back to the
		// built-in 10m ceiling instead of refusing to start.
		if d, err := time.ParseDuration(v); err == nil {
			eff.FinallyTimeout = d
		}
	}

	// Unparseable values are ignored (the agent falls back to its defaults),
	// like the other duration env overrides above.
	if v := os.Getenv("UNIFIED_AGENT_POD_PULL_TIMEOUT"); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			eff.PodPullTimeout = d
		}
	}
	if v := os.Getenv("UNIFIED_AGENT_POD_START_TIMEOUT"); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			eff.PodStartTimeout = d
		}
	}

	if v := os.Getenv("UNIFIED_AGENT_POOL_IDLE_TIMEOUT"); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			if d < 0 {
				return nil, fmt.Errorf("UNIFIED_AGENT_POOL_IDLE_TIMEOUT %q: must not be negative (0 never evicts by age)", v)
			}
			eff.PoolIdleTimeout = &d
		}
	}
	if v := os.Getenv("UNIFIED_AGENT_POOL_MAX_IDLE"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			if n < 0 {
				return nil, fmt.Errorf("UNIFIED_AGENT_POOL_MAX_IDLE %q: must not be negative (0 disables pooling)", v)
			}
			eff.PoolMaxIdle = &n
		}
	}

	if filePath == "" {
		return eff, nil
	}

	file, err := LoadAgent(filePath)
	if err != nil {
		return nil, err
	}
	if file.Server != "" {
		eff.Server = file.Server
	}
	if file.AllowInsecureHTTP {
		eff.AllowInsecureHTTP = true
	}
	if file.CredentialFile != "" {
		eff.CredentialFile = file.CredentialFile
	}
	if file.EnrollmentTokenFile != "" {
		eff.EnrollmentTokenFile = file.EnrollmentTokenFile
	}
	if file.EnrollmentProvider != "" {
		eff.EnrollmentProvider = file.EnrollmentProvider
	}
	if file.EnrollmentPolicy != "" {
		eff.EnrollmentPolicy = file.EnrollmentPolicy
	}
	if file.EnrollmentAudience != "" {
		eff.EnrollmentAudience = file.EnrollmentAudience
	}
	if file.ID != "" {
		eff.ID = file.ID
	}
	if len(file.Labels) > 0 {
		eff.Labels = file.Labels
	}
	if len(file.ExposeEnv) > 0 {
		eff.ExposeEnv = file.ExposeEnv
	}
	if file.CacheEndpoint != "" {
		eff.CacheEndpoint = file.CacheEndpoint
	}
	if file.CacheKey != "" {
		eff.CacheKey = file.CacheKey
	}
	if file.CacheSecret != "" {
		eff.CacheSecret = file.CacheSecret
	}
	if file.CacheBucket != "" {
		eff.CacheBucket = file.CacheBucket
	}
	if file.ObjectTransfer != "" {
		eff.ObjectTransfer = file.ObjectTransfer
	}
	if eff.ObjectTransfer == "" {
		eff.ObjectTransfer = ObjectTransferDirect
	}
	if file.MaxConcurrent != 0 {
		eff.MaxConcurrent = file.MaxConcurrent
	}
	if file.MaxDetachedConcurrent != 0 {
		eff.MaxDetachedConcurrent = file.MaxDetachedConcurrent
	}
	if file.DisableNative {
		eff.DisableNative = true
	}
	if file.CleanWorkspace {
		eff.CleanWorkspace = true
	}
	if file.WorkspaceDir != "" {
		eff.WorkspaceDir = file.WorkspaceDir
	}
	if file.DrainTimeout != 0 {
		eff.DrainTimeout = file.DrainTimeout
	}
	if file.FinallyTimeout != 0 {
		eff.FinallyTimeout = file.FinallyTimeout
	}
	if file.PauseImage != "" {
		eff.PauseImage = file.PauseImage
	}
	if file.RunnerImage != "" {
		eff.RunnerImage = file.RunnerImage
	}
	if file.PodPullTimeout != 0 {
		eff.PodPullTimeout = file.PodPullTimeout
	}
	if file.PodStartTimeout != 0 {
		eff.PodStartTimeout = file.PodStartTimeout
	}
	if file.PoolIdleTimeout != nil {
		if *file.PoolIdleTimeout < 0 {
			return nil, fmt.Errorf("agent config: poolIdleTimeout %s must not be negative (0 never evicts by age)", *file.PoolIdleTimeout)
		}
		eff.PoolIdleTimeout = file.PoolIdleTimeout
	}
	if file.PoolMaxIdle != nil {
		if *file.PoolMaxIdle < 0 {
			return nil, fmt.Errorf("agent config: poolMaxIdle %d must not be negative (0 disables pooling)", *file.PoolMaxIdle)
		}
		eff.PoolMaxIdle = file.PoolMaxIdle
	}
	if file.MinFreeDisk.Set {
		eff.MinFreeDisk = file.MinFreeDisk
	}
	if file.WorkspaceRetentionDays != 0 {
		eff.WorkspaceRetentionDays = file.WorkspaceRetentionDays
	}
	eff.Headers = file.Headers
	eff.HeaderCommands = file.HeaderCommands
	return eff, nil
}

// Defaults of the host agent's claim-pod pool.
const (
	DefaultPoolIdleTimeout = 30 * time.Minute
	DefaultPoolMaxIdle     = 4
)

// PoolIdleTimeoutOrDefault is PoolIdleTimeout, or 30m when unset. An explicit 0
// stays 0 (never evict by age).
func (a *AgentConfig) PoolIdleTimeoutOrDefault() time.Duration {
	if a.PoolIdleTimeout == nil {
		return DefaultPoolIdleTimeout
	}
	return *a.PoolIdleTimeout
}

// PoolMaxIdleOrDefault is PoolMaxIdle, or 4 when unset. An explicit 0 stays 0
// (pooling off).
func (a *AgentConfig) PoolMaxIdleOrDefault() int {
	if a.PoolMaxIdle == nil {
		return DefaultPoolMaxIdle
	}
	return *a.PoolMaxIdle
}

// LabelsString returns Labels as a comma-separated string for use as a flag default.
func (c *AgentConfig) LabelsString() string {
	return strings.Join(c.Labels, ",")
}

// ValidateAgentServer checks the controller URL a host agent was given. https
// is always accepted; http is accepted only for a loopback host or when
// allowInsecureHTTP is set, because the enrollment token and the agent's
// credentials are sent to this URL.
func ValidateAgentServer(server string, allowInsecureHTTP bool) error {
	u, err := url.Parse(server)
	if err != nil || u.Scheme == "" || u.Hostname() == "" {
		return fmt.Errorf("server must be an absolute URL, got %q", server)
	}
	switch u.Scheme {
	case "https":
		return nil
	case "http":
		if allowInsecureHTTP || IsLoopbackHost(u.Hostname()) {
			return nil
		}
		return fmt.Errorf("server %q uses plain http, which would send agent credentials unencrypted; use https:// or pass --allow-insecure-http (env UNIFIED_ALLOW_INSECURE_HTTP, config allowInsecureHTTP) to accept the risk", server)
	}
	return fmt.Errorf("server must use https:// (or http:// with --allow-insecure-http), got scheme %q", u.Scheme)
}

// IsLoopbackHost reports whether host (as url.URL.Hostname returns it) names
// the local machine: "localhost" (any case, optional trailing dot) or a
// loopback IP address. Shared by the host and Kubernetes agents.
func IsLoopbackHost(host string) bool {
	host = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// Values of the objectTransfer setting.
const (
	ObjectTransferDirect     = "direct"
	ObjectTransferController = "controller"
)

// ValidateObjectTransfer checks the objectTransfer setting. An empty value is
// the default, direct.
func ValidateObjectTransfer(v string) error {
	switch v {
	case "", ObjectTransferDirect, ObjectTransferController:
		return nil
	}
	return fmt.Errorf("objectTransfer: must be %q or %q, got %q", ObjectTransferDirect, ObjectTransferController, v)
}

// ErrOldCacheStoreSettings is returned at startup when any of the removed
// cache store settings (flags, env vars or config keys) is set.
var ErrOldCacheStoreSettings = errors.New("agent config: the cache store flags (--cache-endpoint, --cache-key, --cache-secret, --cache-bucket) are no longer supported; caches use controller-issued URLs (see docs/operator-manual/migrations/2026-11-20-run-scoped-object-access.md)")

// RefuseOldCacheStoreSettings returns ErrOldCacheStoreSettings when any of the
// four removed cache store settings is non-empty. The values are the effective
// ones (env, then config file, then flag).
func RefuseOldCacheStoreSettings(endpoint, key, secret, bucket string) error {
	if endpoint != "" || key != "" || secret != "" || bucket != "" {
		return ErrOldCacheStoreSettings
	}
	return nil
}
