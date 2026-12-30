package agent

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/delegatestore"
)

// TestStoppedGenerationFinishEventIsTheSingleHome pins the stop-finish decision
// that the generation finish reducer and the start-failure and recovery
// finishers now share. Rebuilding the stopped outcome, reason, packet, or
// delivery ID by hand at any site is how the copies drift, so this is the
// regression test for the fold. It fails to build before the shared home
// exists.
func TestStoppedGenerationFinishEventIsTheSingleHome(t *testing.T) {
	lease := delegateLease{delegateID: "dlg_target", generation: 3}
	endedAt := time.Date(2026, 9, 28, 12, 0, 0, 0, time.UTC)
	wantDelivery := "dlg_target/delivery/3"

	t.Run("synthetic stopped packet", func(t *testing.T) {
		event, deliveryID := stoppedGenerationFinishEvent(lease, nil, endedAt)
		if deliveryID != wantDelivery {
			t.Fatalf("deliveryID = %q, want %q", deliveryID, wantDelivery)
		}
		assertStoppedGenerationFinishEvent(t, event, lease, endedAt, wantDelivery, delegateStoppedTerminalPacket())
	})

	t.Run("run-loop packet is carried", func(t *testing.T) {
		supplied := delegateTerminalErrorPacket("cancelled on the way out")
		event, _ := stoppedGenerationFinishEvent(lease, &supplied, endedAt)
		assertStoppedGenerationFinishEvent(t, event, lease, endedAt, wantDelivery, supplied)
	})
}

func assertStoppedGenerationFinishEvent(t *testing.T, event delegatestore.Event, lease delegateLease, endedAt time.Time, deliveryID string, packet delegatestore.TerminalPacket) {
	t.Helper()
	if event.Kind != delegatestore.EventDelegateRunFinished || event.DelegateID != lease.delegateID || event.RunFinished == nil {
		t.Fatalf("event = %#v, want a RunFinished for %s", event, lease.delegateID)
	}
	finished := event.RunFinished
	if finished.Generation != lease.generation ||
		finished.Outcome.Status != delegatestore.OutcomeStopped ||
		finished.Outcome.Reason != "stopped_by_parent" ||
		!finished.Outcome.EndedAt.Equal(endedAt) ||
		finished.Disposition != delegatestore.DispositionTerminalError ||
		finished.DeliveryID != deliveryID {
		t.Fatalf("finished = %#v, want stopped/terminal_error/stopped_by_parent at %v", finished, endedAt)
	}
	if finished.Packet == nil || !reflect.DeepEqual(*finished.Packet, packet) {
		t.Fatalf("finished.Packet = %#v, want %#v", finished.Packet, packet)
	}
}

// TestReduceStoppedGenerationFinishIntentCarriesReleaseAndLatch pins that the
// stop-finish decision asks for the generation release and carries the site's
// append-failure latch shape, so a site cannot silently drop either.
func TestReduceStoppedGenerationFinishIntentCarriesReleaseAndLatch(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	lease := delegateLease{delegateID: "dlg_target", generation: 1}
	decision := c.reduceStoppedGenerationFinishIntent(finishIntent{lease: lease, latch: finishLatchRecoveryOnly})
	if len(decision.events) != 1 {
		t.Fatalf("events = %#v, want one RunFinished", decision.events)
	}
	if !decision.releaseGeneration || decision.deliveryID != "dlg_target/delivery/1" || decision.latch != finishLatchRecoveryOnly {
		t.Fatalf("decision = %#v, want releaseGeneration with delivery ID and recovery-only latch", decision)
	}
}

