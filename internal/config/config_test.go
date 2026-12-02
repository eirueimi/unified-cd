package config_test

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/eirueimi/unified-cd/internal/config"
	"github.com/eirueimi/unified-cd/internal/helmchart"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ── DefaultAgentCredentialFile ──────────────────────────────────────────────

func TestDefaultAgentCredentialFile(t *testing.T) {
	home, err := os.UserHomeDir()
	require.NoError(t, err)

	path, err := config.DefaultAgentCredentialFile("build-gcp-01")
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(home, ".unified-cd", "build-gcp-01", "credential.json"), path)

}

func TestDefaultAgentCredentialFileRequiresID(t *testing.T) {
	for _, id := range []string{"", "   "} {
		_, err := config.DefaultAgentCredentialFile(id)
		require.EqualError(t, err, "agent ID is required to derive the default credential file path")
	}
}

func TestDefaultAgentCredentialFileRejectsUnsafeID(t *testing.T) {
	for _, id := range []string{"..", "agent/other", `agent\other`, "Agent-A", "agent-é", "agent-a.", "con"} {
		_, err := config.DefaultAgentCredentialFile(id)
		require.EqualError(t, err, "agent ID must use lowercase ASCII letters, digits, '.', '_', or '-', start and end with a letter or digit, and not use a reserved Windows name")
	}
}

// ── FindFlag ────────────────────────────────────────────────────────────────

func TestFindFlag(t *testing.T) {
	cases := []struct {
		args []string
		name string
		want string
	}{
		{[]string{"-f", "agent.yaml"}, "f", "agent.yaml"},
		{[]string{"--f", "agent.yaml"}, "f", "agent.yaml"},
		{[]string{"-f=agent.yaml"}, "f", "agent.yaml"},
		{[]string{"--f=agent.yaml"}, "f", "agent.yaml"},
		{[]string{"--server", "http://x", "-f", "cfg.yaml"}, "f", "cfg.yaml"},
		{[]string{"--server", "http://x"}, "f", ""},
		{[]string{}, "f", ""},
	}
	for _, c := range cases {
		got := config.FindFlag(c.args, c.name)
		assert.Equal(t, c.want, got, "args=%v", c.args)
	}
}

// ── OIDCConfigured ──────────────────────────────────────────────────────────

func TestOIDCConfigured(t *testing.T) {
	cases := []struct {
		name string
		oidc *config.ControllerOIDCConfig
		want bool
	}{
		{"nil", nil, false},
		{"empty", &config.ControllerOIDCConfig{}, false},
		{"issuer only", &config.ControllerOIDCConfig{Issuer: "https://idp.example.com"}, false},
		{"clientId only", &config.ControllerOIDCConfig{ClientID: "abc"}, false},
		{"both set", &config.ControllerOIDCConfig{Issuer: "https://idp.example.com", ClientID: "abc"}, true},
	}
	for _, c := range cases {
		assert.Equal(t, c.want, config.OIDCConfigured(c.oidc), "case=%s", c.name)
	}
}

func TestControllerEffectiveResolvesKubernetesEnrollmentBootstrapPolicy(t *testing.T) {
	path := writeFile(t, `agentAuth:
  kubernetesClusters:
    - name: in-cluster
  kubernetesEnrollmentPolicies:
    - name: unified-cd-k8s-agents
      cluster: in-cluster
      namespaces: [unified-cd]
      serviceAccounts: [unified-cd-k8s-agent]
      allowedLabels: [kind:kubernetes]
      requiredLabels: [kind:kubernetes]
      accessTokenTTL: 1h
      enabled: true
`)
	eff, err := config.ControllerEffective(path)
	require.NoError(t, err)
	require.Len(t, eff.AgentAuth.KubernetesClusters, 1)
	require.Len(t, eff.AgentAuth.KubernetesEnrollmentPolicies, 1)

	policy, err := eff.AgentAuth.KubernetesEnrollmentPolicies[0].StorePolicy()
	require.NoError(t, err)
	assert.Equal(t, "unified-cd-k8s-agents", policy.Name)
	assert.Equal(t, "kubernetes", policy.Provider)
	assert.Equal(t, time.Hour, policy.AccessTokenTTL)
	assert.True(t, policy.Enabled)
	assert.JSONEq(t, `{"cluster":"in-cluster"}`, string(policy.ProviderConfig))
	assert.JSONEq(t, `{"namespaces":["unified-cd"],"serviceAccounts":["unified-cd-k8s-agent"]}`, string(policy.SubjectConstraints))
	assert.Equal(t, []string{"kind:kubernetes"}, policy.AllowedLabels)
	assert.Equal(t, []string{"kind:kubernetes"}, policy.RequiredLabels)
	// Capabilities are auto-detected/self-reported at register time, never seeded
	// from the enrollment policy.
	assert.Empty(t, policy.AuthorizedCapabilities)
}

