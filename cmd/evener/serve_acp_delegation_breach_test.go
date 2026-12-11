//go:build unix

package main

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

// waitDelegationSettledWithin polls one run until it settles or the budget
// expires, so a breach case that never settles fails with its last phase rather
// than hanging the suite.
func waitDelegationSettledWithin(t *testing.T, session *mcpSession, id int, run string, budget time.Duration) delegationReadResult {
	t.Helper()
	deadline := time.Now().Add(budget)
	next := id
	seen := ""
	for {
		next++
		read := readDelegationRun(t, session, next, run, "")
		if read.Outcome != "" {
			return read
		}
		seen = fmt.Sprintf("phase %q outcome %q", read.Phase, read.Outcome)
		if time.Now().After(deadline) {
			t.Fatalf("the run %s never settled within %s: %s", run, budget, seen)
		}
	}
}

// TestServeACPDelegationObservedActivityBreachCancels pins the observed-activity
// ceiling: a child that emits one tool call past the cap is cancelled through
// the grace path (the child sees session/cancel and answers), and the run
// settles cancelled with observed_activity_limit.
func TestServeACPDelegationObservedActivityBreachCancels(t *testing.T) {
	const harnessID = "child-tool-breach"
	recordDir := t.TempDir()
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-peer") +
		f.delegationChildHarness(harnessID, recordDir, "tool-call-breach") +
		"\n[mcp.fixture]\nchildren = [\"" + harnessID + "\"]\n")
	client, entry, closeOwner := f.boot("--acp-harness", "fixture")
	defer closeOwner()
	held := f.startHeldTurn(client, entry)
	defer f.cancelHeldTurn(client, entry, held.Turn)

	stdio := requireEvenerStdio(t, f.recordedServers("session-new-mcp.json"))
	session := launchMCPHelperAfterBinding(t, stdio)
	defer session.close()
	initializeMCPHelper(t, session)

	receipt := startDelegation(t, session, 10, map[string]any{
		"harness": harnessID, "name": "breach",
		"brief": "emit one tool call too many", "request_id": "req-tool-breach-1",
	})
	// The child observes the cancel notification and answers it: a SIGKILL
	// would leave neither record.
	waitDelegationChildRecord(t, recordDir, "cancel-seen.json")

	settled := waitDelegationSettledWithin(t, session, 20, receipt.Run, 20*time.Second)
	if settled.Outcome != string(appwire.DelegateOutcomeCancelled) {
		t.Fatalf("observed-activity breach outcome = %q, want %q (report %+v)",
			settled.Outcome, appwire.DelegateOutcomeCancelled, settled)
	}
	if settled.Reason != "observed_activity_limit" {
		t.Fatalf("observed-activity breach reason = %q, want %q", settled.Reason, "observed_activity_limit")
	}
	if settled.Outcome == string(appwire.DelegateOutcomeCompleted) {
		t.Fatalf("observed-activity breach settled completed, want a cancelled run")
	}
}

// TestServeACPDelegationItemLimitBreachFails pins the item-size ceiling: one
// observation past the limit settles the run failed/unavailable, never
// cancelled and never completed.
func TestServeACPDelegationItemLimitBreachFails(t *testing.T) {
	const harnessID = "child-item-breach"
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-peer") +
		f.delegationChildHarness(harnessID, t.TempDir(), "item-limit-breach") +
		"\n[mcp.fixture]\nchildren = [\"" + harnessID + "\"]\n")
	client, entry, closeOwner := f.boot("--acp-harness", "fixture")
	defer closeOwner()
	held := f.startHeldTurn(client, entry)
	defer f.cancelHeldTurn(client, entry, held.Turn)

	stdio := requireEvenerStdio(t, f.recordedServers("session-new-mcp.json"))
	session := launchMCPHelperAfterBinding(t, stdio)
	defer session.close()
	initializeMCPHelper(t, session)

	receipt := startDelegation(t, session, 10, map[string]any{
		"harness": harnessID, "name": "item-breach",
		"brief": "emit one observation too large", "request_id": "req-item-breach-1",
	})
	settled := waitDelegationSettledWithin(t, session, 20, receipt.Run, 20*time.Second)
	if settled.Outcome != string(appwire.DelegateOutcomeFailed) {
		t.Fatalf("item-limit breach outcome = %q, want %q (report %+v)",
			settled.Outcome, appwire.DelegateOutcomeFailed, settled)
	}
	if settled.Reason != "unavailable" {
		t.Fatalf("item-limit breach reason = %q, want %q", settled.Reason, "unavailable")
	}
	for _, forbidden := range []appwire.DelegateOutcome{appwire.DelegateOutcomeCancelled, appwire.DelegateOutcomeCompleted} {
		if settled.Outcome == string(forbidden) {
			t.Fatalf("item-limit breach settled %q, want failed/unavailable", settled.Outcome)
		}
	}
}

