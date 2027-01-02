package delegatetree

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/runetrim"
	"primeradiant.com/evener/agent/internal/supervision/children"
	"primeradiant.com/evener/agent/schema"
)

// FinishReasonLimit bounds reason and error text written to the journal and
// wire by delegate run finishes.
const FinishReasonLimit = 512

// CutFinishText bounds text a finish records to FinishReasonLimit bytes on a
// rune boundary.
func CutFinishText(text string) string {
	return runetrim.Cut(text, FinishReasonLimit)
}

// BoundedFinishText trims and bounds finish reason or error text.
func BoundedFinishText(text string) string {
	return CutFinishText(strings.TrimSpace(text))
}

// FinishStalePolicy controls how a finish-path entry point surfaces a
// stale-lease guard failure.
type FinishStalePolicy uint8

const (
	FinishStalePropagate FinishStalePolicy = iota
	FinishStaleSuppress
	FinishStaleSwallow
)

// ResolveStalePolicy applies policy to err.
func ResolveStalePolicy(policy FinishStalePolicy, err error) error {
	if err == nil || !errors.Is(err, ErrStaleLease) {
		return err
	}
	if policy == FinishStaleSuppress || policy == FinishStaleSwallow {
		return nil
	}
	return err
}

// FinishLatchShape selects the append-failure recovery latch applied when a
// finish journal batch fails to land.
type FinishLatchShape uint8

const (
	FinishLatchTriple FinishLatchShape = iota
	FinishLatchRecoveryOnly
	FinishLatchNone
)

// SupervisionBoundary is the decision returned before ordinary nudge/hook work.
type SupervisionBoundary uint8

const (
	SupervisionProceed SupervisionBoundary = iota
	SupervisionContinue
	SupervisionSuppress
)

// SettlementMode distinguishes ordinary run finalization from terminal stop
// finalization.
type SettlementMode uint8

const (
	SettlementOrdinary SettlementMode = iota
	SettlementTerminal
)

// TerminalPacketMetadata is the structured metadata envelope carried on a
// delegate terminal packet.
type TerminalPacketMetadata struct {
	Outcome             delegatestore.OutcomeStatus    `json:"outcome,omitempty"`
	Reason              string                         `json:"reason,omitempty"`
	Error               string                         `json:"error,omitempty"`
	Name                string                         `json:"name,omitempty"`
	Task                string                         `json:"task,omitempty"`
	Description         string                         `json:"description,omitempty"`
	AgentType           string                         `json:"agent_type,omitempty"`
	Tools               []string                       `json:"tools,omitempty"`
	RequestedModel      string                         `json:"requested_model,omitempty"`
	ResolvedProfileID   string                         `json:"resolved_profile_id,omitempty"`
	ResolvedModel       string                         `json:"resolved_model,omitempty"`
	ReasoningEffort     string                         `json:"reasoning_effort,omitempty"`
	RunStartedAt        string                         `json:"run_started_at,omitempty"`
	RunEndedAt          string                         `json:"run_ended_at,omitempty"`
	LatestActivityAt    string                         `json:"latest_activity_at,omitempty"`
	CumulativeUsage     *schema.CumulativeUsage        `json:"cumulative_usage,omitempty"`
	Worktree            *TerminalWorktreeReport        `json:"worktree,omitempty"`
	ScratchPath         string                         `json:"scratch_path,omitempty"`
	ExhaustionBudget    delegatestore.ExhaustionBudget `json:"exhaustion_budget,omitempty"`
	ExhaustionLimit     int                            `json:"exhaustion_limit,omitempty"`
	ExhaustionResumable *bool                          `json:"resumable,omitempty"`
	SilentFailure       *children.RunDiagnostics       `json:"silent_failure,omitempty"`
}

// TerminalWorktreeReport describes a delegate's worktree state at run end.
type TerminalWorktreeReport struct {
	Path         string `json:"path"`
	Branch       string `json:"branch"`
	HeadSHA      string `json:"head_sha"`
	Ahead        int    `json:"ahead"`
	Dirty        bool   `json:"dirty"`
	Unchanged    bool   `json:"unchanged,omitempty"`
	DisposalHint string `json:"disposal_hint,omitempty"`
}

// Finish describes one delegate generation's terminal outcome.
type Finish struct {
	Outcome             delegatestore.OutcomeStatus
	Disposition         delegatestore.RunDisposition
	Reason              string
	ErrorText           string
	Packet              *delegatestore.TerminalPacket
	EndedAt             time.Time
	ExhaustionBudget    delegatestore.ExhaustionBudget
	ExhaustionLimit     int
	ExhaustionResumable *bool
	HoldAttentionID     string
}

