//go:build unix

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/testwait"
)

// retireDelegationChild retires a resident child outside its settlement: its
// process exits while idle and the driver releases its handles.
func retireDelegationChild(t *testing.T, stateDir string, receipt delegationStartResult, recordDir string) {
	t.Helper()
	var pid int
	if err := json.Unmarshal(waitDelegationChildRecord(t, recordDir, "peer-pid"), &pid); err != nil {
		t.Fatalf("decode the child peer pid: %v", err)
	}
	if err := os.WriteFile(filepath.Join(recordDir, "exit-now"), []byte("exit"), 0o600); err != nil {
		t.Fatalf("retire the child peer: %v", err)
	}
	testwait.UntilSeen(t, "the retired child process to exit", func() (bool, string) {
		err := unix.Kill(pid, 0)
		return errors.Is(err, unix.ESRCH), fmt.Sprintf("kill probe for pid %d: %v", pid, err)
	})
	vendorGroup := filepath.Join(delegationChildDir(t, stateDir, receipt), "acp-vendor-group.json")
	testwait.UntilSeen(t, "the retired child vendor group to release", func() (bool, string) {
		_, err := os.Stat(vendorGroup)
		return errors.Is(err, os.ErrNotExist), fmt.Sprintf("vendor group %s: %v", vendorGroup, err)
	})
}

// TestServeACPDelegationSendResumeFailureClosesChild pins the failed-respawn
// contract: a retired child whose vendor session refuses session/resume refuses
// the follow-up typed `not_resumable` and closes resumability with the
// resume_failed reason instead of leaving a dead child resumable.
func TestServeACPDelegationSendResumeFailureClosesChild(t *testing.T) {
	const harnessID = "child-resume-failed"
	recordDir := t.TempDir()
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-peer") +
		f.delegationChildHarness(harnessID, recordDir, "resume-failed") +
		fmt.Sprintf("\n[mcp.fixture]\nchildren = [%q]\n", harnessID))
	client, entry, closeOwner := f.boot("--acp-harness", "fixture")
	defer closeOwner()
	held := f.startHeldTurn(client, entry)
	defer f.cancelHeldTurn(client, entry, held.Turn)

	stdio := requireEvenerStdio(t, f.recordedServers("session-new-mcp.json"))
	session := launchMCPHelperAfterBinding(t, stdio)
	defer session.close()
	initializeMCPHelper(t, session)

	first := startDelegation(t, session, 10, map[string]any{
		"harness": harnessID, "name": "resume-failed",
		"brief": "gen-one-brief", "request_id": "req-resume-failed-1",
	})
	firstReport := waitDelegationSettled(t, session, 20, first.Run)
	if firstReport.Outcome != string(appwire.DelegateOutcomeCompleted) || firstReport.Text != "gen-one-brief" {
		t.Fatalf("generation-1 report = %+v, want a completed run carrying its brief", firstReport)
	}
	if !firstReport.Resumable {
		t.Fatalf("generation-1 child reports resumable %v, want a resumable child", firstReport.Resumable)
	}

	retireDelegationChild(t, f.state, first, recordDir)

	code := delegationToolErrorCode(t, session, 30, "delegate_send", map[string]any{
		"child_id":   first.ChildID,
		"after_run":  first.Run,
		"brief":      "gen-two-brief",
		"request_id": "req-resume-failed-2",
	})
	if code != "not_resumable" {
		t.Fatalf("failed-respawn refusal code = %q, want %q", code, "not_resumable")
	}
	assertNoDelegationRunGeneration(t, f.state, entry.SessionID, first.ChildID, 2)

	events := readDelegationJournal(t, schema.SessionDelegateJournalPath(f.state, entry.SessionID))
	closed := journalEventsOfKind(events, first.ChildID, "delegate_resumability_closed")
	if len(closed) != 1 {
		t.Fatalf("the failed respawn journaled %d resumability closures, want exactly 1: %v", len(closed), closed)
	}
	if got := journalString(t, journalObject(t, closed[0], "resumability_closed"), "reason"); got != "resume_failed" {
		t.Fatalf("failed-respawn closure reason = %q, want %q", got, "resume_failed")
	}
	waitDelegationChildRecord(t, recordDir, "session-resume-failed.json")
}

// TestServeACPDelegationSendRefusesNonResumableChild pins the other half of the
// not_resumable refusal: a child that ended without an offered resume is closed
// with a resumability reason, so a follow-up refuses typed before any respawn
// attempt can start a second generation.
func TestServeACPDelegationSendRefusesNonResumableChild(t *testing.T) {
	const harnessID = "child-no-resume"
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

	start := startDelegation(t, session, 10, map[string]any{
		"harness": harnessID, "name": "no-resume",
		"brief": "exit without a vendor session", "request_id": "req-no-resume-1",
	})
	settled := waitDelegationSettled(t, session, 20, start.Run)
	if settled.Outcome != string(appwire.DelegateOutcomeFailed) {
		t.Fatalf("abrupt-exit outcome = %q, want %q", settled.Outcome, appwire.DelegateOutcomeFailed)
	}

	code := delegationToolErrorCode(t, session, 30, "delegate_send", map[string]any{
		"child_id":   start.ChildID,
		"after_run":  start.Run,
		"brief":      "follow-up to a dead child",
		"request_id": "req-no-resume-2",
	})
	if code != "not_resumable" {
		t.Fatalf("non-resumable child refusal code = %q, want %q", code, "not_resumable")
	}
	assertNoDelegationRunGeneration(t, f.state, entry.SessionID, start.ChildID, 2)

	events := readDelegationJournal(t, schema.SessionDelegateJournalPath(f.state, entry.SessionID))
	if closed := journalEventsOfKind(events, start.ChildID, "delegate_resumability_closed"); len(closed) != 1 {
		t.Fatalf("the non-resumable child journaled %d resumability closures, want exactly 1: %v", len(closed), closed)
	}
}
