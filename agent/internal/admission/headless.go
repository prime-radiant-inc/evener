package admission

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/conversation"
	"primeradiant.com/evener/agent/internal/model/replay"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/internal/notes"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

// ValidateSessionActor validates an actor claim for a client-mutation method.
func ValidateSessionActor(actor schema.SessionActor, method string) error {
	if actor.Kind != "agent" && (actor.AgentRef != "" || actor.AgentSessionID != "") {
		return appwire.InvalidParams("invalid session actor")
	}
	switch actor.Kind {
	case "human":
		if actor.ManagerRef == "" {
			return nil
		}
	case "manager":
		if ref, err := appwire.ParseRef(actor.ManagerRef); err == nil && ref.String() == actor.ManagerRef {
			return nil
		}
	case "agent":
		if method == mutationstore.MethodStart && actor.ManagerRef == "" && appwire.ValidRefPart(actor.AgentSessionID) {
			if _, err := appwire.ParseRef(actor.AgentRef); err == nil {
				return nil
			}
		}
	}
	return appwire.InvalidParams("invalid session actor")
}

// NormalizeError converts mutation failures into the structured AppWire contract
// at the daemon boundary.
func NormalizeError(clientMutationID string, err error) error {
	if err == nil {
		return nil
	}
	if _, ok := errors.AsType[appwire.WireError](err); ok {
		return err
	}
	if errors.Is(err, mutationstore.ErrMismatch) {
		return appwire.InvalidRequest(err.Error())
	}
	return appwire.WireError{
		Code:    appwire.CodeInternalError,
		Message: err.Error(),
		Data: appwire.ErrorData{
			EvenerErrorInfo:  appwire.ErrorMutationOutcomeUnknown,
			ClientMutationID: clientMutationID,
			MutationOutcome:  appwire.MutationOutcomeUnknown,
			RetryDisposition: appwire.RetryDispositionBlocked,
			Cause:            "persistenceUnavailable",
		},
	}
}

// HumanNoteValue normalizes a requested human note and reports whether it
// differs from the committed value.
func HumanNoteValue(snapshot *mutationstore.Snapshot, note string) (stored string, changed bool) {
	current := ""
	if snapshot.HumanNote != nil {
		current = *snapshot.HumanNote
	}
	stored = notes.NormalizeWhiteboard(note)
	return stored, stored != current
}

// ApplyHumanNoteCommit stores the canonical note and returns the projection its
// receipt reports.
func ApplyHumanNoteCommit(snapshot *mutationstore.Snapshot, record *mutationstore.Record, stored string, changed bool) appwire.MutationProjectionState {
	projection := appwire.MutationProjectionRemoved
	if changed {
		ReserveTurnID(snapshot, record)
		record.SteeringKind = events.SteeringKindHumanNote
		var text string
		if stored == "" {
			text = conversation.HumanNoteSteerPrefix + " (whiteboard cleared)"
		} else {
			text = notes.FormatField(conversation.HumanNoteSteerPrefix, stored)
		}
		AddPendingSteering(snapshot, record, []appwire.InputItem{{Type: "text", Text: text}})
		projection = mutationstore.AcceptedProjection(record.Method)
	}
	snapshot.HumanNote = &stored
	return projection
}

// HeadlessConfig configures a headless client-mutation store.
type HeadlessConfig struct {
	// UpdateMeta persists URL removals into session metadata before the removal
	// receipt is marked reflected. Nil skips the metadata projection.
	UpdateMeta func(mutate func(*schema.SessionMeta)) error
}

// HeadlessStore runs client mutations for an owner with no native Session (an
// ACP worker) over the same durable journal and snapshot validation the native
// daemon uses. It is safe for concurrent callers.
type HeadlessStore struct {
	mu    sync.Mutex
	store *mutationstore.Store
	cfg   HeadlessConfig
}

// NewHeadlessStore loads the session's existing snapshot, or starts an empty
// one, and prepares the headless store wrapper around it.
func NewHeadlessStore(stateDir, sessionID string, cfg HeadlessConfig) (*HeadlessStore, error) {
	if err := schema.ValidateSessionID(sessionID); err != nil {
		return nil, err
	}
	store, err := mutationstore.New(afero.NewOsFs(), stateDir, sessionID, mutationstore.Faults{})
	if err != nil {
		return nil, err
	}
	return &HeadlessStore{store: store, cfg: cfg}, nil
}

// NewHeadlessStoreFrom wraps an existing mutation store in a HeadlessStore.
func NewHeadlessStoreFrom(store *mutationstore.Store, cfg HeadlessConfig) *HeadlessStore {
	return &HeadlessStore{store: store, cfg: cfg}
}

// Store returns the underlying mutation store.
func (s *HeadlessStore) Store() *mutationstore.Store {
	return s.store
}

// WithStoreLock runs fn with HeadlessStore's serializer held, passing the
// underlying mutation store.
func (s *HeadlessStore) WithStoreLock(fn func(store *mutationstore.Store) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return fn(s.store)
}

// HeadlessInputKind names the input a claimed prompt carries.
type HeadlessInputKind string

const (
	// HeadlessInputStart is a turn/start prompt.
	HeadlessInputStart HeadlessInputKind = "start"
	// HeadlessInputQueue is a queued message becoming its turn.
	HeadlessInputQueue HeadlessInputKind = "queue"
	// HeadlessInputSteering is a carrier turn whose only input is pending user steering.
	HeadlessInputSteering HeadlessInputKind = "steering"
)

// HeadlessSteeringInput is one pending steering entry claimed for a prompt turn.
type HeadlessSteeringInput struct {
	ClientMutationID     string
	StableTurnID         string
	Text                 string
	Actor                schema.SessionActor
	Source               string
	SteeringKind         string
	ConversationInputIDs []string
	Provenance           *provenance.Causal
}

// HeadlessInputClaim is the input one ACP prompt turn delivers.
type HeadlessInputClaim struct {
	Kind             HeadlessInputKind
	ClientMutationID string
	Actor            schema.SessionActor
	TurnID           string
	Text             string
	QueuedEntryIDs   []string
	Steering         []HeadlessSteeringInput
}

// HeadlessInterruptSample is the worker's live view of the turn a Stop cancels.
type HeadlessInterruptSample struct {
	Running               bool
	SessionProcessing     bool
	ExecutionRunning      bool
	ExecutionTurnID       string
	CancelAndWait         func()
	RecordedSteering      func(clientMutationID string) string
	ClaimedQueuedRecorded map[string]bool
	DurabilityProbe       func() error
}

// HeadlessTranscriptTurn is the transcript's mark for one client mutation.
type HeadlessTranscriptTurn struct {
	TurnID       string
	StableTurnID string
	User         bool
	Steering     bool
	Failure      bool
}