// TestSettledGenerationFinishMatchesPreFoldNormalization pins that the shared
// prepared-terminal normalization reproduces, input for input, the outcome
// selection the generation finish's Settling branch used before the fold. The
// reference is an independent copy of that pre-fold logic, so any divergence in
// the shared home fails here.
func TestSettledGenerationFinishMatchesPreFoldNormalization(t *testing.T) {
	resumable := true
	terminalErrorMetadata, _ := json.Marshal(delegateTerminalPacketMetadata{
		Outcome:    delegatestore.OutcomeFailed,
		Reason:     "runtime_exploded",
		RunEndedAt: "2026-09-28T11:59:00Z",
	})
	exhaustedMetadata, _ := json.Marshal(delegateTerminalPacketMetadata{
		Outcome:             delegatestore.OutcomeExhausted,
		RunEndedAt:          "2026-09-28T11:59:00Z",
		ExhaustionBudget:    delegatestore.ExhaustionBudgetToolRounds,
		ExhaustionLimit:     7,
		ExhaustionResumable: &resumable,
	})
	reportedMetadata, _ := json.Marshal(delegateTerminalPacketMetadata{
		Outcome:    delegatestore.OutcomeCompleted,
		RunEndedAt: "2026-09-28T11:58:00Z",
	})
	terminalError := delegatestore.TerminalPacket{Kind: delegatestore.PacketTerminalError, Metadata: terminalErrorMetadata}
	exhausted := delegatestore.TerminalPacket{Kind: delegatestore.PacketTerminalError, Metadata: exhaustedMetadata}
	reported := delegatestore.TerminalPacket{Kind: delegatestore.PacketReported, Metadata: reportedMetadata}

	cases := []struct {
		name     string
		prepared delegatestore.TerminalPacket
		incoming delegateFinish
	}{
		{"reported", reported, delegateFinish{}},
		{"missing terminal", delegateMissingTerminalPacket(), delegateFinish{}},
		{"terminal error takes incoming failure", terminalError, delegateFinish{outcome: delegatestore.OutcomeFailed, reason: "run_loop_failed"}},
		{"terminal error ignores incoming completion", terminalError, delegateFinish{outcome: delegatestore.OutcomeCompleted}},
		{"terminal error ignores empty incoming", terminalError, delegateFinish{}},
		{"exhausted carries through", exhausted, delegateFinish{}},
		{"exhausted outranks incoming failure", exhausted, delegateFinish{outcome: delegatestore.OutcomeFailed, reason: "run_loop_failed"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := settledGenerationFinish(tc.prepared, tc.incoming)
			wantMeta, wantOutcome, wantDisposition, wantReason := preFoldSettledGenerationFinish(tc.prepared, tc.incoming)
			if !reflect.DeepEqual(got.meta, wantMeta) {
				t.Fatalf("meta = %#v, want %#v", got.meta, wantMeta)
			}
			if got.outcome != wantOutcome || got.disposition != wantDisposition || got.reason != wantReason {
				t.Fatalf("outcome/disposition/reason = %q/%q/%q, want %q/%q/%q",
					got.outcome, got.disposition, got.reason, wantOutcome, wantDisposition, wantReason)
			}
			if !reflect.DeepEqual(got.prepared, delegatePreparedFinish(tc.prepared)) {
				t.Fatalf("prepared = %#v, want delegatePreparedFinish result", got.prepared)
			}
		})
	}
}

// preFoldSettledGenerationFinish is the generation finish's Settling-branch
// normalization as it read before the fold. It is the independent reference the
// shared home must reproduce.
func preFoldSettledGenerationFinish(prepared delegatestore.TerminalPacket, incoming delegateFinish) (delegateFinish, delegatestore.OutcomeStatus, delegatestore.RunDisposition, string) {
	finish := incoming
	preparedFinish := delegatePreparedFinish(prepared)
	outcome, disposition, reason := preparedFinish.outcome, preparedFinish.disposition, preparedFinish.reason
	if prepared.Kind == delegatestore.PacketTerminalError && !delegateIsMissingTerminalPacket(prepared) &&
		incoming.outcome != "" && incoming.outcome != delegatestore.OutcomeCompleted {
		outcome = incoming.outcome
		disposition = delegatestore.DispositionTerminalError
		reason = incoming.reason
	} else if preparedFinish.outcome == delegatestore.OutcomeExhausted {
		finish = preparedFinish
	}
	return finish, outcome, disposition, reason
}

// ---------------------------------------------------------------------------
// delegateDeliveryID
// ---------------------------------------------------------------------------

func TestDelegateDeliveryID(t *testing.T) {
	t.Parallel()
	id := delegateDeliveryID("dlg_1", 3)
	if id != "dlg_1/delivery/3" {
		t.Fatalf("deliveryID = %q, want 'dlg_1/delivery/3'", id)
	}
}

func TestDelegateDeliveryIDZeroGeneration(t *testing.T) {
	t.Parallel()
	id := delegateDeliveryID("dlg_1", 0)
	if id != "dlg_1/delivery/0" {
		t.Fatalf("deliveryID = %q", id)
	}
}

// ---------------------------------------------------------------------------
// delegateMissingTerminalPacket
// ---------------------------------------------------------------------------

func TestDelegateMissingTerminalPacket(t *testing.T) {
	t.Parallel()
	packet := delegateMissingTerminalPacket()
	if packet.Kind != delegatestore.PacketTerminalError {
		t.Fatalf("kind = %v", packet.Kind)
	}
	var msg string
	if err := json.Unmarshal(packet.Message, &msg); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !strings.Contains(msg, "without an accepted communicate result") {
		t.Fatalf("unexpected message: %q", msg)
	}
}

// ---------------------------------------------------------------------------
// delegateStoppedTerminalPacket
// ---------------------------------------------------------------------------