// Clone returns a deep copy of f.
func (f Finish) Clone() Finish {
	cloned := f
	if f.ExhaustionResumable != nil {
		resumable := *f.ExhaustionResumable
		cloned.ExhaustionResumable = &resumable
	}
	if f.Packet != nil {
		packet := CloneTerminalPacket(*f.Packet)
		cloned.Packet = &packet
	}
	return cloned
}

// SettledFinishDecision is the normalized outcome of a prepared terminal.
type SettledFinishDecision struct {
	Meta        Finish
	Prepared    Finish
	Outcome     delegatestore.OutcomeStatus
	Disposition delegatestore.RunDisposition
	Reason      string
}

// DeliveryID builds the stable delivery identifier for a delegate generation.
func DeliveryID(delegateID string, generation uint64) string {
	return delegateID + "/delivery/" + strconv.FormatUint(generation, 10)
}

// AttentionHeldEvent builds the journal event holding an unpresented attention
// trigger on the given generation.
func AttentionHeldEvent(delegateID, attentionID string, generation uint64) delegatestore.Event {
	return delegatestore.Event{
		Kind:       delegatestore.EventDelegateAttentionHeld,
		DelegateID: delegateID,
		AttentionHeld: &delegatestore.AttentionHeld{
			AttentionID: attentionID,
			Generation:  generation,
		},
	}
}

// MissingTerminalPacket is the canonical error packet recorded when a delegate
// completes without an accepted communicate result.
func MissingTerminalPacket() delegatestore.TerminalPacket {
	return TerminalErrorPacket("delegate completed without an accepted communicate result")
}

// StoppedTerminalPacket is the packet settled when a parent's stop lands on a
// run that produced no packet of its own.
func StoppedTerminalPacket() delegatestore.TerminalPacket {
	packet := TerminalErrorPacket("stopped by parent")
	packet.Metadata, _ = json.Marshal(TerminalPacketMetadata{
		Outcome: delegatestore.OutcomeStopped,
		Reason:  delegatestore.ReasonStoppedByParent,
	})
	return packet
}

// StoppedRunPacket restamps a reported packet as stopped while preserving its
// message, structured result, warnings, and evidence metadata.
func StoppedRunPacket(packet delegatestore.TerminalPacket) delegatestore.TerminalPacket {
	stopped := CloneTerminalPacket(packet)
	if stopped.Kind != delegatestore.PacketReported {
		return stopped
	}
	stopped.Kind = delegatestore.PacketTerminalError
	metadata := map[string]json.RawMessage{}
	if len(stopped.Metadata) > 0 {
		if err := json.Unmarshal(stopped.Metadata, &metadata); err != nil {
			metadata = map[string]json.RawMessage{}
		}
	}
	if metadata == nil {
		metadata = map[string]json.RawMessage{}
	}
	metadata["outcome"], _ = json.Marshal(delegatestore.OutcomeStopped)
	metadata["reason"], _ = json.Marshal(delegatestore.ReasonStoppedByParent)
	if raw, err := json.Marshal(metadata); err == nil {
		stopped.Metadata = raw
	}
	return stopped
}

// IsMissingTerminalPacket reports whether packet equals MissingTerminalPacket.
func IsMissingTerminalPacket(packet delegatestore.TerminalPacket) bool {
	want := MissingTerminalPacket()
	return packet.Kind == want.Kind &&
		string(packet.Message) == string(want.Message) &&
		len(packet.StructuredResult) == 0 &&
		packet.StructuredResultValid == nil &&
		packet.StructuredResultReason == "" &&
		len(packet.Warnings) == 0 &&
		len(packet.Metadata) == 0
}

// TerminalErrorPacket builds a terminal_error packet carrying reason.
func TerminalErrorPacket(reason string) delegatestore.TerminalPacket {
	message := reason
	if message == "" {
		message = "delegate generation ended before reporting a result"
	}
	raw, _ := json.Marshal(CutFinishText(message))
	return delegatestore.TerminalPacket{Kind: delegatestore.PacketTerminalError, Message: raw}
}

// PacketDisposition maps a terminal packet kind to its run disposition.
func PacketDisposition(packet delegatestore.TerminalPacket) delegatestore.RunDisposition {
	if packet.Kind == delegatestore.PacketReported {
		return delegatestore.DispositionReported
	}
	return delegatestore.DispositionTerminalError
}

