// Command govulncheck-stdlib-fix reads `govulncheck -format json` output and
// decides whether a Go toolchain patch bump fixes the standard library
// vulnerabilities the code actually reaches.
//
// Usage:
//
//	govulncheck-stdlib-fix -current 1.26.11 < govulncheck.json
//
// It prints key=value lines suitable for $GITHUB_OUTPUT:
//
//	target=1.26.12      highest fixed version within the current major.minor, or empty
//	ids=GO-2026-0001    comma-separated advisories the bump fixes
//	remaining=true      a reachable finding is NOT fixed by the bump (non-stdlib
//	                    module, no fix, or a fix only in a newer minor)
//
// Only findings with a call-graph trace (trace[0].function set, which is what
// govulncheck's text mode reports as vulnerabilities) count. Findings that are
// merely imported or required are ignored.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

type frame struct {
	Module   string `json:"module"`
	Function string `json:"function"`
}

type finding struct {
	OSV          string  `json:"osv"`
	FixedVersion string  `json:"fixed_version"`
	Trace        []frame `json:"trace"`
}

type message struct {
	Finding *finding `json:"finding"`
}

type version struct{ major, minor, patch int }

var versionRe = regexp.MustCompile(`^v?(\d+)\.(\d+)(?:\.(\d+))?$`)

func parseVersion(s string) (version, bool) {
	m := versionRe.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return version{}, false
	}
	v := version{}
	v.major, _ = strconv.Atoi(m[1])
	v.minor, _ = strconv.Atoi(m[2])
	if m[3] != "" {
		v.patch, _ = strconv.Atoi(m[3])
	}
	return v, true
}

func (v version) less(o version) bool {
	if v.major != o.major {
		return v.major < o.major
	}
	if v.minor != o.minor {
		return v.minor < o.minor
	}
	return v.patch < o.patch
}

func (v version) String() string { return fmt.Sprintf("%d.%d.%d", v.major, v.minor, v.patch) }

// Result is the decision for one govulncheck run.
type Result struct {
	Target    string
	IDs       []string
	Remaining bool
}

// Analyze decodes a govulncheck JSON stream and decides on a patch bump from
// the current Go version (the go.mod go line).
func Analyze(r io.Reader, current string) (Result, error) {
	cur, ok := parseVersion(current)
	if !ok {
		return Result{}, fmt.Errorf("cannot parse current Go version %q", current)
	}
	var res Result
	var best version
	haveBest := false
	ids := map[string]bool{}

	dec := json.NewDecoder(r)
	for {
		var m message
		if err := dec.Decode(&m); err == io.EOF {
			break
		} else if err != nil {
			return Result{}, fmt.Errorf("decode govulncheck json: %w", err)
		}
		f := m.Finding
		if f == nil || len(f.Trace) == 0 || f.Trace[0].Function == "" {
			continue // module- or package-level finding: not reachable
		}
		if mod := f.Trace[0].Module; mod != "stdlib" && mod != "toolchain" {
			res.Remaining = true // Dependabot's job
			continue
		}
		fixed, ok := parseVersion(f.FixedVersion)
		if !ok || fixed.major != cur.major || fixed.minor != cur.minor || !cur.less(fixed) {
			res.Remaining = true // no fix, or only in another minor line
			continue
		}
		if !haveBest || best.less(fixed) {
			best, haveBest = fixed, true
		}
		ids[f.OSV] = true
	}
	if haveBest {
		res.Target = best.String()
	}
	for id := range ids {
		res.IDs = append(res.IDs, id)
	}
	sort.Strings(res.IDs)
	return res, nil
}

func main() {
	current := flag.String("current", "", "current Go version from the go.mod go line, for example 1.26.11")
	flag.Parse()
	res, err := Analyze(os.Stdin, *current)
	if err != nil {
		fmt.Fprintln(os.Stderr, "govulncheck-stdlib-fix:", err)
		os.Exit(2)
	}
	fmt.Printf("target=%s\n", res.Target)
	fmt.Printf("ids=%s\n", strings.Join(res.IDs, ","))
	fmt.Printf("remaining=%t\n", res.Remaining)
}
