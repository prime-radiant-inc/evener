//go:build unix

package main

import (
	"fmt"
	"testing"

	"primeradiant.com/evener/appwire"
)

// restartSeededChildRef is the child ref a restart must keep readable: the
// hosted child's bare session id under the local source, never the delegate id.
func restartSeededChildRef(t *testing.T, receipt delegationStartResult) string {
	t.Helper()
	return "local:" + delegationChildSessionID(t, receipt)
}

// TestServeACPDelegationRestartReseedsIdleChild pins the restart re-seed: a
// delegated child whose generation settled before the worker stopped is still
// resident in the root's delegate journal, so the resumed root must project the
// child's descendant row. Without it the root refuses every read and
// subscription addressed to local:<childSessionID> even though the child's
// archive and lineage survived the restart.
//
// The child completes one generation and stays resident; the worker is stopped
// and resumed from the same state directory over the same harness registry. The
// assertions address the child through the real AppWire wire boundary, exactly
// as the hub and a manager do.
func TestServeACPDelegationRestartReseedsIdleChild(t *testing.T) {
	const harnessID = "child-restart-seed"
	recordDir := t.TempDir()
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-resumable-peer") +
		f.delegationChildHarness(harnessID, recordDir, "resume-capable") +
		fmt.Sprintf("\n[mcp.fixture]\nchildren = [%q]\n", harnessID))

	client, entry, closeOwner := f.boot("--acp-harness", "fixture")
	held := f.startHeldTurn(client, entry)
	stdio := requireEvenerStdio(t, f.recordedServers("session-new-mcp.json"))
	session := launchMCPHelperAfterBinding(t, stdio)
	initializeMCPHelper(t, session)

	child := startDelegation(t, session, 10, map[string]any{
		"harness":    harnessID,
		"name":       "restart-seed",
		"brief":      "the generation that must survive the restart",
		"request_id": "req-restart-seed-1",
	})
	settled := waitDelegationSettled(t, session, 20, child.Run)
	if settled.Outcome != string(appwire.DelegateOutcomeCompleted) {
		t.Fatalf("generation-1 outcome = %q/%q, want a completed run before the restart", settled.Outcome, settled.Reason)
	}
	childRef := restartSeededChildRef(t, child)
	if child.ThreadRef != childRef {
		t.Fatalf("start receipt thread ref = %q, want the child ref %q", child.ThreadRef, childRef)
	}

	f.cancelHeldTurn(client, entry, held.Turn)
	session.close()
	closeOwner()

	resumed, resumedEntry, closeResumed := f.boot("--resume", entry.SessionID)
	defer closeResumed()

	t.Run("thread read of the child ref", func(t *testing.T) {
		read, err := resumed.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: childRef})
		if err != nil {
			t.Fatalf("thread/read of %q on the resumed root: %v", childRef, err)
		}
		if read.Thread.ID != delegationChildSessionID(t, child) {
			t.Fatalf("thread/read of %q after restart answered thread %q, want the child's descendant row",
				childRef, read.Thread.ID)
		}
		evener := read.Thread.Evener
		if evener.Ref != childRef {
			t.Fatalf("child row ref = %q, want %q", evener.Ref, childRef)
		}
		if evener.Kind != "subagent" {
			t.Fatalf("child row kind = %q, want %q", evener.Kind, "subagent")
		}
		if evener.ParentRef != resumedEntry.WorkspaceRef {
			t.Fatalf("child row parent = %q, want the resumed root %q", evener.ParentRef, resumedEntry.WorkspaceRef)
		}
	})

	t.Run("history subscription to the child ref", func(t *testing.T) {
		read, err := resumed.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: childRef, Subscribe: true})
		if err != nil {
			t.Fatalf("subscribe %q on the resumed root: %v", childRef, err)
		}
		if read.Thread.ID != delegationChildSessionID(t, child) {
			t.Fatalf("subscribing read of %q after restart answered thread %q, want the child's descendant row",
				childRef, read.Thread.ID)
		}
	})
}
