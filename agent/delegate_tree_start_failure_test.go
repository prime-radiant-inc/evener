package agent

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/delegatestore"
)

// ---------------------------------------------------------------------------
// delegateCommittedStartFailureError
// ---------------------------------------------------------------------------

func TestDelegateCommittedStartFailureError(t *testing.T) {
	t.Parallel()
	cause := errors.New("underlying error")
	err := &delegateCommittedStartFailureError{
		disposition: delegateCommittedStartFailureStopWon,
		cause:       cause,
	}
	if err.Error() != "underlying error" {
		t.Fatalf("error = %q", err.Error())
	}
	if !errors.Is(err, cause) {
		t.Fatalf("expected Unwrap to return cause")
	}
}

func TestDelegateCommittedStartFailureErrorAppendFailed(t *testing.T) {
	t.Parallel()
	cause := errors.New("append failed")
	err := &delegateCommittedStartFailureError{
		disposition: delegateCommittedStartFailureAppendFailed,
		cause:       cause,
	}
	if err.Error() != "append failed" {
		t.Fatalf("error = %q", err.Error())
	}
}

// ---------------------------------------------------------------------------
// committedStartFailureDisposition
// ---------------------------------------------------------------------------

func TestCommittedStartFailureDisposition(t *testing.T) {
	t.Parallel()
	t.Run("with failure error", func(t *testing.T) {
		err := &delegateCommittedStartFailureError{
			disposition: delegateCommittedStartFailureStopWon,
			cause:       errors.New("stop won"),
		}
		if d := committedStartFailureDisposition(err); d != delegateCommittedStartFailureStopWon {
			t.Fatalf("disposition = %d, want %d", d, delegateCommittedStartFailureStopWon)
		}
	})
	t.Run("without failure error", func(t *testing.T) {
		err := errors.New("plain error")
		if d := committedStartFailureDisposition(err); d != 0 {
			t.Fatalf("disposition = %d, want 0", d)
		}
	})
	t.Run("nil error", func(t *testing.T) {
		if d := committedStartFailureDisposition(nil); d != 0 {
			t.Fatalf("disposition = %d, want 0", d)
		}
	})
}

// ---------------------------------------------------------------------------
// normalizeDelegateStartFailure
// ---------------------------------------------------------------------------

func TestNormalizeDelegateStartFailure(t *testing.T) {
	t.Parallel()
	now := time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)

	t.Run("all fields empty", func(t *testing.T) {
		f := normalizeDelegateStartFailure(delegateFinish{}, "fallback_reason", "fallback message", now)
		if f.outcome != delegatestore.OutcomeFailed {
			t.Fatalf("outcome = %v, want failed", f.outcome)
		}
		if f.reason != "fallback_reason" {
			t.Fatalf("reason = %q", f.reason)
		}
		if !f.endedAt.Equal(now) {
			t.Fatalf("endedAt = %v, want %v", f.endedAt, now)
		}
		if f.packet == nil {
			t.Fatalf("expected packet to be set")
		}
		if f.packet.Kind != delegatestore.PacketTerminalError {
			t.Fatalf("packet kind = %v", f.packet.Kind)
		}
		var msg string
		if err := json.Unmarshal(f.packet.Message, &msg); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if msg != "fallback message" {
			t.Fatalf("message = %q", msg)
		}
	})
	t.Run("all fields provided", func(t *testing.T) {
		packet := &delegatestore.TerminalPacket{Kind: delegatestore.PacketTerminalError, Message: json.RawMessage(`"custom"`)}
		f := normalizeDelegateStartFailure(delegateFinish{
			outcome: delegatestore.OutcomeCompleted,
			reason:  "custom_reason",
			endedAt: now.Add(-time.Hour),
			packet:  packet,
		}, "fallback", "fallback msg", now)
		if f.outcome != delegatestore.OutcomeCompleted {
			t.Fatalf("outcome = %v", f.outcome)
		}
		if f.reason != "custom_reason" {
			t.Fatalf("reason = %q", f.reason)
		}
		if !f.endedAt.Equal(now.Add(-time.Hour)) {
			t.Fatalf("endedAt = %v", f.endedAt)
		}
		if f.packet != packet {
			t.Fatalf("packet should be preserved")
		}
	})
	t.Run("whitespace reason", func(t *testing.T) {
		f := normalizeDelegateStartFailure(delegateFinish{reason: "   "}, "fallback", "msg", now)
		if f.reason != "fallback" {
			t.Fatalf("reason = %q, want 'fallback'", f.reason)
		}
	})
}

