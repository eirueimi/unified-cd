package agent

import (
	"context"
	"regexp"
	"testing"

	"github.com/eirueimi/unified-cd/internal/api"
)

func TestStepKey_Deterministic(t *testing.T) {
	s := api.ClaimStep{Index: 4, MatrixKey: "os=linux"}
	if got := StepKey(PhaseMain, s); got != "main/s4/v=os%3Dlinux" {
		t.Fatalf("got %q", got)
	}
	if got := StepKey(PhaseFinally, api.ClaimStep{Index: 2}); got != "finally/s2" {
		t.Fatalf("got %q", got)
	}
	if StepKey(PhaseMain, s) != StepKey(PhaseMain, s) {
		t.Fatal("not deterministic")
	}
}

func TestExecKey_StableAndSafe(t *testing.T) {
	k := ExecKey("run1", "main/s4/v=os%3Dlinux")
	if !regexp.MustCompile(`^[0-9a-f]{32}$`).MatchString(k) {
		t.Fatalf("key %q", k)
	}
	if k != ExecKey("run1", "main/s4/v=os%3Dlinux") || k == ExecKey("run2", "main/s4/v=os%3Dlinux") {
		t.Fatal("unstable or collision")
	}
}

func TestStepExecContext(t *testing.T) {
	if _, ok := StepExecFrom(context.Background()); ok {
		t.Fatal("unexpected")
	}
	ctx := WithStepExec(context.Background(), StepExec{Key: "e", AttachOnly: true})
	se, ok := StepExecFrom(ctx)
	if !ok || se.Key != "e" || !se.AttachOnly || se.StreamKey("stdout") != "e/stdout" {
		t.Fatalf("%+v", se)
	}
}
