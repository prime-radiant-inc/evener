package delegatestore

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/activitybound"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/llm"
)

func TestApplyAndFoldCloneCreatedDescriptor(t *testing.T) {
	mutations := []struct {
		name   string
		mutate func(*Descriptor)
	}{
		{name: "task templates", mutate: func(descriptor *Descriptor) {
			descriptor.TaskTemplates[0] = task.TaskTemplate{Title: "mutated", Prompt: "mutated", ReasoningEffort: "low", Type: "fix", Insert: "mutated"}
		}},
		{name: "tool name ceiling", mutate: func(descriptor *Descriptor) { descriptor.ToolNameCeiling[0] = "mutated" }},
		{name: "frozen skill names", mutate: func(descriptor *Descriptor) { descriptor.FrozenSkillNames[0] = "mutated" }},
		{name: "frozen skill bodies", mutate: func(descriptor *Descriptor) { descriptor.FrozenSkillBodies[0] = "mutated" }},
		{name: "frozen skill metadata", mutate: func(descriptor *Descriptor) {
			descriptor.FrozenSkillMetadata[0].Description = "mutated"
		}},
		{name: "result schema", mutate: func(descriptor *Descriptor) { descriptor.ResultSchema[9] = 'b' }},
		{name: "explicit tool grants", mutate: func(descriptor *Descriptor) { descriptor.ExplicitToolGrants[0] = "mutated" }},
		{name: "sandbox", mutate: func(descriptor *Descriptor) { descriptor.Sandbox.Mode = "mutated" }},
		{name: "sandbox network", mutate: func(descriptor *Descriptor) { *descriptor.Sandbox.Network = false }},
		{name: "sandbox denylist additions", mutate: func(descriptor *Descriptor) { descriptor.Sandbox.DenylistAdd[0] = "mutated" }},
		{name: "sandbox denylist removals", mutate: func(descriptor *Descriptor) { descriptor.Sandbox.DenylistRemove[0] = "mutated" }},
		{name: "sandbox writable roots", mutate: func(descriptor *Descriptor) { descriptor.Sandbox.ExtraWritableRoots[0] = "mutated" }},
		{name: "sandbox read roots", mutate: func(descriptor *Descriptor) { descriptor.Sandbox.ExtraReadRoots[0] = "mutated" }},
		{name: "provenance watch keys", mutate: func(descriptor *Descriptor) { descriptor.Provenance.WatchKeys[0].WatchID = "mutated" }},
		{name: "provenance chain", mutate: func(descriptor *Descriptor) { descriptor.Provenance.Chain[0].DeliveryID = "mutated" }},
		{name: "config tool output limits", mutate: func(descriptor *Descriptor) {
			descriptor.Config.ToolOutputLimits["read_file"] = schema.ToolOutputLimit{MaxChars: 999}
		}},
		{name: "config skills dirs", mutate: func(descriptor *Descriptor) { descriptor.Config.SkillsDirs[0] = "mutated" }},
		{name: "config loop detection", mutate: func(descriptor *Descriptor) { *descriptor.Config.EnableLoopDetection = true }},
		{name: "config model fallbacks", mutate: func(descriptor *Descriptor) { descriptor.Config.ModelFallbacks[0] = "mutated" }},
		{name: "config sandbox network", mutate: func(descriptor *Descriptor) { *descriptor.Config.SandboxNet = false }},
	}
	paths := []struct {
		name  string
		apply func(Event) (State, error)
	}{
		{
			name: "Apply",
			apply: func(event Event) (State, error) {
				state := make(State)
				return state, Apply(state, event)
			},
		},
		{
			name: "Fold",
			apply: func(event Event) (State, error) {
				return Fold([]Event{event})
			},
		},
	}

	for _, path := range paths {
		for _, mutation := range mutations {
			t.Run(path.name+"/"+mutation.name, func(t *testing.T) {
				event := createdEventWithReferenceDescriptor("dlg_alpha")
				state, err := path.apply(event)
				if err != nil {
					t.Fatalf("accept created event: %v", err)
				}
				before := stateJSON(t, state)
				beforeRevision := state["dlg_alpha"].ProjectionRevision

				mutation.mutate(&event.Created.Descriptor)

				if got := stateJSON(t, state); got != before {
					t.Fatalf("accepted state changed after caller mutated %s:\n got %s\nwant %s", mutation.name, got, before)
				}
				if got := state["dlg_alpha"].ProjectionRevision; got != beforeRevision {
					t.Fatalf("projection revision = %d, want unchanged %d", got, beforeRevision)
				}
			})
		}
	}
}

func TestApplyRejectsInvalidToolNameCeiling(t *testing.T) {
	tests := []struct {
		name       string
		ceiling    []string
		resultTool string
		want       string
	}{
		{name: "empty", want: "ceiling is empty"},
		{name: "empty name", ceiling: []string{"", "communicate"}, want: "empty name"},
		{name: "wildcard", ceiling: []string{"*", "communicate"}, want: "wildcard"},
		{name: "duplicate", ceiling: []string{"communicate", "communicate"}, want: "duplicate"},
		{name: "unsorted", ceiling: []string{"shell", "communicate"}, want: "not sorted"},
		{name: "missing default result tool", ceiling: []string{"shell"}, want: `omits result tool "communicate"`},
		{name: "missing configured result tool", ceiling: []string{"communicate"}, resultTool: "report", want: `omits result tool "report"`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			event := createdEvent("dlg_alpha", "")
			event.Seq = 1
			event.Created.Descriptor.ToolNameCeiling = tc.ceiling
			event.Created.Descriptor.Config.ResultToolName = tc.resultTool
			err := Apply(make(State), event)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Apply error = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestApplyValidatesSandboxConfigProjection(t *testing.T) {
	trueValue := true
	alsoTrueValue := true
	falseValue := false
	tests := []struct {
		name    string
		sandbox *SandboxSnapshot
		mode    string
		network *bool
		wantErr string
	}{
		{name: "no sandbox has empty config projection"},
		{name: "matching mode", sandbox: &SandboxSnapshot{Mode: "read-only"}, mode: "read-only"},
		{name: "matching mode and network", sandbox: &SandboxSnapshot{Mode: "workspace-write", Network: &trueValue}, mode: "workspace-write", network: &alsoTrueValue},
		{name: "nil snapshot with mode", mode: "read-only", wantErr: "sandbox snapshot is nil"},
		{name: "nil snapshot with network", network: &falseValue, wantErr: "sandbox snapshot is nil"},
		{name: "snapshot with empty projection", sandbox: &SandboxSnapshot{}, wantErr: "sandbox snapshot requires a config projection"},
		{name: "mode mismatch", sandbox: &SandboxSnapshot{Mode: "workspace-write"}, mode: "read-only", wantErr: "sandbox mode"},
		{name: "snapshot network missing", sandbox: &SandboxSnapshot{Mode: "read-only"}, mode: "read-only", network: &trueValue, wantErr: "sandbox network"},
		{name: "config network missing", sandbox: &SandboxSnapshot{Mode: "read-only", Network: &trueValue}, mode: "read-only", wantErr: "sandbox network"},
		{name: "network value mismatch", sandbox: &SandboxSnapshot{Mode: "read-only", Network: &trueValue}, mode: "read-only", network: &falseValue, wantErr: "sandbox network"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			event := createdEvent("dlg_alpha", "")
			event.Seq = 1
			event.Created.Descriptor.Sandbox = tc.sandbox
			event.Created.Descriptor.Config.Sandbox = tc.mode
			event.Created.Descriptor.Config.SandboxNet = tc.network
			err := Apply(make(State), event)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("Apply matching sandbox projection: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Apply error = %v, want %q", err, tc.wantErr)
			}
		})
	}
}

func TestApplyRejectsIncoherentTypedExhaustion(t *testing.T) {
	trueValue := true
	falseValue := false
	tests := []struct {
		name    string
		outcome Outcome
		want    string
	}{
		{name: "metadata on completed", outcome: Outcome{Status: OutcomeCompleted, ExhaustionBudget: ExhaustionBudgetTurns}, want: "non-exhausted"},
		{name: "missing limit", outcome: Outcome{Status: OutcomeExhausted, Reason: "turn_budget_exhausted", ExhaustionBudget: ExhaustionBudgetTurns, Resumable: &falseValue}, want: "limit"},
		{name: "missing resumability", outcome: Outcome{Status: OutcomeExhausted, Reason: "turn_budget_exhausted", ExhaustionBudget: ExhaustionBudgetTurns, ExhaustionLimit: 4}, want: "resumability"},
		{name: "turn marked resumable", outcome: Outcome{Status: OutcomeExhausted, Reason: "turn_budget_exhausted", ExhaustionBudget: ExhaustionBudgetTurns, ExhaustionLimit: 4, Resumable: &trueValue}, want: "turn exhaustion is resumable"},
		{name: "tool round marked terminal", outcome: Outcome{Status: OutcomeExhausted, Reason: "tool_round_budget_exhausted", ExhaustionBudget: ExhaustionBudgetToolRounds, ExhaustionLimit: 4, Resumable: &falseValue}, want: "tool-round exhaustion is not resumable"},
		{name: "server continuation marked terminal", outcome: Outcome{Status: OutcomeExhausted, Reason: "server_continuation_budget_exhausted", ExhaustionBudget: ExhaustionBudgetServerContinuations, ExhaustionLimit: 4, Resumable: &falseValue}, want: "server-continuation exhaustion is not resumable"},
		{name: "server continuation reason mismatch", outcome: Outcome{Status: OutcomeExhausted, Reason: "wrong", ExhaustionBudget: ExhaustionBudgetServerContinuations, ExhaustionLimit: 4, Resumable: &trueValue}, want: "server-continuation exhaustion reason"},
		{name: "reason mismatch", outcome: Outcome{Status: OutcomeExhausted, Reason: "wrong", ExhaustionBudget: ExhaustionBudgetTurns, ExhaustionLimit: 4, Resumable: &falseValue}, want: "reason"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			state := applyEvents(t,
				createdEvent("dlg_alpha", ""),
				startedEvent("dlg_alpha", 1, TriggerOwnerInput),
				preparedEvent("dlg_alpha", 1, TerminalPacket{Kind: PacketTerminalError, Message: json.RawMessage(`"exhausted"`)}),
			)
			event := finishedEvent("dlg_alpha", 1, test.outcome.Status, DispositionTerminalError, "dlg_alpha/delivery/1", nil)
			event.RunFinished.Outcome = test.outcome
			event.RunFinished.Outcome.EndedAt = time.Unix(40, 0).UTC()
			if err := Apply(state, event); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("Apply error = %v, want %q", err, test.want)
			}
		})
	}
}

func TestApplyStoppedDeliverySuppressesCoveredOwnerWithoutDelivery(t *testing.T) {
	state := applyEvents(t,
		createdEvent("dlg_parent", ""),
		createdEvent("dlg_child", "dlg_parent"),
		startedEvent("dlg_child", 1, TriggerOwnerInput),
		stopRequestedEvent("dlg_parent"),
	)
	packet := stoppedPacket()
	packet.Message = json.RawMessage(`not-json`)

	if err := Apply(state, finishedEvent("dlg_child", 1, OutcomeStopped, DispositionTerminalError, "", packet)); err != nil {
		t.Fatalf("Apply covered stopped finish: %v", err)
	}
	child := state["dlg_child"]
	if child.CurrentRunOpen || child.LatestOutcome == nil || child.LatestOutcome.Status != OutcomeStopped {
		t.Fatalf("covered child = %#v, want closed stopped run", child)
	}
	if len(child.PendingDeliveries) != 0 {
		t.Fatalf("covered child deliveries = %#v, want suppressed", child.PendingDeliveries)
	}
}