func TestDefaultControllerManifestConfiguresKubernetesEnrollment(t *testing.T) {
	cm := helmchart.Find(helmchart.Render(t, "unified-cd"), "ConfigMap", "unified-cd-controller-config")
	require.NotNil(t, cm)
	configPath := writeFile(t, cm["data"].(map[string]any)["controller-config.yaml"].(string))
	eff, err := config.ControllerEffective(configPath)
	require.NoError(t, err)
	require.Len(t, eff.AgentAuth.KubernetesClusters, 1)
	assert.Equal(t, "in-cluster", eff.AgentAuth.KubernetesClusters[0].Name)
	require.Len(t, eff.AgentAuth.KubernetesEnrollmentPolicies, 1)
	policy, err := eff.AgentAuth.KubernetesEnrollmentPolicies[0].StorePolicy()
	require.NoError(t, err)
	assert.True(t, policy.Enabled)
	assert.Equal(t, "unified-cd-k8s-agents", policy.Name)
	assert.Equal(t, []string{"kind:kubernetes"}, policy.RequiredLabels)
}

// ── AgentEffective ──────────────────────────────────────────────────────────

func writeFile(t *testing.T, content string) string {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "*.yaml")
	require.NoError(t, err)
	_, err = f.WriteString(content)
	require.NoError(t, err)
	require.NoError(t, f.Close())
	return f.Name()
}

func TestAgentEffective_EnvOnly(t *testing.T) {
	t.Setenv("UNIFIED_SERVER", "http://env-server")
	t.Setenv("UNIFIED_AGENT_ID", "env-id")
	t.Setenv("UNIFIED_AGENT_LABELS", "kind:linux, env:prod")

	eff, err := config.AgentEffective("")
	require.NoError(t, err)
	assert.Equal(t, "http://env-server", eff.Server)
	assert.Equal(t, "env-id", eff.ID)
	assert.Equal(t, []string{"kind:linux", "env:prod"}, eff.Labels)
}

func TestAgentEffective_CredentialFiles(t *testing.T) {
	t.Setenv("UNIFIED_AGENT_CREDENTIAL_FILE", "/env/credentials.json")
	t.Setenv("UNIFIED_AGENT_ENROLLMENT_TOKEN_FILE", "/env/enrollment")
	path := writeFile(t, "credentialFile: /file/credentials.json\nenrollmentTokenFile: /file/enrollment\n")

	eff, err := config.AgentEffective(path)
	require.NoError(t, err)
	assert.Equal(t, "/file/credentials.json", eff.CredentialFile)
	assert.Equal(t, "/file/enrollment", eff.EnrollmentTokenFile)
}

func TestAgentEffective_CloudEnrollmentKeys(t *testing.T) {
	t.Setenv("UNIFIED_AGENT_ENROLLMENT_PROVIDER", "aws")
	t.Setenv("UNIFIED_AGENT_ENROLLMENT_POLICY", "env-policy")
	t.Setenv("UNIFIED_AGENT_ENROLLMENT_AUDIENCE", "env-audience")

	eff, err := config.AgentEffective("")
	require.NoError(t, err)
	assert.Equal(t, "aws", eff.EnrollmentProvider)
	assert.Equal(t, "env-policy", eff.EnrollmentPolicy)
	assert.Equal(t, "env-audience", eff.EnrollmentAudience)

	// The file overrides env per key; an unset file key keeps the env value.
	path := writeFile(t, `
enrollmentProvider: gcp
enrollmentPolicy: file-policy
`)
	eff, err = config.AgentEffective(path)
	require.NoError(t, err)
	assert.Equal(t, "gcp", eff.EnrollmentProvider)
	assert.Equal(t, "file-policy", eff.EnrollmentPolicy)
	assert.Equal(t, "env-audience", eff.EnrollmentAudience)
}

