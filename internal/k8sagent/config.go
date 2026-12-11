package k8sagent

import (
	"bytes"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	agentlib "github.com/eirueimi/unified-cd/internal/agent"
	"github.com/eirueimi/unified-cd/internal/config"
	"github.com/eirueimi/unified-cd/internal/dsl"
	"gopkg.in/yaml.v3"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/validation"
)

// Config holds the configuration for the Kubernetes agent.
type Config struct {
	Server string `yaml:"server"`
	// AgentID is not a config input (no yaml tag): it is runtime-populated
	// by the Kubernetes enrollment credential source's AgentID() after
	// bootstrap (see cmd/k8s-agent/main.go's bootstrapAgentClient).
	AgentID                 string
	EnrollmentPolicy        string   `yaml:"enrollmentPolicy"`
	AllowInsecureHTTP       bool     `yaml:"allowInsecureHTTP,omitempty"`
	ServiceAccountTokenFile string   `yaml:"serviceAccountTokenFile"`
	Labels                  []string `yaml:"labels"`
	Namespace               string   `yaml:"namespace"`
	PodImage                string   `yaml:"podImage"`
	SidecarImage            string   `yaml:"sidecarImage"`
	// ShimImage is the image the init container that installs the ucd-sh
	// shim onto the /.ucd emptyDir runs (see podbuilder.go's injectUcdShim
	// and docs/superpowers/specs/2026-07-12-step-shell-shim-design.md
	// Component 3). It defaults to the k8s-agent's own image, which ships
	// /ucd-sh at its root (docker/k8s-agent.Dockerfile) — configurable so
	// air-gapped registries can point it at a mirrored copy.
	ShimImage     string `yaml:"shimImage"`
	Kubeconfig    string `yaml:"kubeconfig"`
	MaxConcurrent int    `yaml:"maxConcurrent"`
	// MaxDetachedConcurrent caps concurrent detached (spec.detached) run claims,
	// separate from MaxConcurrent. 0/unset -> default 16; negative -> off; positive
	// -> cap. Same convention as the host agent, so detached jobs are claimable
	// out of the box.
	MaxDetachedConcurrent int    `yaml:"maxDetachedConcurrent"`
	PoolIdleTimeout       string `yaml:"poolIdleTimeout,omitempty"`
	PodStartTimeout       string `yaml:"podStartTimeout,omitempty"`
	DrainTimeout          string `yaml:"drainTimeout,omitempty"`
	// FinallyTimeout bounds each of a run's post-DAG cleanup phases: the
	// `spec.finally` pipeline, and each of the two `post:`/`cache:` hook
	// drains. Those phases deliberately ignore run cancellation, which also
	// discards the job-level `spec.timeoutMinutes` deadline — this is the
	// ceiling that replaces it. Unset, unparseable, or non-positive falls back
	// to agentlib.DefaultFinallyBudget (10m). Env override:
	// UNIFIED_K8S_FINALLY_TIMEOUT. The setting is identical on the host agent
	// (`finallyTimeout` there too) because the phase it bounds is executed by
	// the SHARED orchestration loop, not by either backend.
	FinallyTimeout string `yaml:"finallyTimeout,omitempty"`

	// SidecarS3SecretName and SidecarS3SecretMode are removed: the artifact
	// sidecar holds no store credentials and uses controller-issued URLs. They
	// stay on the struct only so that a config still setting them (yaml, or env
	// UNIFIED_K8S_SIDECAR_S3_SECRET_NAME/MODE) is refused at startup with a
	// pointer to the migration guide instead of being silently ignored.
	SidecarS3SecretName string `yaml:"sidecarS3SecretName,omitempty"`
	SidecarS3SecretMode string `yaml:"sidecarS3SecretMode,omitempty"`

	// AgentName is the stable name this agent's volume claims are prefixed
	// with: <agentName>.<volume>. Required for the agent to provision any
	// AgentVolume delivered by the controller (a volume is reported not ready
	// without it), and it must not change while the claims hold data.
	//
	// It is deliberately NOT AgentID. The enrolled ID is
	// "k8s:<cluster>:<namespace>:<pod UID>", which carries characters a claim
	// name cannot and changes with every pod, so a prefix derived from it
	// would provision a fresh empty PVC on each restart and leave the last one
	// behind. Replicas of one Deployment share this config and so share one set
	// of claims; that is why occupancy is read from the live pods (BusyVolumes)
	// and not from any one process. Two agents in one namespace need two names.
	AgentName string `yaml:"agentName,omitempty"`

	// DurableRuns turns durable runs on or off. Unset means on (it still needs
	// agentName, which names the takeover group): the agent journals its runs
	// so another agent of the same configuration can take one over when this
	// one is lost. false keeps runs non-durable. Env: UNIFIED_K8S_DURABLE_RUNS
	// (true/false; overrides the file).
	DurableRuns *bool `yaml:"durableRuns,omitempty"`

	// MinFreeDisk is the free-space headroom a named volume must have before
	// this agent claims runs that mount it (percent of the volume, a size, a
	// byte count, or off). Unset means 1%; an explicit 0/"off" disables the
	// gate. Validate resolves the default into this field, and
	// EffectiveMinFreeDisk applies it for a Config that was never validated, so
	// no construction path can end up with a silent "off". A malformed value is
	// a Validate/load error. Env: UNIFIED_K8S_MIN_FREE_DISK.
	MinFreeDisk config.DiskThreshold `yaml:"minFreeDisk"`
	// WorkspaceSizeLimit caps the workspace emptyDir (a resource.Quantity such
	// as "20Gi"). Empty means no cap: deliberately unset by default, because a
	// default would evict builds that legitimately write more. Per-template
	// overrides: the PodTemplate resource's spec.workspaceSizeLimit. Env:
	// UNIFIED_K8S_WORKSPACE_SIZE_LIMIT.
	WorkspaceSizeLimit string `yaml:"workspaceSizeLimit,omitempty"`
	// JobPodPolicy lists the Pod fields a job's own podTemplate content may
	// use beyond the always-allowed set; the zero value allows none of the
	// gated categories. File-only (no environment variable). See podpolicy.go.
	JobPodPolicy JobPodPolicy `yaml:"jobPodPolicy,omitempty"`
	// PodTemplatePolicy lists the Pod fields a controller-declared PodTemplate
	// may use. It has the same keys as jobPodPolicy and the same most-restrictive
	// zero value: the operator of this agent decides what template content runs.
	PodTemplatePolicy JobPodPolicy `yaml:"podTemplatePolicy,omitempty"`
}

