package k8sagent

import (
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	agentlib "github.com/eirueimi/unified-cd/internal/agent"
	"github.com/eirueimi/unified-cd/internal/config"
	"github.com/eirueimi/unified-cd/internal/dsl"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func writeTempYAML(t *testing.T, content string) string {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "*.yaml")
	if err != nil {
		t.Fatalf("create temp file: %v", err)
	}
	if _, err := f.WriteString(content); err != nil {
		t.Fatalf("write temp file: %v", err)
	}
	f.Close()
	return f.Name()
}

func TestLoadConfig_ConfigOnly(t *testing.T) {
	cfg := writeTempYAML(t, `
server: http://localhost:8080
labels:
  - kind:k8s
namespace: ci
maxConcurrent: 3
podImage: alpine:3.20
`)
	got, err := LoadConfig(cfg)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got.Server != "http://localhost:8080" {
		t.Errorf("Server = %q, want %q", got.Server, "http://localhost:8080")
	}
	if got.MaxConcurrent != 3 {
		t.Errorf("MaxConcurrent = %d, want 3", got.MaxConcurrent)
	}
}

// TestConfig_RefusesSidecarS3Secret: the artifact sidecar holds no store
// credentials any more, so a config that still sets the Secret name or mode,
// in yaml or through the environment, stops the agent from starting with the
// migration pointer instead of being silently ignored.
func TestConfig_RefusesSidecarS3Secret(t *testing.T) {
	const want = "k8s-agent config: sidecarS3SecretName and sidecarS3SecretMode are no longer supported; the artifact sidecar uses controller-issued URLs (see docs/operator-manual/migrations/2026-11-20-run-scoped-object-access.md)"
	base := func() Config {
		c := DefaultConfig()
		c.Server = "http://localhost:8080"
		c.EnrollmentPolicy = "p"
		return c
	}
	t.Run("clean config validates", func(t *testing.T) {
		c := base()
		require.NoError(t, c.Validate())
	})
	for _, tc := range []struct {
		name   string
		yaml   string
		env    map[string]string
		mutate func(*Config)
	}{
		{name: "yaml name", yaml: "sidecarS3SecretName: my-s3-secret\n"},
		{name: "yaml mode", yaml: "sidecarS3SecretMode: broker\n"},
		{name: "env name", env: map[string]string{"UNIFIED_K8S_SIDECAR_S3_SECRET_NAME": "my-s3-secret"}},
		{name: "env mode", env: map[string]string{"UNIFIED_K8S_SIDECAR_S3_SECRET_MODE": "file"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			c := base()
			if tc.yaml != "" {
				path := writeTempYAML(t, "server: http://localhost:8080\nnamespace: ci\nenrollmentPolicy: p\n"+tc.yaml)
				loaded, err := LoadConfig(path)
				require.NoError(t, err, "LoadConfig stays lenient; Validate refuses")
				c = loaded
			}
			err := c.Validate()
			require.Error(t, err)
			assert.EqualError(t, err, want)
		})
	}
}

func TestLoadConfig_DefaultsApplied(t *testing.T) {
	cfg := writeTempYAML(t, `
server: http://localhost:8080
`)
	got, err := LoadConfig(cfg)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got.Namespace != "default" {
		t.Errorf("Namespace = %q, want %q", got.Namespace, "default")
	}
	if got.MaxConcurrent != 100 {
		t.Errorf("MaxConcurrent = %d, want 100", got.MaxConcurrent)
	}
	if got.PodImage != defaultPodImage() {
		t.Errorf("PodImage = %q, want %q", got.PodImage, defaultPodImage())
	}
	if got.ShimImage != defaultShimImage() {
		t.Errorf("ShimImage = %q, want %q", got.ShimImage, defaultShimImage())
	}
}

// setAgentVersion stamps agentlib.Version for one test. A test binary always
// reports "dev", which maps to ":latest" -- a test reading a default image
// without stamping a version could not tell "derived from the version" from
// "hard-coded :latest".
func setAgentVersion(t *testing.T, v string) {
	t.Helper()
	old := agentlib.Version
	agentlib.Version = v
	t.Cleanup(func() { agentlib.Version = old })
}

