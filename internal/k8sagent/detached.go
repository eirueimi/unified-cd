package k8sagent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	agentlib "github.com/eirueimi/unified-cd/internal/agent"
)

// followUsageExit is `ucd-sh follow`'s exit status for a bad invocation.
const followUsageExit = 64

const (
	// signalGrace is how long a cancelled step gets to exit after SIGTERM
	// before it is sent SIGKILL (and again how long to wait after SIGKILL).
	signalGrace = 10 * time.Second
	// detachedStartGrace bounds how long a step may stay in the "starting"
	// state (supervisor alive, command not launched) before it is given up.
	detachedStartGrace = 30 * time.Second
	// followRetryDelay is the pause before re-following after a dropped stream.
	followRetryDelay = time.Second

	// detachedStallBudget is how long follow/status may fail without progress
	// before runDetached gives up. It matches the controller's default takeover
	// timeout, so an API-server or network outage does not fail a durable step
	// sooner than a takeover would have.
	detachedStallBudget = 10 * time.Minute
	// detachedBackoffMax caps the retry backoff while stalled.
	detachedBackoffMax = 30 * time.Second

	detachedStepsDir = "/.ucd/steps"
)

// errDetachedStartLost means the step's directory exists but the command was
// never launched (the supervisor start was interrupted). The orchestrator
// reports it as an exec error.
var errDetachedStartLost = errors.New("step start was interrupted before the command was launched")

// errDetachedDied means the step's supervisor is gone without an exit record.
var errDetachedDied = errors.New("the step's supervisor process died without recording an exit code (the container may have been restarted or OOM-killed)")

// detachedExecer is the exec seam of runDetached; *Executor satisfies it.
type detachedExecer interface {
	execArgv(ctx context.Context, podName, container string, cmd []string, stdout, stderr io.Writer) (int, error)
}

// detachedTimings are the waits and hooks of runDetached, injectable for tests.
type detachedTimings struct {
	signalGrace, startGrace, retryDelay time.Duration
	// stallBudget and backoffMax bound retrying while follow/status fail with
	// no progress; zero values mean detachedStallBudget and detachedBackoffMax.
	stallBudget, backoffMax time.Duration
	// now and sleep default to the wall clock; tests inject a fake one.
	now   func() time.Time
	sleep func(ctx context.Context, d time.Duration) bool
	// podLost reports that the pod or the step's container is gone for good, so
	// retrying is pointless. An error means it could not be determined (the API
	// server may be down), which keeps retrying. Nil means "unknown".
	podLost func(ctx context.Context) (bool, error)
}

func (tm detachedTimings) withDefaults() detachedTimings {
	if tm.stallBudget == 0 {
		tm.stallBudget = detachedStallBudget
	}
	if tm.backoffMax == 0 {
		tm.backoffMax = detachedBackoffMax
	}
	if tm.now == nil {
		tm.now = time.Now
	}
	if tm.sleep == nil {
		tm.sleep = sleepCtx
	}
	return tm
}

// stall tracks consecutive failures without progress.
type stall struct {
	since   time.Time
	backoff time.Duration
}

// wait is called after a failure with no progress. It returns a non-nil error
// when retrying is pointless (pod lost, or the stall budget is spent) and
// otherwise sleeps with backoff; ok is false when ctx ended during the sleep.
func (r *detachedRun) wait(ctx context.Context, st *stall, cause error) (ok bool, err error) {
	if st.since.IsZero() {
		st.since = r.tm.now()
		st.backoff = r.tm.retryDelay
	}
	// Credentials the API server no longer accepts mean the agent itself is
	// going away; retrying for the stall budget would only delay the end of
	// the attempt (the caller marks the journal lost and the step stays open).
	if isIdentityRevoked(cause) {
		return false, fmt.Errorf("agent credentials revoked: %w", cause)
	}
	if r.tm.podLost != nil {
		lost, perr := r.tm.podLost(ctx)
		if perr != nil && isIdentityRevoked(perr) {
			return false, fmt.Errorf("agent credentials revoked: %w", perr)
		}
		if perr == nil && lost {
			return false, fmt.Errorf("lost contact with detached step: the pod or its container is gone: %w", causeOrUnknown(cause))
		}
	}
	if r.tm.now().Sub(st.since) >= r.tm.stallBudget {
		return false, fmt.Errorf("lost contact with detached step for %s: %w", r.tm.stallBudget, causeOrUnknown(cause))
	}
	d := st.backoff
	if st.backoff *= 2; st.backoff > r.tm.backoffMax {
		st.backoff = r.tm.backoffMax
	}
	return r.tm.sleep(ctx, d), nil
}

