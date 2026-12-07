package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	acp "github.com/coder/acp-go-sdk"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/rendezvous"
)

// The typed refusals a bound MCP surface answers with. They are spelled as
// data here so each red observes them on the wire instead of importing the
// production constants it is testing.
const (
	// wantLivePromptRefusalCode refuses a mutating tool call that has no live
	// prompt to belong to, distinct from both other surface refusals.
	wantLivePromptRefusalCode = -32012
	// wantNotImplementedRefusalCode is the not-implemented refusal a bound
	// surface answers with today, distinct from the other two.
	wantNotImplementedRefusalCode = -32011
)

// callMCPTool relays one named tool call through a launched helper and returns
// the reply class and JSON-RPC code. The arguments are empty: this cycle pins
// the admission gate, not any tool's argument schema.
func callMCPTool(session *mcpSession, id int, tool string) (mcpReplyClass, int) {
	_, class, code := session.call(id, "tools/call", map[string]any{
		"name":      tool,
		"arguments": map[string]any{},
	}, mcpHelperCallWait)
	return class, code
}

// listMCPTools asks a launched helper for its surface and returns the listed
// names, failing only when the helper cannot answer at all.
func listMCPTools(t *testing.T, session *mcpSession, id int) []string {
	t.Helper()
	raw, class, _ := session.call(id, "tools/list", map[string]any{}, mcpHelperCallWait)
	if class != mcpReplyResult {
		t.Fatalf("tools/list outcome = %q, want a result", class)
	}
	return mcpToolNames(raw)
}

// startHeldTurn runs a prompt the peer never answers, leaving the worker
// mid-prompt. It returns once the peer has read the prompt, so a relayed call
// cannot race the prompt's arrival at the vendor.
func (f *acpMCPFixture) startHeldTurn(client *appwire.Client, entry rendezvous.Entry) appwire.TurnStartResponse {
	f.t.Helper()
	response, err := client.TurnStart(f.ctx, appwire.TurnStartParams{
		Ref:                entry.WorkspaceRef,
		ExpectedInstanceID: entry.SessionID,
		ClientMutationID:   "mcp-hold",
		Input:              []appwire.InputItem{{Type: "text", Text: "hold"}},
	})
	if err != nil {
		f.t.Fatalf("held turn start: %v", err)
	}
	testwait.Until(f.t, "the peer to read the held prompt", func() bool {
		raw, err := os.ReadFile(filepath.Join(f.wd, "prompt-count"))
		if err != nil {
			return false
		}
		for _, line := range strings.Split(string(raw), "\n") {
			if strings.TrimSpace(line) == "hold" {
				return true
			}
		}
		return false
	})
	return response
}

// cancelHeldTurn interrupts the held turn and waits for it to settle, so no
// prompt is left in flight when the test ends.
func (f *acpMCPFixture) cancelHeldTurn(client *appwire.Client, entry rendezvous.Entry, turn appwire.Turn) {
	f.t.Helper()
	var response appwire.TurnInterruptResponse
	if err := client.Request(f.ctx, appwire.MethodTurnInterrupt, appwire.TurnInterruptParams{
		Ref:                entry.WorkspaceRef,
		ExpectedInstanceID: entry.SessionID,
		ClientMutationID:   "mcp-hold-stop",
	}, &response); err != nil {
		f.t.Fatalf("interrupt the held turn: %v", err)
	}
	testwait.Until(f.t, "the held turn to settle", func() bool {
		page, err := client.ThreadRead(f.ctx, appwire.ThreadReadParams{
			Ref:          entry.WorkspaceRef,
			IncludeTurns: true,
			ItemsView:    string(appwire.TurnItemsViewFull),
		})
		if err != nil {
			return false
		}
		for _, row := range page.Thread.Turns {
			if row.ID == turn.ID {
				return row.Status != appwire.TurnStatusInProgress
			}
		}
		return false
	})
}