// DurableEnabled reports whether this agent advertises durable runs: not turned
// off, and named (agentName identifies the takeover group).
func (c *Config) DurableEnabled() bool {
	return (c.DurableRuns == nil || *c.DurableRuns) && c.AgentName != ""
}

// defaultShimImage is the default value of Config.ShimImage: the k8s-agent's
// own image, which ships /ucd-sh at its root (see docker/k8s-agent.Dockerfile).
//
// It is derived from the agent's stamped version (agentlib.VersionedImage), so
// the shim the agent injects is, by construction, the one published with that
// agent's release; a build with no release version falls back to :latest.
//
// DELIBERATELY NOT DIGEST-PINNED, and it must not be re-pinned. That is
// recorded here because a digest looks like the safer choice and is
// strictly worse than a version-derived tag. The reason is circularity. This
// constant names THIS binary's own image. Its digest is a function of the
// built image, which contains this constant -- so the digest of the image a
// given commit produces cannot be written into that same commit. A digest
// pin here could only ever name the PREVIOUS release, which would permanently
// hard-code the very version skew that docs/operator-manual/operations.md's
// lockstep requirement forbids, instead of merely risking it. (defaultPodImage
// and defaultSidecarImage name OTHER images and were once digest-pinned for
// the same supply-chain reason, but a digest can be recorded only after its
// image is pushed, so those pins also always named an older release. All
// three now share the version-derived rule.)
//
// The exposure a pin would have closed -- a mutable tag lets a registry
// compromise execute code in every pod fleet-wide -- DOES apply here, and is
// arguably sharper: this image's init container installs the ucd-sh binary
// that every subsequent step in the job container then execs. A release tag
// is still mutable -- a registry lets anyone with push access move it -- and is
// merely not expected to move; the exposure is accepted at the
// default and mitigated by configuration, not by pinning: operators who need
// it closed should set `shimImage` explicitly to the digest of the k8s-agent
// image they actually deployed (which they know, and which is by construction
// the lockstep-correct value). See docs/operator-manual/kubernetes-integration.md's
// "Shim image" section.
//
// Making the field REQUIRED was considered and rejected: it would break every
// existing deployment on upgrade to force a value that is mechanically
// derivable from the agent's own image.
func defaultShimImage() string {
	return agentlib.VersionedImage("ghcr.io/eirueimi/unified-cd-k8s-agent", agentlib.Version)
}

