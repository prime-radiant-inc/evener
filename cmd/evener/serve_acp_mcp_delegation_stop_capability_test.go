//go:build unix

package main

import (
	"fmt"
	"os"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/testwait"
)

// rootCapabilities reads the root's advertised capabilities through the wire
// thread read, the same projection the hub and the web read.
func rootCapabilities(t *testing.T, client *appwire.Client, ref string) appwire.ThreadCapabilities {
	t.Helper()
	read, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: ref})
	if err != nil {
		t.Fatalf("thread/read of %q: %v", ref, err)
	}
	return read.Thread.Evener.Capabilities
}

// rootStopSubagentCapability reads the root's advertised subagent-stop bit.
func rootStopSubagentCapability(t *testing.T, client *appwire.Client, ref string) bool {
	t.Helper()
	return rootCapabilities(t, client, ref).StopSubagent
}

// killHarnessProcess ends the fixture wire peer abruptly: the unexpected
// parent harness exit whose still-bound delegate controller the root keeps.
func killHarnessProcess(t *testing.T, wd string) {
	t.Helper()
	pid := readProcessIDFile(t, wd, "peer-pid")
	proc, err := os.FindProcess(pid)
	if err != nil {
		t.Fatalf("find the harness process %d: %v", pid, err)
	}
	if err := proc.Kill(); err != nil {
		t.Fatalf("kill the harness process %d: %v", pid, err)
	}
}

