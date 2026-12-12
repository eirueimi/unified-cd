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
	se := agentlib.StepExec{Key: testExecKey, Offsets: agentlib.LogOffsets{Stdout: 10, Stderr: 3}}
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
	if got := flagValue(fol[0], "--dir"); got != "/.ucd/steps/"+testExecKey {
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
	code, err := runDetached(context.Background(), f, "pod", "job", agentlib.StepExec{Key: testExecKey}, []string{"x"}, &out, io.Discard, fastTimings)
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
	code, err := runDetached(ctx, f, "pod", "job", agentlib.StepExec{Key: testExecKey}, []string{"x"}, io.Discard, io.Discard, fastTimings)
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
	code, err := runDetached(ctx, f, "pod", "job", agentlib.StepExec{Key: testExecKey}, []string{"x"}, io.Discard, io.Discard, fastTimings)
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
	se := agentlib.StepExec{Key: testExecKey, Detach: func() bool { return true }}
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
	se := agentlib.StepExec{Key: testExecKey, AttachOnly: true}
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
	_, err := runDetached(context.Background(), f, "pod", "job", agentlib.StepExec{Key: testExecKey, AttachOnly: true}, []string{"x"}, io.Discard, io.Discard, fastTimings)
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
	code, err := runDetached(context.Background(), f, "pod", "job", agentlib.StepExec{Key: testExecKey}, []string{"x"}, io.Discard, io.Discard, fastTimings)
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
	code, err := runDetached(ctx, f, "pod", "job", agentlib.StepExec{Key: testExecKey}, []string{"x"}, io.Discard, io.Discard, tm)
	if !errors.Is(err, context.Canceled) || code != 137 {
		t.Fatalf("code=%d err=%v", code, err)
	}
	if len(f.signals) < 3 {
		t.Fatalf("signals = %v", f.signals)
	}
}

// fakeClock advances only when sleep is called, so stall tests need no real waits.
type fakeClock struct {
	mu  sync.Mutex
	t   time.Time
	nap []time.Duration
}

func (c *fakeClock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *fakeClock) sleep(ctx context.Context, d time.Duration) bool {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.nap = append(c.nap, d)
	c.mu.Unlock()
	return ctx.Err() == nil
}

func stallTimings(c *fakeClock) detachedTimings {
	return detachedTimings{signalGrace: time.Millisecond, startGrace: time.Second, retryDelay: time.Second,
		stallBudget: 10 * time.Minute, backoffMax: 30 * time.Second, now: c.now, sleep: c.sleep}
}

func TestRunDetached_FollowErrorOutputIsNotCounted(t *testing.T) {
	// The shim writes nothing but step bytes to follow's streams, so after a
	// failed follow the next --stderr-from is exactly the real stderr bytes.
	f := &detachedFake{}
	f.follow = func(_ context.Context, n int, argv []string, stdout, stderr io.Writer) (int, error) {
		if n == 1 {
			io.WriteString(stdout, "abc")
			io.WriteString(stderr, "XY")
			return 1, nil
		}
		if flagValue(argv, "--stdout-from") != "3" || flagValue(argv, "--stderr-from") != "2" {
			t.Errorf("second follow argv = %v", argv)
		}
		return 0, nil
	}
	c := &fakeClock{}
	if code, err := runDetached(context.Background(), f, "p", "job", agentlib.StepExec{Key: testExecKey}, []string{"x"}, io.Discard, io.Discard, stallTimings(c)); err != nil || code != 0 {
		t.Fatalf("code=%d err=%v", code, err)
	}
}

func TestRunDetached_BadFollowInvocationIsTerminal(t *testing.T) {
	f := &detachedFake{follow: func(context.Context, int, []string, io.Writer, io.Writer) (int, error) { return 64, nil }}
	_, err := runDetached(context.Background(), f, "p", "job", agentlib.StepExec{Key: testExecKey}, []string{"x"}, io.Discard, io.Discard, stallTimings(&fakeClock{}))
	if err == nil || !strings.Contains(err.Error(), "bad ucd-sh follow invocation") {
		t.Fatalf("err = %v", err)
	}
	if n := len(f.argvsOf("follow")); n != 1 {
		t.Fatalf("follow retried %d times", n)
	}
}

