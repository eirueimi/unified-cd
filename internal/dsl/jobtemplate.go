package dsl

import (
	"bytes"
	"fmt"

	"gopkg.in/yaml.v3"
)

// The JobTemplate type definitions live in jobtemplate_types.go so the
// schema/docs generators (cmd/schemagen, which scans *_types.go) pick them up.

// ParseJobTemplate strictly decodes and validates a kind: JobTemplate document.
// A kind: Job document gets an explicit conversion hint.
func ParseJobTemplate(data []byte) (*JobTemplate, error) {
	// A uses: target is exactly one JobTemplate. Decoding reads only the first
	// document, so extra documents would otherwise be dropped silently; empty
	// documents (bare ---, comment-only) are ignored.
	doc, n, err := SingleDocument(data)
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, fmt.Errorf("template file contains no YAML document; a uses: target must contain exactly one JobTemplate")
	}
	if n > 1 {
		return nil, fmt.Errorf("template file has %d YAML documents; a uses: target must contain exactly one JobTemplate", n)
	}
	data = doc

	// Pre-sniff kind for a friendly error before the strict decode (a Job
	// document would otherwise fail on its first Job-only field, which is a
	// confusing message for what is really a wrong-kind problem).
	var head struct {
		APIVersion string `yaml:"apiVersion"`
		Kind       string `yaml:"kind"`
	}
	if err := yaml.Unmarshal(data, &head); err != nil {
		return nil, err
	}
	if head.Kind == "Job" {
		return nil, fmt.Errorf("uses: targets must be kind: JobTemplate (got kind: Job); convert the template, or invoke the job with call:")
	}

	// The same forbidden-field pre-checks Job parsing applies (clear errors
	// for removed syntax like needs:).
	if err := checkForbiddenJobFields(data); err != nil {
		return nil, err
	}

	var tpl JobTemplate
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&tpl); err != nil {
		return nil, err
	}
	if err := tpl.Validate(); err != nil {
		return nil, err
	}
	return &tpl, nil
}

// Validate checks the JobTemplate's own invariants, reusing the step-level
// validation Job.Validate uses (native=false: a template is never native).
func (t *JobTemplate) Validate() error {
	if t.APIVersion != SupportedAPIVersion {
		return fmt.Errorf("unsupported apiVersion %q (want %q)", t.APIVersion, SupportedAPIVersion)
	}
	if t.Kind != "JobTemplate" {
		return fmt.Errorf("unsupported kind %q (want \"JobTemplate\")", t.Kind)
	}
	if t.Metadata.Name == "" {
		return fmt.Errorf("metadata.name is required")
	}
	if err := ValidateName(t.Metadata.Name); err != nil {
		return fmt.Errorf("metadata.name %w", err)
	}
	if len(t.Spec.Steps) == 0 {
		return fmt.Errorf("spec.steps must contain at least one step")
	}
	if err := validShellArgv(t.Spec.Shell); err != nil {
		return fmt.Errorf("spec.shell: %w", err)
	}
	nameSet := map[string]bool{}
	if err := validateStepEntries(t.Spec.Steps, "spec.steps", nameSet, true, false); err != nil {
		return err
	}
	if err := validateStepEntries(t.Spec.Finally, "spec.finally", nameSet, false, false); err != nil {
		return err
	}
	if pt := t.Spec.PodTemplate; pt != nil {
		for _, c := range pt.Spec.Containers {
			if err := ValidateDNS1123Label(DefName(c)); err != nil {
				return fmt.Errorf("podTemplate container %w", err)
			}
		}
		for _, v := range pt.Spec.Volumes {
			if err := ValidateDNS1123Label(DefName(v)); err != nil {
				return fmt.Errorf("podTemplate volume %w", err)
			}
		}
	}
	if err := rejectTemplateMetrics(t.Spec.Steps, "spec.steps"); err != nil {
		return err
	}
	if err := rejectTemplateMetrics(t.Spec.Finally, "spec.finally"); err != nil {
		return err
	}
	if err := validateStepTargetedWorkingDir(t.ToSpec()); err != nil {
		return err
	}
	for i, p := range t.Spec.Params.Inputs {
		if p.Name == "" {
			return fmt.Errorf("spec.params.inputs[%d].name is required", i)
		}
		validTypes := map[string]bool{"string": true, "bool": true, "int": true, "array": true}
		if !validTypes[p.Type] {
			return fmt.Errorf("spec.params.inputs[%d].type %q is invalid (want string|bool|int|array)", i, p.Type)
		}
	}
	for i, o := range t.Spec.Params.Outputs {
		if o.Name == "" {
			return fmt.Errorf("spec.params.outputs[%d].name is required", i)
		}
		if o.Type == "" {
			return fmt.Errorf("spec.params.outputs[%d].type is required", i)
		}
	}
	return nil
}

// rejectTemplateMetrics refuses metrics: on template steps. Custom metrics are
// defined on the Job; v1 does not carry them through uses: expansion.
func rejectTemplateMetrics(entries []StepEntry, prefix string) error {
	const msg = "metrics: is not supported in a JobTemplate; define metrics on the Job"
	for i, e := range entries {
		if len(e.Metrics) > 0 {
			return fmt.Errorf("%s[%d] (%s): %s", prefix, i, e.Name, msg)
		}
		for j, st := range e.Parallel {
			if len(st.Metrics) > 0 {
				return fmt.Errorf("%s[%d].parallel[%d] (%s): %s", prefix, i, j, st.Name, msg)
			}
		}
	}
	return nil
}

// ToSpec converts the template into the dsl.Spec shape the uses: expansion
// consumes: the podTemplate subset becomes a regular JobPodTemplate whose Spec map
// carries only containers/volumes.
func (t *JobTemplate) ToSpec() Spec {
	spec := Spec{
		Params:      t.Spec.Params,
		Shell:       t.Spec.Shell,
		Steps:       t.Spec.Steps,
		Finally:     t.Spec.Finally,
		Description: t.Spec.Description,
	}
	if pt := t.Spec.PodTemplate; pt != nil {
		m := map[string]any{}
		if len(pt.Spec.Containers) > 0 {
			list := make([]any, 0, len(pt.Spec.Containers))
			for _, c := range pt.Spec.Containers {
				list = append(list, c)
			}
			m["containers"] = list
		}
		if len(pt.Spec.Volumes) > 0 {
			list := make([]any, 0, len(pt.Spec.Volumes))
			for _, v := range pt.Spec.Volumes {
				list = append(list, v)
			}
			m["volumes"] = list
		}
		spec.PodTemplate = &JobPodTemplate{Spec: m}
	}
	return spec
}
