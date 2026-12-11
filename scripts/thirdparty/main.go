// Command thirdparty generates THIRD_PARTY_LICENSES: the license texts,
// copyright lines and upstream NOTICE files of every third-party component
// that ships in a unified-cd release artifact.
//
// Sources, all read from local caches so the output is reproducible:
//
//   - Go modules linked into the shipped binaries. `go list -deps` is run per
//     shipped command for every release GOOS/GOARCH and the results are
//     unioned; license files come from the module cache. (go-licenses cannot
//     be used: it fails on stdlib packages with recent Go toolchains.)
//   - Web UI runtime packages: the dependency closure of the packages that
//     vite bundles into web/dist, resolved through web/package-lock.json and
//     read from web/node_modules.
//   - VS Code extension runtime packages (editors/vscode), same method.
//
// Usage (from the repository root, after `npm ci` in web/ and editors/vscode/):
//
//	go run ./scripts/thirdparty -o THIRD_PARTY_LICENSES
//
// `make third-party-licenses` does both steps. The output carries no
// timestamps and is sorted, so running it twice yields identical bytes for
// the same go.sum / lock files.
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// Commands whose binaries are shipped (release archives and images).
// ucd-sh is also embedded, prebuilt, in the agent.
var shippedCmds = []string{
	"./cmd/controller",
	"./cmd/unified-cli",
	"./cmd/unified-cd-agent",
	"./cmd/k8s-agent",
	"./cmd/unified-sidecar",
	"./cmd/ucd-sh",
}

var platforms = [][2]string{
	{"linux", "amd64"}, {"linux", "arm64"},
	{"darwin", "amd64"}, {"darwin", "arm64"},
	{"windows", "amd64"},
}

const goModulePath = "github.com/eirueimi/unified-cd"

const (
	ecoGo  = "Go"
	ecoWeb = "npm (web UI)"
	ecoVS  = "npm (VS Code extension)"
)

type legalFile struct {
	Name string
	Body string
}

type component struct {
	Ecosystem string
	Name      string
	Version   string
	Author    string // npm package.json author, shown when no license file exists
	License   string // declared (npm) or detected (Go) license name
	Licenses  []legalFile
	Notices   []legalFile
}

type npmTree struct {
	dir, eco string
	roots    []string
}

func main() {
	out := flag.String("o", "THIRD_PARTY_LICENSES", "output file")
	flag.Parse()

	comps, err := goComponents()
	check(err)
	for _, n := range []npmTree{
		// svelte is a devDependency but its runtime is bundled by vite.
		{"web", ecoWeb, []string{"svelte", "svelte-spa-router"}},
		{"editors/vscode", ecoVS, []string{"yaml"}},
	} {
		c, err := npmComponents(n)
		check(err)
		comps = append(comps, c...)
	}
	check(os.WriteFile(*out, []byte(render(comps)), 0o644))
	fmt.Fprintf(os.Stderr, "wrote %s (%d components)\n", *out, len(comps))
}

func check(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, "thirdparty:", err)
		os.Exit(1)
	}
}

// ---- Go ----

func goComponents() ([]component, error) {
	type mod struct{ version, dir string }
	mods := map[string]mod{}
	for _, cmd := range shippedCmds {
		for _, p := range platforms {
			c := exec.Command("go", "list", "-deps", "-f",
				"{{if .Module}}{{.Module.Path}}\t{{.Module.Version}}\t{{.Module.Dir}}{{end}}", cmd)
			c.Env = append(os.Environ(), "GOOS="+p[0], "GOARCH="+p[1], "CGO_ENABLED=0")
			b, err := c.Output()
			if err != nil {
				return nil, fmt.Errorf("go list %s (%s/%s): %w", cmd, p[0], p[1], err)
			}
			for _, line := range strings.Split(string(b), "\n") {
				f := strings.Split(strings.TrimSpace(line), "\t")
				if len(f) != 3 || f[0] == goModulePath {
					continue
				}
				mods[f[0]] = mod{f[1], f[2]}
			}
		}
	}
	var comps []component
	for _, p := range sortedKeys(mods) {
		m := mods[p]
		c := component{Ecosystem: ecoGo, Name: p, Version: m.version}
		c.Licenses, c.Notices = readLegalFiles(m.dir)
		if len(c.Licenses) == 0 {
			return nil, fmt.Errorf("go module %s %s: no license file in %s", p, m.version, m.dir)
		}
		c.License = detect(c.Licenses)
		comps = append(comps, c)
	}
	return comps, nil
}

// ---- npm ----

type lockfile struct {
	Packages map[string]struct {
		Dependencies map[string]string `json:"dependencies"`
	} `json:"packages"`
}