func TestAgentEffective_FileOverridesEnv(t *testing.T) {
	t.Setenv("UNIFIED_SERVER", "http://env-server")

	path := writeFile(t, `
server: http://file-server
id: file-id
labels: [kind:mac, env:staging]
cacheEndpoint: minio:9000
cacheKey: key
cacheSecret: secret
cacheBucket: bucket
`)
	eff, err := config.AgentEffective(path)
	require.NoError(t, err)
	assert.Equal(t, "http://file-server", eff.Server)
	assert.Equal(t, "file-id", eff.ID)
	assert.Equal(t, []string{"kind:mac", "env:staging"}, eff.Labels)
	assert.Equal(t, "minio:9000", eff.CacheEndpoint)
}

func TestAgentEffective_EnvPreservedWhenFileEmpty(t *testing.T) {
	t.Setenv("UNIFIED_SERVER", "http://env-server")

	path := writeFile(t, "id: only-id\n")
	eff, err := config.AgentEffective(path)
	require.NoError(t, err)
	assert.Equal(t, "http://env-server", eff.Server) // env preserved
	assert.Equal(t, "only-id", eff.ID)               // file wins
}

func TestAgentEffective_UnknownFieldRejected(t *testing.T) {
	path := writeFile(t, "unknownField: oops\n")
	_, err := config.AgentEffective(path)
	require.Error(t, err)
}

func TestAgentEffective_FileNotFound(t *testing.T) {
	_, err := config.AgentEffective(filepath.Join(t.TempDir(), "missing.yaml"))
	require.Error(t, err)
}

func TestAgentConfig_LabelsString(t *testing.T) {
	cfg := &config.AgentConfig{Labels: []string{"kind:linux", "env:prod"}}
	assert.Equal(t, "kind:linux,env:prod", cfg.LabelsString())
}

// ── ControllerEffective ─────────────────────────────────────────────────────────

func TestControllerEffective_EnvOnly(t *testing.T) {
	t.Setenv("UNIFIED_DB_DSN", "postgres://env")
	t.Setenv("UNIFIED_TOKEN", "env-token")

	eff, err := config.ControllerEffective("")
	require.NoError(t, err)
	assert.Equal(t, "postgres://env", eff.DSN)
	assert.Equal(t, "env-token", eff.Token)
	assert.Nil(t, eff.OIDC)
	require.NotNil(t, eff.AgentAuth)
}

func TestControllerAgentAuth_ParsesKubernetesClusters(t *testing.T) {
	path := writeFile(t, `agentAuth:
  kubernetesClusters:
    - name: prod
      kubeconfig: /secrets/prod-kubeconfig
`)
	eff, err := config.ControllerEffective(path)
	require.NoError(t, err)
	require.NotNil(t, eff.AgentAuth)
	require.Len(t, eff.AgentAuth.KubernetesClusters, 1)
	assert.Equal(t, "prod", eff.AgentAuth.KubernetesClusters[0].Name)
}

func TestControllerAgentAuth_RejectsInvalidKubernetesClusters(t *testing.T) {
	for _, yaml := range []string{
		"agentAuth:\n  kubernetesClusters:\n    - name: ''\n      kubeconfig: /one\n",
		"agentAuth:\n  kubernetesClusters:\n    - name: prod\n      kubeconfig: /one\n    - name: prod\n      kubeconfig: /two\n",
		"agentAuth:\n  kubernetesClusters:\n    - name: one\n    - name: two\n",
	} {
		_, err := config.ControllerEffective(writeFile(t, yaml))
		require.Error(t, err)
	}
}