func TestRunDetached_DiedAfterFollowExitsZero(t *testing.T) {
	f := &detachedFake{}
	f.status = func(n int) string {
		if n == 1 {
			return "running" // wait-started poll
		}
		return "died"
	}
	_, err := runDetached(context.Background(), f, "p", "job", agentlib.StepExec{Key: testExecKey}, []string{"x"}, io.Discard, io.Discard, stallTimings(&fakeClock{}))
	if !errors.Is(err, errDetachedDied) {
		t.Fatalf("err = %v", err)
	}
}

func TestRunDetached_StallGivesUpAfterBudget(t *testing.T) {
	f := &detachedFake{follow: func(context.Context, int, []string, io.Writer, io.Writer) (int, error) {
		return 1, errors.New("connection refused")
	}}
	c := &fakeClock{}
	tm := stallTimings(c)
	tm.podLost = func(context.Context) (bool, error) { return false, errors.New("api server down") }
	_, err := runDetached(context.Background(), f, "p", "job", agentlib.StepExec{Key: testExecKey}, []string{"x"}, io.Discard, io.Discard, tm)
	if err == nil || !strings.Contains(err.Error(), "connection refused") {
		t.Fatalf("err = %v", err)
	}
	if elapsed := c.now().Sub(time.Time{}); elapsed < 10*time.Minute || elapsed > 11*time.Minute {
		t.Fatalf("gave up after %s of fake time, want ~10m", elapsed)
	}
	for _, d := range c.nap {
		if d > 30*time.Second {
			t.Fatalf("backoff %s exceeds cap", d)
		}
	}
}

func TestRunDetached_OutageShorterThanBudgetRecovers(t *testing.T) {
	c := &fakeClock{}
	f := &detachedFake{}
	f.follow = func(ctx context.Context, n int, _ []string, _, _ io.Writer) (int, error) {
		if c.now().Sub(time.Time{}) < 5*time.Minute {
			return 1, errors.New("connection refused")
		}
		return 0, nil
	}
	tm := stallTimings(c)
	tm.podLost = func(context.Context) (bool, error) { return false, errors.New("api server down") }
	code, err := runDetached(context.Background(), f, "p", "job", agentlib.StepExec{Key: testExecKey}, []string{"x"}, io.Discard, io.Discard, tm)
	if err != nil || code != 0 {
		t.Fatalf("code=%d err=%v", code, err)
	}
}

func TestRunDetached_PodGoneReturnsAtOnce(t *testing.T) {
	f := &detachedFake{follow: func(context.Context, int, []string, io.Writer, io.Writer) (int, error) {
		return 1, errors.New("pods \"p\" not found")
	}}
	c := &fakeClock{}
	tm := stallTimings(c)
	tm.podLost = func(context.Context) (bool, error) { return true, nil }
	_, err := runDetached(context.Background(), f, "p", "job", agentlib.StepExec{Key: testExecKey}, []string{"x"}, io.Discard, io.Discard, tm)
	if err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("err = %v", err)
	}
	if n := len(f.argvsOf("follow")); n != 1 || len(c.nap) != 0 {
		t.Fatalf("follows=%d naps=%v", n, c.nap)
	}
}

func startFlags(f *detachedFake) []string {
	var out []string
	for _, a := range f.argvsOf("exec-detached") {
		if strings.Contains(strings.Join(a, " "), "--attach-only") {
			out = append(out, "attach-only")
		} else {
			out = append(out, "start")
		}
	}
	return out
}

// A resumed execution whose directory exists is only attached to, never
// started again.
func TestRunDetached_ResumeAttachesToExistingDir(t *testing.T) {
	f := &detachedFake{}
	se := agentlib.StepExec{Key: testExecKey, Resume: true}
	if _, err := runDetached(context.Background(), f, "pod", "job", se, []string{"x"}, io.Discard, io.Discard, fastTimings); err != nil {
		t.Fatal(err)
	}
	if got := startFlags(f); strings.Join(got, ",") != "attach-only" {
		t.Fatalf("exec-detached calls = %v, want only attach-only", got)
	}
}

