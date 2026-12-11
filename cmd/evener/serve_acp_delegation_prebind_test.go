//go:build unix

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

// requireDelegationPeerExitWithin fails unless the child peer's process dies
// within budget, so a stop that only settled the journal is distinguished from
// one that tore the in-flight spawn down.
func requireDelegationPeerExitWithin(t *testing.T, recordDir string, budget time.Duration) {
	t.Helper()
	var pid int
	if err := json.Unmarshal(waitDelegationChildRecord(t, recordDir, "peer-pid"), &pid); err != nil {
		t.Fatalf("decode the child peer pid: %v", err)
	}
	deadline := time.Now().Add(budget)
	for {
		if err := unix.Kill(pid, 0); errors.Is(err, unix.ESRCH) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the child process %d still ran %s after its pre-bind stop", pid, budget)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// requireNoDelegationChildRecord asserts the child peer never recorded one
// lifecycle file, so a stop that landed before the prompt can prove it.
func requireNoDelegationChildRecord(t *testing.T, dir, name string) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(dir, name)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("child peer recorded %s, want the file to stay absent: %v", name, err)
	}
}

// TestServeACPDelegationPrebindRunStopNeverPrompts pins the pre-bind single-run
// stop: a delegate_stop that arrives while the child is still negotiating its
// ACP session settles the run cancelled without ever sending the prompt, and
// the stopped spawn's process is torn down.
func TestServeACPDelegationPrebindRunStopNeverPrompts(t *testing.T) {
	const harnessID = "child-prebind-run-stop"
	recordDir := t.TempDir()
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-peer") +
		f.delegationChildHarness(harnessID, recordDir, "negotiate-pause") +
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
		"harness": harnessID, "name": "prebind-run-stop",
		"brief": "never reaches a prompt", "request_id": "req-prebind-run-stop-1",
	})
	waitDelegationChildRecord(t, recordDir, "initialize-seen.json")
	if status := delegationStopStatus(t, session, 20, map[string]any{
		"child_id": child.ChildID, "after_run": child.Run, "request_id": "req-prebind-run-stop-2",
	}); status != "cancel_requested" {
		t.Fatalf("pre-bind delegate_stop status = %q, want %q", status, "cancel_requested")
	}

	settled := waitDelegationSettled(t, session, 30, child.Run)
	if settled.Outcome != "cancelled" || settled.Reason != "parent_interrupt" {
		t.Fatalf("pre-bind stopped run = %q/%q, want cancelled/parent_interrupt", settled.Outcome, settled.Reason)
	}
	requireDelegationPeerExitWithin(t, recordDir, 5*time.Second)
	requireNoDelegationChildRecord(t, recordDir, "prompt-seen.json")
	waitDelegationPeerExit(t, recordDir)
}

// TestServeACPDelegationPrebindPermanentStopTearsDown pins the pre-bind close:
// an owned-delegate stop that arrives while the child is still negotiating
// fences the run stopped, tears the launched process down and never sends the
// prompt.
func TestServeACPDelegationPrebindPermanentStopTearsDown(t *testing.T) {
	const harnessID = "child-prebind-close"
	recordDir := t.TempDir()
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-peer") +
		f.delegationChildHarness(harnessID, recordDir, "negotiate-pause") +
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
		"harness": harnessID, "name": "prebind-close",
		"brief": "never reaches a prompt", "request_id": "req-prebind-close-1",
	})
	waitDelegationChildRecord(t, recordDir, "initialize-seen.json")

	response, err := delegationJobsStop(t, f, client, entry.WorkspaceRef, child.ChildID, 5000)
	if err != nil {
		t.Fatalf("pre-bind owned-delegate stop: %v", err)
	}
	if response.Job == nil || response.Job.Status != "closed" || response.Job.Outcome != "stopped" {
		t.Fatalf("pre-bind stop receipt = %+v, want closed/stopped", response.Job)
	}

	requireDelegationPeerExitWithin(t, recordDir, 5*time.Second)
	requireDelegationChildClosed(t, f, child, recordDir)
	requireNoDelegationChildRecord(t, recordDir, "prompt-seen.json")
	report := readDelegationRun(t, session, 30, child.Run, "")
	if report.Outcome != "stopped" || report.Reason != "stopped_by_parent" {
		t.Fatalf("pre-bind closed run = %+v, want stopped/stopped_by_parent", report)
	}
}

// delegationStopCallResult is one delegate_stop tool result relayed from the
// goroutine that ran it while the test observed the in-flight stop.
type delegationStopCallResult struct {
	class mcpReplyClass
	code  int
	raw   json.RawMessage
}