func TestFoldUsesOneAggregatePerDelegate(t *testing.T) {
	events := sequence(
		createdEvent("dlg_alpha", ""),
		startedEvent("dlg_alpha", 1, TriggerOwnerInput),
		preparedEvent("dlg_alpha", 1, reportedPacket("first")),
		finishedEvent("dlg_alpha", 1, OutcomeCompleted, DispositionReported, "dlg_alpha/delivery/1", nil),
		startedEvent("dlg_alpha", 2, TriggerOwnerInput),
	)

	state, err := Fold(events)
	if err != nil {
		t.Fatalf("Fold: %v", err)
	}
	if len(state) != 1 {
		t.Fatalf("delegate aggregates = %d, want 1", len(state))
	}
	got := state["dlg_alpha"]
	if got == nil || got.Generation != 2 || got.Phase != PhaseRunning {
		t.Fatalf("aggregate = %#v, want generation 2 running", got)
	}
}

func TestApplyRejectsStaleGeneration(t *testing.T) {
	state := applyEvents(t,
		createdEvent("dlg_alpha", ""),
		startedEvent("dlg_alpha", 1, TriggerOwnerInput),
	)
	want := stateJSON(t, state)

	err := Apply(state, finishedEvent("dlg_alpha", 2, OutcomeCompleted, DispositionReported, "", nil))
	if err == nil || !strings.Contains(err.Error(), "generation 2") {
		t.Fatalf("Apply stale generation error = %v", err)
	}
	if got := stateJSON(t, state); got != want {
		t.Fatalf("state mutated after stale generation:\n got %s\nwant %s", got, want)
	}
}

// A wake admitted while the delegate's successor run is open is newer evidence
// than the generation before that run, so its release names that settled
// generation. The open generation stays outside the record: a stop that settles
// it afterwards is newer evidence still, and its quiet must stand.
func TestApplyAttentionHoldReleasedNamesThePrecedingSettledGeneration(t *testing.T) {
	state := applyEvents(t,
		createdEvent("dlg_alpha", ""),
		startedEvent("dlg_alpha", 1, TriggerOwnerInput),
		finishedEvent("dlg_alpha", 1, OutcomeCompleted, DispositionTerminalError, "dlg_alpha/delivery/1", stoppedPacket()),
		startedEvent("dlg_alpha", 2, TriggerAttention),
	)
	release := func(generation uint64) error {
		return Apply(state, Event{
			Kind:                  EventDelegateAttentionHoldReleased,
			DelegateID:            "dlg_alpha",
			AttentionHoldReleased: &AttentionHoldReleased{Generation: generation},
		})
	}
	if got := state["dlg_alpha"]; got.Generation != 2 || !got.CurrentRunOpen {
		t.Fatalf("premise broken: generation %d open = %t, want generation 2 open", got.Generation, got.CurrentRunOpen)
	}
	if err := release(0); err == nil {
		t.Fatal("a release naming no generation was accepted")
	}
	if err := release(2); err == nil {
		t.Fatal("a release named the open generation: the stop that settles it afterwards would lose its quiet")
	}
	if err := release(1); err != nil {
		t.Fatalf("release the settled generation the open run supersedes: %v", err)
	}
	if got := state["dlg_alpha"].AttentionHoldReleasedGeneration; got != 1 {
		t.Fatalf("released generation = %d, want 1", got)
	}

	// A delivery's claim carries the generation it was admitted in, and a
	// successor run can settle before its acknowledgment lands. The release then
	// names a settled generation behind the newest one, which is accepted: the
	// monotone field keeps the newer stop's quiet outside the record, and only a
	// release newer than the settled generation is refused.
	reported := reportedPacket("done")
	if err := Apply(state, finishedEvent("dlg_alpha", 2, OutcomeCompleted, DispositionReported, "dlg_alpha/delivery/2", &reported)); err != nil {
		t.Fatalf("settle generation 2: %v", err)
	}
	if got := state["dlg_alpha"].SettledGeneration(); got != 2 {
		t.Fatalf("premise broken: settled generation %d, want 2", got)
	}
	if err := release(1); err != nil {
		t.Fatalf("release the settled generation a delivery was admitted in after generation 2 settled: %v", err)
	}
	if got := state["dlg_alpha"].AttentionHoldReleasedGeneration; got != 1 {
		t.Fatalf("released generation = %d, want 1: a replayed older release moved the floor", got)
	}
	if err := release(3); err == nil {
		t.Fatal("a release newer than the settled generation was accepted")
	}
	if err := release(2); err != nil {
		t.Fatalf("release the newest settled generation: %v", err)
	}
	if got := state["dlg_alpha"].AttentionHoldReleasedGeneration; got != 2 {
		t.Fatalf("released generation = %d, want 2", got)
	}

	// A delegate with no settled generation has no quiet a wake can release.
	never := applyEvents(t, createdEvent("dlg_beta", ""))
	if err := Apply(never, Event{
		Kind:                  EventDelegateAttentionHoldReleased,
		DelegateID:            "dlg_beta",
		AttentionHoldReleased: &AttentionHoldReleased{Generation: 1},
	}); err == nil {
		t.Fatal("a release on a delegate with no settled generation was accepted")
	}
}

func TestApplyStopWinsOverPreparedNormalFinish(t *testing.T) {
	state := applyEvents(t,
		createdEvent("dlg_alpha", ""),
		startedEvent("dlg_alpha", 1, TriggerOwnerInput),
		preparedEvent("dlg_alpha", 1, reportedPacket("normal result")),
		stopRequestedEvent("dlg_alpha"),
	)
	event := finishedEvent("dlg_alpha", 1, OutcomeCompleted, DispositionReported, "dlg_alpha/delivery/1", nil)
	event.RunFinished.Outcome.Reason = "normal_completion"
	if err := Apply(state, event); err != nil {
		t.Fatalf("Apply finish after stop: %v", err)
	}

	got := state["dlg_alpha"]
	if got.Phase != PhaseStopping || got.CurrentRunOpen {
		t.Fatalf("aggregate phase/open = %s/%t, want stopping/false", got.Phase, got.CurrentRunOpen)
	}
	if got.LatestOutcome == nil || got.LatestOutcome.Status != OutcomeStopped || got.LatestOutcome.Reason != "stopped_by_parent" {
		t.Fatalf("latest outcome = %#v, want stopped_by_parent", got.LatestOutcome)
	}
	if got.PreparedTerminal == nil || string(got.PreparedTerminal.Message) != `"normal result"` {
		t.Fatalf("prepared terminal = %#v, want retained diagnostic packet", got.PreparedTerminal)
	}
}

func TestApplyStopCompletionDiscardsInternalDeliveriesAndRetainsExternal(t *testing.T) {
	state := applyEvents(t,
		createdEvent("dlg_parent", ""),
		Event{Kind: EventDelegateAttentionChanged, DelegateID: "dlg_parent", AttentionChanged: &DelegateAttentionChanged{NeedsAttention: true}},
		startedEvent("dlg_parent", 1, TriggerOwnerInput),
		preparedEvent("dlg_parent", 1, reportedPacket("for root")),
		finishedEvent("dlg_parent", 1, OutcomeCompleted, DispositionReported, "dlg_parent/delivery/1", nil),
		createdEvent("dlg_child", "dlg_parent"),
		Event{Kind: EventDelegateAttentionChanged, DelegateID: "dlg_child", AttentionChanged: &DelegateAttentionChanged{NeedsAttention: true}},
		startedEvent("dlg_child", 1, TriggerOwnerInput),
		preparedEvent("dlg_child", 1, reportedPacket("for parent")),
		finishedEvent("dlg_child", 1, OutcomeCompleted, DispositionReported, "dlg_child/delivery/1", nil),
		stopRequestedEvent("dlg_parent"),
	)
	if state["dlg_parent"].NeedsAttention || state["dlg_child"].NeedsAttention {
		t.Fatalf("subtree stop request retained attention: parent=%t child=%t", state["dlg_parent"].NeedsAttention, state["dlg_child"].NeedsAttention)
	}
	requestSeq := state["dlg_parent"].PendingStopSeq
	if err := Apply(state, Event{
		Kind:                 EventDelegateSubtreeStopCompleted,
		DelegateID:           "dlg_parent",
		SubtreeStopCompleted: &SubtreeStopCompleted{RequestSeq: requestSeq},
	}); err != nil {
		t.Fatalf("Apply stop completion: %v", err)
	}

	if got := state["dlg_parent"].PendingDeliveries; len(got) != 1 || got[0].DeliveryID != "dlg_parent/delivery/1" {
		t.Fatalf("external deliveries = %#v, want parent delivery retained", got)
	}
	if got := state["dlg_child"].PendingDeliveries; len(got) != 0 {
		t.Fatalf("internal deliveries = %#v, want discarded", got)
	}
	if state["dlg_parent"].NeedsAttention || state["dlg_child"].NeedsAttention {
		t.Fatalf("subtree stop completion retained attention: parent=%t child=%t", state["dlg_parent"].NeedsAttention, state["dlg_child"].NeedsAttention)
	}
}

func TestApplyResumabilityClosureIsMonotonic(t *testing.T) {
	state := applyEvents(t,
		createdEvent("dlg_alpha", ""),
		Event{Kind: EventDelegateAttentionChanged, DelegateID: "dlg_alpha", AttentionChanged: &DelegateAttentionChanged{NeedsAttention: true}},
		createdEvent("dlg_child", "dlg_alpha"),
		Event{Kind: EventDelegateAttentionChanged, DelegateID: "dlg_child", AttentionChanged: &DelegateAttentionChanged{NeedsAttention: true}},
	)
	childRevision := state["dlg_child"].ProjectionRevision
	if err := Apply(state, Event{
		Kind:               EventDelegateResumabilityClosed,
		DelegateID:         "dlg_alpha",
		ResumabilityClosed: &ResumabilityClosed{Reason: "isolation_disposed"},
	}); err != nil {
		t.Fatalf("Apply first closure: %v", err)
	}
	if state["dlg_alpha"].NeedsAttention || state["dlg_child"].NeedsAttention {
		t.Fatalf("resumability closure retained attention: parent=%t child=%t", state["dlg_alpha"].NeedsAttention, state["dlg_child"].NeedsAttention)
	}
	if got := state["dlg_child"].ProjectionRevision; got != childRevision+1 {
		t.Fatalf("descendant projection revision = %d, want %d", got, childRevision+1)
	}
	want := stateJSON(t, state)
	err := Apply(state, Event{
		Kind:               EventDelegateResumabilityClosed,
		DelegateID:         "dlg_alpha",
		ResumabilityClosed: &ResumabilityClosed{Reason: "different_reason"},
	})
	if err == nil || !strings.Contains(err.Error(), "already closed") {
		t.Fatalf("Apply second closure error = %v, want monotonic refusal", err)
	}
	if got := stateJSON(t, state); got != want {
		t.Fatalf("state mutated after second closure:\n got %s\nwant %s", got, want)
	}
}

