package main

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestRun_DashCEchoExitZero(t *testing.T) {
	var out, errOut bytes.Buffer
	code := run([]string{"-c", "echo hi"}, strings.NewReader(""), &out, &errOut)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr: %s)", code, errOut.String())
	}
	if got := strings.TrimRight(out.String(), "\n"); got != "hi" {
		t.Fatalf("stdout = %q, want %q", got, "hi")
	}
}

func TestRun_DashCExitCode(t *testing.T) {
	var out, errOut bytes.Buffer
	code := run([]string{"-c", "exit 5"}, strings.NewReader(""), &out, &errOut)
	if code != 5 {
		t.Fatalf("exit code = %d, want 5", code)
	}
}

func TestRun_NoArgsUsageExitTwo(t *testing.T) {
	var out, errOut bytes.Buffer
	code := run(nil, strings.NewReader(""), &out, &errOut)
	if code != 2 {
		t.Fatalf("exit code = %d, want 2", code)
	}
	if !strings.Contains(errOut.String(), "usage:") {
		t.Fatalf("stderr = %q, want a usage message", errOut.String())
	}
}

func TestRun_UnknownCommandUsageExitTwo(t *testing.T) {
	var out, errOut bytes.Buffer
	code := run([]string{"bogus"}, strings.NewReader(""), &out, &errOut)
	if code != 2 {
		t.Fatalf("exit code = %d, want 2", code)
	}
}

func TestRun_DashCWrongArgCountUsageExitTwo(t *testing.T) {
	var out, errOut bytes.Buffer
	code := run([]string{"-c"}, strings.NewReader(""), &out, &errOut)
	if code != 2 {
		t.Fatalf("exit code = %d, want 2", code)
	}
}

func TestRun_InstallDelegatesToShim(t *testing.T) {
	dir := t.TempDir()
	dest := filepath.Join(dir, "copy.bin")

	var out, errOut bytes.Buffer
	code := run([]string{"--install", dest}, strings.NewReader(""), &out, &errOut)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr: %s)", code, errOut.String())
	}
	info, err := os.Stat(dest)
	if err != nil {
		t.Fatalf("stat installed copy: %v", err)
	}
	if info.Size() == 0 {
		t.Fatal("installed copy is empty")
	}
}

// TestCLI_EndToEnd builds the real ucd-sh binary and drives it as a
// subprocess through its full CLI contract: -c executes a script with the
// right exit code, --install produces a working copy of itself, and that
// installed copy is itself a fully functional ucd-sh (it can run -c too).
func TestCLI_EndToEnd(t *testing.T) {
	bin := buildUcdSh(t)

	t.Run("dash_c_stdout_and_exit_code", func(t *testing.T) {
		out, err := exec.Command(bin, "-c", "echo hello; exit 7").CombinedOutput()
		exitErr, ok := err.(*exec.ExitError)
		if !ok {
			t.Fatalf("expected *exec.ExitError, got %v (output: %s)", err, out)
		}
		if exitErr.ExitCode() != 7 {
			t.Fatalf("exit code = %d, want 7", exitErr.ExitCode())
		}
		if got := strings.TrimSpace(string(out)); got != "hello" {
			t.Fatalf("output = %q, want %q", got, "hello")
		}
	})

	t.Run("dash_c_sanitizer_warning_on_stderr", func(t *testing.T) {
		cmd := exec.Command(bin, "-c", "trap 'echo cleaned' TERM EXIT")
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("run: %v (stderr: %s)", err, stderr.String())
		}
		if got := strings.TrimSpace(stdout.String()); got != "cleaned" {
			t.Fatalf("stdout = %q, want %q", got, "cleaned")
		}
		if !strings.HasPrefix(stderr.String(), "[ucd-sh] ") {
			t.Fatalf("stderr = %q, want it prefixed with %q", stderr.String(), "[ucd-sh] ")
		}
	})

	t.Run("install_produces_a_working_copy", func(t *testing.T) {
		// Deliberately avoid "install" in the filename: Windows' UAC
		// installer-detection heuristic auto-requests elevation for
		// unsigned executables whose name matches *install*/*setup*/etc,
		// which has nothing to do with our copy logic.
		dest := filepath.Join(t.TempDir(), "ucd-sh-copy.exe")
		out, err := exec.Command(bin, "--install", dest).CombinedOutput()
		if err != nil {
			t.Fatalf("--install: %v (output: %s)", err, out)
		}

		out, err = exec.Command(dest, "-c", "echo works-from-installed-copy").CombinedOutput()
		if err != nil {
			t.Fatalf("exec installed copy: %v (output: %s)", err, out)
		}
		if got := strings.TrimSpace(string(out)); got != "works-from-installed-copy" {
			t.Fatalf("output = %q, want %q", got, "works-from-installed-copy")
		}
	})
}

