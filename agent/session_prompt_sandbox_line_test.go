package agent

import (
	"testing"

	"primeradiant.com/evener/agent/internal/agenttest"
)

// The sandbox line of the system prompt tells the model whether its network is
// on or off, so the two policies must render differently.
func TestSandboxPromptBoundaryDisclosesTheNetworkDecision(t *testing.T) {
	t.Parallel()
	off := sandboxPromptBoundary(agenttest.NetworkEnv(t, false).Sandbox)
	on := sandboxPromptBoundary(agenttest.NetworkEnv(t, true).Sandbox)
	if off == "" || on == "" || off == on {
		t.Fatalf("network off renders %q and network on renders %q, want two different lines", off, on)
	}
}
