//go:build unix

package main

import (
	"fmt"
	"slices"
	"testing"

	acp "github.com/coder/acp-go-sdk"
)

// delegationAndSurfaceToolNames is the full tool set of a root that opted into
// both the surface tools and the children allowlist: the ten D1 surface tools
// plus the four delegation tools.
func delegationAndSurfaceToolNames() []string {
	names := slices.Clone(mcpHelperToolNames)
	return append(names, mcpDelegationToolNames...)
}

// resumeBothEnabledRootWithOverlay starts one root for the harness opted into
// both the surface tools and the children allowlist, retires it, then resumes
// it under the overlay body the caller supplies. The recorded binding outlives
// the overlay, so a resumed helper still sees the descriptor it was started
// with.
func resumeBothEnabledRootWithOverlay(t *testing.T, harness, resumedOverlay string) (*acpMCPFixture, []acp.McpServer, func()) {
	t.Helper()
	f := newACPMCPFixture(t)
	overlay := fmt.Sprintf("\n[mcp.%s]\ntools = true\nchildren = [\"opencode\"]\n", harness)
	if harness == "pi" {
		f.installManagedPi("acp-wire-resumable-peer")
		f.writeHarnesses(overlay)
	} else {
		f.writeHarnesses(f.wireHarness("acp-wire-resumable-peer") + overlay)
	}
	_, entry, closeOwner := f.boot("--acp-harness", harness)
	closeOwner()
	if harness == "pi" {
		f.writeHarnesses(resumedOverlay)
	} else {
		f.writeHarnesses(f.wireHarness("acp-wire-resumable-peer") + resumedOverlay)
	}
	_, _, closeResumed := f.boot("--resume", entry.SessionID)
	servers := f.recordedServers("session-resume-mcp.json")
	return f, servers, closeResumed
}

// TestServeACPMCPBothEnabledRootListsSurfaceAndDelegationTools pins that a
// root opted into both the surface tools and the children allowlist lists
// exactly the fourteen tools.
func TestServeACPMCPBothEnabledRootListsSurfaceAndDelegationTools(t *testing.T) {
	for _, harness := range []string{"fixture", "pi"} {
		t.Run(harness, func(t *testing.T) {
			f := newACPMCPFixture(t)
			overlay := fmt.Sprintf("\n[mcp.%s]\ntools = true\nchildren = [\"opencode\"]\n", harness)
			if harness == "pi" {
				f.installManagedPi("acp-wire-peer")
				f.writeHarnesses(overlay)
			} else {
				f.writeHarnesses(f.wireHarness("acp-wire-peer") + overlay)
			}
			client, entry, closeOwner := f.boot("--acp-harness", harness)
			defer closeOwner()
			f.completeTurn(client, entry, "mcp-both-enabled")

			stdio := requireEvenerStdio(t, f.recordedServers("session-new-mcp.json"))
			session := launchMCPHelperAfterBinding(t, stdio)
			defer session.close()
			initializeMCPHelper(t, session)

			want := delegationAndSurfaceToolNames()
			listed := listMCPTools(t, session, 2)
			if !delegationToolSetMatches(listed, want) {
				t.Errorf("both-enabled tools/list returned %d tool(s) %v, want exactly the 14 surface and delegation tools %v",
					len(listed), listed, want)
			}
		})
	}
}

// TestServeACPMCPDelegationDisabledRefusesDelegationTools pins that a
// surface-only root lists exactly the ten D1 tools and refuses the delegation
// tools as no admitted binding, not as unimplemented ones.
func TestServeACPMCPDelegationDisabledRefusesDelegationTools(t *testing.T) {
	for _, harness := range []string{"fixture", "pi"} {
		t.Run(harness, func(t *testing.T) {
			f := newACPMCPFixture(t)
			overlay := fmt.Sprintf("\n[mcp.%s]\ntools = true\n", harness)
			if harness == "pi" {
				f.installManagedPi("acp-wire-peer")
				f.writeHarnesses(overlay)
			} else {
				f.writeHarnesses(f.wireHarness("acp-wire-peer") + overlay)
			}
			client, entry, closeOwner := f.boot("--acp-harness", harness)
			defer closeOwner()
			f.completeTurn(client, entry, "mcp-surface-only")

			stdio := requireEvenerStdio(t, f.recordedServers("session-new-mcp.json"))
			session := launchMCPHelperAfterBinding(t, stdio)
			defer session.close()
			initializeMCPHelper(t, session)

			listed := listMCPTools(t, session, 2)
			if !delegationToolSetMatches(listed, mcpHelperToolNames) {
				t.Errorf("surface-only tools/list returned %d tool(s) %v, want exactly the ten surface tools %v",
					len(listed), listed, mcpHelperToolNames)
			}
			for i, tool := range []string{"delegate_read", "delegate_stop"} {
				class, code := callMCPTool(session, 10+i, tool)
				if class != mcpReplyError || code != wantBindingRefusalCode {
					t.Errorf("surface-only tools/call %s outcome = %q with code %d, want the no-admitted-binding refusal %d",
						tool, class, code, wantBindingRefusalCode)
				}
			}
		})
	}
}

// TestServeACPMCPRevokedDelegationKeepsListingAndGatesStartSend pins the
// revoked-delegation root: revocation never filters tools/list, start and send
// are refused as no admitted binding, and read and stop get past protocol
// gating to the unimplemented dispatcher.
func TestServeACPMCPRevokedDelegationKeepsListingAndGatesStartSend(t *testing.T) {
	for _, harness := range []string{"fixture", "pi"} {
		t.Run(harness, func(t *testing.T) {
			overlay := fmt.Sprintf("\n[mcp.%s]\ntools = true\n", harness)
			_, servers, closeResumed := resumeBothEnabledRootWithOverlay(t, harness, overlay)
			defer closeResumed()
			assertRevokedDelegationSurface(t, servers)
		})
	}
}

// assertRevokedDelegationSurface drives a resumed helper whose delegation
// grant the current overlay revoked.
func assertRevokedDelegationSurface(t *testing.T, servers []acp.McpServer) {
	t.Helper()
	stdio := requireEvenerStdio(t, servers)
	session := launchMCPHelperAfterBinding(t, stdio)
	defer session.close()
	initializeMCPHelper(t, session)

	want := delegationAndSurfaceToolNames()
	listed := listMCPTools(t, session, 2)
	if !delegationToolSetMatches(listed, want) {
		t.Errorf("revoked-delegation tools/list returned %d tool(s) %v, want all 14: revocation never filters the list",
			len(listed), listed)
	}

	for i, tool := range []string{"delegate_start", "delegate_send"} {
		class, code := callMCPTool(session, 10+i, tool)
		if class != mcpReplyError || code != wantBindingRefusalCode {
			t.Errorf("revoked-delegation tools/call %s outcome = %q with code %d, want the no-admitted-binding refusal %d",
				tool, class, code, wantBindingRefusalCode)
		}
	}

	// Read and stop carry no revocation gate: they must not answer either
	// protocol refusal. Until the dispatcher lands they answer the
	// unimplemented refusal, so the assertion names neither exact code.
	for i, tool := range []string{"delegate_read", "delegate_stop"} {
		class, code := callMCPTool(session, 20+i, tool)
		if class == mcpReplyError && (code == wantBindingRefusalCode || code == wantLivePromptRefusalCode) {
			t.Errorf("revoked-delegation tools/call %s code = %d, want past protocol gating (neither the binding refusal %d nor the live-prompt refusal %d)",
				tool, code, wantBindingRefusalCode, wantLivePromptRefusalCode)
		}
	}
}
