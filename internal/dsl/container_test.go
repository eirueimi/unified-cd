package dsl

import "testing"

func TestIsReservedContainerName(t *testing.T) {
	for _, n := range []string{"job", "unified-artifact", "ucd-shim"} {
		if !IsReservedContainerName(n) {
			t.Errorf("%q should be reserved", n)
		}
	}
	// Normalized variants are now reserved too (case/whitespace insensitive)
	for _, n := range []string{"JOB", " job ", "Job", "UNIFIED-ARTIFACT", "Ucd-Shim"} {
		if !IsReservedContainerName(n) {
			t.Errorf("%q should be reserved (normalized)", n)
		}
	}
	for _, n := range []string{"foo", "workspace", "jobs"} {
		if IsReservedContainerName(n) {
			t.Errorf("%q should not be a reserved container name", n)
		}
	}
}

func TestIsReservedVolumeName(t *testing.T) {
	for _, n := range []string{"workspace", "ucd-tools"} {
		if !IsReservedVolumeName(n) {
			t.Errorf("%q should be reserved", n)
		}
	}
	// Normalized variants are now reserved too (case/whitespace insensitive)
	for _, n := range []string{"WORKSPACE", " ucd-tools ", "Workspace"} {
		if !IsReservedVolumeName(n) {
			t.Errorf("%q should be reserved (normalized)", n)
		}
	}
	for _, n := range []string{"cache", "job", "workspaces"} {
		if IsReservedVolumeName(n) {
			t.Errorf("%q should not be a reserved volume name", n)
		}
	}
}

func TestPodTemplateAccessors(t *testing.T) {
	if got := PodTemplateContainers(nil); got != nil {
		t.Fatalf("nil template containers: want nil, got %v", got)
	}
	if got := PodTemplateVolumes(nil); got != nil {
		t.Fatalf("nil template volumes: want nil, got %v", got)
	}
	pt := &JobPodTemplate{Spec: map[string]any{
		"containers": []any{
			map[string]any{"name": "foo", "image": "x"},
			"not-a-map", // skipped
		},
		"volumes": []any{
			map[string]any{"name": "cache", "emptyDir": map[string]any{}},
		},
	}}
	cs := PodTemplateContainers(pt)
	if len(cs) != 1 || DefName(cs[0]) != "foo" {
		t.Fatalf("containers: got %v", cs)
	}
	vs := PodTemplateVolumes(pt)
	if len(vs) != 1 || DefName(vs[0]) != "cache" {
		t.Fatalf("volumes: got %v", vs)
	}
	if DefName(map[string]any{}) != "" {
		t.Fatalf("missing name should be empty string")
	}
}

func TestValidateContainerReferences(t *testing.T) {
	pt := &JobPodTemplate{Spec: map[string]any{"containers": []any{
		map[string]any{"name": "tools", "image": "x"},
	}}}

	// Valid: empty (default), reserved, and a defined container; parallel + finally.
	okSpec := Spec{
		PodTemplate: pt,
		Steps: []StepEntry{
			{Name: "a", Run: "echo"},                  // empty container -> ok
			{Name: "b", Container: "job", Run: "e"},   // reserved -> ok
			{Name: "c", Container: "tools", Run: "e"}, // defined -> ok
			{Parallel: []Step{{Name: "p", Container: "tools", Run: "e"}}},
			{Name: "scoped", Container: "ignored", ScopeID: "s1"}, // scope-tagged -> skipped
		},
		Finally: []StepEntry{{Name: "f", Container: "tools", Run: "e"}},
	}
	if err := ValidateContainerReferences(okSpec); err != nil {
		t.Fatalf("valid spec should pass, got %v", err)
	}

	// Invalid: main-DAG step references an undefined container.
	badMain := Spec{PodTemplate: pt, Steps: []StepEntry{{Name: "x", Container: "missing", Run: "e"}}}
	if err := ValidateContainerReferences(badMain); err == nil {
		t.Fatal("undefined container in a step must error")
	}

	// Invalid: inside a parallel block.
	badPar := Spec{PodTemplate: pt, Steps: []StepEntry{{Parallel: []Step{{Name: "y", Container: "missing", Run: "e"}}}}}
	if err := ValidateContainerReferences(badPar); err == nil {
		t.Fatal("undefined container in a parallel step must error")
	}

	// Invalid: inside finally.
	badFin := Spec{PodTemplate: pt, Finally: []StepEntry{{Name: "z", Container: "missing", Run: "e"}}}
	if err := ValidateContainerReferences(badFin); err == nil {
		t.Fatal("undefined container in a finally step must error")
	}

	// The primary container is valid even with no podTemplate at all; the
	// sidecar and shim names never are.
	if err := ValidateContainerReferences(Spec{Steps: []StepEntry{{Name: "a", Container: "job", Run: "e"}}}); err != nil {
		t.Fatalf("job container with no podTemplate should pass, got %v", err)
	}
	for _, name := range []string{"unified-artifact", "ucd-shim"} {
		if err := ValidateContainerReferences(Spec{Steps: []StepEntry{{Name: "a", Container: name, Run: "e"}}}); err == nil {
			t.Fatalf("container %q must fail ValidateContainerReferences", name)
		}
	}
}

func TestValidateDNS1123Label(t *testing.T) {
	for _, ok := range []string{"job", "tools", "a", "a-1", "x0"} {
		if err := ValidateDNS1123Label(ok); err != nil {
			t.Errorf("%q should be valid: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "JOB", " job", "job ", "My_Container", "-a", "a-", "a.b",
		"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"} { // 64 chars
		if err := ValidateDNS1123Label(bad); err == nil {
			t.Errorf("%q should be rejected", bad)
		}
	}
}

func TestIsReserved_NormalizesVariants(t *testing.T) {
	for _, v := range []string{"JOB", " job ", "Job", "UNIFIED-ARTIFACT", "Ucd-Shim"} {
		if !IsReservedContainerName(v) {
			t.Errorf("container %q should be treated as reserved (normalized)", v)
		}
	}
	for _, v := range []string{"WORKSPACE", " ucd-tools "} {
		if !IsReservedVolumeName(v) {
			t.Errorf("volume %q should be treated as reserved (normalized)", v)
		}
	}
	if IsReservedContainerName("jobs") || IsReservedVolumeName("workspaces") {
		t.Error("non-reserved names must not match")
	}
}