func TestControllerAgentAuth_ParsesKubernetesStoreCredentialPolicies(t *testing.T) {
	path := writeFile(t, `agentAuth:
  kubernetesClusters:
    - name: prod
      kubeconfig: /secrets/prod-kubeconfig
  kubernetesStoreCredentialPolicies:
    - cluster: prod
      namespaces: [ci]
      serviceAccounts: [ci-runner]
`)
	eff, err := config.ControllerEffective(path)
	require.NoError(t, err)
	require.NotNil(t, eff.AgentAuth)
	require.Len(t, eff.AgentAuth.KubernetesStoreCredentialPolicies, 1)
	policy := eff.AgentAuth.KubernetesStoreCredentialPolicies[0]
	assert.Equal(t, "prod", policy.Cluster)
	assert.Equal(t, []string{"ci"}, policy.Namespaces)
	assert.Equal(t, []string{"ci-runner"}, policy.ServiceAccounts)
}

func TestControllerAgentAuth_RejectsInvalidKubernetesStoreCredentialPolicies(t *testing.T) {
	for _, yaml := range []string{
		// References a cluster name that isn't declared under kubernetesClusters.
		"agentAuth:\n  kubernetesStoreCredentialPolicies:\n    - cluster: prod\n      namespaces: [ci]\n      serviceAccounts: [ci-runner]\n",
		// Declares the cluster but omits namespaces.
		"agentAuth:\n  kubernetesClusters:\n    - name: prod\n      kubeconfig: /one\n  kubernetesStoreCredentialPolicies:\n    - cluster: prod\n      serviceAccounts: [ci-runner]\n",
		// Declares the cluster but omits serviceAccounts.
		"agentAuth:\n  kubernetesClusters:\n    - name: prod\n      kubeconfig: /one\n  kubernetesStoreCredentialPolicies:\n    - cluster: prod\n      namespaces: [ci]\n",
	} {
		_, err := config.ControllerEffective(writeFile(t, yaml))
		require.Error(t, err)
	}
}

func TestControllerEffective_FileOverridesEnv(t *testing.T) {
	t.Setenv("UNIFIED_DB_DSN", "postgres://env")
	t.Setenv("UNIFIED_TOKEN", "env-token")

	path := writeFile(t, `
dsn: postgres://file
token: file-token
addr: :9090
s3Endpoint: minio:9000
s3Bucket: bucket
s3Key: key
s3Secret: secret
`)
	eff, err := config.ControllerEffective(path)
	require.NoError(t, err)
	assert.Equal(t, "postgres://file", eff.DSN)
	assert.Equal(t, "file-token", eff.Token)
	assert.Equal(t, ":9090", eff.Addr)
	assert.Equal(t, "minio:9000", eff.S3Endpoint)
}

func TestControllerEffective_OIDCFromFile(t *testing.T) {
	path := writeFile(t, `
dsn: postgres://x
token: tok
oidc:
  issuer: https://accounts.google.com
  clientId: client-id
  clientSecret: secret
`)
	eff, err := config.ControllerEffective(path)
	require.NoError(t, err)
	require.NotNil(t, eff.OIDC)
	assert.Equal(t, "https://accounts.google.com", eff.OIDC.Issuer)
	assert.Equal(t, "client-id", eff.OIDC.ClientID)
}

func TestControllerEffective_OIDCEnvOverriddenByFile(t *testing.T) {
	t.Setenv("UNIFIED_OIDC_ISSUER", "https://env-idp")
	t.Setenv("UNIFIED_OIDC_CLIENT_ID", "env-client")

	path := writeFile(t, `
dsn: postgres://x
token: tok
oidc:
  issuer: https://file-idp
  clientId: file-client
`)
	eff, err := config.ControllerEffective(path)
	require.NoError(t, err)
	require.NotNil(t, eff.OIDC)
	assert.Equal(t, "https://file-idp", eff.OIDC.Issuer)
	assert.Equal(t, "file-client", eff.OIDC.ClientID)
}