// TestFoldClosedPhaseIsNeverResumable pins the invariant retirement's owner
// scan relies on when it drops its own closed-phase guard: every transition
// into PhaseClosed requires Resumable false, so Resumable alone proves a
// delegate is not closed.
func TestFoldClosedPhaseIsNeverResumable(t *testing.T) {
	t.Parallel()
	closedResumability := func(id string) Event {
		return Event{
			Kind:               EventDelegateResumabilityClosed,
			DelegateID:         id,
			ResumabilityClosed: &ResumabilityClosed{Reason: "test-closure"},
		}
	}
	nonResumableCreated := func(id string) Event {
		event := createdEvent(id, "")
		event.Created.Descriptor.Resumable = false
		return event
	}
	assertInvariant := func(name string, state State) {
		t.Helper()
		for id, aggregate := range state {
			if aggregate != nil && aggregate.Phase == PhaseClosed && aggregate.Resumable {
				t.Fatalf("%s: delegate %q is closed and resumable", name, id)
			}
		}
	}

	assertInvariant("created not resumable", applyEvents(t, nonResumableCreated("dlg_alpha")))
	assertInvariant("closed while idle", applyEvents(t,
		createdEvent("dlg_alpha", ""),
		closedResumability("dlg_alpha"),
	))
	assertInvariant("closed while running then finished", applyEvents(t,
		createdEvent("dlg_alpha", ""),
		startedEvent("dlg_alpha", 1, TriggerInitial),
		closedResumability("dlg_alpha"),
		preparedEvent("dlg_alpha", 1, reportedPacket("done")),
		finishedEvent("dlg_alpha", 1, OutcomeCompleted, DispositionReported, "dlg_alpha/delivery/1", nil),
	))

	stopped := applyEvents(t,
		createdEvent("dlg_alpha", ""),
		closedResumability("dlg_alpha"),
		stopRequestedEvent("dlg_alpha"),
	)
	assertInvariant("subtree stop requested after closure", stopped)
	if err := Apply(stopped, Event{
		Kind:                 EventDelegateSubtreeStopCompleted,
		DelegateID:           "dlg_alpha",
		SubtreeStopCompleted: &SubtreeStopCompleted{RequestSeq: stopped["dlg_alpha"].PendingStopSeq},
	}); err != nil {
		t.Fatalf("Apply subtree stop completion: %v", err)
	}
	assertInvariant("subtree stop completed after closure", stopped)

	resumable := applyEvents(t,
		createdEvent("dlg_alpha", ""),
		startedEvent("dlg_alpha", 1, TriggerInitial),
		preparedEvent("dlg_alpha", 1, reportedPacket("done")),
		finishedEvent("dlg_alpha", 1, OutcomeCompleted, DispositionReported, "dlg_alpha/delivery/1", nil),
	)
	assertInvariant("resumable finished", resumable)
	if aggregate := resumable["dlg_alpha"]; !aggregate.Resumable || aggregate.Phase != PhaseIdle {
		t.Fatalf("resumable finish = resumable:%t phase:%s, want resumable idle", aggregate.Resumable, aggregate.Phase)
	}
}

func TestApplyKeepsTwoUnacknowledgedDeliveriesInOrder(t *testing.T) {
	state := applyEvents(t,
		createdEvent("dlg_alpha", ""),
		startedEvent("dlg_alpha", 1, TriggerOwnerInput),
		preparedEvent("dlg_alpha", 1, reportedPacket("first")),
		finishedEvent("dlg_alpha", 1, OutcomeCompleted, DispositionReported, "dlg_alpha/delivery/1", nil),
		startedEvent("dlg_alpha", 2, TriggerOwnerInput),
		preparedEvent("dlg_alpha", 2, reportedPacket("second")),
		finishedEvent("dlg_alpha", 2, OutcomeCompleted, DispositionReported, "dlg_alpha/delivery/2", nil),
	)

	got := state["dlg_alpha"].PendingDeliveries
	if len(got) != 2 || got[0].DeliveryID != "dlg_alpha/delivery/1" || got[1].DeliveryID != "dlg_alpha/delivery/2" {
		t.Fatalf("pending deliveries = %#v, want generation order", got)
	}
}

func TestApplyAllowsDisjointPendingStopSequences(t *testing.T) {
	state := applyEvents(t,
		createdEvent("dlg_alpha", ""),
		createdEvent("dlg_beta", ""),
		stopRequestedEvent("dlg_alpha"),
	)
	alphaSeq := state["dlg_alpha"].PendingStopSeq

	secondStop := stopRequestedEvent("dlg_beta")
	secondStop.Seq = 4
	if err := Apply(state, secondStop); err != nil {
		t.Fatalf("disjoint stop error = %v, want the second root admitted", err)
	}
	if got := state["dlg_alpha"].PendingStopSeq; got != alphaSeq {
		t.Fatalf("alpha pending stop = %d, want the original %d", got, alphaSeq)
	}
	if got := state["dlg_beta"].PendingStopSeq; got != 4 {
		t.Fatalf("beta pending stop = %d, want 4", got)
	}

	// A completion clears only the subtree that named its sequence.
	if err := Apply(state, Event{
		Kind:                 EventDelegateSubtreeStopCompleted,
		DelegateID:           "dlg_alpha",
		SubtreeStopCompleted: &SubtreeStopCompleted{RequestSeq: alphaSeq},
	}); err != nil {
		t.Fatalf("complete alpha stop: %v", err)
	}
	if got := state["dlg_alpha"].PendingStopSeq; got != 0 {
		t.Fatalf("alpha pending stop after completion = %d, want cleared", got)
	}
	if got := state["dlg_beta"].PendingStopSeq; got != 4 {
		t.Fatalf("beta pending stop after alpha completion = %d, want 4", got)
	}
	if phase := state["dlg_beta"].Phase; phase != PhaseStopping {
		t.Fatalf("beta phase = %s, want stopping while its fence pends", phase)
	}

	// The same target still rejects a second stop while its fence pends.
	want := stateJSON(t, state)
	retry := stopRequestedEvent("dlg_beta")
	retry.Seq = 5
	err := Apply(state, retry)
	if err == nil || !strings.Contains(err.Error(), "pending subtree stop") {
		t.Fatalf("second beta stop error = %v, want one-pending-stop refusal", err)
	}
	if got := stateJSON(t, state); got != want {
		t.Fatalf("state mutated after second beta stop:\n got %s\nwant %s", got, want)
	}
}

func TestApplyRejectsAStopInsideAPendingStopSubtree(t *testing.T) {
	state := applyEvents(t,
		createdEvent("dlg_parent", ""),
		createdEvent("dlg_child", "dlg_parent"),
		stopRequestedEvent("dlg_parent"),
	)
	want := stateJSON(t, state)

	childStop := stopRequestedEvent("dlg_child")
	childStop.Seq = 4
	err := Apply(state, childStop)
	if err == nil || !strings.Contains(err.Error(), "pending subtree stop") {
		t.Fatalf("child stop error = %v, want the parent's pending subtree to refuse it", err)
	}
	if got := stateJSON(t, state); got != want {
		t.Fatalf("state mutated after child stop:\n got %s\nwant %s", got, want)
	}
}

func TestApplyProjectionRevisionIncrementsOnlyAffectedDelegate(t *testing.T) {
	state := applyEvents(t,
		createdEvent("dlg_parent", ""),
		createdEvent("dlg_child", "dlg_parent"),
		createdEvent("dlg_other", ""),
	)
	attentionRevision := state["dlg_other"].ProjectionRevision
	for _, tc := range []struct {
		name           string
		needsAttention bool
		wantRevision   uint64
	}{
		{name: "false to true", needsAttention: true, wantRevision: attentionRevision + 1},
		{name: "repeated true", needsAttention: true, wantRevision: attentionRevision + 1},
		{name: "true to false", needsAttention: false, wantRevision: attentionRevision + 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := Apply(state, Event{
				Kind:             EventDelegateAttentionChanged,
				DelegateID:       "dlg_other",
				AttentionChanged: &DelegateAttentionChanged{NeedsAttention: tc.needsAttention},
			}); err != nil {
				t.Fatalf("Apply attention change: %v", err)
			}
			if got := state["dlg_other"].NeedsAttention; got != tc.needsAttention {
				t.Fatalf("needs attention = %t, want %t", got, tc.needsAttention)
			}
			if got := state["dlg_other"].ProjectionRevision; got != tc.wantRevision {
				t.Fatalf("attention revision = %d, want %d", got, tc.wantRevision)
			}
		})
	}
	beforeParent := state["dlg_parent"].ProjectionRevision
	beforeChild := state["dlg_child"].ProjectionRevision
	beforeOther := state["dlg_other"].ProjectionRevision

	stop := stopRequestedEvent("dlg_parent")
	stop.Seq = 4
	if err := Apply(state, stop); err != nil {
		t.Fatalf("Apply stop request: %v", err)
	}
	if got := state["dlg_parent"].ProjectionRevision; got != beforeParent+1 {
		t.Fatalf("parent revision = %d, want %d", got, beforeParent+1)
	}
	if got := state["dlg_child"].ProjectionRevision; got != beforeChild+1 {
		t.Fatalf("child revision = %d, want %d", got, beforeChild+1)
	}
	if got := state["dlg_other"].ProjectionRevision; got != beforeOther {
		t.Fatalf("unaffected revision = %d, want %d", got, beforeOther)
	}
}

