//go:build linux

package shim

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func waitState(t *testing.T, dir, want string, within time.Duration) DetachedState {
	t.Helper()
	deadline := time.Now().Add(within)
	for {
		st, err := Status(dir)
		if err != nil {
			t.Fatalf("Status: %v", err)
		}
		if st.State == want {
			return st
		}
		if time.Now().After(deadline) {
			t.Fatalf("state = %q, want %q after %v", st.State, want, within)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func readFile(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// nonceStepName is a step directory name in the nonce format.
const nonceStepName = "0123456789abcdef0123456789abcdef-fedcba9876543210fedcba9876543210"

func TestExecDetached_StartsOnceAndRecordsExit(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "steps", nonceStepName)
	counter := filepath.Join(root, "counter")
	script := "echo x >> " + counter + "; echo out; echo err >&2; exit 7"

	if err := ExecDetached(dir, false, []string{"sh", "-c", script}); err != nil {
		t.Fatalf("ExecDetached: %v", err)
	}
	st := waitState(t, dir, "exited", 10*time.Second)
	if st.ExitCode != 7 {
		t.Fatalf("exit code = %d, want 7", st.ExitCode)
	}
	if got := readFile(t, filepath.Join(dir, "stdout")); got != "out\n" {
		t.Fatalf("stdout = %q", got)
	}
	if got := readFile(t, filepath.Join(dir, "stderr")); got != "err\n" {
		t.Fatalf("stderr = %q", got)
	}

	// A new start never adopts a directory that is already there; only the
	// explicit attach path treats it as "already started".
	if err := ExecDetached(dir, false, []string{"sh", "-c", script}); !errors.Is(err, ErrStepDirExists) {
		t.Fatalf("second start err = %v, want ErrStepDirExists", err)
	}
	if err := ExecDetached(dir, true, []string{"sh", "-c", script}); err != nil {
		t.Fatalf("attach-only ExecDetached: %v", err)
	}
	time.Sleep(200 * time.Millisecond)
	if n := strings.Count(readFile(t, counter), "\n"); n != 1 {
		t.Fatalf("command ran %d times, want 1", n)
	}
}

func TestExecDetached_StepDirMode0700(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "steps", "k1")
	if err := ExecDetached(dir, false, []string{"true"}); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o700 {
		t.Fatalf("step dir perm = %o, want 700", fi.Mode().Perm())
	}
	pi, err := os.Stat(filepath.Dir(dir))
	if err != nil {
		t.Fatal(err)
	}
	if pi.Mode()&os.ModeSticky == 0 || pi.Mode().Perm() != 0o733 {
		t.Fatalf("parent mode = %v, want sticky 0733", pi.Mode())
	}
	waitState(t, dir, "exited", 10*time.Second)
	for _, f := range []string{"stdout", "stderr"} {
		fi, err := os.Stat(filepath.Join(dir, f))
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Fatalf("%s perm = %o, want 600", f, fi.Mode().Perm())
		}
	}
}

func TestExecDetached_AttachOnlyMissing(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "steps", "absent")
	err := ExecDetached(dir, true, []string{"true"})
	if !errors.Is(err, ErrStepDirMissing) {
		t.Fatalf("err = %v, want ErrStepDirMissing", err)
	}
	if _, serr := os.Stat(dir); !os.IsNotExist(serr) {
		t.Fatalf("attach-only must not create the directory (stat err: %v)", serr)
	}
}

func TestExecDetached_AttachOnlyPresent(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "steps", "k1")
	if err := ExecDetached(dir, false, []string{"true"}); err != nil {
		t.Fatal(err)
	}
	if err := ExecDetached(dir, true, []string{"true"}); err != nil {
		t.Fatalf("attach-only on existing dir: %v", err)
	}
}

// TestExecDetached_SurvivesCallerExit runs ExecDetached in a helper process
// that exits immediately; the supervisor must still record the exit.
func TestExecDetached_SurvivesCallerExit(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "steps", "k1")
	cmd := exec.Command(self(t))
	cmd.Env = append(os.Environ(), "UCD_DETACHED_HELPER=caller", "UCD_DETACHED_DIR="+dir)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("caller helper: %v\n%s", err, out)
	}
	st := waitState(t, dir, "exited", 10*time.Second)
	if st.ExitCode != 0 {
		t.Fatalf("exit code = %d, want 0", st.ExitCode)
	}
	if got := readFile(t, filepath.Join(dir, "stdout")); got != "done\n" {
		t.Fatalf("stdout = %q", got)
	}
}

