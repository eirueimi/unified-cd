package k8sagent

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestK8sAgentCapabilities(t *testing.T) {
	assert.ElementsMatch(t, []string{"pod", "container", "podtemplate"}, k8sAgentCapabilities(false),
		"securitycontext is implied by pod on the controller; advertising it would break registration against an older controller. podtemplate is advertised on purpose: an older controller refuses it, which enforces upgrading the controller first")
}

func TestK8sAgentCapabilities_Durable(t *testing.T) {
	assert.ElementsMatch(t, []string{"pod", "container", "podtemplate", "durable"}, k8sAgentCapabilities(true))
	assert.NotContains(t, k8sAgentCapabilities(false), "durable")
}