// PreparedFinish extracts the normalized Finish implied by a prepared packet.
func PreparedFinish(packet delegatestore.TerminalPacket) Finish {
	finish := Finish{Outcome: delegatestore.OutcomeFailed, Disposition: delegatestore.DispositionTerminalError, Reason: "terminal_error"}
	if packet.Kind == delegatestore.PacketReported {
		finish = Finish{Outcome: delegatestore.OutcomeCompleted, Disposition: delegatestore.DispositionReported}
	}
	if IsMissingTerminalPacket(packet) {
		return Finish{Outcome: delegatestore.OutcomeFailed, Disposition: delegatestore.DispositionTerminalError, Reason: "missing_terminal"}
	}
	if len(packet.Metadata) == 0 {
		return finish
	}
	var metadata TerminalPacketMetadata
	if err := json.Unmarshal(packet.Metadata, &metadata); err != nil {
		return finish
	}
	if endedAt, err := time.Parse(time.RFC3339Nano, metadata.RunEndedAt); err == nil {
		finish.EndedAt = endedAt
	}
	if packet.Kind == delegatestore.PacketReported {
		return finish
	}
	switch metadata.Outcome {
	case delegatestore.OutcomeCancelled:
		if metadata.Reason == "cancelled" {
			finish.Outcome = delegatestore.OutcomeCancelled
			finish.Reason = metadata.Reason
		}
		return finish
	case delegatestore.OutcomeFailed:
		if reason := BoundedFinishText(metadata.Reason); reason != "" {
			finish.Reason = reason
		}
		finish.ErrorText = BoundedFinishText(metadata.Error)
		return finish
	case delegatestore.OutcomeExhausted:
	default:
		return finish
	}
	if metadata.ExhaustionLimit <= 0 || metadata.ExhaustionResumable == nil {
		return finish
	}
	resumable := *metadata.ExhaustionResumable
	switch metadata.ExhaustionBudget {
	case delegatestore.ExhaustionBudgetToolRounds:
		if !resumable {
			return finish
		}
		finish.Reason = "tool_round_budget_exhausted"
	case delegatestore.ExhaustionBudgetServerContinuations:
		if !resumable {
			return finish
		}
		finish.Reason = "server_continuation_budget_exhausted"
	case delegatestore.ExhaustionBudgetTurns:
		if resumable {
			return finish
		}
		finish.Reason = "turn_budget_exhausted"
	default:
		return finish
	}
	finish.Outcome = delegatestore.OutcomeExhausted
	finish.ExhaustionBudget = metadata.ExhaustionBudget
	finish.ExhaustionLimit = metadata.ExhaustionLimit
	finish.ExhaustionResumable = &resumable
	return finish
}

// CloneTerminalPacket returns a deep copy of packet.
func CloneTerminalPacket(packet delegatestore.TerminalPacket) delegatestore.TerminalPacket {
	clone := packet
	clone.Message = append(json.RawMessage(nil), packet.Message...)
	clone.StructuredResult = append(json.RawMessage(nil), packet.StructuredResult...)
	clone.Warnings = append([]string(nil), packet.Warnings...)
	clone.Metadata = append(json.RawMessage(nil), packet.Metadata...)
	if packet.StructuredResultValid != nil {
		valid := *packet.StructuredResultValid
		clone.StructuredResultValid = &valid
	}
	return clone
}

// RunFinishedEvent builds a RunFinished journal event.
func RunFinishedEvent(lease Lease, outcome delegatestore.OutcomeStatus, disposition delegatestore.RunDisposition, reason string, endedAt time.Time, deliveryID string, packet *delegatestore.TerminalPacket) delegatestore.Event {
	return delegatestore.Event{
		Kind:       delegatestore.EventDelegateRunFinished,
		DelegateID: lease.DelegateID,
		RunFinished: &delegatestore.RunFinished{
			Generation: lease.Generation,
			Outcome: delegatestore.Outcome{
				Status:  outcome,
				Reason:  reason,
				EndedAt: endedAt,
			},
			Disposition: disposition,
			DeliveryID:  deliveryID,
			Packet:      packet,
		},
	}
}