// TestServeACPMCPLivePromptRefusedOnIdleParent is a TRUE RED: with a committed
// binding and no prompt in flight, a mutating tool call is refused as having
// no live prompt (-32012), distinct from the not-implemented refusal (-32011).
//
// The red assertions record with t.Errorf so the embedded controls still run:
// (a) a read while idle is not the live-prompt refusal, and (b) the same
// mutating tool while a prompt is live is not the live-prompt refusal.
func TestServeACPMCPLivePromptRefusedOnIdleParent(t *testing.T) {
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-mcp-peer") + "\n[mcp.fixture]\ntools = true\n")
	client, entry, closeOwner := f.boot("--acp-harness", "fixture")
	defer closeOwner()

	// One completed turn puts the parent unambiguously idle: the binding has
	// committed and no prompt is still running.
	f.completeTurn(client, entry, "mcp-idle")

	stdio := requireEvenerStdio(t, f.recordedServers("session-new-mcp.json"))
	session := launchMCPHelperAfterBinding(t, stdio)
	defer session.close()
	initializeMCPHelper(t, session)

	// RED: each unambiguous mutator answers the live-prompt refusal while the
	// parent is idle. Today both answer the not-implemented refusal.
	codes := make([]int, 0, 2)
	for i, tool := range []string{"notes_agent_set", "memory_write"} {
		class, code := callMCPTool(session, 20+i, tool)
		codes = append(codes, code)
		if class != mcpReplyError {
			t.Errorf("idle tools/call %s outcome = %q, want a JSON-RPC error", tool, class)
			continue
		}
		if code != wantLivePromptRefusalCode {
			t.Errorf("idle tools/call %s code = %d, want the live-prompt refusal %d", tool, code, wantLivePromptRefusalCode)
		}
	}
	t.Logf("idle mutator codes (notes_agent_set, memory_write) = %v", codes)

	// CONTROL (a): reads carry no live-prompt gate. While idle, notes_read is
	// still the not-implemented refusal, never the live-prompt refusal.
	class, code := callMCPTool(session, 22, "notes_read")
	if class != mcpReplyError || code == wantLivePromptRefusalCode || code == 0 {
		t.Fatalf("idle read tools/call outcome = %q with code %d, want a nonzero JSON-RPC error other than the live-prompt refusal %d",
			class, code, wantLivePromptRefusalCode)
	}
	if code != wantNotImplementedRefusalCode {
		t.Fatalf("idle read tools/call code = %d, want the not-implemented refusal %d", code, wantNotImplementedRefusalCode)
	}

	// CONTROL (b): while a prompt is live, the same mutator is not refused for
	// want of a live prompt. Today it answers the not-implemented refusal; the
	// real success lands with Task 3, so only the live-prompt refusal is
	// forbidden here.
	hold := f.startHeldTurn(client, entry)
	class, code = callMCPTool(session, 23, "notes_agent_set")
	if class == mcpReplyError && code == wantLivePromptRefusalCode {
		t.Fatalf("live tools/call notes_agent_set code = %d, want anything but the live-prompt refusal %d while a prompt is live",
			code, wantLivePromptRefusalCode)
	}
	t.Logf("live tools/call notes_agent_set outcome = %q code = %d", class, code)
	f.cancelHeldTurn(client, entry, hold.Turn)
}

// resumeOptedInRootWithOverlay starts one opted-in resumable root, retires it,
// then resumes it under the overlay body the caller supplies. It returns the
// resumed fixture, the descriptor list the peer saw on session/resume, and a
// once-only owner close.
func resumeOptedInRootWithOverlay(t *testing.T, resumedOverlay string) (*acpMCPFixture, []acp.McpServer, func()) {
	t.Helper()
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-resumable-peer") + "\n[mcp.fixture]\ntools = true\n")
	_, entry, closeOwner := f.boot("--acp-harness", "fixture")
	closeOwner()
	f.writeHarnesses(f.wireHarness("acp-wire-resumable-peer") + resumedOverlay)
	_, _, closeResumed := f.boot("--resume", entry.SessionID)
	return f, f.recordedServers("session-resume-mcp.json"), closeResumed
}