func causeOrUnknown(err error) error {
	if err == nil {
		return errors.New("unknown error")
	}
	return err
}

// defaultDetachedTimings builds the production timings for e's pod.
func (e *Executor) detachedTimings(podName, container string) detachedTimings {
	return detachedTimings{
		signalGrace: signalGrace, startGrace: detachedStartGrace, retryDelay: followRetryDelay,
		podLost: func(ctx context.Context) (bool, error) { return e.podLost(ctx, podName, container) },
	}
}

// podLost reports whether the pod is gone or has finished, or the named
// container has terminated.
func (e *Executor) podLost(ctx context.Context, podName, container string) (bool, error) {
	if container == "" {
		container = "job"
	}
	pctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	pod, err := e.client.CoreV1().Pods(e.namespace).Get(pctx, podName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if pod.DeletionTimestamp != nil || pod.Status.Phase == corev1.PodFailed || pod.Status.Phase == corev1.PodSucceeded {
		return true, nil
	}
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.Name == container && cs.State.Terminated != nil {
			return true, nil
		}
	}
	return false, nil
}

// RunDetached runs argv in the pod's container under the in-pod ucd-sh
// supervisor so the step survives the agent: it starts the step (a no-op when
// se.Key's directory already exists), follows its output from se.Offsets and
// returns the step's exit code. A dropped follow stream is resumed from the
// bytes already delivered. When ctx ends, the step is signalled TERM then KILL
// unless se.Detach reports the agent itself is stopping, in which case the
// step is left running and ctx.Err() is returned.
func (e *Executor) RunDetached(ctx context.Context, podName, container string, se agentlib.StepExec, argv []string, stdout, stderr io.Writer) (int, error) {
	return runDetached(ctx, e, podName, container, se, argv, stdout, stderr, e.detachedTimings(podName, container))
}

type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

type detachedRun struct {
	ex               detachedExecer
	pod, container   string
	se               agentlib.StepExec
	dir              string
	out, errw        *countingWriter
	outBase, errBase int64
	tm               detachedTimings
}

