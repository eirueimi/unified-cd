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
// webmail addresses. The patterns, skip list and placeholder allowlist live in
// scripts/pii-patterns.txt, shared with the local git hooks in
// scripts/githooks. This guard never names a person, so it is safe to commit.
var piiBinaryExts = map[string]bool{
	".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".ico": true,
	".woff": true, ".woff2": true, ".ttf": true, ".gz": true, ".zip": true,
	".pdf": true, ".vsix": true, ".wasm": true, ".exe": true,
}

type piiRules struct {
	homeRes []*regexp.Regexp // each has a named group "name"
	emailRe []*regexp.Regexp
	allow   map[string]bool
	skip    map[string]bool
}

func loadPIIRules(t testing.TB) piiRules {
	t.Helper()
	data, err := os.ReadFile(filepath.FromSlash("../../scripts/pii-patterns.txt"))
	require.NoError(t, err)
	r := piiRules{allow: map[string]bool{}, skip: map[string]bool{}}
	type home struct{ prefix, suffix string }
	var homes []home
	class := ""
	for _, line := range strings.Split(strings.ReplaceAll(string(data), "\r", ""), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		f := strings.Split(line, ";")
		switch f[0] {
		case "class":
			class = f[1]
		case "home":
			homes = append(homes, home{f[1], f[2]})
		case "email":
			r.emailRe = append(r.emailRe, regexp.MustCompile("(?i)"+f[1]))
		case "skip":
			r.skip[f[1]] = true
		case "allow":
			r.allow[strings.ToLower(f[1])] = true
		}
	}
	require.NotEmpty(t, class)
	for _, h := range homes {
		r.homeRes = append(r.homeRes, regexp.MustCompile(
			"(?:"+h.prefix+")(?P<name>(?:"+class+")+)"+regexp.QuoteMeta(h.suffix)))
	}
	return r
}

// piiFindings returns one description per violating match in content.
func piiFindings(t testing.TB, content string) []string {
	r := loadPIIRules(t)
	var out []string
	for _, re := range r.homeRes {
		for _, m := range re.FindAllStringSubmatch(content, -1) {
			if r.allow[strings.ToLower(m[re.SubexpIndex("name")])] {
				continue
			}
			out = append(out, "home-directory path: "+m[0])
		}
	}
	for _, re := range r.emailRe {
		if re.MatchString(content) {
			out = append(out, "personal webmail address")
		}
	}
	return out
}

func TestPIIFindings(t *testing.T) {
	require.NotEmpty(t, piiFindings(t, `C:\Users\someone2\x`))
	require.NotEmpty(t, piiFindings(t, `cd /c/Users/someone2/proj`))
	require.NotEmpty(t, piiFindings(t, `/home/someone2/proj`))
	require.NotEmpty(t, piiFindings(t, `/Users/someone2/proj`))
	require.NotEmpty(t, piiFindings(t, `mail x`+`@gmail.com`))
	require.Empty(t, piiFindings(t, `C:\Users\<user>\x and /home/<username>/x`))
	require.Empty(t, piiFindings(t, `/home/runner/work and /Users/john.doe/x`))
	require.Empty(t, piiFindings(t, `example@example.com`))
}

// TestNoPIIInTrackedFiles fails when a tracked file contains a user-home
// absolute path or a personal webmail address. Use a placeholder instead
// (`<repo-root>`, `<username>`, `example@example.com`); a new documented
// placeholder name goes into scripts/pii-patterns.txt.
func TestNoPIIInTrackedFiles(t *testing.T) {
	repoRoot, err := filepath.Abs("../..")
	require.NoError(t, err)
	cmd := exec.Command("git", "ls-files", "-z")
	cmd.Dir = repoRoot
	listing, err := cmd.Output()
	if err != nil {
		t.Skipf("file listing unavailable: %v", err)
	}
	rules := loadPIIRules(t)
	for _, rel := range bytes.Split(listing, []byte{0}) {
		path := string(rel)
		if path == "" || rules.skip[path] || piiBinaryExts[strings.ToLower(filepath.Ext(path))] {
			continue
		}
		data, err := os.ReadFile(filepath.Join(repoRoot, filepath.FromSlash(path)))
		if err != nil || bytes.IndexByte(data, 0) >= 0 {
			continue
		}
		for _, f := range piiFindings(t, string(data)) {
			t.Errorf("%s: %s", path, f)
		}
	}
}