func TestDelegateStoppedTerminalPacket(t *testing.T) {
	t.Parallel()
	packet := delegateStoppedTerminalPacket()
	if packet.Kind != delegatestore.PacketTerminalError {
		t.Fatalf("kind = %v", packet.Kind)
	}
	var msg string
	if err := json.Unmarshal(packet.Message, &msg); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if msg != "stopped by parent" {
		t.Fatalf("expected 'stopped by parent', got %q", msg)
	}
	// The packet says how the run ended, the way its RunFinished event does
	// (stoppedGenerationFinishEvent), so a client reading the owner's
	// delegate-notification frame says "stopped" rather than falling back to
	// the terminal_error kind's "failed".
	var metadata delegateTerminalPacketMetadata
	if err := json.Unmarshal(packet.Metadata, &metadata); err != nil {
		t.Fatalf("metadata: %v (%s)", err, packet.Metadata)
	}
	if metadata.Outcome != delegatestore.OutcomeStopped || metadata.Reason != "stopped_by_parent" {
		t.Fatalf("metadata = %+v, want outcome stopped, reason stopped_by_parent", metadata)
	}
}

// TestStoppedGenerationFinishOverReportedRunReadsStopped covers the fold's
// bare-literal hole (#3114): a parent's stop that lands after the run already
// reported must still reach its owner reading "stopped", and must keep the
// report and its evidence rather than replacing them with the bare stop
// literal. The fold delivers the packet the stop finish records, so the
// recorded packet is what both the live frame and a replay read.
func TestStoppedGenerationFinishOverReportedRunReadsStopped(t *testing.T) {
	t.Parallel()
	reported := delegateFinishFromRun(delegateTerminalRunInputs{
		result:       "the settle pass now waits for the drain",
		communicated: true,
		descriptor:   notificationWireDescriptor("Fix race in tree settle"),
		startedAt:    time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC),
		endedAt:      time.Date(2026, 9, 1, 10, 2, 0, 0, time.UTC),
	}).packet
	if reported.Kind != delegatestore.PacketReported {
		t.Fatalf("run packet kind = %q, want reported", reported.Kind)
	}
	event, deliveryID := stoppedGenerationFinishEvent(
		delegateLease{delegateID: "dlg_stop_report", generation: 1},
		reported,
		time.Date(2026, 9, 1, 10, 3, 0, 0, time.UTC),
	)
	if deliveryID != "dlg_stop_report/delivery/1" {
		t.Fatalf("delivery id = %q, want dlg_stop_report/delivery/1", deliveryID)
	}
	packet := event.RunFinished.Packet
	if packet == nil {
		t.Fatal("stopped-reported finish carries no packet")
	}
	var metadata delegateTerminalPacketMetadata
	if err := json.Unmarshal(packet.Metadata, &metadata); err != nil {
		t.Fatalf("packet metadata: %v (%s)", err, packet.Metadata)
	}
	if metadata.Outcome != delegatestore.OutcomeStopped || metadata.Reason != delegatestore.ReasonStoppedByParent {
		t.Fatalf("recorded packet metadata = %+v, want outcome stopped, reason stopped_by_parent", metadata)
	}
	var message string
	if err := json.Unmarshal(packet.Message, &message); err != nil {
		t.Fatalf("packet message: %v", err)
	}
	if message != "the settle pass now waits for the drain" {
		t.Fatalf("recorded packet lost the report: message = %q", message)
	}
	if metadata.Name != "Fix race in tree settle" || metadata.Task == "" {
		t.Fatalf("recorded packet lost the run's evidence: %+v", metadata)
	}

	state := foldedStopAfterReport(t, event)
	deliveries := state["dlg_stop_report"].PendingDeliveries
	if len(deliveries) != 1 {
		t.Fatalf("deliveries = %#v, want the stopped report queued once", deliveries)
	}
	// The fold must deliver the recorded report, not synthesize its own bare
	// stop packet: a bare literal also reads outcome stopped, so only the
	// message and evidence prove the fold kept this packet.
	var deliveredMessage string
	if err := json.Unmarshal(deliveries[0].Packet.Message, &deliveredMessage); err != nil {
		t.Fatalf("delivered packet message: %v", err)
	}
	if deliveredMessage != message {
		t.Fatalf("delivered packet message = %q, want the run's report %q", deliveredMessage, message)
	}
	var delivered delegateTerminalPacketMetadata
	if err := json.Unmarshal(deliveries[0].Packet.Metadata, &delivered); err != nil {
		t.Fatalf("delivered packet metadata: %v", err)
	}
	if delivered.Outcome != delegatestore.OutcomeStopped || delivered.Reason != delegatestore.ReasonStoppedByParent {
		t.Fatalf("delivered packet = %+v, want outcome stopped, reason stopped_by_parent", delivered)
	}
	if delivered.Name != metadata.Name || delivered.Task != metadata.Task {
		t.Fatalf("delivered packet lost the run's evidence: %+v", delivered)
	}
}

