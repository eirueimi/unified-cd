package agent

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/eirueimi/unified-cd/internal/api"
	"github.com/eirueimi/unified-cd/internal/secrets"
)

// errSecretValue is the refusal returned when an expanded value that is about
// to leave the agent (a call: param, a cache key or path, a matrix value)
// contains a secret value of the run. It names the field only: the value, and
// the template it came from, are never printed.
//
// Why refuse instead of mask: these values are persisted by the controller or
// object storage (runs.params, audit_logs.resource, the cache .meta object,
// step variants) where a masked copy would silently change meaning (a different
// cache key, a different child param). Detection is the run masker's exact
// forms (see secrets.Masker); a derived form such as base64 of "user:pass" is
// not detected.
func errSecretValue(field string) error {
	return &secretRefusal{msg: fmt.Sprintf("%s contains a secret value of this run; refusing to use it because it would be stored outside the run's secret store (the value is not shown)", field)}
}

// secretRefusal is the typed refusal, so a caller whose failure would
// otherwise reach only the agent's process log can also write it to the run's
// log (see reportRefusal).
type secretRefusal struct{ msg string }

func (e *secretRefusal) Error() string { return e.msg }

// reportRefusal writes err to the run's System log (step index -1) when it is a
// secret refusal, so the user sees why the step (or, with a nil step, the
// stage) failed. The message names the
// field and never the value; masking is defence in depth.
func reportRefusal(ctx context.Context, client *Client, agentID, runID string, step *api.ClaimStep, masker *secrets.Masker, err error) {
	var r *secretRefusal
	if !errors.As(err, &r) {
		return
	}
	line := "unified-cd: " + r.msg
	if step != nil {
		line = fmt.Sprintf("unified-cd: step %q: %s", step.DisplayName(), r.msg)
	}
	if masker != nil {
		line = masker.Mask(line)
	}
	_ = client.AppendLogBulk(context.WithoutCancel(ctx), agentID, runID, -1, []api.LogAppendRequest{{
		RunID: runID, StepIndex: -1, Stream: "stderr", Timestamp: time.Now().UTC(), Line: line,
	}})
}

// refuseSecret returns errSecretValue(field) when value contains a secret
// value known to m. A nil masker detects nothing.
func refuseSecret(m *secrets.Masker, field, value string) error {
	if m == nil || value == "" {
		return nil
	}
	if m.Detects(value) {
		return errSecretValue(field)
	}
	return nil
}
