// Package mutationstore owns the durable client-mutation journal: the stored
// representation, strict encoding and validation, retention, serialized
// read-modify-write and last committed snapshot. Session admission, execution,
// queue and interrupt decisions, and reconciliation with the transcript remain
// in package agent.
package mutationstore

import (
	"encoding/json"
	"time"

	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

// Client mutation methods journaled by the store. Agent admission and
// execution code compares these values against stored records.
const (
	MethodStart          = "turn/start"
	MethodInterrupt      = "turn/interrupt"
	MethodQueue          = "turn/queue"
	MethodSteer          = "turn/steer"
	MethodDrain          = "turn/drainAsSteer"
	MethodPromote        = "turn/promoteQueuedAsSteer"
	MethodCancel         = "turn/cancelQueued"
	MethodNotesHumanSet  = "notes/human/set"
	MethodUrlsRemove     = "urls/remove"
	MethodSessionMessage = "evener/session/message"
)

type OperationState string

const (
	OperationInFlight OperationState = "inFlight"
	OperationApplied  OperationState = "applied"
	OperationRejected OperationState = "rejected"
	OperationTerminal OperationState = "terminal"
)

type Disposition string

const (
	DispositionReserved Disposition = "reserved"
	DispositionReplayed Disposition = "replayed"
	DispositionJoined   Disposition = "joined"
)

// Preconditions records what a mutation was conditioned on, so a retry can be
// recognised as the same request. No turn id appears here because control is
// session-scoped: it applies to whatever the session is running, and the only
// preconditions left name a real object rather than a moment in time.
type Preconditions struct {
	ExpectedEntryID           string       `json:"expected_entry_id,omitempty"`
	ExpectedQueueRevision     *uint64      `json:"expected_queue_revision,omitempty"`
	ExpectedAskRevision       *uint64      `json:"expected_ask_revision,omitempty"`
	ExpectedAskBootGeneration string       `json:"expected_ask_boot_generation,omitempty"`
	AskCaptures               []AskCapture `json:"ask_captures,omitempty"`
}

// AskCapture is immutable acceptance evidence. Replacement records retain every
// source capture rather than sampling the later live set.
type AskCapture struct {
	BootGeneration string               `json:"boot_generation"`
	Revision       uint64               `json:"revision"`
	Resolution     schema.AskResolution `json:"resolution"`
}

type Rejection struct {
	Code    int               `json:"code"`
	Message string            `json:"message"`
	Data    appwire.ErrorData `json:"data"`
}

type Record struct {
	ConversationInputIDs []string                        `json:"conversation_input_ids,omitempty"`
	Actor                schema.SessionActor             `json:"actor,omitzero"`
	ClientMutationID     string                          `json:"client_mutation_id"`
	Method               string                          `json:"method"`
	Payload              json.RawMessage                 `json:"payload,omitempty"`
	Preconditions        Preconditions                   `json:"preconditions,omitzero"`
	StableTurnID         string                          `json:"stable_turn_id,omitempty"`
	StableQueueEntryIDs  []string                        `json:"stable_queue_entry_ids,omitempty"`
	PayloadHash          string                          `json:"payload_hash"`
	OperationState       OperationState                  `json:"operation_state"`
	ExecutionState       string                          `json:"execution_state"`
	ProjectionState      appwire.MutationProjectionState `json:"projection_state"`
	Result               json.RawMessage                 `json:"result,omitempty"`
	Rejection            *Rejection                      `json:"rejection,omitempty"`
	Failure              *Failure                        `json:"failure,omitempty"`
	AttemptGeneration    uint64                          `json:"attempt_generation"`
	// SettledAt stays readable so stores written while settlement timestamps
	// were persisted pass strict decoding. Nothing sets it, so omitzero never
	// writes it.
	SettledAt           time.Time            `json:"settled_at,omitzero"`
	CommandPreparations []CommandPreparation `json:"command_preparations,omitempty"`
	// SteeringKind is accepted atomically with a typed pending notification.
	// Reconstruction restores it onto the delivered steering entry.
	SteeringKind string `json:"steering_kind,omitempty"`
	// AnswerToTurnIDs is private retry intent captured at carrier claim. Only
	// a successful steering append publishes it as answer evidence.
	AnswerToTurnIDs []string `json:"answer_to_turn_ids,omitempty"`
	// Files are the attachments this mutation materialized into the session
	// scratch. They live beside the canonical payload rather than inside it:
	// the payload names each file by content hash only, so the journal stays
	// small and a retry is recognised by the bytes the user sent.
	Files []schema.AttachedFile `json:"files,omitempty"`
	// reservationReleased is process-local: it marks an in-flight record that
	// nobody carries out. Until a retry takes it over, it holds none of its
	// StableQueueEntryIDs and does not keep the daemon from retiring.
	reservationReleased bool
}

type Failure struct {
	Message string `json:"message"`
}

type QueueEntry struct {
	Actor            schema.SessionActor   `json:"actor,omitzero"`
	ID               string                `json:"id"`
	ClientMutationID string                `json:"client_mutation_id"`
	Input            []appwire.InputItem   `json:"input"`
	Files            []schema.AttachedFile `json:"files,omitempty"`
}

// CanonicalFile is the journal's typed description of one file attachment. The
// payload's own {type:"file"} item carries no Data, so this is the only place
// the recorded bytes are described: enough to settle a replay, never enough to
// carry the bytes.
type CanonicalFile struct {
	Name      string `json:"name"`
	MediaType string `json:"media_type,omitempty"`
	Marker    int    `json:"marker,omitempty"`
	SHA       string `json:"sha"`
	Size      int64  `json:"size"`
}

type BudgetReservation struct {
	TurnID string `json:"turn_id"`
	Slots  uint64 `json:"slots"`
}

// InterruptFence names the turn an accepted interrupt is ending, which every
// other durable transition compares itself against so a turn being cancelled
// cannot also be steered, queued against, or completed normally.
//
// ExpectedTurnID is the id the interrupt ACTUALLY cancelled, not the one the
// client asked for: a session-scoped interrupt supplies no target and takes the
// durable name instead. It is empty when the running turn had no durable name —
// a real state, not a missing value. Nothing then matches the fence, which is
// right: cancellation is what ends such a turn, and no accepted input exists to
// mark interrupted.
type InterruptFence struct {
	ClientMutationID string `json:"client_mutation_id"`
	ExpectedTurnID   string `json:"expected_turn_id"`
}

type PendingExecutions map[string]appwire.PendingMutation

type Snapshot struct {
	ConversationRevision uint64 `json:"conversation_revision,omitempty"`
	// HumanNote is absent until canonical authority has been established; empty is a saved clear.
	HumanNote *string `json:"human_note,omitempty"`
	Version   int     `json:"version"`
	SessionID string  `json:"session_id"`
	// ActiveTurnID is the sole durable authority used by retry-safe mutation
	// preconditions, and it names the turn that is RUNNING — not merely one a
	// client mutation reserved. Queue and steering transitions only compare it.
	//
	// Five runtime sites SET it, each while holding this store's serializer:
	// AcceptClientMutationStart and claimClientMutationStart for turns a client
	// asked for, popQueueHead for one claimed off the input queue,
	// claimSteeringCarrierInput (session_client_mutation_queue.go) for the turn
	// a steer is handed to, and mintRunningTurnID (session_active_turn.go) for
	// the turns the agent starts for itself — a goal continuation and a
	// notification wake — which have no mutation to name them and would
	// otherwise publish an id these preconditions reject. The accept side names it only when the slot is FREE:
	// a running turn keeps its name, so a start accepted behind it cannot steal
	// the slot, which would aim a Stop at the wrong turn. The claim
	// side names it UNCONDITIONALLY, and is the authority: a claim happens at a
	// turn boundary and deterministically takes the oldest pending start, so the
	// turn it names is the one about to run, while naming only a free slot would
	// let a follow-up accepted into the slot a settling turn just released keep
	// the name while the older claimed turn ran unfenced.
	//
	// Four runtime sites CLEAR it, also serialized, and the list matters more
	// than it looks, because
	// releaseRunningTurnID's compare-and-clear exists to survive them:
	// completeClientMutationTurnWithState and failClientMutationTurn clear the
	// id of the turn they settle; releaseRunningTurnID clears only an id it
	// wrote; and finalizeClientMutationInterrupt clears UNCONDITIONALLY. That
	// last one is why an unconditional release would be wrong — an interrupt can
	// free the slot while a turn is still unwinding, a turn/start can claim it,
	// and the unwinding turn would then wipe that mutation's compare-and-commit
	// target.
	//
	// One more write is NOT serialized and is not a runtime write at all:
	// forgetRunningTurnNoOneOwns normalizes the value during load, before the
	// store is serving anyone. Counting it among the runtime writers would
	// mislead a concurrency audit in the other direction.
	//
	// It does not survive the process: Load drops a
	// value no pending execution owns, because a turn that was running when
	// the daemon died is not running now, and an id nothing can settle would
	// reject every later turn/start forever.
	ActiveTurnID  string            `json:"active_turn_id,omitempty"`
	AcceptedTurns uint64            `json:"accepted_turns"`
	Journal       map[string]Record `json:"journal"`
	InputQueue    []QueueEntry      `json:"input_queue"`
	// QueueHeld parks the input queue after a Stop: the messages stay where they
	// are and nothing claims them until the user asks for one to run ("Stop
	// should cancel execution and wait", kata wms7).
	//
	// Durable because the queue it parks is durable: a daemon that restarts must
	// not treat parked messages as work to resume. There is deliberately no
	// process-local mirror -- the first attempt at this kata had one and the
	// review found it drifting on three of four writers, across restarts, and on
	// a rejected promote.
	QueueHeld bool `json:"queue_held,omitempty"`
	// SteeringHeld parks pending user steering after a Stop, mirroring QueueHeld
	// (issue #174): a Stop that lands at a turn boundary is Applied, and without
	// this gate the still-OPEN steering rail restarts the session and delivers the
	// steer to the model anyway. The steer never moves storage -- it stays in
	// PendingExecutions/SteeringOrder where it already durably lives, so causal
	// provenance is never at risk by construction (issue #146, Option C — park in
	// place). Delivery stays a steering injection ("redirect"), not a converted
	// new instruction.
	//
	// Durable for the same reason QueueHeld is: a daemon that restarts must not
	// treat the parked steer as work to resume. Cleared on the same
	// user-initiated-run triggers that clear QueueHeld (turn/start, turn/queue,
	// turn/drainAsSteer, turn/promoteQueuedAsSteer), and deliberately NOT cleared
	// on cancel-queued.
	SteeringHeld           bool                         `json:"steering_held,omitempty"`
	QueueRevision          uint64                       `json:"queue_revision"`
	NextTurnSequence       uint64                       `json:"next_turn_sequence"`
	NextQueueEntrySequence uint64                       `json:"next_queue_entry_sequence"`
	BudgetReservations     map[string]BudgetReservation `json:"budget_reservations"`
	InterruptFence         *InterruptFence              `json:"interrupt_fence,omitempty"`
	PendingExecutions      PendingExecutions            `json:"pending_executions"`
	SteeringOrder          []string                     `json:"steering_order,omitempty"`
	// DaemonSteering holds daemon-authored steering (task reminders and the
	// like) that rides the next turn boundary or becomes its own carrier.
	DaemonSteering []DaemonSteering `json:"daemon_steering,omitempty"`
	// RecoveryOutcomes keeps transcript recovery rows pending until the owner
	// confirms it wrote them, so a crash or write fault mid-recovery replays
	// them instead of losing the rows.
	RecoveryOutcomes []RecoveredOutcome `json:"recovery_outcomes,omitempty"`
}

// DaemonSteering is one durable daemon steering entry: its synthetic
// identity marks the transcript row, its reserved turn names a carrier when it
// stands alone, and kind is the events.SteeringKind* label clients render.
type DaemonSteering struct {
	ID     string `json:"id"`
	TurnID string `json:"turn_id"`
	Text   string `json:"text"`
	Kind   string `json:"kind,omitempty"`
}

// RecoveredOutcome tells the worker to record a completion row (and, when
// WriteUserText is non-empty, the missing user row first) for a turn the
// previous owner left open.
type RecoveredOutcome struct {
	TurnID           string `json:"turn_id"`
	ClientMutationID string `json:"client_mutation_id,omitempty"`
	// Status is the engine execution state the turn settles to:
	// "uncertain" or "interrupted".
	Status        string `json:"status"`
	Reason        string `json:"reason,omitempty"`
	WriteUserText string `json:"write_user_text,omitempty"`
}

// CommandPreparation is the accepted input's record of one selected command's
// preparation. An in-progress row without a completed save is uncertain:
// external shell effects and our snapshot cannot commit atomically, so that row
// never authorizes another run.
type CommandPreparation struct {
	Name  string `json:"name"`
	State string `json:"state"`
	Body  string `json:"body,omitempty"`
}

// PeerMessagePayload is what a retry of another session's message must repeat
// exactly. The sender's name and project are left out: they may change between
// a send and its retry.
type PeerMessagePayload struct {
	FromRef    string             `json:"from_ref"`
	Text       string             `json:"text"`
	Provenance *provenance.Causal `json:"provenance,omitempty"`
}