// defaultPodImage is the default value of Config.PodImage: the fleet-wide
// primary container image for isolated jobs that don't supply their own
// podTemplate job container. It is the same image, by the same version-derived
// rule, as the host agent's default runner image: both delegate to
// agent.DefaultRunnerImage so the repository string exists in one place.
//
// It is not digest-pinned: a digest of an image built from this repository
// can only be recorded after the image is pushed, so a pin could only ever
// name the PREVIOUS release's runner. Operators who need an immutable
// reference (a mutable tag lets a registry compromise execute code in this
// container on every such job) set podImage explicitly to a digest.
func defaultPodImage() string {
	return agentlib.DefaultRunnerImage()
}

// errSidecarS3SecretRemoved is returned at startup when sidecarS3SecretName or
// sidecarS3SecretMode is set.
var errSidecarS3SecretRemoved = errors.New("k8s-agent config: sidecarS3SecretName and sidecarS3SecretMode are no longer supported; the artifact sidecar uses controller-issued URLs (see docs/operator-manual/migrations/2026-11-20-run-scoped-object-access.md)")

// defaultSidecarImage is the default value of Config.SidecarImage: the
// fleet-wide artifact-transfer sidecar auto-injected into every k8s-agent pod
// (see podbuilder.go's BuildPod/buildArtifactSidecarContainer) -- unlike
// PodImage, this is never a job-author-controlled value, so the "job authors
// can already run their own code" carve-out doesn't apply here. That sidecar
// holds a projected ServiceAccount token that the controller accepts for
// presigned object URLs scoped to the run the Pod is bound to (see
// cmd/unified-sidecar/main.go and docs/operator-manual/kubernetes-integration.md's
// threat model), making a registry compromise of it a token-theft path, not
// just a code-exec one.
//
// It is derived from the agent's stamped version like the other defaults, and
// for the same reason is not digest-pinned: a digest can be recorded only
// after the image is pushed, so a pin could only name the PREVIOUS release's
// sidecar. Operators who need the exposure closed set sidecarImage explicitly
// to a digest.
func defaultSidecarImage() string {
	return agentlib.VersionedImage("ghcr.io/eirueimi/unified-cd-artifact-sidecar", agentlib.Version)
}

const defaultServiceAccountTokenFile = "/var/run/secrets/unified-cd-agent/token"

// DefaultConfig returns a Config with default values.
func DefaultConfig() Config {
	return Config{
		Namespace:               "default",
		PodImage:                defaultPodImage(),
		SidecarImage:            defaultSidecarImage(),
		ShimImage:               defaultShimImage(),
		ServiceAccountTokenFile: defaultServiceAccountTokenFile,
		MaxConcurrent:           100,
	}
}

// LoadConfig loads configuration from configPath.
func LoadConfig(configPath string) (Config, error) {
	cfg := DefaultConfig()
	if err := loadYAML(configPath, &cfg); err != nil {
		return cfg, err
	}
	if err := rejectPodTemplatesKey(configPath); err != nil {
		return cfg, err
	}
	if err := rejectVolumesKey(configPath); err != nil {
		return cfg, err
	}
	if err := rejectUnknownPolicyKeys(configPath, "jobPodPolicy"); err != nil {
		return cfg, err
	}
	if err := rejectUnknownPolicyKeys(configPath, "podTemplatePolicy"); err != nil {
		return cfg, err
	}
	return cfg, nil
}

// rejectUnknownPolicyKeys strictly decodes the policy block under key
// (jobPodPolicy or podTemplatePolicy). loadYAML is lenient, and a misspelled
// opt-in would otherwise vanish silently.
func rejectUnknownPolicyKeys(path, key string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	var raw map[string]yaml.Node
	if err := yaml.Unmarshal(data, &raw); err != nil {
		return fmt.Errorf("parse %s: %w", path, err)
	}
	node, ok := raw[key]
	if !ok || node.Kind == 0 {
		return nil
	}
	block, err := yaml.Marshal(&node)
	if err != nil {
		return fmt.Errorf("%s: %s: %w", path, key, err)
	}
	dec := yaml.NewDecoder(bytes.NewReader(block))
	dec.KnownFields(true)
	var p JobPodPolicy
	if err := dec.Decode(&p); err != nil {
		return fmt.Errorf("%s: %s: %w", path, key, err)
	}
	return nil
}