// TestServeACPDelegationFollowUpAfterStopWaitsForCancel pins the stop ordering:
// a delegate_stop on a prompt that is slow to answer its cancel does not settle
// the run early, and once it answers, the follow-up runs on the resident child
// instead of colliding with the prompt the stop was still cancelling.
func TestServeACPDelegationFollowUpAfterStopWaitsForCancel(t *testing.T) {
	const harnessID = "child-slow-cancel"
	recordDir := t.TempDir()
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-peer") +
		f.delegationChildHarness(harnessID, recordDir, "slow-cancel") +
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
		"harness": harnessID, "name": "slow-cancel",
		"brief": "hold until cancelled", "request_id": "req-slow-cancel-1",
	})
	waitDelegationChildRecord(t, recordDir, "prompt-seen.json")

	stopResult := make(chan delegationStopCallResult, 1)
	go func() {
		raw, class, code := session.call(20, "tools/call", map[string]any{
			"name": "delegate_stop",
			"arguments": map[string]any{
				"child_id": child.ChildID, "after_run": child.Run, "request_id": "req-slow-cancel-2",
			},
		}, 3*mcpHelperCallWait)
		stopResult <- delegationStopCallResult{class: class, code: code, raw: raw}
	}()
	waitDelegationChildRecord(t, recordDir, "cancel-seen.json")
	select {
	case result := <-stopResult:
		t.Fatalf("delegate_stop returned before the child answered its cancel: %+v", result)
	default:
	}
	journalPath := schema.SessionDelegateJournalPath(f.state, entry.SessionID)
	if finished := journalEventsOfKind(readDelegationJournal(t, journalPath), child.ChildID, "delegate_run_finished"); len(finished) != 0 {
		t.Fatalf("the run settled %d times while its cancellation was still in flight", len(finished))
	}

	if err := os.WriteFile(filepath.Join(recordDir, "cancel-release"), []byte("release"), 0o600); err != nil {
		t.Fatalf("release the child's cancel answer: %v", err)
	}
	waitDelegationChildRecord(t, recordDir, "cancel-replied.json")
	result := <-stopResult
	if result.class != mcpReplyResult {
		t.Fatalf("delegate_stop outcome = %q with JSON-RPC code %d, want a tool result", result.class, result.code)
	}
	var stopEnvelope struct {
		IsError           bool `json:"isError"` //nolint:tagliatelle // the MCP tool result wire field is camelCase
		StructuredContent struct {
			Status string `json:"status"`
		} `json:"structuredContent"` //nolint:tagliatelle // the MCP tool result wire field is camelCase
	}
	if err := json.Unmarshal(result.raw, &stopEnvelope); err != nil {
		t.Fatalf("delegate_stop result does not decode: %v (raw %s)", err, result.raw)
	}
	if stopEnvelope.IsError || stopEnvelope.StructuredContent.Status != "cancel_requested" {
		t.Fatalf("delegate_stop result = %+v, want a cancel_requested receipt", stopEnvelope)
	}

	settled := waitDelegationSettled(t, session, 30, child.Run)
	if settled.Outcome != "cancelled" || settled.Reason != "parent_interrupt" {
		t.Fatalf("stopped run = %q/%q, want cancelled/parent_interrupt", settled.Outcome, settled.Reason)
	}

	follow := sendDelegation(t, session, 40, map[string]any{
		"child_id": child.ChildID, "after_run": child.Run,
		"brief": "after the cancel", "request_id": "req-slow-cancel-3",
	})
	content := waitDelegationSettled(t, session, 50, follow.Run)
	if content.Outcome != string(appwire.DelegateOutcomeCompleted) || content.Text != "after the cancel" {
		t.Fatalf("follow-up after the stop = %+v, want a completed run carrying its brief", content)
	}
	var promptRecord struct {
		Seen  bool   `json:"seen"`
		Brief string `json:"brief"`
	}
	if err := json.Unmarshal(waitDelegationChildRecord(t, recordDir, "followup-prompt-seen.json"), &promptRecord); err != nil {
		t.Fatalf("decode the follow-up record: %v", err)
	}
	if !promptRecord.Seen || promptRecord.Brief != "after the cancel" {
		t.Fatalf("follow-up prompt record = %+v, want the brief %q", promptRecord, "after the cancel")
	}
}