// parseStatfsLine parses the one-line "free=<bytes> total=<bytes>" contract
// that `ucd-sh statfs` prints, failing the test on any deviation from it.
func parseStatfsLine(t *testing.T, stdout string) (free, total uint64) {
	t.Helper()
	if !strings.HasSuffix(stdout, "\n") || strings.Count(stdout, "\n") != 1 {
		t.Fatalf("stdout = %q, want exactly one newline-terminated line", stdout)
	}
	if _, err := fmt.Sscanf(stdout, "free=%d total=%d\n", &free, &total); err != nil {
		t.Fatalf("stdout = %q, does not match %q: %v", stdout, "free=<bytes> total=<bytes>", err)
	}
	return free, total
}

func TestUcdSh_Statfs_PrintsFreeAndTotal(t *testing.T) {
	var out, errOut bytes.Buffer
	code := run([]string{"statfs", t.TempDir()}, strings.NewReader(""), &out, &errOut)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr: %s)", code, errOut.String())
	}
	free, total := parseStatfsLine(t, out.String())
	// free may legitimately be 0 on a full disk; total never is.
	if total == 0 {
		t.Fatalf("total = 0, want a positive size (stdout: %q)", out.String())
	}
	if free > total {
		t.Fatalf("free = %d exceeds total = %d", free, total)
	}
}

func TestUcdSh_Statfs_MissingPathExitsNonZeroAndPrintsNothing(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "does-not-exist")
	var out, errOut bytes.Buffer
	code := run([]string{"statfs", missing}, strings.NewReader(""), &out, &errOut)
	if code == 0 {
		t.Fatalf("exit code = 0, want non-zero for a missing path")
	}
	if out.Len() != 0 {
		t.Fatalf("stdout = %q, want empty so a caller cannot parse a zero out of it", out.String())
	}
	if !strings.HasPrefix(errOut.String(), "[ucd-sh] statfs: ") {
		t.Fatalf("stderr = %q, want it prefixed with %q", errOut.String(), "[ucd-sh] statfs: ")
	}
}

func TestUcdSh_Statfs_WrongArgCountIsUsage(t *testing.T) {
	for _, args := range [][]string{{"statfs"}, {"statfs", "a", "b"}} {
		var out, errOut bytes.Buffer
		code := run(args, strings.NewReader(""), &out, &errOut)
		if code != 2 {
			t.Fatalf("run(%q) exit code = %d, want 2", args, code)
		}
		if out.Len() != 0 {
			t.Fatalf("run(%q) stdout = %q, want empty", args, out.String())
		}
		if !strings.Contains(errOut.String(), "usage:") {
			t.Fatalf("run(%q) stderr = %q, want a usage message", args, errOut.String())
		}
	}
}