// TestDelegateStoppedRunPacket pins the restamp itself: a reported run keeps
// every metadata key it wrote while only outcome and reason change, and a run
// that already ended (a terminal-error packet) is cloned untouched.
func TestDelegateStoppedRunPacket(t *testing.T) {
	t.Parallel()

	t.Run("reported run keeps its report and evidence", func(t *testing.T) {
		rawMessage, err := json.Marshal("the settle pass now waits for the drain")
		if err != nil {
			t.Fatalf("marshal message: %v", err)
		}
		packet := delegatestore.TerminalPacket{
			Kind:     delegatestore.PacketReported,
			Message:  rawMessage,
			Metadata: json.RawMessage(`{"outcome":"completed","name":"Fix race","task":"settle","future_key":"kept"}`),
		}
		got := delegateStoppedRunPacket(packet)
		if got.Kind != delegatestore.PacketTerminalError {
			t.Fatalf("kind = %q, want terminal_error", got.Kind)
		}
		var message string
		if err := json.Unmarshal(got.Message, &message); err != nil || message != "the settle pass now waits for the drain" {
			t.Fatalf("message = %q (err %v), want the run's report", message, err)
		}
		var metadata map[string]json.RawMessage
		if err := json.Unmarshal(got.Metadata, &metadata); err != nil {
			t.Fatalf("metadata: %v (%s)", err, got.Metadata)
		}
		if string(metadata["outcome"]) != `"stopped"` || string(metadata["reason"]) != `"stopped_by_parent"` {
			t.Fatalf("metadata = %s, want outcome stopped, reason stopped_by_parent", got.Metadata)
		}
		if string(metadata["name"]) != `"Fix race"` || string(metadata["task"]) != `"settle"` {
			t.Fatalf("restamp lost the run's evidence: %s", got.Metadata)
		}
		if string(metadata["future_key"]) != `"kept"` {
			t.Fatalf("restamp dropped an unknown metadata key: %s", got.Metadata)
		}
		if packet.Kind != delegatestore.PacketReported {
			t.Fatalf("restamp mutated its input: kind = %q", packet.Kind)
		}
	})

	t.Run("already-terminal packet is cloned untouched", func(t *testing.T) {
		original := delegateTerminalErrorPacket("cancelled on the way out")
		got := delegateStoppedRunPacket(original)
		if got.Kind != original.Kind || string(got.Message) != string(original.Message) ||
			string(got.Metadata) != string(original.Metadata) {
			t.Fatalf("got %#v, want the terminal-error packet untouched", got)
		}
	})

	t.Run("null metadata is replaced, not panicked on", func(t *testing.T) {
		rawMessage, err := json.Marshal("a report with null metadata")
		if err != nil {
			t.Fatalf("marshal message: %v", err)
		}
		got := delegateStoppedRunPacket(delegatestore.TerminalPacket{
			Kind:     delegatestore.PacketReported,
			Message:  rawMessage,
			Metadata: json.RawMessage(`null`),
		})
		var metadata delegateTerminalPacketMetadata
		if err := json.Unmarshal(got.Metadata, &metadata); err != nil {
			t.Fatalf("metadata: %v (%s)", err, got.Metadata)
		}
		if metadata.Outcome != delegatestore.OutcomeStopped || metadata.Reason != delegatestore.ReasonStoppedByParent {
			t.Fatalf("metadata = %+v, want outcome stopped, reason stopped_by_parent", metadata)
		}
	})
}

// foldedStopAfterReport folds the one sequence the hole needs: a root delegate
// that reported, then a subtree stop rooted at itself (its owner is outside
// the stop), then its stopped finish.
func foldedStopAfterReport(t *testing.T, finish delegatestore.Event) delegatestore.State {
	t.Helper()
	finish.Seq = 4
	events := []delegatestore.Event{
		{
			Kind:       delegatestore.EventDelegateCreated,
			Seq:        1,
			DelegateID: "dlg_stop_report",
			Created: &delegatestore.DelegateCreated{Descriptor: delegatestore.Descriptor{
				ChildSessionID:  "session_dlg_stop_report",
				TranscriptRef:   "transcript:dlg_stop_report",
				OwnerSessionID:  "root_session",
				Task:            "fix the race in tree settle",
				AgentType:       "worker",
				ToolNameCeiling: []string{"communicate"},
				Resumable:       true,
			}},
		},
		{
			Kind:       delegatestore.EventDelegateRunStarted,
			Seq:        2,
			DelegateID: "dlg_stop_report",
			RunStarted: &delegatestore.RunStarted{
				Generation: 1,
				Trigger:    delegatestore.TriggerInitial,
				StartedAt:  time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC),
			},
		},
		{
			Kind:       delegatestore.EventDelegateSubtreeStopRequested,
			Seq:        3,
			DelegateID: "dlg_stop_report",
			SubtreeStopRequested: &delegatestore.SubtreeStopRequested{
				TargetDelegateID: "dlg_stop_report",
			},
		},
		finish,
	}
	state, err := delegatestore.Fold(events)
	if err != nil {
		t.Fatalf("Fold stop-after-report: %v", err)
	}
	return state
}

// ---------------------------------------------------------------------------
// delegateIsMissingTerminalPacket
// ---------------------------------------------------------------------------

func TestDelegateIsMissingTerminalPacketTrue(t *testing.T) {
	t.Parallel()
	packet := delegateMissingTerminalPacket()
	if !delegateIsMissingTerminalPacket(packet) {
		t.Fatalf("expected true for missing terminal packet")
	}
}