// ---------------------------------------------------------------------------
// delegateCommittedStartFailureDisposition constants
// ---------------------------------------------------------------------------

func TestDelegateCommittedStartFailureDispositionConstants(t *testing.T) {
	t.Parallel()
	if delegateCommittedStartFailureStopWon != 1 {
		t.Fatalf("delegateCommittedStartFailureStopWon = %d, want 1", delegateCommittedStartFailureStopWon)
	}
	if delegateCommittedStartFailureAppendFailed != 2 {
		t.Fatalf("delegateCommittedStartFailureAppendFailed = %d, want 2", delegateCommittedStartFailureAppendFailed)
	}
}

// ---------------------------------------------------------------------------
// normalizeDelegateStartFailure: long message truncation
// ---------------------------------------------------------------------------

func TestNormalizeDelegateStartFailureLongMessage(t *testing.T) {
	t.Parallel()
	now := time.Now()
	longMessage := strings.Repeat("x", 600)
	f := normalizeDelegateStartFailure(delegateFinish{reason: longMessage}, "fallback", longMessage, now)
	// normalizeDelegateStartFailure does not truncate the reason; a long
	// reason must be preserved intact.
	if len(f.reason) != len(longMessage) {
		t.Fatalf("reason truncated: got len %d, want %d", len(f.reason), len(longMessage))
	}
	// The packet message should be the full message (json.Marshal doesn't truncate).
	if f.packet == nil {
		t.Fatalf("expected packet")
	}
}

// ---------------------------------------------------------------------------
// startInputFailureBatch
// ---------------------------------------------------------------------------

func TestStartInputFailureBatch(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{now: time.Now}
	lease := delegateLease{delegateID: "dlg_1", generation: 1}
	terminal, finish := c.startInputFailureBatch(lease, delegateFinish{})
	if terminal.Kind != delegatestore.EventDelegateTerminalPrepared {
		t.Fatalf("terminal kind = %v", terminal.Kind)
	}
	if finish.RunFinished.Outcome.Status != delegatestore.OutcomeFailed {
		t.Fatalf("outcome = %v, want failed (default)", finish.RunFinished.Outcome.Status)
	}
	if finish.RunFinished.Outcome.Reason != "input_persist_failed" {
		t.Fatalf("reason = %q", finish.RunFinished.Outcome.Reason)
	}
}

// ---------------------------------------------------------------------------
// committedStartFailureBatch
// ---------------------------------------------------------------------------

func TestCommittedStartFailureBatch(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{now: time.Now}
	lease := delegateLease{delegateID: "dlg_1", generation: 1}
	terminal, finish := c.committedStartFailureBatch(lease, delegateFinish{})
	if terminal.Kind != delegatestore.EventDelegateTerminalPrepared {
		t.Fatalf("terminal kind = %v", terminal.Kind)
	}
	if finish.RunFinished.Outcome.Status != delegatestore.OutcomeFailed {
		t.Fatalf("outcome = %v, want failed (default)", finish.RunFinished.Outcome.Status)
	}
	if finish.RunFinished.Outcome.Reason != "construction_failed" {
		t.Fatalf("reason = %q", finish.RunFinished.Outcome.Reason)
	}
}

