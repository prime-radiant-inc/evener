//go:build unix

package main

import (
	"slices"
	"testing"

	"primeradiant.com/evener/agent/schema"
)

// delegationSettlementKinds is the order a normal settlement batch commits in:
// the prepared terminal packet, the run finish, the optional resumability
// closure, and the delivery acknowledgement.
var delegationSettlementKinds = []string{
	"delegate_terminal_prepared",
	"delegate_run_finished",
	"delegate_resumability_closed",
	"delegate_delivery_acknowledged",
}

// delegationEventGeneration returns one settlement event's nested generation.
func delegationEventGeneration(t *testing.T, event map[string]any, field string) uint64 {
	t.Helper()
	generation, ok := journalObject(t, event, field)["generation"].(float64)
	if !ok {
		t.Fatalf("journal %s carries no numeric generation: %v", field, event[field])
	}
	return uint64(generation)
}

// TestServeACPDelegationSettlementJournalsThePacketOnce pins the division of
// labour inside one normal settlement batch: the terminal packet belongs to
// delegate_terminal_prepared alone, delegate_run_finished carries none, and
// the batch commits prepared, finished, [closed], acknowledged in that order.
func TestServeACPDelegationSettlementJournalsThePacketOnce(t *testing.T) {
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-peer") +
		f.delegationChildHarness("child-settlement", t.TempDir(), "reset-text") +
		"\n[mcp.fixture]\nchildren = [\"child-settlement\"]\n")
	client, entry, closeOwner := f.boot("--acp-harness", "fixture")
	defer closeOwner()
	held := f.startHeldTurn(client, entry)
	defer f.cancelHeldTurn(client, entry, held.Turn)

	stdio := requireEvenerStdio(t, f.recordedServers("session-new-mcp.json"))
	session := launchMCPHelperAfterBinding(t, stdio)
	defer session.close()
	initializeMCPHelper(t, session)

	receipt := startDelegation(t, session, 10, map[string]any{
		"harness": "child-settlement", "name": "settlement",
		"brief": "report once", "request_id": "req-settlement-1",
	})
	settled := waitDelegationSettled(t, session, 20, receipt.Run)
	if settled.Text != delegationChildTrailingText {
		t.Fatalf("delegate_read text = %q, want the trailing report %q", settled.Text, delegationChildTrailingText)
	}

	events := readDelegationJournal(t, schema.SessionDelegateJournalPath(f.state, entry.SessionID))

	prepared := journalEventsOfKind(events, receipt.ChildID, "delegate_terminal_prepared")
	if len(prepared) != 1 {
		t.Fatalf("journal carries %d delegate_terminal_prepared events for %s, want exactly 1",
			len(prepared), receipt.ChildID)
	}
	if got := delegationEventGeneration(t, prepared[0], "terminal_prepared"); got != settled.Generation {
		t.Fatalf("terminal_prepared generation = %d, want the settled run's %d", got, settled.Generation)
	}
	packet := journalObject(t, journalObject(t, prepared[0], "terminal_prepared"), "packet")
	if got := journalString(t, packet, "message"); got != delegationChildTrailingText {
		t.Fatalf("terminal_prepared packet message = %q, want the report %q", got, delegationChildTrailingText)
	}

	finished := journalEventsOfKind(events, receipt.ChildID, "delegate_run_finished")
	if len(finished) != 1 {
		t.Fatalf("journal carries %d delegate_run_finished events for %s, want exactly 1",
			len(finished), receipt.ChildID)
	}
	if got := delegationEventGeneration(t, finished[0], "run_finished"); got != settled.Generation {
		t.Fatalf("run_finished generation = %d, want the settled run's %d", got, settled.Generation)
	}
	committed := []string{}
	for _, event := range events {
		if journalOptionalString(event, "delegate_id") != receipt.ChildID {
			continue
		}
		if kind := journalOptionalString(event, "kind"); slices.Contains(delegationSettlementKinds, kind) {
			committed = append(committed, kind)
		}
	}
	want := []string{"delegate_terminal_prepared", "delegate_run_finished"}
	if slices.Contains(committed, "delegate_resumability_closed") {
		want = append(want, "delegate_resumability_closed")
	}
	want = append(want, "delegate_delivery_acknowledged")
	if !slices.Equal(committed, want) {
		t.Fatalf("settlement batch commits %v, want exactly %v", committed, want)
	}

	runFinished := journalObject(t, finished[0], "run_finished")
	if runPacket, present := runFinished["packet"]; present && runPacket != nil {
		t.Fatalf("delegate_run_finished carries the packet %v, want the terminal packet only in delegate_terminal_prepared",
			runPacket)
	}
}
