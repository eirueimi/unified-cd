package agent

import (
	"context"
	"regexp"
	"strings"
	"testing"

	"github.com/eirueimi/unified-cd/internal/api"
	"github.com/eirueimi/unified-cd/internal/shim"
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

func TestNewExecKey_NonceIsRandomAndKeepsTheBase(t *testing.T) {
	a, b := NewExecKey("run1", "main/s0/a1"), NewExecKey("run1", "main/s0/a1")
	re := regexp.MustCompile(`^[0-9a-f]{32}-[0-9a-f]{32}$`)
	if !re.MatchString(a) || !re.MatchString(b) {
		t.Fatalf("keys %q %q", a, b)
	}
	if a == b {
		t.Fatal("two new keys for one attempt are equal: the nonce is not random")
	}
	if a[:32] != ExecKey("run1", "main/s0/a1") {
		t.Fatalf("base of %q is not the ExecKey", a)
	}
}

func TestValidExecKey(t *testing.T) {
	h := ExecKey("run", "main/s0")
	n := NewExecKey("run", "main/s0")
	for name, tc := range map[string]struct {
		key       string
		valid     bool
		wantNonce bool
	}{
		"plain legacy hash":  {h, true, false},
		"hash and nonce":     {n, true, true},
		"path traversal":     {"../x", false, false},
		"traversal in nonce": {h + "-../../../etc/passwd", false, false},
		"slash":              {h[:31] + "/", false, false},
		"uppercase hex":      {strings.ToUpper(h), false, false},
		"too short":          {h[:31], false, false},
		"too long":           {h + "0", false, false},
		"extra suffix":       {n + "-00", false, false},
		"trailing newline":   {h + "\n", false, false},
		"short nonce":        {h + "-" + h[:31], false, false},
		"empty":              {"", false, false},
	} {
		t.Run(name, func(t *testing.T) {
			if got := ValidExecKey(tc.key); got != tc.valid {
				t.Fatalf("ValidExecKey(%q) = %v, want %v", tc.key, got, tc.valid)
			}
			if got := ExecKeyHasNonce(tc.key); got != tc.wantNonce {
				t.Fatalf("ExecKeyHasNonce(%q) = %v, want %v", tc.key, got, tc.wantNonce)
			}
		})
	}
}

// The shim recognises the nonce form by its own regexp; the two must agree on
// what NewExecKey and ExecKey produce.
func TestExecKeyShapeAgreesWithShim(t *testing.T) {
	if k := NewExecKey("run", "k"); !ValidExecKey(k) || !shim.HasStepNonce("/.ucd/steps/"+k) {
		t.Fatalf("NewExecKey %q is not accepted by both validators", k)
	}
	if k := ExecKey("run", "k"); !ValidExecKey(k) || shim.HasStepNonce("/.ucd/steps/"+k) {
		t.Fatalf("ExecKey %q must be valid and carry no nonce", k)
	}
}
