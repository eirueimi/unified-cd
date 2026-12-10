package main

import (
	"os"
	"reflect"
	"strings"
	"testing"
)

func analyzeFile(t *testing.T, name, current string) Result {
	t.Helper()
	f, err := os.Open("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	res, err := Analyze(f, current)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestMixedFindings(t *testing.T) {
	res := analyzeFile(t, "mixed.json", "1.26.11")
	want := Result{Target: "1.26.13", IDs: []string{"GO-2026-0001", "GO-2026-0002"}, Remaining: true}
	if !reflect.DeepEqual(res, want) {
		t.Fatalf("got %+v, want %+v", res, want)
	}
}

func TestOnlyImportedFindingsAreIgnored(t *testing.T) {
	res := analyzeFile(t, "nonreachable.json", "1.26.11")
	if res.Target != "" || len(res.IDs) != 0 || res.Remaining {
		t.Fatalf("got %+v, want empty result", res)
	}
}

func TestFixOnlyInNewerMinorOrMissing(t *testing.T) {
	res := analyzeFile(t, "newer_minor.json", "1.26.11")
	if res.Target != "" || !res.Remaining {
		t.Fatalf("got %+v, want no target and remaining", res)
	}
}

func TestAlreadyAtTarget(t *testing.T) {
	res := analyzeFile(t, "mixed.json", "1.26.13")
	if res.Target != "" {
		t.Fatalf("got target %q for a toolchain already at the fix", res.Target)
	}
}

func TestTwoPartGoLine(t *testing.T) {
	res := analyzeFile(t, "mixed.json", "1.26")
	if res.Target != "1.26.13" {
		t.Fatalf("got %q", res.Target)
	}
}

func TestBadInput(t *testing.T) {
	if _, err := Analyze(strings.NewReader("{"), "1.26.11"); err == nil {
		t.Fatal("want decode error")
	}
	if _, err := Analyze(strings.NewReader(""), "garbage"); err == nil {
		t.Fatal("want version error")
	}
}
