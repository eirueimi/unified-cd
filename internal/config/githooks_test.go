package config

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// hookRepo builds a throwaway repo, installs the real hooks with the real
// installer, and returns a helper that runs git in it.
func hookRepo(t *testing.T) func(args ...string) (string, error) {
	t.Helper()
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	src, err := filepath.Abs("../../scripts")
	require.NoError(t, err)
	dir := t.TempDir()
	run := func(args ...string) (string, error) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "HOME="+dir, "GIT_CONFIG_NOSYSTEM=1",
			"GIT_CONFIG_GLOBAL="+os.DevNull)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	_, err = run("init", "-q")
	require.NoError(t, err)
	for _, rel := range []string{"pii-patterns.txt", "install-githooks.sh", "githooks/pre-commit", "githooks/commit-msg", "githooks/pii-lib.sh"} {
		data, err := os.ReadFile(filepath.Join(src, filepath.FromSlash(rel)))
		require.NoError(t, err)
		data = []byte(strings.ReplaceAll(string(data), "\r\n", "\n"))
		dst := filepath.Join(dir, "scripts", filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(dst), 0o755))
		require.NoError(t, os.WriteFile(dst, data, 0o755))
	}
	cmd := exec.Command("sh", "scripts/install-githooks.sh")
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
	return run
}

func TestGitHooks(t *testing.T) {
	const noreply = "1+someone@users.noreply.github.com"
	personal := "someone" + "@gmail" + ".com"
	commit := func(run func(...string) (string, error), email, msg string) (string, error) {
		return run("-c", "user.name=T", "-c", "user.email="+email, "commit", "-q", "-m", msg)
	}
	write := func(run func(...string) (string, error), content string) {
		// run's dir is the repo; recover it through rev-parse.
		top, err := run("rev-parse", "--show-toplevel")
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(strings.TrimSpace(top), "f.txt"), []byte(content+"\n"), 0o644))
		_, err = run("add", "f.txt")
		require.NoError(t, err)
	}

	t.Run("personal author email rejected", func(t *testing.T) {
		run := hookRepo(t)
		write(run, "hello")
		out, err := commit(run, personal, "m")
		require.Error(t, err)
		require.Contains(t, out, "identity")
		require.NotContains(t, out, personal, "email must be masked")
	})
	t.Run("noreply author accepted", func(t *testing.T) {
		run := hookRepo(t)
		write(run, "hello")
		out, err := commit(run, noreply, "m")
		require.NoError(t, err, out)
	})
	t.Run("staged home path rejected", func(t *testing.T) {
		run := hookRepo(t)
		write(run, "see C:\\Users\\"+"someone2\\x")
		out, err := commit(run, noreply, "m")
		require.Error(t, err)
		require.Contains(t, out, "f.txt:1")
		require.Contains(t, out, "home-directory path")
		require.NotContains(t, out, "someone2")
	})
	t.Run("placeholder home path accepted", func(t *testing.T) {
		run := hookRepo(t)
		write(run, "see C:\\Users\\<user>\\x and /home/runner/y")
		out, err := commit(run, noreply, "m")
		require.NoError(t, err, out)
	})
	t.Run("webmail trailer rejected", func(t *testing.T) {
		run := hookRepo(t)
		write(run, "hello")
		out, err := commit(run, noreply, "m\n\nCo-authored-by: X <"+personal+">")
		require.Error(t, err)
		require.Contains(t, out, "commit message")
		require.NotContains(t, out, personal)
	})
	t.Run("anthropic noreply trailer accepted", func(t *testing.T) {
		run := hookRepo(t)
		write(run, "hello")
		out, err := commit(run, noreply, "m\n\nCo-Authored-By: Claude <noreply@anthropic.com>")
		require.NoError(t, err, out)
	})
	t.Run("staged secret rejected when gitleaks is installed", func(t *testing.T) {
		if _, err := exec.LookPath("gitleaks"); err != nil {
			t.Skip("gitleaks not installed")
		}
		run := hookRepo(t)
		// Built at runtime so this file never contains a literal the scan flags.
		key := "AKIA" + "ZQ7XK4MRB2WN5TP3"
		write(run, "aws_access_key_id = "+key)
		out, err := commit(run, noreply, "m")
		require.Error(t, err, out)
		require.Contains(t, out, "gitleaks: commit blocked")
		require.NotContains(t, out, key, "secret must be redacted")
	})
	t.Run("placeholder auth header accepted when gitleaks is installed", func(t *testing.T) {
		if _, err := exec.LookPath("gitleaks"); err != nil {
			t.Skip("gitleaks not installed")
		}
		run := hookRepo(t)
		write(run, `curl -H "Authorization: Bearer $TOKEN" http://localhost`)
		out, err := commit(run, noreply, "m")
		require.NoError(t, err, out)
	})
}