// TestServeACPDelegationStopAfterBindBeforePromptNeverPrompts pins the window
// between a child's registration and its first prompt: a stop that lands there
// is remembered for the run, which settles cancelled/parent_interrupt without
// ever sending a prompt.
func TestServeACPDelegationStopAfterBindBeforePromptNeverPrompts(t *testing.T) {
	const harnessID = "child-post-bind-stop"
	recordDir := t.TempDir()
	previousDeadline := acpDelegateRunDeadline
	acpDelegateRunDeadline = 2 * time.Second
	t.Cleanup(func() { acpDelegateRunDeadline = previousDeadline })

	cancelled := make(chan string, 1)
	acpDelegateBeforePrompt = func(d *acpDelegateDriver, childID string) {
		_ = d.Cancel(context.Background(), childID)
		select {
		case cancelled <- childID:
		default:
		}
	}
	t.Cleanup(func() { acpDelegateBeforePrompt = nil })

	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-peer") +
		f.delegationChildHarness(harnessID, recordDir, "block") +
		fmt.Sprintf("\n[mcp.fixture]\nchildren = [%q]\n", harnessID))
	client, entry, closeOwner := f.boot("--acp-harness", "fixture")
	defer closeOwner()
	held := f.startHeldTurn(client, entry)
	defer f.cancelHeldTurn(client, entry, held.Turn)

	stdio := requireEvenerStdio(t, f.recordedServers("session-new-mcp.json"))
	session := launchMCPHelperAfterBinding(t, stdio)
	defer session.close()
	initializeMCPHelper(t, session)

	started := time.Now()
	child := startDelegation(t, session, 10, map[string]any{
		"harness": harnessID, "name": "post-bind-stop",
		"brief": "never reaches a prompt", "request_id": "req-post-bind-stop-1",
	})
	select {
	case got := <-cancelled:
		if got != child.ChildID {
			t.Fatalf("pre-prompt stop fired for child %q, want %q", got, child.ChildID)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the pre-prompt stop hook never fired")
	}

	settled := waitDelegationSettledWithin(t, session, 20, child.Run, 10*time.Second)
	requireNoDelegationChildRecord(t, recordDir, "prompt-seen.json")
	if settled.Outcome != "cancelled" || settled.Reason != "parent_interrupt" {
		t.Fatalf("pre-prompt stopped run = %q/%q, want cancelled/parent_interrupt", settled.Outcome, settled.Reason)
	}
	if elapsed := time.Since(started); elapsed >= 4*time.Second {
		t.Fatalf("the pre-prompt stopped run settled after %s, want an immediate settlement", elapsed)
	}

	// The follow-up generation arms the same way, so a stop before its prompt
	// also settles cancelled without ever sending one.
	started = time.Now()
	follow := sendDelegation(t, session, 30, map[string]any{
		"child_id": child.ChildID, "after_run": child.Run,
		"brief": "the follow-up never reaches a prompt", "request_id": "req-post-bind-stop-2",
	})
	select {
	case got := <-cancelled:
		if got != child.ChildID {
			t.Fatalf("follow-up pre-prompt stop fired for child %q, want %q", got, child.ChildID)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the follow-up pre-prompt stop hook never fired")
	}
	followed := waitDelegationSettledWithin(t, session, 40, follow.Run, 10*time.Second)
	requireNoDelegationChildRecord(t, recordDir, "prompt-seen.json")
	if followed.Outcome != "cancelled" || followed.Reason != "parent_interrupt" {
		t.Fatalf("follow-up pre-prompt stopped run = %q/%q, want cancelled/parent_interrupt", followed.Outcome, followed.Reason)
	}
	if elapsed := time.Since(started); elapsed >= 4*time.Second {
		t.Fatalf("the follow-up pre-prompt stopped run settled after %s, want an immediate settlement", elapsed)
	}
}

// TestServeACPDelegationStopAfterPromptStillCancels pins the other side of the
// window: a stop that lands after the prompt started still reaches the child as
// session/cancel and keeps the partial report it captured.
func TestServeACPDelegationStopAfterPromptStillCancels(t *testing.T) {
	const harnessID = "child-post-prompt-cancel"
	recordDir := t.TempDir()
	acpDelegateBeforePrompt = nil

	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-peer") +
		f.delegationChildHarness(harnessID, recordDir, "deadline-partial") +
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
		"harness": harnessID, "name": "post-prompt-cancel",
		"brief": "hold with a partial report", "request_id": "req-post-prompt-cancel-1",
	})
	waitDelegationChildRecord(t, recordDir, "partial-streamed.json")
	if status := delegationStopStatus(t, session, 20, map[string]any{
		"child_id": child.ChildID, "after_run": child.Run, "request_id": "req-post-prompt-cancel-2",
	}); status != "cancel_requested" {
		t.Fatalf("in-flight delegate_stop status = %q, want %q", status, "cancel_requested")
	}
	waitDelegationChildRecord(t, recordDir, "cancel-seen.json")
	settled := waitDelegationSettled(t, session, 30, child.Run)
	if settled.Outcome != "cancelled" || settled.Reason != "parent_interrupt" {
		t.Fatalf("in-flight stopped run = %q/%q, want cancelled/parent_interrupt", settled.Outcome, settled.Reason)
	}
	if settled.Text != delegationDeadlinePartialText {
		t.Fatalf("in-flight stopped run text = %q, want the captured partial report %q", settled.Text, delegationDeadlinePartialText)
	}
}