func TestDelegateIsMissingTerminalPacketFalse(t *testing.T) {
	t.Parallel()
	packet := delegatestore.TerminalPacket{Kind: delegatestore.PacketReported}
	if delegateIsMissingTerminalPacket(packet) {
		t.Fatalf("expected false for reported packet")
	}
}

func TestDelegateIsMissingTerminalPacketWithStructuredResult(t *testing.T) {
	t.Parallel()
	packet := delegateMissingTerminalPacket()
	packet.StructuredResult = json.RawMessage(`{}`)
	if delegateIsMissingTerminalPacket(packet) {
		t.Fatalf("expected false for packet with structured result")
	}
}

func TestDelegateIsMissingTerminalPacketWithWarnings(t *testing.T) {
	t.Parallel()
	packet := delegateMissingTerminalPacket()
	packet.Warnings = []string{"warning"}
	if delegateIsMissingTerminalPacket(packet) {
		t.Fatalf("expected false for packet with warnings")
	}
}

func TestDelegateIsMissingTerminalPacketWithMetadata(t *testing.T) {
	t.Parallel()
	packet := delegateMissingTerminalPacket()
	packet.Metadata = json.RawMessage(`{}`)
	if delegateIsMissingTerminalPacket(packet) {
		t.Fatalf("expected false for packet with metadata")
	}
}

// ---------------------------------------------------------------------------
// delegateTerminalErrorPacket
// ---------------------------------------------------------------------------

func TestDelegateTerminalErrorPacket(t *testing.T) {
	t.Parallel()
	packet := delegateTerminalErrorPacket("some error")
	if packet.Kind != delegatestore.PacketTerminalError {
		t.Fatalf("kind = %v", packet.Kind)
	}
	var msg string
	if err := json.Unmarshal(packet.Message, &msg); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if msg != "some error" {
		t.Fatalf("expected 'some error', got %q", msg)
	}
}

func TestDelegateTerminalErrorPacketEmpty(t *testing.T) {
	t.Parallel()
	packet := delegateTerminalErrorPacket("")
	var msg string
	if err := json.Unmarshal(packet.Message, &msg); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if msg != "delegate generation ended before reporting a result" {
		t.Fatalf("expected default message for empty reason, got %q", msg)
	}
}

func TestDelegateTerminalErrorPacketTruncation(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("x", delegateFinishReasonLimit+100)
	packet := delegateTerminalErrorPacket(long)
	var msg string
	if err := json.Unmarshal(packet.Message, &msg); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(msg) > delegateFinishReasonLimit {
		t.Fatalf("expected truncation to %d, got %d", delegateFinishReasonLimit, len(msg))
	}
}

// ---------------------------------------------------------------------------
// delegatePacketDisposition
// ---------------------------------------------------------------------------

func TestDelegatePacketDispositionReported(t *testing.T) {
	t.Parallel()
	packet := delegatestore.TerminalPacket{Kind: delegatestore.PacketReported}
	if d := delegatePacketDisposition(packet); d != delegatestore.DispositionReported {
		t.Fatalf("expected reported, got %v", d)
	}
}

func TestDelegatePacketDispositionTerminalError(t *testing.T) {
	t.Parallel()
	packet := delegatestore.TerminalPacket{Kind: delegatestore.PacketTerminalError}
	if d := delegatePacketDisposition(packet); d != delegatestore.DispositionTerminalError {
		t.Fatalf("expected terminal_error, got %v", d)
	}
}

// ---------------------------------------------------------------------------
// delegatePreparedFinish
// ---------------------------------------------------------------------------

func TestDelegatePreparedFinishReported(t *testing.T) {
	t.Parallel()
	packet := delegatestore.TerminalPacket{Kind: delegatestore.PacketReported}
	finish := delegatePreparedFinish(packet)
	if finish.outcome != delegatestore.OutcomeCompleted {
		t.Fatalf("expected completed, got %v", finish.outcome)
	}
	if finish.disposition != delegatestore.DispositionReported {
		t.Fatalf("expected reported, got %v", finish.disposition)
	}
}

func TestDelegatePreparedFinishMissingTerminal(t *testing.T) {
	t.Parallel()
	packet := delegateMissingTerminalPacket()
	finish := delegatePreparedFinish(packet)
	if finish.outcome != delegatestore.OutcomeFailed {
		t.Fatalf("expected failed, got %v", finish.outcome)
	}
	if finish.reason != "missing_terminal" {
		t.Fatalf("expected 'missing_terminal', got %q", finish.reason)
	}
}

func TestDelegatePreparedFinishTerminalErrorNoMetadata(t *testing.T) {
	t.Parallel()
	packet := delegatestore.TerminalPacket{Kind: delegatestore.PacketTerminalError}
	finish := delegatePreparedFinish(packet)
	if finish.outcome != delegatestore.OutcomeFailed {
		t.Fatalf("expected failed, got %v", finish.outcome)
	}
	if finish.reason != "terminal_error" {
		t.Fatalf("expected 'terminal_error', got %q", finish.reason)
	}
}