// assertRevokedPolicyRefusesEveryTool drives the resumed helper of a
// marker-true root whose overlay no longer opts in. The descriptor is still
// supplied on resume (the binding was recorded), the helper still answers and
// lists the exact ten-tool surface, but every call is refused as no admitted
// binding.
func assertRevokedPolicyRefusesEveryTool(t *testing.T, resumedOverlay string) {
	t.Helper()
	_, servers, closeResumed := resumeOptedInRootWithOverlay(t, resumedOverlay)
	defer closeResumed()

	// (a) The recorded binding outlives the overlay: the descriptor is still
	// supplied on the resume.
	stdio := requireEvenerStdio(t, servers)

	// (b) The helper answers initialize and lists exactly the ten tools.
	session := launchMCPHelperAfterBinding(t, stdio)
	defer session.close()
	initializeMCPHelper(t, session)
	listed := listMCPTools(t, session, 2)
	if !mcpToolsMatch(listed) {
		t.Fatalf("tools/list returned %d tool(s) %v, want exactly the ten evener tools %v",
			len(listed), listed, mcpHelperToolNames)
	}

	// (c) RED: every tool, read and mutator alike, answers the binding
	// refusal. Today every call answers the not-implemented refusal.
	codes := make([]int, 0, len(mcpHelperToolNames))
	for i, tool := range mcpHelperToolNames {
		class, code := callMCPTool(session, 10+i, tool)
		codes = append(codes, code)
		if class != mcpReplyError {
			t.Errorf("revoked-policy tools/call %s outcome = %q, want a JSON-RPC error", tool, class)
			continue
		}
		if code != wantBindingRefusalCode {
			t.Errorf("revoked-policy tools/call %s code = %d, want the binding refusal %d", tool, code, wantBindingRefusalCode)
		}
	}
	t.Logf("revoked-policy tool codes (mcpHelperToolNames order) = %v", codes)
}

// assertOptedInPolicyKeepsNormalSurface is the CONTROL: a resumed marker-true
// root whose overlay still opts in behaves normally. Every call is refused as
// not implemented, never as no admitted binding, and the idle read is exactly
// the not-implemented refusal. Pinning it keeps the revoked mode from
// over-triggering on a still-opted-in root.
func assertOptedInPolicyKeepsNormalSurface(t *testing.T) {
	t.Helper()
	_, servers, closeResumed := resumeOptedInRootWithOverlay(t, "\n[mcp.fixture]\ntools = true\n")
	defer closeResumed()

	stdio := requireEvenerStdio(t, servers)
	session := launchMCPHelperAfterBinding(t, stdio)
	defer session.close()
	initializeMCPHelper(t, session)

	for i, tool := range mcpHelperToolNames {
		class, code := callMCPTool(session, 10+i, tool)
		if class != mcpReplyError {
			t.Fatalf("opted-in tools/call %s outcome = %q, want a JSON-RPC error", tool, class)
		}
		if code == wantBindingRefusalCode {
			t.Fatalf("opted-in tools/call %s code = %d, want anything but the binding refusal %d", tool, code, wantBindingRefusalCode)
		}
		if code == 0 {
			t.Fatalf("opted-in tools/call %s returned an error without a code", tool)
		}
	}
	class, code := callMCPTool(session, 30, "notes_read")
	if class != mcpReplyError || code != wantNotImplementedRefusalCode {
		t.Fatalf("opted-in idle read outcome = %q with code %d, want the not-implemented refusal %d",
			class, code, wantNotImplementedRefusalCode)
	}
}

// TestServeACPMCPRevokedPolicyRefusesEverySurfaceTool is a TRUE RED: a root
// started while opted in keeps its recorded binding across a resume, but if
// its overlay no longer opts in, every surface call is refused as no admitted
// binding (-32010) even though the descriptor is supplied.
func TestServeACPMCPRevokedPolicyRefusesEverySurfaceTool(t *testing.T) {
	t.Run("overlay removed", func(t *testing.T) {
		assertRevokedPolicyRefusesEveryTool(t, "")
	})
	t.Run("overlay invalid", func(t *testing.T) {
		assertRevokedPolicyRefusesEveryTool(t, "\n[mcp.fixture]\ntools = 'yes'\n")
	})
	t.Run("overlay still opts in", func(t *testing.T) {
		assertOptedInPolicyKeepsNormalSurface(t)
	})
}
