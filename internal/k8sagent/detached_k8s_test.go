//go:build k8s

package k8sagent

import (
	"context"
	"strings"
	"testing"
	"time"

	agentlib "github.com/eirueimi/unified-cd/internal/agent"
)

// A durable step keeps running when the follow stream is lost; re-running
// RunDetached with the same key attaches instead of starting it again.
func TestDetachedExec_SurvivesExecStreamLoss_K8s(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()

	client, restCfg := newTestKubeClient(t)
	ns := newTestNamespace(t, client)
	pm := NewPodManager(client, ns, testImage)
	podName := podReadyOrSkip(t, pm, uniqueRunID("detached"))
	ex := NewExecutor(client, restCfg, ns)

	se := agentlib.StepExec{Key: testExecKey, Detach: func() bool { return true }}
	argv := buildEnvShellCommand(nil, "echo started >> /tmp/starts; sleep 3; echo done", nil)

	// First agent: follow, then lose the stream (cancelled; Detach leaves the
	// step running).
	first, stop := context.WithCancel(ctx)
	go func() { time.Sleep(time.Second); stop() }()
	var out1 strings.Builder
	if _, err := ex.RunDetached(first, podName, "job", se, argv, &out1, &out1); err == nil {
		t.Fatal("first RunDetached: want a cancellation error")
	}

	// Takeover: same key, attach only, resume from the bytes already seen.
	se2 := agentlib.StepExec{Key: se.Key, AttachOnly: true, Offsets: agentlib.LogOffsets{Stdout: int64(out1.Len())}}
	var out2 strings.Builder
	code, err := ex.RunDetached(ctx, podName, "job", se2, argv, &out2, &out2)
	if err != nil || code != 0 {
		t.Fatalf("second RunDetached: code=%d err=%v", code, err)
	}
	if got := strings.Count(out1.String()+out2.String(), "done"); got != 1 {
		t.Fatalf("output %q + %q: want one 'done', got %d", out1.String(), out2.String(), got)
	}

	// Re-running the start with the same key is a no-op: the command ran once.
	var starts strings.Builder
	if _, err := ex.ExecStepArgv(ctx, podName, "job", []string{"cat", "/tmp/starts"}, &starts, &starts); err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(starts.String(), "started"); n != 1 {
		t.Fatalf("command started %d times: %q", n, starts.String())
	}
}