func TestDelegatePreparedFinishWithMetadata(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	metadata := delegateTerminalPacketMetadata{
		RunEndedAt: now.Format(time.RFC3339Nano),
		Outcome:    delegatestore.OutcomeFailed,
		Reason:     "custom failure",
	}
	raw, _ := json.Marshal(metadata)
	packet := delegatestore.TerminalPacket{Kind: delegatestore.PacketTerminalError, Metadata: raw}
	finish := delegatePreparedFinish(packet)
	if finish.outcome != delegatestore.OutcomeFailed {
		t.Fatalf("expected failed, got %v", finish.outcome)
	}
	if finish.reason != "custom failure" {
		t.Fatalf("expected 'custom failure', got %q", finish.reason)
	}
	if !finish.endedAt.Equal(now) {
		t.Fatalf("expected endedAt = %v, got %v", now, finish.endedAt)
	}
}

func TestDelegatePreparedFinishCancelled(t *testing.T) {
	t.Parallel()
	metadata := delegateTerminalPacketMetadata{
		Outcome: delegatestore.OutcomeCancelled,
		Reason:  "cancelled",
	}
	raw, _ := json.Marshal(metadata)
	packet := delegatestore.TerminalPacket{Kind: delegatestore.PacketTerminalError, Metadata: raw}
	finish := delegatePreparedFinish(packet)
	if finish.outcome != delegatestore.OutcomeCancelled {
		t.Fatalf("expected cancelled, got %v", finish.outcome)
	}
	if finish.reason != "cancelled" {
		t.Fatalf("expected 'cancelled', got %q", finish.reason)
	}
}

func TestDelegatePreparedFinishServerContinuationExhaustion(t *testing.T) {
	t.Parallel()
	resumable := true
	metadata := delegateTerminalPacketMetadata{
		Outcome:             delegatestore.OutcomeExhausted,
		ExhaustionBudget:    delegatestore.ExhaustionBudgetServerContinuations,
		ExhaustionLimit:     8,
		ExhaustionResumable: &resumable,
	}
	raw, _ := json.Marshal(metadata)
	packet := delegatestore.TerminalPacket{Kind: delegatestore.PacketTerminalError, Metadata: raw}
	finish := delegatePreparedFinish(packet)
	if finish.outcome != delegatestore.OutcomeExhausted {
		t.Fatalf("expected exhausted, got %v", finish.outcome)
	}
	if finish.reason != "server_continuation_budget_exhausted" {
		t.Fatalf("expected server-continuation reason, got %q", finish.reason)
	}
	if finish.exhaustionBudget != delegatestore.ExhaustionBudgetServerContinuations || finish.exhaustionLimit != 8 ||
		finish.exhaustionResumable == nil || !*finish.exhaustionResumable {
		t.Fatalf("restored exhaustion = budget %q limit %d resumable %v", finish.exhaustionBudget, finish.exhaustionLimit, finish.exhaustionResumable)
	}
}

func TestDelegatePreparedFinishCancelledWrongReason(t *testing.T) {
	t.Parallel()
	metadata := delegateTerminalPacketMetadata{
		Outcome: delegatestore.OutcomeCancelled,
		Reason:  "other_reason",
	}
	raw, _ := json.Marshal(metadata)
	packet := delegatestore.TerminalPacket{Kind: delegatestore.PacketTerminalError, Metadata: raw}
	finish := delegatePreparedFinish(packet)
	if finish.outcome != delegatestore.OutcomeFailed {
		t.Fatalf("expected failed (wrong reason for cancelled), got %v", finish.outcome)
	}
}

func TestDelegatePreparedFinishInvalidMetadata(t *testing.T) {
	t.Parallel()
	packet := delegatestore.TerminalPacket{Kind: delegatestore.PacketTerminalError, Metadata: json.RawMessage("invalid")}
	finish := delegatePreparedFinish(packet)
	if finish.outcome != delegatestore.OutcomeFailed {
		t.Fatalf("expected failed for invalid metadata, got %v", finish.outcome)
	}
	if finish.reason != "terminal_error" {
		t.Fatalf("expected 'terminal_error' default, got %q", finish.reason)
	}
}

// ---------------------------------------------------------------------------
// cloneDelegateTerminalPacket
// ---------------------------------------------------------------------------

func TestCloneDelegateTerminalPacket(t *testing.T) {
	t.Parallel()
	original := delegatestore.TerminalPacket{
		Kind:     delegatestore.PacketTerminalError,
		Message:  json.RawMessage(`"original"`),
		Warnings: []string{"w1"},
		Metadata: json.RawMessage(`{"key":"val"}`),
	}
	clone := cloneDelegateTerminalPacket(original)
	if clone.Kind != original.Kind {
		t.Fatalf("kind mismatch")
	}
	// Modify clone
	clone.Message[0] = 'X'
	if original.Message[0] == 'X' {
		t.Fatalf("expected Message to be deep-copied")
	}
	clone.Warnings[0] = "modified"
	if original.Warnings[0] == "modified" {
		t.Fatalf("expected Warnings to be deep-copied")
	}
}

