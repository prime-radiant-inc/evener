//go:build unix

package main

import (
	"os"
	"path/filepath"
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

// resumeBothEnabledRootWithOverlay starts one root opted into both the surface
// tools and the children allowlist, retires it, then resumes it under the
// overlay body the caller supplies. The recorded binding outlives the overlay,
// so a resumed helper still sees the descriptor it was started with.
func resumeBothEnabledRootWithOverlay(t *testing.T, resumedOverlay string) (*acpMCPFixture, []acp.McpServer, func()) {
	t.Helper()
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-resumable-peer") +
		"\n[mcp.fixture]\ntools = true\nchildren = [\"opencode\"]\n")
	_, entry, closeOwner := f.boot("--acp-harness", "fixture")
	closeOwner()
	f.writeHarnesses(f.wireHarness("acp-wire-resumable-peer") + resumedOverlay)
	_, _, closeResumed := f.boot("--resume", entry.SessionID)
	servers := f.recordedServers("session-resume-mcp.json")
	return f, servers, closeResumed
}

// TestServeACPMCPBothEnabledRootListsSurfaceAndDelegationTools pins that a
// root opted into both the surface tools and the children allowlist lists
// exactly the fourteen tools.
func TestServeACPMCPBothEnabledRootListsSurfaceAndDelegationTools(t *testing.T) {
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-peer") +
		"\n[mcp.fixture]\ntools = true\nchildren = [\"opencode\"]\n")
	client, entry, closeOwner := f.boot("--acp-harness", "fixture")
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
}

// TestServeACPMCPDelegationDisabledRefusesDelegationTools pins that a
// surface-only root lists exactly the ten D1 tools and refuses the delegation
// tools as no admitted binding, not as unimplemented ones.
func TestServeACPMCPDelegationDisabledRefusesDelegationTools(t *testing.T) {
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-peer") + "\n[mcp.fixture]\ntools = true\n")
	client, entry, closeOwner := f.boot("--acp-harness", "fixture")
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
}

// TestServeACPMCPRevokedDelegationKeepsListingAndGatesStartSend pins the
// revoked-delegation root: revocation never filters tools/list, start and send
// are refused as no admitted binding, and read and stop get past protocol
// gating to the unimplemented dispatcher.
func TestServeACPMCPRevokedDelegationKeepsListingAndGatesStartSend(t *testing.T) {
	_, servers, closeResumed := resumeBothEnabledRootWithOverlay(t, "\n[mcp.fixture]\ntools = true\n")
	defer closeResumed()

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

// TestServeACPMCPDelegationSuppressedForPi pins that a pi root declaring a
// children allowlist gets no evener helper at all: pi suppresses the parent
// binding, and the children allowlist rides that binding.
func TestServeACPMCPDelegationSuppressedForPi(t *testing.T) {
	f := newACPMCPFixture(t)
	f.installPiAdapter("acp-wire-peer")
	if err := os.WriteFile(filepath.Join(f.root, "acp-harnesses-managed.toml"), []byte("enabled=['pi']\n"), 0600); err != nil {
		t.Fatal(err)
	}
	f.writeHarnesses("[mcp.pi]\nchildren = [\"opencode\"]\n")
	client, entry, closeOwner := f.boot("--acp-harness", "pi")
	defer closeOwner()
	f.completeTurn(client, entry, "pi-delegation-children")

	// No descriptor means neither the four delegation tools nor any surface
	// tool is reachable through a helper on this root.
	assertNoDescriptor(t, f.recordedServers("session-new-mcp.json"))
}
