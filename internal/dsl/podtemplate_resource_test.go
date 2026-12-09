package dsl

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const podTemplateBase = `apiVersion: unified-cd/v1
kind: PodTemplate
metadata:
  name: golang
spec:
  workspace:
    mountPath: /workspace
  workspaceSizeLimit: 40Gi
  template:
    serviceAccountName: ci-deployer
    containers:
      - name: job
        image: golang:1.24-alpine
        volumeMounts: [{ name: cache, mountPath: /cache }]
      - name: db
        image: postgres:16
    volumes:
      - name: cache
        emptyDir: {}
`

func TestParsePodTemplate_Valid(t *testing.T) {
	pt, err := ParsePodTemplate(strings.NewReader(podTemplateBase))
	require.NoError(t, err)
	require.Equal(t, "golang", pt.Metadata.Name)
	require.Equal(t, "/workspace", pt.Spec.Workspace.MountPath)
	require.Equal(t, "40Gi", pt.Spec.WorkspaceSizeLimit)
	require.Equal(t, "ci-deployer", pt.Spec.Template["serviceAccountName"])
}

func TestPodTemplate_Validate_Errors(t *testing.T) {
	withTemplate := func(tmpl string) string {
		return "apiVersion: unified-cd/v1\nkind: PodTemplate\nmetadata:\n  name: t\nspec:\n  template:\n" + tmpl
	}
	cases := []struct {
		name, yaml, want string
	}{
		{"wrong kind", strings.Replace(podTemplateBase, "kind: PodTemplate", "kind: Job", 1), `unsupported kind "Job" (want "PodTemplate")`},
		{"bad name", strings.Replace(podTemplateBase, "name: golang", "name: Bad_Name", 1), "metadata.name is invalid"},
		{"duplicate job container", withTemplate("    containers:\n      - {name: job, image: a}\n      - {name: job, image: b}\n"), `spec.template.containers: more than one container named "job"`},
		{"reserved sidecar container", withTemplate("    containers:\n      - {name: unified-artifact, image: a}\n"), `spec.template.containers: name "unified-artifact" is reserved`},
		{"reserved shim container", withTemplate("    containers:\n      - {name: ucd-shim, image: a}\n"), `spec.template.containers: name "ucd-shim" is reserved`},
		{"reserved workspace volume", withTemplate("    volumes:\n      - {name: workspace, emptyDir: {}}\n"), `spec.template.volumes: name "workspace" is reserved`},
		{"reserved tools volume", withTemplate("    volumes:\n      - {name: ucd-tools, emptyDir: {}}\n"), `spec.template.volumes: name "ucd-tools" is reserved`},
		{"undeclared volume mount", withTemplate("    containers:\n      - name: job\n        image: a\n        volumeMounts: [{name: cache, mountPath: /cache}]\n"), `spec.template.containers[job].volumeMounts: volume "cache" is not declared in spec.template.volumes`},
		{"bad container name", withTemplate("    containers:\n      - {name: Bad, image: a}\n"), "is not a valid DNS-1123 label"},
		{"negative size limit", strings.Replace(podTemplateBase, "40Gi", "-1Gi", 1), "spec.workspaceSizeLimit"},
		{"garbage size limit", strings.Replace(podTemplateBase, "40Gi", "abc", 1), "spec.workspaceSizeLimit"},
		{"relative mountPath", strings.Replace(podTemplateBase, "mountPath: /workspace", "mountPath: relative", 1), `mountPath "relative" must be an absolute path`},
		{"protected mountPath", strings.Replace(podTemplateBase, "mountPath: /workspace", "mountPath: /etc", 1), "protected container directory"},
		{"oversized spec", withTemplate("    annotations: {big: " + strings.Repeat("x", 70000) + "}\n"), "the limit is 65536 (64 KiB)"},
		{"unknown spec key", strings.Replace(podTemplateBase, "spec:\n", "spec:\n  agentSelector: [a]\n", 1), "agentSelector"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := ParsePodTemplate(strings.NewReader(c.yaml))
			require.ErrorContains(t, err, c.want)
		})
	}
}

func TestPodTemplate_Validate_OversizedMessage(t *testing.T) {
	pt := &PodTemplate{APIVersion: SupportedAPIVersion, Kind: "PodTemplate", Metadata: Metadata{Name: "t"},
		Spec: PodTemplateSpec{Template: map[string]any{"x": strings.Repeat("x", 70000)}}}
	err := pt.Validate()
	require.Error(t, err)
	require.Regexp(t, `^spec is 7\d{4} bytes of JSON; the limit is 65536 \(64 KiB\)$`, err.Error())
}

func TestPodTemplate_Validate_NoJobContainerIsValid(t *testing.T) {
	src := "apiVersion: unified-cd/v1\nkind: PodTemplate\nmetadata:\n  name: sidecar-only\nspec:\n  template:\n    containers:\n      - {name: db, image: postgres:16}\n"
	_, err := ParsePodTemplate(strings.NewReader(src))
	require.NoError(t, err)
}
