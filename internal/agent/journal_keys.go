package agent

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"net/url"
	"regexp"
	"strconv"

	"github.com/eirueimi/unified-cd/internal/api"
)

// Journal phases. They prefix every journal key so that the same step run in
// different phases of a run never collides.
const (
	PhaseMain    = "main"
	PhaseDrain1  = "drain1"
	PhaseFinally = "finally"
	PhaseDrain2  = "drain2"
	PhaseClose   = "close"
)

// StepKey is the deterministic journal key of one step in one phase:
// "<phase>/s<Index>", plus "/v=<escaped MatrixKey>" for a matrix variant.
func StepKey(phase string, step api.ClaimStep) string {
	k := phase + "/s" + strconv.Itoa(step.Index)
	if step.MatrixKey != "" {
		k += "/v=" + url.QueryEscape(step.MatrixKey)
	}
	return k
}

// ExecKey derives the directory-safe, deterministic key of a detached step
// execution: the first 32 hex characters of SHA-256(runID + NUL + journalKey).
// Anything that knows the run ID and the journal key can compute it, so a
// detached step's directory must not be named by it alone (see NewExecKey).
// It is the name of an execution only for an intent journaled before nonces
// were introduced (v0.29.0).
func ExecKey(runID, journalKey string) string {
	sum := sha256.Sum256([]byte(runID + "\x00" + journalKey))
	return hex.EncodeToString(sum[:])[:32]
}

// execKeyNonceBytes is the size of the random part of a NewExecKey (128 bits).
const execKeyNonceBytes = 16

// NewExecKey returns the exec key of a NEW execution attempt: ExecKey followed
// by "-" and a fresh random nonce (32 hex characters from crypto/rand). The
// nonce makes the step directory name unguessable to the processes of the
// step's own pod, so none of them can create a later step's directory ahead of
// it. The agent journals the key with the attempt's intent before it starts
// the step, and every later agent re-attaches to the same directory by reading
// the key back from the journal (Journal.RecordedExecKey). A new attempt never
// gets a nonce-less key; one found in a journal was written by a v0.29.0 agent
// and is handled as it was there (attach, or start under that name when the
// directory is absent).
func NewExecKey(runID, journalKey string) string {
	var n [execKeyNonceBytes]byte
	_, _ = rand.Read(n[:]) // never fails (Go 1.24+: crashes the program instead)
	return ExecKey(runID, journalKey) + "-" + hex.EncodeToString(n[:])
}

// execKeyRe is the shape of every exec key an agent has ever produced: the
// plain 32-hex ExecKey (an intent journaled by v0.29.0) or ExecKey, "-" and the
// 32-hex nonce (NewExecKey). internal/shim.HasStepNonce matches the second form
// only; a test keeps the two in step.
var execKeyRe = regexp.MustCompile(`^[0-9a-f]{32}(-[0-9a-f]{32})?$`)

// ValidExecKey reports whether key has the shape of an exec key. A key read
// back from the journal is checked with it before it is joined into a path:
// the key names a directory, and its shape alone selects the shim's legacy
// (nonce-less, no owner check) semantics.
func ValidExecKey(key string) bool { return execKeyRe.MatchString(key) }

// ExecKeyHasNonce reports whether a valid exec key carries a nonce (it was made
// by NewExecKey) rather than being a plain v0.29.0 ExecKey.
func ExecKeyHasNonce(key string) bool { return ValidExecKey(key) && len(key) > 32 }

// LogOffsets are the controller-accepted byte offsets of one execution's
// stdout and stderr streams.
type LogOffsets struct{ Stdout, Stderr int64 }

// StepExec describes a journaled step execution handed down to the code that
// runs it.
type StepExec struct {
	// Key is the exec key (see ExecKey).
	Key string
	// Offsets are the log offsets already accepted by the controller.
	Offsets LogOffsets
	// AttachOnly means a previous agent already started the execution: attach
	// to it instead of starting it.
	AttachOnly bool
	// Resume means Key comes from an intent a previous agent journaled before
	// the attempt had a result: that agent may or may not have started the
	// execution, so the backend attaches to it if it exists and starts it
	// otherwise. Without Resume (and without AttachOnly) the execution is new:
	// it is started, and a directory already standing under Key is an error.
	Resume bool
	// Detach, when non-nil, asks the execution to be left running (the agent
	// stops following it). It reports whether the execution was detached.
	Detach func() bool
}

// StreamKey is the log-offset key of one stream ("stdout" or "stderr").
func (se StepExec) StreamKey(stream string) string { return se.Key + "/" + stream }

type stepExecCtxKey struct{}

// WithStepExec attaches se to ctx.
func WithStepExec(ctx context.Context, se StepExec) context.Context {
	return context.WithValue(ctx, stepExecCtxKey{}, se)
}

// StepExecFrom returns the StepExec attached by WithStepExec.
func StepExecFrom(ctx context.Context) (StepExec, bool) {
	se, ok := ctx.Value(stepExecCtxKey{}).(StepExec)
	return se, ok
}
