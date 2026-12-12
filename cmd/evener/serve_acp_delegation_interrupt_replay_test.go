//go:build unix

package main

import (
	"fmt"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

// delegationRunStartedTurn returns the parent turn one child's initial run was
// admitted under, read from the durable delegate journal.
func delegationRunStartedTurn(t *testing.T, journalPath, childID string) string {
	t.Helper()
	events := readDelegationJournal(t, journalPath)
	started := journalEventsOfKind(events, childID, "delegate_run_started")
	if len(started) != 1 {
		t.Fatalf("child %s journaled %d run starts, want 1", childID, len(started))
	}
	return journalString(t, journalObject(t, started[0], "run_started"), "parent_turn_id")
}

// TestServeACPDelegationInterruptReplayTargetsItsOwnTurn pins the target a
// redelivered turn/interrupt keeps: the mutation binds to the turn that was
// running when it first arrived, so replaying it later cancels that turn's
// children and spares the children of the turn now running.
func TestServeACPDelegationInterruptReplayTargetsItsOwnTurn(t *testing.T) {
	const (
		alphaHarness = "child-interrupt-replay-alpha"
		betaHarness  = "child-interrupt-replay-beta"
	)
	alphaDir, betaDir := t.TempDir(), t.TempDir()
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-peer") +
		f.delegationChildHarness(alphaHarness, alphaDir, "block") +
		f.delegationChildHarness(betaHarness, betaDir, "block") +
		fmt.Sprintf("\n[mcp.fixture]\nchildren = [%q, %q]\n", alphaHarness, betaHarness))
	client, entry, closeOwner := f.boot("--acp-harness", "fixture")
	defer closeOwner()
	// The first turn is interrupted explicitly below, so it needs no cleanup
	// interrupt of its own.
	f.startHeldTurn(client, entry)

	stdio := requireEvenerStdio(t, f.recordedServers("session-new-mcp.json"))
	session := launchMCPHelperAfterBinding(t, stdio)
	defer session.close()
	initializeMCPHelper(t, session)

	alpha := startDelegation(t, session, 10, map[string]any{
		"harness": alphaHarness, "name": "alpha",
		"brief": "hold under the first turn", "request_id": "req-interrupt-replay-1",
	})
	waitDelegationChildRecord(t, alphaDir, "prompt-seen.json")

	interrupt := appwire.TurnInterruptParams{
		Ref:                entry.WorkspaceRef,
		ExpectedInstanceID: entry.SessionID,
		ClientMutationID:   "interrupt-replay-target",
	}
	var first appwire.TurnInterruptResponse
	if err := client.Request(f.ctx, appwire.MethodTurnInterrupt, interrupt, &first); err != nil {
		t.Fatalf("interrupt the first held turn: %v", err)
	}
	waitDelegationCancelledPeer(t, alphaDir)
	if settled := waitDelegationSettled(t, session, 20, alpha.Run); settled.Outcome != "cancelled" || settled.Reason != "parent_interrupt" {
		t.Fatalf("first interrupted child = %q/%q, want cancelled/parent_interrupt", settled.Outcome, settled.Reason)
	}

	// A second turn runs with its own children under a different parent turn.
	second := f.startHeldTurnAs(client, entry, "mcp-hold-second")
	defer f.cancelHeldTurnAs(client, entry, second.Turn, "mcp-hold-second")
	beta := startDelegation(t, session, 30, map[string]any{
		"harness": betaHarness, "name": "beta",
		"brief": "hold under the second turn", "request_id": "req-interrupt-replay-2",
	})
	waitDelegationChildRecord(t, betaDir, "prompt-seen.json")

	journalPath := schema.SessionDelegateJournalPath(f.state, entry.SessionID)
	alphaTurn := delegationRunStartedTurn(t, journalPath, alpha.ChildID)
	betaTurn := delegationRunStartedTurn(t, journalPath, beta.ChildID)
	if alphaTurn == "" || betaTurn == "" || alphaTurn == betaTurn {
		t.Fatalf("interrupt replay setup parent turns = %q/%q, want two distinct turns", alphaTurn, betaTurn)
	}

	// Redeliver the first interrupt's mutation while the second turn runs.
	var replay appwire.TurnInterruptResponse
	if err := client.Request(f.ctx, appwire.MethodTurnInterrupt, interrupt, &replay); err != nil {
		t.Fatalf("replay the first interrupt: %v", err)
	}

	// The replay keeps its original target: the first turn's child stays a
	// single cancelled finish, and the second turn's child is untouched. The
	// controller settles a targeted run inside the interrupt call, so this
	// journal snapshot is the answer for the redelivered mutation itself.
	events := readDelegationJournal(t, journalPath)
	alphaFinished := journalEventsOfKind(events, alpha.ChildID, "delegate_run_finished")
	if len(alphaFinished) != 1 {
		t.Fatalf("replayed interrupt left %d finishes for the first turn's child, want 1", len(alphaFinished))
	}
	alphaOutcome := journalObject(t, journalObject(t, alphaFinished[0], "run_finished"), "outcome")
	if got := journalString(t, alphaOutcome, "status"); got != "cancelled" {
		t.Fatalf("first turn's child outcome = %q, want cancelled", got)
	}
	if got := journalString(t, alphaOutcome, "reason"); got != "parent_interrupt" {
		t.Fatalf("first turn's child reason = %q, want parent_interrupt", got)
	}
	if got := len(journalEventsOfKind(events, beta.ChildID, "delegate_run_finished")); got != 0 {
		t.Fatalf("replaying an earlier interrupt settled the current turn's child (%d finishes), want 0", got)
	}
	report := readDelegationRun(t, session, 40, beta.Run, "")
	if report.Phase != string(appwire.DelegatePhaseRunning) || report.Outcome != "" {
		t.Fatalf("current turn's child after the replay = phase %q outcome %q, want a running unsettled child", report.Phase, report.Outcome)
	}
}