// TestCLI_Statfs_EndToEnd drives the real binary: stdout must be exactly the
// one-line contract with nothing else on it, and a failure must leave stdout
// empty.
func TestCLI_Statfs_EndToEnd(t *testing.T) {
	bin := buildUcdSh(t)

	var stdout, stderr bytes.Buffer
	cmd := exec.Command(bin, "statfs", t.TempDir())
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("statfs: %v (stderr: %s)", err, stderr.String())
	}
	parseStatfsLine(t, stdout.String())

	stdout.Reset()
	stderr.Reset()
	cmd = exec.Command(bin, "statfs", filepath.Join(t.TempDir(), "does-not-exist"))
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err == nil {
		t.Fatal("statfs of a missing path succeeded, want a non-zero exit")
	}
	if stdout.Len() != 0 {
		t.Fatalf("stdout = %q, want empty on failure", stdout.String())
	}
}

// buildUcdSh compiles cmd/ucd-sh into a temp directory once per test binary
// run and returns the resulting executable's path.
func buildUcdSh(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "ucd-sh-under-test.exe")
	cmd := exec.Command("go", "build", "-o", bin, ".")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go build ./cmd/ucd-sh: %v\n%s", err, out)
	}
	return bin
}

func TestUcdSh_Ownership_ArgValidationIsUsageOrBadInput(t *testing.T) {
	cases := []struct {
		name string
		args []string
		want int
	}{
		{"fsgroup no args", []string{"fsgroup"}, 2},
		{"fsgroup gid only", []string{"fsgroup", "100"}, 2},
		{"fsgroup policy only", []string{"fsgroup", "--policy=Always", "100"}, 2},
		{"fsgroup bad policy", []string{"fsgroup", "--policy=Never", "100", "/x"}, 2},
		{"fsgroup bad gid", []string{"fsgroup", "abc", "/x"}, 2},
		{"fsgroup negative gid", []string{"fsgroup", "-1", "/x"}, 2},
		{"chown-as no args", []string{"chown-as"}, 2},
		{"chown-as no path", []string{"chown-as", "1:2"}, 2},
		{"chown-as missing colon", []string{"chown-as", "12", "/x"}, 2},
		{"chown-as bad uid", []string{"chown-as", "a:2", "/x"}, 2},
		{"chown-as bad gid", []string{"chown-as", "1:b", "/x"}, 2},
		{"secctx-probe no args", []string{"secctx-probe"}, 2},
		{"secctx-probe two args", []string{"secctx-probe", "a", "b"}, 2},
	}
	for _, tc := range cases {
		var out, errOut bytes.Buffer
		code := run(tc.args, strings.NewReader(""), &out, &errOut)
		if code != tc.want {
			t.Errorf("%s: exit = %d, want %d (stderr: %s)", tc.name, code, tc.want, errOut.String())
		}
		if out.Len() != 0 {
			t.Errorf("%s: stdout = %q, want empty", tc.name, out.String())
		}
		if errOut.Len() == 0 {
			t.Errorf("%s: stderr empty", tc.name)
		}
	}
}

func TestUcdSh_Usage_MentionsOwnershipCommands(t *testing.T) {
	var out, errOut bytes.Buffer
	run(nil, strings.NewReader(""), &out, &errOut)
	for _, w := range []string{"fsgroup", "chown-as", "secctx-probe"} {
		if !strings.Contains(errOut.String(), w) {
			t.Errorf("usage lacks %q: %s", w, errOut.String())
		}
	}
}

func TestRun_EnvModeUsageErrorExitTwo(t *testing.T) {
	var out, errOut bytes.Buffer
	code := run([]string{"env", "A=1"}, strings.NewReader(""), &out, &errOut)
	if code != 2 {
		t.Fatalf("exit code = %d, want 2 (stderr: %s)", code, errOut.String())
	}
}

func TestRun_EnvModeMissingCommand127(t *testing.T) {
	var out, errOut bytes.Buffer
	code := run([]string{"env", "A=1", "--", "definitely-not-a-command-xyz"}, strings.NewReader(""), &out, &errOut)
	if code != 127 {
		t.Fatalf("exit code = %d, want 127 (stderr: %s)", code, errOut.String())
	}
}