func TestFoldReconstructsProjectionRevisionAcrossRestart(t *testing.T) {
	events := sequence(
		createdEvent("dlg_alpha", ""),
		startedEvent("dlg_alpha", 1, TriggerOwnerInput),
		preparedEvent("dlg_alpha", 1, reportedPacket("done")),
		finishedEvent("dlg_alpha", 1, OutcomeCompleted, DispositionReported, "dlg_alpha/delivery/1", nil),
	)
	want, err := Fold(events)
	if err != nil {
		t.Fatalf("first Fold: %v", err)
	}
	got, err := Fold(events)
	if err != nil {
		t.Fatalf("restart Fold: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("restart state differs:\n got %#v\nwant %#v", got, want)
	}
	if got["dlg_alpha"].ProjectionRevision != 4 {
		t.Fatalf("projection revision = %d, want 4", got["dlg_alpha"].ProjectionRevision)
	}
}

func TestApplyRunOpenDistinguishesUnfinishedAndSettledStopping(t *testing.T) {
	state := applyEvents(t,
		createdEvent("dlg_alpha", ""),
		startedEvent("dlg_alpha", 1, TriggerOwnerInput),
		stopRequestedEvent("dlg_alpha"),
	)
	if !state["dlg_alpha"].CurrentRunOpen {
		t.Fatal("current run is closed before exact finish")
	}
	requestSeq := state["dlg_alpha"].PendingStopSeq
	if err := Apply(state, finishedEvent("dlg_alpha", 1, OutcomeStopped, DispositionTerminalError, "dlg_alpha/delivery/1", stoppedPacket())); err != nil {
		t.Fatalf("Apply stopped finish: %v", err)
	}
	if state["dlg_alpha"].CurrentRunOpen {
		t.Fatal("current run remains open after exact finish")
	}
	if state["dlg_alpha"].Phase != PhaseStopping {
		t.Fatalf("phase = %s, want stopping until stop completion", state["dlg_alpha"].Phase)
	}
	if err := Apply(state, Event{
		Kind:                 EventDelegateSubtreeStopCompleted,
		DelegateID:           "dlg_alpha",
		SubtreeStopCompleted: &SubtreeStopCompleted{RequestSeq: requestSeq},
	}); err != nil {
		t.Fatalf("Apply stop completion: %v", err)
	}
	if state["dlg_alpha"].Phase != PhaseIdle {
		t.Fatalf("phase = %s, want idle after stop completion", state["dlg_alpha"].Phase)
	}
}

func sequence(events ...Event) []Event {
	for i := range events {
		events[i].Seq = uint64(i + 1)
	}
	return events
}

func applyEvents(t *testing.T, events ...Event) State {
	t.Helper()
	state := make(State)
	for i := range events {
		if events[i].Seq == 0 {
			events[i].Seq = uint64(i + 1)
		}
		if err := Apply(state, events[i]); err != nil {
			t.Fatalf("Apply event %d (%s): %v", i+1, events[i].Kind, err)
		}
	}
	return state
}

func createdEvent(id, parentID string) Event {
	return Event{
		Kind:       EventDelegateCreated,
		DelegateID: id,
		Created:    &DelegateCreated{Descriptor: testDescriptor(id, parentID)},
	}
}

// Descriptor.Name is a display label set once at creation. A journal written
// before the field existed must fold with the zero name — which renders as
// absent — and a named descriptor must round-trip through the same envelope.
func TestDescriptorNameRoundTripAndLegacyTolerance(t *testing.T) {
	path := filepath.Join(t.TempDir(), "delegates.jsonl")
	store, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	named := createdEvent("dlg_named", "")
	named.Seq = 1
	named.Created.Descriptor.Name = "label-roundtrip"
	if _, _, err := store.AppendBatch(make(State), []Event{named}); err != nil {
		_ = store.Close()
		t.Fatalf("AppendBatch: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	events, err := ReadEvents(path)
	if err != nil {
		t.Fatalf("ReadEvents: %v", err)
	}
	state, err := Fold(events)
	if err != nil {
		t.Fatalf("Fold: %v", err)
	}
	if got := state["dlg_named"].Descriptor.Name; got != "label-roundtrip" {
		t.Fatalf("folded descriptor name = %q, want label-roundtrip", got)
	}

	// A legacy record whose descriptor lacks the name key folds to the zero
	// value, and the zero value serializes as absent.
	legacyPath := filepath.Join(t.TempDir(), "delegates.jsonl")
	legacy := "{\"version\":1}\n" +
		"{\"events\":[{\"kind\":\"delegate_created\",\"seq\":1,\"delegate_id\":\"dlg_legacy\"," +
		"\"created\":{\"descriptor\":{\"child_session_id\":\"child_legacy\",\"transcript_ref\":\"local:child_legacy\"," +
		"\"owner_session_id\":\"root\",\"task\":\"legacy task\",\"agent_type\":\"general\"," +
		"\"tool_name_ceiling\":[\"communicate\"],\"resumable\":true}}}]}\n"
	if err := os.WriteFile(legacyPath, []byte(legacy), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	legacyEvents, err := ReadEvents(legacyPath)
	if err != nil {
		t.Fatalf("ReadEvents legacy: %v", err)
	}
	legacyState, err := Fold(legacyEvents)
	if err != nil {
		t.Fatalf("Fold legacy: %v", err)
	}
	aggregate := legacyState["dlg_legacy"]
	if aggregate == nil {
		t.Fatal("legacy delegate missing from folded state")
	}
	if got := aggregate.Descriptor.Name; got != "" {
		t.Fatalf("legacy descriptor name = %q, want empty", got)
	}
	encoded, err := json.Marshal(aggregate.Descriptor)
	if err != nil {
		t.Fatalf("marshal legacy descriptor: %v", err)
	}
	if strings.Contains(string(encoded), "\"name\"") {
		t.Fatalf("zero name serialized as present: %s", encoded)
	}
}

// Descriptor result schemas are accepted only when valid draft 2020-12
// documents within untrusted bounds, and serialize to their marshaled bytes.
func TestDescriptorAcceptResultSchema(t *testing.T) {
	t.Parallel()
	valid := map[string]any{
		"type": "object",
		"$defs": map[string]any{
			"row": map[string]any{"type": "string"},
		},
		"properties": map[string]any{
			"rows": map[string]any{"type": "array", "items": map[string]any{"$ref": "#/$defs/row"}},
		},
	}
	validBytes, err := json.Marshal(valid)
	if err != nil {
		t.Fatalf("marshal valid schema: %v", err)
	}
	for _, tc := range []struct {
		name   string
		schema map[string]any
		want   json.RawMessage
	}{
		{name: "nil schema returns no bytes"},
		{name: "empty schema returns no bytes", schema: map[string]any{}},
		{name: "valid schema returns marshaled bytes", schema: valid, want: validBytes},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := AcceptResultSchema(tc.schema)
			if err != nil {
				t.Fatalf("AcceptResultSchema: %v", err)
			}
			if tc.want == nil {
				if got != nil {
					t.Fatalf("AcceptResultSchema = %s, want nil", got)
				}
				return
			}
			if !bytes.Equal(got, tc.want) {
				t.Fatalf("AcceptResultSchema = %s, want %s", got, tc.want)
			}
		})
	}
	secret := filepath.Join(t.TempDir(), "secret.json")
	oversized := strings.Repeat("x", llm.MaxUntrustedSchemaBytes)
	deep := map[string]any{"type": "string"}
	for range llm.MaxUntrustedSchemaDepth + 2 {
		deep = map[string]any{"not": deep}
	}
	for _, tc := range []struct {
		name   string
		schema map[string]any
		want   error
		forbid error
	}{
		{
			name: "invalid document rejected before closed compiler",
			schema: map[string]any{
				"type":       "object",
				"$ref":       "file://" + secret,
				"properties": map[string]any{"rows": "array"},
			},
			forbid: llm.ErrExternalSchemaRef,
		},
		{
			name: "oversized document rejected before byte cap",
			schema: map[string]any{
				"type":        "object",
				"description": oversized,
				"properties":  map[string]any{"rows": "array"},
			},
			forbid: llm.ErrSchemaTooLarge,
		},
		{
			name:   "schema exceeds untrusted byte cap",
			schema: map[string]any{"type": "object", "description": oversized},
			want:   llm.ErrSchemaTooLarge,
		},
		{
			name:   "schema exceeds untrusted depth cap",
			schema: deep,
			want:   llm.ErrSchemaTooDeep,
		},
		{
			name: "schema contains external file ref",
			schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"secret": map[string]any{"$ref": "file://" + secret},
				},
			},
			want: llm.ErrExternalSchemaRef,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := AcceptResultSchema(tc.schema)
			if err == nil {
				t.Fatal("AcceptResultSchema succeeded, want error")
			}
			if tc.want != nil && !errors.Is(err, tc.want) {
				t.Fatalf("AcceptResultSchema error = %v, want errors.Is(%v)", err, tc.want)
			}
			if tc.forbid != nil && errors.Is(err, tc.forbid) {
				t.Fatalf("AcceptResultSchema error = %v, must not match %v", err, tc.forbid)
			}
			if got != nil {
				t.Fatalf("AcceptResultSchema = %s after rejection, want nil", got)
			}
		})
	}
}

