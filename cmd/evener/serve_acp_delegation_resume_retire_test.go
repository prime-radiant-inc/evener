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

// TestServeACPDelegationSendAfterRetireResumes pins the post-retirement
// follow-up contract: a resume-advertising child that exits between generations
// is retired outside its settlement, so the next delegate_send must rebind its
// vendor session through session/resume instead of trusting a stale liveness
// bit. The send itself never closes resumability; the spent generation's own
// settlement does.
func TestServeACPDelegationSendAfterRetireResumes(t *testing.T) {
	const harnessID = "child-resume-retired"
	recordDir := t.TempDir()
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-peer") +
		f.delegationChildHarness(harnessID, recordDir, "resume-retired") +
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
		"harness": harnessID, "name": "resume-retired",
		"brief": "gen-one-brief", "request_id": "req-resume-retire-1",
	})
	firstReport := waitDelegationSettled(t, session, 20, first.Run)
	if firstReport.Outcome != string(appwire.DelegateOutcomeCompleted) || firstReport.Text != "gen-one-brief" {
		t.Fatalf("generation-1 report = %+v, want a completed run carrying its brief", firstReport)
	}
	if !firstReport.Resumable || firstReport.Phase == string(appwire.DelegatePhaseClosed) {
		t.Fatalf("generation-1 child reports phase %q resumable %v, want a resumable child", firstReport.Phase, firstReport.Resumable)
	}

	// Retire the child outside its settlement: its process exits while idle and
	// the driver releases its handles, leaving the controller's liveness bit
	// stale until something re-checks the session.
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
	vendorGroup := filepath.Join(delegationChildDir(t, f.state, first), "acp-vendor-group.json")
	testwait.UntilSeen(t, "the retired child vendor group to release", func() (bool, string) {
		_, err := os.Stat(vendorGroup)
		return errors.Is(err, os.ErrNotExist), fmt.Sprintf("vendor group %s: %v", vendorGroup, err)
	})

	second := sendDelegation(t, session, 30, map[string]any{
		"child_id":   first.ChildID,
		"after_run":  first.Run,
		"brief":      "gen-two-brief",
		"request_id": "req-resume-retire-2",
	})
	if second.ChildID != first.ChildID || second.Run == first.Run {
		t.Fatalf("follow-up receipt = %+v, want a new run under child %q", second, first.ChildID)
	}

	settled := waitDelegationSettled(t, session, 40, second.Run)
	if settled.Outcome != string(appwire.DelegateOutcomeCompleted) || settled.Text != "gen-two-brief" {
		t.Fatalf("the follow-up to a retired child settled %+v, want a completed generation 2 carrying its brief", settled)
	}
	if settled.Generation != 2 {
		t.Fatalf("follow-up generation = %d, want 2", settled.Generation)
	}
	waitDelegationChildRecord(t, recordDir, "session-resume.json")

	// The resumed generation is the child's last, so its own settlement carries
	// the one closure; the send never closed resumability as a failed respawn.
	batches := delegationJournalBatches(t, schema.SessionDelegateJournalPath(f.state, entry.SessionID))
	settlement := delegationBatchSettlement(t, batches, first.ChildID, 2)
	if settlement == nil {
		t.Fatalf("the journal holds no generation-2 settlement batch for %s", first.ChildID)
	}
	closures := journalEventsOfKind(settlement, first.ChildID, "delegate_resumability_closed")
	if len(closures) != 1 {
		t.Fatalf("the generation-2 settlement batch carries %d resumability closures, want exactly 1: %v",
			len(closures), settlement)
	}
	if got := journalString(t, journalObject(t, closures[0], "resumability_closed"), "reason"); got != "followup_limit" {
		t.Fatalf("generation-2 closure reason = %q, want %q", got, "followup_limit")
	}
}
