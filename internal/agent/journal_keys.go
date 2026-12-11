package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/url"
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

// ExecKey derives the directory-safe key of a detached step execution: the
// first 32 hex characters of SHA-256(runID + NUL + journalKey).
func ExecKey(runID, journalKey string) string {
	sum := sha256.Sum256([]byte(runID + "\x00" + journalKey))
	return hex.EncodeToString(sum[:])[:32]
}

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