func TestDescriptorRestoresResultSchema(t *testing.T) {
	t.Parallel()
	accepted, err := AcceptResultSchema(map[string]any{
		"type":     "object",
		"required": []any{"answer"},
	})
	if err != nil {
		t.Fatalf("AcceptResultSchema: %v", err)
	}
	tests := []struct {
		name    string
		raw     json.RawMessage
		want    map[string]any
		invalid bool
	}{
		{name: "absent", raw: nil, want: nil},
		{name: "empty object", raw: json.RawMessage(`{}`), want: map[string]any{}},
		{name: "object", raw: accepted, want: map[string]any{
			"type":     "object",
			"required": []any{"answer"},
		}},
		{name: "null", raw: json.RawMessage(`null`), want: nil},
		{name: "non-object JSON", raw: json.RawMessage(`[]`), invalid: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			descriptor := Descriptor{ResultSchema: tc.raw}
			got, err := descriptor.RestoreResultSchema()
			if tc.invalid {
				if err == nil {
					t.Fatal("RestoreResultSchema accepted an invalid committed result schema")
				}
				if got != nil {
					t.Fatalf("RestoreResultSchema returned %#v alongside %v", got, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("RestoreResultSchema: %v", err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("RestoreResultSchema = %#v, want %#v", got, tc.want)
			}
		})
	}
	t.Run("each restored schema is independent", func(t *testing.T) {
		t.Parallel()
		descriptor := Descriptor{ResultSchema: json.RawMessage(`{"type":"object"}`)}
		first, err := descriptor.RestoreResultSchema()
		if err != nil {
			t.Fatalf("RestoreResultSchema: %v", err)
		}
		first["type"] = "changed"
		second, err := descriptor.RestoreResultSchema()
		if err != nil {
			t.Fatalf("RestoreResultSchema second call: %v", err)
		}
		if second["type"] != "object" {
			t.Fatalf("second RestoreResultSchema = %#v, want the committed schema", second)
		}
	})
}

func TestStateTranscriptAuthor(t *testing.T) {
	t.Parallel()
	unknown := schema.TranscriptAuthor{Kind: schema.TranscriptAuthorUnknown}
	cleanPath := filepath.Join(t.TempDir(), "delegates.jsonl")
	cleanStore, err := Open(cleanPath)
	if err != nil {
		t.Fatalf("Open clean journal: %v", err)
	}
	if err := cleanStore.Close(); err != nil {
		t.Fatalf("Close clean journal: %v", err)
	}
	cleanEvents, err := ReadEvents(cleanPath)
	if err != nil {
		t.Fatalf("ReadEvents clean journal: %v", err)
	}
	empty, err := Fold(cleanEvents)
	if err != nil {
		t.Fatalf("Fold clean journal: %v", err)
	}
	if got := empty.TranscriptAuthor("dlg_missing", "root-logical"); got != unknown {
		t.Fatalf("missing delegate author = %+v, want unknown", got)
	}

	longName := strings.Repeat("界", activitybound.MaxLabelRunes+1)
	path := filepath.Join(t.TempDir(), "delegates.jsonl")
	store, err := Open(path)
	if err != nil {
		t.Fatalf("Open journal: %v", err)
	}
	parent := createdEvent("dlg_parent", "")
	parent.Created.Descriptor.Name = "Parent Label"
	child := createdEvent("dlg_child", "dlg_parent")
	child.Created.Descriptor.Name = longName
	if _, _, err := store.AppendBatch(make(State), []Event{parent, child}); err != nil {
		_ = store.Close()
		t.Fatalf("AppendBatch: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close journal: %v", err)
	}
	events, err := ReadEvents(path)
	if err != nil {
		t.Fatalf("ReadEvents: %v", err)
	}
	state, err := Fold(events)
	if err != nil {
		t.Fatalf("Fold: %v", err)
	}
	for id, aggregate := range state {
		if aggregate == nil {
			t.Fatalf("folded delegate %s has nil aggregate", id)
		}
	}
	wantParent := schema.TranscriptAuthor{
		Kind:           schema.TranscriptAuthorAgent,
		SessionID:      "session_dlg_parent",
		OwnerSessionID: "root-logical",
		DelegateID:     "dlg_parent",
		DelegateName:   "Parent Label",
	}
	if got := state.TranscriptAuthor("dlg_parent", "root-logical"); got != wantParent {
		t.Fatalf("root delegate author = %+v, want %+v", got, wantParent)
	}
	wantChild := schema.TranscriptAuthor{
		Kind:           schema.TranscriptAuthorAgent,
		SessionID:      "session_dlg_child",
		OwnerSessionID: "session_dlg_parent",
		DelegateID:     "dlg_child",
		DelegateName:   strings.Repeat("界", activitybound.MaxLabelRunes-1) + "…",
	}
	if got := state.TranscriptAuthor("dlg_child", "root-logical"); got != wantChild {
		t.Fatalf("child delegate author = %+v, want %+v", got, wantChild)
	}

	orphanPath := filepath.Join(t.TempDir(), "delegates.jsonl")
	orphanStore, err := Open(orphanPath)
	if err != nil {
		t.Fatalf("Open orphan journal: %v", err)
	}
	if _, _, err := orphanStore.AppendBatch(make(State), []Event{createdEvent("dlg_orphan", "dlg_missing")}); !errors.Is(err, ErrDelegateNotFound) {
		_ = orphanStore.Close()
		t.Fatalf("orphan delegate append = %v, want %v", err, ErrDelegateNotFound)
	}
	if err := orphanStore.Close(); err != nil {
		t.Fatalf("Close orphan journal: %v", err)
	}
}

func createdEventWithReferenceDescriptor(id string) Event {
	network := true
	loopDetection := false
	configNetwork := true
	descriptor := testDescriptor(id, "")
	descriptor.TaskTemplates = []task.TaskTemplate{
		{Title: "research", Prompt: "investigate", ReasoningEffort: "high", Type: "research"},
		{Title: "insert", Prompt: "preserve", Type: "verify", Insert: "parent_tasks"},
		{Title: "fix", Prompt: "implement", ReasoningEffort: "low", Type: "fix"},
	}
	descriptor.ToolNameCeiling = []string{"communicate", "shell"}
	descriptor.FrozenSkillNames = []string{"review"}
	descriptor.FrozenSkillBodies = []string{"review instructions"}
	descriptor.FrozenSkillMetadata = []schema.FrozenSkillPreload{{Name: "review", Description: "review provenance"}}
	descriptor.ResultSchema = json.RawMessage(`{"type":"alpha"}`)
	descriptor.ExplicitToolGrants = []string{"shell"}
	descriptor.Sandbox = &SandboxSnapshot{
		Mode:               "workspace-write",
		Network:            &network,
		DenylistAdd:        []string{"secret"},
		DenylistRemove:     []string{"public"},
		ExtraWritableRoots: []string{"/write"},
		ExtraReadRoots:     []string{"/read"},
	}
	descriptor.Provenance = &provenance.Causal{
		WatchKeys: []provenance.WatchKey{{WatchID: "watch", WatchGeneration: "generation"}},
		Chain:     []provenance.Entry{{Kind: "watch", DeliveryID: "delivery"}},
	}
	descriptor.Config = schema.ConfigSnapshot{
		ToolOutputLimits: map[string]schema.ToolOutputLimit{
			"read_file": {MaxChars: 100, MaxLines: 10, Strategy: schema.TruncHeadTail},
		},
		AgentName:              "reviewer",
		ReasoningEffort:        "high",
		SkillsDirs:             []string{"skills"},
		MCPConfigFiles:         []string{"mcp.json"},
		MCPInline:              []string{"inline"},
		PluginDirs:             []string{"plugins"},
		SystemPromptAppend:     []string{"append.md"},
		ShareTasksWithChildren: true,
		EnableLoopDetection:    &loopDetection,
		ModelFallbacks:         []string{"openai/fallback"},
		Sandbox:                "workspace-write",
		SandboxNet:             &configNetwork,
	}
	descriptor.SharedTaskStoreOwnerSessionID = "root_session"
	return Event{
		Kind:       EventDelegateCreated,
		Seq:        1,
		DelegateID: id,
		Created:    &DelegateCreated{Descriptor: descriptor},
	}
}

func startedEvent(id string, generation uint64, trigger RunTrigger) Event {
	return Event{
		Kind:       EventDelegateRunStarted,
		DelegateID: id,
		RunStarted: &RunStarted{
			Generation: generation,
			Trigger:    trigger,
			StartedAt:  time.Date(2026, 8, 12, 10, int(generation), 0, 0, time.UTC),
		},
	}
}

func preparedEvent(id string, generation uint64, packet TerminalPacket) Event {
	return Event{
		Kind:       EventDelegateTerminalPrepared,
		DelegateID: id,
		TerminalPrepared: &TerminalPrepared{
			Generation: generation,
			Packet:     packet,
		},
	}
}

func finishedEvent(id string, generation uint64, status OutcomeStatus, disposition RunDisposition, deliveryID string, packet *TerminalPacket) Event {
	return Event{
		Kind:       EventDelegateRunFinished,
		DelegateID: id,
		RunFinished: &RunFinished{
			Generation:  generation,
			Outcome:     Outcome{Status: status, EndedAt: time.Date(2026, 8, 12, 11, int(generation), 0, 0, time.UTC)},
			Disposition: disposition,
			DeliveryID:  deliveryID,
			Packet:      packet,
		},
	}
}

func stopRequestedEvent(id string) Event {
	return Event{
		Kind:                 EventDelegateSubtreeStopRequested,
		DelegateID:           id,
		SubtreeStopRequested: &SubtreeStopRequested{TargetDelegateID: id},
	}
}

func reportedPacket(message string) TerminalPacket {
	return TerminalPacket{
		Kind:             PacketReported,
		Message:          json.RawMessage(`"` + message + `"`),
		StructuredResult: json.RawMessage(`{"answer":true}`),
	}
}

func stoppedPacket() *TerminalPacket {
	return &TerminalPacket{
		Kind:    PacketTerminalError,
		Message: json.RawMessage(`"stopped by parent"`),
	}
}

func testDescriptor(id, parentID string) Descriptor {
	return Descriptor{
		ChildSessionID:   "session_" + id,
		TranscriptRef:    "transcript:" + id,
		OwnerSessionID:   "root_session",
		ParentDelegateID: parentID,
		Task:             "task for " + id,
		Description:      "description for " + id,
		AgentType:        "worker",
		ToolNameCeiling:  []string{"communicate"},
		Resumable:        true,
	}
}

func stateJSON(t *testing.T, state State) string {
	t.Helper()
	b, err := json.Marshal(state)
	if err != nil {
		t.Fatalf("marshal state: %v", err)
	}
	return string(b)
}

// TestApplyLeavesUntouchedAggregatesShared pins the contract
// FoldCache.Load (fold_cache.go) relies on: Apply
// may be handed a shallow maps.Clone of a state another reader still holds,
// so it must never mutate an aggregate in place. Every aggregate an event
// changes is replaced by a fresh clone, and every aggregate the event leaves
// alone keeps its pointer, so the shared prior state stays intact and the
// per-event cost scales with the aggregates the event touches.
func TestApplyLeavesUntouchedAggregatesShared(t *testing.T) {
	base := applyEvents(t,
		createdEvent("dlg_parent", ""),
		createdEvent("dlg_child", "dlg_parent"),
		createdEvent("dlg_other", ""),
		startedEvent("dlg_parent", 1, TriggerInitial),
		startedEvent("dlg_child", 1, TriggerInitial),
		startedEvent("dlg_other", 1, TriggerInitial),
		preparedEvent("dlg_child", 1, reportedPacket("done")),
		Event{Kind: EventDelegateAttentionChanged, DelegateID: "dlg_other", AttentionChanged: &DelegateAttentionChanged{NeedsAttention: true}},
	)
	stopped := applyEvents(t,
		createdEvent("dlg_parent", ""),
		createdEvent("dlg_child", "dlg_parent"),
		createdEvent("dlg_other", ""),
		startedEvent("dlg_child", 1, TriggerInitial),
		preparedEvent("dlg_child", 1, reportedPacket("done")),
		finishedEvent("dlg_child", 1, OutcomeCompleted, DispositionReported, "dlg_child/delivery/1", nil),
		Event{Kind: EventDelegateSubtreeStopRequested, DelegateID: "dlg_parent", Seq: 7, SubtreeStopRequested: &SubtreeStopRequested{TargetDelegateID: "dlg_parent"}},
	)
	tests := []struct {
		name       string
		prior      State
		event      Event
		wantShared []string
	}{
		{
			name:       "created leaves every existing aggregate shared",
			prior:      base,
			event:      createdEvent("dlg_new", "dlg_parent"),
			wantShared: []string{"dlg_parent", "dlg_child", "dlg_other"},
		},
		{
			name:       "attention change touches only its delegate",
			prior:      base,
			event:      Event{Kind: EventDelegateAttentionChanged, DelegateID: "dlg_child", AttentionChanged: &DelegateAttentionChanged{NeedsAttention: true}},
			wantShared: []string{"dlg_parent", "dlg_other"},
		},
		{
			name:       "run finished touches only its delegate",
			prior:      base,
			event:      finishedEvent("dlg_child", 1, OutcomeCompleted, DispositionReported, "dlg_child/delivery/1", nil),
			wantShared: []string{"dlg_parent", "dlg_other"},
		},
		{
			name:       "resumability closure touches the subtree",
			prior:      base,
			event:      Event{Kind: EventDelegateResumabilityClosed, DelegateID: "dlg_parent", ResumabilityClosed: &ResumabilityClosed{Reason: "isolation_disposed"}},
			wantShared: []string{"dlg_other"},
		},
		{
			name:       "subtree stop request touches the subtree",
			prior:      base,
			event:      Event{Kind: EventDelegateSubtreeStopRequested, DelegateID: "dlg_parent", Seq: 9, SubtreeStopRequested: &SubtreeStopRequested{TargetDelegateID: "dlg_parent"}},
			wantShared: []string{"dlg_other"},
		},
		{
			name:       "subtree stop completion touches the stopped subtree",
			prior:      stopped,
			event:      Event{Kind: EventDelegateSubtreeStopCompleted, DelegateID: "dlg_parent", SubtreeStopCompleted: &SubtreeStopCompleted{RequestSeq: 7}},
			wantShared: []string{"dlg_other"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			before := stateJSON(t, tc.prior)
			state := maps.Clone(tc.prior)
			if err := Apply(state, tc.event); err != nil {
				t.Fatalf("Apply: %v", err)
			}
			if got := stateJSON(t, tc.prior); got != before {
				t.Fatalf("Apply mutated the shared prior state:\n got %s\nwant %s", got, before)
			}
			shared := make(map[string]bool, len(tc.wantShared))
			for _, id := range tc.wantShared {
				shared[id] = true
			}
			for id, aggregate := range state {
				prior := tc.prior[id]
				switch {
				case shared[id] && aggregate != prior:
					t.Errorf("delegate %q was cloned although the event does not touch it", id)
				case !shared[id] && prior != nil && aggregate == prior:
					t.Errorf("delegate %q was mutated in place", id)
				}
			}
		})
	}
}

// TestApplyRestoresStateWhenEventIsRejected pins that a rejected event leaves
// the state exactly as it was, including after applyRunFinished has already
// written to the aggregate before discovering the event is invalid.
func TestApplyRestoresStateWhenEventIsRejected(t *testing.T) {
	state := applyEvents(t,
		createdEvent("dlg_parent", ""),
		createdEvent("dlg_child", "dlg_parent"),
		startedEvent("dlg_child", 1, TriggerInitial),
		Event{Kind: EventDelegateAttentionChanged, DelegateID: "dlg_child", AttentionChanged: &DelegateAttentionChanged{NeedsAttention: true}},
		Event{Kind: EventDelegateSubtreeStopRequested, DelegateID: "dlg_child", Seq: 5, SubtreeStopRequested: &SubtreeStopRequested{TargetDelegateID: "dlg_child"}},
	)
	before := stateJSON(t, state)
	child := state["dlg_child"]
	rejected := finishedEvent("dlg_child", 1, OutcomeStopped, DispositionTerminalError, "dlg_child/delivery/1", stoppedPacket())
	rejected.RunFinished.ObserverCallbackDelivered = true
	err := Apply(state, rejected)
	if err == nil || !strings.Contains(err.Error(), "observer callback") {
		t.Fatalf("Apply error = %v, want observer callback rejection", err)
	}
	if got := stateJSON(t, state); got != before {
		t.Fatalf("rejected event changed state:\n got %s\nwant %s", got, before)
	}
	if state["dlg_child"] != child {
		t.Fatalf("rejected event replaced the delegate aggregate")
	}
	if err := Apply(state, createdEvent("dlg_parent", "")); err == nil {
		t.Fatal("Apply accepted a duplicate created event")
	}
	if got := stateJSON(t, state); got != before {
		t.Fatalf("rejected created event changed state:\n got %s\nwant %s", got, before)
	}
}

// TestApplyRejectsNilAggregateWalkedBySubtreeEvents pins that the event kinds
// whose apply functions walk every aggregate reject a state holding a nil
// entry instead of dereferencing it, even when the nil entry is outside the
// event's subtree.
func TestApplyRejectsNilAggregateWalkedBySubtreeEvents(t *testing.T) {
	for _, event := range []Event{
		{Kind: EventDelegateSubtreeStopRequested, DelegateID: "dlg_parent", Seq: 3, SubtreeStopRequested: &SubtreeStopRequested{TargetDelegateID: "dlg_parent"}},
		{Kind: EventDelegateResumabilityClosed, DelegateID: "dlg_parent", ResumabilityClosed: &ResumabilityClosed{Reason: "isolation_disposed"}},
		{Kind: EventDelegateSubtreeStopCompleted, DelegateID: "dlg_parent", SubtreeStopCompleted: &SubtreeStopCompleted{RequestSeq: 3}},
	} {
		t.Run(string(event.Kind), func(t *testing.T) {
			state := applyEvents(t, createdEvent("dlg_parent", ""), createdEvent("dlg_other", ""))
			state["dlg_nil"] = nil
			err := Apply(state, event)
			if err == nil || !strings.Contains(err.Error(), `delegate "dlg_nil" aggregate is nil`) {
				t.Fatalf("Apply error = %v, want nil aggregate rejection", err)
			}
		})
	}
}

func updatePostedEvent(id string, generation uint64, message string) Event {
	return Event{
		Kind:         EventDelegateUpdatePosted,
		DelegateID:   id,
		UpdatePosted: &UpdatePosted{Generation: generation, Message: message},
	}
}

// A running generation's updates queue in the delegate's own delivery FIFO,
// in the order posted and ahead of the report the generation settles, each
// under an id its journal sequence makes unique.
func TestApplyUpdatePostedQueuesAheadOfTheGenerationReport(t *testing.T) {
	state := applyEvents(t,
		createdEvent("dlg_parent", ""),
		createdEvent("dlg_alpha", "dlg_parent"),
		startedEvent("dlg_alpha", 1, TriggerOwnerInput),
		updatePostedEvent("dlg_alpha", 1, "first question"),
		updatePostedEvent("dlg_alpha", 1, "second question"),
		preparedEvent("dlg_alpha", 1, reportedPacket("done")),
		finishedEvent("dlg_alpha", 1, OutcomeCompleted, DispositionReported, "dlg_alpha/delivery/1", nil),
	)

	got := state["dlg_alpha"].PendingDeliveries
	// applyEvents numbers events from 1, so the updates are events 4 and 5.
	want := []PendingDelivery{
		{DeliveryID: "dlg_alpha/update/4", Generation: 1, OwnerDelegateID: "dlg_parent", Packet: TerminalPacket{Kind: PacketUpdate, Message: json.RawMessage(`"first question"`)}},
		{DeliveryID: "dlg_alpha/update/5", Generation: 1, OwnerDelegateID: "dlg_parent", Packet: TerminalPacket{Kind: PacketUpdate, Message: json.RawMessage(`"second question"`)}},
	}
	if len(got) != 3 || !reflect.DeepEqual(got[:2], want) || got[2].DeliveryID != "dlg_alpha/delivery/1" {
		t.Fatalf("pending deliveries = %#v, want both updates in order, then the report", got)
	}
	// An update is never the generation's outcome.
	if latest := state["dlg_alpha"].LatestPacket; latest == nil || latest.Kind != PacketReported {
		t.Fatalf("latest packet = %#v, want the report", latest)
	}
}

// An acknowledged update leaves the queue like any head.
func TestApplyUpdatePostedIsAcknowledgedAsTheHead(t *testing.T) {
	state := applyEvents(t,
		createdEvent("dlg_alpha", ""),
		startedEvent("dlg_alpha", 1, TriggerOwnerInput),
		updatePostedEvent("dlg_alpha", 1, "question"), // event 3
		Event{Kind: EventDelegateDeliveryAcknowledged, DelegateID: "dlg_alpha", DeliveryAcknowledged: &DeliveryAcknowledged{DeliveryID: "dlg_alpha/update/3"}},
	)
	if got := state["dlg_alpha"].PendingDeliveries; len(got) != 0 {
		t.Fatalf("pending deliveries = %#v, want the acknowledged update gone", got)
	}
}

// Only the open, running generation posts updates: nothing can land behind
// its report, under a stop, or for a generation that is over.
func TestApplyUpdatePostedRefusesOutsideTheRunningGeneration(t *testing.T) {
	for _, tc := range []struct {
		name   string
		prefix []Event
		event  Event
	}{
		{"no run", []Event{createdEvent("dlg_alpha", "")}, updatePostedEvent("dlg_alpha", 1, "q")},
		{"stale generation", []Event{
			createdEvent("dlg_alpha", ""),
			startedEvent("dlg_alpha", 1, TriggerOwnerInput),
			preparedEvent("dlg_alpha", 1, reportedPacket("done")),
			finishedEvent("dlg_alpha", 1, OutcomeCompleted, DispositionReported, "dlg_alpha/delivery/1", nil),
			startedEvent("dlg_alpha", 2, TriggerOwnerInput),
		}, updatePostedEvent("dlg_alpha", 1, "q")},
		{"settling", []Event{
			createdEvent("dlg_alpha", ""),
			startedEvent("dlg_alpha", 1, TriggerOwnerInput),
			preparedEvent("dlg_alpha", 1, reportedPacket("done")),
		}, updatePostedEvent("dlg_alpha", 1, "q")},
		{"stopping", []Event{
			createdEvent("dlg_alpha", ""),
			startedEvent("dlg_alpha", 1, TriggerOwnerInput),
			stopRequestedEvent("dlg_alpha"),
		}, updatePostedEvent("dlg_alpha", 1, "q")},
		{"empty message", []Event{
			createdEvent("dlg_alpha", ""),
			startedEvent("dlg_alpha", 1, TriggerOwnerInput),
		}, updatePostedEvent("dlg_alpha", 1, "  ")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := applyEvents(t, tc.prefix...)
			before := stateJSON(t, state)
			event := tc.event
			event.Seq = uint64(len(tc.prefix) + 1)
			if err := Apply(state, event); err == nil {
				t.Fatal("Apply accepted the update")
			}
			if got := stateJSON(t, state); got != before {
				t.Fatalf("refused update changed state:\n got %s\nwant %s", got, before)
			}
		})
	}
	t.Run("zero sequence", func(t *testing.T) {
		state := applyEvents(t, createdEvent("dlg_alpha", ""), startedEvent("dlg_alpha", 1, TriggerOwnerInput))
		if err := Apply(state, updatePostedEvent("dlg_alpha", 1, "q")); err == nil {
			t.Fatal("Apply accepted an update with no sequence to name it by")
		}
	})
}

// IsUpdateDeliveryID recognizes exactly the ids UpdateDeliveryID builds, so a
// receiver can tell an update's attention from a report's.
func TestIsUpdateDeliveryIDRecognizesOnlyUpdateIDs(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		id   string
		want bool
	}{
		{UpdateDeliveryID("dlg_alpha", 7), true},
		{"dlg_alpha/delivery/1", false},
		{"dlg_alpha/update/", false},
		{"dlg_alpha/update/x", false},
		{"/update/7", false},
		{"", false},
	} {
		if got := IsUpdateDeliveryID(tc.id); got != tc.want {
			t.Errorf("IsUpdateDeliveryID(%q) = %t, want %t", tc.id, got, tc.want)
		}
	}
}

