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

// executablePath is the binary re-exec'd as the supervisor; a variable so the
// test binary can stand in for ucd-sh.
var executablePath = os.Executable

// ExecDetached starts argv as a detached step supervised in dir and returns as
// soon as the supervisor has recorded the command's pid. Creating dir with
// os.Mkdir is the start-once lock: when dir already exists nothing is started
// and nil is returned, so a retried or taken-over start is a no-op. With
// attachOnly, an absent dir yields ErrStepDirMissing instead of a start.
func ExecDetached(dir string, attachOnly bool, argv []string) error {
	if len(argv) == 0 {
		return errors.New("exec-detached: empty command")
	}
	if attachOnly {
		if _, err := os.Stat(dir); err != nil {
			if os.IsNotExist(err) {
				return ErrStepDirMissing
			}
			return err
		}
		return nil
	}
	if err := ensureStepsParent(filepath.Dir(dir)); err != nil {
		return err
	}
	if err := retryEACCES(func() error { return os.Mkdir(dir, 0o700) }); err != nil {
		if errors.Is(err, os.ErrExist) {
			return nil
		}
		return err
	}

	exe, err := executablePath()
	if err != nil {
		return fmt.Errorf("locate own executable: %w", err)
	}
	cmd := exec.Command(exe, append([]string{"__supervise", "--dir", dir, "--"}, argv...)...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	// nil stdio is /dev/null.
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start supervisor: %w", err)
	}
	go func() { _ = cmd.Wait() }() // reap if the supervisor ends while we live

	deadline := time.Now().Add(10 * time.Second)
	for {
		st, err := Status(dir)
		if err != nil {
			return err
		}
		if st.State == "running" || st.State == "exited" {
			return nil
		}
		if time.Now().After(deadline) {
			return errors.New("timed out waiting for the supervisor to record the pid")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// ensureStepsParent creates parent if absent and makes it world-writable with
// the sticky bit. EEXIST is tolerated (another step won the race); EACCES is
// retried for up to a second because a sibling may be mid-way through creating
// a directory we need to traverse.
func ensureStepsParent(parent string) error {
	err := retryEACCES(func() error {
		if err := os.MkdirAll(parent, 0o777); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
		return nil
	})
	if err != nil {
		return err
	}
	const want = os.ModeSticky | 0o777
	if fi, err := os.Stat(parent); err == nil && fi.Mode()&(os.ModeSticky|os.ModePerm) == want {
		return nil
	}
	// (Go expresses the sticky bit as os.ModeSticky, not as raw 01000.)
	// Chmod needs ownership; if another uid created the directory but did not
	// get the mode right, the Mkdir that follows reports the real problem.
	if err := retryEACCES(func() error { return os.Chmod(parent, want) }); err != nil && !errors.Is(err, os.ErrPermission) {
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

// Supervise runs argv in its own process group with stdout and stderr appended
// to files in dir, records the group ID in dir/pid when the command has
// started and its exit code in dir/exit when it ends (128+signo for a signal
// death, 127 when it cannot start). It returns 0 once the outcome is recorded
// and non-zero only when it could not record one.
func Supervise(dir string, argv []string) int {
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

func superviseFail(dir string, err error) int {
	fmt.Fprintf(os.Stderr, "[ucd-sh] supervise %s: %v\n", dir, err)
	return 1
}

// Signal delivers sig to the whole process group of the detached step in dir.
// It is a no-op (nil) when the step already exited or its group is gone.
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
	pgid, ok, err := readIntFile(filepath.Join(dir, filePid))
	if err != nil {
		return err
	}
	if !ok || pgid <= 1 {
		return fmt.Errorf("invalid process group in %s", filepath.Join(dir, filePid))
	}
	if err := syscall.Kill(-pgid, sig); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	return nil
}