func runDetached(ctx context.Context, ex detachedExecer, podName, container string, se agentlib.StepExec, argv []string, stdout, stderr io.Writer, tm detachedTimings) (int, error) {
	tm = tm.withDefaults()
	if se.Key == "" {
		return -1, errors.New("detached step has no exec key")
	}
	if err := checkExecKey(podName, container, se); err != nil {
		return -1, err
	}
	r := &detachedRun{
		ex: ex, pod: podName, container: container, se: se,
		dir:     detachedStepsDir + "/" + se.Key,
		out:     &countingWriter{w: stdout},
		errw:    &countingWriter{w: stderr},
		outBase: se.Offsets.Stdout, errBase: se.Offsets.Stderr,
		tm: tm,
	}

	// A new execution is started with a plain "exec-detached", which refuses a
	// nonce-named step directory that already exists (exit 4, or 5 when it is
	// foreign: not owned by the exec user with mode 0700). The name is
	// unguessable before the start but readable in the PID namespace afterwards,
	// so a new start treats exit 4 as an error; only a resume, which expects the
	// directory, attaches on it. An execution a
	// previous agent may have started (se.Resume: the key came back from the
	// journal) is attached to first, and started only when its directory is
	// absent; that includes an intent journaled by v0.29.0 under a plain
	// (nonce-less) key, which is then started under that name. Both forms use
	// the --attach-only flag every shim version has, so a pod whose shim predates
	// nonces still works.
	attach := se.AttachOnly || se.Resume
	startStep := func(attachOnly bool) (int, error) {
		start := []string{ucdShimPath, "exec-detached", "--dir", r.dir}
		if attachOnly {
			start = append(start, "--attach-only")
		}
		start = append(start, "--")
		start = append(start, argv...)
		var startErr bytes.Buffer
		code, err := ex.execArgv(ctx, podName, container, start, io.Discard, &startErr)
		switch {
		case err != nil:
			if ctx.Err() != nil {
				return 0, ctx.Err()
			}
			return -1, fmt.Errorf("start detached step: %w", err)
		case code == 3 || code == 4:
			return code, nil
		case code != 0:
			return -1, fmt.Errorf("start detached step: ucd-sh exec-detached exited %d: %s", code, strings.TrimSpace(startErr.String()))
		}
		return 0, nil
	}
	code, err := startStep(attach)
	if err == nil && code == 3 && se.Resume && !se.AttachOnly {
		code, err = startStep(false) // nothing was started yet: start it now
	}
	switch {
	case err != nil && ctx.Err() != nil && errors.Is(err, ctx.Err()):
		return r.stop(ctx)
	case err != nil:
		return -1, err
	case code == 3:
		return -1, agentlib.ErrStepDirMissing
	case code == 4 && !se.Resume:
		return -1, errors.New("start detached step: the step directory already exists although this start is new")
	}
	// code 4 on a resume's start: the directory (owned by us, mode 0700, the
	// shim checked) appeared between the attach and the start; follow it.

	if err := r.waitStarted(ctx); err != nil {
		if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
			return r.stop(ctx)
		}
		return -1, err
	}

	var st stall
	for {
		before := r.out.n + r.errw.n
		code, err := r.follow(ctx)
		if ctx.Err() != nil {
			return r.stop(ctx)
		}
		if err == nil && code == 0 {
			state, n, serr := r.status(ctx)
			if ctx.Err() != nil {
				return r.stop(ctx)
			}
			if serr == nil && state == "exited" {
				return n, nil
			}
			if serr == nil && state == "died" {
				return -1, errDetachedDied
			}
			err = serr
			if err == nil {
				err = fmt.Errorf("step is %q after its output ended", state)
			}
		} else if err == nil && code == 2 {
			return -1, errDetachedDied
		} else if err == nil && code == followUsageExit {
			return -1, errors.New("bad ucd-sh follow invocation (agent and shim versions may differ)")
		} else if err == nil {
			err = fmt.Errorf("ucd-sh follow exited %d", code)
		}
		if r.out.n+r.errw.n > before {
			st = stall{}
		}
		ok, werr := r.wait(ctx, &st, err)
		if werr != nil {
			return -1, werr
		}
		if !ok {
			return r.stop(ctx)
		}
	}
}

func (r *detachedRun) follow(ctx context.Context) (int, error) {
	argv := []string{ucdShimPath, "follow", "--dir", r.dir,
		"--stdout-from", strconv.FormatInt(r.outBase+r.out.n, 10),
		"--stderr-from", strconv.FormatInt(r.errBase+r.errw.n, 10)}
	return r.ex.execArgv(ctx, r.pod, r.container, argv, r.out, r.errw)
}

// status runs `ucd-sh status` and returns the state and, for "exited", the code.
func (r *detachedRun) status(ctx context.Context) (state string, code int, err error) {
	var out, errOut bytes.Buffer
	ec, err := r.ex.execArgv(ctx, r.pod, r.container, []string{ucdShimPath, "status", "--dir", r.dir}, &out, &errOut)
	if err != nil {
		return "", 0, err
	}
	if ec != 0 {
		return "", 0, fmt.Errorf("ucd-sh status exited %d: %s", ec, strings.TrimSpace(errOut.String()))
	}
	f := strings.Fields(out.String())
	if len(f) == 0 {
		return "", 0, errors.New("ucd-sh status printed nothing")
	}
	if f[0] == "exited" {
		if len(f) != 2 {
			return "", 0, fmt.Errorf("unparseable status %q", strings.TrimSpace(out.String()))
		}
		n, perr := strconv.Atoi(f[1])
		if perr != nil {
			return "", 0, fmt.Errorf("unparseable status %q", strings.TrimSpace(out.String()))
		}
		return "exited", n, nil
	}
	return f[0], 0, nil
}