// FinishMetadataEvents attaches failure error text or exhaustion metadata (and
// resumability closure when non-resumable) to a finish batch.
func FinishMetadataEvents(events []delegatestore.Event, lease Lease, finish Finish, outcome delegatestore.OutcomeStatus, reason string) []delegatestore.Event {
	if outcome == delegatestore.OutcomeFailed && finish.ErrorText != "" {
		for i := range events {
			if events[i].RunFinished != nil {
				events[i].RunFinished.Outcome.Error = finish.ErrorText
			}
		}
	}
	if outcome != delegatestore.OutcomeExhausted {
		return events
	}
	for i := range events {
		if events[i].RunFinished == nil {
			continue
		}
		events[i].RunFinished.Outcome.ExhaustionBudget = finish.ExhaustionBudget
		events[i].RunFinished.Outcome.ExhaustionLimit = finish.ExhaustionLimit
		if finish.ExhaustionResumable != nil {
			resumable := *finish.ExhaustionResumable
			events[i].RunFinished.Outcome.Resumable = &resumable
		}
	}
	if finish.ExhaustionResumable != nil && !*finish.ExhaustionResumable {
		events = append(events, delegatestore.Event{
			Kind:       delegatestore.EventDelegateResumabilityClosed,
			DelegateID: lease.DelegateID,
			ResumabilityClosed: &delegatestore.ResumabilityClosed{
				Reason: reason,
			},
		})
	}
	return events
}

// StoppedGenerationFinishEvent builds the single stop-finish event and its
// delivery ID.
func StoppedGenerationFinishEvent(lease Lease, packet *delegatestore.TerminalPacket, endedAt time.Time) (delegatestore.Event, string) {
	stopped := StoppedTerminalPacket()
	if packet != nil {
		stopped = StoppedRunPacket(*packet)
	}
	deliveryID := DeliveryID(lease.DelegateID, lease.Generation)
	return RunFinishedEvent(
		lease,
		delegatestore.OutcomeStopped,
		delegatestore.DispositionTerminalError,
		delegatestore.ReasonStoppedByParent,
		endedAt,
		deliveryID,
		&stopped,
	), deliveryID
}

// SettledGenerationFinish normalizes a settled generation's prepared terminal.
func SettledGenerationFinish(prepared delegatestore.TerminalPacket, incoming Finish) SettledFinishDecision {
	preparedFinish := PreparedFinish(prepared)
	decision := SettledFinishDecision{
		Meta:        incoming,
		Prepared:    preparedFinish,
		Outcome:     preparedFinish.Outcome,
		Disposition: preparedFinish.Disposition,
		Reason:      preparedFinish.Reason,
	}
	if prepared.Kind == delegatestore.PacketTerminalError && !IsMissingTerminalPacket(prepared) &&
		incoming.Outcome != "" && incoming.Outcome != delegatestore.OutcomeCompleted {
		decision.Outcome = incoming.Outcome
		decision.Disposition = delegatestore.DispositionTerminalError
		decision.Reason = incoming.Reason
		return decision
	}
	if preparedFinish.Outcome == delegatestore.OutcomeExhausted {
		decision.Meta = preparedFinish
	}
	if decision.Outcome == delegatestore.OutcomeFailed && preparedFinish.Outcome == delegatestore.OutcomeFailed && decision.Meta.ErrorText == "" {
		decision.Meta.ErrorText = preparedFinish.ErrorText
	}
	return decision
}

// StoppedFinishEvents builds the journal batch and delivery ID for a stopped
// generation finish (including any atomic attention hold).
func StoppedFinishEvents(lease Lease, finish Finish, now func() time.Time) ([]delegatestore.Event, string) {
	endedAt := finish.EndedAt
	if endedAt.IsZero() {
		endedAt = now()
	}
	event, deliveryID := StoppedGenerationFinishEvent(lease, finish.Packet, endedAt)
	events := []delegatestore.Event{event}
	if finish.HoldAttentionID != "" {
		events = append(events, AttentionHeldEvent(lease.DelegateID, finish.HoldAttentionID, lease.Generation))
	}
	return events, deliveryID
}

// GenerationFinishBatch holds the pure journal batch computed for a generation
// finish across PhaseSettling, PhaseStopping, and PhaseRunning.
type GenerationFinishBatch struct {
	Events     []delegatestore.Event
	DeliveryID string
	Closure    bool
	Stopped    bool
	Err        error
}

