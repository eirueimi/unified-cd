package cli

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/eirueimi/unified-cd/internal/api"
	"github.com/eirueimi/unified-cd/internal/dsl"
)

type ptRequest struct{ method, path string }

// newPodTemplateTestServer serves the pod-templates API with a fixed GET
// response and records every request it receives.
func newPodTemplateTestServer(t *testing.T, getBody any) (*httptest.Server, *[]ptRequest) {
	t.Helper()
	var mu sync.Mutex
	var reqs []ptRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		reqs = append(reqs, ptRequest{r.Method, r.URL.Path})
		mu.Unlock()
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		_ = json.NewEncoder(w).Encode(getBody)
	}))
	t.Cleanup(srv.Close)
	return srv, &reqs
}

func runPodTemplateCmd(srvURL string, args ...string) (string, error) {
	cfg := Config{Server: srvURL, Token: "tok"}
	cmd := newPodTemplateCmdWithClient(func() (Config, error) { return cfg, nil }, http.DefaultClient)
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), err
}

func TestPodTemplateDelete_RequiresYesWhenUsed(t *testing.T) {
	used := 2
	srv, reqs := newPodTemplateTestServer(t, api.PodTemplateMeta{Name: "gpu", Class: "portable", UsedByJobs: &used})
	_, err := runPodTemplateCmd(srv.URL, "delete", "gpu")
	if err == nil || !strings.Contains(err.Error(), "named by 2 applied job(s)") {
		t.Fatalf("expected refusal naming 2 jobs, got: %v", err)
	}
	if !strings.Contains(err.Error(), `PodTemplate "gpu" is not declared. Re-run with --yes to delete it anyway`) {
		t.Errorf("error missing the failure text and --yes hint: %v", err)
	}
	for _, r := range *reqs {
		if r.method == http.MethodDelete {
			t.Fatalf("DELETE must not be sent without --yes: %+v", *reqs)
		}
	}

	out, err := runPodTemplateCmd(srv.URL, "delete", "gpu", "--yes")
	if err != nil {
		t.Fatalf("delete --yes: %v", err)
	}
	if !strings.Contains(out, "named by 2 applied job(s)") {
		t.Errorf("delete --yes must print the number of jobs naming the template, got %q", out)
	}
	last := (*reqs)[len(*reqs)-1]
	if last.method != http.MethodDelete || last.path != "/api/v1/pod-templates/gpu" {
		t.Errorf("expected DELETE /api/v1/pod-templates/gpu, got %+v", last)
	}
}

func TestPodTemplateDelete_UnusedDeletes(t *testing.T) {
	zero := 0
	srv, reqs := newPodTemplateTestServer(t, api.PodTemplateMeta{Name: "gpu", Class: "portable", UsedByJobs: &zero})
	out, err := runPodTemplateCmd(srv.URL, "delete", "gpu")
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	if !strings.Contains(out, "gpu") || !strings.Contains(out, "named by 0 applied job(s)") {
		t.Errorf("unexpected output: %q", out)
	}
	last := (*reqs)[len(*reqs)-1]
	if last.method != http.MethodDelete || last.path != "/api/v1/pod-templates/gpu" {
		t.Errorf("expected DELETE, got %+v", *reqs)
	}
}

func TestPodTemplateList_PrintsClass(t *testing.T) {
	srv, _ := newPodTemplateTestServer(t, []api.PodTemplateMeta{
		{Name: "build", Class: "portable", UpdatedAt: time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)},
		{Name: "gpu", Class: "kubernetes-only", Reason: "uses volumes"},
	})
	out, err := runPodTemplateCmd(srv.URL, "list")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	for _, want := range []string{"NAME", "CLASS", "UPDATED", "build", "portable", "gpu", "kubernetes-only"} {
		if !strings.Contains(out, want) {
			t.Errorf("list output missing %q:\n%s", want, out)
		}
	}
}