// HeadlessCompletion is a recorded completion row's outcome.
type HeadlessCompletion struct {
	Status    schema.TurnCompletionStatus
	Uncertain bool
}

// HeadlessTranscriptIndex is the transcript view passed to RecoverTranscribed.
type HeadlessTranscriptIndex struct {
	Turns       map[string]HeadlessTranscriptTurn
	Completions map[string]HeadlessCompletion
}

// HeadlessRecoveredOutcome tells the worker to record a completion row for a
// turn the previous owner left open.
type HeadlessRecoveredOutcome struct {
	TurnID           string `json:"turn_id"`
	ClientMutationID string `json:"client_mutation_id,omitempty"`
	Status           string `json:"status"`
	Reason           string `json:"reason,omitempty"`
	WriteUserText    string `json:"write_user_text,omitempty"`
}

// HeadlessRecovery is the result of reconciling a reopened snapshot against the transcript.
type HeadlessRecovery struct {
	Outcomes []HeadlessRecoveredOutcome
}

// HeadlessUserInputTurn builds the transcript row for a start or queued input
// the headless engine claimed.
func HeadlessUserInputTurn(clientMutationID, stableTurnID, text string, actor schema.SessionActor) schema.Turn {
	turn := schema.NewTurn(schema.TurnUserInput, llm.User(text))
	turn.ClientMutationID = clientMutationID
	turn.StableTurnID = stableTurnID
	conversation.SetInputAuthor(&turn, actor)
	if clientMutationID != "" {
		turn.ConversationInputIDs = []string{"client:" + clientMutationID}
	}
	return turn
}

// HeadlessSteeringTurn builds the user-sourced steering row for a steer the
// headless engine delivers with a prompt turn.
func HeadlessSteeringTurn(steer HeadlessSteeringInput, owningTurnID string) schema.Turn {
	turn := schema.NewTurn(schema.TurnSteering, llm.User(steer.Text))
	turn.SteeringSource = steer.Source
	turn.SteeringKind = steer.SteeringKind
	turn.ClientMutationID = steer.ClientMutationID
	turn.StableTurnID = steer.StableTurnID
	turn.OwningTurnID = owningTurnID
	turn.Actor = conversation.TurnActor(steer.Actor)
	if steer.Source == events.SteeringSourceUser {
		ids := slices.Clone(steer.ConversationInputIDs)
		if len(ids) == 0 && steer.ClientMutationID != "" {
			ids = []string{"client:" + steer.ClientMutationID}
		}
		turn.ConversationInputIDs = ids
		turn.Authorship = conversation.HumanTranscriptAuthorship()
	}
	return turn
}

type headlessInputSpec struct {
	actor                schema.SessionActor
	method               string
	id                   string
	payload              any
	input                *[]appwire.InputItem
	preconditions        mutationstore.Preconditions
	allowDuringInterrupt bool
	requireIdle          bool
	idleBlocked          bool
}

func (s *HeadlessStore) acceptInput(
	spec headlessInputSpec,
	prepare mutationstore.Prepare,
	effect mutationstore.Effect,
) (mutationstore.Lookup, error) {
	if spec.input != nil {
		input, err := appwire.NormalizeVoicePresentationInput(*spec.input, spec.method, spec.actor.Kind, s.store.SessionID())
		if err != nil {
			return mutationstore.Lookup{}, appwire.InvalidParams(err.Error())
		}
		*spec.input = input.Items
	}
	request, err := mutationstore.NewRequest(spec.method, spec.id, spec.payload)
	if err != nil {
		return mutationstore.Lookup{}, err
	}
	if spec.actor.Kind != "" {
		if err := ValidateSessionActor(spec.actor, spec.method); err != nil {
			return mutationstore.Lookup{}, err
		}
		request.Actor = spec.actor
	}
	request.Preconditions = spec.preconditions
	lookup, err := s.store.ExecuteAtomic(request, func(snapshot *mutationstore.Snapshot, record *mutationstore.Record) error {
		if snapshot.InterruptFence != nil && !spec.allowDuringInterrupt {
			if spec.requireIdle {
				return appwire.TargetBusy("turn interrupt is pending").NotAccepted(spec.id)
			}
			mutationstore.Reject(record, appwire.Conflict("turn interrupt is pending"))
			return nil
		}
		if spec.requireIdle && spec.idleBlocked {
			return appwire.TargetBusy("target session is busy").NotAccepted(spec.id)
		}
		if err := prepare(snapshot, record); err != nil {
			return err
		}
		if record.OperationState != mutationstore.OperationRejected {
			NameConversationInputs(snapshot, record, spec.input != nil && len(*spec.input) > 0)
		}
		return nil
	}, effect)
	if err != nil {
		return mutationstore.Lookup{}, err
	}
	if lookup.Record.OperationState == mutationstore.OperationRejected {
		return mutationstore.Lookup{}, mutationstore.RejectionError(lookup.Record)
	}
	return lookup, nil
}

func rejectAskFencePreconditions(revision *uint64, bootGeneration string) error {
	if revision != nil || bootGeneration != "" {
		return appwire.InvalidParams("this thread does not accept native answers")
	}
	return nil
}

// acceptAndReplay runs acceptInput and unmarshals the journaled response on a
// replay so the 6 Accept* handlers share one path.
func acceptAndReplay[Resp any](
	s *HeadlessStore,
	spec headlessInputSpec,
	response *Resp,
	receipt func(*Resp) *appwire.MutationReceipt,
	prepare mutationstore.Prepare,
	effect mutationstore.Effect,
) (Resp, mutationstore.Lookup, error) {
	lookup, err := s.acceptInput(spec, prepare, effect)
	if err != nil {
		var zero Resp
		return zero, mutationstore.Lookup{}, err
	}
	if lookup.Disposition == mutationstore.DispositionReplayed {
		var replayed Resp
		if err := mutationstore.Replay(lookup.Record, &replayed, receipt(&replayed)); err != nil {
			return replayed, lookup, err
		}
		return replayed, lookup, nil
	}
	return *response, lookup, nil
}

// AcceptTurnQueue durably accepts or replays one queued input on a headless store.
func (s *HeadlessStore) AcceptTurnQueue(params appwire.TurnQueueParams, actor schema.SessionActor) (appwire.TurnQueueResponse, error) {
	if err := rejectAskFencePreconditions(params.ExpectedAskRevision, params.ExpectedAskBootGeneration); err != nil {
		return appwire.TurnQueueResponse{}, err
	}
	var response appwire.TurnQueueResponse
	out, _, err := acceptAndReplay(s, headlessInputSpec{
		actor:         actor,
		method:        mutationstore.MethodQueue,
		id:            params.ClientMutationID,
		payload:       &params,
		input:         &params.Input,
		preconditions: mutationstore.Preconditions{ExpectedAskRevision: params.ExpectedAskRevision, ExpectedAskBootGeneration: params.ExpectedAskBootGeneration},
	}, &response, func(r *appwire.TurnQueueResponse) *appwire.MutationReceipt { return &r.Receipt },
		func(snapshot *mutationstore.Snapshot, record *mutationstore.Record) error {
			return PrepareQueue(snapshot, record, &params, nil)
		},
		func(snapshot *mutationstore.Snapshot, record *mutationstore.Record) error {
			return ApplyQueue(s.store.SessionID(), snapshot, record, &params, &response)
		},
	)
	return out, err
}

