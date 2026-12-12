//go:build unix

package shim

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"time"
)

// ExecDetached starts argv as a detached step supervised in dir and returns as
// soon as the supervisor has recorded the command's pid. Creating dir with
// os.Mkdir is the start-once lock. For a dir named with a per-attempt nonce
// ("<32 hex>-<32 hex>", see HasStepNonce) a start must be the one that creates
// it: a dir that already exists is refused (ErrStepDirExists, or
// ErrStepDirForeign when it is not owned by the caller's euid with mode 0700).
// The nonce is unguessable before the step starts. Afterwards the steps
// directory cannot be listed (0733), but a process that can read the exec's
// command line (/proc/<pid>/cmdline in a shared PID namespace) still learns it,
// so the ownership check is the guard, and only a caller that expects the
// directory (a resume) goes on to attach. A dir
// whose name has no nonce was
// named by a v0.29.0 agent, which re-drives an open attempt with a plain start
// and expects "already exists" to mean "already started": for those names an
// existing real directory is a successful no-op, as before.
//
// A caller that knows a previous agent may already have started the step
// passes attachOnly: an existing dir (a real directory, never a symlink)
// yields nil without starting anything, an absent one ErrStepDirMissing, and
// the caller then decides whether to start it.
func ExecDetached(dir string, attachOnly bool, argv []string) error {
	exe, err := os.Executable()
	if err != nil && !attachOnly {
		return fmt.Errorf("locate own executable: %w", err)
	}
	return execDetached(exe, dir, attachOnly, argv)
}

