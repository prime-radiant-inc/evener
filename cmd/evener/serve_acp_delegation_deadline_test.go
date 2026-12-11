//go:build unix

package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
)

// delegationDeadlinePartialText is the partial report a child streams before
// the run deadline cancels it.
const delegationDeadlinePartialText = "deadline-partial-report"

// withACPDelegateRunLimits shrinks the run deadline and cancel grace for one
// test and restores the production values afterwards. The driver reads both
// when a run begins, so a test sets them before admitting the child.
func withACPDelegateRunLimits(t *testing.T, deadline, grace time.Duration) {
	t.Helper()
	previousDeadline, previousGrace := acpDelegateRunDeadline, acpDelegateCancelGrace
	acpDelegateRunDeadline, acpDelegateCancelGrace = deadline, grace
	t.Cleanup(func() {
		acpDelegateRunDeadline, acpDelegateCancelGrace = previousDeadline, previousGrace
	})
}

// TestServeACPDelegationDeadlineSettlesCancelledWithPartialText pins the run
// deadline's settlement: the expired run settles cancelled with acp_deadline
// and carries the text the child streamed before the deadline, whether the
// grace cancel is answered or lapses. A breach ending carries its capture too.
func TestServeACPDelegationDeadlineSettlesCancelledWithPartialText(t *testing.T) {
	t.Run("grace cancel answered", func(t *testing.T) {
		withACPDelegateRunLimits(t, 1500*time.Millisecond, 3*time.Second)
		const harnessID = "child-deadline-answered"
		recordDir := t.TempDir()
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
			"harness": harnessID, "name": "deadline-answered",
			"brief": "report, then outlive the deadline", "request_id": "req-deadline-answered-1",
		})
		waitDelegationChildRecord(t, recordDir, "partial-streamed.json")
		settled := waitDelegationSettledWithin(t, session, 20, child.Run, 20*time.Second)
		if settled.Outcome != string(appwire.DelegateOutcomeCancelled) {
			t.Fatalf("deadline outcome = %q/%q, want %q (report %+v)",
				settled.Outcome, settled.Reason, appwire.DelegateOutcomeCancelled, settled)
		}
		if settled.Reason != "acp_deadline" {
			t.Fatalf("deadline reason = %q, want %q", settled.Reason, "acp_deadline")
		}
		if settled.Text != delegationDeadlinePartialText {
			t.Fatalf("deadline report text = %q, want the partial capture %q", settled.Text, delegationDeadlinePartialText)
		}
		if settled.Truncated {
			t.Fatalf("deadline report truncated = true for a %d-byte capture", len(settled.Text))
		}
	})

	t.Run("grace expires", func(t *testing.T) {
		withACPDelegateRunLimits(t, 1500*time.Millisecond, 150*time.Millisecond)
		const harnessID = "child-deadline-silent"
		recordDir := t.TempDir()
		f := newACPMCPFixture(t)
		f.writeHarnesses(f.wireHarness("acp-wire-peer") +
			f.delegationChildHarness(harnessID, recordDir, "deadline-partial-silent") +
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
			"harness": harnessID, "name": "deadline-silent",
			"brief": "report, then ignore the cancel", "request_id": "req-deadline-silent-1",
		})
		waitDelegationChildRecord(t, recordDir, "partial-streamed.json")
		settled := waitDelegationSettledWithin(t, session, 20, child.Run, 20*time.Second)
		if settled.Outcome != string(appwire.DelegateOutcomeCancelled) {
			t.Fatalf("expired-grace outcome = %q/%q, want %q (report %+v)",
				settled.Outcome, settled.Reason, appwire.DelegateOutcomeCancelled, settled)
		}
		if settled.Reason != "acp_deadline" {
			t.Fatalf("expired-grace reason = %q, want %q", settled.Reason, "acp_deadline")
		}
		if settled.Text != delegationDeadlinePartialText {
			t.Fatalf("expired-grace report text = %q, want the partial capture %q", settled.Text, delegationDeadlinePartialText)
		}
		if settled.Truncated {
			t.Fatalf("expired-grace report truncated = true for a %d-byte capture", len(settled.Text))
		}
		childSessionID := strings.TrimPrefix(child.ThreadRef, "local:")
		rawJournal, err := os.ReadFile(filepath.Join(f.state, "sessions", childSessionID, "acp.json"))
		if err != nil {
			t.Fatalf("read escalated child acp.json: %v", err)
		}
		var disk struct {
			Active string `json:"active"`
		}
		if err := json.Unmarshal(rawJournal, &disk); err != nil {
			t.Fatalf("decode escalated child acp.json: %v", err)
		}
		if disk.Active != "" {
			t.Fatalf("escalated child acp.json left active turn %q (raw=%s), want turn settled before store close", disk.Active, rawJournal)
		}
	})

	t.Run("breach carries the capture", func(t *testing.T) {
		const harnessID = "child-item-breach-after-text"
		f := newACPMCPFixture(t)
		f.writeHarnesses(f.wireHarness("acp-wire-peer") +
			f.delegationChildHarness(harnessID, t.TempDir(), "item-limit-breach-after-text") +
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
			"harness": harnessID, "name": "item-breach-after-text",
			"brief": "report a long answer, then breach", "request_id": "req-item-breach-text-1",
		})
		settled := waitDelegationSettledWithin(t, session, 20, child.Run, 20*time.Second)
		if settled.Outcome != string(appwire.DelegateOutcomeFailed) || settled.Reason != "unavailable" {
			t.Fatalf("item-limit breach outcome = %q/%q, want failed/unavailable (report %+v)",
				settled.Outcome, settled.Reason, settled)
		}
		if !settled.Truncated {
			t.Fatalf("item-limit breach report truncated = false, want the capped capture's true")
		}
		if len(settled.Text) != delegationReportPageBytes {
			t.Fatalf("item-limit breach first page is %d bytes, want the %d-byte page of the capped capture",
				len(settled.Text), delegationReportPageBytes)
		}
		emitted := delegationChildBigText()
		if !strings.HasPrefix(emitted, settled.Text) {
			t.Fatalf("item-limit breach report is not a prefix of the %d bytes the child emitted: %q",
				len(emitted), settled.Text)
		}
		if settled.NextCursor == "" {
			t.Fatalf("item-limit breach report carries no next_cursor for a %d-byte capture", len(settled.Text))
		}
	})
}