// TestDefaultImagesCarryNoDigest guards the invariant that replaced digest
// pinning: every unified-cd default image is named by a tag derived from the
// agent's own version, never by a digest.
//
// A digest of an image published from this repository can only be recorded in
// a commit AFTER the image is pushed, so a digest pin can only ever name the
// PREVIOUS release. Operators who need immutability set the image explicitly in
// the agent configuration; see docs/operator-manual/kubernetes-integration.md.
func TestDefaultImagesCarryNoDigest(t *testing.T) {
	for name, img := range map[string]string{
		"pod":     defaultPodImage(),
		"sidecar": defaultSidecarImage(),
		"shim":    defaultShimImage(),
	} {
		assert.NotContains(t, img, "@sha256:",
			"default %s image must be version-derived, not digest-pinned: a digest for an "+
				"image built from this tree can only name the previous release", name)
	}
}

// TestDefaultImagesResolveThroughVersionedImage pins that each default is
// computed from the stamped version rather than holding a literal tag. Without
// this a literal ":v0.0.3" would satisfy the no-digest test above and silently
// reintroduce the version skew.
func TestDefaultImagesResolveThroughVersionedImage(t *testing.T) {
	const (
		runner  = "ghcr.io/eirueimi/unified-cd-runner"
		sidecar = "ghcr.io/eirueimi/unified-cd-artifact-sidecar"
		shim    = "ghcr.io/eirueimi/unified-cd-k8s-agent"
	)
	setAgentVersion(t, "v9.9.9")
	assert.Equal(t, agentlib.VersionedImage(runner, "v9.9.9"), defaultPodImage())
	assert.Equal(t, agentlib.VersionedImage(sidecar, "v9.9.9"), defaultSidecarImage())
	assert.Equal(t, agentlib.VersionedImage(shim, "v9.9.9"), defaultShimImage())
	assert.Equal(t, runner+":v9.9.9", defaultPodImage())
	assert.Equal(t, sidecar+":v9.9.9", defaultSidecarImage())
	assert.Equal(t, shim+":v9.9.9", defaultShimImage())

	setAgentVersion(t, "dev")
	assert.Equal(t, runner+":latest", defaultPodImage())
	assert.Equal(t, sidecar+":latest", defaultSidecarImage())
	assert.Equal(t, shim+":latest", defaultShimImage())
}

// TestEveryImageConfigFieldHasAVersionDerivedDefault covers the SET of default
// images rather than a hand-written list of them. The three tests above name
// pod, sidecar and shim individually, so a fourth image field added to Config
// would be covered by none of them. This one walks every Config field whose
// name ends in "Image" and requires its DefaultConfig value to be a tag derived
// from the stamped version.
//
// A new image field that is deliberately NOT version-derived (a third-party
// image, like the host agent's busybox pause image) fails here on purpose: add
// it to the exemptions below with the reason, rather than loosening the check.
func TestEveryImageConfigFieldHasAVersionDerivedDefault(t *testing.T) {
	// Image fields that are intentionally not derived from the agent version.
	// Empty today: every k8s-agent default image is a unified-cd image.
	exempt := map[string]string{}

	typ := reflect.TypeOf(Config{})
	var checked []string
	for _, version := range []struct{ stamped, tag string }{
		{"v9.9.9", ":v9.9.9"},
		{"dev", ":latest"},
	} {
		setAgentVersion(t, version.stamped)
		dc := reflect.ValueOf(DefaultConfig())
		checked = checked[:0]
		for i := 0; i < typ.NumField(); i++ {
			f := typ.Field(i)
			if !strings.HasSuffix(f.Name, "Image") {
				continue
			}
			if why, ok := exempt[f.Name]; ok {
				t.Logf("%s exempt: %s", f.Name, why)
				continue
			}
			checked = append(checked, f.Name)
			img := dc.Field(i).String()
			assert.NotEmpty(t, img, "Config.%s has no default image", f.Name)
			assert.NotContains(t, img, "@sha256:",
				"Config.%s default must be version-derived, not digest-pinned", f.Name)
			assert.True(t, strings.HasSuffix(img, version.tag),
				"Config.%s default %q must end in %q when the agent is stamped %q",
				f.Name, img, version.tag, version.stamped)
		}
	}
	// If the reflection ever stops finding fields (a rename of the suffix
	// convention), fail rather than pass vacuously.
	assert.GreaterOrEqual(t, len(checked), 3, "expected at least PodImage, SidecarImage and ShimImage; checked %v", checked)
}