// TestApplyStoppedFinishRejectsInvalidDelivery covers a stopping generation's
// refused finish: a missing delivery id or a terminal packet with invalid
// fields leaves the state unchanged.
func TestApplyStoppedFinishRejectsInvalidDelivery(t *testing.T) {
	tests := []struct {
		name       string
		deliveryID string
		mutate     func(*TerminalPacket)
		want       string
	}{
		{name: "missing delivery id", want: "delivery id"},
		{name: "invalid message", deliveryID: "dlg_alpha/delivery/1", mutate: func(p *TerminalPacket) { p.Message = json.RawMessage(`not-json`) }, want: "message"},
		{name: "invalid structured result", deliveryID: "dlg_alpha/delivery/1", mutate: func(p *TerminalPacket) { p.StructuredResult = json.RawMessage(`{`) }, want: "structured result"},
		{name: "oversized structured result", deliveryID: "dlg_alpha/delivery/1", mutate: func(p *TerminalPacket) {
			p.StructuredResult = json.RawMessage(`"` + strings.Repeat("x", MaxTerminalStructuredResultBytes) + `"`)
		}, want: "exceeds"},
		{name: "invalid metadata", deliveryID: "dlg_alpha/delivery/1", mutate: func(p *TerminalPacket) { p.Metadata = json.RawMessage(`{`) }, want: "metadata"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			state := applyEvents(t,
				createdEvent("dlg_alpha", ""),
				startedEvent("dlg_alpha", 1, TriggerOwnerInput),
				stopRequestedEvent("dlg_alpha"),
			)
			want := stateJSON(t, state)
			packet := stoppedPacket()
			if tc.mutate != nil {
				tc.mutate(packet)
			}
			err := Apply(state, finishedEvent("dlg_alpha", 1, OutcomeStopped, DispositionTerminalError, tc.deliveryID, packet))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Apply stopped finish error = %v, want invalid %s rejection", err, tc.want)
			}
			if got := stateJSON(t, state); got != want {
				t.Fatalf("state mutated after invalid %s:\n got %s\nwant %s", tc.name, got, want)
			}
		})
	}
}

// TestApplyTypedExhaustionClonesResumability pins that each resumable
// exhaustion budget projects its typed metadata and clones Resumable.
func TestApplyTypedExhaustionClonesResumability(t *testing.T) {
	tests := []struct {
		name     string
		budget   ExhaustionBudget
		reason   string
		limit    int
		prepared string
	}{
		{name: "tool rounds", budget: ExhaustionBudgetToolRounds, reason: "tool_round_budget_exhausted", limit: 17, prepared: "tool budget exhausted"},
		{name: "server continuations", budget: ExhaustionBudgetServerContinuations, reason: "server_continuation_budget_exhausted", limit: 8, prepared: "pause budget exhausted"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			resumable := true
			state := applyEvents(t,
				createdEvent("dlg_alpha", ""),
				startedEvent("dlg_alpha", 1, TriggerOwnerInput),
				preparedEvent("dlg_alpha", 1, TerminalPacket{Kind: PacketTerminalError, Message: json.RawMessage(`"` + tc.prepared + `"`)}),
			)
			event := finishedEvent("dlg_alpha", 1, OutcomeExhausted, DispositionTerminalError, "dlg_alpha/delivery/1", nil)
			event.RunFinished.Outcome.Reason = tc.reason
			event.RunFinished.Outcome.ExhaustionBudget = tc.budget
			event.RunFinished.Outcome.ExhaustionLimit = tc.limit
			event.RunFinished.Outcome.Resumable = &resumable
			if err := Apply(state, event); err != nil {
				t.Fatalf("Apply typed exhaustion: %v", err)
			}
			resumable = false
			got := state["dlg_alpha"].LatestOutcome
			if got == nil || got.Status != OutcomeExhausted || got.ExhaustionBudget != tc.budget || got.ExhaustionLimit != tc.limit || got.Resumable == nil || !*got.Resumable {
				t.Fatalf("typed exhaustion = %#v, want cloned %s metadata", got, tc.name)
			}
		})
	}
}

