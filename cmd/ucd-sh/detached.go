package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"syscall"
	"time"

	"github.com/eirueimi/unified-cd/internal/shim"
)

// followPoll is how often `follow` checks the step's files for new bytes.
const followPoll = 200 * time.Millisecond

// parseDirFlags parses the flags shared by the detached subcommands and
// returns the --dir value plus the remaining arguments. Flags are
// `--name value` pairs; value flags other than --dir are handed to extra.
// A "--" ends flag parsing. ok is false on a usage error (already reported).
func parseDirFlags(cmd string, args []string, stderr io.Writer, extra map[string]*string, boolFlags map[string]*bool) (dir string, rest []string, ok bool) {
	for len(args) > 0 {
		a := args[0]
		if a == "--" {
			return dir, args[1:], true
		}
		if len(a) < 2 || a[:2] != "--" {
			return dir, args, true
		}
		if b, isBool := boolFlags[a]; isBool {
			*b = true
			args = args[1:]
			continue
		}
		var target *string
		if a == "--dir" {
			target = &dir
		} else if t, found := extra[a]; found {
			target = t
		} else {
			fmt.Fprintf(stderr, "[ucd-sh] %s: unknown flag %q\n", cmd, a)
			return "", nil, false
		}
		if len(args) < 2 {
			fmt.Fprintf(stderr, "[ucd-sh] %s: flag %s needs a value\n", cmd, a)
			return "", nil, false
		}
		*target = args[1]
		args = args[2:]
	}
	return dir, nil, true
}

// runExecDetached implements `exec-detached --dir D [--attach-only] -- argv...`.
//
// Exit codes:
//
//	0  the step was started, or (--attach-only, or a v0.29.0 plain-named dir
//	   that already exists) the directory exists and nothing was started
//	1  any other error (including a symlink where a directory is required)
//	2  bad invocation (unknown flag, missing --dir or command)
//	3  --attach-only and the directory does not exist
//	4  a start of a nonce-named directory found it already there, owned by the
//	   caller with mode 0700 (a caller that expects it, a resume, attaches; the
//	   name can be listed from /.ucd/steps by any container of the Pod and
//	   read from /proc/<pid>/cmdline in the PID namespace once the step has
//	   started, so the ownership check is what vouches for it)
//	5  a nonce-named directory (start or --attach-only) exists but is not owned
//	   by the caller's euid with mode 0700: refused
func runExecDetached(args []string, stderr io.Writer) int {
	var attachOnly bool
	dir, argv, ok := parseDirFlags("exec-detached", args, stderr, nil, map[string]*bool{"--attach-only": &attachOnly})
	if !ok {
		return 2
	}
	if dir == "" || len(argv) == 0 {
		usage(stderr)
		return 2
	}
	if err := shim.ExecDetached(dir, attachOnly, argv); err != nil {
		fmt.Fprintf(stderr, "[ucd-sh] exec-detached: %v\n", err)
		if errors.Is(err, shim.ErrStepDirMissing) {
			return 3
		}
		if errors.Is(err, shim.ErrStepDirExists) {
			return 4
		}
		if errors.Is(err, shim.ErrStepDirForeign) {
			return 5
		}
		return 1
	}
	return 0
}

// followUsageExit is the exit status of `follow` for a bad invocation
// (EX_USAGE). Exit 2 strictly means the supervisor died and 1 a retryable I/O
// error.
const followUsageExit = 64

// runFollow implements `follow --dir D [--stdout-from N] [--stderr-from M]`.
// Step stdout goes to stdout and step stderr to stderr, and NOTHING else is
// ever written to either stream: the agent counts the bytes it receives as
// step output to resume from, so a diagnostic here would corrupt the offsets.
// It reports only through its exit status: 0 the step ended, 2 the supervisor
// died, 64 a bad invocation, 1 any other (retryable) error.
func runFollow(args []string, stdout, stderr io.Writer) int {
	var outFrom, errFrom string
	dir, rest, ok := parseDirFlags("follow", args, io.Discard, map[string]*string{"--stdout-from": &outFrom, "--stderr-from": &errFrom}, nil)
	if !ok || dir == "" || len(rest) != 0 {
		return followUsageExit
	}
	offsets := [2]int64{}
	for i, s := range []string{outFrom, errFrom} {
		if s == "" {
			continue
		}
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil || n < 0 {
			return followUsageExit
		}
		offsets[i] = n
	}
	if err := shim.Follow(context.Background(), dir, offsets[0], offsets[1], stdout, stderr, followPoll); err != nil {
		if errors.Is(err, shim.ErrSupervisorDied) {
			return 2
		}
		return 1
	}
	return 0
}

// runStatus implements `status --dir D`.
func runStatus(args []string, stdout, stderr io.Writer) int {
	dir, rest, ok := parseDirFlags("status", args, stderr, nil, nil)
	if !ok {
		return 2
	}
	if dir == "" || len(rest) != 0 {
		usage(stderr)
		return 2
	}
	st, err := shim.Status(dir)
	if err != nil {
		fmt.Fprintf(stderr, "[ucd-sh] status: %v\n", err)
		return 1
	}
	if st.State == "exited" {
		fmt.Fprintf(stdout, "exited %d\n", st.ExitCode)
	} else {
		fmt.Fprintln(stdout, st.State)
	}
	return 0
}

// runSignal implements `signal --dir D TERM|KILL`.
func runSignal(args []string, stderr io.Writer) int {
	dir, rest, ok := parseDirFlags("signal", args, stderr, nil, nil)
	if !ok {
		return 2
	}
	if dir == "" || len(rest) != 1 {
		usage(stderr)
		return 2
	}
	var sig syscall.Signal
	switch rest[0] {
	case "TERM":
		sig = syscall.SIGTERM
	case "KILL":
		sig = syscall.SIGKILL
	default:
		fmt.Fprintf(stderr, "[ucd-sh] signal: unsupported signal %q (want TERM or KILL)\n", rest[0])
		return 2
	}
	if err := shim.Signal(dir, sig); err != nil {
		fmt.Fprintf(stderr, "[ucd-sh] signal: %v\n", err)
		return 1
	}
	return 0
}