func TestDelegateControllerInputAndCompensatingFinishFailureKeepsExactBinding(t *testing.T) {
	c, path := newControllerWithIdleDelegate(t, "dlg_target")
	started, runtime := commitAttachedDelegateControllerStart(t, c, "dlg_target")
	beforeBytes := readDelegateControllerFile(t, path)
	inputErr := errors.New("injected input persistence failure")
	if err := c.store.Close(); err != nil {
		t.Fatalf("Close store: %v", err)
	}
	plan, err := c.AdmitStartInput(started.lease, func() error { return inputErr })
	if !errors.Is(err, inputErr) || !errors.Is(err, delegatestore.ErrStoreClosed) {
		t.Fatalf("AdmitStartInput error = %v, want input and compensating append failures", err)
	}
	if row := plan.updates[0].rows[0]; row.lifecycle != delegateLifecycleRunning || row.lastOutcome != nil {
		t.Fatalf("double-failure plan = %#v, want captured running state", row)
	}
	live := c.live["dlg_target"]
	if live == nil || live.binding == nil || live.binding.Lease() != started.lease || live.binding.Runtime() != runtime || !live.recoveryRequired {
		t.Fatalf("double-failure live state = %#v, want exact latched binding", live)
	}
	if turns, _ := c.capacityInUse(); turns != 1 {
		t.Fatalf("double-failure capacity = %d, want 1", turns)
	}
	if aggregate := c.durable["dlg_target"]; aggregate.Phase != delegatestore.PhaseRunning || !aggregate.CurrentRunOpen {
		t.Fatalf("double-failure aggregate = %#v, want durable running", aggregate)
	}
	if got := readDelegateControllerFile(t, path); !bytes.Equal(got, beforeBytes) {
		t.Fatalf("double-failure bytes changed:\n got %q\nwant %q", got, beforeBytes)
	}
	if _, err := c.BeginModelRequest(started.lease); !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("recovery-required model admission error = %v, want busy", err)
	}
}

func TestDelegateControllerStopCanSettleRecoveryRequiredStart(t *testing.T) {
	c, path := newControllerWithIdleDelegate(t, "dlg_target")
	started, _ := commitAttachedDelegateControllerStart(t, c, "dlg_target")
	inputErr := errors.New("injected input persistence failure")
	if err := c.store.Close(); err != nil {
		t.Fatalf("Close store: %v", err)
	}
	if _, err := c.AdmitStartInput(started.lease, func() error { return inputErr }); err == nil {
		t.Fatal("AdmitStartInput double failure returned nil")
	}
	reopened, err := delegatestore.Open(path)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	c.mu.Lock()
	c.store = reopened
	c.mu.Unlock()

	plan, err := c.FinishGeneration(started.lease, delegateFinish{outcome: delegatestore.OutcomeStopped, reason: "stopped_for_recovery"})
	if err != nil {
		t.Fatalf("FinishGeneration recovery-required lease: %v", err)
	}
	if row := plan.updates[0].rows[0]; row.lifecycle != delegateLifecycleIdle || row.lastOutcome == nil || row.lastOutcome.Status != delegatestore.OutcomeStopped {
		t.Fatalf("recovery stop plan = %#v, want idle stopped", row)
	}
	if live := c.live["dlg_target"]; live == nil || live.binding != nil || live.recoveryRequired {
		t.Fatalf("live state after recovery stop = %#v, want resident without binding or latch", live)
	}
	if turns, _ := c.capacityInUse(); turns != 0 {
		t.Fatalf("capacity after recovery stop = %d, want zero", turns)
	}
}

func TestDelegateControllerInputPersistFailureUsesCanonicalAtomicFinish(t *testing.T) {
	c, path := newControllerWithIdleDelegate(t, "dlg_target")
	started, _ := commitAttachedDelegateControllerStart(t, c, "dlg_target")
	inputErr := errors.New("injected input persistence failure")
	plan, err := c.AdmitStartInput(started.lease, func() error { return inputErr })
	if !errors.Is(err, inputErr) {
		t.Fatalf("AdmitStartInput error = %v, want input failure", err)
	}
	row := plan.updates[0].rows[0]
	if row.lifecycle != delegateLifecycleIdle || row.lastOutcome == nil || row.lastOutcome.Status != delegatestore.OutcomeFailed || row.lastOutcome.Reason != "input_persist_failed" {
		t.Fatalf("input-failure plan = %#v", row)
	}
	if turns, _ := c.capacityInUse(); turns != 0 {
		t.Fatalf("capacity after input failure = %d, want zero", turns)
	}
	if live := c.live["dlg_target"]; live == nil || live.binding != nil {
		t.Fatalf("binding after settled input failure = %#v, want released resident", live)
	}
	raw := readDelegateControllerFile(t, path)
	lines := bytes.Split(bytes.TrimSuffix(raw, []byte{'\n'}), []byte{'\n'})
	if len(lines) != 4 {
		t.Fatalf("store lines = %d, want version/create/start/input-failure batches\n%s", len(lines), raw)
	}
	if !bytes.Contains(lines[3], []byte(`"delegate_terminal_prepared"`)) || !bytes.Contains(lines[3], []byte(`"delegate_run_finished"`)) {
		t.Fatalf("input-failure batch is not canonical terminal+finish: %s", lines[3])
	}
}

