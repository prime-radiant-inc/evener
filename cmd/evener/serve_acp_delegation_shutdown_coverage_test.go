//go:build unix

package main

import (
	"fmt"
	"testing"

	"primeradiant.com/evener/agent/acpdelegate"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

// TestServeACPDelegationPeerCancelledReportsParentInterrupt pins the fold for a
// run the vendor ends itself with StopReasonCancelled: the delegate outcome is
// cancelled with the parent-interrupt reason, even though no control-plane stop
// asked for it.
func TestServeACPDelegationPeerCancelledReportsParentInterrupt(t *testing.T) {
	const harnessID = "child-cancelled"
	recordDir := t.TempDir()
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-peer") +
		f.delegationChildHarness(harnessID, recordDir, "cancelled") +
		fmt.Sprintf("\n[mcp.fixture]\nchildren = [%q]\n", harnessID))
	client, entry, closeOwner := f.boot("--acp-harness", "fixture")
	defer closeOwner()
	_ = f.startHeldTurn(client, entry)

	stdio := requireEvenerStdio(t, f.recordedServers("session-new-mcp.json"))
	session := launchMCPHelperAfterBinding(t, stdio)
	defer session.close()
	initializeMCPHelper(t, session)

	child := startDelegation(t, session, 10, map[string]any{
		"harness": harnessID, "name": "peer-cancelled",
		"brief": "cancel yourself", "request_id": "req-peer-cancelled",
	})
	settled := waitDelegationSettled(t, session, 20, child.Run)
	if settled.Outcome != string(appwire.DelegateOutcomeCancelled) || settled.Reason != "parent_interrupt" {
		t.Fatalf("peer-cancelled run = %q/%q, want cancelled/parent_interrupt", settled.Outcome, settled.Reason)
	}
	events := readDelegationJournal(t, schema.SessionDelegateJournalPath(f.state, entry.SessionID))
	finished := journalEventsOfKind(events, child.ChildID, "delegate_run_finished")
	if len(finished) != 1 {
		t.Fatalf("%d run_finished events after the peer cancellation, want 1", len(finished))
	}
	outcome := journalObject(t, journalObject(t, finished[0], "run_finished"), "outcome")
	if got := journalString(t, outcome, "reason"); got != "parent_interrupt" {
		t.Fatalf("recorded cancellation reason = %q, want %q", got, "parent_interrupt")
	}
}

// TestACPDelegateRefusalShutdownFenceIsTyped pins the mapping every wire and
// MCP stop surface shares: the controller's shutdown refusal becomes the typed
// shutting_down code. The controller itself is covered verb by verb in
// agent/acpdelegate; this is the cmd/evener half of that contract.
func TestACPDelegateRefusalShutdownFenceIsTyped(t *testing.T) {
	err := acpDelegateRefusal(&acpdelegate.RefusalError{
		Code:    acpdelegate.RefusalShuttingDown,
		Message: "the worker is shutting down",
	})
	if got := delegationRefusalInfo(err); got != string(acpDelegationShuttingDown) {
		t.Fatalf("shutdown refusal code = %q (%v), want %q", got, err, string(acpDelegationShuttingDown))
	}
}