// errPodTemplatesKeyRemoved is the error for a config that still has a
// top-level "podTemplates" key. Named pod templates are declared on the
// controller now (kind: PodTemplate).
var errPodTemplatesKeyRemoved = errors.New(`k8s agent config: "podTemplates" is no longer supported; declare pod templates on the controller with kind: PodTemplate (see docs/operator-manual/migrations/2026-12-09-controller-declared-pod-templates.md)`)

// rejectPodTemplatesKey refuses a config with a "podTemplates" key, whatever its
// value (a map with entries, an empty map, or a bare key): loadYAML is lenient,
// and the templates would otherwise vanish silently, leaving jobs that name
// them to fail at run time.
func rejectPodTemplatesKey(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	var top map[string]yaml.Node
	if yaml.Unmarshal(data, &top) == nil {
		if _, ok := top["podTemplates"]; ok {
			return errPodTemplatesKeyRemoved
		}
	}
	return nil
}

// errVolumesKeyRemoved is the error for a config that still has a top-level
// "volumes" key. Volumes are declared on the controller now (kind: AgentVolume).
var errVolumesKeyRemoved = errors.New(`k8s agent config: "volumes" is no longer supported; declare volumes on the controller with kind: AgentVolume (see docs/operator-manual/migrations/2026-11-18-controller-declared-volumes.md)`)

// rejectVolumesKey refuses a config with a "volumes" key, whatever its value (a
// list with entries, an empty list, or a bare key): loadYAML is lenient, and the
// volumes would otherwise vanish silently.
func rejectVolumesKey(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	var top map[string]yaml.Node
	if yaml.Unmarshal(data, &top) == nil {
		if _, ok := top["volumes"]; ok {
			return errVolumesKeyRemoved
		}
	}
	return nil
}

func loadYAML(path string, out any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	if err := yaml.Unmarshal(data, out); err != nil {
		return fmt.Errorf("parse %s: %w", path, err)
	}
	return nil
}

// PoolIdleTimeoutDuration parses PoolIdleTimeout and returns its value, or 0 if unset/invalid.
func (c *Config) PoolIdleTimeoutDuration() time.Duration {
	if c.PoolIdleTimeout == "" {
		return 0
	}
	d, err := time.ParseDuration(c.PoolIdleTimeout)
	if err != nil {
		return 0
	}
	return d
}

// defaultPodStartTimeout bounds how long executeRun waits for a run Pod to
// reach Running before failing the run (see agent.go's awaitPodRunning). The
// same PodStartTimeoutDuration also bounds the throwaway uses-scope pod's
// Ready wait (see backend.go's ensureScopePod) — one configurable knob for
// both pod-start waits.
const defaultPodStartTimeout = 5 * time.Minute

// PodStartTimeoutDuration parses PodStartTimeout, returning defaultPodStartTimeout
// when unset, unparseable, or non-positive.
func (c *Config) PodStartTimeoutDuration() time.Duration {
	if c.PodStartTimeout == "" {
		return defaultPodStartTimeout
	}
	d, err := time.ParseDuration(c.PodStartTimeout)
	if err != nil || d <= 0 {
		return defaultPodStartTimeout
	}
	return d
}

// FinallyTimeoutDuration parses FinallyTimeout, returning
// agentlib.DefaultFinallyBudget when unset or non-positive. Non-positive is
// deliberately not "unbounded": an unbounded cleanup phase is the bug this
// setting exists to close (see agentlib.DefaultFinallyBudget).
//
// An UNPARSEABLE value never reaches this fallback, whatever the parse error
// branch below suggests: Config.Validate rejects it and cmd/k8s-agent exits 1
// before any claim runs, so the agent never starts with a silently-defaulted
// budget. The branch is kept only so this method is safe to call on a Config
// that was never validated (tests, future callers) — do not document it as
// "unparseable falls back to 10m", because for the binary it does not.
// (PodStartTimeoutDuration and DrainTimeoutDuration above are in the same
// position; this one is called out because a bad `finallyTimeout` is
// something an operator can hit during a cutover.)
func (c *Config) FinallyTimeoutDuration() time.Duration {
	if c.FinallyTimeout == "" {
		return agentlib.DefaultFinallyBudget
	}
	d, err := time.ParseDuration(c.FinallyTimeout)
	if err != nil || d <= 0 {
		return agentlib.DefaultFinallyBudget
	}
	return d
}