// execDetached is ExecDetached with the supervisor binary (normally ucd-sh
// itself) passed in.
func execDetached(exe, dir string, attachOnly bool, argv []string) error {
	if len(argv) == 0 {
		return errors.New("exec-detached: empty command")
	}
	if attachOnly {
		fi, err := os.Lstat(dir)
		if err != nil {
			if os.IsNotExist(err) {
				return ErrStepDirMissing
			}
			return err
		}
		if !fi.IsDir() {
			return fmt.Errorf("%w: %s is not a directory", ErrStepDirInvalid, dir)
		}
		if HasStepNonce(dir) {
			return checkOwnStepDir(dir, fi)
		}
		return nil
	}
	if err := ensureStepsParent(filepath.Dir(dir)); err != nil {
		return err
	}
	if err := retryEACCES(func() error { return os.Mkdir(dir, 0o700) }); err != nil {
		if errors.Is(err, os.ErrExist) {
			fi, lerr := os.Lstat(dir)
			if lerr != nil {
				return lerr
			}
			if !fi.IsDir() {
				return fmt.Errorf("%w: %s is not a directory", ErrStepDirInvalid, dir)
			}
			if HasStepNonce(dir) {
				if cerr := checkOwnStepDir(dir, fi); cerr != nil {
					return cerr
				}
				return fmt.Errorf("%w: %s", ErrStepDirExists, dir)
			}
			return nil
		}
		return err
	}

	// Make the mode exactly 0700 whatever the umask, a default ACL or a setgid
	// parent did to it, so the directory passes checkOwnStepDir later. The
	// descriptor is opened O_NOFOLLOW, so nothing is chmodded through a link.
	if err := chmodStepDir(dir); err != nil {
		_ = os.RemoveAll(dir)
		return err
	}

	cmd := exec.Command(exe, append([]string{"__supervise", "--dir", dir, "--"}, argv...)...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	// nil stdio is /dev/null.
	if err := cmd.Start(); err != nil {
		// No supervisor owns the directory, so a retry must be able to
		// create it again instead of hitting the start-once lock.
		_ = os.RemoveAll(dir)
		return fmt.Errorf("start supervisor: %w", err)
	}
	go func() { _ = cmd.Wait() }() // reap if the supervisor ends while we live
	// Record the supervisor's pid right away (Supervise writes the same value
	// itself) so a supervisor killed before it got going is still detected.
	_ = writeFileAtomic(filepath.Join(dir, fileSupervisor), strconv.Itoa(cmd.Process.Pid))

	// On timeout the supervisor may still be alive, so the directory stays.
	deadline := time.Now().Add(10 * time.Second)
	for {
		st, err := Status(dir)
		if err != nil {
			return err
		}
		switch st.State {
		case "running", "exited":
			return nil
		case "died":
			return ErrSupervisorDied
		}
		if time.Now().After(deadline) {
			return errors.New("timed out waiting for the supervisor to record the pid")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// chmodStepDir sets dir (just created by this process) to mode 0700 through a
// no-follow descriptor.
func chmodStepDir(dir string) error {
	fd, err := syscall.Open(dir, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("open step directory: %w", err)
	}
	f := os.NewFile(uintptr(fd), dir)
	defer f.Close()
	if err := f.Chmod(0o700); err != nil {
		return fmt.Errorf("chmod step directory: %w", err)
	}
	return nil
}

// checkOwnStepDir accepts an existing nonce-named step directory only if it is
// owned by the calling euid with mode 0700 (fi comes from Lstat, so a symlink
// has already been rejected). The agent execs the shim in the same container,
// as the same user, for the start and for a takeover's attach, so a step
// directory the shim made always passes; one made by another uid, or with
// another mode, was planted.
func checkOwnStepDir(dir string, fi os.FileInfo) error {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || int(st.Uid) != os.Geteuid() || fi.Mode().Perm() != 0o700 || fi.Mode()&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky) != 0 {
		return fmt.Errorf("%w: %s", ErrStepDirForeign, dir)
	}
	return nil
}

// stepsDirMode is the mode of the steps directory: sticky, and for others
// write+search only (01733). A step running as any uid can create its own entry
// in it and reach that entry by name, but cannot list it, so the names of other
// steps' directories (which carry the per-attempt nonce) are not readable from
// the filesystem. Nothing needs to list the directory: the agent never reads it
// (it passes each step's exact name), and a pooled pod that ran durable steps is
// deleted instead of returned to the idle pool.
const stepsDirMode = os.ModeSticky | 0o733

// PrepareStepsDir creates dir (the steps directory) with mode 01733 (see
// stepsDirMode), refusing a symlink there. The shim installer runs it from the
// pod's init container, so the directory is owned by the init container's user
// (root) and not by whichever step happens to run first.
func PrepareStepsDir(dir string) error { return ensureStepsParent(dir) }

// LockToolsDir makes dir (the /.ucd emptyDir, once the shim and the steps
// directory are in it) owned by root with mode 0755, so that no other uid can
// create, rename or remove entries in it: /.ucd/ucd-sh and /.ucd/steps can then
// no more be replaced or swapped from inside the pod. kubelet creates the
// emptyDir world-writable (and group-writable with setgid under an fsGroup), so
// this has to run after that, from the init container.
//
// Only root can do it. For any other euid (a pod-level runAsUser, say) it
// returns locked=false without error and leaves dir as it is; the pod then
// runs as in v0.29.1, with the world-writable /.ucd documented in the
// operator manual. A failure to change the owner or mode is returned.
func LockToolsDir(dir string) (locked bool, err error) {
	if os.Geteuid() != 0 {
		return false, nil
	}
	fd, err := syscall.Open(dir, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return false, fmt.Errorf("open %s: %w", dir, err)
	}
	f := os.NewFile(uintptr(fd), dir)
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return false, err
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && st.Uid != 0 {
		if err := f.Chown(0, -1); err != nil {
			return false, fmt.Errorf("chown %s to root: %w", dir, err)
		}
	}
	// Chmod through the descriptor; 0755 without the setgid bit an fsGroup adds.
	if err := f.Chmod(0o755); err != nil {
		return false, fmt.Errorf("chmod %s: %w", dir, err)
	}
	return true, nil
}

// ensureStepsParent creates parent if absent and gives it stepsDirMode. EEXIST
// is tolerated (another step won the race); EACCES is retried for up to a
// second because a sibling may be mid-way through creating a directory we need
// to traverse. A parent that is not a real directory (a symlink planted by
// another process in the pod) is refused, and the mode is set through a
// descriptor opened with O_NOFOLLOW, so a symlink swapped in afterwards is
// never chmodded either.
//
// An existing directory with another mode (01777, from a pod whose init
// container ran v0.29.1) is tightened to stepsDirMode only by its owner or
// root; anyone else's chmod fails with EPERM and is ignored, so the directory
// stays as it was and keeps working (names remain listable in that pod).
func ensureStepsParent(parent string) error {
	if fi, err := os.Lstat(parent); err == nil {
		if !fi.IsDir() {
			return fmt.Errorf("%w: %s is not a real directory", ErrStepDirInvalid, parent)
		}
	} else {
		err := retryEACCES(func() error {
			if err := os.MkdirAll(filepath.Dir(parent), 0o777); err != nil && !errors.Is(err, os.ErrExist) {
				return err
			}
			if err := os.Mkdir(parent, 0o777); err != nil && !errors.Is(err, os.ErrExist) {
				return err
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	fi, err := os.Lstat(parent)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("%w: %s is not a real directory", ErrStepDirInvalid, parent)
	}
	const want = stepsDirMode
	if fi.Mode()&(os.ModeSticky|os.ModeSetgid|os.ModeSetuid|os.ModePerm) == want {
		return nil
	}
	fd, err := syscall.Open(parent, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.ENOTDIR) {
			return fmt.Errorf("%w: %s is not a real directory", ErrStepDirInvalid, parent)
		}
		if errors.Is(err, os.ErrPermission) {
			return nil // the Mkdir that follows reports the real problem
		}
		return err
	}
	f := os.NewFile(uintptr(fd), parent)
	defer f.Close()
	// (Go expresses the sticky bit as os.ModeSticky, not as raw 01000.)
	// Chmod needs ownership; if another uid created the directory but did not
	// get the mode right, the Mkdir that follows reports the real problem.
	if err := retryEACCES(func() error { return f.Chmod(want) }); err != nil && !errors.Is(err, os.ErrPermission) {
		return err
	}
	return nil
}

func retryEACCES(fn func() error) error {
	deadline := time.Now().Add(time.Second)
	for {
		err := fn()
		if err == nil || !errors.Is(err, syscall.EACCES) || time.Now().After(deadline) {
			return err
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// pidAlive reports whether a process with the given pid exists.
func pidAlive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// Supervise runs argv in its own process group with stdout and stderr appended
// to files in dir, records the group ID in dir/pid when the command has
// started and its exit code in dir/exit when it ends (128+signo for a signal
// death, 127 when it cannot start). It returns 0 once the outcome is recorded.
// When it cannot even set up it records exit 1 plus a message in dir/error on
// a best-effort basis and returns 1, so followers are not left waiting.
//
// A start failure (exit 127) is reported as a "[ucd-sh] ..." line in the
// step's own stderr file; unlike ucd-sh's other diagnostics it is part of the
// streamed step output.
func Supervise(dir string, argv []string) int {
	_ = writeFileAtomic(filepath.Join(dir, fileSupervisor), strconv.Itoa(os.Getpid()))

	stdout, err := os.OpenFile(filepath.Join(dir, fileStdout), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return superviseFail(dir, err)
	}
	defer stdout.Close()
	stderr, err := os.OpenFile(filepath.Join(dir, fileStderr), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return superviseFail(dir, err)
	}
	defer stderr.Close()

	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		fmt.Fprintf(stderr, "[ucd-sh] %v\n", err)
		if werr := writeFileAtomic(filepath.Join(dir, fileExit), "127"); werr != nil {
			return superviseFail(dir, werr)
		}
		return 0
	}
	// Setpgid with Pgid 0 makes the child its own group leader: pgid == pid.
	if err := writeFileAtomic(filepath.Join(dir, filePid), strconv.Itoa(cmd.Process.Pid)); err != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_ = cmd.Wait()
		return superviseFail(dir, err)
	}

	_ = cmd.Wait()
	code := cmd.ProcessState.ExitCode()
	if ws, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		code = 128 + int(ws.Signal())
	}
	if err := writeFileAtomic(filepath.Join(dir, fileExit), strconv.Itoa(code)); err != nil {
		return superviseFail(dir, err)
	}
	return 0
}

// superviseFail records a setup failure best-effort: the message in dir/error
// and exit 1 in dir/exit (the error file goes first so it is there whenever
// the exit record is).
func superviseFail(dir string, err error) int {
	msg := fmt.Sprintf("supervise: %v\n", err)
	fmt.Fprintf(os.Stderr, "[ucd-sh] %s", msg)
	_ = writeFileAtomic(filepath.Join(dir, fileError), msg)
	_ = writeFileAtomic(filepath.Join(dir, fileExit), "1")
	return 1
}

// Signal delivers sig to the whole process group of the detached step in dir.
// It is a no-op (nil) when the step already exited or its group is gone. In
// the "starting" state no pid is recorded yet, so it returns an error: callers
// must retry or treat the step as not started.
func Signal(dir string, sig syscall.Signal) error {
	st, err := Status(dir)
	if err != nil {
		return err
	}
	switch st.State {
	case "missing":
		return ErrStepDirMissing
	case "exited":
		return nil
	case "starting":
		return errors.New("step has not started yet (no pid recorded)")
	}
	// "running", or "died": a dead supervisor can leave the command running.
	pgid, ok, err := readIntFile(filepath.Join(dir, filePid))
	if err != nil {
		return err
	}
	if !ok {
		return nil // supervisor died before the command started
	}
	if pgid <= 1 {
		return fmt.Errorf("invalid process group in %s", filepath.Join(dir, filePid))
	}
	if err := syscall.Kill(-pgid, sig); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	return nil
}