func TestFollow_FromOffsetsStreamsRemainder(t *testing.T) {
	dir := t.TempDir()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.WriteFile(filepath.Join(dir, "stdout"), []byte("abc\ndef\n"), 0o600))
	must(os.WriteFile(filepath.Join(dir, "stderr"), []byte(""), 0o600))
	must(os.WriteFile(filepath.Join(dir, "exit"), []byte("0"), 0o600))

	var out, errOut bytes.Buffer
	if err := Follow(context.Background(), dir, 4, 0, &out, &errOut, 10*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if out.String() != "def\n" || errOut.Len() != 0 {
		t.Fatalf("stdout=%q stderr=%q, want %q and empty", out.String(), errOut.String(), "def\n")
	}
}

func TestFollow_StreamsLiveUntilExit(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "steps", "k1")
	if err := ExecDetached(dir, false, []string{"sh", "-c", "echo a; sleep 0.5; echo b >&2; sleep 0.3; echo c"}); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := Follow(ctx, dir, 0, 0, &out, &errOut, 20*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if out.String() != "a\nc\n" || errOut.String() != "b\n" {
		t.Fatalf("stdout=%q stderr=%q", out.String(), errOut.String())
	}
}

func TestFollow_MissingDir(t *testing.T) {
	err := Follow(context.Background(), filepath.Join(t.TempDir(), "nope"), 0, 0, &bytes.Buffer{}, &bytes.Buffer{}, 10*time.Millisecond)
	if !errors.Is(err, ErrStepDirMissing) {
		t.Fatalf("err = %v, want ErrStepDirMissing", err)
	}
}

func TestFollow_ContextCancel(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	err := Follow(ctx, dir, 0, 0, &bytes.Buffer{}, &bytes.Buffer{}, 10*time.Millisecond)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want deadline exceeded", err)
	}
}

func TestSignal_TermKillsProcessGroup(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "steps", "k1")
	// A sleep with an unusual duration so the leftover check cannot match other processes.
	const marker = "60.0173"
	if err := ExecDetached(dir, false, []string{"sh", "-c", "sleep 60.0173 & wait"}); err != nil {
		t.Fatal(err)
	}
	waitState(t, dir, "running", 10*time.Second)
	time.Sleep(300 * time.Millisecond)
	if err := Signal(dir, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	st := waitState(t, dir, "exited", 10*time.Second)
	if st.ExitCode != 143 {
		t.Fatalf("exit = %d, want 143", st.ExitCode)
	}
	time.Sleep(200 * time.Millisecond)
	if pids := procsWithArg(t, marker); len(pids) != 0 {
		t.Fatalf("sleeper survived the group signal: pids %v", pids)
	}
	// Signalling an already exited step is a no-op.
	if err := Signal(dir, syscall.SIGKILL); err != nil {
		t.Fatalf("Signal after exit: %v", err)
	}
}

func TestStatus_Missing(t *testing.T) {
	st, err := Status(filepath.Join(t.TempDir(), "nope"))
	if err != nil || st.State != "missing" {
		t.Fatalf("st=%+v err=%v", st, err)
	}
}

func TestStatus_StartingWhenNoPid(t *testing.T) {
	st, err := Status(t.TempDir())
	if err != nil || st.State != "starting" {
		t.Fatalf("st=%+v err=%v", st, err)
	}
}

func TestSupervise_StartFailureRecords127(t *testing.T) {
	dir := t.TempDir()
	if code := Supervise(dir, []string{"/nonexistent/ucd-binary"}); code != 0 {
		t.Fatalf("Supervise returned %d, want 0", code)
	}
	st, _ := Status(dir)
	if st.State != "exited" || st.ExitCode != 127 {
		t.Fatalf("st = %+v, want exited 127", st)
	}
}

// procsWithArg returns the PIDs of "sleep" processes (argv[0] is sleep) that
// have arg among their arguments. Matching on argv[0] matters: the supervisor
// (the test binary itself) carries the same arg in its own command line and,
// in a -race binary, lingers for a while after writing the exit file.
func procsWithArg(t *testing.T, arg string) []string {
	t.Helper()
	cmdlines, err := filepath.Glob("/proc/[0-9]*/cmdline")
	if err != nil {
		t.Fatal(err)
	}
	var pids []string
	for _, p := range cmdlines {
		b, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		argv := bytes.Split(bytes.TrimRight(b, "\x00"), []byte{0})
		if len(argv) < 2 || filepath.Base(string(argv[0])) != "sleep" {
			continue
		}
		for _, a := range argv[1:] {
			if string(a) == arg {
				pids = append(pids, filepath.Base(filepath.Dir(p)))
				break
			}
		}
	}
	return pids
}