// DrainTimeoutDuration parses DrainTimeout, returning 0 (wait indefinitely)
// when unset or unparseable.
func (c *Config) DrainTimeoutDuration() time.Duration {
	if c.DrainTimeout == "" {
		return 0
	}
	d, err := time.ParseDuration(c.DrainTimeout)
	if err != nil {
		return 0
	}
	return d
}

// EffectiveMinFreeDisk returns MinFreeDisk with the 1% default applied when it
// was never configured.
func (c *Config) EffectiveMinFreeDisk() config.DiskThreshold {
	return c.MinFreeDisk.OrDefault()
}

// WorkspaceSizeLimitUnset reports that no global workspaceSizeLimit is set.
func (c *Config) WorkspaceSizeLimitUnset() bool { return c.WorkspaceSizeLimit == "" }

// WorkspaceSizeLimitFor returns the workspace size limit for a claim's
// podTemplate: the controller snapshot's own value if set, else the global one.
// ok is false when neither is set.
func (c *Config) WorkspaceSizeLimitFor(jobTmpl *dsl.JobPodTemplate) (resource.Quantity, bool, error) {
	raw := c.WorkspaceSizeLimit
	field := "workspaceSizeLimit"
	if jobTmpl != nil && jobTmpl.Name != "" && jobTmpl.Resolved != nil && jobTmpl.Resolved.WorkspaceSizeLimit != "" {
		raw = jobTmpl.Resolved.WorkspaceSizeLimit
		field = fmt.Sprintf("PodTemplate %q.spec.workspaceSizeLimit", jobTmpl.Name)
	}
	if raw == "" {
		return resource.Quantity{}, false, nil
	}
	q, err := parseWorkspaceSizeLimit(field, raw)
	if err != nil {
		return resource.Quantity{}, false, err
	}
	return q, true, nil
}

// parseWorkspaceSizeLimit parses a workspaceSizeLimit value as a Kubernetes
// Quantity and requires it to be positive. field names the setting in errors.
func parseWorkspaceSizeLimit(field, raw string) (resource.Quantity, error) {
	q, err := resource.ParseQuantity(raw)
	if err != nil {
		return resource.Quantity{}, fmt.Errorf("%s %q: %w", field, raw, err)
	}
	if q.Sign() <= 0 {
		return resource.Quantity{}, fmt.Errorf("%s %q: must be greater than 0 (leave it unset for no limit)", field, raw)
	}
	return q, nil
}