func TestAgentEffective_WorkspaceDirFromEnv(t *testing.T) {
	t.Setenv("UNIFIED_SERVER", "http://env-server")
	t.Setenv("UNIFIED_AGENT_WORKSPACE_DIR", "/data/ws")

	eff, err := config.AgentEffective("")
	require.NoError(t, err)
	assert.Equal(t, "/data/ws", eff.WorkspaceDir)
}

func TestAgentEffective_WorkspaceDirFileOverridesEnv(t *testing.T) {
	t.Setenv("UNIFIED_SERVER", "http://env-server")
	t.Setenv("UNIFIED_AGENT_WORKSPACE_DIR", "/env/ws")

	path := writeFile(t, `
server: http://file-server
id: file-id
workspaceDir: /file/ws
`)
	eff, err := config.AgentEffective(path)
	require.NoError(t, err)
	assert.Equal(t, "/file/ws", eff.WorkspaceDir, "file workspaceDir should override the env value")
}

func TestAgentEffective_WorkspaceRetentionDaysDefaultZero(t *testing.T) {
	t.Setenv("UNIFIED_SERVER", "http://env-server")

	eff, err := config.AgentEffective("")
	require.NoError(t, err)
	assert.Zero(t, eff.WorkspaceRetentionDays, "workspace GC must default to disabled")
}

func TestAgentEffective_WorkspaceRetentionDaysFromEnv(t *testing.T) {
	t.Setenv("UNIFIED_SERVER", "http://env-server")
	t.Setenv("UNIFIED_AGENT_WORKSPACE_RETENTION_DAYS", "14")

	eff, err := config.AgentEffective("")
	require.NoError(t, err)
	assert.Equal(t, 14, eff.WorkspaceRetentionDays)
}

func TestAgentEffective_WorkspaceRetentionDaysFileOverridesEnv(t *testing.T) {
	t.Setenv("UNIFIED_SERVER", "http://env-server")
	t.Setenv("UNIFIED_AGENT_WORKSPACE_RETENTION_DAYS", "14")

	path := writeFile(t, `
server: http://file-server
id: file-id
workspaceRetentionDays: 30
`)
	eff, err := config.AgentEffective(path)
	require.NoError(t, err)
	assert.Equal(t, 30, eff.WorkspaceRetentionDays, "file workspaceRetentionDays should override the env value")
}

func TestControllerOIDCScopes_Env(t *testing.T) {
	t.Setenv("UNIFIED_OIDC_ISSUER", "https://idp.example.com")
	t.Setenv("UNIFIED_OIDC_CLIENT_ID", "c")
	t.Setenv("UNIFIED_OIDC_SCOPES", " openid, email ,,profile ")
	eff, err := config.ControllerEffective("")
	require.NoError(t, err)
	require.NotNil(t, eff.OIDC)
	assert.Equal(t, []string{"openid", "email", "profile"}, eff.OIDC.Scopes)
}

func TestControllerOIDCScopes_FileOverridesEnv(t *testing.T) {
	t.Setenv("UNIFIED_OIDC_ISSUER", "https://idp.example.com")
	t.Setenv("UNIFIED_OIDC_CLIENT_ID", "c")
	t.Setenv("UNIFIED_OIDC_SCOPES", "openid,groups")
	path := writeFile(t, "oidc:\n  scopes: [openid, email]\n")
	eff, err := config.ControllerEffective(path)
	require.NoError(t, err)
	assert.Equal(t, []string{"openid", "email"}, eff.OIDC.Scopes)

	// Env kept when the file omits scopes.
	path = writeFile(t, "oidc:\n  rolesClaim: groups\n")
	eff, err = config.ControllerEffective(path)
	require.NoError(t, err)
	assert.Equal(t, []string{"openid", "groups"}, eff.OIDC.Scopes)
}