func TestCloneDelegateTerminalPacketWithStructuredResultValid(t *testing.T) {
	t.Parallel()
	valid := true
	original := delegatestore.TerminalPacket{
		StructuredResult:      json.RawMessage(`{}`),
		StructuredResultValid: &valid,
	}
	clone := cloneDelegateTerminalPacket(original)
	if clone.StructuredResultValid == nil || *clone.StructuredResultValid != true {
		t.Fatalf("expected StructuredResultValid to be cloned")
	}
	// Modify clone
	*clone.StructuredResultValid = false
	if *original.StructuredResultValid == false {
		t.Fatalf("expected original to be unaffected")
	}
}

func TestCloneDelegateTerminalPacketNilStructuredResultValid(t *testing.T) {
	t.Parallel()
	original := delegatestore.TerminalPacket{
		StructuredResultValid: nil,
	}
	clone := cloneDelegateTerminalPacket(original)
	if clone.StructuredResultValid != nil {
		t.Fatalf("expected nil preserved")
	}
}

// ---------------------------------------------------------------------------
// delegateRunFinishedEvent
// ---------------------------------------------------------------------------

func TestDelegateRunFinishedEvent(t *testing.T) {
	t.Parallel()
	lease := delegateLease{delegateID: "dlg_1", generation: 5}
	now := time.Date(2025, 6, 15, 10, 0, 0, 0, time.UTC)
	packet := &delegatestore.TerminalPacket{Kind: delegatestore.PacketTerminalError, Message: json.RawMessage(`"err"`)}
	event := delegateRunFinishedEvent(lease, delegatestore.OutcomeFailed, delegatestore.DispositionTerminalError, "test_reason", now, "del_1", packet)
	if event.Kind != delegatestore.EventDelegateRunFinished {
		t.Fatalf("kind = %v", event.Kind)
	}
	if event.DelegateID != "dlg_1" {
		t.Fatalf("delegateID = %q", event.DelegateID)
	}
	if event.RunFinished == nil {
		t.Fatalf("expected RunFinished")
	}
	if event.RunFinished.Generation != 5 {
		t.Fatalf("generation = %d", event.RunFinished.Generation)
	}
	if event.RunFinished.Outcome.Status != delegatestore.OutcomeFailed {
		t.Fatalf("outcome = %v", event.RunFinished.Outcome.Status)
	}
	if event.RunFinished.Outcome.Reason != "test_reason" {
		t.Fatalf("reason = %q", event.RunFinished.Outcome.Reason)
	}
	if !event.RunFinished.Outcome.EndedAt.Equal(now) {
		t.Fatalf("endedAt = %v", event.RunFinished.Outcome.EndedAt)
	}
	if event.RunFinished.Disposition != delegatestore.DispositionTerminalError {
		t.Fatalf("disposition = %v", event.RunFinished.Disposition)
	}
	if event.RunFinished.DeliveryID != "del_1" {
		t.Fatalf("deliveryID = %q", event.RunFinished.DeliveryID)
	}
	if event.RunFinished.Packet == nil {
		t.Fatalf("expected packet")
	}
}

func TestDelegateRunFinishedEventNilPacket(t *testing.T) {
	t.Parallel()
	lease := delegateLease{delegateID: "dlg_1", generation: 1}
	event := delegateRunFinishedEvent(lease, delegatestore.OutcomeCompleted, delegatestore.DispositionReported, "done", time.Now(), "del_1", nil)
	if event.RunFinished.Packet != nil {
		t.Fatalf("expected nil packet")
	}
}

// ---------------------------------------------------------------------------
// delegateFinishMetadataEvents
// ---------------------------------------------------------------------------

func TestDelegateFinishMetadataEventsNonExhausted(t *testing.T) {
	t.Parallel()
	events := []delegatestore.Event{
		{Kind: delegatestore.EventDelegateRunFinished, RunFinished: &delegatestore.RunFinished{}},
	}
	result := delegateFinishMetadataEvents(events, delegateLease{delegateID: "dlg_1"}, delegateFinish{}, delegatestore.OutcomeCompleted, "test")
	if len(result) != 1 {
		t.Fatalf("expected 1 event (non-exhausted, no change)")
	}
}

func TestDelegateFinishMetadataEventsExhausted(t *testing.T) {
	t.Parallel()
	events := []delegatestore.Event{
		{Kind: delegatestore.EventDelegateRunFinished, RunFinished: &delegatestore.RunFinished{}},
	}
	finish := delegateFinish{
		exhaustionBudget: delegatestore.ExhaustionBudgetTurns,
		exhaustionLimit:  10,
	}
	result := delegateFinishMetadataEvents(events, delegateLease{delegateID: "dlg_1"}, finish, delegatestore.OutcomeExhausted, "test")
	if len(result) != 1 {
		t.Fatalf("expected 1 event")
	}
	if result[0].RunFinished.Outcome.ExhaustionBudget != delegatestore.ExhaustionBudgetTurns {
		t.Fatalf("expected budget set")
	}
	if result[0].RunFinished.Outcome.ExhaustionLimit != 10 {
		t.Fatalf("expected limit set")
	}
}