// waitStarted returns once the step is running or exited, so that follow does
// not poll a step whose command was never launched.
func (r *detachedRun) waitStarted(ctx context.Context) error {
	began := r.tm.now()
	var stl stall
	for {
		st, _, err := r.status(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		switch {
		case err != nil:
			ok, werr := r.wait(ctx, &stl, err)
			if werr != nil {
				return werr
			}
			if !ok {
				return ctx.Err()
			}
			continue
		case st == "running" || st == "exited":
			return nil
		case st == "died":
			return errDetachedDied
		case st == "missing":
			return agentlib.ErrStepDirMissing
		case st == "starting":
			if r.tm.now().Sub(began) >= r.tm.startGrace {
				return errDetachedStartLost
			}
		default:
			return fmt.Errorf("unexpected detached step state %q", st)
		}
		stl = stall{}
		if !r.tm.sleep(ctx, r.tm.retryDelay) {
			return ctx.Err()
		}
	}
}

// stop handles ctx ending. A stop the agent itself caused (se.Detach) leaves
// the step running for the next agent and never signals it.
func (r *detachedRun) stop(ctx context.Context) (int, error) {
	if r.se.Detach != nil && r.se.Detach() {
		return -1, ctx.Err()
	}
	bg := context.WithoutCancel(ctx)
	r.signal(bg, "TERM")
	if !r.followFor(bg, r.tm.signalGrace) {
		r.signal(bg, "KILL")
		r.followFor(bg, r.tm.signalGrace)
	}
	if st, n, err := r.status(bg); err == nil && st == "exited" {
		return n, ctx.Err()
	}
	return -1, ctx.Err()
}

// signal delivers sig, retrying while the step is still "starting" (the shim
// refuses to signal before a pid is recorded). Best effort: it gives up when
// the step is gone or after the start grace.
func (r *detachedRun) signal(ctx context.Context, sig string) {
	deadline := time.Now().Add(r.tm.startGrace)
	for {
		ec, err := r.ex.execArgv(ctx, r.pod, r.container, []string{ucdShimPath, "signal", "--dir", r.dir, sig}, io.Discard, io.Discard)
		if err == nil && ec == 0 {
			return
		}
		if st, _, serr := r.status(ctx); serr == nil && st != "starting" && st != "running" {
			return // exited, died or missing: nothing left to signal
		}
		if time.Now().After(deadline) || !sleepCtx(ctx, r.tm.retryDelay) {
			return
		}
	}
}

// followFor follows the step until it ends or d elapses, and reports whether
// the step ended.
func (r *detachedRun) followFor(ctx context.Context, d time.Duration) bool {
	fctx, cancel := context.WithTimeout(ctx, d)
	defer cancel()
	for {
		code, err := r.follow(fctx)
		if fctx.Err() != nil {
			return false
		}
		if err == nil && code == 0 {
			return true
		}
		if err == nil && code == 2 {
			return false // supervisor gone; KILL may still reach the group
		}
		if !sleepCtx(fctx, r.tm.retryDelay) {
			return false
		}
	}
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// checkExecKey is the gate every detached step passes before its key is joined
// into a path. The key's shape also selects the shim's legacy (no owner check)
// behaviour, so a key read back from the journal that is not exactly a hash or
// a hash-nonce fails the step; it is neither used nor replaced by a fresh one.
func checkExecKey(podName, container string, se agentlib.StepExec) error {
	if !agentlib.ValidExecKey(se.Key) {
		return fmt.Errorf("detached step has a malformed exec key (%d bytes; want 32 lowercase hex characters, optionally followed by \"-\" and 32 more): the run's journal is corrupt or was not written by an agent", len(se.Key))
	}
	if !agentlib.ExecKeyHasNonce(se.Key) {
		// Only an open attempt journaled by a v0.29.0 agent carries one.
		slog.Info("k8s: detached step uses a legacy exec key without a nonce (journaled by a v0.29.0 agent)", "pod", podName, "container", container)
	}
	return nil
}
