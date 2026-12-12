//go:build unix

package main

import (
	"encoding/json"
	"fmt"
	"slices"
	"syscall"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

// delegationQualificationHarness is one loopback child row in the lifecycle
// suite: a manual harness id behind the self-exec wire peer. The id is ordinary
// data here; the tool allowlist is what admits it.
//
// The root side of every row is the fixture harness, so the ids below name
// child harnesses. Root-side Pi suppression does not reach them: it denies the
// delegation surface to a root whose own profile id is "pi", while an installed
// Pi stays a legal delegated child. The pi row proves that boundary.
var delegationQualificationHarnesses = []string{"opencode", "pi", "claude", "codex"}

// delegationStopStatus asks delegate_stop for its structured status and fails
// on a tool error. A settled-latest run answers already_settled; a queued
// close answers a phase.
func delegationStopStatus(t *testing.T, session *mcpSession, id int, arguments map[string]any) string {
	t.Helper()
	raw := delegationToolCall(t, session, id, "delegate_stop", arguments)
	var result struct {
		StructuredContent struct {
			ChildID string `json:"child_id"`
			Status  string `json:"status"`
		} `json:"structuredContent"` //nolint:tagliatelle // the MCP tool result wire field is camelCase
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatalf("delegate_stop result does not decode: %v (raw %s)", err, raw)
	}
	return result.StructuredContent.Status
}

// delegationPeerPID reads the process the child peer recorded at its start.
func delegationPeerPID(t *testing.T, recordDir string) int {
	t.Helper()
	var pid int
	if err := json.Unmarshal(waitDelegationChildRecord(t, recordDir, "peer-pid"), &pid); err != nil {
		t.Fatalf("decode the child peer pid: %v", err)
	}
	return pid
}

// TestServeACPDelegationLoopbackHarnessLifecycle qualifies the delegated child
// lifecycle once per loopback harness row, over the real wire boundary: the
// child is a real subprocess started by delegate_start, its first generation
// settles with the brief it echoed, a follow-up runs in the same resident
// process, delegate_stop cancels its running generation, and a worker restart
// leaves the child's report readable while the stop verbs still reach it.
func TestServeACPDelegationLoopbackHarnessLifecycle(t *testing.T) {
	for _, harnessID := range delegationQualificationHarnesses {
		t.Run(harnessID, func(t *testing.T) {
			recordDir := t.TempDir()
			f := newACPMCPFixture(t)
			f.writeHarnesses(f.wireHarness("acp-wire-resumable-peer") +
				f.delegationChildHarness(harnessID, recordDir, "settle-then-block") +
				fmt.Sprintf("\n[mcp.fixture]\nchildren = [%q]\n", harnessID))

			proc := startDelegationServe(t, f)
			client, entry := dialDelegationServe(f.ctx, t, proc)
			_ = f.startHeldTurn(client, entry)

			stdio := requireEvenerStdio(t, f.recordedServers("session-new-mcp.json"))
			session := launchMCPHelperAfterBinding(t, stdio)
			initializeMCPHelper(t, session)

			// Launch: the child is a real process, admitted and journaled
			// before it spoke ACP.
			child := startDelegation(t, session, 10, map[string]any{
				"harness": harnessID, "name": harnessID + "-child",
				"brief": "first-generation-brief", "request_id": "req-" + harnessID + "-1",
			})
			first := waitDelegationSettled(t, session, 20, child.Run)
			if first.Outcome != string(appwire.DelegateOutcomeCompleted) {
				t.Fatalf("%s child outcome = %q/%q, want %q", harnessID, first.Outcome, first.Reason, appwire.DelegateOutcomeCompleted)
			}
			if first.Text != "first-generation-brief" {
				t.Fatalf("%s child report = %q, want the brief it echoed", harnessID, first.Text)
			}
			if !first.Resumable || first.Phase == string(appwire.DelegatePhaseClosed) {
				t.Fatalf("%s settled child reports phase %q resumable %v, want a resident child",
					harnessID, first.Phase, first.Resumable)
			}
			firstPID := delegationPeerPID(t, recordDir)

			// Follow-up: the same resident process serves the second
			// generation, which stays inside its run.
			followBrief := "second-generation-brief"
			follow := sendDelegation(t, session, 30, map[string]any{
				"child_id": child.ChildID, "after_run": child.Run,
				"brief": followBrief, "request_id": "req-" + harnessID + "-2",
			})
			var followRecord struct {
				Seen  bool   `json:"seen"`
				Brief string `json:"brief"`
			}
			if err := json.Unmarshal(waitDelegationChildRecord(t, recordDir, "followup-prompt-seen.json"), &followRecord); err != nil {
				t.Fatalf("%s decode the follow-up record: %v", harnessID, err)
			}
			if !followRecord.Seen || followRecord.Brief != followBrief {
				t.Fatalf("%s follow-up prompt record = %+v, want the brief %q", harnessID, followRecord, followBrief)
			}
			if got := delegationPeerPID(t, recordDir); got != firstPID {
				t.Fatalf("%s follow-up ran in child pid %d, want the resident pid %d", harnessID, got, firstPID)
			}

			// Stop: delegate_stop cancels the running generation. It is the
			// child's last, so the settlement closes its resumability and
			// retires the process in the same stop.
			delegationToolCall(t, session, 40, "delegate_stop", map[string]any{
				"child_id": follow.ChildID, "after_run": follow.Run,
				"request_id": "req-" + harnessID + "-3",
			})
			waitDelegationChildRecord(t, recordDir, "cancel-seen.json")
			stopped := waitDelegationSettled(t, session, 50, follow.Run)
			if stopped.Outcome != "cancelled" || stopped.Reason != "parent_interrupt" {
				t.Fatalf("%s stopped run = %q/%q, want cancelled/parent_interrupt", harnessID, stopped.Outcome, stopped.Reason)
			}
			if stopped.Resumable || stopped.Phase != string(appwire.DelegatePhaseClosed) {
				t.Fatalf("%s spent child reports phase %q resumable %v after its last run stopped, want a closed child",
					harnessID, stopped.Phase, stopped.Resumable)
			}

			// Restart: a bare SIGTERM retires the resident processes without
			// closing a child's resumability, so the stop's closure stays the
			// only one in the journal.
			if err := proc.cmd.Process.Signal(syscall.SIGTERM); err != nil {
				t.Fatalf("%s signal the serve process: %v", harnessID, err)
			}
			if err := proc.wait(t, 15*time.Second); err != nil {
				t.Fatalf("%s serve exit after SIGTERM: %v\n%s", harnessID, err, proc.out.String())
			}
			session.close()
			client.Close()
			waitDelegationPeerExit(t, recordDir)

			events := readDelegationJournal(t, schema.SessionDelegateJournalPath(f.state, entry.SessionID))
			closed := journalEventsOfKind(events, child.ChildID, "delegate_resumability_closed")
			if len(closed) != 1 {
				t.Fatalf("%s journal holds %d resumability closures, want the single stop closure", harnessID, len(closed))
			}
			if got := journalString(t, journalObject(t, closed[0], "resumability_closed"), "reason"); got != "followup_limit" {
				t.Fatalf("%s stop closure reason = %q, want %q", harnessID, got, "followup_limit")
			}

			resumedProc := startDelegationServe(t, f, "--resume", entry.SessionID)
			client, entry = dialDelegationServe(f.ctx, t, resumedProc)
			defer client.Close()
			_ = f.startHeldTurnAs(client, entry, "mcp-hold-restart-"+harnessID)
			stdio = requireEvenerStdio(t, f.recordedServers("session-resume-mcp.json"))
			session = launchMCPHelperAfterBinding(t, stdio)
			defer session.close()
			initializeMCPHelper(t, session)

			// Recovery: the resumed root projects the child again, so its
			// settled reports stay readable.
			manifest := readDelegationManifest(t, session, 60)
			if !slices.ContainsFunc(manifest.Children, func(row delegationManifestRow) bool {
				return row.ChildID == child.ChildID
			}) {
				t.Fatalf("%s manifest = %+v, want the child %q after the restart", harnessID, manifest.Children, child.ChildID)
			}
			replayed := readDelegationRun(t, session, 61, child.Run, "")
			if replayed.Outcome != string(appwire.DelegateOutcomeCompleted) || replayed.Text != first.Text {
				t.Fatalf("%s generation-1 report after restart = %+v, want outcome %q text %q",
					harnessID, replayed, first.Outcome, first.Text)
			}

			// Both stop verbs still reach a recovered child: the single-run
			// verb sees its latest run settled, and the owned-delegate stop
			// reports the closed child a previous stop already retired.
			if status := delegationStopStatus(t, session, 62, map[string]any{
				"child_id": child.ChildID, "after_run": follow.Run,
				"request_id": "req-" + harnessID + "-4",
			}); status != "already_settled" {
				t.Fatalf("%s recovered delegate_stop status = %q, want %q", harnessID, status, "already_settled")
			}
			response, err := delegationJobsStop(t, f, client, entry.WorkspaceRef, child.ChildID, 5000)
			if err != nil {
				t.Fatalf("%s recovered owned-delegate stop: %v", harnessID, err)
			}
			if response.Job == nil || response.Job.Status != "closed" || response.Job.Outcome != "already_closed" {
				t.Fatalf("%s recovered stop receipt = %+v, want closed/already_closed", harnessID, response.Job)
			}
			requireDelegationChildClosed(t, f, child, recordDir)
		})
	}
}

// TestServeACPDelegationSupportsResumeBranches qualifies both halves of the
// per-child resume fact with the deterministic wire peer: a child that
// advertised session resume survives a bare SIGTERM restart and takes a
// follow-up through a re-established vendor session, while a child that ended
// without offering resume settles cleanly and refuses the follow-up typed.
func TestServeACPDelegationSupportsResumeBranches(t *testing.T) {
	t.Run("resumable child takes a follow-up after a restart", func(t *testing.T) {
		const harnessID = "child-branch-resumable"
		recordDir := t.TempDir()
		f := newACPMCPFixture(t)
		f.writeHarnesses(f.wireHarness("acp-wire-resumable-peer") +
			f.delegationChildHarness(harnessID, recordDir, "resume-retired") +
			fmt.Sprintf("\n[mcp.fixture]\nchildren = [%q]\n", harnessID))

		proc := startDelegationServe(t, f)
		client, entry := dialDelegationServe(f.ctx, t, proc)
		_ = f.startHeldTurn(client, entry)
		stdio := requireEvenerStdio(t, f.recordedServers("session-new-mcp.json"))
		session := launchMCPHelperAfterBinding(t, stdio)
		initializeMCPHelper(t, session)

		child := startDelegation(t, session, 10, map[string]any{
			"harness": harnessID, "name": "branch-resumable",
			"brief": "survive the signal", "request_id": "req-branch-resumable-1",
		})
		first := waitDelegationSettled(t, session, 20, child.Run)
		if first.Outcome != string(appwire.DelegateOutcomeCompleted) || !first.Resumable {
			t.Fatalf("generation-1 report = %+v, want a completed resumable child", first)
		}

		if err := proc.cmd.Process.Signal(syscall.SIGTERM); err != nil {
			t.Fatalf("signal the serve process: %v", err)
		}
		if err := proc.wait(t, 15*time.Second); err != nil {
			t.Fatalf("serve exit after SIGTERM: %v\n%s", err, proc.out.String())
		}
		session.close()
		client.Close()
		waitDelegationPeerExit(t, recordDir)

		resumedProc := startDelegationServe(t, f, "--resume", entry.SessionID)
		client, entry = dialDelegationServe(f.ctx, t, resumedProc)
		defer client.Close()
		_ = f.startHeldTurnAs(client, entry, "mcp-hold-branch-resumable")
		stdio = requireEvenerStdio(t, f.recordedServers("session-resume-mcp.json"))
		session = launchMCPHelperAfterBinding(t, stdio)
		defer session.close()
		initializeMCPHelper(t, session)

		follow := sendDelegation(t, session, 30, map[string]any{
			"child_id": child.ChildID, "after_run": child.Run,
			"brief": "after the signal", "request_id": "req-branch-resumable-2",
		})
		if follow.Run == child.Run {
			t.Fatalf("follow-up reused the settled run %q", follow.Run)
		}
		settled := waitDelegationSettled(t, session, 40, follow.Run)
		if settled.Outcome != string(appwire.DelegateOutcomeCompleted) || settled.Text != "after the signal" {
			t.Fatalf("post-restart generation = %+v, want a completed run carrying its brief", settled)
		}
		waitDelegationChildRecord(t, recordDir, "session-resume.json")
	})

	t.Run("non-resumable child refuses the follow-up and settles cleanly", func(t *testing.T) {
		const harnessID = "child-branch-non-resumable"
		f := newACPMCPFixture(t)
		f.writeHarnesses(f.wireHarness("acp-wire-peer") +
			f.delegationChildHarness(harnessID, t.TempDir(), "abrupt-exit") +
			fmt.Sprintf("\n[mcp.fixture]\nchildren = [%q]\n", harnessID))
		client, entry, closeOwner := f.boot("--acp-harness", "fixture")
		defer closeOwner()
		held := f.startHeldTurn(client, entry)
		defer f.cancelHeldTurn(client, entry, held.Turn)

		stdio := requireEvenerStdio(t, f.recordedServers("session-new-mcp.json"))
		session := launchMCPHelperAfterBinding(t, stdio)
		defer session.close()
		initializeMCPHelper(t, session)

		child := startDelegation(t, session, 10, map[string]any{
			"harness": harnessID, "name": "branch-non-resumable",
			"brief": "end without a vendor session", "request_id": "req-branch-non-resumable-1",
		})
		settled := waitDelegationSettled(t, session, 20, child.Run)
		if settled.Outcome != string(appwire.DelegateOutcomeFailed) {
			t.Fatalf("abrupt-exit outcome = %q/%q, want %q", settled.Outcome, settled.Reason, appwire.DelegateOutcomeFailed)
		}
		if code := delegationToolErrorCode(t, session, 30, "delegate_send", map[string]any{
			"child_id":   child.ChildID,
			"after_run":  child.Run,
			"brief":      "follow-up to a dead child",
			"request_id": "req-branch-non-resumable-2",
		}); code != "not_resumable" {
			t.Fatalf("non-resumable follow-up refusal code = %q, want %q", code, "not_resumable")
		}
		assertNoDelegationRunGeneration(t, f.state, entry.SessionID, child.ChildID, 2)

		events := readDelegationJournal(t, schema.SessionDelegateJournalPath(f.state, entry.SessionID))
		if closed := journalEventsOfKind(events, child.ChildID, "delegate_resumability_closed"); len(closed) != 1 {
			t.Fatalf("the non-resumable child journaled %d resumability closures, want exactly 1", len(closed))
		}
	})
}