func TestSupervise_SetupFailureRecordsExitAndError(t *testing.T) {
	dir := t.TempDir()
	// A directory where the stdout file should be makes the open fail.
	if err := os.Mkdir(filepath.Join(dir, "stdout"), 0o700); err != nil {
		t.Fatal(err)
	}
	if code := Supervise(dir, []string{"true"}); code != 1 {
		t.Fatalf("Supervise returned %d, want 1", code)
	}
	st, _ := Status(dir)
	if st.State != "exited" || st.ExitCode != 1 {
		t.Fatalf("st = %+v, want exited 1", st)
	}
	if got := readFile(t, filepath.Join(dir, "error")); !strings.Contains(got, "supervise:") {
		t.Fatalf("error file = %q", got)
	}
}

func TestExecDetached_SupervisorStartFailureRemovesDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "steps", "k1")
	err := execDetached("/nonexistent/ucd-sh", dir, false, []string{"true"})
	if err == nil {
		t.Fatal("want an error")
	}
	if _, serr := os.Stat(dir); !os.IsNotExist(serr) {
		t.Fatalf("step dir must be removed so a retry can start (stat err: %v)", serr)
	}
	// A retry with a working supervisor starts normally.
	if err := ExecDetached(dir, false, []string{"true"}); err != nil {
		t.Fatalf("retry: %v", err)
	}
	waitState(t, dir, "exited", 10*time.Second)
}

func TestSupervisorKilled_StatusAndFollowReportDied(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "steps", "k1")
	if err := ExecDetached(dir, false, []string{"sh", "-c", "sleep 60.0291 & wait"}); err != nil {
		t.Fatal(err)
	}
	waitState(t, dir, "running", 10*time.Second)
	pidStr := strings.TrimSpace(readFile(t, filepath.Join(dir, "supervisor")))
	var pid int
	if _, err := fmt.Sscanf(pidStr, "%d", &pid); err != nil {
		t.Fatalf("supervisor file %q: %v", pidStr, err)
	}
	t.Cleanup(func() { _ = Signal(dir, syscall.SIGKILL) })
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	waitState(t, dir, "died", 10*time.Second)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := Follow(ctx, dir, 0, 0, &bytes.Buffer{}, &bytes.Buffer{}, 10*time.Millisecond)
	if !errors.Is(err, ErrSupervisorDied) {
		t.Fatalf("Follow err = %v, want ErrSupervisorDied", err)
	}
	// The orphaned command is still killable through its recorded group.
	if err := Signal(dir, syscall.SIGKILL); err != nil {
		t.Fatalf("Signal on died step: %v", err)
	}
}

// A directory planted before the start (a forged "already finished" step) is
// refused, not adopted, and its contents are left alone.
func TestExecDetached_PreexistingDirRefusedOnNewStart(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "steps", nonceStepName)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "exit"), []byte("0"), 0o600); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(root, "ran")
	err := ExecDetached(dir, false, []string{"sh", "-c", "touch " + marker})
	if !errors.Is(err, ErrStepDirExists) {
		t.Fatalf("err = %v, want ErrStepDirExists", err)
	}
	time.Sleep(100 * time.Millisecond)
	if _, serr := os.Stat(marker); serr == nil {
		t.Fatal("the command ran although the directory pre-existed")
	}
}

// A symlink at the steps directory is refused and never chmodded through.
func TestExecDetached_SymlinkedStepsDirRefused(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "target")
	if err := os.Mkdir(target, 0o755); err != nil {
		t.Fatal(err)
	}
	steps := filepath.Join(root, "steps")
	if err := os.Symlink(target, steps); err != nil {
		t.Fatal(err)
	}
	err := ExecDetached(filepath.Join(steps, "k1"), false, []string{"true"})
	if !errors.Is(err, ErrStepDirInvalid) {
		t.Fatalf("err = %v, want ErrStepDirInvalid", err)
	}
	fi, serr := os.Stat(target)
	if serr != nil {
		t.Fatal(serr)
	}
	if fi.Mode().Perm() != 0o755 || fi.Mode()&os.ModeSticky != 0 {
		t.Fatalf("symlink target mode changed to %v", fi.Mode())
	}
	entries, _ := os.ReadDir(target)
	if len(entries) != 0 {
		t.Fatalf("a step directory was created through the symlink: %v", entries)
	}
}