// Validate validates the configuration values and fills in default values.
func (c *Config) Validate() error {
	if v := os.Getenv("UNIFIED_K8S_POD_START_TIMEOUT"); v != "" {
		c.PodStartTimeout = v
	}
	if v := os.Getenv("UNIFIED_K8S_DRAIN_TIMEOUT"); v != "" {
		c.DrainTimeout = v
	}
	if v := os.Getenv("UNIFIED_K8S_FINALLY_TIMEOUT"); v != "" {
		c.FinallyTimeout = v
	}
	if v := os.Getenv("UNIFIED_K8S_MAX_DETACHED"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			c.MaxDetachedConcurrent = n
		}
	}
	if v := os.Getenv("UNIFIED_K8S_DURABLE_RUNS"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return fmt.Errorf("UNIFIED_K8S_DURABLE_RUNS %q: want true or false", v)
		}
		c.DurableRuns = &b
	}
	if v := os.Getenv("UNIFIED_K8S_SIDECAR_S3_SECRET_MODE"); v != "" {
		c.SidecarS3SecretMode = v
	}
	if v := os.Getenv("UNIFIED_K8S_SIDECAR_S3_SECRET_NAME"); v != "" {
		c.SidecarS3SecretName = v
	}
	if v := os.Getenv("UNIFIED_K8S_MIN_FREE_DISK"); v != "" {
		// A malformed value is a refused start, never a silent fallback to
		// the default: an operator who typed "10GB " expecting a gate must
		// not get a different one.
		t, err := config.ParseDiskThreshold(v)
		if err != nil {
			return fmt.Errorf("UNIFIED_K8S_MIN_FREE_DISK: %w", err)
		}
		c.MinFreeDisk = t
	}
	if v := os.Getenv("UNIFIED_K8S_WORKSPACE_SIZE_LIMIT"); v != "" {
		c.WorkspaceSizeLimit = v
	}
	if c.SidecarS3SecretName != "" || c.SidecarS3SecretMode != "" {
		return errSidecarS3SecretRemoved
	}
	if c.Server == "" {
		return fmt.Errorf("server is required")
	}
	if c.EnrollmentPolicy != "" {
		if err := validateKubernetesEnrollmentServer(c.Server, c.AllowInsecureHTTP); err != nil {
			return err
		}
	}
	if c.ServiceAccountTokenFile == "" {
		c.ServiceAccountTokenFile = defaultServiceAccountTokenFile
	}
	if c.EnrollmentPolicy == "" {
		return fmt.Errorf("enrollmentPolicy is required")
	}
	if c.Namespace == "" {
		c.Namespace = "default"
	}
	if c.PodImage == "" {
		c.PodImage = defaultPodImage()
	}
	if c.SidecarImage == "" {
		c.SidecarImage = defaultSidecarImage()
	}
	if c.ShimImage == "" {
		c.ShimImage = defaultShimImage()
	}
	// maxConcurrent: 0/unset -> default 100; negative -> unlimited (preserved
	// as a sentinel; the run loop skips its semaphore); positive -> that bound.
	if c.MaxConcurrent == 0 {
		c.MaxConcurrent = 100
	}
	if c.PoolIdleTimeout != "" {
		if _, err := time.ParseDuration(c.PoolIdleTimeout); err != nil {
			return fmt.Errorf("poolIdleTimeout %q: %w", c.PoolIdleTimeout, err)
		}
	}
	if c.PodStartTimeout != "" {
		if _, err := time.ParseDuration(c.PodStartTimeout); err != nil {
			return fmt.Errorf("podStartTimeout %q: %w", c.PodStartTimeout, err)
		}
	}
	if c.DrainTimeout != "" {
		if _, err := time.ParseDuration(c.DrainTimeout); err != nil {
			return fmt.Errorf("drainTimeout %q: %w", c.DrainTimeout, err)
		}
	}
	if c.FinallyTimeout != "" {
		if _, err := time.ParseDuration(c.FinallyTimeout); err != nil {
			return fmt.Errorf("finallyTimeout %q: %w", c.FinallyTimeout, err)
		}
	}
	// Resolve the 1% default here so every path that validates a Config
	// (and every reader via EffectiveMinFreeDisk) sees the same value.
	c.MinFreeDisk = c.MinFreeDisk.OrDefault()
	if c.WorkspaceSizeLimit != "" {
		if _, err := parseWorkspaceSizeLimit("workspaceSizeLimit", c.WorkspaceSizeLimit); err != nil {
			return err
		}
	}
	if c.AgentName != "" {
		if errs := validation.IsDNS1123Label(c.AgentName); len(errs) > 0 {
			return fmt.Errorf("agentName %q is not usable in a PVC name: %s", c.AgentName, strings.Join(errs, "; "))
		}
	}
	if err := c.JobPodPolicy.validate("jobPodPolicy"); err != nil {
		return fmt.Errorf("jobPodPolicy: %w", err)
	}
	if err := c.PodTemplatePolicy.validate("podTemplatePolicy"); err != nil {
		return fmt.Errorf("podTemplatePolicy: %w", err)
	}
	return nil
}

func validateKubernetesEnrollmentServer(server string, allowInsecureHTTP bool) error {
	u, err := url.Parse(server)
	if err != nil || u.Scheme == "" || u.Hostname() == "" {
		return fmt.Errorf("server must be an absolute URL")
	}
	if u.Scheme == "https" {
		return nil
	}
	if u.Scheme == "http" && (allowInsecureHTTP || config.IsLoopbackHost(u.Hostname())) {
		return nil
	}
	return fmt.Errorf("server must use https for Kubernetes enrollment (http is allowed only for loopback local development)")
}