func TestDelegateControllerInputPersistFailureClaimsWaiterAndReturnsDelivery(t *testing.T) {
	c, _ := newControllerWithIdleDelegate(t, "dlg_target")
	reservation, err := c.ReserveStart(rootDelegateActor("root-session"), "dlg_target")
	if err != nil {
		t.Fatalf("ReserveStart: %v", err)
	}
	waiter, err := c.RegisterInlineWaiter(reservation)
	if err != nil {
		t.Fatalf("RegisterInlineWaiter: %v", err)
	}
	started, err := c.CommitStart(reservation)
	if err != nil {
		t.Fatalf("CommitStart: %v", err)
	}
	if err := c.AttachRuntime(started.lease, &Session{}); err != nil {
		t.Fatalf("AttachRuntime: %v", err)
	}
	inputErr := errors.New("injected input persistence failure")
	plans, err := c.AdmitStartInput(started.lease, func() error { return inputErr })
	if !errors.Is(err, inputErr) {
		t.Fatalf("AdmitStartInput error = %v, want input failure", err)
	}
	if len(plans.updates) != 1 || len(plans.deliveries) != 1 || plans.deliveries[0].waiter != waiter {
		t.Fatalf("input-failure plans = %#v, want exact claimed waiter", plans)
	}
	c.mu.Lock()
	remaining := c.live["dlg_target"].waiters[started.lease.generation]
	c.mu.Unlock()
	if remaining != nil {
		t.Fatalf("claimed waiter remains registered: %#v", remaining)
	}
	if _, err := deliverDelegatePacket(plans.deliveries[0], nil); err != nil {
		t.Fatalf("deliverDelegatePacket: %v", err)
	}
	resolution := <-waiter.resolution
	if resolution.fallback || resolution.packet == nil || resolution.packet.Kind != delegatestore.PacketTerminalError || resolution.commit == nil {
		t.Fatalf("input-failure waiter resolution = %#v", resolution)
	}
	var packetMessage string
	if err := json.Unmarshal(resolution.packet.Message, &packetMessage); err != nil || packetMessage != inputErr.Error() {
		t.Fatalf("input-failure packet message = %q (decode err %v), want the input error text %q", packetMessage, err, inputErr.Error())
	}
	if _, err := resolution.commit.Complete(false); err != nil {
		t.Fatalf("Complete(false): %v", err)
	}
}

func TestDelegateControllerInputPersistFinishAppendFailureDoesNotClaimWaiter(t *testing.T) {
	c, path := newControllerWithIdleDelegate(t, "dlg_target")
	reservation, err := c.ReserveStart(rootDelegateActor("root-session"), "dlg_target")
	if err != nil {
		t.Fatalf("ReserveStart: %v", err)
	}
	waiter, err := c.RegisterInlineWaiter(reservation)
	if err != nil {
		t.Fatalf("RegisterInlineWaiter: %v", err)
	}
	started, err := c.CommitStart(reservation)
	if err != nil {
		t.Fatalf("CommitStart: %v", err)
	}
	if err := c.AttachRuntime(started.lease, &Session{}); err != nil {
		t.Fatalf("AttachRuntime: %v", err)
	}
	before := readDelegateControllerFile(t, path)
	if err := c.store.Close(); err != nil {
		t.Fatalf("Close store: %v", err)
	}
	inputErr := errors.New("injected input persistence failure")
	plans, err := c.AdmitStartInput(started.lease, func() error { return inputErr })
	if !errors.Is(err, inputErr) || !errors.Is(err, delegatestore.ErrStoreClosed) {
		t.Fatalf("AdmitStartInput error = %v, want input and append failures", err)
	}
	if len(plans.deliveries) != 0 {
		t.Fatalf("failed append published delivery plans: %#v", plans.deliveries)
	}
	c.mu.Lock()
	live := c.live["dlg_target"]
	remaining := live.waiters[started.lease.generation]
	recoveryRequired := live.recoveryRequired
	c.mu.Unlock()
	if remaining != waiter || !recoveryRequired {
		t.Fatalf("failed append waiter=%#v recovery=%t, want original waiter and recovery latch", remaining, recoveryRequired)
	}
	select {
	case resolution := <-waiter.resolution:
		t.Fatalf("failed append resolved waiter: %#v", resolution)
	default:
	}
	if got := readDelegateControllerFile(t, path); !bytes.Equal(got, before) {
		t.Fatalf("failed append changed bytes:\n got %q\nwant %q", got, before)
	}
}