// BuildGenerationFinishBatch computes the finish journal batch for an already
// authenticated aggregate. Zero locks, zero I/O, zero Session references.
func BuildGenerationFinishBatch(lease Lease, aggregate *delegatestore.Aggregate, finish Finish, now func() time.Time) GenerationFinishBatch {
	endedAt := finish.EndedAt
	if endedAt.IsZero() {
		endedAt = now()
	}
	outcome := finish.Outcome
	reason := finish.Reason
	disposition := finish.Disposition
	deliveryID := ""
	var events []delegatestore.Event

	switch aggregate.Phase {
	case delegatestore.PhaseSettling:
		if aggregate.PreparedTerminal == nil {
			return GenerationFinishBatch{Err: fmt.Errorf("delegate %q settling without prepared terminal", lease.DelegateID)}
		}
		settled := SettledGenerationFinish(*aggregate.PreparedTerminal, finish)
		finish = settled.Meta
		outcome, disposition, reason = settled.Outcome, settled.Disposition, settled.Reason
		deliveryID = DeliveryID(lease.DelegateID, lease.Generation)
		events = []delegatestore.Event{RunFinishedEvent(lease, outcome, disposition, reason, endedAt, deliveryID, nil)}

	case delegatestore.PhaseStopping:
		stoppedEvents, stoppedDeliveryID := StoppedFinishEvents(lease, finish, now)
		return GenerationFinishBatch{Events: stoppedEvents, DeliveryID: stoppedDeliveryID, Stopped: true}

	case delegatestore.PhaseRunning:
		if disposition == delegatestore.DispositionCompletedNoAction {
			if outcome == "" {
				outcome = delegatestore.OutcomeCompleted
			}
			events = []delegatestore.Event{RunFinishedEvent(lease, outcome, disposition, reason, endedAt, "", nil)}
			break
		}
		packet := TerminalErrorPacket(reason)
		if finish.Packet != nil {
			packet = CloneTerminalPacket(*finish.Packet)
		}
		if outcome == "" {
			outcome = delegatestore.OutcomeFailed
		}
		if outcome == delegatestore.OutcomeCompleted && finish.Packet == nil {
			outcome = delegatestore.OutcomeFailed
			reason = "missing_terminal"
			packet = MissingTerminalPacket()
		}
		if disposition == "" {
			disposition = PacketDisposition(packet)
		}
		deliveryID = DeliveryID(lease.DelegateID, lease.Generation)
		events = []delegatestore.Event{
			{
				Kind:       delegatestore.EventDelegateTerminalPrepared,
				DelegateID: lease.DelegateID,
				TerminalPrepared: &delegatestore.TerminalPrepared{
					Generation: lease.Generation,
					Packet:     packet,
				},
			},
			RunFinishedEvent(lease, outcome, disposition, reason, endedAt, deliveryID, nil),
		}

	default:
		return GenerationFinishBatch{Err: ErrTargetBusy}
	}

	events = FinishMetadataEvents(events, lease, finish, outcome, reason)
	if finish.HoldAttentionID != "" {
		events = append(events, AttentionHeldEvent(lease.DelegateID, finish.HoldAttentionID, lease.Generation))
	}
	closure := outcome == delegatestore.OutcomeExhausted && finish.ExhaustionResumable != nil && !*finish.ExhaustionResumable
	return GenerationFinishBatch{Events: events, DeliveryID: deliveryID, Closure: closure}
}

// SettlementPreparedEvent builds the EventDelegateTerminalPrepared event for
// CompleteSettlement.
func SettlementPreparedEvent(lease Lease, supplied *delegatestore.TerminalPacket) delegatestore.Event {
	packet := MissingTerminalPacket()
	if supplied != nil {
		packet = CloneTerminalPacket(*supplied)
	}
	return delegatestore.Event{
		Kind:       delegatestore.EventDelegateTerminalPrepared,
		DelegateID: lease.DelegateID,
		TerminalPrepared: &delegatestore.TerminalPrepared{
			Generation: lease.Generation,
			Packet:     packet,
		},
	}
}

// SupervisionDecision evaluates the supervision boundary checks after lease
// authentication and suppression checks have passed.
func SupervisionDecision(phase delegatestore.Phase, resumable, bindingReady, hasPendingSteers bool, mode SettlementMode) (SupervisionBoundary, error) {
	if phase != delegatestore.PhaseRunning || !resumable || !bindingReady {
		return SupervisionSuppress, ErrTargetBusy
	}
	if hasPendingSteers && mode == SettlementOrdinary {
		return SupervisionContinue, nil
	}
	return SupervisionProceed, nil
}