// AcceptDaemonSteer queues daemon-authored steering for the next turn boundary
// or carrier turn when idle.
func (s *HeadlessStore) AcceptDaemonSteer(text, kind string, replaceKinds ...string) error {
	if strings.TrimSpace(text) == "" {
		return appwire.InvalidParams("steering text is required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.store.Mutate(func(snapshot *mutationstore.Snapshot) error {
		if len(replaceKinds) > 0 {
			replace := make(map[string]bool, len(replaceKinds))
			for _, replaceKind := range replaceKinds {
				replace[replaceKind] = true
			}
			snapshot.DaemonSteering = slices.DeleteFunc(snapshot.DaemonSteering, func(entry mutationstore.DaemonSteering) bool {
				return replace[entry.Kind]
			})
		}
		var id, turnID string
		for {
			snapshot.NextTurnSequence++
			seq := snapshot.NextTurnSequence
			id = fmt.Sprintf("daemon-steer-%d", seq)
			if _, used := snapshot.Journal[id]; used {
				continue
			}
			turnID = appwire.ClientMutationTurnID(seq)
			break
		}
		snapshot.DaemonSteering = append(snapshot.DaemonSteering, mutationstore.DaemonSteering{
			ID:     id,
			TurnID: turnID,
			Text:   text,
			Kind:   kind,
		})
		return nil
	})
}

// AcceptTurnSteer durably accepts or replays one steering input on a headless store.
func (s *HeadlessStore) AcceptTurnSteer(params appwire.TurnSteerParams, actor schema.SessionActor) (appwire.TurnSteerResponse, error) {
	if err := rejectAskFencePreconditions(params.ExpectedAskRevision, params.ExpectedAskBootGeneration); err != nil {
		return appwire.TurnSteerResponse{}, err
	}
	var response appwire.TurnSteerResponse
	out, _, err := acceptAndReplay(s, headlessInputSpec{
		actor:         actor,
		method:        mutationstore.MethodSteer,
		id:            params.ClientMutationID,
		payload:       &params,
		input:         &params.Input,
		preconditions: mutationstore.Preconditions{ExpectedAskRevision: params.ExpectedAskRevision, ExpectedAskBootGeneration: params.ExpectedAskBootGeneration},
	}, &response, func(r *appwire.TurnSteerResponse) *appwire.MutationReceipt { return &r.Receipt },
		func(snapshot *mutationstore.Snapshot, record *mutationstore.Record) error {
			return PrepareSteer(snapshot, record, &params)
		},
		func(snapshot *mutationstore.Snapshot, record *mutationstore.Record) error {
			return ApplySteer(s.store.SessionID(), snapshot, record, &params, &response)
		},
	)
	return out, err
}

// AcceptTurnDrainAsSteer durably drains the queue as one steering message.
func (s *HeadlessStore) AcceptTurnDrainAsSteer(params appwire.TurnDrainAsSteerParams, actor schema.SessionActor) (appwire.TurnDrainAsSteerResponse, error) {
	var response appwire.TurnDrainAsSteerResponse
	out, _, err := acceptAndReplay(s, headlessInputSpec{
		actor:         actor,
		method:        mutationstore.MethodDrain,
		id:            params.ClientMutationID,
		payload:       &params,
		input:         &params.Input,
		preconditions: mutationstore.Preconditions{ExpectedQueueRevision: &params.ExpectedQueueRevision},
	}, &response, func(r *appwire.TurnDrainAsSteerResponse) *appwire.MutationReceipt { return &r.Receipt },
		func(snapshot *mutationstore.Snapshot, record *mutationstore.Record) error {
			return PrepareDrainAsSteer(snapshot, record, &params)
		},
		func(snapshot *mutationstore.Snapshot, record *mutationstore.Record) error {
			return ApplyDrainAsSteer(s.store.SessionID(), snapshot, record, &params, &response, nil)
		},
	)
	return out, err
}

// AcceptTurnPromoteQueuedAsSteer durably promotes one queued entry to steering.
func (s *HeadlessStore) AcceptTurnPromoteQueuedAsSteer(params appwire.TurnPromoteQueuedAsSteerParams, actor schema.SessionActor) (appwire.TurnPromoteQueuedAsSteerResponse, error) {
	var response appwire.TurnPromoteQueuedAsSteerResponse
	out, _, err := acceptAndReplay(s, headlessInputSpec{
		actor:         actor,
		method:        mutationstore.MethodPromote,
		id:            params.ClientMutationID,
		payload:       &params,
		preconditions: mutationstore.Preconditions{ExpectedEntryID: params.ExpectedEntryID},
	}, &response, func(r *appwire.TurnPromoteQueuedAsSteerResponse) *appwire.MutationReceipt { return &r.Receipt },
		func(snapshot *mutationstore.Snapshot, record *mutationstore.Record) error {
			return PreparePromoteQueued(snapshot, record, &params)
		},
		func(snapshot *mutationstore.Snapshot, record *mutationstore.Record) error {
			return ApplyPromoteQueued(s.store.SessionID(), snapshot, record, &params, &response, nil)
		},
	)
	return out, err
}

// AcceptTurnCancelQueued durably removes one queued entry without consuming it.
func (s *HeadlessStore) AcceptTurnCancelQueued(params appwire.TurnCancelQueuedParams) (appwire.TurnCancelQueuedResponse, error) {
	var response appwire.TurnCancelQueuedResponse
	out, _, err := acceptAndReplay(s, headlessInputSpec{
		method:               mutationstore.MethodCancel,
		id:                   params.ClientMutationID,
		payload:              &params,
		preconditions:        mutationstore.Preconditions{ExpectedEntryID: params.ExpectedEntryID},
		allowDuringInterrupt: true,
	}, &response, func(r *appwire.TurnCancelQueuedResponse) *appwire.MutationReceipt { return &r.Receipt },
		func(snapshot *mutationstore.Snapshot, record *mutationstore.Record) error {
			return PrepareCancelQueued(snapshot, record, &params)
		},
		func(snapshot *mutationstore.Snapshot, record *mutationstore.Record) error {
			return mutationstore.ApplyCancelQueued(s.store.SessionID(), snapshot, record, &response, nil)
		},
	)
	return out, err
}

