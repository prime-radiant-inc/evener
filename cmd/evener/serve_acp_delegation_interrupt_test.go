//go:build unix

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

// waitDelegationCancelledPeer bounds how long a test waits for a child peer to
// record the session/cancel its parent's interrupt must deliver.
func waitDelegationCancelledPeer(t *testing.T, recordDir string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(recordDir, "cancel-seen.json")); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("child peer %s never recorded its cancel after the parent turn interrupt", recordDir)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestServeACPDelegationInterruptCancelsTurnChildren pins the parent interrupt:
// interrupting a turn cancels every child admitted under that turn, settles
// each run cancelled/parent_interrupt, and leaves the surface able to admit a
// child on the next turn.
func TestServeACPDelegationInterruptCancelsTurnChildren(t *testing.T) {
	const (
		alphaHarness = "child-interrupt-alpha"
		betaHarness  = "child-interrupt-beta"
		gammaHarness = "child-interrupt-gamma"
	)
	alphaDir, betaDir, gammaDir := t.TempDir(), t.TempDir(), t.TempDir()
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-peer") +
		f.delegationChildHarness(alphaHarness, alphaDir, "block") +
		f.delegationChildHarness(betaHarness, betaDir, "block") +
		f.delegationChildHarness(gammaHarness, gammaDir, "block") +
		fmt.Sprintf("\n[mcp.fixture]\nchildren = [%q, %q, %q]\n", alphaHarness, betaHarness, gammaHarness))
	client, entry, closeOwner := f.boot("--acp-harness", "fixture")
	defer closeOwner()
	_ = f.startHeldTurn(client, entry)

	stdio := requireEvenerStdio(t, f.recordedServers("session-new-mcp.json"))
	session := launchMCPHelperAfterBinding(t, stdio)
	defer session.close()
	initializeMCPHelper(t, session)

	alpha := startDelegation(t, session, 10, map[string]any{
		"harness": alphaHarness, "name": "alpha",
		"brief": "hold under the first turn", "request_id": "req-interrupt-1",
	})
	beta := startDelegation(t, session, 20, map[string]any{
		"harness": betaHarness, "name": "beta",
		"brief": "hold under the first turn", "request_id": "req-interrupt-2",
	})
	waitDelegationChildRecord(t, alphaDir, "prompt-seen.json")
	waitDelegationChildRecord(t, betaDir, "prompt-seen.json")

	var interrupted appwire.TurnInterruptResponse
	if err := client.Request(f.ctx, appwire.MethodTurnInterrupt, appwire.TurnInterruptParams{
		Ref:                entry.WorkspaceRef,
		ExpectedInstanceID: entry.SessionID,
		ClientMutationID:   "interrupt-turns-children",
	}, &interrupted); err != nil {
		t.Fatalf("interrupt the held turn: %v", err)
	}

	waitDelegationCancelledPeer(t, alphaDir)
	waitDelegationCancelledPeer(t, betaDir)

	for _, child := range []struct {
		receipt delegationStartResult
		label   string
	}{{alpha, "alpha"}, {beta, "beta"}} {
		settled := waitDelegationSettled(t, session, 30, child.receipt.Run)
		if settled.Outcome != "cancelled" || settled.Reason != "parent_interrupt" {
			t.Fatalf("%s interrupted run = %q/%q, want cancelled/parent_interrupt", child.label, settled.Outcome, settled.Reason)
		}
		events := readDelegationJournal(t, schema.SessionDelegateJournalPath(f.state, entry.SessionID))
		finished := journalEventsOfKind(events, child.receipt.ChildID, "delegate_run_finished")
		if len(finished) != 1 {
			t.Fatalf("%s has %d run_finished events after the interrupt, want 1", child.label, len(finished))
		}
		outcome := journalObject(t, journalObject(t, finished[0], "run_finished"), "outcome")
		if got := journalString(t, outcome, "status"); got != "cancelled" {
			t.Fatalf("%s interrupted outcome status = %q, want %q", child.label, got, "cancelled")
		}
		if got := journalString(t, outcome, "reason"); got != "parent_interrupt" {
			t.Fatalf("%s interrupted outcome reason = %q, want %q", child.label, got, "parent_interrupt")
		}
	}

	// The interrupt must not wedge the surface: the next held turn admits a
	// fresh child through the same delegate_start mutator.
	next := f.startHeldTurnAs(client, entry, "mcp-hold-after-interrupt")
	defer f.cancelHeldTurnAs(client, entry, next.Turn, "mcp-hold-after-interrupt")
	gamma := startDelegation(t, session, 40, map[string]any{
		"harness": gammaHarness, "name": "gamma",
		"brief": "admit after the interrupt", "request_id": "req-interrupt-3",
	})
	waitDelegationChildRecord(t, gammaDir, "prompt-seen.json")
	if gamma.ChildID == alpha.ChildID || gamma.ChildID == beta.ChildID {
		t.Fatalf("post-interrupt child reused a cancelled identity %q", gamma.ChildID)
	}
}

