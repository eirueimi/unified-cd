package shim

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// StepsDir is the parent of every detached step directory in a job pod. It is
// created world-writable with the sticky bit so each step (which may run as a
// different user) can create its own 0700 directory.
const StepsDir = "/.ucd/steps"

// ErrStepDirMissing reports that a step directory does not exist where it was
// required to (attach-only start, follow).
var ErrStepDirMissing = errors.New("step directory missing")

// ErrStepDirExists reports that a start found its nonce-named step directory
// already there and owned by the caller (see ErrStepDirForeign). The name
// cannot be guessed before the step starts. Afterwards any container of the Pod
// can list /.ucd/steps, and a process in the same PID namespace can read it from
// /proc/<pid>/cmdline (the same container, or the whole Pod with
// shareProcessNamespace). Existence alone
// therefore proves nothing: a caller that expects the directory (a resume)
// attaches to it, any other caller treats this as an error.
// `ucd-sh exec-detached` exits 4 for it.
var ErrStepDirExists = errors.New("step directory already exists")

// ErrStepDirForeign reports a nonce-named step directory that is not owned by
// the calling euid or is not mode 0700, so it was not made by a step start of
// this user and is refused (exit 5). It is what protects a resume's attach from
// a directory another process pre-created after reading the name.
var ErrStepDirForeign = errors.New("step directory is not owned by the caller with mode 0700")

// stepNonceRe matches the name of a step directory that carries a nonce.
var stepNonceRe = regexp.MustCompile(`^[0-9a-f]{32}-[0-9a-f]{32}$`)

// HasStepNonce reports whether the last element of dir is a nonce-carrying
// step name: 32 hex characters (the hash), "-", 32 hex characters (the nonce).
// Anything else, including the plain 32-hex name a v0.29.0 agent used, counts
// as having no nonce.
func HasStepNonce(dir string) bool { return stepNonceRe.MatchString(filepath.Base(dir)) }

// ErrStepDirInvalid reports a step directory, or the steps directory above it,
// that is not a real directory (for example a symlink).
var ErrStepDirInvalid = errors.New("step directory is not a real directory")

// ErrSupervisorDied reports that the supervisor process is gone without having
// recorded an exit (for example it was OOM-killed).
var ErrSupervisorDied = errors.New("supervisor died without recording an exit")

// Files in a detached step directory.
const (
	fileStdout = "stdout"
	fileStderr = "stderr"
	filePid    = "pid"
	fileExit   = "exit"
	// fileSupervisor holds the supervisor process pid, to detect a supervisor
	// killed before it recorded an exit.
	fileSupervisor = "supervisor"
	// fileError holds a message when the supervisor failed to set up.
	fileError = "error"
)

// DetachedState is the lifecycle state of a detached step.
type DetachedState struct {
	// State is "starting" (directory but no pid yet), "running", "exited" or
	// "missing", or "died" (the supervisor process is gone and no exit was recorded).
	State string
	// ExitCode is set when State is "exited". A death by signal is 128+signo.
	ExitCode int
}

// Status reports the state of the detached step in dir. An exit record wins
// over a pid file, so a supervisor that failed to start the command (exit 127)
// reads as exited, not starting.
func Status(dir string) (DetachedState, error) {
	if _, err := os.Stat(dir); err != nil {
		if os.IsNotExist(err) {
			return DetachedState{State: "missing"}, nil
		}
		return DetachedState{}, err
	}
	code, ok, err := readIntFile(filepath.Join(dir, fileExit))
	if err != nil {
		return DetachedState{}, err
	}
	if ok {
		return DetachedState{State: "exited", ExitCode: code}, nil
	}
	died, err := supervisorDied(dir)
	if err != nil {
		return DetachedState{}, err
	}
	if died {
		return DetachedState{State: "died"}, nil
	}
	_, ok, err = readIntFile(filepath.Join(dir, filePid))
	if err != nil {
		return DetachedState{}, err
	}
	if ok {
		return DetachedState{State: "running"}, nil
	}
	return DetachedState{State: "starting"}, nil
}

