package dsl

import (
	"encoding/json"
	"fmt"
	"io"

	"gopkg.in/yaml.v3"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/validation"
)

// ParsePodTemplate decodes and validates a kind: PodTemplate YAML document.
func ParsePodTemplate(r io.Reader) (*PodTemplate, error) {
	dec := yaml.NewDecoder(r)
	dec.KnownFields(true)
	var t PodTemplate
	if err := dec.Decode(&t); err != nil {
		return nil, fmt.Errorf("decode yaml: %w", err)
	}
	if err := t.Validate(); err != nil {
		return nil, err
	}
	return &t, nil
}

// Validate validates a PodTemplate manifest.
func (t *PodTemplate) Validate() error {
	if t.APIVersion != SupportedAPIVersion {
		return fmt.Errorf("unsupported apiVersion %q", t.APIVersion)
	}
	if t.Kind != "PodTemplate" {
		return fmt.Errorf("unsupported kind %q (want \"PodTemplate\")", t.Kind)
	}
	if t.Metadata.Name == "" {
		return fmt.Errorf("metadata.name is required")
	}
	if errs := validation.IsDNS1123Label(t.Metadata.Name); len(errs) > 0 {
		return fmt.Errorf("metadata.name is invalid: %q: %s", t.Metadata.Name, errs[0])
	}
	b, err := json.Marshal(t.Spec)
	if err != nil {
		return fmt.Errorf("spec is not representable as JSON: %w", err)
	}
	if len(b) > MaxPodTemplateSpecBytes {
		return fmt.Errorf("spec is %d bytes of JSON; the limit is %d (64 KiB)", len(b), MaxPodTemplateSpecBytes)
	}
	if t.Spec.WorkspaceSizeLimit != "" {
		if q, err := resource.ParseQuantity(t.Spec.WorkspaceSizeLimit); err != nil || q.Sign() <= 0 {
			return fmt.Errorf("spec.workspaceSizeLimit %q must be a positive quantity such as 40Gi", t.Spec.WorkspaceSizeLimit)
		}
	}
	if err := validateWorkspaceConfig(t.Spec.Workspace, "spec.workspace"); err != nil {
		return err
	}

	// The job-side checks take a JobPodTemplate; wrap the template so both
	// callers share one implementation.
	pt := &JobPodTemplate{Spec: t.Spec.Template, Workspace: t.Spec.Workspace}
	if err := validatePodTemplateSecurityContext(pt); err != nil {
		return err
	}
	if err := validatePodTemplateImages(pt); err != nil {
		return err
	}
	if err := validatePodTemplateNames(pt); err != nil {
		return err
	}
	return validatePodTemplateReferences(pt)
}

// validatePodTemplateReferences checks the rules that need the whole template:
// no duplicate or reserved container names, no reserved volume names, and
// every volumeMounts[].name refers to a declared volume. initContainers get
// the reserved-name and volumeMounts checks too.
func validatePodTemplateReferences(pt *JobPodTemplate) error {
	seen := map[string]bool{}
	for _, c := range PodTemplateContainers(pt) {
		name := DefName(c)
		if IsForbiddenStepContainer(name) {
			return fmt.Errorf("spec.template.containers: name %q is reserved", name)
		}
		if seen[name] {
			return fmt.Errorf("spec.template.containers: more than one container named %q", name)
		}
		seen[name] = true
	}
	inits := podTemplateDefs(pt, "initContainers")
	for _, c := range inits {
		if name := DefName(c); IsForbiddenStepContainer(name) {
			return fmt.Errorf("spec.template.initContainers: name %q is reserved", name)
		}
	}
	declared := map[string]bool{}
	for _, v := range PodTemplateVolumes(pt) {
		name := DefName(v)
		if IsReservedVolumeName(name) {
			return fmt.Errorf("spec.template.volumes: name %q is reserved", name)
		}
		declared[name] = true
	}
	for _, group := range []struct {
		key  string
		defs []map[string]any
	}{{"containers", PodTemplateContainers(pt)}, {"initContainers", inits}} {
		for _, c := range group.defs {
			mounts, _ := c["volumeMounts"].([]any)
			for _, raw := range mounts {
				m, ok := raw.(map[string]any)
				if !ok {
					continue
				}
				name := DefName(m)
				if !declared[name] {
					return fmt.Errorf("spec.template.%s[%s].volumeMounts: volume %q is not declared in spec.template.volumes", group.key, DefName(c), name)
				}
			}
		}
	}
	return nil
}