func TestPodTemplateGet_PrintsYAMLClassAndUsage(t *testing.T) {
	used := 3
	srv, _ := newPodTemplateTestServer(t, api.PodTemplateMeta{
		Name: "gpu", Class: "kubernetes-only", Reason: "uses volumes", UsedByJobs: &used,
		Spec: dsl.PodTemplateSpec{WorkspaceSizeLimit: "40Gi"},
	})
	out, err := runPodTemplateCmd(srv.URL, "get", "gpu")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	for _, want := range []string{"kind: PodTemplate", "name: gpu", "workspaceSizeLimit: 40Gi", "# class: kubernetes-only (uses volumes)", "# used by 3 job(s)"} {
		if !strings.Contains(out, want) {
			t.Errorf("get output missing %q:\n%s", want, out)
		}
	}
}

func TestApply_PodTemplateEndpoint(t *testing.T) {
	file := filepath.Join(t.TempDir(), "pt.yaml")
	yamlDoc := "apiVersion: unified-cd/v1\nkind: PodTemplate\nmetadata:\n  name: gpu\nspec:\n  workspaceSizeLimit: 40Gi\n"
	if err := os.WriteFile(file, []byte(yamlDoc), 0o600); err != nil {
		t.Fatal(err)
	}
	tr := &captureTransport{responseFor: func(string) (int, []byte) {
		b, _ := json.Marshal(api.PodTemplateMeta{Name: "gpu", Class: "portable"})
		return http.StatusOK, b
	}}
	cmd, out := newTestApplyCmd(t, tr, "http://fake")
	cmd.SetArgs([]string{"-f", file})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if len(tr.records) != 1 || tr.records[0].method != http.MethodPost || tr.records[0].path != "/api/v1/pod-templates/" {
		t.Fatalf("unexpected requests: %+v", tr.records)
	}
	var body api.ApplyPodTemplateRequest
	if err := json.Unmarshal(tr.records[0].body, &body); err != nil {
		t.Fatalf("request body = %q (%v)", tr.records[0].body, err)
	}
	if pt, err := dsl.ParsePodTemplate(strings.NewReader(body.YAML)); err != nil || pt.Metadata.Name != "gpu" {
		t.Errorf("request yaml does not carry the manifest: %q (%v)", body.YAML, err)
	}
	if !strings.Contains(out.String(), "pod template applied: gpu") {
		t.Errorf("unexpected output: %q", out.String())
	}
}

func TestExport_PodTemplateRoundTrip(t *testing.T) {
	spec := dsl.PodTemplateSpec{
		WorkspaceSizeLimit: "40Gi",
		Template: map[string]any{
			"containers": []any{map[string]any{"name": "build", "image": "golang:1.24"}},
		},
	}
	tr := &captureTransport{responseFor: func(path string) (int, []byte) {
		switch path {
		case "/api/v1/pod-templates":
			b, _ := json.Marshal([]api.PodTemplateMeta{{Name: "gpu", Spec: spec, Class: "portable"}})
			return http.StatusOK, b
		case "/api/v1/appsources", "/api/v1/jobs", "/api/v1/schedules", "/api/v1/webhooks",
			"/api/v1/gitcredentials", "/api/v1/vars", "/api/v1/agent-volumes":
			return http.StatusOK, []byte("[]")
		}
		return http.StatusNotFound, []byte("not found")
	}}
	dir := filepath.Join(t.TempDir(), "out")
	cmd, _ := newTestExportCmd(tr)
	cmd.SetArgs([]string{"-o", dir})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("export: %v", err)
	}
	b, err := os.ReadFile(filepath.Join(dir, "pod-templates", "gpu.yaml"))
	if err != nil {
		t.Fatalf("read exported file: %v", err)
	}
	pt, err := dsl.ParsePodTemplate(bytes.NewReader(b))
	if err != nil {
		t.Fatalf("exported PodTemplate must re-parse: %v\n%s", err, b)
	}
	if pt.Metadata.Name != "gpu" || pt.Spec.WorkspaceSizeLimit != "40Gi" || pt.Spec.Template["containers"] == nil {
		t.Errorf("round-trip lost data: %+v", pt)
	}
}