// TestDefaultsReachEveryCallSite confirms DefaultConfig, Validate and
// defaultPodSpec all take their image from the version-derived defaults. Each
// of the three used to read a constant; one left holding a literal string
// would keep working and silently pin the old image.
func TestDefaultsReachEveryCallSite(t *testing.T) {
	setAgentVersion(t, "v9.9.9")

	dc := DefaultConfig()
	assert.Equal(t, defaultPodImage(), dc.PodImage)
	assert.Equal(t, defaultSidecarImage(), dc.SidecarImage)
	assert.Equal(t, defaultShimImage(), dc.ShimImage)

	cfg := Config{Server: "http://localhost:8080", EnrollmentPolicy: "p"}
	require.NoError(t, cfg.Validate())
	assert.Equal(t, defaultPodImage(), cfg.PodImage)
	assert.Equal(t, defaultSidecarImage(), cfg.SidecarImage)
	assert.Equal(t, defaultShimImage(), cfg.ShimImage)

	spec := defaultPodSpec("")
	require.NotEmpty(t, spec.Containers)
	assert.Equal(t, defaultPodImage(), spec.Containers[0].Image)
	assert.Contains(t, spec.Containers[0].Image, ":v9.9.9")
}

// TestDefaultConfig_ShimImage confirms DefaultConfig() itself (not just
// LoadConfig, which starts from it) sets ShimImage to the k8s-agent's own
// image.
func TestDefaultConfig_ShimImage(t *testing.T) {
	cfg := DefaultConfig()
	if cfg.ShimImage != defaultShimImage() {
		t.Errorf("ShimImage = %q, want %q", cfg.ShimImage, defaultShimImage())
	}
}