// A resumed execution whose directory is absent (the previous agent was lost
// before it created it) is started, under the same key.
func TestRunDetached_ResumeStartsWhenDirAbsent(t *testing.T) {
	f := &detachedFake{}
	f.start = func(argv []string, _, stderr io.Writer) (int, error) {
		if strings.Contains(strings.Join(argv, " "), "--attach-only") {
			io.WriteString(stderr, "[ucd-sh] exec-detached: step directory missing\n")
			return 3, nil
		}
		return 0, nil
	}
	se := agentlib.StepExec{Key: testExecKey, Resume: true}
	if _, err := runDetached(context.Background(), f, "pod", "job", se, []string{"x"}, io.Discard, io.Discard, fastTimings); err != nil {
		t.Fatal(err)
	}
	if got := startFlags(f); strings.Join(got, ",") != "attach-only,start" {
		t.Fatalf("exec-detached calls = %v, want attach-only then start", got)
	}
}

// A new start has no reason to find its directory already there (only this
// agent knows the nonce, and it issues one start), so exit 4 is an error and
// the agent does not follow the directory.
func TestRunDetached_NewStartExit4IsAnError(t *testing.T) {
	f := &detachedFake{}
	f.start = func(_ []string, _, stderr io.Writer) (int, error) {
		io.WriteString(stderr, "[ucd-sh] exec-detached: step directory already exists\n")
		return 4, nil
	}
	_, err := runDetached(context.Background(), f, "pod", "job", agentlib.StepExec{Key: testExecKey}, []string{"x"}, io.Discard, io.Discard, fastTimings)
	if err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("err = %v", err)
	}
	if len(f.argvsOf("follow")) != 0 {
		t.Fatal("a directory found on a new start was followed")
	}
}

// A foreign directory (exit 5, not owned by the exec user with mode 0700) is
// refused on a resume too.
func TestRunDetached_ForeignDirIsRefused(t *testing.T) {
	f := &detachedFake{}
	f.start = func(_ []string, _, stderr io.Writer) (int, error) {
		io.WriteString(stderr, "[ucd-sh] exec-detached: step directory is not owned by the caller with mode 0700\n")
		return 5, nil
	}
	for _, se := range []agentlib.StepExec{{Key: testExecKey}, {Key: testExecKey, Resume: true}, {Key: testExecKey, AttachOnly: true}} {
		_, err := runDetached(context.Background(), f, "pod", "job", se, []string{"x"}, io.Discard, io.Discard, fastTimings)
		if err == nil || !strings.Contains(err.Error(), "exited 5") {
			t.Fatalf("%+v: err = %v", se, err)
		}
	}
	if len(f.argvsOf("follow")) != 0 {
		t.Fatal("a foreign directory was followed")
	}
}

// Any other start failure is an error.
func TestRunDetached_NewStartOtherFailureIsAnError(t *testing.T) {
	f := &detachedFake{}
	f.start = func(_ []string, _, stderr io.Writer) (int, error) {
		io.WriteString(stderr, "[ucd-sh] exec-detached: step directory is not a real directory\n")
		return 1, nil
	}
	_, err := runDetached(context.Background(), f, "pod", "job", agentlib.StepExec{Key: testExecKey}, []string{"x"}, io.Discard, io.Discard, fastTimings)
	if err == nil || !strings.Contains(err.Error(), "not a real directory") {
		t.Fatalf("err = %v", err)
	}
}