func TestDelegateFinishMetadataEventsExhaustedNonResumable(t *testing.T) {
	t.Parallel()
	events := []delegatestore.Event{
		{Kind: delegatestore.EventDelegateRunFinished, RunFinished: &delegatestore.RunFinished{}},
	}
	resumable := false
	finish := delegateFinish{exhaustionResumable: &resumable}
	result := delegateFinishMetadataEvents(events, delegateLease{delegateID: "dlg_1"}, finish, delegatestore.OutcomeExhausted, "reason")
	if len(result) != 2 {
		t.Fatalf("expected 2 events (run finished + resumability closed)")
	}
	if result[1].Kind != delegatestore.EventDelegateResumabilityClosed {
		t.Fatalf("expected resumability closed event")
	}
}

func TestDelegateFinishMetadataEventsExhaustedResumable(t *testing.T) {
	t.Parallel()
	events := []delegatestore.Event{
		{Kind: delegatestore.EventDelegateRunFinished, RunFinished: &delegatestore.RunFinished{}},
	}
	resumable := true
	finish := delegateFinish{exhaustionResumable: &resumable}
	result := delegateFinishMetadataEvents(events, delegateLease{delegateID: "dlg_1"}, finish, delegatestore.OutcomeExhausted, "reason")
	if len(result) != 1 {
		t.Fatalf("expected 1 event (resumable, no closure)")
	}
	if result[0].RunFinished.Outcome.Resumable == nil || !*result[0].RunFinished.Outcome.Resumable {
		t.Fatalf("expected resumable=true set on outcome")
	}
}

func TestDelegateFinishMetadataEventsNoRunFinished(t *testing.T) {
	t.Parallel()
	events := []delegatestore.Event{
		{Kind: delegatestore.EventDelegateResumabilityClosed},
	}
	result := delegateFinishMetadataEvents(events, delegateLease{delegateID: "dlg_1"}, delegateFinish{}, delegatestore.OutcomeExhausted, "reason")
	if len(result) != 1 {
		t.Fatalf("expected 1 event unchanged (no RunFinished)")
	}
}

// ---------------------------------------------------------------------------
// terminalFinishBatch
// ---------------------------------------------------------------------------

func TestTerminalFinishBatch(t *testing.T) {
	t.Parallel()
	lease := delegateLease{delegateID: "dlg_1", generation: 3}
	now := time.Date(2025, 6, 15, 10, 30, 0, 0, time.UTC)
	packet := delegatestore.TerminalPacket{Kind: delegatestore.PacketTerminalError, Message: json.RawMessage(`"test"`)}

	terminal, finish := terminalFinishBatch(lease, delegatestore.OutcomeFailed, "test_reason", now, packet)

	if terminal.Kind != delegatestore.EventDelegateTerminalPrepared {
		t.Fatalf("terminal kind = %v", terminal.Kind)
	}
	if terminal.DelegateID != "dlg_1" {
		t.Fatalf("delegateID = %q", terminal.DelegateID)
	}
	if terminal.TerminalPrepared == nil {
		t.Fatalf("expected TerminalPrepared")
	}
	if terminal.TerminalPrepared.Generation != 3 {
		t.Fatalf("generation = %d", terminal.TerminalPrepared.Generation)
	}
	if terminal.TerminalPrepared.Packet.Kind != delegatestore.PacketTerminalError {
		t.Fatalf("packet kind = %v", terminal.TerminalPrepared.Packet.Kind)
	}

	if finish.Kind != delegatestore.EventDelegateRunFinished {
		t.Fatalf("finish kind = %v", finish.Kind)
	}
	if finish.RunFinished == nil {
		t.Fatalf("expected RunFinished")
	}
	if finish.RunFinished.Outcome.Status != delegatestore.OutcomeFailed {
		t.Fatalf("outcome = %v", finish.RunFinished.Outcome.Status)
	}
	if finish.RunFinished.Outcome.Reason != "test_reason" {
		t.Fatalf("reason = %q", finish.RunFinished.Outcome.Reason)
	}
	if !finish.RunFinished.Outcome.EndedAt.Equal(now) {
		t.Fatalf("endedAt = %v", finish.RunFinished.Outcome.EndedAt)
	}
	if finish.RunFinished.Disposition != delegatestore.DispositionTerminalError {
		t.Fatalf("disposition = %v", finish.RunFinished.Disposition)
	}
	if finish.RunFinished.DeliveryID != delegateDeliveryID("dlg_1", 3) {
		t.Fatalf("deliveryID = %q", finish.RunFinished.DeliveryID)
	}
}
