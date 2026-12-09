package k8sagent

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/eirueimi/unified-cd/internal/dsl"
)

// deployClaim is a podTemplate naming "deploy" with a controller snapshot
// whose pod runs as sa.
func deployClaim(sa string) *dsl.JobPodTemplate {
	return &dsl.JobPodTemplate{Name: "deploy", Resolved: &dsl.ResolvedPodTemplate{Template: map[string]any{
		"serviceAccountName": sa,
		"containers":         []any{map[string]any{"name": "job", "image": "alpine:3.20"}},
	}}}
}

func TestPodTemplatePolicy_ZeroValueRefusesServiceAccount(t *testing.T) {
	a := &K8sAgent{}
	err := a.checkClaimPodPolicy(deployClaim("ci-deployer"))
	var pe *JobPodPolicyError
	require.ErrorAs(t, err, &pe)
	assert.Equal(t, "podTemplatePolicy", pe.Policy)
	assert.Equal(t, "deploy", pe.Template)
	assert.Contains(t, err.Error(), `PodTemplate "deploy".spec.template.serviceAccountName`)
	assert.Contains(t, err.Error(), "podTemplatePolicy.allowServiceAccounts")
	assert.Contains(t, err.Error(), `k8s: pod template policy: PodTemplate "deploy" sets 1 field(s) this agent does not allow: `)
	assert.Contains(t, err.Error(), `see "Pod template policy" in docs/operator-manual/kubernetes-integration.md`)
}

func TestPodTemplatePolicy_AllowsListedServiceAccount(t *testing.T) {
	a := &K8sAgent{cfg: Config{PodTemplatePolicy: JobPodPolicy{AllowServiceAccounts: []string{"ci-deployer"}}}}
	require.NoError(t, a.checkClaimPodPolicy(deployClaim("ci-deployer")))
	// jobPodPolicy does not allow the operator template anything.
	b := &K8sAgent{cfg: Config{JobPodPolicy: JobPodPolicy{AllowServiceAccounts: []string{"ci-deployer"}}}}
	require.Error(t, b.checkClaimPodPolicy(deployClaim("ci-deployer")))
}

func TestPodTemplatePolicy_OverrideStillJobPolicy(t *testing.T) {
	a := &K8sAgent{cfg: Config{PodTemplatePolicy: JobPodPolicy{AllowServiceAccounts: []string{"ci-deployer"}}}}
	pt := deployClaim("ci-deployer")
	pt.Override = &dsl.PodSpecPatch{Volumes: []map[string]any{{"name": "h", "hostPath": map[string]any{"path": "/"}}}}
	err := a.checkClaimPodPolicy(pt)
	var pe *JobPodPolicyError
	require.ErrorAs(t, err, &pe)
	assert.Equal(t, "jobPodPolicy", pe.Policy)
	require.Len(t, pe.Violations, 1)
	assert.Equal(t, "podTemplate.override.volumes[0].hostPath", pe.Violations[0].Path)
	assert.Contains(t, err.Error(), "Controller-declared PodTemplates are checked by podTemplatePolicy")
	assert.Contains(t, err.Error(), "allow with jobPodPolicy.allowHostAccess")
}

func TestCheckClaimPodPolicy_Unresolved(t *testing.T) {
	a := &K8sAgent{}
	err := a.checkClaimPodPolicy(&dsl.JobPodTemplate{Name: "golang"})
	require.EqualError(t, err, "controller did not resolve podTemplate golang; upgrade the controller")
}

func TestCheckClaimPodPolicy_InlineSpecUsesJobPolicy(t *testing.T) {
	a := &K8sAgent{cfg: Config{PodTemplatePolicy: JobPodPolicy{AllowPrivileged: true}}}
	err := a.checkClaimPodPolicy(inlineJob(map[string]any{"securityContext": map[string]any{"privileged": true}}, nil))
	var pe *JobPodPolicyError
	require.ErrorAs(t, err, &pe)
	assert.Equal(t, "jobPodPolicy", pe.Policy)
	require.NoError(t, a.checkClaimPodPolicy(nil))
}

func TestLoadConfig_PodTemplatePolicyUnknownKey(t *testing.T) {
	path := writeTempYAML(t, "podTemplatePolicy:\n  allowServiceAcounts: [x]\n")
	_, err := LoadConfig(path)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "podTemplatePolicy")
	assert.Contains(t, err.Error(), "allowServiceAcounts")
}

func TestConfigValidate_PodTemplatePolicy(t *testing.T) {
	cfg := policyBaseConfig()
	cfg.PodTemplatePolicy.AllowSecrets = []string{"*"}
	err := cfg.Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "podTemplatePolicy: allowSecrets")
}
