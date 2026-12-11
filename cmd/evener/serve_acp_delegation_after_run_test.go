//go:build unix

package main

import (
	"fmt"
	"testing"

	"primeradiant.com/evener/agent/schema"
)

// assertNoDelegationRunGeneration fails when the journal holds a run start for
// one child's generation, so a refused delegate_send is proven to admit nothing.
func assertNoDelegationRunGeneration(t *testing.T, stateDir, sessionID, childID string, generation uint64) {
	t.Helper()
	events := readDelegationJournal(t, schema.SessionDelegateJournalPath(stateDir, sessionID))
	for _, event := range journalEventsOfKind(events, childID, "delegate_run_started") {
		if delegationEventGeneration(t, event, "run_started") == generation {
			t.Fatalf("the refused send journaled a generation-%d run start for %s: %v", generation, childID, event)
		}
	}
}

// TestServeACPDelegationSendEnforcesAfterRun pins the follow-up's run fence: a
// send must name the child's latest settled run. A missing field, a running
// generation and an older receipt each refuse typed and admit no generation.
func TestServeACPDelegationSendEnforcesAfterRun(t *testing.T) {
	const (
		settledHarness = "child-after-run-settled"
		runningHarness = "child-after-run-running"
	)
	settledDir, runningDir := t.TempDir(), t.TempDir()
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-peer") +
		f.delegationChildHarness(settledHarness, settledDir, "echo-brief") +
		f.delegationChildHarness(runningHarness, runningDir, "block") +
		fmt.Sprintf("\n[mcp.fixture]\nchildren = [%q, %q]\n", settledHarness, runningHarness))
	client, entry, closeOwner := f.boot("--acp-harness", "fixture")
	defer closeOwner()
	held := f.startHeldTurn(client, entry)
	defer f.cancelHeldTurn(client, entry, held.Turn)

	stdio := requireEvenerStdio(t, f.recordedServers("session-new-mcp.json"))
	session := launchMCPHelperAfterBinding(t, stdio)
	defer session.close()
	initializeMCPHelper(t, session)

	missing := startDelegation(t, session, 10, map[string]any{
		"harness": settledHarness, "name": "missing-after-run",
		"brief": "settle before the fence", "request_id": "req-after-run-settled-1",
	})
	waitDelegationSettled(t, session, 20, missing.Run)
	older := startDelegation(t, session, 21, map[string]any{
		"harness": settledHarness, "name": "older-after-run",
		"brief": "settle before the fence", "request_id": "req-after-run-settled-2",
	})
	waitDelegationSettled(t, session, 22, older.Run)
	running := startDelegation(t, session, 23, map[string]any{
		"harness": runningHarness, "name": "running-after-run",
		"brief": "stay inside the run", "request_id": "req-after-run-running",
	})
	waitDelegationChildRecord(t, runningDir, "prompt-seen.json")

	t.Run("missing after_run", func(t *testing.T) {
		code := delegationToolErrorCode(t, session, 30, "delegate_send", map[string]any{
			"child_id":   missing.ChildID,
			"brief":      "follow-up without a fence",
			"request_id": "req-after-run-missing",
		})
		if code != "invalid_arguments" {
			t.Fatalf("missing after_run refusal code = %q, want %q", code, "invalid_arguments")
		}
		assertNoDelegationRunGeneration(t, f.state, entry.SessionID, missing.ChildID, 2)
	})

	t.Run("after_run names the running generation", func(t *testing.T) {
		code := delegationToolErrorCode(t, session, 31, "delegate_send", map[string]any{
			"child_id":   running.ChildID,
			"after_run":  running.Run,
			"brief":      "follow-up on an unsettled run",
			"request_id": "req-after-run-running-send",
		})
		if code != "after_run_not_settled" {
			t.Fatalf("running after_run refusal code = %q, want %q", code, "after_run_not_settled")
		}
		assertNoDelegationRunGeneration(t, f.state, entry.SessionID, running.ChildID, 2)
	})

	t.Run("after_run names an older generation", func(t *testing.T) {
		code := delegationToolErrorCode(t, session, 32, "delegate_send", map[string]any{
			"child_id":   older.ChildID,
			"after_run":  older.ChildID + ":0",
			"brief":      "follow-up on a stale receipt",
			"request_id": "req-after-run-stale",
		})
		if code != "after_run_stale" {
			t.Fatalf("older after_run refusal code = %q, want %q", code, "after_run_stale")
		}
		assertNoDelegationRunGeneration(t, f.state, entry.SessionID, older.ChildID, 2)
	})
}