// TestServeACPDelegationStopCapabilityTracksAController pins that the subagent
// stop is advertised exactly when this worker bound a stop handler: a live
// delegation root can stop a delegated child and keeps that stop after its
// harness exits, while a history-only resumed root has no harness session and
// installs no handler, so it must not offer a control whose route can only
// answer unknown-delegate.
func TestServeACPDelegationStopCapabilityTracksAController(t *testing.T) {
	t.Run("live delegation root advertises the subagent stop", func(t *testing.T) {
		f := newACPMCPFixture(t)
		f.writeHarnesses(f.wireHarness("acp-wire-peer") + "\n[mcp.fixture]\nchildren = [\"child-alpha\"]\n")
		client, entry, closeOwner := f.boot("--acp-harness", "fixture")
		defer closeOwner()

		if !rootStopSubagentCapability(t, client, entry.WorkspaceRef) {
			t.Fatalf("live delegation root advertises StopSubagent=false, want the bound controller's stop")
		}
	})

	t.Run("harness exit keeps the subagent stop and cancels the child", func(t *testing.T) {
		const harnessID = "child-harness-exit"
		recordDir := t.TempDir()
		f := newACPMCPFixture(t)
		f.writeHarnesses(f.wireHarness("acp-wire-peer") +
			f.delegationChildHarness(harnessID, recordDir, "block") +
			fmt.Sprintf("\n[mcp.fixture]\nchildren = [%q]\n", harnessID))
		client, entry, closeOwner := f.boot("--acp-harness", "fixture")
		defer closeOwner()
		// Read the input controls while the root is idle: Send is withheld
		// by the held turn itself, so only the idle read is differential
		// against the post-exit check below.
		liveCaps := rootCapabilities(t, client, entry.WorkspaceRef)
		if !liveCaps.StopSubagent || !liveCaps.Send || !liveCaps.Interrupt {
			t.Fatalf("live delegation root capabilities %+v do not offer the stop and input controls", liveCaps)
		}
		// The held parent turn admits the child. Killing the harness leaves
		// the turn's outcome unconfirmed, but the child keeps running for the
		// still-bound controller.
		f.startHeldTurn(client, entry)

		stdio := requireEvenerStdio(t, f.recordedServers("session-new-mcp.json"))
		session := launchMCPHelperAfterBinding(t, stdio)
		defer session.close()
		initializeMCPHelper(t, session)
		child := startDelegation(t, session, 10, map[string]any{
			"harness": harnessID, "name": "harness-exit",
			"brief": "stay inside the run", "request_id": "req-harness-exit-start",
		})
		waitDelegationChildRecord(t, recordDir, "prompt-seen.json")

		killHarnessProcess(t, f.wd)
		// The worker observes the exit asynchronously; wait for the failure
		// before reading the capabilities projected beside it.
		var read appwire.ThreadReadResponse
		testwait.Until(t, "the parent harness exit to be reported", func() bool {
			page, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: entry.WorkspaceRef})
			if err != nil || page.Thread.Evener.Failure == nil {
				return false
			}
			read = page
			return true
		})
		caps := read.Thread.Evener.Capabilities
		// The failed harness can accept no further input, but its delegate
		// controller stayed bound and can still cancel the child.
		if !caps.StopSubagent {
			t.Fatalf("harness-failed delegation root advertises StopSubagent=false, want the still-bound controller's stop")
		}
		if caps.Send || caps.Interrupt {
			t.Fatalf("harness-failed delegation root advertises input controls: %+v", caps)
		}

		// The advertised stop is the route the failed root still serves: the
		// child's vendor process receives the cancel and its run settles
		// cancelled under the parent interrupt.
		var stopResp appwire.DelegateStopResponse
		if err := client.Request(f.ctx, appwire.MethodEvenerDelegateStop, appwire.DelegateStopParams{
			Ref:        entry.WorkspaceRef,
			DelegateID: child.ChildID,
		}, &stopResp); err != nil {
			t.Fatalf("evener/delegate/stop after the parent harness exit: %v", err)
		}
		if stopResp.Outcome != appwire.DelegateStopStopping {
			t.Fatalf("evener/delegate/stop after the parent harness exit = %+v, want outcome %q", stopResp, appwire.DelegateStopStopping)
		}
		waitDelegationChildRecord(t, recordDir, "cancel-seen.json")
		settled := waitDelegationSettled(t, session, 30, child.Run)
		if settled.Outcome != "cancelled" || settled.Reason != "parent_interrupt" {
			t.Fatalf("stopped run after the parent harness exit = %q/%q, want cancelled/parent_interrupt", settled.Outcome, settled.Reason)
		}
	})

	// A history-only resume serves the saved state without a harness session.
	// The stop verbs are real only for a handler this worker installed after
	// establishing that session, so the persisted delegation opt-in alone must
	// not advertise them.
	historyOnly := []struct {
		name          string
		resumeHarness string
	}{
		{name: "missing profile leaves the stop handler unbound"},
		{
			name:          "registered harness that refuses resume leaves the stop handler unbound",
			resumeHarness: "acp-wire-peer",
		},
	}
	for _, tc := range historyOnly {
		t.Run(tc.name, func(t *testing.T) {
			f := newACPMCPFixture(t)
			f.writeHarnesses(f.wireHarness("acp-wire-resumable-peer") + "\n[mcp.fixture]\nchildren = [\"child-alpha\"]\n")
			client, entry, closeOwner := f.boot("--acp-harness", "fixture")
			f.completeTurn(client, entry, "resume-delegation-optin")
			// The post-turn settle rewrites the session meta; let it land before the
			// restart so the persisted delegation opt-in is the one the resume reads.
			testwait.Until(t, "the worker's post-turn session meta settle", func() bool {
				meta, err := schema.LoadSessionMeta(f.state, entry.SessionID)
				return err == nil && meta.TurnCount >= 1 && len(meta.MCPChildrenEnabled) > 0
			})
			closeOwner()

			resumeHarnesses := ""
			if tc.resumeHarness != "" {
				resumeHarnesses = f.wireHarness(tc.resumeHarness) + "\n[mcp.fixture]\nchildren = [\"child-alpha\"]\n"
			}
			f.writeHarnesses(resumeHarnesses)
			resumed, resumedEntry, closeResumed := f.boot("--resume", entry.SessionID)
			defer closeResumed()
			var read appwire.ThreadReadResponse
			testwait.Until(t, "the history-only resume failure to be reported", func() bool {
				page, err := resumed.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: resumedEntry.WorkspaceRef})
				if err != nil || page.Thread.Evener.Failure == nil {
					return false
				}
				read = page
				return true
			})
			caps := read.Thread.Evener.Capabilities
			if caps.StopSubagent {
				t.Fatalf("history-only resumed root capabilities %+v advertise StopSubagent without a bound stop handler", caps)
			}
			if caps.Send || caps.Interrupt {
				t.Fatalf("history-only resumed root capabilities %+v advertise input controls", caps)
			}
		})
	}
}