// An intent from v0.29.0 holds a plain key: resumed, it is attached to, or
// started under that name when the directory is absent.
func TestRunDetached_ResumeWithNonceLessKey(t *testing.T) {
	old := "0123456789abcdef0123456789abcdef"
	f := &detachedFake{}
	if _, err := runDetached(context.Background(), f, "pod", "job", agentlib.StepExec{Key: old, Resume: true}, []string{"x"}, io.Discard, io.Discard, fastTimings); err != nil {
		t.Fatal(err)
	}
	if got := startFlags(f); strings.Join(got, ",") != "attach-only" {
		t.Fatalf("existing dir: exec-detached calls = %v", got)
	}

	f = &detachedFake{}
	f.start = func(argv []string, _, _ io.Writer) (int, error) {
		if strings.Contains(strings.Join(argv, " "), "--attach-only") {
			return 3, nil
		}
		return 0, nil
	}
	if _, err := runDetached(context.Background(), f, "pod", "job", agentlib.StepExec{Key: old, Resume: true}, []string{"x"}, io.Discard, io.Discard, fastTimings); err != nil {
		t.Fatal(err)
	}
	if got := startFlags(f); strings.Join(got, ",") != "attach-only,start" {
		t.Fatalf("absent dir: exec-detached calls = %v", got)
	}
	for _, a := range f.argvsOf("exec-detached") {
		if flagValue(a, "--dir") != "/.ucd/steps/"+old {
			t.Fatalf("dir = %q, want the plain key", flagValue(a, "--dir"))
		}
	}
}

// Resume where the directory appears between the attach and the start (exit 4)
// attaches too.
func TestRunDetached_ResumeStartRaceAttaches(t *testing.T) {
	f := &detachedFake{}
	f.start = func(argv []string, _, _ io.Writer) (int, error) {
		if strings.Contains(strings.Join(argv, " "), "--attach-only") {
			return 3, nil
		}
		return 4, nil
	}
	code, err := runDetached(context.Background(), f, "pod", "job", agentlib.StepExec{Key: testExecKey, Resume: true}, []string{"x"}, io.Discard, io.Discard, fastTimings)
	if err != nil || code != 0 {
		t.Fatalf("code=%d err=%v", code, err)
	}
}

// AttachOnly wins over Resume: a missing directory is never started.
func TestRunDetached_AttachOnlyWithResumeNeverStarts(t *testing.T) {
	f := &detachedFake{}
	f.start = func(_ []string, _, _ io.Writer) (int, error) { return 3, nil }
	_, err := runDetached(context.Background(), f, "pod", "job", agentlib.StepExec{Key: testExecKey, AttachOnly: true, Resume: true}, []string{"x"}, io.Discard, io.Discard, fastTimings)
	if !errors.Is(err, agentlib.ErrStepDirMissing) {
		t.Fatalf("err = %v", err)
	}
	if got := startFlags(f); strings.Join(got, ",") != "attach-only" {
		t.Fatalf("exec-detached calls = %v", got)
	}
}

// testExecKey is a well-formed exec key (hash and nonce) for tests that go
// through Executor.RunDetached, which refuses any other shape.
var testExecKey = strings.Repeat("a", 32) + "-" + strings.Repeat("b", 32)

func TestRunDetached_MalformedExecKeyFailsBeforeAnyExec(t *testing.T) {
	h := strings.Repeat("a", 32)
	for name, key := range map[string]string{
		"traversal":   "../x",
		"uppercase":   strings.ToUpper(h),
		"wrong len":   h[:31],
		"extra":       testExecKey + "-aa",
		"path inside": h + "-/../../etc",
		"empty":       "",
	} {
		t.Run(name, func(t *testing.T) {
			f := &detachedFake{}
			code, err := runDetached(context.Background(), f, "pod", "job", agentlib.StepExec{Key: key, Resume: true}, []string{"x"}, io.Discard, io.Discard, fastTimings)
			if len(f.argvsOf("exec-detached")) != 0 {
				t.Fatal("nothing may be exec'd for a malformed key")
			}
			if err == nil || code != -1 {
				t.Fatalf("want an error and -1, got %d, %v", code, err)
			}
			if key != "" && !strings.Contains(err.Error(), "malformed exec key") {
				t.Fatalf("error should name the malformed key, got %v", err)
			}
		})
	}
	if err := checkExecKey("pod", "job", agentlib.StepExec{Key: strings.Repeat("a", 32)}); err != nil {
		t.Fatalf("a legacy plain key is accepted (with a log line): %v", err)
	}
	if err := checkExecKey("pod", "job", agentlib.StepExec{Key: testExecKey}); err != nil {
		t.Fatalf("a nonce key is accepted: %v", err)
	}
}