// supervisorDied reports whether the supervisor pid is recorded, no longer
// alive, and still no exit record exists after a final re-check (the
// supervisor may have written it just before exiting).
func supervisorDied(dir string) (bool, error) {
	pid, ok, err := readIntFile(filepath.Join(dir, fileSupervisor))
	if err != nil || !ok || pidAlive(pid) {
		return false, err
	}
	_, exited, err := readIntFile(filepath.Join(dir, fileExit))
	return !exited, err
}

// readIntFile reads a decimal integer file; ok is false when it is absent or
// empty. An empty file is treated as "not yet written" so a reader tolerates a
// shim from before writeFileAtomic used unique temp names, which could briefly
// expose an empty file.
func readIntFile(path string) (n int, ok bool, err error) {
	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, false, nil
		}
		return 0, false, err
	}
	txt := strings.TrimSpace(string(b))
	if txt == "" {
		return 0, false, nil
	}
	n, err = strconv.Atoi(txt)
	if err != nil {
		return 0, false, fmt.Errorf("parse %s: %w", path, err)
	}
	return n, true, nil
}

// writeFileAtomic writes content to path through a uniquely named temporary
// file in the same directory and a rename, so a reader never sees a partial or
// empty file. The temp name is unique per call because several processes can
// write the same path concurrently (the launcher and the supervisor both
// record the supervisor pid): with a shared temp name one writer's O_TRUNC
// could empty the inode another writer had just renamed into place. The file
// is not fsynced: the step directory is only read while the pod is alive, and a
// rename within one filesystem is atomic for concurrent readers without it.
func writeFileAtomic(path, content string) (err error) {
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp-*") // mode 0600
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer func() {
		if err != nil {
			_ = os.Remove(tmp)
		}
	}()
	if _, err = f.WriteString(content); err != nil {
		_ = f.Close()
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// Follow streams the bytes of the step's stdout and stderr files that lie past
// fromStdout and fromStderr to the given writers, polling every poll. It
// returns nil once the exit record exists and both files are drained,
// ErrStepDirMissing when dir does not exist, ErrSupervisorDied when the
// supervisor is gone without an exit record, and ctx.Err() on cancellation.
func Follow(ctx context.Context, dir string, fromStdout, fromStderr int64, stdout, stderr io.Writer, poll time.Duration) error {
	if _, err := os.Stat(dir); err != nil {
		if os.IsNotExist(err) {
			return ErrStepDirMissing
		}
		return err
	}
	outOff, errOff := fromStdout, fromStderr
	for {
		// Check for exit BEFORE draining: everything written before the exit
		// record is visible to the drain that follows, so one more pass after
		// seeing it is complete.
		_, exited, err := readIntFile(filepath.Join(dir, fileExit))
		if err != nil {
			return err
		}
		if outOff, err = drain(filepath.Join(dir, fileStdout), outOff, stdout); err != nil {
			return err
		}
		if errOff, err = drain(filepath.Join(dir, fileStderr), errOff, stderr); err != nil {
			return err
		}
		if exited {
			return nil
		}
		if died, err := supervisorDied(dir); err != nil {
			return err
		} else if died {
			return ErrSupervisorDied
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(poll):
		}
	}
}

// drain copies bytes of path from off to EOF into w and returns the new offset.
// A missing file counts as empty.
func drain(path string, off int64, w io.Writer) (int64, error) {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return off, nil
		}
		return off, err
	}
	defer f.Close()
	if _, err := f.Seek(off, io.SeekStart); err != nil {
		return off, err
	}
	n, err := io.Copy(w, f)
	return off + n, err
}

// SuperviseArgs runs the hidden `__supervise --dir D -- argv...` subcommand
// (args excludes "__supervise") and returns the process exit code. It returns
// 2 on malformed arguments and 0 otherwise: the command's own result is
// recorded in the exit file, not in the supervisor's exit status.
func SuperviseArgs(args []string) int {
	if len(args) < 4 || args[0] != "--dir" || args[2] != "--" {
		fmt.Fprintln(os.Stderr, "[ucd-sh] __supervise: usage: __supervise --dir <dir> -- <argv>...")
		return 2
	}
	return Supervise(args[1], args[3:])
}