// TestServeACPDelegationPermanentStopSurvivesHistoryOnlyResume pins the split
// between the two stop verbs on a root that could not restore its harness: a
// live run cannot be interrupted, so the single-run stop is withheld, but the
// permanent owned-delegate stop still closes a saved child's resumability.
func TestServeACPDelegationPermanentStopSurvivesHistoryOnlyResume(t *testing.T) {
	const harnessID = "child-permanent-stop"
	recordDir := t.TempDir()
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-resumable-peer") +
		f.delegationChildHarness(harnessID, recordDir, "resume-capable") +
		fmt.Sprintf("\n[mcp.fixture]\nchildren = [%q]\n", harnessID))
	client, entry, closeOwner := f.boot("--acp-harness", "fixture")

	held := f.startHeldTurn(client, entry)
	stdio := requireEvenerStdio(t, f.recordedServers("session-new-mcp.json"))
	session := launchMCPHelperAfterBinding(t, stdio)
	defer session.close()
	initializeMCPHelper(t, session)
	child := startDelegation(t, session, 10, map[string]any{
		"harness": harnessID, "name": "permanent-stop",
		"brief": "the saved child", "request_id": "req-permanent-stop-1",
	})
	settled := waitDelegationSettled(t, session, 20, child.Run)
	if settled.Outcome != string(appwire.DelegateOutcomeCompleted) || !settled.Resumable {
		t.Fatalf("saved child report = %+v, want a completed resumable child", settled)
	}
	// End the held turn without touching the settled child, then let one
	// ordinary turn settle the session meta the resume reads for its
	// delegation opt-in.
	f.cancelHeldTurn(client, entry, held.Turn)
	f.completeTurn(client, entry, "resume-delegation-optin")
	testwait.Until(t, "the worker's post-turn session meta settle", func() bool {
		meta, err := schema.LoadSessionMeta(f.state, entry.SessionID)
		return err == nil && meta.TurnCount >= 1 && len(meta.MCPChildrenEnabled) > 0
	})
	closeOwner()

	// The registered harness refuses session/resume, so the resumed root is
	// history only: the reconciled controller serves the saved child without a
	// harness session of this worker's own.
	f.writeHarnesses(f.wireHarness("acp-wire-peer") + "\n[mcp.fixture]\nchildren = [\"child-alpha\"]\n")
	resumed, resumedEntry, closeResumed := f.boot("--resume", entry.SessionID)
	defer closeResumed()
	var read appwire.ThreadReadResponse
	testwait.Until(t, "the history-only resume failure to be reported", func() bool {
		page, err := resumed.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: resumedEntry.WorkspaceRef})
		if err != nil || page.Thread.Evener.Failure == nil {
			return false
		}
		read = page
		return true
	})
	caps := read.Thread.Evener.Capabilities
	if caps.StopSubagent {
		t.Fatalf("history-only resumed root capabilities %+v advertise StopSubagent without a harness session", caps)
	}
	if caps.Send || caps.Interrupt {
		t.Fatalf("history-only resumed root capabilities %+v advertise input controls", caps)
	}

	// The permanent stop is not a live-run control: it still closes the saved
	// child's resumability so the parent's saved tree can settle.
	response, err := delegationJobsStop(t, f, resumed, resumedEntry.WorkspaceRef, child.ChildID, 5000)
	if err != nil {
		t.Fatalf("owned-delegate stop on a history-only root: %v", err)
	}
	if response.Job == nil || response.Job.JobID != child.ChildID {
		t.Fatalf("history-only stop receipt = %+v, want the requested child %q", response.Job, child.ChildID)
	}
	if response.Job.Status != "closed" || response.Job.Outcome != "stopped" {
		t.Fatalf("history-only stop receipt = %+v, want closed/stopped", response.Job)
	}

	events := readDelegationJournal(t, schema.SessionDelegateJournalPath(f.state, entry.SessionID))
	closed := journalEventsOfKind(events, child.ChildID, "delegate_resumability_closed")
	if len(closed) != 1 {
		t.Fatalf("history-only close journaled %d resumability closures, want exactly 1: %v", len(closed), closed)
	}
	if got := journalString(t, journalObject(t, closed[0], "resumability_closed"), "reason"); got != "stopped_by_parent" {
		t.Fatalf("history-only close reason = %q, want %q", got, "stopped_by_parent")
	}
	finished := journalEventsOfKind(events, child.ChildID, "delegate_run_finished")
	if len(finished) != 1 {
		t.Fatalf("history-only close journaled %d run_finished events, want the saved run only: %v", len(finished), finished)
	}
	outcome := journalObject(t, journalObject(t, finished[0], "run_finished"), "outcome")
	if got := journalString(t, outcome, "status"); got != string(appwire.DelegateOutcomeCompleted) {
		t.Fatalf("saved run status = %q, want %q", got, string(appwire.DelegateOutcomeCompleted))
	}
}
