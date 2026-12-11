package k8sagent

import (
	"strings"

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
// A failed exec upgrade (SPDY or websocket) reports the 401 as text inside an
// httpstream.UpgradeFailureError rather than as a StatusError, so that shape
// is matched by its message.
func isIdentityRevoked(err error) bool {
	if err == nil {
		return false
	}
	if apierrors.IsUnauthorized(err) {
		return true
	}
	return httpstream.IsUpgradeFailure(err) && strings.Contains(err.Error(), "Unauthorized")
}
