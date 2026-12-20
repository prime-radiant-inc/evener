//go:build unix

package main

import (
	"fmt"
	"slices"
	"testing"

	acp "github.com/coder/acp-go-sdk"

	"primeradiant.com/evener/appwire"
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

// resumePiBothEnabledRootWithOverlay starts one Settings-managed Pi root opted
// into both tools and children, retires it, then resumes it under the overlay
// body the caller supplies.
func resumePiBothEnabledRootWithOverlay(t *testing.T, resumedOverlay string) (*acpMCPFixture, []acp.McpServer, func()) {
	t.Helper()
	f := newACPMCPFixture(t)
	f.installManagedPi("acp-wire-resumable-peer")
	f.writeHarnesses("[mcp.pi]\ntools = true\nchildren = [\"opencode\"]\n")
	_, entry, closeOwner := f.boot("--acp-harness", "pi")
	closeOwner()
	f.writeHarnesses(resumedOverlay)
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
	assertRevokedDelegationSurface(t, servers)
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

// TestServeACPMCPPiOptInPolicy pins that a Settings-managed Pi root obeys the
// same independent overlay flags as any other profile: children alone lists
// the four delegation tools, tools alone lists the ten surface tools, and both
// list all fourteen.
func TestServeACPMCPPiOptInPolicy(t *testing.T) {
	for _, tc := range []struct {
		name    string
		overlay string
		want    []string
	}{
		{name: "children only", overlay: "[mcp.pi]\nchildren = [\"opencode\"]\n", want: mcpDelegationToolNames},
		{name: "tools only", overlay: "[mcp.pi]\ntools = true\n", want: mcpHelperToolNames},
		{name: "both", overlay: "[mcp.pi]\ntools = true\nchildren = [\"opencode\"]\n", want: delegationAndSurfaceToolNames()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newACPMCPFixture(t)
			f.installManagedPi("acp-wire-peer")
			f.writeHarnesses(tc.overlay)
			_, _, session, closeRoot := bootDelegationRootWithArgs(t, f, []string{"--acp-harness", "pi"})
			defer closeRoot()
			listed := listMCPTools(t, session, 2)
			if !delegationToolSetMatches(listed, tc.want) {
				t.Fatalf("pi tools/list returned %d tool(s) %v, want exactly %v", len(listed), listed, tc.want)
			}
		})
	}
}

// TestServeACPMCPPiRevokedDelegationKeepsListingAndGatesStartSend pins the
// generic revoked-delegation rule on Pi: resume keeps listing all fourteen
// tools while delegate_start and delegate_send are refused as no admitted
// binding.
func TestServeACPMCPPiRevokedDelegationKeepsListingAndGatesStartSend(t *testing.T) {
	_, servers, closeResumed := resumePiBothEnabledRootWithOverlay(t, "\n[mcp.pi]\ntools = true\n")
	defer closeResumed()
	assertRevokedDelegationSurface(t, servers)
}

// TestServeACPMCPPiNarrowedAllowlistRefusesDroppedChild pins that a resumed
// Pi root intersects the saved children grant with the current profile's
// allowlist: the kept child is admitted while the dropped child is refused as
// not allowlisted.
func TestServeACPMCPPiNarrowedAllowlistRefusesDroppedChild(t *testing.T) {
	const (
		narrowHarness = "pi-child-narrow"
		keepHarness   = "pi-child-keep"
	)
	recordDir := t.TempDir()
	f := newACPMCPFixture(t)
	childRows := f.delegationChildHarness(narrowHarness, recordDir, "echo-brief") +
		f.delegationChildHarness(keepHarness, recordDir, "echo-brief")
	f.installManagedPi("acp-wire-resumable-peer")
	f.writeHarnesses(childRows + fmt.Sprintf("\n[mcp.pi]\ntools = true\nchildren = [%q, %q]\n", narrowHarness, keepHarness))
	_, entry, closeOwner := f.boot("--acp-harness", "pi")
	closeOwner()

	f.writeHarnesses(childRows + fmt.Sprintf("\n[mcp.pi]\ntools = true\nchildren = [%q]\n", keepHarness))
	_, _, session, closeResumed := bootDelegationRootWithArgs(t, f, []string{"--resume", entry.SessionID}, "pi-narrow-hold")
	defer closeResumed()

	started := startDelegation(t, session, 10, map[string]any{
		"harness": keepHarness, "name": "kept-child",
		"brief": "kept-by-narrowed-allowlist", "request_id": "req-pi-narrow-keep",
	})
	settled := waitDelegationSettled(t, session, 20, started.Run)
	if settled.Outcome != string(appwire.DelegateOutcomeCompleted) {
		t.Fatalf("kept child outcome = %q/%q, want %q", settled.Outcome, settled.Reason, appwire.DelegateOutcomeCompleted)
	}
	if code := delegationToolErrorCode(t, session, 30, "delegate_start", map[string]any{
		"harness": narrowHarness, "name": "dropped-child",
		"brief": "dropped-by-narrowed-allowlist", "request_id": "req-pi-narrow-dropped",
	}); code != "not_allowlisted" {
		t.Fatalf("dropped child start refusal code = %q, want %q", code, "not_allowlisted")
	}
}