func TestDelegateControllerCommittedStartFailureStopWins(t *testing.T) {
	c, _ := newControllerWithIdleDelegate(t, "dlg_target")
	started, _ := commitAttachedDelegateControllerStart(t, c, "dlg_target")
	_, cancelPlan, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_target")
	if err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	executeDelegateCancelPlan(cancelPlan)

	plans, claimedForClose, err := c.FailCommittedStart(started.lease, delegatePermanentStartFailure(errors.New("construction failed"), "construction_failed"), "construction_failed", nil)
	if !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("FailCommittedStart after stop error = %v, want target busy", err)
	}
	if claimedForClose {
		t.Fatal("FailCommittedStart claimed a runtime without an exact close candidate")
	}
	if len(plans.updates) != 1 {
		t.Fatalf("FailCommittedStart after stop plans = %#v, want stopped update", plans)
	}
	aggregate := c.durable["dlg_target"]
	if aggregate == nil || aggregate.CurrentRunOpen || aggregate.LatestOutcome == nil || aggregate.LatestOutcome.Status != delegatestore.OutcomeStopped || !aggregate.Resumable {
		t.Fatalf("committed-failure stop aggregate = %#v, want stopped and resumable", aggregate)
	}
	if live := c.live["dlg_target"]; live == nil || live.binding != nil {
		t.Fatalf("committed-failure stop live state = %#v, want released binding", live)
	}
	if turns, _ := c.capacityInUse(); turns != 0 {
		t.Fatalf("committed-failure stop retained capacity = %d, want zero", turns)
	}
}

// TestDelegateControllerCommittedStartFailureAppendFailureIsNotAStopWin pins the
// distinction FailCommittedStart exists to make. A pre-attach stop race has two
// outcomes, and they are not interchangeable: the stop WON (the stopped-finish
// landed durably, the generation is closed, and the caller may dispose the
// unadopted child), or the stopped-finish APPEND FAILED (the generation is still
// durably open, recovery is fenced, and the child must be retained).
//
// Both exits of finishStoppedStartLocked are errDelegateTargetBusy-shaped -- the
// failure path returns errors.Join(errDelegateTargetBusy, appendErr) -- so
// classifying them with errors.Is matches the joined error too and reports a
// failed durable write as a won race.
func TestDelegateControllerCommittedStartFailureAppendFailureIsNotAStopWin(t *testing.T) {
	c, _ := newControllerWithIdleDelegate(t, "dlg_target")
	started, _ := commitAttachedDelegateControllerStart(t, c, "dlg_target")
	_, cancelPlan, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_target")
	if err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	executeDelegateCancelPlan(cancelPlan)

	// The generation is durably open and the store now refuses every write, so
	// the stopped-finish append cannot land. A closed store is the real failure
	// this path must survive, not an injected one.
	if err := c.store.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	_, claimedForClose, failErr := c.FailCommittedStart(
		started.lease,
		delegatePermanentStartFailure(errors.New("construction failed"), "construction_failed"),
		"construction_failed",
		nil,
	)
	if got := committedStartFailureDisposition(failErr); got != delegateCommittedStartFailureAppendFailed {
		t.Fatalf("disposition = %d, want %d (append failed); err = %v",
			got, delegateCommittedStartFailureAppendFailed, failErr)
	}
	if claimedForClose {
		t.Fatal("a failed durable append claimed the runtime for close")
	}
	if live := c.live["dlg_target"]; live == nil || !live.recoveryRequired {
		t.Fatalf("live state = %#v, want recoveryRequired after a failed append", live)
	}
}