// ConversationProvenance derives materialized input provenance for an owner
// with no native Session.
func (s *HeadlessStore) ConversationProvenance() *appwire.ConversationProvenanceState {
	snapshot := s.store.Committed()
	state := &appwire.ConversationProvenanceState{
		Version:        1,
		Authoritative:  true,
		InstanceID:     s.store.SessionID(),
		Revision:       snapshot.ConversationRevision,
		AdmittedInputs: []string{},
		RetiredInputs:  []string{},
		Frontiers:      []appwire.ConversationFrontier{},
	}
	admitted := make(map[string]bool)
	retired := make(map[string]bool)
	for _, entry := range snapshot.InputQueue {
		if len(snapshot.Journal[entry.ClientMutationID].ConversationInputIDs) == 0 {
			state.Authoritative = false
		}
	}
	for id, pending := range snapshot.PendingExecutions {
		if pending.Method != mutationstore.MethodSessionMessage && len(pending.Input) > 0 && len(snapshot.Journal[id].ConversationInputIDs) == 0 {
			state.Authoritative = false
		}
	}
	for _, record := range snapshot.Journal {
		if record.OperationState == mutationstore.OperationRejected || record.OperationState == mutationstore.OperationInFlight {
			continue
		}
		for _, id := range record.ConversationInputIDs {
			admitted[id] = true
			if record.ExecutionState == "canceled" {
				retired[id] = true
			}
		}
	}
	for id := range admitted {
		state.AdmittedInputs = append(state.AdmittedInputs, id)
	}
	for id := range retired {
		state.RetiredInputs = append(state.RetiredInputs, id)
	}
	slices.Sort(state.AdmittedInputs)
	slices.Sort(state.RetiredInputs)
	return state
}

// QueueProjection returns the reconstructible queue and pending-input view.
func (s *HeadlessStore) QueueProjection() (appwire.QueueState, []appwire.PendingMutation) {
	queue, pending, _ := s.QueueProjectionSnapshot()
	return queue, pending
}

// QueueProjectionSnapshot returns the queue and pending-input view together
// with the mutation-store revision it was read at.
func (s *HeadlessStore) QueueProjectionSnapshot() (appwire.QueueState, []appwire.PendingMutation, uint64) {
	snapshot := s.store.Committed()
	queue, pending := QueueProjection(snapshot)
	return queue, pending, snapshot.ConversationRevision
}

// MutationStatus reports the durable state of the named mutations.
func (s *HeadlessStore) MutationStatus(ids []string) []appwire.MutationReceipt {
	if len(ids) == 0 {
		return []appwire.MutationReceipt{}
	}
	snapshot := s.store.Committed()
	receipts := make([]appwire.MutationReceipt, 0, len(ids))
	for _, id := range ids {
		record, ok := snapshot.Journal[id]
		if !ok {
			continue
		}
		switch record.OperationState {
		case mutationstore.OperationApplied, mutationstore.OperationTerminal:
			receipt := mutationstore.Receipt(s.store.SessionID(), record, appwire.MutationDispositionApplied, record.ProjectionState)
			if consumed := ConsumedMutationIDsFromResult(record.Result); len(consumed) > 0 {
				receipt.ConsumedClientMutationIDs = consumed
			}
			receipts = append(receipts, receipt)
		case mutationstore.OperationInFlight:
			if record.Method == mutationstore.MethodInterrupt {
				receipts = append(receipts, mutationstore.Receipt(s.store.SessionID(), record, appwire.MutationDispositionApplied, appwire.MutationProjectionReflected))
			}
		}
	}
	return receipts
}

// MutationActor returns the actor recorded with a client mutation, or the human
// actor when the journal holds none for it.
func (s *HeadlessStore) MutationActor(clientMutationID string) schema.SessionActor {
	if clientMutationID != "" {
		if record, ok := s.store.Committed().Journal[clientMutationID]; ok && record.Actor.Kind != "" {
			return record.Actor
		}
	}
	return schema.SessionActor{Kind: "human"}
}

func headlessStartStatus(record mutationstore.Record) string {
	if record.OperationState != mutationstore.OperationTerminal {
		return appwire.TurnStatusInProgress
	}
	switch record.ExecutionState {
	case "terminal":
		return appwire.TurnStatusCompleted
	case "interrupted", "uncertain":
		return appwire.TurnStatusInterrupted
	case "failed":
		return appwire.TurnStatusFailed
	default:
		return appwire.TurnStatusInProgress
	}
}

// AcceptTurnStart durably accepts or replays one turn/start on a headless store.
func (s *HeadlessStore) AcceptTurnStart(params appwire.TurnStartParams, actor schema.SessionActor, idleBlocked bool) (appwire.TurnStartResponse, error) {
	if err := rejectAskFencePreconditions(params.ExpectedAskRevision, params.ExpectedAskBootGeneration); err != nil {
		return appwire.TurnStartResponse{}, err
	}
	var response appwire.TurnStartResponse
	out, lookup, err := acceptAndReplay(s, headlessInputSpec{
		actor:         actor,
		method:        mutationstore.MethodStart,
		id:            params.ClientMutationID,
		payload:       &params,
		input:         &params.Input,
		requireIdle:   params.RequireIdle,
		idleBlocked:   idleBlocked,
		preconditions: mutationstore.Preconditions{ExpectedAskRevision: params.ExpectedAskRevision, ExpectedAskBootGeneration: params.ExpectedAskBootGeneration},
	}, &response, func(r *appwire.TurnStartResponse) *appwire.MutationReceipt { return &r.Receipt },
		func(snapshot *mutationstore.Snapshot, record *mutationstore.Record) error {
			return PrepareStart(snapshot, record, params, false, nil)
		},
		func(snapshot *mutationstore.Snapshot, record *mutationstore.Record) error {
			return ApplyStart(s.store.SessionID(), snapshot, record, &params, &response)
		},
	)
	if err != nil {
		return appwire.TurnStartResponse{}, err
	}
	if lookup.Disposition == mutationstore.DispositionReplayed {
		out.Turn.Status = headlessStartStatus(lookup.Record)
	}
	return out, nil
}

