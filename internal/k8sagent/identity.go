package k8sagent

import (
	"errors"
	"log/slog"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/httpstream"
)

// isIdentityRevoked reports whether err says the Kubernetes API server no
// longer accepts this agent's credentials. The agent authenticates with a
// service account token bound to its own pod, so the token is revoked the
// moment the pod object is deleted (kubectl delete --grace-period=0 --force),
// a little before the kubelet stops the process. An Unauthorized reply
// therefore means the agent itself is going away, not that a run misbehaved.
//
// A failed exec upgrade does not report the 401 as a StatusError, so those
// shapes are matched by their message. The websocket executor wraps it in an
// httpstream.UpgradeFailureError. The SPDY executor the agent uses
// (remotecommand.NewSPDYExecutor) returns a plain error built from the Status
// body's message: "unable to upgrade connection: Unauthorized". That is what a
// step exec started after the agent's pod was force-deleted gets.
func isIdentityRevoked(err error) bool {
	if err == nil {
		return false
	}
	if apierrors.IsUnauthorized(err) {
		return true
	}
	if httpstream.IsUpgradeFailure(err) && strings.Contains(err.Error(), "Unauthorized") {
		return true
	}
	return strings.Contains(err.Error(), spdyUpgradeUnauthorized)
}

// spdyUpgradeUnauthorized is the text of the SPDY exec upgrade's error for a
// 401 reply ("unable to upgrade connection: " followed by the Status message,
// which is "Unauthorized" for a token the API server does not accept).
const spdyUpgradeUnauthorized = "unable to upgrade connection: Unauthorized"

// ErrIdentityRevoked is what Run returns when the agent stopped because the
// API server no longer accepts its credentials: the process exits non-zero
// and Kubernetes restarts it (with a fresh token, if its pod still exists).
var ErrIdentityRevoked = errors.New("k8s: the API server no longer accepts this agent's credentials")

// revokedLeaveGrace bounds how long a revoked agent waits for its in-flight
// runs to leave before it abandons them (a stopped journal leaves a durable
// run for takeover). It replaces a longer or unbounded drain timeout.
var revokedLeaveGrace = 30 * time.Second

// noteIdentityRevoked is called on the first sign that this agent's own
// identity is revoked. A revoked agent can no longer run anything: every
// claim would fail before its pod is ready and be left for takeover, and a
// group agent (possibly this one) would take it over and requeue it, a loop
// that never ends while this process lives. So the agent stops claiming and
// polling orphans at once, and Run returns ErrIdentityRevoked once its runs
// are left.
func (a *K8sAgent) noteIdentityRevoked() {
	a.revokeOnce.Do(func() {
		a.identityRevoked.Store(true)
		slog.Error("k8s: the API server no longer accepts this agent's credentials; it stops claiming and exits once its runs are left for takeover")
		a.stopMu.Lock()
		stop := a.stopClaims
		a.stopMu.Unlock()
		if stop != nil {
			stop()
		}
	})
}

// leaveIfRevokedJ is the one rule for an Unauthorized reply from the API
// server on a durable run (Ruling T16a): this agent has lost its identity,
// which is agent loss, not a fault of the run. The journal is marked lost so
// that nothing more is reported or recorded and no pod is torn down, and the
// agent stops claiming (noteIdentityRevoked). It reports whether the run was
// left. A non-durable run (j disabled) is not affected.
func (a *K8sAgent) leaveIfRevokedJ(j interface {
	Enabled() bool
	MarkLost()
}, runID string, err error) bool {
	if err == nil || !j.Enabled() || !isIdentityRevoked(err) {
		return false
	}
	slog.Warn("k8s: agent credentials revoked; leaving the run for takeover", "runId", runID, "error", err)
	j.MarkLost()
	a.noteIdentityRevoked()
	return true
}
