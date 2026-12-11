package k8sagent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	agentlib "github.com/eirueimi/unified-cd/internal/agent"
)

// detachedFake scripts the ucd-sh subcommands runDetached drives. Each field
// is optional; an unset one behaves as a quiet success.
type detachedFake struct {
	mu      sync.Mutex
	calls   [][]string // every argv, in order
	start   func(argv []string, stdout, stderr io.Writer) (int, error)
	follow  func(ctx context.Context, n int, argv []string, stdout, stderr io.Writer) (int, error)
	status  func(n int) string
	signal  func(n int, sig string) int
	follows int
	signals []string
}

func (f *detachedFake) execArgv(ctx context.Context, _, _ string, argv []string, stdout, stderr io.Writer) (int, error) {
	f.mu.Lock()
	f.calls = append(f.calls, append([]string(nil), argv...))
	f.mu.Unlock()
	if len(argv) < 2 || argv[0] != ucdShimPath {
		return 1, fmt.Errorf("unexpected argv %v", argv)
	}
	switch argv[1] {
	case "exec-detached":
		if f.start != nil {
			return f.start(argv, stdout, stderr)
		}
		return 0, nil
	case "follow":
		f.mu.Lock()
		f.follows++
		n := f.follows
		f.mu.Unlock()
		if f.follow != nil {
			return f.follow(ctx, n, argv, stdout, stderr)
		}
		return 0, nil
	case "status":
		f.mu.Lock()
		n := 0
		for _, c := range f.calls {
			if c[1] == "status" {
				n++
			}
		}
		f.mu.Unlock()
		out := "exited 0"
		if f.status != nil {
			out = f.status(n)
		}
		fmt.Fprintln(stdout, out)
		return 0, nil
	case "signal":
		sig := argv[len(argv)-1]
		f.mu.Lock()
		f.signals = append(f.signals, sig)
		n := len(f.signals)
		f.mu.Unlock()
		if f.signal != nil {
			return f.signal(n, sig), nil
		}
		return 0, nil
	}
	return 1, fmt.Errorf("unexpected subcommand %q", argv[1])
}

func (f *detachedFake) argvsOf(sub string) [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out [][]string
	for _, c := range f.calls {
		if c[1] == sub {
			out = append(out, c)
		}
	}
	return out
}

var fastTimings = detachedTimings{signalGrace: 80 * time.Millisecond, startGrace: 80 * time.Millisecond, retryDelay: 5 * time.Millisecond}

func flagValue(argv []string, name string) string {
	for i, a := range argv {
		if a == name && i+1 < len(argv) {
			return argv[i+1]
		}
	}
	return ""
}

func TestRunDetached_ResumeFollowsFromOffsets(t *testing.T) {
	f := &detachedFake{}
	se := agentlib.StepExec{Key: "r1.s0.a1", Offsets: agentlib.LogOffsets{Stdout: 10, Stderr: 3}}
	code, err := runDetached(context.Background(), f, "pod", "job", se, []string{"echo", "x"}, io.Discard, io.Discard, fastTimings)
	if err != nil || code != 0 {
		t.Fatalf("code=%d err=%v", code, err)
	}
	fol := f.argvsOf("follow")
	if len(fol) != 1 {
		t.Fatalf("follow calls = %d", len(fol))
	}
	if flagValue(fol[0], "--stdout-from") != "10" || flagValue(fol[0], "--stderr-from") != "3" {
		t.Fatalf("follow argv = %v", fol[0])
	}
	if got := flagValue(fol[0], "--dir"); got != "/.ucd/steps/r1.s0.a1" {
		t.Fatalf("dir = %q", got)
	}
	start := f.argvsOf("exec-detached")[0]
	if strings.Join(start[len(start)-2:], " ") != "echo x" || strings.Contains(strings.Join(start, " "), "--attach-only") {
		t.Fatalf("start argv = %v", start)
	}
}

func TestRunDetached_FollowDropReconnectsFromCountedOffsets(t *testing.T) {
	f := &detachedFake{}
	f.follow = func(_ context.Context, n int, argv []string, stdout, _ io.Writer) (int, error) {
		if n == 1 {
			io.WriteString(stdout, "hello")
			return 1, errors.New("stream reset")
		}
		if got := flagValue(argv, "--stdout-from"); got != "5" {
			t.Errorf("second follow --stdout-from = %q, want 5", got)
		}
		io.WriteString(stdout, " world")
		return 0, nil
	}
	var out strings.Builder
	code, err := runDetached(context.Background(), f, "pod", "job", agentlib.StepExec{Key: "k"}, []string{"x"}, &out, io.Discard, fastTimings)
	if err != nil || code != 0 {
		t.Fatalf("code=%d err=%v", code, err)
	}
	if out.String() != "hello world" {
		t.Fatalf("output = %q", out.String())
	}
	if n := len(f.argvsOf("exec-detached")); n != 1 {
		t.Fatalf("start ran %d times", n)
	}
}

// cancelFake follows until ctx ends or KILL arrives.
func cancelFake() (*detachedFake, *atomic.Bool) {
	killed := &atomic.Bool{}
	f := &detachedFake{}
	f.follow = func(ctx context.Context, _ int, _ []string, _, _ io.Writer) (int, error) {
		for !killed.Load() {
			select {
			case <-ctx.Done():
				return 1, ctx.Err()
			case <-time.After(2 * time.Millisecond):
			}
		}
		return 0, nil
	}
	f.status = func(int) string {
		if killed.Load() {
			return "exited 137"
		}
		return "running"
	}
	f.signal = func(_ int, sig string) int {
		if sig == "KILL" {
			killed.Store(true)
		}
		return 0
	}
	return f, killed
}