func headlessSteeringInputs(snapshot *mutationstore.Snapshot, askPending bool) []HeadlessSteeringInput {
	var out []HeadlessSteeringInput
	holdPeers := askPending && !slices.ContainsFunc(snapshot.SteeringOrder, func(id string) bool {
		origin := conversation.SteeringOriginFromJournal(snapshot.Journal, id)
		return snapshot.PendingExecutions[id].ExecutionState == "accepted" && SteeringAnswersAsk(origin.Source(), origin, "")
	})
	for _, id := range snapshot.SteeringOrder {
		pending, ok := snapshot.PendingExecutions[id]
		if !ok || pending.ExecutionState != "accepted" {
			continue
		}
		if holdPeers && pending.Method == mutationstore.MethodSessionMessage {
			continue
		}
		queued := HydrateInput(pending.Input)
		origin := conversation.SteeringOriginFromJournal(snapshot.Journal, id)
		out = append(out, HeadlessSteeringInput{
			ClientMutationID:     id,
			StableTurnID:         pending.TurnID,
			Text:                 replay.RebuiltSteeringText(origin, queued.Text),
			Actor:                PendingSteeringActor(pending),
			Source:               origin.Source(),
			SteeringKind:         origin.SteeringKind(),
			ConversationInputIDs: slices.Clone(snapshot.Journal[id].ConversationInputIDs),
			Provenance:           PeerMessageProvenance(snapshot.Journal[id]),
		})
	}
	for _, entry := range snapshot.DaemonSteering {
		out = append(out, HeadlessSteeringInput{
			ClientMutationID: entry.ID,
			StableTurnID:     entry.TurnID,
			Text:             entry.Text,
			SteeringKind:     entry.Kind,
		})
	}
	return out
}

func joinHeadlessSteering(steering []HeadlessSteeringInput) string {
	parts := make([]string, 0, len(steering))
	for _, entry := range steering {
		if entry.Text != "" {
			parts = append(parts, entry.Text)
		}
	}
	return strings.Join(parts, "\n\n")
}

// ClaimNextTurn claims the next runnable input turn, or reports ok=false when
// the thread is idle or every runnable input is parked.
func (s *HeadlessStore) ClaimNextTurn(askPending bool) (HeadlessInputClaim, bool, error) {
	var claim HeadlessInputClaim
	found := false
	err := s.store.Mutate(func(snapshot *mutationstore.Snapshot) error {
		if snapshot.InterruptFence != nil || !ActiveSlotFree(snapshot) {
			return nil
		}
		startIDs := make([]string, 0, 1)
		for id, pending := range snapshot.PendingExecutions {
			if pending.Method != mutationstore.MethodStart || pending.ExecutionState != "accepted" || StartParked(snapshot, pending) {
				continue
			}
			startIDs = append(startIDs, id)
		}
		slices.SortFunc(startIDs, func(a, b string) int {
			aID := snapshot.PendingExecutions[a].TurnID
			bID := snapshot.PendingExecutions[b].TurnID
			aSeq, aOK := StartSequence(aID)
			bSeq, bOK := StartSequence(bID)
			switch {
			case aOK && bOK:
				return cmp.Compare(aSeq, bSeq)
			case aOK:
				return -1
			case bOK:
				return 1
			default:
				return strings.Compare(aID, bID)
			}
		})
		queueFirst := QueueHeadClaimable(snapshot, SteeringSample{})
		if len(startIDs) > 0 && !queueFirst && !SteeringWaitsAheadOfStart(snapshot, nil, false, snapshot.PendingExecutions[startIDs[0]]) {
			id := startIDs[0]
			pending := snapshot.PendingExecutions[id]
			ClaimStart(snapshot, id, pending, snapshot.Journal[id])
			queued := HydrateInput(pending.Input)
			claim = HeadlessInputClaim{
				Kind:             HeadlessInputStart,
				ClientMutationID: id,
				Actor:            schema.SessionActor(pending.Actor),
				TurnID:           pending.TurnID,
				Text:             queued.Text,
				QueuedEntryIDs:   slices.Clone(pending.QueueEntryIDs),
			}
			if !snapshot.SteeringHeld {
				claim.Steering = headlessSteeringInputs(snapshot, false)
			}
			found = true
			return nil
		}
		if queueFirst {
			entry, _, ok := ClaimQueueHead(snapshot, true)
			if !ok {
				return nil
			}
			queued := HydrateInput(entry.Input)
			claim = HeadlessInputClaim{
				Kind:             HeadlessInputQueue,
				ClientMutationID: entry.ClientMutationID,
				Actor:            entry.Actor,
				TurnID:           snapshot.ActiveTurnID,
				Text:             queued.Text,
				QueuedEntryIDs:   []string{entry.ID},
			}
			if !snapshot.SteeringHeld {
				claim.Steering = headlessSteeringInputs(snapshot, false)
			}
			found = true
			return nil
		}
		if id, turnID := ClaimableSteeringCarrier(snapshot, nil, false, false, askPending); id != "" && turnID != "" {
			steering := headlessSteeringInputs(snapshot, askPending)
			if len(steering) > 0 {
				snapshot.ActiveTurnID = turnID
				claim = HeadlessInputClaim{
					Kind:             HeadlessInputSteering,
					ClientMutationID: id,
					TurnID:           turnID,
					Text:             joinHeadlessSteering(steering),
					Steering:         steering,
				}
				found = true
			}
		}
		return nil
	})
	if err != nil {
		return HeadlessInputClaim{}, false, err
	}
	return claim, found, nil
}

// IncorporateClaim records that the claimed prompt's user and steering rows
// were written to the transcript.
func (s *HeadlessStore) IncorporateClaim(claim HeadlessInputClaim) error {
	return s.store.Mutate(func(snapshot *mutationstore.Snapshot) error {
		if pending, ok := snapshot.PendingExecutions[claim.ClientMutationID]; ok {
			switch pending.Method {
			case mutationstore.MethodStart, mutationstore.MethodQueue:
				record, ok := snapshot.Journal[claim.ClientMutationID]
				if !ok {
					return fmt.Errorf("claimed client mutation %q has no journal record", claim.ClientMutationID)
				}
				record.ExecutionState = "incorporated"
				record.ProjectionState = appwire.MutationProjectionReflected
				pending.ExecutionState = "incorporated"
				pending.ProjectionState = appwire.MutationProjectionReflected
				snapshot.Journal[claim.ClientMutationID] = record
				snapshot.PendingExecutions[claim.ClientMutationID] = pending
			}
		}
		deliveredDaemon := make(map[string]bool)
		for _, steer := range claim.Steering {
			if steer.Source == "" {
				deliveredDaemon[steer.ClientMutationID] = true
				continue
			}
			if _, ok := snapshot.PendingExecutions[steer.ClientMutationID]; !ok {
				continue
			}
			FinalizeSteering(snapshot, steer.ClientMutationID, "incorporated")
		}
		if len(deliveredDaemon) > 0 {
			snapshot.DaemonSteering = slices.DeleteFunc(snapshot.DaemonSteering, func(entry mutationstore.DaemonSteering) bool {
				return deliveredDaemon[entry.ID]
			})
		}
		return nil
	})
}