func TestControllerOIDCScopes_RejectsWhitespaceEntry(t *testing.T) {
	path := writeFile(t, "oidc:\n  issuer: https://idp.example.com\n  clientId: c\n  scopes: [\"openid email profile\"]\n")
	_, err := config.ControllerEffective(path)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "oidc.scopes")
	assert.Contains(t, err.Error(), "whitespace")

	t.Setenv("UNIFIED_OIDC_ISSUER", "https://idp.example.com")
	t.Setenv("UNIFIED_OIDC_CLIENT_ID", "c")
	t.Setenv("UNIFIED_OIDC_SCOPES", "openid email")
	_, err = config.ControllerEffective("")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "oidc.scopes")
}

func TestControllerOIDCAdoptIssuers(t *testing.T) {
	t.Setenv("UNIFIED_OIDC_ISSUER", "https://idp.example.com")
	t.Setenv("UNIFIED_OIDC_CLIENT_ID", "c")
	t.Setenv("UNIFIED_OIDC_ADOPT_ISSUERS", " https://old.example.com/realms/a, ,https://older.example.com ")
	eff, err := config.ControllerEffective("")
	require.NoError(t, err)
	assert.Equal(t, []string{"https://old.example.com/realms/a", "https://older.example.com"}, eff.OIDC.AdoptIssuers)

	// The file replaces the env list; the env list stays when the file omits it.
	path := writeFile(t, "oidc:\n  adoptIssuers: [https://file.example.com]\n")
	eff, err = config.ControllerEffective(path)
	require.NoError(t, err)
	assert.Equal(t, []string{"https://file.example.com"}, eff.OIDC.AdoptIssuers)
	path = writeFile(t, "oidc:\n  rolesClaim: groups\n")
	eff, err = config.ControllerEffective(path)
	require.NoError(t, err)
	assert.Len(t, eff.OIDC.AdoptIssuers, 2)
}

func TestControllerOIDCAdoptIssuers_RejectsInvalid(t *testing.T) {
	for _, bad := range []string{"old.example.com", "ftp://old.example.com", "https://", "not a url"} {
		path := writeFile(t, "oidc:\n  issuer: https://idp.example.com\n  clientId: c\n  adoptIssuers: [\""+bad+"\"]\n")
		_, err := config.ControllerEffective(path)
		require.Error(t, err, bad)
		assert.Contains(t, err.Error(), "oidc.adoptIssuers")
	}
	t.Setenv("UNIFIED_OIDC_ISSUER", "https://idp.example.com")
	t.Setenv("UNIFIED_OIDC_CLIENT_ID", "c")
	t.Setenv("UNIFIED_OIDC_ADOPT_ISSUERS", "old.example.com")
	_, err := config.ControllerEffective("")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "UNIFIED_OIDC_ADOPT_ISSUERS")
}

func TestParseTrustedProxies(t *testing.T) {
	got, err := config.ParseTrustedProxies([]string{"10.0.0.0/8", "192.0.2.7", " 2001:db8::/32 ", "::ffff:198.51.100.1"})
	require.NoError(t, err)
	var s []string
	for _, p := range got {
		s = append(s, p.String())
	}
	require.Equal(t, []string{"10.0.0.0/8", "192.0.2.7/32", "2001:db8::/32", "198.51.100.1/32"}, s)

	mapped, err := config.ParseTrustedProxies([]string{"::ffff:10.0.0.0/104"})
	require.NoError(t, err)
	require.Equal(t, "10.0.0.0/8", mapped[0].String())
	for _, bad := range []string{"", "nonsense", "10.0.0.0/33", "::ffff:10.0.0.0/64"} {
		_, err := config.ParseTrustedProxies([]string{bad})
		require.Error(t, err, bad)
	}
}

func TestControllerEffectiveTrustedProxies(t *testing.T) {
	t.Setenv("UNIFIED_TRUSTED_PROXIES", "10.0.0.0/8, 192.0.2.1")
	eff, err := config.ControllerEffective("")
	require.NoError(t, err)
	require.Equal(t, []string{"10.0.0.0/8", "192.0.2.1"}, eff.TrustedProxies)

	path := filepath.Join(t.TempDir(), "c.yaml")
	require.NoError(t, os.WriteFile(path, []byte("trustedProxies: [172.16.0.0/12]\n"), 0o600))
	eff, err = config.ControllerEffective(path)
	require.NoError(t, err)
	require.Equal(t, []string{"172.16.0.0/12"}, eff.TrustedProxies, "config file overrides env")
}