// TestValidate_ShimImageFallback confirms Config.Validate() fills in the
// default ShimImage when a config file was loaded without one set (e.g. an
// older config predating the step-shell-shim feature), mirroring the
// fallback Validate() already does for PodImage/SidecarImage.
func TestValidate_ShimImageFallback(t *testing.T) {
	cfg := Config{
		Server:           "http://localhost:8080",
		EnrollmentPolicy: "p",
		// ShimImage intentionally left zero-value.
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.ShimImage != defaultShimImage() {
		t.Errorf("ShimImage = %q, want %q", cfg.ShimImage, defaultShimImage())
	}
}

// TestValidate_ShimImagePreserved confirms Validate() does not clobber an
// explicitly configured ShimImage (e.g. an air-gapped registry's mirrored
// copy) with the default.
func TestValidate_ShimImagePreserved(t *testing.T) {
	cfg := Config{
		Server:           "http://localhost:8080",
		EnrollmentPolicy: "p",
		ShimImage:        "registry.internal/mirror/ucd-k8s-agent:v1",
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.ShimImage != "registry.internal/mirror/ucd-k8s-agent:v1" {
		t.Errorf("ShimImage = %q, want it preserved", cfg.ShimImage)
	}
}

func TestPodStartTimeoutDuration_DefaultAndParse(t *testing.T) {
	c := DefaultConfig()
	if got := c.PodStartTimeoutDuration(); got != 5*time.Minute {
		t.Fatalf("unset podStartTimeout: want 5m, got %v", got)
	}
	c.PodStartTimeout = "90s"
	if got := c.PodStartTimeoutDuration(); got != 90*time.Second {
		t.Fatalf("parsed podStartTimeout: want 90s, got %v", got)
	}
	c.PodStartTimeout = "0s" // non-positive -> default
	if got := c.PodStartTimeoutDuration(); got != 5*time.Minute {
		t.Fatalf("non-positive podStartTimeout: want 5m, got %v", got)
	}
}

func TestDrainTimeoutDuration_DefaultAndParse(t *testing.T) {
	c := DefaultConfig()
	if got := c.DrainTimeoutDuration(); got != 0 {
		t.Fatalf("unset drainTimeout: want 0, got %v", got)
	}
	c.DrainTimeout = "30s"
	if got := c.DrainTimeoutDuration(); got != 30*time.Second {
		t.Fatalf("parsed drainTimeout: want 30s, got %v", got)
	}
}

func TestValidate_MaxConcurrentDefaultAndUnlimited(t *testing.T) {
	base := func() Config {
		return Config{Server: "https://s", EnrollmentPolicy: "p"}
	}
	// 0 -> 100
	c := base()
	c.MaxConcurrent = 0
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	if c.MaxConcurrent != 100 {
		t.Fatalf("zero maxConcurrent: want 100, got %d", c.MaxConcurrent)
	}
	// negative -> unchanged (unlimited sentinel)
	c = base()
	c.MaxConcurrent = -1
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	if c.MaxConcurrent != -1 {
		t.Fatalf("negative maxConcurrent must be preserved as unlimited, got %d", c.MaxConcurrent)
	}
	// positive -> unchanged
	c = base()
	c.MaxConcurrent = 3
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	if c.MaxConcurrent != 3 {
		t.Fatalf("positive maxConcurrent: want 3, got %d", c.MaxConcurrent)
	}
}

func TestValidate_DurationEnvOverridesAndParseError(t *testing.T) {
	t.Setenv("UNIFIED_K8S_POD_START_TIMEOUT", "42s")
	t.Setenv("UNIFIED_K8S_DRAIN_TIMEOUT", "7s")
	c := Config{Server: "https://s", EnrollmentPolicy: "p"}
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	if c.PodStartTimeoutDuration() != 42*time.Second {
		t.Fatalf("env override podStartTimeout: got %v", c.PodStartTimeoutDuration())
	}
	if c.DrainTimeoutDuration() != 7*time.Second {
		t.Fatalf("env override drainTimeout: got %v", c.DrainTimeoutDuration())
	}
}

func TestValidate_DurationParseError(t *testing.T) {
	bad := Config{Server: "https://s", EnrollmentPolicy: "p", PodStartTimeout: "not-a-duration"}
	if err := bad.Validate(); err == nil {
		t.Fatal("expected Validate to reject an unparseable podStartTimeout")
	}
	badDrain := Config{Server: "https://s", EnrollmentPolicy: "p", DrainTimeout: "not-a-duration"}
	if err := badDrain.Validate(); err == nil {
		t.Fatal("expected Validate to reject an unparseable drainTimeout")
	}
}

func TestKubernetesCredentialConfigAllowsAutomaticEnrollmentWithoutLegacyTokenOrAgentID(t *testing.T) {
	c := Config{Server: "https://controller", EnrollmentPolicy: "cluster-agents"}
	require.NoError(t, c.Validate())
	assert.Empty(t, c.AgentID)
	assert.Equal(t, defaultServiceAccountTokenFile, c.ServiceAccountTokenFile)
}

func TestKubernetesCredentialConfigRejectsRemoteHTTPEnrollment(t *testing.T) {
	c := Config{Server: "http://controller.example", EnrollmentPolicy: "cluster-agents"}
	require.ErrorContains(t, c.Validate(), "https")

	local := Config{Server: "http://localhost:8080", EnrollmentPolicy: "cluster-agents"}
	require.NoError(t, local.Validate())

	explicitDev := Config{Server: "http://controller.dev.svc", EnrollmentPolicy: "cluster-agents", AllowInsecureHTTP: true}
	require.NoError(t, explicitDev.Validate())
}

func validCfg() Config { return Config{Server: "https://s", EnrollmentPolicy: "p"} }

func TestConfig_MinFreeDisk(t *testing.T) {
	t.Run("unset defaults to 1 percent", func(t *testing.T) {
		c := validCfg()
		require.NoError(t, c.Validate())
		assert.Equal(t, 1.0, c.MinFreeDisk.Percent)
		assert.False(t, c.MinFreeDisk.Off)
		assert.Equal(t, 1.0, c.EffectiveMinFreeDisk().Percent)
	})
	t.Run("accessor defaults even without Validate", func(t *testing.T) {
		var c Config
		assert.Equal(t, 1.0, c.EffectiveMinFreeDisk().Percent)
	})
	t.Run("yaml forms", func(t *testing.T) {
		cases := []struct {
			yaml    string
			percent float64
			bytes   uint64
			off     bool
		}{
			{"minFreeDisk: 0", 0, 0, true},
			{`minFreeDisk: "0"`, 0, 0, true},
			{"minFreeDisk: off", 0, 0, true},
			{"minFreeDisk: 5368709120", 0, 5368709120, false},
			{`minFreeDisk: "10Gi"`, 0, 10 << 30, false},
			{`minFreeDisk: "5%"`, 5, 0, false},
		}
		for _, tc := range cases {
			p := writeTempYAML(t, "server: https://s\nenrollmentPolicy: p\n"+tc.yaml+"\n")
			c, err := LoadConfig(p)
			require.NoError(t, err, tc.yaml)
			require.NoError(t, c.Validate(), tc.yaml)
			assert.Equal(t, tc.percent, c.MinFreeDisk.Percent, tc.yaml)
			assert.Equal(t, tc.bytes, c.MinFreeDisk.Bytes, tc.yaml)
			assert.Equal(t, tc.off, c.MinFreeDisk.Off, tc.yaml)
			assert.True(t, c.MinFreeDisk.Set, tc.yaml)
		}
	})
	t.Run("malformed yaml fails load", func(t *testing.T) {
		p := writeTempYAML(t, "server: https://s\nenrollmentPolicy: p\nminFreeDisk: banana\n")
		_, err := LoadConfig(p)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "minFreeDisk")
	})
	t.Run("env overrides yaml", func(t *testing.T) {
		t.Setenv("UNIFIED_K8S_MIN_FREE_DISK", "10Gi")
		c := validCfg()
		c.MinFreeDisk = config.DiskThreshold{Percent: 5, Set: true}
		require.NoError(t, c.Validate())
		assert.Equal(t, uint64(10<<30), c.MinFreeDisk.Bytes)
	})
	t.Run("env 0 disables", func(t *testing.T) {
		t.Setenv("UNIFIED_K8S_MIN_FREE_DISK", "0")
		c := validCfg()
		require.NoError(t, c.Validate())
		assert.True(t, c.MinFreeDisk.Off)
		assert.True(t, c.EffectiveMinFreeDisk().Off)
	})
	t.Run("malformed env is a Validate error naming the field", func(t *testing.T) {
		t.Setenv("UNIFIED_K8S_MIN_FREE_DISK", "banana")
		c := validCfg()
		err := c.Validate()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "minFreeDisk")
		assert.Contains(t, err.Error(), "UNIFIED_K8S_MIN_FREE_DISK")
	})
}