func TestRunDetached_CancelSignalsTermThenKill(t *testing.T) {
	f, _ := cancelFake()
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(30 * time.Millisecond); cancel() }()
	code, err := runDetached(ctx, f, "pod", "job", agentlib.StepExec{Key: "k"}, []string{"x"}, io.Discard, io.Discard, fastTimings)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if code != 137 {
		t.Fatalf("code = %d", code)
	}
	if got := strings.Join(f.signals, ","); got != "TERM,KILL" {
		t.Fatalf("signals = %s", got)
	}
}

func TestRunDetached_CancelTermExitsWithinGraceSkipsKill(t *testing.T) {
	termed := &atomic.Bool{}
	f := &detachedFake{}
	f.follow = func(ctx context.Context, _ int, _ []string, _, _ io.Writer) (int, error) {
		for !termed.Load() {
			select {
			case <-ctx.Done():
				return 1, ctx.Err()
			case <-time.After(2 * time.Millisecond):
			}
		}
		return 0, nil
	}
	f.status = func(int) string {
		if termed.Load() {
			return "exited 143"
		}
		return "running"
	}
	f.signal = func(_ int, sig string) int { termed.Store(true); return 0 }
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(20 * time.Millisecond); cancel() }()
	code, err := runDetached(ctx, f, "pod", "job", agentlib.StepExec{Key: "k"}, []string{"x"}, io.Discard, io.Discard, fastTimings)
	if !errors.Is(err, context.Canceled) || code != 143 {
		t.Fatalf("code=%d err=%v", code, err)
	}
	if got := strings.Join(f.signals, ","); got != "TERM" {
		t.Fatalf("signals = %s", got)
	}
}

// Review focus: a stop the agent itself initiated (Detach) must never signal
// the step, or the takeover agent would find it killed.
func TestRunDetached_DetachedStopDoesNotSignal(t *testing.T) {
	f, _ := cancelFake()
	ctx, cancel := context.WithCancel(context.Background())
	se := agentlib.StepExec{Key: "k", Detach: func() bool { return true }}
	go func() { time.Sleep(20 * time.Millisecond); cancel() }()
	_, err := runDetached(ctx, f, "pod", "job", se, []string{"x"}, io.Discard, io.Discard, fastTimings)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if n := len(f.argvsOf("signal")); n != 0 {
		t.Fatalf("signal exec issued %d times", n)
	}
}

func TestRunDetached_AttachOnlyMissingMapsError(t *testing.T) {
	f := &detachedFake{}
	f.start = func(_ []string, _, stderr io.Writer) (int, error) {
		io.WriteString(stderr, "[ucd-sh] exec-detached: detached step directory is missing\n")
		return 3, nil
	}
	se := agentlib.StepExec{Key: "k", AttachOnly: true}
	_, err := runDetached(context.Background(), f, "pod", "job", se, []string{"x"}, io.Discard, io.Discard, fastTimings)
	if !errors.Is(err, agentlib.ErrStepDirMissing) {
		t.Fatalf("err = %v", err)
	}
	if !strings.Contains(strings.Join(f.argvsOf("exec-detached")[0], " "), "--attach-only") {
		t.Fatalf("missing --attach-only: %v", f.argvsOf("exec-detached")[0])
	}
}

func TestRunDetached_StartingTooLongFails(t *testing.T) {
	f := &detachedFake{status: func(int) string { return "starting" }}
	_, err := runDetached(context.Background(), f, "pod", "job", agentlib.StepExec{Key: "k", AttachOnly: true}, []string{"x"}, io.Discard, io.Discard, fastTimings)
	if !errors.Is(err, errDetachedStartLost) {
		t.Fatalf("err = %v", err)
	}
	if n := len(f.argvsOf("follow")); n != 0 {
		t.Fatalf("followed a step that never started (%d)", n)
	}
}

func TestRunDetached_DiedIsTerminalFailure(t *testing.T) {
	f := &detachedFake{}
	f.follow = func(_ context.Context, _ int, _ []string, _, stderr io.Writer) (int, error) {
		return 2, nil
	}
	code, err := runDetached(context.Background(), f, "pod", "job", agentlib.StepExec{Key: "k"}, []string{"x"}, io.Discard, io.Discard, fastTimings)
	if err == nil || !strings.Contains(err.Error(), "died") {
		t.Fatalf("code=%d err=%v", code, err)
	}
	if n := len(f.argvsOf("follow")); n != 1 {
		t.Fatalf("follow retried after died (%d)", n)
	}
}

func TestRunDetached_SignalRetriedWhileStarting(t *testing.T) {
	f, _ := cancelFake()
	inner := f.signal
	f.signal = func(n int, sig string) int {
		if n <= 2 {
			return 1 // "step has not started yet"
		}
		return inner(n, sig)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(20 * time.Millisecond); cancel() }()
	tm := fastTimings
	tm.signalGrace = 300 * time.Millisecond
	tm.startGrace = time.Second
	// status stays "running" for the wait-started poll, so signal failures are retried.
	code, err := runDetached(ctx, f, "pod", "job", agentlib.StepExec{Key: "k"}, []string{"x"}, io.Discard, io.Discard, tm)
	if !errors.Is(err, context.Canceled) || code != 137 {
		t.Fatalf("code=%d err=%v", code, err)
	}
	if len(f.signals) < 3 {
		t.Fatalf("signals = %v", f.signals)
	}
}