func TestRun_ExecDetachedUsage(t *testing.T) {
	for _, args := range [][]string{
		{"exec-detached"},
		{"exec-detached", "--dir", "/x"},        // no command
		{"exec-detached", "--dir", "/x", "--"},  // empty command
		{"exec-detached", "--", "echo"},         // no --dir
		{"exec-detached", "--bogus", "--", "x"}, // unknown flag
	} {
		var out, errOut bytes.Buffer
		if code := run(args, strings.NewReader(""), &out, &errOut); code != 2 {
			t.Errorf("run(%v) = %d, want 2 (stderr: %s)", args, code, errOut.String())
		}
	}
}

func TestRun_FollowSignalStatusUsage(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want int
	}{
		{[]string{"follow"}, 64},
		{[]string{"follow", "--dir", "/x", "--stdout-from", "nope"}, 64},
		{[]string{"follow", "--dir", "/x", "--stderr-from", "-1"}, 64},
		{[]string{"follow", "--dir", "/x", "--bogus", "1"}, 64},
		{[]string{"signal", "--dir", "/x"}, 2},
		{[]string{"signal", "--dir", "/x", "HUP"}, 2},
		{[]string{"signal", "TERM"}, 2},
		{[]string{"status"}, 2},
		{[]string{"__supervise", "--dir", "/x"}, 2},
	} {
		var out, errOut bytes.Buffer
		if code := run(tc.args, strings.NewReader(""), &out, &errOut); code != tc.want {
			t.Errorf("run(%v) = %d, want %d (stderr: %s)", tc.args, code, tc.want, errOut.String())
		}
		if tc.args[0] == "follow" && (out.Len() != 0 || errOut.Len() != 0) {
			t.Errorf("follow wrote to its streams on a usage error: out=%q err=%q", out.String(), errOut.String())
		}
	}
}

func TestRun_StatusMissingAndExited(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "nope")
	var out, errOut bytes.Buffer
	if code := run([]string{"status", "--dir", dir}, strings.NewReader(""), &out, &errOut); code != 0 || out.String() != "missing\n" {
		t.Fatalf("missing: code=%d out=%q err=%q", code, out.String(), errOut.String())
	}
	d2 := t.TempDir()
	if err := os.WriteFile(filepath.Join(d2, "exit"), []byte("9"), 0o600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if code := run([]string{"status", "--dir", d2}, strings.NewReader(""), &out, &errOut); code != 0 || out.String() != "exited 9\n" {
		t.Fatalf("exited: code=%d out=%q", code, out.String())
	}
}