func TestControllerEffectiveStoreCredentialRateLimit(t *testing.T) {
	eff, err := config.ControllerEffective("")
	require.NoError(t, err)
	require.Zero(t, eff.StoreCredentialRateLimit.Burst)

	t.Setenv("UNIFIED_STORE_CREDENTIAL_RATE_BURST", "50")
	t.Setenv("UNIFIED_STORE_CREDENTIAL_RATE_PER_SECOND", "2.5")
	eff, err = config.ControllerEffective("")
	require.NoError(t, err)
	require.Equal(t, 50, eff.StoreCredentialRateLimit.Burst)
	require.Equal(t, 2.5, eff.StoreCredentialRateLimit.PerSecond)

	path := filepath.Join(t.TempDir(), "c.yaml")
	require.NoError(t, os.WriteFile(path, []byte("storeCredentialRateLimit:\n  burst: 7\n  perSecond: 3\n"), 0o600))
	eff, err = config.ControllerEffective(path)
	require.NoError(t, err)
	require.Equal(t, 7, eff.StoreCredentialRateLimit.Burst)
	require.Equal(t, 3.0, eff.StoreCredentialRateLimit.PerSecond)

	t.Setenv("UNIFIED_STORE_CREDENTIAL_RATE_BURST", "0")
	_, err = config.ControllerEffective("")
	require.Error(t, err)
}

func TestControllerEffectiveMaxRequestBodyBytes(t *testing.T) {
	eff, err := config.ControllerEffective("")
	require.NoError(t, err)
	require.Zero(t, eff.MaxRequestBodyBytes, "unset means the controller's built-in default")

	t.Setenv("UNIFIED_MAX_REQUEST_BODY_BYTES", "2048")
	eff, err = config.ControllerEffective("")
	require.NoError(t, err)
	require.EqualValues(t, 2048, eff.MaxRequestBodyBytes)

	path := filepath.Join(t.TempDir(), "c.yaml")
	require.NoError(t, os.WriteFile(path, []byte("maxRequestBodyBytes: 4096\n"), 0o600))
	eff, err = config.ControllerEffective(path)
	require.NoError(t, err)
	require.EqualValues(t, 4096, eff.MaxRequestBodyBytes, "config file overrides env")

	t.Setenv("UNIFIED_MAX_REQUEST_BODY_BYTES", "-1")
	_, err = config.ControllerEffective("")
	require.Error(t, err)
}

func TestValidateAgentServer(t *testing.T) {
	for _, tc := range []struct {
		server string
		allow  bool
		ok     bool
	}{
		{"https://cd.example.com", false, true},
		{"http://localhost:8080", false, true},
		{"http://127.0.0.1:8080", false, true},
		{"http://[::1]:8080", false, true},
		{"http://LOCALHOST:8080", false, true},
		{"http://localhost.:8080", false, true},
		{"http://controller:8080", false, false},
		{"http://cd.example.com", false, false},
		{"http://controller:8080", true, true},
		{"ftp://cd.example.com", true, false},
		{"cd.example.com:8080", true, false},
		{"", true, false},
	} {
		err := config.ValidateAgentServer(tc.server, tc.allow)
		if tc.ok {
			require.NoError(t, err, tc.server)
		} else {
			require.Error(t, err, tc.server)
		}
	}
}

func TestAgentEffectiveAllowInsecureHTTP(t *testing.T) {
	eff, err := config.AgentEffective("")
	require.NoError(t, err)
	require.False(t, eff.AllowInsecureHTTP)

	t.Setenv("UNIFIED_ALLOW_INSECURE_HTTP", "true")
	eff, err = config.AgentEffective("")
	require.NoError(t, err)
	require.True(t, eff.AllowInsecureHTTP)

	t.Setenv("UNIFIED_ALLOW_INSECURE_HTTP", "")
	path := filepath.Join(t.TempDir(), "a.yaml")
	require.NoError(t, os.WriteFile(path, []byte("server: http://controller:8080\nallowInsecureHTTP: true\n"), 0o600))
	eff, err = config.AgentEffective(path)
	require.NoError(t, err)
	require.True(t, eff.AllowInsecureHTTP)
}

