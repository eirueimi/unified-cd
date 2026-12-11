package config

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// AGENTS.md forbids personally identifiable information in tracked files.
// Two leaks keep happening in plans and specs written by tooling: absolute
// home-directory paths that reveal a developer's OS username, and personal
// webmail addresses. This guard matches generic patterns only; it never names
// a person, so it is safe to commit.
var (
	piiHomePathRe = regexp.MustCompile(
		`[A-Za-z]:[\\/]+Users[\\/]+([^\\/\s"'` + "`" + `<>*]+)` +
			`|/Users/([^/\s"'` + "`" + `<>*]+)/` +
			`|/home/([^/\s"'` + "`" + `<>*]+)/`)
	piiEmailRe = regexp.MustCompile(`(?i)[A-Za-z0-9._%+-]+@(gmail|googlemail|yahoo|outlook|hotmail|icloud)\.[a-z.]+`)

	// piiPlaceholderNames are the user-name segments that are documented
	// placeholders or well-known service accounts, not a real person.
	piiPlaceholderNames = map[string]bool{
		"user": true, "username": true, "your-username": true, "you": true,
		"me": true, "name": true, "foo": true, "bar": true, "example": true,
		"john.doe": true, "jane": true, "alice": true, "bob": true,
		"runner": true, "ubuntu": true, "nonroot": true, "node": true,
		"unified": true, "unified-cd": true, "agent": true, "ci": true,
		"default": true, "build": true, "app": true, "someone": true,
		"nobody": true, "root": true, "ec2-user": true, "azureuser": true,
		"vsts": true, "circleci": true, "jenkins": true, "$user": true,
		"${user}": true, "$home": true, "${home}": true, "%username%": true,
		"$(whoami)": true, "{user}": true, "{username}": true,
		"...": true, "…": true,
	}

	// piiSkipFiles are tracked files that legitimately contain the patterns:
	// this guard itself.
	piiSkipFiles = map[string]bool{
		"internal/config/no_pii_test.go": true,
	}
	piiBinaryExts = map[string]bool{
		".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".ico": true,
		".woff": true, ".woff2": true, ".ttf": true, ".gz": true, ".zip": true,
		".pdf": true, ".vsix": true, ".wasm": true, ".exe": true,
	}
)

// piiFindings returns one description per violating match in content.
func piiFindings(content string) []string {
	var out []string
	for _, m := range piiHomePathRe.FindAllStringSubmatch(content, -1) {
		name := m[1] + m[2] + m[3]
		if piiPlaceholderNames[strings.ToLower(name)] {
			continue
		}
		out = append(out, "home-directory path: "+m[0])
	}
	if piiEmailRe.MatchString(content) {
		out = append(out, "personal webmail address")
	}
	return out
}

func TestPIIFindings(t *testing.T) {
	require.NotEmpty(t, piiFindings(`C:\Users\someone2\x`))
	require.NotEmpty(t, piiFindings(`cd /c/Users/someone2/proj`))
	require.NotEmpty(t, piiFindings(`/home/someone2/proj`))
	require.NotEmpty(t, piiFindings(`/Users/someone2/proj`))
	require.NotEmpty(t, piiFindings(`mail x`+`@gmail.com`))
	require.Empty(t, piiFindings(`C:\Users\<user>\x and /home/<username>/x`))
	require.Empty(t, piiFindings(`/home/runner/work and /Users/john.doe/x`))
	require.Empty(t, piiFindings(`example@example.com`))
}

// TestNoPIIInTrackedFiles fails when a tracked file contains a user-home
// absolute path or a personal webmail address. Use a placeholder instead
// (`<repo-root>`, `<username>`, `example@example.com`); a new documented
// placeholder name goes into piiPlaceholderNames.
func TestNoPIIInTrackedFiles(t *testing.T) {
	repoRoot, err := filepath.Abs("../..")
	require.NoError(t, err)
	cmd := exec.Command("git", "ls-files", "-z")
	cmd.Dir = repoRoot
	listing, err := cmd.Output()
	if err != nil {
		t.Skipf("file listing unavailable: %v", err)
	}
	for _, rel := range bytes.Split(listing, []byte{0}) {
		path := string(rel)
		if path == "" || piiSkipFiles[path] || piiBinaryExts[strings.ToLower(filepath.Ext(path))] {
			continue
		}
		data, err := os.ReadFile(filepath.Join(repoRoot, filepath.FromSlash(path)))
		if err != nil || bytes.IndexByte(data, 0) >= 0 {
			continue
		}
		for _, f := range piiFindings(string(data)) {
			t.Errorf("%s: %s", path, f)
		}
	}
}
