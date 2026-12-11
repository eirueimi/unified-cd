package k8sagent

import (
	"context"
	"io"
	"testing"

	agentlib "github.com/eirueimi/unified-cd/internal/agent"
)

// routeExec records which exec path the backend took.
type routeExec struct {
	execStepCalls int
	detached      []agentlib.StepExec
	detachedArgv  [][]string
}

func (r *routeExec) ExecStep(context.Context, string, string, string, []string, []string, io.Writer, io.Writer) (int, error) {
	r.execStepCalls++
	return 0, nil
}
func (r *routeExec) ExecStepArgv(context.Context, string, string, []string, io.Writer, io.Writer) (int, error) {
	return 0, nil
}
func (r *routeExec) RunDetached(_ context.Context, _, _ string, se agentlib.StepExec, argv []string, _, _ io.Writer) (int, error) {
	r.detached = append(r.detached, se)
	r.detachedArgv = append(r.detachedArgv, argv)
	return 0, nil
}

func TestExecScript_RoutesByStepExec(t *testing.T) {
	ex := &routeExec{}
	b := &k8sBackend{a: &K8sAgent{exec: ex}}

	if _, err := b.execScript(context.Background(), "p", "job", "echo hi", nil, []string{"A=1"}, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	if ex.execStepCalls != 1 || len(ex.detached) != 0 {
		t.Fatalf("plain ctx: ExecStep=%d detached=%d", ex.execStepCalls, len(ex.detached))
	}

	ctx := agentlib.WithStepExec(context.Background(), agentlib.StepExec{Key: "k1"})
	if _, err := b.execScript(ctx, "p", "job", "echo hi", nil, []string{"A=1"}, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	if ex.execStepCalls != 1 || len(ex.detached) != 1 || ex.detached[0].Key != "k1" {
		t.Fatalf("durable ctx: ExecStep=%d detached=%v", ex.execStepCalls, ex.detached)
	}
	want := buildEnvShellCommand(nil, "echo hi", []string{"A=1"})
	if len(ex.detachedArgv[0]) != len(want) || ex.detachedArgv[0][0] != ucdShimPath {
		t.Fatalf("argv = %v", ex.detachedArgv[0])
	}
}

func TestStepLogWriters_DurableWritersAreUntrackable(t *testing.T) {
	b := &k8sBackend{a: &K8sAgent{client: agentlib.NewClient("http://127.0.0.1:1", "")}, runID: "r"}
	ctx := agentlib.WithStepExec(context.Background(), agentlib.StepExec{Key: "k", Offsets: agentlib.LogOffsets{Stdout: 7, Stderr: 2}})
	out, errw, finish := b.StepLogWriters(ctx, 0)
	defer finish(context.Background())
	for name, w := range map[string]io.Writer{"stdout": out, "stderr": errw} {
		if _, ok := w.(interface{ Untracked() io.Writer }); !ok {
			t.Fatalf("%s writer has no Untracked()", name)
		}
	}
}