// attach-only does not follow a symlink standing in for a step directory.
func TestExecDetached_AttachOnlyRefusesSymlink(t *testing.T) {
	root := t.TempDir()
	real := filepath.Join(root, "real")
	if err := os.Mkdir(real, 0o700); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "steps", "k1")
	if err := os.MkdirAll(filepath.Dir(dir), 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, dir); err != nil {
		t.Fatal(err)
	}
	if err := ExecDetached(dir, true, []string{"true"}); !errors.Is(err, ErrStepDirInvalid) {
		t.Fatalf("err = %v, want ErrStepDirInvalid", err)
	}
}

// A directory named without a nonce is what a v0.29.0 agent uses, and that
// agent re-drives an open attempt with a plain start: an existing real
// directory is "already started", as before.
func TestExecDetached_NonceLessExistingDirIsAlreadyStarted(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"0123456789abcdef0123456789abcdef", "k1"} {
		dir := filepath.Join(root, "steps", name)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		marker := filepath.Join(root, "ran-"+name)
		if err := ExecDetached(dir, false, []string{"sh", "-c", "touch " + marker}); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		time.Sleep(100 * time.Millisecond)
		if _, serr := os.Stat(marker); serr == nil {
			t.Fatalf("%s: the command ran although the directory existed", name)
		}
	}
	// ... but a symlink standing there is never accepted.
	link := filepath.Join(root, "steps", "link")
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}
	if err := ExecDetached(link, false, []string{"true"}); !errors.Is(err, ErrStepDirInvalid) {
		t.Fatalf("symlink: err = %v, want ErrStepDirInvalid", err)
	}
}

func TestHasStepNonce(t *testing.T) {
	for name, want := range map[string]bool{
		nonceStepName:                             true,
		"0123456789abcdef0123456789abcdef":        false,
		"0123456789abcdef0123456789abcdef-fedcba": false,
		"0123456789ABCDEF0123456789abcdef-fedcba9876543210fedcba9876543210": false,
		"k1": false,
	} {
		if got := HasStepNonce("/.ucd/steps/" + name); got != want {
			t.Errorf("HasStepNonce(%q) = %v, want %v", name, got, want)
		}
	}
}

// PrepareStepsDir (run by the init container) creates the steps directory
// sticky with mode 0733 (others can create and traverse, not list), and
// refuses a symlink.
func TestPrepareStepsDir(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "steps")
	if err := PrepareStepsDir(dir); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode()&os.ModeSticky == 0 || fi.Mode().Perm() != 0o733 {
		t.Fatalf("mode = %v, want sticky 0733", fi.Mode())
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	if err := PrepareStepsDir(link); !errors.Is(err, ErrStepDirInvalid) {
		t.Fatalf("symlink: err = %v, want ErrStepDirInvalid", err)
	}
}

