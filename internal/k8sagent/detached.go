package k8sagent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	agentlib "github.com/eirueimi/unified-cd/internal/agent"
)

const (
	// signalGrace is how long a cancelled step gets to exit after SIGTERM
	// before it is sent SIGKILL (and again how long to wait after SIGKILL).
	signalGrace = 10 * time.Second
	// detachedStartGrace bounds how long a step may stay in the "starting"
	// state (supervisor alive, command not launched) before it is given up.
	detachedStartGrace = 30 * time.Second
	// followRetryDelay is the pause before re-following after a dropped stream.
	followRetryDelay = time.Second

	// maxDetachedFailures is the number of consecutive follow/status failures
	// without progress after which runDetached gives up. A pod that is gone
	// fails every exec at once, and the caller can only explain the loss
	// (explainPodLoss) once this returns.
	maxDetachedFailures = 30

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

// detachedTimings are the waits of runDetached, injectable for tests.
type detachedTimings struct {
	signalGrace, startGrace, retryDelay time.Duration
}

var defaultDetachedTimings = detachedTimings{signalGrace: signalGrace, startGrace: detachedStartGrace, retryDelay: followRetryDelay}

// RunDetached runs argv in the pod's container under the in-pod ucd-sh
// supervisor so the step survives the agent: it starts the step (a no-op when
// se.Key's directory already exists), follows its output from se.Offsets and
// returns the step's exit code. A dropped follow stream is resumed from the
// bytes already delivered. When ctx ends, the step is signalled TERM then KILL
// unless se.Detach reports the agent itself is stopping, in which case the
// step is left running and ctx.Err() is returned.
func (e *Executor) RunDetached(ctx context.Context, podName, container string, se agentlib.StepExec, argv []string, stdout, stderr io.Writer) (int, error) {
	return runDetached(ctx, e, podName, container, se, argv, stdout, stderr, defaultDetachedTimings)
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
	if se.Key == "" {
		return -1, errors.New("detached step has no exec key")
	}
	r := &detachedRun{
		ex: ex, pod: podName, container: container, se: se,
		dir:     detachedStepsDir + "/" + se.Key,
		out:     &countingWriter{w: stdout},
		errw:    &countingWriter{w: stderr},
		outBase: se.Offsets.Stdout, errBase: se.Offsets.Stderr,
		tm: tm,
	}

	start := []string{ucdShimPath, "exec-detached", "--dir", r.dir}
	if se.AttachOnly {
		start = append(start, "--attach-only")
	}
	start = append(start, "--")
	start = append(start, argv...)
	var startErr bytes.Buffer
	code, err := ex.execArgv(ctx, podName, container, start, io.Discard, &startErr)
	switch {
	case err != nil:
		if ctx.Err() != nil {
			return r.stop(ctx)
		}
		return -1, fmt.Errorf("start detached step: %w", err)
	case code == 3:
		return -1, agentlib.ErrStepDirMissing
	case code != 0:
		return -1, fmt.Errorf("start detached step: ucd-sh exec-detached exited %d: %s", code, strings.TrimSpace(startErr.String()))
	}

	if err := r.waitStarted(ctx); err != nil {
		if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
			return r.stop(ctx)
		}
		return -1, err
	}

	failures := 0
	for {
		before := r.out.n + r.errw.n
		code, err := r.follow(ctx)
		if ctx.Err() != nil {
			return r.stop(ctx)
		}
		if err == nil && code == 0 {
			st, n, serr := r.status(ctx)
			if ctx.Err() != nil {
				return r.stop(ctx)
			}
			if serr == nil && st == "exited" {
				return n, nil
			}
			if serr == nil && st == "died" {
				return -1, errDetachedDied
			}
			err = serr
			if err == nil {
				err = fmt.Errorf("step is %q after its output ended", st)
			}
		} else if err == nil && code == 2 {
			return -1, errDetachedDied
		}
		if r.out.n+r.errw.n > before {
			failures = 0
		}
		failures++
		if failures >= maxDetachedFailures {
			if err == nil {
				err = fmt.Errorf("ucd-sh follow exited %d", code)
			}
			return -1, fmt.Errorf("lost contact with detached step: %w", err)
		}
		if !sleepCtx(ctx, tm.retryDelay) {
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
	began := time.Now()
	failures := 0
	for {
		st, _, err := r.status(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		switch {
		case err != nil:
			if failures++; failures >= maxDetachedFailures {
				return fmt.Errorf("lost contact with detached step: %w", err)
			}
		case st == "running" || st == "exited":
			return nil
		case st == "died":
			return errDetachedDied
		case st == "missing":
			return agentlib.ErrStepDirMissing
		case st == "starting":
			if time.Since(began) >= r.tm.startGrace {
				return errDetachedStartLost
			}
		default:
			return fmt.Errorf("unexpected detached step state %q", st)
		}
		if !sleepCtx(ctx, r.tm.retryDelay) {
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