func TestConfig_WorkspaceSizeLimit(t *testing.T) {
	t.Run("unset by default", func(t *testing.T) {
		c := validCfg()
		require.NoError(t, c.Validate())
		assert.Equal(t, "", c.WorkspaceSizeLimit)
		assert.True(t, c.WorkspaceSizeLimitUnset())
		_, ok, err := c.WorkspaceSizeLimitFor(nil)
		require.NoError(t, err)
		assert.False(t, ok)
	})
	t.Run("valid global", func(t *testing.T) {
		c := validCfg()
		c.WorkspaceSizeLimit = "20Gi"
		require.NoError(t, c.Validate())
		assert.False(t, c.WorkspaceSizeLimitUnset())
		q, ok, err := c.WorkspaceSizeLimitFor(&dsl.JobPodTemplate{Name: "nope"})
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, int64(20<<30), q.Value())
	})
	t.Run("template overrides global", func(t *testing.T) {
		c := validCfg()
		c.WorkspaceSizeLimit = "20Gi"
		require.NoError(t, c.Validate())
		big := &dsl.JobPodTemplate{Name: "big", Resolved: &dsl.ResolvedPodTemplate{WorkspaceSizeLimit: "100Gi"}}
		plain := &dsl.JobPodTemplate{Name: "plain", Resolved: &dsl.ResolvedPodTemplate{}}
		q, ok, _ := c.WorkspaceSizeLimitFor(big)
		require.True(t, ok)
		assert.Equal(t, int64(100<<30), q.Value())
		q, ok, _ = c.WorkspaceSizeLimitFor(plain)
		require.True(t, ok)
		assert.Equal(t, int64(20<<30), q.Value())
	})
	t.Run("template alone counts only for that template", func(t *testing.T) {
		c := validCfg()
		require.NoError(t, c.Validate())
		assert.True(t, c.WorkspaceSizeLimitUnset())
		_, ok, _ := c.WorkspaceSizeLimitFor(&dsl.JobPodTemplate{Name: "big", Resolved: &dsl.ResolvedPodTemplate{WorkspaceSizeLimit: "1Gi"}})
		assert.True(t, ok)
		_, ok, _ = c.WorkspaceSizeLimitFor(&dsl.JobPodTemplate{Name: "other", Resolved: &dsl.ResolvedPodTemplate{}})
		assert.False(t, ok)
	})
	t.Run("yaml keys", func(t *testing.T) {
		p := writeTempYAML(t, "server: https://s\nenrollmentPolicy: p\nworkspaceSizeLimit: 20Gi\n")
		c, err := LoadConfig(p)
		require.NoError(t, err)
		assert.Equal(t, "20Gi", c.WorkspaceSizeLimit)
	})
	t.Run("env overrides", func(t *testing.T) {
		t.Setenv("UNIFIED_K8S_WORKSPACE_SIZE_LIMIT", "5Gi")
		c := validCfg()
		c.WorkspaceSizeLimit = "20Gi"
		require.NoError(t, c.Validate())
		assert.Equal(t, "5Gi", c.WorkspaceSizeLimit)
	})
	t.Run("rejects bad values", func(t *testing.T) {
		for _, bad := range []string{"banana", "0", "0Gi", "-5Gi", "10 Gi"} {
			c := validCfg()
			c.WorkspaceSizeLimit = bad
			err := c.Validate()
			require.Error(t, err, bad)
			assert.Contains(t, err.Error(), "workspaceSizeLimit", bad)
		}
	})
	t.Run("malformed env is an error", func(t *testing.T) {
		t.Setenv("UNIFIED_K8S_WORKSPACE_SIZE_LIMIT", "banana")
		c := validCfg()
		err := c.Validate()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "workspaceSizeLimit")
	})
}