func npmComponents(t npmTree) ([]component, error) {
	b, err := os.ReadFile(filepath.Join(t.dir, "package-lock.json"))
	if err != nil {
		return nil, err
	}
	var lock lockfile
	if err := json.Unmarshal(b, &lock); err != nil {
		return nil, err
	}
	// resolve finds the lockfile key of dependency name as seen from the
	// package at key (node_modules lookup: nested first, then ancestors).
	resolve := func(key, name string) string {
		for {
			cand := "node_modules/" + name
			if key != "" {
				cand = key + "/node_modules/" + name
			}
			if _, ok := lock.Packages[cand]; ok {
				return cand
			}
			if key == "" {
				return ""
			}
			i := strings.LastIndex(key, "node_modules/")
			if i <= 0 {
				key = ""
			} else {
				key = strings.TrimSuffix(key[:i], "/")
			}
		}
	}
	seen := map[string]bool{}
	var walk func(key string)
	walk = func(key string) {
		if seen[key] {
			return
		}
		seen[key] = true
		for dep := range lock.Packages[key].Dependencies {
			if k := resolve(key, dep); k != "" {
				walk(k)
			}
		}
	}
	for _, r := range t.roots {
		k := resolve("", r)
		if k == "" {
			return nil, fmt.Errorf("%s: root package %q not in lockfile", t.dir, r)
		}
		walk(k)
	}
	var comps []component
	for _, key := range sortedKeys(seen) {
		pdir := filepath.Join(t.dir, filepath.FromSlash(key))
		pb, err := os.ReadFile(filepath.Join(pdir, "package.json"))
		if err != nil {
			return nil, fmt.Errorf("%s not installed (run npm ci in %s): %w", key, t.dir, err)
		}
		var pj struct {
			Name    string          `json:"name"`
			Version string          `json:"version"`
			License json.RawMessage `json:"license"`
			Author  json.RawMessage `json:"author"`
		}
		if err := json.Unmarshal(pb, &pj); err != nil {
			return nil, err
		}
		c := component{Ecosystem: t.eco, Name: pj.Name, Version: pj.Version, License: rawLicense(pj.License), Author: rawAuthor(pj.Author)}
		if c.Name == "" {
			c.Name = key[strings.LastIndex(key, "node_modules/")+len("node_modules/"):]
		}
		c.Licenses, c.Notices = readLegalFiles(pdir)
		if c.License == "" {
			c.License = detect(c.Licenses)
		}
		if len(c.Licenses) == 0 {
			fmt.Fprintf(os.Stderr, "warning: %s %s has no license file (declared: %s)\n", c.Name, c.Version, c.License)
		}
		comps = append(comps, c)
	}
	sort.Slice(comps, func(i, j int) bool { return comps[i].Name < comps[j].Name })
	return comps, nil
}

func rawAuthor(r json.RawMessage) string {
	var s string
	if json.Unmarshal(r, &s) == nil {
		return s
	}
	var o struct{ Name string }
	if json.Unmarshal(r, &o) == nil {
		return o.Name
	}
	return ""
}

func rawLicense(r json.RawMessage) string {
	var s string
	if json.Unmarshal(r, &s) == nil {
		return s
	}
	var o struct{ Type string }
	if json.Unmarshal(r, &o) == nil {
		return o.Type
	}
	return ""
}

// ---- legal files ----

var (
	// Plain-text names only: LICENSE, LICENSE.md, LICENSE-APACHE, NOTICE.txt ...
	// (not notice.go or license_test.go, which are source files).
	licenseRe = regexp.MustCompile(`(?i)^(licen[cs]e|copying|unlicense)([-_][a-z0-9._-]*)?(\.(md|txt|markdown))?$`)
	noticeRe  = regexp.MustCompile(`(?i)^notice([-_][a-z0-9._-]*)?(\.(md|txt|markdown))?$`)
)

func readLegalFiles(dir string) (lic, notice []legalFile) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range ents { // ReadDir is sorted by name
		if e.IsDir() {
			continue
		}
		n := e.Name()
		var dst *[]legalFile
		switch {
		case licenseRe.MatchString(n):
			dst = &lic
		case noticeRe.MatchString(n):
			dst = &notice
		default:
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, n))
		if err != nil {
			continue
		}
		*dst = append(*dst, legalFile{n, normalize(string(b))})
	}
	return
}