// ReturnClaim puts a claim back when the worker could not start its prompt.
func (s *HeadlessStore) ReturnClaim(claim HeadlessInputClaim) error {
	return s.store.Mutate(func(snapshot *mutationstore.Snapshot) error {
		pending, ok := snapshot.PendingExecutions[claim.ClientMutationID]
		if ok && pending.ExecutionState == "claimed" {
			record := snapshot.Journal[claim.ClientMutationID]
			if err := ReturnClaimedInput(snapshot, claim.ClientMutationID, pending, &record); err != nil {
				return err
			}
		}
		if snapshot.ActiveTurnID == claim.TurnID {
			snapshot.ActiveTurnID = ""
		}
		return nil
	})
}

// CompleteTurn settles one claimed prompt turn.
func (s *HeadlessStore) CompleteTurn(claim HeadlessInputClaim, executionState string) error {
	return s.store.Mutate(func(snapshot *mutationstore.Snapshot) error {
		if pending, ok := snapshot.PendingExecutions[claim.ClientMutationID]; ok {
			record := snapshot.Journal[claim.ClientMutationID]
			switch pending.Method {
			case mutationstore.MethodQueue, mutationstore.MethodStart:
				if pending.ExecutionState == "claimed" {
					if err := ReturnClaimedInput(snapshot, claim.ClientMutationID, pending, &record); err != nil {
						return err
					}
				} else {
					record.OperationState = mutationstore.OperationTerminal
					record.ExecutionState = executionState
					if snapshot.InterruptFence != nil && snapshot.InterruptFence.ExpectedTurnID == pending.TurnID && executionState != "terminal" {
						record.ExecutionState = "interrupted"
					}
					record.ProjectionState = appwire.MutationProjectionReflected
					record.Payload = nil
					snapshot.Journal[claim.ClientMutationID] = record
					delete(snapshot.PendingExecutions, claim.ClientMutationID)
					delete(snapshot.BudgetReservations, claim.ClientMutationID)
				}
			}
		}
		if snapshot.ActiveTurnID == claim.TurnID {
			snapshot.ActiveTurnID = ""
		}
		if snapshot.InterruptFence != nil && snapshot.InterruptFence.ExpectedTurnID == claim.TurnID {
			recorded := func(string) string { return "" }
			if _, err := FinalizeInterrupt(snapshot, s.store.SessionID(), recorded, nil); err != nil {
				return err
			}
		}
		return nil
	})
}

// InterruptTurn accepts or replays one Stop, cancels the running prompt through
// sample.CancelAndWait, and finalizes the fence.
func (s *HeadlessStore) InterruptTurn(
	params appwire.TurnInterruptParams,
	sample HeadlessInterruptSample,
) (appwire.TurnInterruptResponse, error) {
	request, err := mutationstore.NewRequest(mutationstore.MethodInterrupt, params.ClientMutationID, params)
	if err != nil {
		return appwire.TurnInterruptResponse{}, err
	}
	lookup, err := s.store.ReservePrepared(request, func(snapshot *mutationstore.Snapshot, record *mutationstore.Record) error {
		ReserveStop(snapshot, record, StopSample{
			Running:          sample.Running,
			Processing:       sample.SessionProcessing,
			ExecutionRunning: sample.ExecutionRunning,
			ExecutionTurnID:  sample.ExecutionTurnID,
		})
		return nil
	})
	if err != nil {
		return appwire.TurnInterruptResponse{}, err
	}
	if lookup.Record.OperationState == mutationstore.OperationRejected {
		return appwire.TurnInterruptResponse{}, mutationstore.RejectionError(lookup.Record)
	}
	if lookup.Disposition == mutationstore.DispositionReplayed {
		s.store.ClearInterruptCallbackCompleted(params.ClientMutationID)
		return InterruptResponseFromRecord(lookup.Record, appwire.MutationDispositionReplayed)
	}
	if lookup.Disposition == mutationstore.DispositionJoined {
		return appwire.TurnInterruptResponse{
			Receipt: mutationstore.Receipt(s.store.SessionID(), lookup.Record, appwire.MutationDispositionReplayed, appwire.MutationProjectionReflected),
		}, nil
	}
	if lookup.Lease == nil {
		return appwire.TurnInterruptResponse{}, appwire.InternalError("interrupt mutation owner is missing")
	}
	response, err := s.finishInterruptMutation(lookup, params, sample)
	lookup.Lease.Release()
	return response, err
}

func (s *HeadlessStore) finishInterruptMutation(
	lookup mutationstore.Lookup,
	params appwire.TurnInterruptParams,
	sample HeadlessInterruptSample,
) (appwire.TurnInterruptResponse, error) {
	if sample.CancelAndWait != nil && !s.store.InterruptCallbackCompleted(params.ClientMutationID) {
		sample.CancelAndWait()
		current, terminal, err := s.store.MarkInterruptCallbackCompleted(lookup.Lease)
		if err != nil {
			return appwire.TurnInterruptResponse{}, err
		}
		if terminal {
			s.store.ClearInterruptCallbackCompleted(params.ClientMutationID)
			return InterruptResponseFromRecord(current, appwire.MutationDispositionApplied)
		}
	}
	current := s.store.Committed().Journal[params.ClientMutationID]
	if current.OperationState == mutationstore.OperationTerminal {
		s.store.ClearInterruptCallbackCompleted(params.ClientMutationID)
		return InterruptResponseFromRecord(current, appwire.MutationDispositionApplied)
	}
	if sample.DurabilityProbe != nil {
		if err := sample.DurabilityProbe(); err != nil {
			return appwire.TurnInterruptResponse{}, err
		}
	}
	recorded := sample.RecordedSteering
	if recorded == nil {
		recorded = func(string) string { return "" }
	}
	if err := s.store.Update(lookup.Lease, func(snapshot *mutationstore.Snapshot, record *mutationstore.Record) error {
		if _, err := FinalizeInterrupt(snapshot, s.store.SessionID(), recorded, sample.ClaimedQueuedRecorded); err != nil {
			return err
		}
		terminal, ok := snapshot.Journal[record.ClientMutationID]
		if !ok {
			return fmt.Errorf("interrupt mutation %q has no terminal journal record", record.ClientMutationID)
		}
		*record = terminal
		return nil
	}); err != nil {
		current := s.store.Committed().Journal[params.ClientMutationID]
		if current.OperationState == mutationstore.OperationTerminal {
			s.store.ClearInterruptCallbackCompleted(params.ClientMutationID)
			return InterruptResponseFromRecord(current, appwire.MutationDispositionApplied)
		}
		return appwire.TurnInterruptResponse{}, err
	}
	s.store.ClearInterruptCallbackCompleted(params.ClientMutationID)
	return InterruptResponseFromRecord(s.store.Committed().Journal[params.ClientMutationID], appwire.MutationDispositionApplied)
}

