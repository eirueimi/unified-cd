package k8sagent

import (
	"context"
	"io"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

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

func TestExecutorPodLost(t *testing.T) {
	mk := func(phase corev1.PodPhase, term bool) *corev1.Pod {
		cs := corev1.ContainerStatus{Name: "job"}
		if term {
			cs.State.Terminated = &corev1.ContainerStateTerminated{}
		}
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "ns"}, Status: corev1.PodStatus{Phase: phase, ContainerStatuses: []corev1.ContainerStatus{cs}}}
	}
	for _, tc := range []struct {
		name string
		pod  *corev1.Pod
		want bool
	}{
		{"absent", nil, true},
		{"running", mk(corev1.PodRunning, false), false},
		{"container terminated", mk(corev1.PodRunning, true), true},
		{"failed", mk(corev1.PodFailed, false), true},
	} {
		cl := fake.NewSimpleClientset()
		if tc.pod != nil {
			cl = fake.NewSimpleClientset(tc.pod)
		}
		e := &Executor{client: cl, namespace: "ns"}
		got, err := e.podLost(context.Background(), "p", "")
		if err != nil || got != tc.want {
			t.Errorf("%s: got %v err %v, want %v", tc.name, got, err, tc.want)
		}
	}
}