func normalize(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	lines := strings.Split(s, "\n")
	for i := range lines {
		lines[i] = strings.TrimRight(lines[i], " \t")
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

func detect(files []legalFile) string {
	var names []string
	for _, f := range files {
		names = append(names, detectOne(f.Body))
	}
	return strings.Join(dedupe(names), " AND ")
}

func detectOne(t string) string {
	l := strings.ToLower(t)
	switch {
	case strings.Contains(l, "apache license") && strings.Contains(l, "version 2.0"):
		return "Apache-2.0"
	case strings.Contains(l, "mozilla public license") && strings.Contains(l, "2.0"):
		return "MPL-2.0"
	case strings.Contains(l, "permission to use, copy, modify, and/or distribute"):
		return "ISC"
	case strings.Contains(l, "permission is hereby granted, free of charge"):
		return "MIT"
	case strings.Contains(l, "redistribution and use in source and binary forms"):
		if strings.Contains(l, "neither the name") || strings.Contains(l, "may be used to endorse") {
			return "BSD-3-Clause"
		}
		return "BSD-2-Clause"
	case strings.Contains(l, "this is free and unencumbered software"):
		return "Unlicense"
	}
	return "see license text"
}

const apacheEnd = "END OF TERMS AND CONDITIONS"

var copyrightRe = regexp.MustCompile(`^\s*(Copyright|\(c\)|\(C\)|©)`)

// copyrights returns the copyright lines of a license file. For Apache-2.0
// texts only the part after the terms is scanned, because the terms
// themselves contain lines that start with the word "copyright".
func copyrights(body string) []string {
	if i := strings.Index(body, apacheEnd); i >= 0 {
		body = body[i:]
	}
	var out []string
	for _, ln := range strings.Split(body, "\n") {
		if copyrightRe.MatchString(ln) && !strings.Contains(ln, "[yyyy]") &&
			!strings.Contains(ln, "{yyyy}") && !strings.Contains(ln, "owner]") {
			out = append(out, strings.TrimSpace(ln))
		}
	}
	return dedupe(out)
}

// canonical is the dedupe key for a license text: the full normalised text,
// so project-specific additions to a LICENSE are never merged away.
func canonical(body string) string { return body }

// ---- render ----

func render(comps []component) string {
	// License texts used by more than one component are printed once.
	uses := map[string][]string{} // canonical text -> component names
	for _, c := range comps {
		for _, f := range c.Licenses {
			k := canonical(f.Body)
			uses[k] = append(uses[k], c.Name)
		}
	}
	var commonKeys []string
	for k, u := range uses {
		if len(u) > 1 {
			commonKeys = append(commonKeys, k)
		}
	}
	sort.Slice(commonKeys, func(i, j int) bool { return hash(commonKeys[i]) < hash(commonKeys[j]) })
	common := map[string]int{}
	for i, k := range commonKeys {
		common[k] = i + 1
	}

	var b strings.Builder
	w := func(f string, a ...any) { fmt.Fprintf(&b, f, a...) }
	const rule = "--------------------------------------------------------------------------------\n"
	const bar = "================================================================================\n"
	counts := map[string]int{}
	for _, c := range comps {
		counts[c.Ecosystem]++
	}
	w("THIRD-PARTY LICENSES AND NOTICES\n\n")
	w("unified-cd is licensed under the Apache License, Version 2.0 (see LICENSE and\n")
	w("NOTICE). The release artifacts (binaries, container images, the Web UI bundle\n")
	w("and the VS Code extension) include or link the third-party components listed\n")
	w("below. Each is distributed under its own license, reproduced here together\n")
	w("with the upstream NOTICE files that Apache-2.0 section 4(d) requires us to\n")
	w("propagate.\n\n")
	w("This file is generated by scripts/thirdparty (run `make third-party-licenses`);\n")
	w("do not edit it by hand. License texts and notices are reproduced verbatim\n")
	w("(only line endings and trailing whitespace are normalised).\n\n")
	w("Contents\n")
	w("  1. Components: %d Go modules, %d Web UI packages, %d VS Code extension package(s)\n",
		counts[ecoGo], counts[ecoWeb], counts[ecoVS])
	w("  2. Common license texts (referenced from the components)\n")
	w("  3. Appendix: upstream NOTICE files\n\n")

	w(bar + "1. COMPONENTS\n" + bar)
	for _, eco := range []string{ecoGo, ecoWeb, ecoVS} {
		w("\n\n######## %s ########\n", eco)
		for _, c := range comps {
			if c.Ecosystem != eco {
				continue
			}
			w("\n" + rule)
			w("%s %s\nLicense: %s\n", c.Name, c.Version, c.License)
			if len(c.Licenses) == 0 {
				w("(this package ships no license file; declared license: %s; author: %s)\n", c.License, c.Author)
			}
			for _, f := range c.Licenses {
				for _, cp := range copyrights(f.Body) {
					w("%s\n", cp)
				}
				if id, ok := common[canonical(f.Body)]; ok {
					w("License text (%s): see common license text #%d in section 2.\n", f.Name, id)
				} else {
					w("\nLicense text (%s):\n\n%s\n", f.Name, f.Body)
				}
			}
			if len(c.Notices) > 0 {
				w("NOTICE: reproduced in section 3.\n")
			}
		}
	}

	w("\n\n" + bar + "2. COMMON LICENSE TEXTS\n" + bar)
	w("\nThese texts are shared verbatim by several components. The copyright holders\n")
	w("of each component are stated in its entry in section 1.\n")
	for i, k := range commonKeys {
		w("\n" + rule)
		w("Common license text #%d (%s), used by %d components\n\n%s\n", i+1, detectOne(k), len(uses[k]), k)
	}

	w("\n\n" + bar + "3. APPENDIX: UPSTREAM NOTICE FILES\n" + bar)
	n := 0
	for _, c := range comps {
		for _, f := range c.Notices {
			n++
			w("\n" + rule)
			w("NOTICE of %s %s (%s)\n\n%s\n", c.Name, c.Version, f.Name, f.Body)
		}
	}
	if n == 0 {
		w("\n(none)\n")
	}
	return b.String()
}

func hash(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func dedupe(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

func sortedKeys[V any](m map[string]V) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}