// A nonce-named directory that already exists is accepted by --attach-only and
// reported as ErrStepDirExists by a start only when it is owned by the caller
// with mode 0700; a directory planted by another uid or with another mode is
// refused with ErrStepDirForeign.
func TestExecDetached_NonceDirOwnershipAndMode(t *testing.T) {
	root := t.TempDir()
	mk := func(name string) string {
		dir := filepath.Join(root, "steps", name)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	own := mk(nonceStepName)
	if err := ExecDetached(own, true, []string{"true"}); err != nil {
		t.Fatalf("own dir, attach-only: %v", err)
	}
	if err := ExecDetached(own, false, []string{"true"}); !errors.Is(err, ErrStepDirExists) {
		t.Fatalf("own dir, start: err = %v, want ErrStepDirExists", err)
	}

	wrongMode := mk(strings.Repeat("a", 32) + "-" + strings.Repeat("b", 32))
	if err := os.Chmod(wrongMode, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, attachOnly := range []bool{true, false} {
		if err := ExecDetached(wrongMode, attachOnly, []string{"true"}); !errors.Is(err, ErrStepDirForeign) {
			t.Fatalf("wrong mode, attachOnly=%v: err = %v, want ErrStepDirForeign", attachOnly, err)
		}
	}

	foreign := mk(strings.Repeat("c", 32) + "-" + strings.Repeat("d", 32))
	if err := os.Chown(foreign, 12345, 12345); err != nil {
		t.Skipf("cannot chown to another uid (not root): %v", err)
	}
	for _, attachOnly := range []bool{true, false} {
		if err := ExecDetached(foreign, attachOnly, []string{"true"}); !errors.Is(err, ErrStepDirForeign) {
			t.Fatalf("foreign owner, attachOnly=%v: err = %v, want ErrStepDirForeign", attachOnly, err)
		}
	}
}

// A setgid parent (and any umask) must not make the shim's own directory fail
// the ownership and mode check a resume applies.
func TestExecDetached_OwnDirPassesCheckUnderSetgidParentAndUmask(t *testing.T) {
	root := t.TempDir()
	steps := filepath.Join(root, "steps")
	if err := os.Mkdir(steps, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(steps, os.ModeSetgid|os.ModeSticky|0o777); err != nil {
		t.Fatal(err)
	}
	old := syscall.Umask(0o077)
	defer syscall.Umask(old)
	dir := filepath.Join(steps, nonceStepName)
	if err := ExecDetached(dir, false, []string{"true"}); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o700 || fi.Mode()&(os.ModeSetgid|os.ModeSticky) != 0 {
		t.Fatalf("mode = %v, want plain 0700", fi.Mode())
	}
	if err := ExecDetached(dir, true, []string{"true"}); err != nil {
		t.Fatalf("attach-only on the shim's own directory: %v", err)
	}
}

// A steps directory left at 01777 by a v0.29.1 init container is tightened to
// 01733 by its owner (here: the test user) the next time a step starts or the
// installer runs, and a setgid bit from an fsGroup is cleared with it.
func TestPrepareStepsDir_TightensExistingWorldReadable(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "steps")
	if err := os.Mkdir(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, os.ModeSetgid|os.ModeSticky|0o777); err != nil {
		t.Fatal(err)
	}
	if err := PrepareStepsDir(dir); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode()&(os.ModeSticky|os.ModeSetgid|os.ModePerm) != os.ModeSticky|0o733 {
		t.Fatalf("mode = %v, want exactly sticky 0733", fi.Mode())
	}
}

// A step container's own uid (not the owner, not root) cannot list the steps
// directory but can create and reach its own entry in it.
func TestStepsDir_NotListableByOthersButUsable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permissions")
	}
	dir := filepath.Join(t.TempDir(), "steps")
	if err := PrepareStepsDir(dir); err != nil {
		t.Fatal(err)
	}
	// The owner itself has rwx on a 0733 directory; what others get is the
	// "other" triplet, 3 (wx). Assert that triplet has no read bit, and that a
	// step directory can still be made and reached under it.
	fi, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm()&0o004 != 0 || fi.Mode().Perm()&0o040 != 0 {
		t.Fatalf("group/other can read the steps directory: %v", fi.Mode())
	}
	step := filepath.Join(dir, nonceStepName)
	if err := ExecDetached(step, false, []string{"true"}); err != nil {
		t.Fatal(err)
	}
	waitState(t, step, "exited", 10*time.Second)
}

// LockToolsDir does nothing for a non-root user, and makes the directory
// root-owned 0755 for root.
func TestLockToolsDir(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, os.ModeSetgid|0o777); err != nil {
		t.Fatal(err)
	}
	locked, err := LockToolsDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if os.Geteuid() != 0 {
		if locked || fi.Mode().Perm() != 0o777 || fi.Mode()&os.ModeSetgid == 0 {
			t.Fatalf("non-root must leave the directory alone: locked=%v mode=%v", locked, fi.Mode())
		}
		return
	}
	if !locked || fi.Mode()&(os.ModeSetgid|os.ModeSticky|os.ModePerm) != 0o755 {
		t.Fatalf("root: locked=%v mode=%v, want 0755 without setgid", locked, fi.Mode())
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || st.Uid != 0 {
		t.Fatalf("directory not owned by root: %+v", fi.Sys())
	}
}

// A symlink in place of the tools directory is not followed.
func TestLockToolsDir_RefusesSymlink(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("only root locks the directory")
	}
	root := t.TempDir()
	target := filepath.Join(root, "t")
	if err := os.Mkdir(target, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(target, 0o777); err != nil { // beyond the umask
		t.Fatal(err)
	}
	link := filepath.Join(root, "l")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if _, err := LockToolsDir(link); err == nil {
		t.Fatal("want an error for a symlink")
	}
	if fi, _ := os.Stat(target); fi.Mode().Perm() != 0o777 {
		t.Fatalf("symlink target was chmodded: %v", fi.Mode())
	}
}