// TestApplyCompletedNoAction pins the state a completed_no_action finish
// leaves: idle phase, the completed outcome, and no delivery.
func TestApplyCompletedNoAction(t *testing.T) {
	tests := []struct {
		name  string
		event Event
	}{
		{
			name: "sets phase idle",
			event: Event{Kind: EventDelegateRunFinished, DelegateID: "dlg_a", RunFinished: &RunFinished{
				Generation: 1, Outcome: Outcome{Status: OutcomeCompleted, EndedAt: time.Now()}, Disposition: DispositionCompletedNoAction,
			}},
		},
		{name: "projects completed outcome", event: finishedEvent("dlg_alpha", 1, OutcomeCompleted, DispositionCompletedNoAction, "", nil)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			id := tc.event.DelegateID
			state := applyEvents(t, createdEvent(id, ""), startedEvent(id, 1, TriggerAttention))
			if err := Apply(state, tc.event); err != nil {
				t.Fatalf("Apply completed_no_action finish: %v", err)
			}
			got := state[id]
			if got.Phase != PhaseIdle {
				t.Fatalf("phase = %s, want Idle after completed_no_action", got.Phase)
			}
			if got.LatestOutcome == nil || got.LatestOutcome.Status != OutcomeCompleted {
				t.Fatalf("latest outcome = %#v, want completed", got.LatestOutcome)
			}
			if len(got.PendingDeliveries) != 0 {
				t.Fatalf("pending deliveries = %#v, want none", got.PendingDeliveries)
			}
		})
	}
}

// TestFoldRejectsSequenceMismatch covers Fold's contiguous sequence check.
func TestFoldRejectsSequenceMismatch(t *testing.T) {
	late := createdEvent("dlg_a", "")
	late.Seq = 99
	tests := []struct {
		name   string
		events []Event
		want   string
	}{
		{
			name:   "gap at second event",
			events: []Event{{Seq: 2, Kind: EventDelegateCreated, DelegateID: "dlg_alpha", Created: &DelegateCreated{Descriptor: testDescriptor("dlg_alpha", "")}}},
			want:   "sequence 2, want 1",
		},
		{name: "starts above sequence one", events: []Event{late}, want: "sequence"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Fold(tc.events)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Fold error = %v, want %q", err, tc.want)
			}
		})
	}
}

func makePendingDelivery(id string, generation uint64, owner string, kind PacketKind, marker string) PendingDelivery {
	valid := kind == PacketReported
	return PendingDelivery{
		DeliveryID:      id,
		Generation:      generation,
		OwnerDelegateID: owner,
		Packet: TerminalPacket{
			Kind:                   kind,
			Message:                json.RawMessage(`{"content":"` + marker + `"}`),
			StructuredResult:       json.RawMessage(`{"result":"` + marker + `"}`),
			StructuredResultValid:  &valid,
			StructuredResultReason: "reason-" + marker,
			Warnings:               []string{"warning-" + marker, "second-warning-" + marker},
			Metadata:               json.RawMessage(`{"metadata":"` + marker + `"}`),
		},
	}
}

