//go:build unix

package main

import (
	"testing"

	"primeradiant.com/evener/agent/schema"
)

// delegationOutcomeRow is one row of the terminal outcome table: how the child
// peer ends, and the status, reason, disposition and packet kind the parent's
// delegate journal must record for that ending.
type delegationOutcomeRow struct {
	name            string
	mode            string
	wantStatus      string
	wantReason      string
	wantDisposition string
	wantPacket      string
}

// delegationOutcomeRows pins every terminal ending the ACP child can reach: a
// normal end turn reports a packet, each budget stop and the vendor refusal are
// failed terminal errors carrying their own reason, and an abrupt child exit
// fails as unavailable.
var delegationOutcomeRows = []delegationOutcomeRow{
	{
		name:            "end turn reports a packet",
		mode:            "end-turn",
		wantStatus:      "completed",
		wantDisposition: "reported",
		wantPacket:      "reported",
	},
	{
		name:            "max tokens fails the generation",
		mode:            "max-tokens",
		wantStatus:      "failed",
		wantReason:      "acp_max_tokens",
		wantDisposition: "terminal_error",
		wantPacket:      "terminal_error",
	},
	{
		name:            "max turn requests fails the generation",
		mode:            "max-turn-requests",
		wantStatus:      "failed",
		wantReason:      "acp_max_turn_requests",
		wantDisposition: "terminal_error",
		wantPacket:      "terminal_error",
	},
	{
		name:            "refusal fails the generation",
		mode:            "refusal",
		wantStatus:      "failed",
		wantReason:      "refusal",
		wantDisposition: "terminal_error",
		wantPacket:      "terminal_error",
	},
	{
		name:            "abrupt exit fails the generation",
		mode:            "abrupt-exit",
		wantStatus:      "failed",
		wantReason:      "unavailable",
		wantDisposition: "terminal_error",
		wantPacket:      "terminal_error",
	},
}

// TestServeACPDelegationOutcomeTable drives one child peer per terminal ending
// and pins the outcome, disposition and packet the journal records, each with
// no resumable marker on the outcome and no delivery left unacknowledged.
func TestServeACPDelegationOutcomeTable(t *testing.T) {
	for _, row := range delegationOutcomeRows {
		t.Run(row.name, func(t *testing.T) {
			runDelegationOutcome(t, row)
		})
	}
}

// runDelegationOutcome starts one child peer in the row's mode, settles its run
// through delegate_read, and pins the journal's run-finished record.
func runDelegationOutcome(t *testing.T, row delegationOutcomeRow) {
	t.Helper()
	recordDir := t.TempDir()
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-peer") +
		f.delegationChildHarness("child-outcome", recordDir, row.mode) +
		"\n[mcp.fixture]\nchildren = [\"child-outcome\"]\n")
	client, entry, closeOwner := f.boot("--acp-harness", "fixture")
	defer closeOwner()
	held := f.startHeldTurn(client, entry)
	defer f.cancelHeldTurn(client, entry, held.Turn)

	stdio := requireEvenerStdio(t, f.recordedServers("session-new-mcp.json"))
	session := launchMCPHelperAfterBinding(t, stdio)
	defer session.close()
	initializeMCPHelper(t, session)

	receipt := startDelegation(t, session, 10, map[string]any{
		"harness":    "child-outcome",
		"name":       "outcome-child",
		"brief":      "end in the mode this row pins",
		"request_id": "req-outcome-1",
	})
	settled := waitDelegationSettled(t, session, 20, receipt.Run)
	if settled.Outcome != row.wantStatus {
		t.Fatalf("delegate_read outcome = %q, want %q (report %+v)", settled.Outcome, row.wantStatus, settled)
	}
	if settled.Reason != row.wantReason {
		t.Fatalf("delegate_read reason = %q, want %q (report %+v)", settled.Reason, row.wantReason, settled)
	}

	events := readDelegationJournal(t, schema.SessionDelegateJournalPath(f.state, entry.SessionID))
	finished := journalEventsOfKind(events, receipt.ChildID, "delegate_run_finished")
	if len(finished) != 1 {
		t.Fatalf("journal carries %d delegate_run_finished event(s) for %s, want exactly 1: %v",
			len(finished), receipt.ChildID, events)
	}
	runFinished := journalObject(t, finished[0], "run_finished")
	outcome := journalObject(t, runFinished, "outcome")

	if got := journalString(t, outcome, "status"); got != row.wantStatus {
		t.Fatalf("journal outcome.status = %q, want %q", got, row.wantStatus)
	}
	if got := journalOptionalString(outcome, "reason"); got != row.wantReason {
		t.Fatalf("journal outcome.reason = %q, want %q", got, row.wantReason)
	}
	if _, ok := outcome["resumable"]; ok {
		t.Fatalf("journal outcome carries a resumable marker: %v", outcome)
	}
	if budget, ok := outcome["exhaustion_budget"]; ok {
		t.Fatalf("journal outcome carries exhaustion_budget %v, want no evener-side budget", budget)
	}
	if got := journalString(t, runFinished, "disposition"); got != row.wantDisposition {
		t.Fatalf("journal disposition = %q, want %q", got, row.wantDisposition)
	}
	prepared := journalEventsOfKind(events, receipt.ChildID, "delegate_terminal_prepared")
	if len(prepared) != 1 {
		t.Fatalf("journal carries %d delegate_terminal_prepared event(s) for %s, want exactly 1: %v",
			len(prepared), receipt.ChildID, events)
	}
	packet := journalObject(t, journalObject(t, prepared[0], "terminal_prepared"), "packet")
	if got := journalString(t, packet, "kind"); got != row.wantPacket {
		t.Fatalf("journal packet.kind = %q, want %q", got, row.wantPacket)
	}

	// A settled run queues one delivery, and nothing may stay pending: the
	// journal must acknowledge the very delivery the finish recorded.
	deliveryID := journalString(t, runFinished, "delivery_id")
	acknowledged := journalEventsOfKind(events, receipt.ChildID, "delegate_delivery_acknowledged")
	if len(acknowledged) != 1 {
		t.Fatalf("journal carries %d delivery acknowledgements for %s, want exactly 1 (delivery %q): %v",
			len(acknowledged), receipt.ChildID, deliveryID, events)
	}
	ack := journalObject(t, acknowledged[0], "delivery_acknowledged")
	if got := journalString(t, ack, "delivery_id"); got != deliveryID {
		t.Fatalf("acknowledged delivery_id = %q, want the finished delivery %q", got, deliveryID)
	}
}
