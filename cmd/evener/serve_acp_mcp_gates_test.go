//go:build unix

package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"primeradiant.com/evener/agent/acpdelegate"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/reviewmcp"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/rendezvous"
)

// The typed refusals a bound MCP surface answers with. They are spelled as
// data here so the tests observe them on the wire instead of importing the
// production constants under test.
const (
	// wantLivePromptRefusalCode refuses a mutating tool call that has no live
	// prompt to belong to, distinct from both other surface refusals.
	wantLivePromptRefusalCode = -32012
)

// callMCPTool relays one named tool call through a launched helper and returns
// the reply class and JSON-RPC code. The arguments are empty: these tests pin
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
	return f.startHeldTurnAs(client, entry, "mcp-hold")
}

// startHeldTurnAs starts the held turn under an explicit client mutation id. A
// resumed root replays a mutation the previous worker already admitted, so a
// case that needs the vendor to read a fresh prompt picks an unused id.
func (f *acpMCPFixture) startHeldTurnAs(client *appwire.Client, entry rendezvous.Entry, mutationID string) appwire.TurnStartResponse {
	f.t.Helper()
	response, err := client.TurnStart(f.ctx, appwire.TurnStartParams{
		Ref:                entry.WorkspaceRef,
		ExpectedInstanceID: entry.SessionID,
		ClientMutationID:   mutationID,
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
		for line := range strings.SplitSeq(string(raw), "\n") {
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
	f.cancelHeldTurnAs(client, entry, turn, "mcp-hold")
}

// cancelHeldTurnAs interrupts the held turn started under mutationID.
func (f *acpMCPFixture) cancelHeldTurnAs(client *appwire.Client, entry rendezvous.Entry, turn appwire.Turn, mutationID string) {
	f.t.Helper()
	var response appwire.TurnInterruptResponse
	if err := client.Request(f.ctx, appwire.MethodTurnInterrupt, appwire.TurnInterruptParams{
		Ref:                entry.WorkspaceRef,
		ExpectedInstanceID: entry.SessionID,
		ClientMutationID:   mutationID + "-stop",
	}, &response); err != nil {
		f.t.Fatalf("interrupt the held turn: %v", err)
	}
	f.waitTurnSettled(client, entry, turn)
}

// waitTurnSettled waits until turn leaves the in-progress state.
func (f *acpMCPFixture) waitTurnSettled(client *appwire.Client, entry rendezvous.Entry, turn appwire.Turn) {
	f.t.Helper()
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

// TestServeACPMCPLivePromptRefusedOnIdleParent pins that with a committed
// binding and no prompt in flight, every mutating tool call is refused as
// having no live prompt (-32012), distinct from the not-implemented refusal
// (-32011).
//
// The mutator assertions record with t.Errorf so every mutator's result and
// the embedded controls still run: (a) a read while idle is not the
// live-prompt refusal, and (b) a mutator while a prompt is live is not the
// live-prompt refusal.
func TestServeACPMCPLivePromptRefusedOnIdleParent(t *testing.T) {
	f := newOptedInFixture(t)
	client, entry, closeOwner := f.boot("--acp-harness", "fixture")
	defer closeOwner()

	// One completed turn puts the parent unambiguously idle: the binding has
	// committed and no prompt is still running.
	f.completeTurn(client, entry, "mcp-idle")

	stdio := requireEvenerStdio(t, f.recordedServers("session-new-mcp.json"))
	session := launchMCPHelperAfterBinding(t, stdio)
	defer session.close()
	initializeMCPHelper(t, session)

	// Every mutating tool answers the live-prompt refusal while the parent is
	// idle.
	codes := make([]int, 0, len(mcpMutatingToolNames))
	for i, tool := range mcpMutatingToolNames {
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
	t.Logf("idle mutator codes %v = %v", mcpMutatingToolNames, codes)

	// CONTROL (a): reads carry no live-prompt gate. While idle, notes_read
	// answers a result, never the live-prompt refusal.
	class, code := callMCPTool(session, 30, "notes_read")
	if class == mcpReplyError && code == wantLivePromptRefusalCode {
		t.Fatalf("idle read tools/call code = %d, want anything but the live-prompt refusal %d",
			code, wantLivePromptRefusalCode)
	}
	if class != mcpReplyResult {
		t.Fatalf("idle read tools/call outcome = %q with code %d, want a result", class, code)
	}

	// CONTROL (b): while a prompt is live, a mutator is not refused for want of
	// a live prompt; only the live-prompt refusal is forbidden here.
	hold := f.startHeldTurn(client, entry)
	class, code = callMCPTool(session, 31, "notes_agent_set")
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
	servers := f.recordedServers("session-resume-mcp.json")
	return f, servers, closeResumed
}

// resumePiOptedInRootWithOverlay starts one opted-in Settings-managed Pi root,
// retires it, then resumes it under the overlay body the caller supplies.
func resumePiOptedInRootWithOverlay(t *testing.T, resumedOverlay string) (*acpMCPFixture, []acp.McpServer, func()) {
	t.Helper()
	f := newACPMCPFixture(t)
	f.installManagedPi("acp-wire-resumable-peer")
	f.writeHarnesses("[mcp.pi]\ntools = true\n")
	_, entry, closeOwner := f.boot("--acp-harness", "pi")
	closeOwner()
	f.writeHarnesses(resumedOverlay)
	_, _, closeResumed := f.boot("--resume", entry.SessionID)
	servers := f.recordedServers("session-resume-mcp.json")
	return f, servers, closeResumed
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
	assertRevokedServersRefuseEveryTool(t, servers)
}

// assertRevokedServersRefuseEveryTool drives the resumed helper of a
// marker-true root whose overlay no longer opts in.
func assertRevokedServersRefuseEveryTool(t *testing.T, servers []acp.McpServer) {
	t.Helper()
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

	// (c) Every tool, read and mutator alike, answers the binding refusal.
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
// root whose overlay still opts in behaves normally. Every call that is not an
// implemented read is refused as not implemented or gated on a live prompt,
// never as no admitted binding, and the idle read is exactly a result. Pinning
// it keeps the revoked mode from over-triggering on a still-opted-in root.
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
		if tool == "notes_read" || tool == "task_list" || tool == "memory_read" || tool == "memory_search" {
			if class != mcpReplyResult {
				t.Fatalf("opted-in tools/call %s outcome = %q with code %d, want a result", tool, class, code)
			}
			continue
		}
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
	if class == mcpReplyError && code == wantBindingRefusalCode {
		t.Fatalf("opted-in idle read code = %d, want anything but the binding refusal %d", code, wantBindingRefusalCode)
	}
	if class != mcpReplyResult {
		t.Fatalf("opted-in idle read outcome = %q with code %d, want a result", class, code)
	}
}

// TestServeACPMCPRevokedPolicyRefusesEverySurfaceTool pins that a root started
// while opted in keeps its recorded binding across a resume, but if its
// overlay no longer opts in, every surface call is refused as no admitted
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
	t.Run("pi overlay removed", func(t *testing.T) {
		_, servers, closeResumed := resumePiOptedInRootWithOverlay(t, "")
		defer closeResumed()
		assertRevokedServersRefuseEveryTool(t, servers)
	})
	t.Run("pi overlay invalid", func(t *testing.T) {
		_, servers, closeResumed := resumePiOptedInRootWithOverlay(t, "\n[mcp.pi]\ntools = 'yes'\n")
		defer closeResumed()
		assertRevokedServersRefuseEveryTool(t, servers)
	})
}

// delegationGateDriver admits every child without a runtime, so a gate test
// reads only the controller's admission decision.
type delegationGateDriver struct{}

func (delegationGateDriver) Spawn(context.Context, acpdelegate.Child) (acpdelegate.Ending, error) {
	return acpdelegate.Ending{Status: acpdelegate.OutcomeCompleted}, nil
}

func (delegationGateDriver) Send(context.Context, acpdelegate.Child) (acpdelegate.Ending, error) {
	return acpdelegate.Ending{Status: acpdelegate.OutcomeCompleted}, nil
}

func (delegationGateDriver) Cancel(context.Context, string) error { return nil }
func (delegationGateDriver) Close(context.Context, string) error  { return nil }

func (delegationGateDriver) ReconcileChild(context.Context, acpdelegate.Child, bool) (bool, error) {
	return true, nil
}

func (delegationGateDriver) CheckAdmission(context.Context, string) (acpdelegate.LaunchCheck, error) {
	return acpdelegate.LaunchCheck{State: acpdelegate.LaunchReady}, nil
}

// newDelegationGateController opens a controller whose driver admits every
// child, so a gate test can latch a parent turn without a vendor runtime.
func newDelegationGateController(t *testing.T) *acpdelegate.Controller {
	t.Helper()
	controller, err := acpdelegate.New(acpdelegate.Options{
		StateDir:       t.TempDir(),
		OwnerSessionID: "s-gate",
		WorkingDir:     t.TempDir(),
		Allowlist:      []string{"fixture"},
		Driver:         delegationGateDriver{},
	})
	if err != nil {
		t.Fatalf("open the delegation controller: %v", err)
	}
	t.Cleanup(func() {
		if err := controller.Close(); err != nil {
			t.Errorf("close the delegation controller: %v", err)
		}
	})
	return controller
}

// newDelegationGateService builds a committed delegation binding over the
// supplied parent-turn reads.
func newDelegationGateService(turn func() string, live func() bool, controller *acpdelegate.Controller) *acpMCPService {
	svc := &acpMCPService{
		grant:      "gate-grant",
		policy:     acpMCPPolicy{delegationEver: true},
		promptLive: live,
		activeTurn: turn,
	}
	svc.committed.Store(true)
	if controller != nil {
		svc.delegates.Store(controller)
	}
	return svc
}

// callDelegationAdmissionGate relays one tool call through the service's own
// handler and returns the protocol code and tool result it answered.
func callDelegationAdmissionGate(t *testing.T, svc *acpMCPService, tool string, arguments map[string]any) (int64, map[string]any) {
	t.Helper()
	body, err := json.Marshal(map[string]any{"tool": tool, "arguments": arguments})
	if err != nil {
		t.Fatalf("encode the %s call: %v", tool, err)
	}
	req := httptest.NewRequest(http.MethodPost, "/call", strings.NewReader(string(body)))
	req.Header.Set(reviewmcp.GrantHeader, svc.grant)
	rec := httptest.NewRecorder()
	svc.answerCall(rec, req)
	var answer struct {
		Code   int64          `json:"code"`
		Result map[string]any `json:"result"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &answer); err != nil {
		t.Fatalf("decode the %s answer: %v (body %s)", tool, err, rec.Body.String())
	}
	return answer.Code, answer.Result
}

// delegationGateErrorCode returns the typed envelope code of a tool error
// result, failing when the answer was a protocol refusal or a receipt.
func delegationGateErrorCode(t *testing.T, result map[string]any) string {
	t.Helper()
	if result == nil {
		t.Fatal("the delegation call answered a protocol refusal, want a tool error result")
	}
	if isError, _ := result["isError"].(bool); !isError {
		t.Fatalf("the delegation call answered a result, want a tool error: %v", result)
	}
	content, _ := result["content"].([]any)
	if len(content) == 0 {
		t.Fatalf("the delegation tool error carried no content: %v", result)
	}
	first, _ := content[0].(map[string]any)
	text, _ := first["text"].(string)
	var envelope struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal([]byte(text), &envelope); err != nil {
		t.Fatalf("the delegation tool error text is not an envelope: %v (%q)", err, text)
	}
	return envelope.Code
}

// TestServeACPMCPDelegationGateRefusesSettledParentTurn pins the delegation
// gate's refusal once the active parent turn has settled: both starting and
// sending answer the live-prompt refusal (-32012). A fixture that wires only
// promptLive keeps the same refusal.
func TestServeACPMCPDelegationGateRefusesSettledParentTurn(t *testing.T) {
	tools := []struct {
		name      string
		arguments map[string]any
	}{
		{"delegate_start", map[string]any{"harness": "fixture", "name": "gate", "brief": "brief", "request_id": "req-settled-start"}},
		{"delegate_send", map[string]any{"child_id": "dlg_gate", "after_run": "dlg_gate:1", "brief": "brief", "request_id": "req-settled-send"}},
	}
	for _, tool := range tools {
		t.Run(tool.name, func(t *testing.T) {
			promptOnly := newDelegationGateService(nil, func() bool { return false }, nil)
			if code, _ := callDelegationAdmissionGate(t, promptOnly, tool.name, tool.arguments); code != wantLivePromptRefusalCode {
				t.Fatalf("promptLive-only %s code = %d, want the live-prompt refusal %d", tool.name, code, wantLivePromptRefusalCode)
			}
			settled := newDelegationGateService(func() string { return "" }, func() bool { return true }, nil)
			if code, _ := callDelegationAdmissionGate(t, settled, tool.name, tool.arguments); code != wantLivePromptRefusalCode {
				t.Fatalf("settled-turn %s code = %d, want the live-prompt refusal %d", tool.name, code, wantLivePromptRefusalCode)
			}
		})
	}
}

// TestServeACPMCPDelegationGateCapturesParentTurnOnce pins that the gate hands
// the controller the turn it read at admission. A turn that settles immediately
// after that read must still be the one the interrupted latch refuses, so the
// handler never reads the active turn a second time.
func TestServeACPMCPDelegationGateCapturesParentTurnOnce(t *testing.T) {
	controller := newDelegationGateController(t)
	seedCtx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	seed, err := controller.Start(seedCtx, acpdelegate.StartRequest{
		Harness: "fixture", Name: "seed", Brief: "seed", RequestID: "req-gate-seed",
	})
	if err != nil {
		t.Fatalf("seed a delegated child: %v", err)
	}
	if report, ok := controller.Read(seedCtx, seed.Run); !ok || report.Outcome == "" {
		t.Fatalf("the seeded run never settled: %+v", report)
	}
	controller.InterruptParentTurn("turn-1")

	tools := []struct {
		name      string
		arguments map[string]any
	}{
		{"delegate_start", map[string]any{"harness": "fixture", "name": "after-stop", "brief": "brief", "request_id": "req-captured-start"}},
		{"delegate_send", map[string]any{"child_id": seed.ChildID, "after_run": seed.Run, "brief": "brief", "request_id": "req-captured-send"}},
	}
	for _, tool := range tools {
		t.Run(tool.name, func(t *testing.T) {
			// The turn is live when the gate reads it; it settles before any
			// second read, so a second read would hand the controller "".
			var settled atomic.Bool
			svc := newDelegationGateService(
				func() string {
					if settled.Load() {
						return ""
					}
					return "turn-1"
				},
				func() bool { settled.Store(true); return true },
				controller,
			)
			_, result := callDelegationAdmissionGate(t, svc, tool.name, tool.arguments)
			if code := delegationGateErrorCode(t, result); code != acpdelegate.RefusalParentInterrupted {
				t.Fatalf("%s with the turn settled after admission = %q, want the interrupted-parent refusal %q",
					tool.name, code, acpdelegate.RefusalParentInterrupted)
			}
		})
	}
}