// TestACPUpdatesBreachLatchFreezesObservation pins the latch the child observer
// shares: a breach short-circuits later observations to nil, the rows captured
// before it still reach the store through Flush, and an injected store failure
// is returned as itself instead of being masked by the latch.
func TestACPUpdatesBreachLatchFreezesObservation(t *testing.T) {
	var rows []schema.Turn
	p := newACPUpdates("turn", func(events.SessionEvent) {}, func(_ string, row schema.Turn) error {
		rows = append(rows, row)
		return nil
	})
	for n := range acpPendingCalls - 1 {
		if err := p.Apply(acp.StartToolCall(acp.ToolCallId(fmt.Sprintf("held-%d", n)), "read")); err != nil {
			t.Fatalf("pre-breach call %d: %v", n, err)
		}
	}
	if err := p.Apply(acp.StartToolCall("kept-before-breach", "read")); err != nil {
		t.Fatalf("the call before the breach: %v", err)
	}
	if err := p.Apply(acp.StartToolCall("overflow-latch", "read")); !errors.Is(err, errACPItemLimit) {
		t.Fatalf("the breaching call error = %v, want errACPItemLimit", err)
	}
	if err := p.Apply(acp.StartToolCall("after-breach", "read")); err != nil {
		t.Fatalf("observations after the breach = %v, want the latch to drop them", err)
	}
	if err := p.Apply(acp.UpdateAgentMessageText("after-breach-text")); err != nil {
		t.Fatalf("text after the breach = %v, want the latch to drop it", err)
	}
	if err := p.Flush(); err != nil {
		t.Fatalf("Flush after the breach = %v, want the captured rows preserved", err)
	}
	if len(rows) == 0 {
		t.Fatalf("Flush handed the store no rows captured before the breach")
	}
	kept := false
	for _, row := range rows {
		if tool := row.Message.Content[0].ToolCall; tool != nil {
			if tool.ID == "kept-before-breach" {
				kept = true
			}
			if tool.ID == "after-breach" || tool.ID == "overflow-latch" {
				t.Fatalf("a post-breach tool call reached the store: %+v", tool)
			}
		}
		if strings.Contains(row.Message.Text(), "after-breach-text") {
			t.Fatalf("post-breach text reached the store: %q", row.Message.Text())
		}
	}
	if !kept {
		t.Fatalf("the call captured before the breach never reached the store through Flush")
	}
}

// TestACPUpdatesStoreFailureStaysLoud pins that the latch never swallows an
// injected store failure: the error returned is the store's own cause.
func TestACPUpdatesStoreFailureStaysLoud(t *testing.T) {
	cause := errors.New("store write failed")
	p := newACPUpdates("turn", func(events.SessionEvent) {}, func(string, schema.Turn) error { return cause })
	if err := p.Apply(acp.UpdateAgentMessageText("partial")); err != nil {
		t.Fatalf("the first segment: %v", err)
	}
	err := p.Apply(acp.UpdateAgentMessageText(strings.Repeat("a", 4<<20)))
	if !errors.Is(err, cause) {
		t.Fatalf("segment write error = %v, want the injected store failure", err)
	}
	if errors.Is(err, errACPItemLimit) {
		t.Fatalf("the latch masked the store failure as errACPItemLimit")
	}
	if err := p.Flush(); !errors.Is(err, cause) {
		t.Fatalf("flush error = %v, want the injected store failure", err)
	}
}