// RecordedSteering reports the terminal state the transcript entry for id stands
// for, or "" when no steering outcome is recorded.
func (index HeadlessTranscriptIndex) RecordedSteering(id string) string {
	turn, ok := index.Turns[id]
	if !ok {
		return ""
	}
	if turn.Failure {
		return "failed"
	}
	if turn.Steering {
		return "incorporated"
	}
	return ""
}

// AppendSteeringOutcomes adds one recovery outcome per steering transcript row
// not already accounted for by an outcome, dispatched turn, or completion.
func (recovery *HeadlessRecovery) AppendSteeringOutcomes(index HeadlessTranscriptIndex, dispatchedTurns map[string]bool, fenceTurnID string) {
	steerIDs := make([]string, 0, len(index.Turns))
	for id := range index.Turns {
		steerIDs = append(steerIDs, id)
	}
	slices.Sort(steerIDs)
	seenTurns := map[string]bool{}
	for _, outcome := range recovery.Outcomes {
		seenTurns[outcome.TurnID] = true
	}
	for _, id := range steerIDs {
		mark := index.Turns[id]
		if !mark.Steering || mark.TurnID == "" || dispatchedTurns[mark.TurnID] || seenTurns[mark.TurnID] {
			continue
		}
		if _, done := index.Completions[mark.TurnID]; done {
			continue
		}
		seenTurns[mark.TurnID] = true
		status, reason := "uncertain", "owner stopped after dispatch became possible"
		if fenceTurnID != "" && mark.TurnID == fenceTurnID {
			status, reason = "interrupted", "owner stopped before completion"
		}
		recovery.Outcomes = append(recovery.Outcomes, HeadlessRecoveredOutcome{
			TurnID:           mark.TurnID,
			ClientMutationID: id,
			Status:           status,
			Reason:           reason,
		})
	}
}

// RecoverTranscribed reconciles pending client-mutation input after a crash.
func (s *HeadlessStore) RecoverTranscribed(index HeadlessTranscriptIndex) (HeadlessRecovery, error) {
	var recovery HeadlessRecovery
	err := s.store.Mutate(func(snapshot *mutationstore.Snapshot) error {
		recovered := snapshot.QueueRevision + 1
		for _, outcome := range snapshot.RecoveryOutcomes {
			recovery.Outcomes = append(recovery.Outcomes, HeadlessRecoveredOutcome(outcome))
		}
		recordedSteering := index.RecordedSteering
		ReconcileRecoveredSteering(snapshot, recordedSteering)
		fenceTurnID := ""
		if snapshot.InterruptFence != nil {
			fence := *snapshot.InterruptFence
			fenceTurnID = fence.ExpectedTurnID
			for id, pending := range snapshot.PendingExecutions {
				if pending.TurnID != fenceTurnID || slices.Contains(snapshot.SteeringOrder, id) {
					continue
				}
				mark, hasMark := index.Turns[id]
				recordedUser := hasMark && mark.User && (mark.StableTurnID == "" || mark.StableTurnID == pending.TurnID)
				if completion, ok := index.Completions[pending.TurnID]; ok {
					mutationstore.SettlePendingTurnFromCompletion(snapshot, id, pending, completion.Status, completion.Uncertain)
					continue
				}
				if pending.Method == mutationstore.MethodQueue && pending.ExecutionState == "claimed" && !recordedUser {
					continue
				}
				mutationstore.SettlePendingTurnRecord(snapshot, id, pending, "interrupted")
				outcome := HeadlessRecoveredOutcome{
					TurnID:           pending.TurnID,
					ClientMutationID: id,
					Status:           "interrupted",
					Reason:           "owner stopped before completion",
				}
				if !recordedUser && (pending.Method == mutationstore.MethodStart || pending.Method == mutationstore.MethodQueue) {
					if pending.Method == mutationstore.MethodStart {
						outcome.Reason = "owner stopped before dispatch"
					}
					outcome.WriteUserText = HydrateInput(pending.Input).Text
				}
				recovery.Outcomes = append(recovery.Outcomes, outcome)
			}
			claimedRecorded := map[string]bool{}
			for id, turn := range index.Turns {
				if turn.User {
					claimedRecorded[id] = true
				}
			}
			if _, err := FinalizeInterrupt(snapshot, s.store.SessionID(), recordedSteering, claimedRecorded); err != nil {
				return err
			}
		}

		ids := make([]string, 0, len(snapshot.PendingExecutions))
		for id := range snapshot.PendingExecutions {
			ids = append(ids, id)
		}
		slices.Sort(ids)
		dispatchedTurns := map[string]bool{}
		for _, id := range ids {
			pending, ok := snapshot.PendingExecutions[id]
			if !ok {
				continue
			}
			if pending.Method != mutationstore.MethodStart && pending.Method != mutationstore.MethodQueue {
				continue
			}
			mark, hasMark := index.Turns[id]
			recordedUser := hasMark && mark.User &&
				(mark.StableTurnID == "" || mark.StableTurnID == pending.TurnID)
			if !recordedUser && pending.ExecutionState != "incorporated" {
				if pending.Method == mutationstore.MethodStart && pending.ExecutionState == "accepted" {
					continue
				}
				record := snapshot.Journal[id]
				if err := ReturnClaimedInput(snapshot, id, pending, &record); err != nil {
					return err
				}
				if snapshot.ActiveTurnID == pending.TurnID {
					snapshot.ActiveTurnID = ""
				}
				continue
			}
			dispatchedTurns[pending.TurnID] = true
			if completion, ok := index.Completions[pending.TurnID]; ok {
				mutationstore.SettlePendingTurnFromCompletion(snapshot, id, pending, completion.Status, completion.Uncertain)
				continue
			}
			mutationstore.SettlePendingTurnRecord(snapshot, id, pending, "uncertain")
			outcome := HeadlessRecoveredOutcome{
				TurnID:           pending.TurnID,
				ClientMutationID: id,
				Status:           "uncertain",
				Reason:           "owner stopped after dispatch became possible",
			}
			if !recordedUser {
				outcome.WriteUserText = HydrateInput(pending.Input).Text
			}
			recovery.Outcomes = append(recovery.Outcomes, outcome)
		}

		recovery.AppendSteeringOutcomes(index, dispatchedTurns, fenceTurnID)
		seenOutcomes := make(map[string]bool, len(recovery.Outcomes))
		uniqueOutcomes := recovery.Outcomes[:0]
		for _, outcome := range recovery.Outcomes {
			key := outcome.TurnID + "\x00" + outcome.ClientMutationID
			if seenOutcomes[key] {
				continue
			}
			seenOutcomes[key] = true
			uniqueOutcomes = append(uniqueOutcomes, outcome)
		}
		recovery.Outcomes = uniqueOutcomes
		snapshot.RecoveryOutcomes = make([]mutationstore.RecoveredOutcome, len(recovery.Outcomes))
		for i, outcome := range recovery.Outcomes {
			snapshot.RecoveryOutcomes[i] = mutationstore.RecoveredOutcome(outcome)
		}

		if snapshot.ActiveTurnID != "" {
			ownerExists := false
			for _, pending := range snapshot.PendingExecutions {
				if pending.TurnID == snapshot.ActiveTurnID &&
					(pending.Method == mutationstore.MethodStart || pending.Method == mutationstore.MethodQueue) {
					ownerExists = true
					break
				}
			}
			if !ownerExists {
				snapshot.ActiveTurnID = ""
			}
		}
		snapshot.QueueRevision = recovered
		return nil
	})
	if err != nil {
		return HeadlessRecovery{}, err
	}
	slices.SortFunc(recovery.Outcomes, func(a, b HeadlessRecoveredOutcome) int {
		if c := cmp.Compare(a.TurnID, b.TurnID); c != 0 {
			return c
		}
		return cmp.Compare(a.ClientMutationID, b.ClientMutationID)
	})
	return recovery, nil
}

