package dsl

// MaxPodTemplateSpecBytes caps the JSON size of a PodTemplate's spec (64 KiB).
const MaxPodTemplateSpecBytes = 64 << 10

// PodTemplate declares a named pod template that jobs select with
// podTemplate.name. The template name is metadata.name.
//
// spec.template is a Kubernetes PodSpec subset (containers, volumes,
// serviceAccountName, ...). The controller resolves the name when a run is
// created and sends the content to the agent in the claim, so a template
// behaves the same whichever agent runs the job. A template without a
// container named "job" uses the agent's default image for it.
type PodTemplate struct {
	APIVersion string          `yaml:"apiVersion" json:"apiVersion"`
	Kind       string          `yaml:"kind" json:"kind"`
	Metadata   Metadata        `yaml:"metadata" json:"metadata"`
	Spec       PodTemplateSpec `yaml:"spec" json:"spec"`
}

type PodTemplateSpec struct {
	// Workspace configures the workspace mount, like a job's
	// podTemplate.workspace.
	Workspace *WorkspaceConfig `yaml:"workspace,omitempty" json:"workspace,omitempty"`
	// WorkspaceSizeLimit caps the workspace emptyDir (a Kubernetes quantity
	// such as 40Gi). It applies to Kubernetes agents only.
	WorkspaceSizeLimit string `yaml:"workspaceSizeLimit,omitempty" json:"workspaceSizeLimit,omitempty"`
	// Template is the Kubernetes PodSpec subset: containers, volumes,
	// serviceAccountName, nodeSelector, and so on.
	Template map[string]any `yaml:"template,omitempty" json:"template,omitempty"`
}