func TestControllerOIDCDeviceClientSecret_FromFile(t *testing.T) {
	path := writeFile(t, `
oidc:
  issuer: https://idp.example.com
  clientId: c
  deviceClientId: cli
  deviceClientSecret: file-device-secret
`)
	eff, err := config.ControllerEffective(path)
	require.NoError(t, err)
	assert.Equal(t, "file-device-secret", eff.OIDC.DeviceClientSecret)
}

func TestControllerOIDCDeviceClientSecret_EnvAndFilePrecedence(t *testing.T) {
	t.Setenv("UNIFIED_OIDC_ISSUER", "https://idp.example.com")
	t.Setenv("UNIFIED_OIDC_CLIENT_ID", "c")
	t.Setenv("UNIFIED_OIDC_DEVICE_CLIENT_ID", "cli")
	t.Setenv("UNIFIED_OIDC_DEVICE_CLIENT_SECRET", "env-device-secret")

	eff, err := config.ControllerEffective("")
	require.NoError(t, err)
	assert.Equal(t, "env-device-secret", eff.OIDC.DeviceClientSecret)

	path := writeFile(t, "oidc:\n  deviceClientSecret: file-device-secret\n")
	eff, err = config.ControllerEffective(path)
	require.NoError(t, err)
	assert.Equal(t, "file-device-secret", eff.OIDC.DeviceClientSecret, "file overrides env, like clientSecret")
}

func TestControllerOIDCDeviceClientSecret_RequiresDeviceClientID(t *testing.T) {
	path := writeFile(t, `
oidc:
  issuer: https://idp.example.com
  clientId: c
  deviceClientSecret: s
`)
	_, err := config.ControllerEffective(path)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "deviceClientId")
}

func TestControllerOIDCAuthParams(t *testing.T) {
	path := writeFile(t, `
oidc:
  issuer: https://idp.example.com
  clientId: c
  authParams:
    access_type: offline
    prompt: consent
`)
	eff, err := config.ControllerEffective(path)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"access_type": "offline", "prompt": "consent"}, eff.OIDC.AuthParams)
}

func TestControllerOIDCAuthParams_RejectsReservedKeys(t *testing.T) {
	for _, key := range []string{"client_id", "redirect_uri", "response_type", "scope", "state", "code_challenge", "code_challenge_method", "nonce"} {
		t.Run(key, func(t *testing.T) {
			path := writeFile(t, "oidc:\n  issuer: https://idp.example.com\n  clientId: c\n  authParams:\n    "+key+": x\n")
			_, err := config.ControllerEffective(path)
			require.Error(t, err)
			assert.Contains(t, err.Error(), key)
			assert.Contains(t, err.Error(), "authParams")
		})
	}
}

func TestRequireRunBindingDeprecatedWarns(t *testing.T) {
	eff, err := config.ControllerEffective("")
	require.NoError(t, err)
	require.Empty(t, eff.Warnings)

	path := filepath.Join(t.TempDir(), "c.yaml")
	require.NoError(t, os.WriteFile(path, []byte("storeCredentialRequireRunBinding: true\n"), 0o600))
	eff, err = config.ControllerEffective(path)
	require.NoError(t, err)
	require.Len(t, eff.Warnings, 1)
	require.Contains(t, eff.Warnings[0], "deprecated and ignored")

	t.Setenv("UNIFIED_STORE_CREDENTIAL_REQUIRE_RUN_BINDING", "true")
	eff, err = config.ControllerEffective("")
	require.NoError(t, err)
	require.Len(t, eff.Warnings, 1, "env alone warns once; file plus env still warns once")
	eff, err = config.ControllerEffective(path)
	require.NoError(t, err)
	require.Len(t, eff.Warnings, 1)
}