func TestApplyDeliveryAcknowledged(t *testing.T) {
	state := State{}

	err := applyDeliveryAcknowledged(state, Event{
		DelegateID:           "dlg_1",
		DeliveryAcknowledged: &DeliveryAcknowledged{DeliveryID: "del_1"},
	})
	if !errors.Is(err, ErrDelegateNotFound) {
		t.Fatalf("missing aggregate error = %v", err)
	}

	state["dlg_1"] = &Aggregate{DelegateID: "dlg_1"}
	err = applyDeliveryAcknowledged(state, Event{
		DelegateID:           "dlg_1",
		DeliveryAcknowledged: &DeliveryAcknowledged{DeliveryID: ""},
	})
	if err == nil || !strings.Contains(err.Error(), "delivery acknowledgement id is empty") {
		t.Fatalf("expected empty delivery id error, got %v", err)
	}

	err = applyDeliveryAcknowledged(state, Event{
		DelegateID:           "dlg_1",
		DeliveryAcknowledged: &DeliveryAcknowledged{DeliveryID: "del_1"},
	})
	if err == nil || !strings.Contains(err.Error(), "not the pending head") {
		t.Fatalf("expected not-pending-head error, got %v", err)
	}

	state["dlg_1"].PendingDeliveries = []PendingDelivery{
		makePendingDelivery("del_other", 11, "dlg_owner_head", PacketReported, "rejected-head"),
		makePendingDelivery("del_tail", 22, "dlg_owner_tail", PacketTerminalError, "rejected-tail"),
	}
	wantRejected := []PendingDelivery{
		makePendingDelivery("del_other", 11, "dlg_owner_head", PacketReported, "rejected-head"),
		makePendingDelivery("del_tail", 22, "dlg_owner_tail", PacketTerminalError, "rejected-tail"),
	}
	err = applyDeliveryAcknowledged(state, Event{
		DelegateID:           "dlg_1",
		DeliveryAcknowledged: &DeliveryAcknowledged{DeliveryID: "del_1"},
	})
	if err == nil || !strings.Contains(err.Error(), "not the pending head") {
		t.Fatalf("expected not-pending-head error, got %v", err)
	}
	if !reflect.DeepEqual(state["dlg_1"].PendingDeliveries, wantRejected) {
		t.Fatalf("mismatched acknowledgement mutated pending deliveries: got %+v, want %+v", state["dlg_1"].PendingDeliveries, wantRejected)
	}

	state["dlg_1"].PendingDeliveries = []PendingDelivery{
		makePendingDelivery("del_1", 31, "dlg_success_head", PacketReported, "success-head"),
		makePendingDelivery("del_2", 42, "dlg_success_tail", PacketTerminalError, "success-tail"),
	}
	wantTail := makePendingDelivery("del_2", 42, "dlg_success_tail", PacketTerminalError, "success-tail")
	err = applyDeliveryAcknowledged(state, Event{
		DelegateID:           "dlg_1",
		DeliveryAcknowledged: &DeliveryAcknowledged{DeliveryID: "del_1"},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := []PendingDelivery{wantTail}
	if !reflect.DeepEqual(state["dlg_1"].PendingDeliveries, want) {
		t.Fatalf("after acknowledgement: pending = %+v, want %+v", state["dlg_1"].PendingDeliveries, want)
	}
}

func TestApplyAttentionChanged(t *testing.T) {
	state := State{}

	err := applyAttentionChanged(state, Event{
		DelegateID:       "dlg_1",
		AttentionChanged: &DelegateAttentionChanged{NeedsAttention: true},
	})
	if !errors.Is(err, ErrDelegateNotFound) {
		t.Fatalf("missing aggregate error = %v", err)
	}

	state["dlg_1"] = &Aggregate{DelegateID: "dlg_1", NeedsAttention: false}
	if err := applyAttentionChanged(state, Event{
		DelegateID:       "dlg_1",
		AttentionChanged: &DelegateAttentionChanged{NeedsAttention: true},
	}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !state["dlg_1"].NeedsAttention {
		t.Fatal("NeedsAttention should be true")
	}

	if err := applyAttentionChanged(state, Event{
		DelegateID:       "dlg_1",
		AttentionChanged: &DelegateAttentionChanged{NeedsAttention: false},
	}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if state["dlg_1"].NeedsAttention {
		t.Fatal("NeedsAttention should be false")
	}
}

func TestFinishPacketValidation(t *testing.T) {
	t.Parallel()
	agg := &Aggregate{DelegateID: "dlg_1", Trigger: TriggerAttention}
	prepared := &Aggregate{DelegateID: "dlg_1", Trigger: TriggerAttention, PreparedTerminal: &TerminalPacket{Kind: PacketReported, Message: json.RawMessage(`"ok"`)}}
	reported := &TerminalPacket{Kind: PacketReported, Message: json.RawMessage(`"ok"`)}
	terminalError := &TerminalPacket{Kind: PacketTerminalError, Message: json.RawMessage(`"err"`)}
	tests := []struct {
		name string
		agg  *Aggregate
		fin  *RunFinished
		pkt  *TerminalPacket
		ok   bool
		want string
	}{
		{name: "completed_no_action with non-attention trigger", agg: &Aggregate{DelegateID: "dlg_1", Trigger: TriggerInitial}, fin: &RunFinished{Disposition: DispositionCompletedNoAction, Outcome: Outcome{Status: OutcomeCompleted}}},
		{name: "completed_no_action with non-completed outcome", agg: agg, fin: &RunFinished{Disposition: DispositionCompletedNoAction, Outcome: Outcome{Status: OutcomeFailed}}},
		{name: "completed_no_action with delivery ID", agg: agg, fin: &RunFinished{Disposition: DispositionCompletedNoAction, Outcome: Outcome{Status: OutcomeCompleted}, DeliveryID: "del_1"}},
		{name: "completed_no_action valid", agg: agg, fin: &RunFinished{Disposition: DispositionCompletedNoAction, Outcome: Outcome{Status: OutcomeCompleted}}, ok: true},
		{name: "reported with nil packet", agg: agg, fin: &RunFinished{Disposition: DispositionReported}},
		{name: "reported with terminal-error packet", agg: agg, fin: &RunFinished{Disposition: DispositionReported, DeliveryID: "del"}, pkt: terminalError},
		{name: "terminal-error with reported packet", agg: agg, fin: &RunFinished{Disposition: DispositionTerminalError, DeliveryID: "del"}, pkt: reported},
		{name: "reported with empty delivery ID", agg: agg, fin: &RunFinished{Disposition: DispositionReported, DeliveryID: ""}, pkt: reported},
		{name: "reported valid", agg: agg, fin: &RunFinished{Disposition: DispositionReported, DeliveryID: "del_1"}, pkt: reported, ok: true},
		{name: "bad packet nil", agg: &Aggregate{DelegateID: "dlg_a", Trigger: TriggerInitial}, fin: &RunFinished{Disposition: DispositionReported, DeliveryID: "x"}, want: "no terminal packet"},
		{name: "bad packet invalid kind", agg: &Aggregate{DelegateID: "dlg_a", Trigger: TriggerInitial}, fin: &RunFinished{Disposition: DispositionReported, DeliveryID: "x"}, pkt: &TerminalPacket{Kind: "bad", Message: json.RawMessage(`"x"`)}, want: "finish packet"},
		{name: "observer callback valid", agg: prepared, fin: &RunFinished{Disposition: DispositionReported, ObserverCallbackDelivered: true}, pkt: reported, ok: true},
		{name: "observer callback wrong trigger", agg: &Aggregate{DelegateID: "dlg_1", Trigger: TriggerInitial, PreparedTerminal: &TerminalPacket{}}, fin: &RunFinished{Disposition: DispositionReported, ObserverCallbackDelivered: true}, pkt: reported},
		{name: "observer callback without prepared terminal", agg: &Aggregate{DelegateID: "dlg_1", Trigger: TriggerAttention}, fin: &RunFinished{Disposition: DispositionReported, ObserverCallbackDelivered: true}, pkt: reported},
		{name: "observer callback with delivery ID", agg: prepared, fin: &RunFinished{Disposition: DispositionReported, ObserverCallbackDelivered: true, DeliveryID: "del_1"}, pkt: reported},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := validateFinishPacket(tc.agg, tc.fin, tc.pkt)
			if tc.ok {
				if err != nil {
					t.Fatalf("validateFinishPacket: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("validateFinishPacket accepted an invalid finish")
			}
			if tc.want != "" && !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("validateFinishPacket error = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestAppendDeliveryValidation(t *testing.T) {
	t.Parallel()
	reported := &TerminalPacket{Kind: PacketReported, Message: json.RawMessage(`"ok"`)}
	wantID := "dlg_1/delivery/1"
	tests := []struct {
		name               string
		deliveryID         string
		packet             *TerminalPacket
		validThenDuplicate bool
	}{
		{name: "empty delivery ID", deliveryID: "", packet: reported},
		{name: "nil packet", deliveryID: "del_1"},
		{name: "wrong delivery ID format", deliveryID: "wrong_id", packet: reported},
		{name: "valid delivery queues and its duplicate is rejected", deliveryID: wantID, packet: reported, validThenDuplicate: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			aggregate := &Aggregate{DelegateID: "dlg_1", Generation: 1}
			err := appendDelivery(aggregate, tc.deliveryID, 1, tc.packet)
			if !tc.validThenDuplicate {
				if err == nil {
					t.Fatal("appendDelivery accepted an invalid delivery")
				}
				return
			}
			if err != nil {
				t.Fatalf("appendDelivery: %v", err)
			}
			if len(aggregate.PendingDeliveries) != 1 || aggregate.PendingDeliveries[0].DeliveryID != wantID {
				t.Fatalf("pending deliveries = %+v", aggregate.PendingDeliveries)
			}
			if err := appendDelivery(aggregate, tc.deliveryID, 1, tc.packet); err == nil {
				t.Fatal("appendDelivery accepted a duplicate delivery")
			}
		})
	}
}

func TestIsDelegateOrDescendantNilAggregate(t *testing.T) {
	state := State{"dlg_a": nil}
	if isDelegateOrDescendant(state, "dlg_a", "dlg_b") {
		t.Fatal("expected false for nil aggregate in state")
	}
}

func TestApplyRejectsInvalidEvents(t *testing.T) {
	resumable := true
	reported := reportedPacket("ok")
	stopped := stoppedPacket()
	parentMissing := createdEvent("dlg_child", "dlg_nobody")
	parentMissing.Seq = 1
	pendingStop := stopRequestedEvent("dlg_b")
	pendingStop.Seq = 4
	closed := Event{
		Kind:               EventDelegateResumabilityClosed,
		DelegateID:         "dlg_a",
		ResumabilityClosed: &ResumabilityClosed{Reason: "done"},
	}
	createdWithRunStarted := createdEvent("dlg_alpha", "")
	createdWithRunStarted.RunStarted = &RunStarted{Generation: 1, Trigger: TriggerOwnerInput}
	createdSetup := []Event{createdEvent("dlg_a", "")}
	startedSetup := []Event{createdEvent("dlg_a", ""), startedEvent("dlg_a", 1, TriggerInitial)}
	tests := []struct {
		name           string
		state          State
		setup          []Event
		event          Event
		want           string
		wantIs         error
		wantEmptyState bool
	}{
		{name: "nil state", event: Event{Kind: EventDelegateCreated, DelegateID: "x", Seq: 1}, want: "nil"},
		{name: "unknown event kind", state: State{}, event: Event{Kind: "unknown_kind", DelegateID: "x", Seq: 1}, want: "unknown delegate event kind"},
		{name: "created delegate already exists", setup: createdSetup, event: createdEvent("dlg_a", ""), wantIs: ErrDelegateExists},
		{name: "created delegate parent missing", state: State{}, event: parentMissing, wantIs: ErrDelegateNotFound},
		{name: "run started delegate missing", state: State{}, event: startedEvent("dlg_nobody", 1, TriggerInitial), wantIs: ErrDelegateNotFound},
		{name: "run started wrong generation", setup: createdSetup, event: startedEvent("dlg_a", 99, TriggerInitial), want: "generation"},
		{name: "run started invalid trigger", setup: createdSetup, event: startedEvent("dlg_a", 1, "bogus_trigger"), want: "invalid run trigger"},
		{name: "run started zero started at", setup: createdSetup, event: Event{Kind: EventDelegateRunStarted, DelegateID: "dlg_a", RunStarted: &RunStarted{Generation: 1, Trigger: TriggerInitial}}, want: "zero"},
		{name: "run started while not idle", setup: startedSetup, event: startedEvent("dlg_a", 2, TriggerInitial), want: "cannot start"},
		{name: "terminal prepared while not running", setup: []Event{createdEvent("dlg_a", ""), startedEvent("dlg_a", 1, TriggerInitial), preparedEvent("dlg_a", 1, reportedPacket("ok"))}, event: preparedEvent("dlg_a", 1, reportedPacket("ok")), want: "cannot prepare terminal"},
		{name: "terminal prepared bad packet", setup: startedSetup, event: preparedEvent("dlg_a", 1, TerminalPacket{Kind: "bad", Message: json.RawMessage(`"x"`)}), want: "terminal packet"},
		{name: "run finished invalid outcome", setup: startedSetup, event: finishedEvent("dlg_a", 1, "bogus", DispositionReported, "dlg_a/delivery/1", &reported), want: "invalid outcome"},
		{name: "run finished zero ended at", setup: startedSetup, event: Event{Kind: EventDelegateRunFinished, DelegateID: "dlg_a", RunFinished: &RunFinished{Generation: 1, Outcome: Outcome{Status: OutcomeCompleted}, Disposition: DispositionReported, DeliveryID: "dlg_a/delivery/1", Packet: &reported}}, want: "zero"},
		{name: "run finished invalid disposition", setup: startedSetup, event: finishedEvent("dlg_a", 1, OutcomeCompleted, "bogus_disposition", "dlg_a/delivery/1", &reported), want: "invalid disposition"},
		{name: "run finished non-exhausted carries exhaustion metadata", setup: startedSetup, event: Event{Kind: EventDelegateRunFinished, DelegateID: "dlg_a", RunFinished: &RunFinished{Generation: 1, Outcome: Outcome{Status: OutcomeCompleted, EndedAt: time.Now(), ExhaustionBudget: "tool_rounds", Resumable: &resumable}, Disposition: DispositionReported, DeliveryID: "dlg_a/delivery/1", Packet: &reported}}, want: "exhaustion metadata"},
		{name: "run finished exhausted bad reason", setup: startedSetup, event: Event{Kind: EventDelegateRunFinished, DelegateID: "dlg_a", RunFinished: &RunFinished{Generation: 1, Outcome: Outcome{Status: OutcomeExhausted, EndedAt: time.Now(), ExhaustionBudget: ExhaustionBudgetToolRounds, ExhaustionLimit: 5, Resumable: &resumable, Reason: "wrong"}, Disposition: DispositionTerminalError, DeliveryID: "dlg_a/delivery/1", Packet: &reported}}, want: "tool-round exhaustion reason"},
		{name: "run finished exhausted invalid budget", setup: startedSetup, event: Event{Kind: EventDelegateRunFinished, DelegateID: "dlg_a", RunFinished: &RunFinished{Generation: 1, Outcome: Outcome{Status: OutcomeExhausted, EndedAt: time.Now(), ExhaustionBudget: "bogus_budget", ExhaustionLimit: 5, Resumable: &resumable, Reason: "tool_round_budget_exhausted"}, Disposition: DispositionTerminalError, DeliveryID: "dlg_a/delivery/1", Packet: &reported}}, want: "invalid exhaustion budget"},
		{name: "run finished stopping observer callback", setup: []Event{createdEvent("dlg_a", ""), startedEvent("dlg_a", 1, TriggerInitial), stopRequestedEvent("dlg_a")}, event: Event{Kind: EventDelegateRunFinished, DelegateID: "dlg_a", RunFinished: &RunFinished{Generation: 1, Outcome: Outcome{Status: OutcomeStopped, EndedAt: time.Now(), Reason: "stopped_by_parent"}, Disposition: DispositionTerminalError, ObserverCallbackDelivered: true, Packet: stopped}}, want: "observer callback"},
		{name: "resumability closed empty reason", setup: createdSetup, event: Event{Kind: EventDelegateResumabilityClosed, DelegateID: "dlg_a", ResumabilityClosed: &ResumabilityClosed{Reason: ""}}, want: "reason is empty"},
		{name: "resumability closed already closed", setup: []Event{createdEvent("dlg_a", ""), closed}, event: closed, want: "already closed"},
		{name: "subtree stop requested already pending", setup: []Event{createdEvent("dlg_a", ""), createdEvent("dlg_b", "dlg_a"), stopRequestedEvent("dlg_a")}, event: pendingStop, want: "already exists"},
		{name: "subtree stop completed pending sequence mismatch", setup: createdSetup, event: Event{Kind: EventDelegateSubtreeStopCompleted, DelegateID: "dlg_a", SubtreeStopCompleted: &SubtreeStopCompleted{RequestSeq: 99}}, want: "pending stop sequence"},
		{name: "subtree stop completed run still open", setup: []Event{createdEvent("dlg_a", ""), startedEvent("dlg_a", 1, TriggerInitial), stopRequestedEvent("dlg_a")}, event: Event{Kind: EventDelegateSubtreeStopCompleted, DelegateID: "dlg_a", SubtreeStopCompleted: &SubtreeStopCompleted{RequestSeq: 3}}, want: "still open"},
		{name: "created event carrying run_started payload", state: State{}, event: createdWithRunStarted, want: "payload", wantEmptyState: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			state := tc.state
			if tc.setup != nil {
				state = applyEvents(t, tc.setup...)
			}
			err := Apply(state, tc.event)
			if tc.wantIs != nil {
				if !errors.Is(err, tc.wantIs) {
					t.Fatalf("Apply error = %v, want %v", err, tc.wantIs)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Apply error = %v, want %q", err, tc.want)
			}
			if tc.wantEmptyState && len(state) != 0 {
				t.Fatalf("state mutated after rejected payload: %#v", state)
			}
		})
	}
}

// BenchmarkFoldWideTree folds one root's journal of width direct children,
// the shape of the activity-tree fixtures that fill a 2000-unit work budget.
// Apply's per-event cost must scale with the aggregates the event touches,
// not with the number of delegates already folded.
func BenchmarkFoldWideTree(b *testing.B) {
	for _, width := range []int{100, 2000} {
		b.Run(fmt.Sprintf("width=%d", width), func(b *testing.B) {
			events := make([]Event, 0, width)
			for i := range width {
				event := createdEvent(fmt.Sprintf("dlg_wide_%d", i), "")
				event.TS = time.Unix(int64(i+1), 0).UTC()
				events = append(events, event)
			}
			events = sequence(events...)

			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				if _, err := Fold(events); err != nil {
					b.Fatalf("Fold: %v", err)
				}
			}
		})
	}
}
