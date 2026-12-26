package agent

import "testing"

// The sandbox line of the system prompt tells the model whether its network is
// on or off, so the two policies must render differently.
func TestSandboxPromptLineDisclosesTheNetworkDecision(t *testing.T) {
	t.Parallel()
	// One environment for both lines, so only the network decision differs.
	local := netEnv(t, false)
	off := sandboxPromptLine(local)
	local.Sandbox.Network = true
	on := sandboxPromptLine(local)

	if off == "" || on == "" {
		t.Fatalf("a confined sandbox rendered no prompt line: off=%q on=%q", off, on)
	}
	if off == on {
		t.Fatalf("network off and on render the same prompt line: %q", off)
	}
}