// loadYAML is lenient about unknown keys today (documented on
// LoadConfig); this pins that the new fields did not change that.
func TestConfig_UnknownKeysBehaviourUnchanged(t *testing.T) {
	p := writeTempYAML(t, "server: https://s\nenrollmentPolicy: p\nnotAField: 1\n")
	_, err := LoadConfig(p)
	assert.NoError(t, err)
}

func TestConfig_DurableEnabled(t *testing.T) {
	f := false
	tr := true
	cases := []struct {
		name string
		cfg  Config
		env  string
		want bool
	}{
		{name: "unset with agentName", cfg: Config{AgentName: "agent-a"}, want: true},
		{name: "unset without agentName", cfg: Config{}, want: false},
		{name: "explicit false", cfg: Config{AgentName: "agent-a", DurableRuns: &f}, want: false},
		{name: "explicit true without agentName", cfg: Config{DurableRuns: &tr}, want: false},
		{name: "env false", cfg: Config{AgentName: "agent-a"}, env: "false", want: false},
		{name: "env true overrides file false", cfg: Config{AgentName: "agent-a", DurableRuns: &f}, env: "true", want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := tc.cfg
			cfg.Server, cfg.EnrollmentPolicy = "https://cd.example.com", "p"
			if tc.env != "" {
				t.Setenv("UNIFIED_K8S_DURABLE_RUNS", tc.env)
			}
			require.NoError(t, cfg.Validate())
			assert.Equal(t, tc.want, cfg.DurableEnabled())
		})
	}
}

func TestConfig_DurableRunsEnvInvalid(t *testing.T) {
	t.Setenv("UNIFIED_K8S_DURABLE_RUNS", "maybe")
	cfg := Config{Server: "https://cd.example.com", EnrollmentPolicy: "p"}
	err := cfg.Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "UNIFIED_K8S_DURABLE_RUNS")
}