func TestRun_FollowDrainsFromOffsets(t *testing.T) {
	d := t.TempDir()
	for name, content := range map[string]string{"stdout": "abc\ndef\n", "stderr": "e1\ne2\n", "exit": "0"} {
		if err := os.WriteFile(filepath.Join(d, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var out, errOut bytes.Buffer
	code := run([]string{"follow", "--dir", d, "--stdout-from", "4", "--stderr-from", "3"}, strings.NewReader(""), &out, &errOut)
	if code != 0 || out.String() != "def\n" || errOut.String() != "e2\n" {
		t.Fatalf("code=%d out=%q err=%q", code, out.String(), errOut.String())
	}
}

func TestRun_FollowMissingDirExitsOne(t *testing.T) {
	var out, errOut bytes.Buffer
	code := run([]string{"follow", "--dir", filepath.Join(t.TempDir(), "nope")}, strings.NewReader(""), &out, &errOut)
	if code != 1 {
		t.Fatalf("code = %d, want 1", code)
	}
	if out.Len() != 0 || errOut.Len() != 0 {
		t.Fatalf("follow wrote to its streams on an I/O error: out=%q err=%q", out.String(), errOut.String())
	}
}

// An I/O error mid-follow leaves the streams holding exactly the step's bytes
// (the agent counts them as the resume offsets).
func TestRun_FollowIOErrorLeavesStreamsByteIdentical(t *testing.T) {
	d := t.TempDir()
	for name, content := range map[string]string{"stdout": "abc", "stderr": "xyz"} {
		if err := os.WriteFile(filepath.Join(d, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// A non-numeric exit record makes follow fail with an I/O error after it
	// has already started.
	if err := os.WriteFile(filepath.Join(d, "exit"), []byte("garbage"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	code := run([]string{"follow", "--dir", d}, strings.NewReader(""), &out, &errOut)
	if code != 1 || out.String() != "" || errOut.String() != "" {
		t.Fatalf("code=%d out=%q err=%q", code, out.String(), errOut.String())
	}
}

func TestRun_ExecDetachedAttachOnlyMissingExitsThree(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("detached steps are unix-only")
	}
	var out, errOut bytes.Buffer
	dir := filepath.Join(t.TempDir(), "steps", "k")
	code := run([]string{"exec-detached", "--dir", dir, "--attach-only", "--", "true"}, strings.NewReader(""), &out, &errOut)
	if code != 3 {
		t.Fatalf("code = %d, want 3 (stderr: %s)", code, errOut.String())
	}
}

// prepareToolsDir (the part of --install that is specific to the pod's /.ucd
// volume) pre-creates the steps directory as 01777 and, only as root, makes the
// directory root-owned 0755; otherwise it leaves the directory alone and one
// line says so.
func TestPrepareToolsDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("detached steps are unix-only")
	}
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	var errOut bytes.Buffer
	prepareToolsDir(dir, &errOut)
	fi, err := os.Stat(filepath.Join(dir, "steps"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode()&(os.ModeSticky|os.ModePerm) != os.ModeSticky|0o777 {
		t.Fatalf("steps mode = %v, want sticky 0777", fi.Mode())
	}
	di, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if os.Geteuid() == 0 {
		if di.Mode().Perm() != 0o755 {
			t.Fatalf("root: tools dir mode = %v, want 0755", di.Mode())
		}
		return
	}
	if di.Mode().Perm() != 0o777 {
		t.Fatalf("non-root: tools dir must be left alone, mode = %v", di.Mode())
	}
	if !strings.Contains(errOut.String(), "not running as root") {
		t.Fatalf("want a line saying the tools directory stays world-writable, got %q", errOut.String())
	}
}

// When the steps directory cannot be prepared the tools directory is not
// locked (the first step must create it) and the log says it stays writable.
func TestPrepareToolsDir_StepsFailureLeavesDirWritable(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("detached steps are unix-only")
	}
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dir, filepath.Join(dir, "steps")); err != nil {
		t.Fatal(err)
	}
	var errOut bytes.Buffer
	prepareToolsDir(dir, &errOut)
	di, _ := os.Stat(dir)
	if di.Mode().Perm() != 0o777 {
		t.Fatalf("tools dir mode = %v, want 0777", di.Mode())
	}
	if !strings.Contains(errOut.String(), "world-writable") {
		t.Fatalf("log must say /.ucd stays world-writable, got %q", errOut.String())
	}
}

// --install to an ordinary path only copies the binary: its parent directory is
// not locked and no steps directory appears next to it.
func TestRun_InstallElsewhereLeavesParentUntouched(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("modes are not meaningful on windows")
	}
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	if code := run([]string{"--install", filepath.Join(dir, "ucd-sh")}, strings.NewReader(""), &out, &errOut); code != 0 {
		t.Fatalf("exit code = %d (stderr: %s)", code, errOut.String())
	}
	if _, err := os.Stat(filepath.Join(dir, "steps")); !os.IsNotExist(err) {
		t.Fatalf("no steps directory may be created outside /.ucd, stat err = %v", err)
	}
	if di, _ := os.Stat(dir); di.Mode().Perm() != 0o777 {
		t.Fatalf("parent mode = %v, want 0777 untouched", di.Mode())
	}
	if errOut.Len() != 0 {
		t.Fatalf("unexpected stderr: %q", errOut.String())
	}
}