// AcknowledgeRecoveryOutcome drops one durable recovery outcome after the owner
// wrote its transcript rows.
func (s *HeadlessStore) AcknowledgeRecoveryOutcome(outcome HeadlessRecoveredOutcome) error {
	return s.store.Mutate(func(snapshot *mutationstore.Snapshot) error {
		mutationstore.AcknowledgeRecoveryOutcome(snapshot, mutationstore.RecoveredOutcome(outcome))
		return nil
	})
}

// SetHumanNote atomically commits a human-note whiteboard mutation.
func (s *HeadlessStore) SetHumanNote(clientMutationID, note string) (appwire.NotesHumanSetResponse, error) {
	clientMutationID = strings.TrimSpace(clientMutationID)
	if clientMutationID == "" {
		return appwire.NotesHumanSetResponse{}, appwire.InvalidParams("clientMutationId is required")
	}
	request, err := mutationstore.NewRequest(mutationstore.MethodNotesHumanSet, clientMutationID, struct{ Note string }{Note: note})
	if err != nil {
		return appwire.NotesHumanSetResponse{}, NormalizeError(clientMutationID, err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	lookup, err := s.store.ExecuteAtomic(request, nil, func(snapshot *mutationstore.Snapshot, record *mutationstore.Record) error {
		stored, changed := HumanNoteValue(snapshot, note)
		if changed && snapshot.InterruptFence != nil {
			mutationstore.Reject(record, appwire.Conflict("turn interrupt is pending"))
			return nil
		}
		projection := ApplyHumanNoteCommit(snapshot, record, stored, changed)
		response := appwire.NotesHumanSetResponse{Note: stored, Receipt: mutationstore.Receipt(s.store.SessionID(), *record, appwire.MutationDispositionApplied, projection)}
		result, err := json.Marshal(response)
		if err != nil {
			return err
		}
		mutationstore.ApplyRecord(record, result, projection)
		return nil
	})
	if err != nil {
		return appwire.NotesHumanSetResponse{}, NormalizeError(clientMutationID, err)
	}
	return notes.ReplayHumanNoteResponse(s.store.SessionID(), clientMutationID, lookup, NormalizeError)
}

// RemoveSessionURL commits the removal of one URL entry.
func (s *HeadlessStore) RemoveSessionURL(clientMutationID, id string) (bool, error) {
	clientMutationID = strings.TrimSpace(clientMutationID)
	if clientMutationID == "" {
		return false, appwire.InvalidParams("clientMutationId is required")
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return false, appwire.InvalidParams("id is required")
	}
	request, err := mutationstore.NewRequest(mutationstore.MethodUrlsRemove, clientMutationID, struct{ ID string }{ID: id})
	if err != nil {
		return false, NormalizeError(clientMutationID, err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	unknown := appwire.InvalidParams(fmt.Sprintf("no URL entry with id %q", id))
	lookup, err := s.store.ReservePrepared(request, func(_ *mutationstore.Snapshot, _ *mutationstore.Record) error {
		urls, verifiable, err := s.sessionURLs()
		if err != nil {
			return err
		}
		if !verifiable {
			return nil
		}
		found := slices.ContainsFunc(urls, func(entry schema.SessionURL) bool { return entry.ID == id })
		if !found {
			return unknown
		}
		return nil
	})
	if err != nil {
		return false, NormalizeError(clientMutationID, err)
	}
	switch {
	case lookup.Record.OperationState == mutationstore.OperationRejected:
		return false, mutationstore.RejectionError(lookup.Record)
	case lookup.Disposition == mutationstore.DispositionReplayed:
		var recorded appwire.UrlsRemoveResponse
		if err := mutationstore.ReplayResult(lookup.Record, &recorded); err != nil {
			return false, NormalizeError(clientMutationID, err)
		}
		return true, nil
	}
	if lookup.Lease == nil {
		return false, appwire.InternalError("notes mutation owner is missing")
	}
	if s.cfg.UpdateMeta != nil {
		missing := false
		err := s.cfg.UpdateMeta(func(meta *schema.SessionMeta) {
			if !notes.ApplySessionURLRemove(&meta.SessionURLs, id) {
				missing = true
			}
		})
		if err != nil {
			lookup.Lease.Release()
			return false, NormalizeError(clientMutationID, err)
		}
		if missing && lookup.Record.AttemptGeneration == 1 {
			if err := s.store.Update(lookup.Lease, func(_ *mutationstore.Snapshot, record *mutationstore.Record) error {
				mutationstore.Reject(record, unknown)
				return nil
			}); err != nil {
				return false, NormalizeError(clientMutationID, err)
			}
			return false, unknown
		}
	}
	if err := s.store.Update(lookup.Lease, func(_ *mutationstore.Snapshot, record *mutationstore.Record) error {
		result, err := json.Marshal(appwire.UrlsRemoveResponse{})
		if err != nil {
			return err
		}
		mutationstore.ApplyRecord(record, result, appwire.MutationProjectionReflected)
		return nil
	}); err != nil {
		return false, NormalizeError(clientMutationID, err)
	}
	return true, nil
}

func (s *HeadlessStore) sessionURLs() (urls []schema.SessionURL, verifiable bool, err error) {
	if s.cfg.UpdateMeta == nil {
		return nil, false, nil
	}
	if err := s.cfg.UpdateMeta(func(meta *schema.SessionMeta) {
		urls = slices.Clone(meta.SessionURLs)
	}); err != nil {
		return nil, true, err
	}
	return urls, true, nil
}