// TestServeACPDelegationInterruptSignalsParentBeforeChildDrain pins the
// interrupt's ordering: the parent turn's cancel reaches its harness while the
// child that will not answer its own cancel is still inside its stop budget.
func TestServeACPDelegationInterruptSignalsParentBeforeChildDrain(t *testing.T) {
	const childHarness = "child-interrupt-slow-cancel"
	childDir := t.TempDir()
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-peer") +
		f.delegationChildHarness(childHarness, childDir, "slow-cancel") +
		fmt.Sprintf("\n[mcp.fixture]\nchildren = [%q]\n", childHarness))
	client, entry, closeOwner := f.boot("--acp-harness", "fixture")
	defer closeOwner()
	held := f.startHeldTurn(client, entry)

	stdio := requireEvenerStdio(t, f.recordedServers("session-new-mcp.json"))
	session := launchMCPHelperAfterBinding(t, stdio)
	defer session.close()
	initializeMCPHelper(t, session)

	child := startDelegation(t, session, 10, map[string]any{
		"harness": childHarness, "name": "slow-cancel",
		"brief": "hold the cancel until released", "request_id": "req-interrupt-parent-first",
	})
	waitDelegationChildRecord(t, childDir, "prompt-seen.json")

	interrupted := make(chan error, 1)
	go func() {
		var response appwire.TurnInterruptResponse
		interrupted <- client.Request(f.ctx, appwire.MethodTurnInterrupt, appwire.TurnInterruptParams{
			Ref:                entry.WorkspaceRef,
			ExpectedInstanceID: entry.SessionID,
			ClientMutationID:   "interrupt-parent-first",
		}, &response)
	}()
	released := false
	defer func() {
		if !released {
			_ = os.WriteFile(filepath.Join(childDir, "cancel-release"), nil, 0o600)
		}
	}()
	// The child answers its cancel only once the test releases it, so the
	// parent turn can settle here only by the interrupt signalling it first.
	settled := func() bool {
		page, err := client.ThreadRead(f.ctx, appwire.ThreadReadParams{
			Ref:          entry.WorkspaceRef,
			IncludeTurns: true,
			ItemsView:    string(appwire.TurnItemsViewFull),
		})
		if err != nil {
			return false
		}
		for _, row := range page.Thread.Turns {
			if row.ID == held.Turn.ID {
				return row.Status != appwire.TurnStatusInProgress
			}
		}
		return false
	}
	deadline := time.Now().Add(3 * time.Second)
	for !settled() {
		if time.Now().After(deadline) {
			t.Fatal("the parent turn stayed in progress while the interrupt drained its child")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := os.WriteFile(filepath.Join(childDir, "cancel-release"), nil, 0o600); err != nil {
		t.Fatalf("release the child cancel: %v", err)
	}
	released = true
	select {
	case err := <-interrupted:
		if err != nil {
			t.Fatalf("interrupt the held turn: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the interrupt never returned after the child answered its cancel")
	}
	stopped := waitDelegationSettled(t, session, 20, child.Run)
	if stopped.Outcome != "cancelled" || stopped.Reason != "parent_interrupt" {
		t.Fatalf("interrupted run = %q/%q, want cancelled/parent_interrupt", stopped.Outcome, stopped.Reason)
	}
}
