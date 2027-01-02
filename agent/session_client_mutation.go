package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/admission"
	"primeradiant.com/evener/agent/internal/attachments"
	"primeradiant.com/evener/agent/internal/conversation"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

func validateSessionActor(actor schema.SessionActor, method string) error {
	return admission.ValidateSessionActor(actor, method)
}

func (s *Session) clientMutationActor(id string) schema.SessionActor {
	if id != "" && s.clientMutations != nil {
		if record, ok := s.clientMutations.Committed().Journal[id]; ok && record.Actor.Kind != "" {
			return record.Actor
		}
	}
	return schema.SessionActor{Kind: "human"}
}

func newClientMutationStore(stateDir, sessionID string) (*mutationstore.Store, error) {
	return mutationstore.New(afero.NewOsFs(), stateDir, sessionID, mutationstore.Faults{})
}

// NormalizeClientMutationError converts Session mutation failures into the
// structured AppWire contract at the daemon boundary.
func NormalizeClientMutationError(clientMutationID string, err error) error {
	return admission.NormalizeError(clientMutationID, err)
}

// ReadPersistedClientMutationStatus reports the durable state of the named
// mutations from a session's store on disk.
func ReadPersistedClientMutationStatus(stateDir, sessionID string, ids []string) ([]appwire.MutationReceipt, error) {
	return admission.ReadPersistedStatus(stateDir, sessionID, ids)
}

// ReadPersistedClientMutationProjection reports the input a session still owes
// its user from the files a stopped process left.
func ReadPersistedClientMutationProjection(ctx context.Context, stateDir, sessionID string) (appwire.QueueState, []appwire.PendingMutation, error) {
	return admission.ReadPersistedProjection(ctx, stateDir, sessionID)
}

// ReadPersistedUnfinishedInput reports accepted messages a stopped session has
// not finished and whether a restored session would run any without acting.
func ReadPersistedUnfinishedInput(ctx context.Context, stateDir, sessionID string) ([]string, bool, error) {
	return admission.ReadPersistedUnfinishedInput(ctx, stateDir, sessionID, true)
}

// ReadPersistedUnstartedInput reports accepted messages a stopped session has
// not finished when none of its turns had begun running before the process died.
func ReadPersistedUnstartedInput(ctx context.Context, stateDir, sessionID string) ([]string, bool, error) {
	return admission.ReadPersistedUnfinishedInput(ctx, stateDir, sessionID, false)
}

// ClientMutationInputIdentities validates a persisted snapshot and maps stable
// input turn IDs to their client mutation IDs.
func ClientMutationInputIdentities(data []byte, sessionID string) (map[string]string, error) {
	return admission.ClientMutationInputIdentities(data, sessionID)
}

func (s *Session) clientMutationAskResolution(id string) *schema.AskResolution {
	if id == "" || s.clientMutations == nil {
		return nil
	}
	var resolution *schema.AskResolution
	s.clientMutations.Read(func(snapshot *mutationstore.Snapshot) {
		resolution = snapshot.Journal[id].Preconditions.AskResolution()
	})
	return resolution
}

func askResolutionTurnIDs(resolution *schema.AskResolution, exclude string) []string {
	return admission.AskResolutionTurnIDs(resolution, exclude)
}

func (s *Session) setClientMutationAskEvidence(turn *schema.Turn, id, exclude string) {
	turn.AskResolution = s.clientMutationAskResolution(id)
	if turn.AskResolution != nil {
		ids := askResolutionTurnIDs(turn.AskResolution, exclude)
		s.mu.Lock()
		ids = s.questions.AppendAwaitingAnswerLink(ids, exclude)
		s.mu.Unlock()
		turn.AnswerToTurnIDs = ids
	} else {
		turn.AnswerToTurnIDs = s.pendingAnswerTurnIDs()
	}
}

// clientMutationSpec names what differs between the retry-safe input
// mutations; acceptClientMutation owns everything they share.
type clientMutationSpec struct {
	actor  schema.SessionActor
	method string
	id     string
	// payload is hashed to recognise a retry. Pass a pointer to the params so
	// the input normalization below is part of what is hashed.
	payload any
	// input, when non-nil, is normalized in place before the request is built.
	input         *[]appwire.InputItem
	preconditions mutationstore.Preconditions
	// allowDuringInterrupt lets the mutation proceed while a Stop's interrupt
	// fence is pending; every other mutation is refused until it finalizes.
	allowDuringInterrupt bool
	// requireIdle refuses the mutation with ErrorTargetBusy when any live
	// turn, draining interrupt, pending ask, awaiting answer, escalation,
	// resting queue, or parked steering/whiteboard mutation exists.
	requireIdle bool
}

// acceptClientMutation durably accepts or replays one client-authored input
// mutation: it holds the retirement lease, normalizes input, journals the
// request, refuses it under a pending interrupt, and maps a journaled
// rejection to its wire error. The caller reads lookup.Disposition to choose
// between its fresh and replay results.
func (s *Session) acceptClientMutation(spec clientMutationSpec, prepare, effect mutationstore.Effect) (mutationstore.Lookup, error) {
	release, err := s.beginRetirementMutation("input")
	if err != nil {
		return mutationstore.Lookup{}, err
	}
	defer release()
	if spec.input != nil {
		input, err := appwire.NormalizeVoicePresentationInput(*spec.input, spec.method, spec.actor.Kind, s.ID())
		if err != nil {
			return mutationstore.Lookup{}, appwire.InvalidParams(err.Error())
		}
		*spec.input = input.Items
	}
	if err := s.ensureClientMutationStore(); err != nil {
		return mutationstore.Lookup{}, err
	}
	// File bytes never enter the journal. They are staged here, OUTSIDE the
	// store serializer, so a rejected mutation publishes no file and the lock
	// is never held across a disk write; the canonical payload describes each
	// file by name, media type, marker, size, and content hash.
	var canonicalFiles []mutationstore.CanonicalFile
	var staged attachments.Batch
	if spec.input != nil && inputHasFileItems(*spec.input) {
		// A settled record is answered by replay and will never run its
		// effect, so staging for it would leave bytes nobody promotes.
		settled := false
		inFlight := false
		s.clientMutations.Read(func(snapshot *mutationstore.Snapshot) {
			record, ok := snapshot.Journal[spec.id]
			if !ok {
				return
			}
			inFlight = record.OperationState == mutationstore.OperationInFlight
			settled = !inFlight
		})
		if !settled {
			staged, err = s.stageClientMutationFiles(*spec.input)
			if err != nil {
				if inFlight {
					return mutationstore.Lookup{}, err
				}
				return mutationstore.Lookup{}, appwire.InternalError("stage attached files: " + err.Error()).NotAccepted(spec.id)
			}
			defer staged.Discard()
			canonicalFiles = canonicalFilesFromStaged(staged)
		} else {
			canonicalFiles = canonicalClientMutationFiles(*spec.input)
		}
		spec.payload, err = canonicalClientMutationPayload(spec.payload, spec.input, canonicalFiles)
		if err != nil {
			return mutationstore.Lookup{}, err
		}
	}
	request, err := mutationstore.NewRequest(spec.method, spec.id, spec.payload)
	if err != nil {
		return mutationstore.Lookup{}, err
	}
	if spec.actor.Kind != "" {
		if err := validateSessionActor(spec.actor, spec.method); err != nil {
			return mutationstore.Lookup{}, err
		}
		request.Actor = spec.actor
	}
	request.Preconditions = spec.preconditions
	// Capture before the serializer: its callbacks must never wait on s.mu.
	// The transaction compares this immutable set, and consumption uses the
	// same captured names even if another ask appends after this lock hold.
	var askQuestion *appwire.PendingQuestion
	var askState *appwire.PendingAskState
	if spec.preconditions.ExpectedAskRevision != nil || spec.preconditions.ExpectedAskBootGeneration != "" {
		askQuestion, askState = s.PendingAskSnapshot()
	}
	effectWithFiles := effect
	if len(canonicalFiles) > 0 {
		effectWithFiles = func(snapshot *mutationstore.Snapshot, record *mutationstore.Record) error {
			// Preconditions have passed, so this promotion is the mutation's
			// durable effect. A crash takeover re-runs it, and promotion
			// dedupes identical bytes. A known promotion failure rejects the
			// record durably and releases phase-1 reservations so queued
			// entries and turn budget never stay wedged in flight.
			files, promoteErr := staged.Publish()
			if promoteErr != nil {
				delete(snapshot.BudgetReservations, record.ClientMutationID)
				mutationstore.Reject(record, appwire.InternalError("materialize attached files: "+promoteErr.Error()))
				return nil //nolint:nilerr // promotion failure is committed as a durable journaled rejection
			}
			record.Files = append(record.Files, files...)
			if effect == nil {
				return nil
			}
			return effect(snapshot, record)
		}
	}
	lookup, err := s.clientMutations.ExecuteAtomic(request, func(snapshot *mutationstore.Snapshot, record *mutationstore.Record) error {
		askCapture, askErr := admission.CaptureAskFence(askQuestion, askState, spec.preconditions.ExpectedAskRevision, spec.preconditions.ExpectedAskBootGeneration)
		if askErr != nil {
			mutationstore.Reject(record, askErr)
			return nil
		}
		if spec.preconditions.ExpectedAskRevision != nil {
			record.Preconditions.AskCaptures = []mutationstore.AskCapture{askCapture}
		}
		if snapshot.InterruptFence != nil && !spec.allowDuringInterrupt {
			if spec.requireIdle {
				return appwire.TargetBusy("turn interrupt is pending").NotAccepted(spec.id)
			}
			mutationstore.Reject(record, appwire.Conflict("turn interrupt is pending"))
			return nil
		}
		if spec.requireIdle && s.idleBlocked.Load() {
			return appwire.TargetBusy("target session is busy").NotAccepted(spec.id)
		}
		if err := prepare(snapshot, record); err != nil {
			return err
		}
		if record.OperationState != mutationstore.OperationRejected {
			admission.NameConversationInputs(snapshot, record, spec.input != nil && len(*spec.input) > 0)
		}
		return nil
	}, effectWithFiles)
	if err != nil {
		// The queued messages it held may run now, and nothing else says so.
		s.wakeRunnableClientMutationStartAfterFence()
		s.wakeForPendingQueuedInput()
		return mutationstore.Lookup{}, err
	}
	if s.clientMutations.OwesSave() {
		s.waitForDisk()
	}
	if lookup.Record.OperationState == mutationstore.OperationRejected {
		return mutationstore.Lookup{}, mutationstore.RejectionError(lookup.Record)
	}
	return lookup, nil
}

func inputHasFileItems(input []appwire.InputItem) bool {
	return slices.ContainsFunc(input, func(item appwire.InputItem) bool {
		return item.Type == "file"
	})
}

// canonicalFilesFromStaged builds the journal's hash-matched file descriptors
// from already-staged files so accepted mutations hash and sniff bytes once.
func canonicalFilesFromStaged(staged attachments.Batch) []mutationstore.CanonicalFile {
	files := make([]mutationstore.CanonicalFile, len(staged))
	for i, file := range staged {
		files[i] = canonicalFile(file.Original())
	}
	return files
}

func canonicalFile(file schema.AttachedFile) mutationstore.CanonicalFile {
	return mutationstore.CanonicalFile{
		Name:      file.Name,
		MediaType: file.MediaType,
		Marker:    file.Marker,
		SHA:       file.SHA,
		Size:      file.Size,
	}
}

// canonicalClientMutationFiles describes every file item in input without
// carrying its bytes. Used for settled-record replays that skip staging.
func canonicalClientMutationFiles(input []appwire.InputItem) []mutationstore.CanonicalFile {
	var files []mutationstore.CanonicalFile
	for _, item := range input {
		if item.Type != "file" {
			continue
		}
		file := attachments.Describe(item.Data, item.Name, item.MediaType, admission.AttachmentMarker(item.Metadata))
		files = append(files, canonicalFile(file))
	}
	return files
}

// stageClientMutationFiles writes every file item's bytes into the session
// scratch and returns the staging descriptors. The caller owns the temps:
// promotion removes them, and a mutation that never reaches its effect removes
// them on return.
func (s *Session) stageClientMutationFiles(input []appwire.InputItem) (attachments.Batch, error) {
	uploadsDir, createdScratch, err := s.ensureUploadsDir()
	if err != nil {
		return nil, err
	}
	if createdScratch {
		// The scratch is new, so the session metadata that names it must land
		// before any turn can reference a path inside it. The store serializer
		// is not held here, which is what lets this take the meta locks.
		if err := s.saveMeta(); err != nil {
			return nil, fmt.Errorf("persist session scratch: %w", err)
		}
	}
	var staged attachments.Batch
	for _, item := range input {
		if item.Type != "file" {
			continue
		}
		file, err := attachments.Stage(uploadsDir, item.Data, item.Name, item.MediaType, admission.AttachmentMarker(item.Metadata))
		if err != nil {
			staged.Discard()
			return nil, err
		}
		staged = append(staged, file)
	}
	return staged, nil
}

// canonicalClientMutationPayload replaces each file item's bytes with a typed
// canonical description under canonical_files. Every other mutation keeps the
// exact payload bytes it has always hashed, so an older journal replays.
func canonicalClientMutationPayload(payload any, input *[]appwire.InputItem, files []mutationstore.CanonicalFile) (any, error) {
	if len(files) == 0 || input == nil {
		return payload, nil
	}
	for i := range *input {
		if (*input)[i].Type == "file" {
			(*input)[i].Data = nil
		}
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal client mutation payload: %w", err)
	}
	fields := make(map[string]json.RawMessage)
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, fmt.Errorf("canonicalize client mutation payload: %w", err)
	}
	encoded, err := json.Marshal(files)
	if err != nil {
		return nil, fmt.Errorf("marshal canonical files: %w", err)
	}
	fields["canonical_files"] = encoded
	return fields, nil
}

// cloneAttachedFiles returns a copy that shares no mutable state with files.
func cloneAttachedFiles(files []schema.AttachedFile) []schema.AttachedFile {
	return slices.Clone(files)
}

// ClientMutationStatus reports the durable state of the named mutations, for a
// reconnecting client that holds only their IDs. Unknown IDs are omitted.
func (s *Session) ClientMutationStatus(ids []string) []appwire.MutationReceipt {
	if s == nil || s.clientMutations == nil || len(ids) == 0 {
		return []appwire.MutationReceipt{}
	}
	return clientMutationReceipts(s.ID(), s.clientMutations.Committed(), ids)
}

// clientMutationReceipts projects the journal's answer for each named mutation.
// A record's own projection state is authoritative: an accepted-but-unrecorded
// mutation must not report itself reflected.
//
// Only a settled record is reported. An in-flight mutation may still be settled
// by its retry, and a rejected one was never accepted: a client that never saw
// its acceptance receipt must retry -- taking over the in-flight record or
// receiving the journaled rejection -- rather than believe it landed.
func clientMutationReceipts(threadID string, snapshot mutationstore.Snapshot, ids []string) []appwire.MutationReceipt {
	return admission.ClientMutationReceipts(threadID, snapshot, ids)
}

// MergeMutationReceipts answers the requested ids from both stores of an ACP
// root: acp.json for the turns it dispatched and the native snapshot for the
// headless human surfaces. The requested order is preserved, including a
// repeated id, because the readers already answer in that order. A native
// receipt wins when both stores journal the same id: the native snapshot is the
// strict-validated authority for human surfaces, and a client that reused one
// id across methods gets the receipt whose projection the surface actually
// reflects.
func MergeMutationReceipts(ids []string, acpReceipts, nativeReceipts []appwire.MutationReceipt) []appwire.MutationReceipt {
	acp := make(map[string]appwire.MutationReceipt, len(acpReceipts))
	for _, receipt := range acpReceipts {
		acp[receipt.ClientMutationID] = receipt
	}
	native := make(map[string]appwire.MutationReceipt, len(nativeReceipts))
	for _, receipt := range nativeReceipts {
		native[receipt.ClientMutationID] = receipt
	}
	merged := make([]appwire.MutationReceipt, 0, len(acpReceipts)+len(nativeReceipts))
	for _, id := range ids {
		if receipt, ok := native[id]; ok {
			merged = append(merged, receipt)
			continue
		}
		if receipt, ok := acp[id]; ok {
			merged = append(merged, receipt)
		}
	}
	if len(merged) == 0 {
		return []appwire.MutationReceipt{}
	}
	return merged
}

// consumedMutationIDsFromResult recovers receipt.consumedClientMutationIds from
// a journaled drain, promote, or cancel response so ID-only reconnect status
// checks preserve the evidence clients use to settle consumed queued entries.
func consumedMutationIDsFromResult(raw json.RawMessage) []string {
	return admission.ConsumedMutationIDsFromResult(raw)
}

// AcceptClientMutationStart durably owns a complete start intent before
// notifying the lifecycle runner. A lost response or refused wake leaves the
// accepted pending execution in the journal, and an identical retry returns
// the same stable turn rather than creating another logical turn.
func (s *Session) AcceptClientMutationStart(params appwire.TurnStartParams) (appwire.TurnStartResponse, error) {
	return s.AcceptClientMutationStartAs(params, schema.SessionActor{Kind: "human"})
}

// AcceptClientMutationStartAs accepts or replays a start attributed to actor.
func (s *Session) AcceptClientMutationStartAs(params appwire.TurnStartParams, actor schema.SessionActor) (appwire.TurnStartResponse, error) {
	if err := validateSessionActor(actor, mutationstore.MethodStart); err != nil {
		return appwire.TurnStartResponse{}, err
	}
	var response appwire.TurnStartResponse
	// Sampled before the serializer: its callbacks must never wait on s.mu.
	questionOpen := s.hasPendingAnswerPrompt()
	lookup, err := s.acceptClientMutation(clientMutationSpec{
		actor:         actor,
		method:        mutationstore.MethodStart,
		id:            params.ClientMutationID,
		payload:       &params,
		input:         &params.Input,
		preconditions: mutationstore.Preconditions{ExpectedAskRevision: params.ExpectedAskRevision, ExpectedAskBootGeneration: params.ExpectedAskBootGeneration},
		requireIdle:   params.RequireIdle,
	}, func(snapshot *mutationstore.Snapshot, record *mutationstore.Record) error {
		return admission.PrepareStart(snapshot, record, params, questionOpen, s.cfg.checkClientTurnBudget)
	}, func(snapshot *mutationstore.Snapshot, record *mutationstore.Record) error {
		return admission.ApplyStart(s.ID(), snapshot, record, &params, &response)
	})
	if err != nil {
		return appwire.TurnStartResponse{}, err
	}
	// Only a FRESH application unparks: a replayed accept re-runs no effect
	// callback, so it releases no QueueHeld, and a Stop that landed after the
	// original must keep the rail parked.
	if lookup.Disposition != mutationstore.DispositionReplayed && !params.RequireIdle {
		s.unparkRootDelegateAttention()
	}
	if lookup.Disposition == mutationstore.DispositionReplayed {
		if err := mutationstore.Replay(lookup.Record, &response, &response.Receipt); err != nil {
			return appwire.TurnStartResponse{}, err
		}
	}
	if pending, ok := s.clientMutations.Committed().PendingExecutions[params.ClientMutationID]; ok && pending.ExecutionState == "accepted" {
		// A start accepted behind a running turn is the user speaking: a call
		// of that turn waiting out a usage limit tries once more.
		if lookup.Disposition != mutationstore.DispositionReplayed {
			s.wakeQuotaWait()
		}
		s.wakeClientMutationStart()
	}
	return response, nil
}

// recoveredStartTurnID returns the durable ActiveTurnID when a client
// turn/start owns it, and "" otherwise (see Session.recoveredTurnID).
func (s *Session) recoveredStartTurnID() string {
	snapshot := s.clientMutations.Committed()
	if snapshot.ActiveTurnID == "" {
		return ""
	}
	for _, pending := range snapshot.PendingExecutions {
		if pending.Method == mutationstore.MethodStart && pending.TurnID == snapshot.ActiveTurnID {
			return snapshot.ActiveTurnID
		}
	}
	return ""
}

// hasPendingAnswerPrompt reports whether a pending question or awaited reply is
// still waiting for the human's answer. It is sampled before entering the
// mutation serializer, whose callbacks must never wait on s.mu.
func (s *Session) hasPendingAnswerPrompt() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.questions.HasPendingAnswerPrompt()
}

// activeIncorporatedQueueMutation finds the incorporated queue row that owns
// the active slot. Recovery resumes it ahead of any accepted answer waiting
// behind it, so the queued turn can settle and the answer can be claimed next.
func activeIncorporatedQueueMutation(snapshot *mutationstore.Snapshot) (string, appwire.PendingMutation, bool) {
	return admission.ActiveIncorporatedQueueMutation(snapshot)
}

func (s *Session) claimableClientMutationStartIDs(snapshot *mutationstore.Snapshot, steering steeringSample) []string {
	return s.admission.ClaimableStartIDs(snapshot, steering)
}

// claimClientMutationStart returns the next user turn owned by the durable
// start lifecycle. In addition to accepted starts, restore may expose a queued
// turn that crashed after claim under the same stable turn identity.
//
// No start is claimed while an interrupt fence exists (see the guard below), and
// runnableClientMutationStartTurnID reports the same rule: the start path must
// not arm for, or wake on, a claim this call would refuse. The queue branches
// are not fenced.
func (s *Session) claimClientMutationStart() (queuedInput, bool, error) {
	release, err := s.beginRetirementMutation("input")
	if err != nil {
		return queuedInput{}, false, err
	}
	defer release()
	if err := s.ensureClientMutationStore(); err != nil {
		return queuedInput{}, false, err
	}
	if s.cfg.testOnly.clientMutationStartClaiming != nil {
		s.cfg.testOnly.clientMutationStartClaiming()
	}
	// The writer is sampled under s.mu here, before the serializer takes
	// clientMutations.mu; the refusal is read inside using only the writer's
	// own lock, so the serializer never waits on s.mu.
	writer := s.attachedTranscript()
	steering := s.sampleSteering()
	var claimed queuedInput
	claimedQueue := false
	err = s.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
		if id, pending, ok := activeIncorporatedQueueMutation(snapshot); ok {
			if refusal := s.refuseOnUnhealthyTranscript(writer); refusal != nil {
				return refusal
			}
			claimed = queuedInputFromClientMutation(mutationstore.QueueEntry{Input: pending.Input})
			if len(pending.QueueEntryIDs) == 1 {
				claimed.ID = pending.QueueEntryIDs[0]
			}
			claimed.ClientMutationID = id
			claimed.StableTurnID = pending.TurnID
			claimed.Files = cloneAttachedFiles(snapshot.Journal[id].Files)
			return nil
		}
		// No start is claimed while an interrupt fence exists. The fence names
		// the turn a Stop is ending and stays set until that Stop finalizes, and
		// finalization retires the fenced turn ALONE. A start claimed behind the
		// fenced turn in that window is stranded: the Stop's cancellation unwinds
		// the fenced turn, finalization never reaches the follow-up, and the
		// claimed start is left with no runner to run it and no interrupt to
		// release it. Leaving every start pending until the fence is cleared --
		// the fence lives only while a Stop is in flight -- keeps the follow-up
		// claimable once the Stop settles, and the interrupt path wakes it then.
		// The queue branches below are unaffected; only start claims are refused.
		if snapshot.InterruptFence == nil {
			// Take the FIRST of the claimable starts in the order the user spoke
			// them. The selection and its ordering rationale live in
			// claimableClientMutationStartIDs, shared with the runnable predicate
			// so the turn this call claims is exactly the turn that predicate
			// names.
			startIDs := s.claimableClientMutationStartIDs(snapshot, steering)
			if len(startIDs) > 0 {
				// Exactly one start is claimed per call, and the helper already
				// selected the oldest, so this takes the head explicitly rather
				// than looping over a slice whose body always returns.
				id := startIDs[0]
				pending := snapshot.PendingExecutions[id]
				record, ok := snapshot.Journal[id]
				if !ok {
					return fmt.Errorf("accepted client start %q has no journal record", id)
				}
				// The refusal is decided where a candidate is selected and a claimed
				// input is about to be returned -- never before claimability is
				// known, so a store with nothing to claim stays quiet. It covers an
				// incorporated recovery entry as well as a fresh claim: both are
				// announced as a running turn, and one announced on a poisoned
				// transcript is refused by the turn gate behind a phantom running
				// notification.
				if refusal := s.refuseOnUnhealthyTranscript(writer); refusal != nil {
					return refusal
				}
				admission.ClaimStart(snapshot, id, pending, record)
				claimed = queuedInputFromClientMutation(mutationstore.QueueEntry{Input: pending.Input})
				claimed.ClientMutationID = id
				claimed.StableTurnID = pending.TurnID
				claimed.Files = cloneAttachedFiles(record.Files)
				return nil
			}
		}
		if _, ok := clientMutationQueueHeadTurnID(snapshot); !ok {
			return nil
		}
		if refusal := s.refuseOnUnhealthyTranscript(writer); refusal != nil {
			return refusal
		}
		entry, record, ok := admission.ClaimQueueHead(snapshot, false)
		if !ok {
			return nil
		}
		claimed = queuedInputFromClientMutation(entry)
		claimed.ClientMutationID = entry.ClientMutationID
		claimed.StableTurnID = record.StableTurnID
		claimedQueue = true
		return nil
	})
	if err != nil {
		// Only input the claim would have taken waits for the disk.
		if claimed.ClientMutationID != "" {
			s.waitForDisk()
		}
		return queuedInput{}, false, err
	}
	if claimedQueue {
		s.reflectDurableInputQueue()
	}
	return claimed, claimed.ClientMutationID != "", nil
}

// SimulateCrashMidExecutionForTest claims the pending client-mutation start,
// begins its execution and records its USER_INPUT entry, then returns
// without running the turn loop -- exactly the state a real crash leaves on
// disk: an open execution whose last entry is USER_INPUT, with no completion
// recorded. A caller outside package agent has no other way to reach that
// exact state: the turn loop that would normally follow runs synchronously to
// completion, and parking it mid-run (blocking a scripted provider call
// forever) leaves the session's transcript writer holding its file lock, so a
// restore over the same path cannot open it. Close the session normally
// afterward and restore over its own transcript to drive the reclaim path.
// Test-only seam; not called in production.
func (s *Session) SimulateCrashMidExecutionForTest() (turnID string, err error) {
	claimed, ok, err := s.claimClientMutationStart()
	if err != nil {
		return "", err
	}
	if !ok {
		return "", errors.New("no client-mutation start is pending to claim")
	}
	s.beginExecution(claimed.StableTurnID)
	if err := s.acceptUserInput(withQueuedClientMutation(context.Background(), claimed), claimed.Text, claimed.Images, nil, true); err != nil {
		return "", err
	}
	return claimed.StableTurnID, nil
}

// ClientMutationStartPhase says which side of the durable claim a
// ProcessClientMutationStart callback is reporting.
type ClientMutationStartPhase int

const (
	// ClientMutationStartArmed reports that the turn is about to be claimed.
	// The daemon wires cancellation here, so a turn/interrupt that finalizes
	// the claimed start before it is published still finds a runner to cancel.
	ClientMutationStartArmed ClientMutationStartPhase = iota
	// ClientMutationStartClaimed reports that the claim committed. The daemon
	// may now publish the running turn.
	ClientMutationStartClaimed
)

// ProcessClientMutationStart claims and processes the next durable start using
// the payload and identity stored by AcceptClientMutationStart.
//
// onRunnable, when non-nil, is called twice: once with
// ClientMutationStartArmed before the claim, so the daemon can wire
// cancellation to a turn that is about to exist, and once with
// ClientMutationStartClaimed after the claim commits, when publishing the
// running turn is safe. It is never called with ClientMutationStartClaimed for
// a claim that refused, so a refused claim never announces a running turn.
func (s *Session) ProcessClientMutationStart(ctx context.Context, onRunnable func(turnID string, phase ClientMutationStartPhase)) (string, bool, error) {
	// The serve loop calls this as an idle probe after every message it
	// processes, so most calls find nothing to run. Such a probe is not
	// admitted work and must not take a retirement lease: beginning one
	// restarts the idle interval, which would move the deadline from the
	// settlement to whenever the probe happened to run. Returning without a
	// lease is safe because a start accepted after this check wakes the loop,
	// which probes again, and until it is claimed the pending start is itself
	// retirement evidence (retirementInputBlockers). A start that is runnable
	// here is re-checked under the lease below.
	if _, runnable := s.runnableClientMutationStartTurnID(); !runnable || s.inputWaitsForDisk() {
		return "", false, nil
	}
	release, admissionErr := s.beginRetirementMutation("turn")
	if admissionErr != nil {
		return "", false, admissionErr
	}
	defer release()
	turnID, runnable := s.runnableClientMutationStartTurnID()
	if !runnable {
		return "", false, nil
	}
	if err := s.refuseBeforeClaimingOnUnhealthyTranscript(); err != nil {
		return "", false, err
	}
	// Arm before the claim. Publishing is what must wait for the claim, but
	// cancellation cannot: a Stop that finalizes the claimed start in the
	// window before publication has nothing to cancel otherwise, and the start
	// then runs despite having been stopped.
	if onRunnable != nil {
		onRunnable(turnID, ClientMutationStartArmed)
	}
	claimed, ok, err := s.claimClientMutationStart()
	if err != nil || !ok {
		return "", ok, err
	}
	// Announce only once the claim has committed. A poisoning that lands
	// between the pre-check above and the claim makes the claim refuse, and a
	// turn announced for it is a phantom: the daemon has published a running
	// turn and wired cancellation to an id that will never run.
	//
	// The claim's own refusal is decided before its commit, so a poisoning can
	// still land between the two; announceClaimedInput orders the announce
	// against it.
	if err := s.announceClaimedInput(func() {
		if onRunnable != nil {
			onRunnable(claimed.StableTurnID, ClientMutationStartClaimed)
		}
	}, func() error { return s.returnUnrunStartClaim(claimed) }); err != nil {
		return "", false, err
	}
	if s.cfg.testOnly.clientMutationStartAnnounced != nil {
		s.cfg.testOnly.clientMutationStartAnnounced()
	}
	result, err := s.ProcessInputKind(s.claimedInputContext(ctx, claimed), claimed.Text, claimed.Images, EntryUserInput)
	// The claim above spends a turn of the budget and the turn loop's gate can
	// refuse after it, when poisoning lands in between. Give the claim back
	// rather than leave it spent on a turn that never ran.
	//
	// Keyed on the transcript's own refusals -- poisoned or closed -- and nothing
	// wider, deliberately. Every other pre-incorporation failure either unwinds
	// where it happened or is reclaimed by startup recovery, and a wider key
	// would return a claim whose turn is already recorded in the transcript — an
	// incorporation marking that fails after the entry is durable would run the
	// start twice. A close can land after the claim and announce, so it owes the
	// same give-back the poisoned case gets.
	if transcriptRefusedClaim(err) {
		if returnErr := s.returnUnrunStartClaim(claimed); returnErr != nil {
			err = errors.Join(err, fmt.Errorf("return claimed input: %w", returnErr))
		}
	}
	// A run that failed before this turn's prompt was recorded leaves the claim
	// with nothing to finish it in this process: only the transcript's own
	// refusals are given back above, so any other such failure keeps the start
	// claimed and the serve loop carries on to the next input. For the turn this
	// session INHERITED from a dead process that is not survivable: the claim
	// selection offers only accepted/incorporated starts, so the recovered turn
	// is skipped, the follow-up admitted behind it is claimed next, and naming
	// the slot unconditionally moves ActiveTurnID off the recovered turn -- which
	// restart recovery then replays AFTER the newer prompt, out of order. Hand
	// the recovered turn's claim back instead, so it returns to accepted and the
	// recovered-first ordering in claimableClientMutationStartIDs re-claims it
	// before the follow-up.
	//
	// Keyed on the RECOVERED turn and on its prompt not being recorded -- never
	// on the error's type. The recorded test is clientMutationTranscriptHolds,
	// not the store's incorporation mark: the user-input turn is durably appended
	// BEFORE that mark is written, so a mark write that fails leaves a pending the
	// store still calls "claimed" whose turn is already on disk. Handing that one
	// back would re-claim it, append the same user turn again and run the prompt's
	// model round twice -- exactly what the transcript-refusal give-back above is
	// safe from because it fires only when the append itself was refused.
	//
	// Three things hold the branch shut: the transcript does not already hold the
	// turn (the fact above); an ordinary turn this process started is not the
	// recovered turn, so its claim is left exactly as it was; and the give-back is
	// bounded to ONCE per recovered turn (recoveredTurnClaimReturned), because the
	// wake it sends drives an immediate retry. One in-process retry is for a
	// failure that may be transient; a second consecutive failure of the same turn
	// is deferred to restart recovery instead of spinning on it.
	//
	// A give-back the disk refused to save spends it too: the claim is back in
	// memory, and the session saves it once the disk takes it.
	//
	// A transcript refusal is excluded outright: the give-back above already
	// returned that claim, so this branch would be a no-op that still spent the
	// retry on nothing. That case belongs to the transcript-refusal branch alone.
	if err != nil && claimed.StableTurnID == s.admission.RecoveredTurnID() &&
		!transcriptRefusedClaim(err) &&
		!s.admission.RecoveredTurnClaimReturned() &&
		!s.clientMutationTranscriptHolds(claimed.ClientMutationID, claimed.StableTurnID) {
		if s.admission.TryClaimRecoveredTurnReturn() {
			if returnErr := s.returnUnrunStartClaim(claimed); returnErr != nil {
				err = errors.Join(err, fmt.Errorf("return claimed input: %w", returnErr))
			}
		}
	}
	return result, true, err
}

// InterruptClientMutation persists an interrupt fence under the lifecycle
// serializer, then releases it before cancellation and runner waiting. The
// runner may finalize the fence from completeClientMutationTurnWithState; if it
// does not, recovery finalizes it after the wait returns.
func (s *Session) InterruptClientMutation(
	ctx context.Context,
	params appwire.TurnInterruptParams,
	cancelAndWait func(),
) (appwire.TurnInterruptResponse, error) {
	release, err := s.beginRetirementMutation("input")
	if err != nil {
		return appwire.TurnInterruptResponse{}, err
	}
	defer release()
	if err := s.ensureClientMutationStore(); err != nil {
		return appwire.TurnInterruptResponse{}, err
	}
	request, err := mutationstore.NewRequest(mutationstore.MethodInterrupt, params.ClientMutationID, params)
	if err != nil {
		return appwire.TurnInterruptResponse{}, err
	}
	// Half of admission's quiesced check, sampled HERE rather than inside the callback
	// below: WireState reaches for the session lock, the input queue and the
	// notification set, and the store serializer must never wait on any of
	// those. The turn can settle between this sample and the fence; a Stop
	// pressed as its turn ended then cancels nothing, which is the outcome it
	// asked for.
	// A requested compaction is work to stop as well, with or without a turn.
	sessionRunning := s.WireState() == string(SessionProcessing) || s.compactionRequested()
	// The running execution is sampled alongside it for the same reason. Its id
	// names the turn that is actually cancelled; the durable slot can name a
	// reserved mutation turn that has not started (#5802).
	s.mu.Lock()
	execution := s.execution
	// s.state, unlike WireState, does not count pending work: it tells a
	// continuation that has entered processing apart from an idle session that
	// merely has an accepted start waiting to run.
	sessionProcessing := s.state == SessionProcessing
	s.mu.Unlock()
	if s.cfg.testOnly.interruptSampled != nil {
		s.cfg.testOnly.interruptSampled()
	}
	lookup, err := s.clientMutations.ReservePrepared(request, func(snapshot *mutationstore.Snapshot, record *mutationstore.Record) error {
		admission.ReserveStop(snapshot, record, admission.StopSample{
			Running:          sessionRunning,
			Processing:       sessionProcessing,
			ExecutionRunning: execution.running,
			ExecutionTurnID:  execution.turnID,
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
		// Park on replay only while a durable hold the fresh Stop mirrored is
		// still set. Replay re-runs no accept callback, so neither hold is
		// re-taken — a Stop retried after the user re-engaged must not
		// re-park the rail past their live engagement, and a Stop whose
		// steering hold outlived its queue hold still owes the rail silence.
		if snapshot := s.clientMutations.Committed(); snapshot.QueueHeld || snapshot.SteeringHeld {
			s.parkRootDelegateAttention()
		}
		s.clientMutations.ClearInterruptCallbackCompleted(params.ClientMutationID)
		return admission.InterruptResponseFromRecord(lookup.Record, appwire.MutationDispositionReplayed)
	}
	if lookup.Disposition == mutationstore.DispositionJoined {
		if s.clientMutationInterruptJoined != nil {
			s.clientMutationInterruptJoined()
		}
		select {
		case <-lookup.OwnerDone:
			return s.InterruptClientMutation(ctx, params, cancelAndWait)
		case <-ctx.Done():
			return appwire.TurnInterruptResponse{}, ctx.Err()
		}
	}
	if lookup.Lease == nil {
		return appwire.TurnInterruptResponse{}, appwire.InternalError("interrupt mutation owner is missing")
	}
	defer lookup.Lease.Release()
	if cut := s.failedClosed.cutTurn.Load(); cut != nil {
		cut.reply.Store(nil) // the Stop ends the turn that waits with it
	}

	s.stopRequestedCompaction()
	if cancelAndWait != nil && !s.clientMutations.InterruptCallbackCompleted(params.ClientMutationID) {
		cancelAndWait()
		current, terminal, err := s.clientMutations.MarkInterruptCallbackCompleted(lookup.Lease)
		if err != nil {
			return appwire.TurnInterruptResponse{}, err
		}
		// The cancelled turn has unwound, so nothing holds the attention
		// rail's lock across an append pair; park where every outcome of this
		// Stop passes (the rule the comment below records). The re-park on
		// the non-terminal fall-through is a no-op.
		s.parkRootDelegateAttention()
		if terminal {
			s.clientMutations.ClearInterruptCallbackCompleted(params.ClientMutationID)
			return admission.InterruptResponseFromRecord(current, appwire.MutationDispositionApplied)
		}
	}
	// The Stop is accepted and its cancelled turn has unwound: park the
	// attention rail with the queue and steering holds this acceptance wrote,
	// so the delegate deliveries it stops stay stopped. attentionMu may not be
	// taken before cancelAndWait on this path: a turn blocked in its
	// steering-append pair holds attentionMu across the write
	// (appendTurnAfterTranscriptWrite's contract), so an earlier take
	// deadlocks exactly when the turn's own unblocking waits on this Stop's
	// cancelAndWait. A paced retry the unwound turn's failure path armed in
	// the window before this park is cancelled by the park's generation bump.
	s.parkRootDelegateAttention()
	current := s.clientMutations.Committed().Journal[params.ClientMutationID]
	if current.OperationState == mutationstore.OperationTerminal {
		s.clientMutations.ClearInterruptCallbackCompleted(params.ClientMutationID)
		return admission.InterruptResponseFromRecord(current, appwire.MutationDispositionApplied)
	}
	// Sampled before the update, never inside it: the in-flight set is under
	// s.mu, which the store serializer must not wait on. cancelAndWait has
	// returned, so no turn of this session is appending.
	recordedIDs, recorded := s.recordedSteeringAwaitingMark()
	// Sampled here, outside the serializer below: the transcript scan takes
	// Session.mu, and the store serializer must never wait on it.
	claimedRecorded := s.claimedQueuedRecordedInTranscript()
	returnedClaim := false
	if err := s.clientMutations.Update(lookup.Lease, func(snapshot *mutationstore.Snapshot, record *mutationstore.Record) error {
		returned, finalizeErr := admission.FinalizeInterrupt(snapshot, s.ID(), recorded, claimedRecorded)
		if finalizeErr != nil {
			return finalizeErr
		}
		returnedClaim = returned
		terminal, ok := snapshot.Journal[record.ClientMutationID]
		if !ok {
			return fmt.Errorf("interrupt mutation %q has no terminal journal record", record.ClientMutationID)
		}
		*record = terminal
		return nil
	}); err != nil {
		current := s.clientMutations.Committed().Journal[params.ClientMutationID]
		if current.OperationState == mutationstore.OperationTerminal {
			s.clientMutations.ClearInterruptCallbackCompleted(params.ClientMutationID)
			return admission.InterruptResponseFromRecord(current, appwire.MutationDispositionApplied)
		}
		return appwire.TurnInterruptResponse{}, err
	}
	s.clientMutations.ClearInterruptCallbackCompleted(params.ClientMutationID)
	s.steeringMarked(recordedIDs)
	if s.failedClosedRefusal() == nil {
		// The turn may have been waiting to run again: nothing will end it now.
		s.closeAbandonedExecutions(func(err error) { s.emit(events.WarningData{Message: err.Error()}) })
	}
	if returnedClaim {
		// The durable queue grew a claimed-but-unrun message back. queueDepth
		// and WireState read the process-local copy, so without this
		// the message is durably present and invisible. No wake: this Stop parks
		// the queue, so the returned message waits for the user's next run.
		s.reflectDurableInputQueue()
	}
	// No queued-input wake here, deliberately: the hold above parks the queue
	// until the user asks for something to run, so a kick would find nothing
	// claimable. The steering wake stays; a Stop with pending steering still
	// restarts, and that is kata 1k3m, not this one.
	s.wakeForPendingSteering()
	// A start may be waiting on the fence this Stop just cleared. The claim
	// path refuses every start while an interrupt fence exists, so a follow-up
	// admitted behind the recovered turn waits for finalization -- and nothing
	// else wakes the start path: the queue is parked above, and the steering
	// wake above serves only steering. Without this the follow-up is accepted,
	// durably present, and never runs.
	s.wakeRunnableClientMutationStartAfterFence()
	return admission.InterruptResponseFromRecord(
		s.clientMutations.Committed().Journal[params.ClientMutationID],
		appwire.MutationDispositionApplied,
	)
}
func (s *Session) recoverClientMutationInterrupt() error {
	if s == nil || s.clientMutations == nil {
		return nil
	}
	if s.clientMutations.Committed().InterruptFence == nil {
		return nil
	}
	recordedIDs, recorded := s.recordedSteeringAwaitingMark()
	claimedRecorded := s.claimedQueuedRecordedInTranscript()
	returnedClaim := false
	err := s.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
		returned, finalizeErr := admission.FinalizeInterrupt(snapshot, s.ID(), recorded, claimedRecorded)
		returnedClaim = returned
		return finalizeErr
	})
	if err == nil {
		s.steeringMarked(recordedIDs)
		if returnedClaim {
			// Recovery is not a Stop, so a message it returns may run: reflect
			// it and wake the runner rather than leave it durably present and
			// invisible.
			s.reflectDurableInputQueue()
			s.wakeForPendingQueuedInput()
		}
		// The fence is cleared now, so a start that was waiting on it can run.
		s.wakeRunnableClientMutationStartAfterFence()
	}
	return err
}

// returnClaimedClientMutationStart takes back the claim of a start that did not
// run. It holds whatever the disk says: a start left claimed would own the
// active turn with nothing to run it.
func (s *Session) returnClaimedClientMutationStart(clientMutationID string) error {
	err := s.clientMutations.MutateSettled(func(snapshot *mutationstore.Snapshot) error {
		pending, ok := snapshot.PendingExecutions[clientMutationID]
		if !ok || pending.Method != mutationstore.MethodStart || pending.ExecutionState != "claimed" {
			return nil
		}
		record := snapshot.Journal[clientMutationID]
		admission.ReturnClaimedStart(snapshot, clientMutationID, pending, &record)
		return nil
	})
	unsaved := errors.Is(err, mutationstore.ErrUnsaved)
	if unsaved {
		s.waitForDisk()
	}
	if err == nil || unsaved {
		s.wakeClientMutationStart()
	}
	return err
}

// returnUnrunStartClaim gives back a claim ProcessClientMutationStart took for a
// turn it will not run, by the mutation's own method: a start's claim goes back
// through the start path, and a queued claim -- which claimClientMutationStart
// also serves, from the head of the input queue -- goes back to the queue
// through the queue path. An incorporated entry is left alone: its transcript
// entry already landed, so it is neither spent nor stranded and restart recovery
// owns it. Leaving any other claim in place spends its budget slot and pins the
// active turn until the next restart, out of the queue the turn gate would have
// returned it to.
func (s *Session) returnUnrunStartClaim(claimed queuedInput) error {
	if claimed.ClientMutationID == "" ||
		s.clientMutationUserTranscriptIncorporated(claimed.ClientMutationID, claimed.StableTurnID) {
		return nil
	}
	if pending := s.clientMutations.Committed().PendingExecutions[claimed.ClientMutationID]; pending.Method == mutationstore.MethodQueue {
		return s.completeClientMutationTurn(claimed.ClientMutationID)
	}
	return s.returnClaimedClientMutationStart(claimed.ClientMutationID)
}

// SetClientMutationStartWakeFunc installs the runner wake seam. Accepted work
// restored before the runner exists is woken immediately after installation.
func (s *Session) SetClientMutationStartWakeFunc(wake func()) {
	s.admission.SetStartWakeFunc(wake, s.hasRunnableClientMutationStart)
}

// SetPendingUserInputWakeFunc installs the daemon's queued-input wake. Setting it
// after restore immediately wakes a queue the journal already owns.
func (s *Session) SetPendingUserInputWakeFunc(wake func()) {
	s.admission.SetPendingUserInputWakeFunc(
		wake,
		func() bool { return s.queueDepth() > 0 || s.hasRunnableUserSteering() },
		s.admissionHost().UnparkSteering,
	)
}

func (s *Session) wakePendingUserInput() {
	s.admission.WakePendingUserInput(s.admissionHost())
}

func (s *Session) wakeClientMutationStart() {
	s.admission.WakeStart()
}

// wakeRunnableClientMutationStartAfterFence wakes the start path when an
// interrupt fence that has just been cleared leaves a start claimable.
//
// The claim path refuses every start while a fence exists, so a follow-up
// admitted behind the recovered turn waits for the Stop to finalize. Nothing
// else wakes the start path -- the Stop parks the input queue, and
// wakeForPendingSteering serves only steering -- so without this the accepted
// follow-up is durably present and never runs, the stranding the fence guard
// trades for.
func (s *Session) wakeRunnableClientMutationStartAfterFence() {
	if s.hasRunnableClientMutationStart() {
		s.wakeClientMutationStart()
	}
}

func (s *Session) hasRunnableClientMutationStart() bool {
	_, runnable := s.runnableClientMutationStartTurnID()
	return runnable
}

// hasWakeableClientMutationStart reports whether the durable store holds an
// actionable client turn/start beyond the currently executing turn's own
// incorporated entry (such as an accepted follow-up start). Unlike
// hasRunnableClientMutationStart, which treats an active incorporated turn as
// runnable for crash recovery, hasWakeableWork excludes it so a running turn
// cannot satisfy its own quiet-yield wake guard; queued input is covered
// separately by pendingQueueDepth.
func (s *Session) hasWakeableClientMutationStart() bool {
	if s == nil || s.clientMutations == nil {
		return false
	}
	wakeable := false
	s.clientMutations.Read(func(snapshot *mutationstore.Snapshot) {
		if snapshot.InterruptFence != nil {
			return
		}
		for _, pending := range snapshot.PendingExecutions {
			if !admission.IsClaimableStartPending(pending) || pending.TurnID == "" || admission.StartParked(snapshot, pending) {
				continue
			}
			if pending.ExecutionState == "incorporated" && snapshot.ActiveTurnID == pending.TurnID {
				continue
			}
			wakeable = true
			return
		}
	})
	return wakeable
}

// wakeRunnableInputAfterResidency wakes the input paths when admission
// reopening leaves accepted work runnable.
//
// beginRetirementMutation refuses every lease while the controller is not
// resident, and both the queued-input path (ProcessPendingUserInput) and the
// start path (ProcessClientMutationStart) take one. So either can have its
// work claimable and still refused: the serve loop's probe finds it, the claim
// returns nothing, and the loop blocks on a channel nothing will write. The
// return to resident is the transition that makes the claims possible again,
// and it notifies both paths for exactly that reason. Each wake is gated on its
// own runnable predicate, so an idle session -- the ordinary retire, where
// nothing is waiting -- sends nothing.
//
// The wake is deliberately its own, not wakePendingUserInput's: that one
// clears the failed-attempt park (inbox.steeringParked), and a return to
// resident is not an event outside the failed attempt. Clearing it here would
// make every idle-interval refusal the next wake sender and retry a failing
// steer once per interval -- the paced retry the queue path declines. A steer
// parked by a Stop is the durable SteeringHeld flag instead, which the
// hasPendingUserInputToRun gate and admission.SteeringCarrierRailOpen already honour.
func (s *Session) wakeRunnableInputAfterResidency() {
	// A pending start is admitted through the same lease, and its own wake
	// (sent once at acceptance) has already been consumed by the refused
	// probe. The fence-clear wake is the same re-probe the Stop path uses: it
	// fires only when a start is claimable right now.
	s.wakeRunnableClientMutationStartAfterFence()
	if !s.hasPendingUserInputToRun() {
		return
	}
	s.admission.WakePendingUserInputPreservingPark()
}

// runnableClientMutationStartTurnID reports the next turn the start path can run
// and whether it is runnable right now. Its start branch mirrors
// claimClientMutationStart's fence guard exactly: NO start is reported runnable
// while an interrupt fence exists, because none can be claimed then. Reporting
// one would make ProcessClientMutationStart arm cancellation for a claim that
// immediately refuses -- a spurious arm/clear on every wake -- and would tell
// sessionWorkPending, and so WireState, that the session has work to resume
// while the fence blocks its only pending start. The queue branches are not
// fenced: they name a turn the fence did not stop. The post-fence wake
// (wakeRunnableClientMutationStartAfterFence) delivers the held start once the
// fence clears.
//
// The start branch also names exactly the turn the claim path will take: the
// head of the same ordered selection (claimableClientMutationStartIDs), not
// whichever start the map happens to yield first. The two must agree, because
// the id named here is what cancellation is armed for and what the claim then
// takes.
func (s *Session) runnableClientMutationStartTurnID() (string, bool) {
	if s == nil || s.clientMutations == nil {
		return "", false
	}
	// The generation is read in place: this runs once per serve-loop iteration
	// beside the queued-input probe, and the journal only grows.
	turnID, runnable := "", false
	steering := s.sampleSteering()
	s.clientMutations.Read(func(snapshot *mutationstore.Snapshot) {
		turnID, runnable = s.runnableClientMutationStartTurnIn(snapshot, steering)
	})
	return turnID, runnable
}

// clientMutationQueueHeadTurnID reports the active turn ID owned by the queue head when it
// is reclaimable by claimClientMutationStart. Like queueHeadClaimable, it
// refuses while an interrupt fence is active or a Stop holds the queue.
func clientMutationQueueHeadTurnID(snapshot *mutationstore.Snapshot) (string, bool) {
	return admission.QueueHeadTurnID(snapshot)
}

// runnableClientMutationStartTurnIn is runnableClientMutationStartTurnID's
// whole decision over one generation. It touches no lock and nothing outside
// the snapshot it is handed, which is what lets the caller read a generation in
// place.
func (s *Session) runnableClientMutationStartTurnIn(snapshot *mutationstore.Snapshot, steering steeringSample) (string, bool) {
	if _, pending, ok := activeIncorporatedQueueMutation(snapshot); ok {
		return pending.TurnID, true
	}
	if snapshot.InterruptFence == nil {
		if startIDs := s.claimableClientMutationStartIDs(snapshot, steering); len(startIDs) > 0 {
			// The start branch is settled BEFORE the queue-head branch, as the claim
			// path settles it, so the turn named here is the one the claim takes. A
			// queue head that goes before every start leaves this list empty.
			// An incorporated queue row owning the active slot has already been
			// handled above so it can settle before a queued answer starts.
			startTurnID := snapshot.PendingExecutions[startIDs[0]].TurnID
			return startTurnID, startTurnID != ""
		}
	}
	if turnID, ok := clientMutationQueueHeadTurnID(snapshot); ok {
		return turnID, true
	}
	return "", false
}

func applyHumanNoteCommit(snapshot *mutationstore.Snapshot, record *mutationstore.Record, stored string, changed bool) appwire.MutationProjectionState {
	return admission.ApplyHumanNoteCommit(snapshot, record, stored, changed)
}

// HeadlessClientMutationConfig configures a headless client-mutation store.
type HeadlessClientMutationConfig = admission.HeadlessConfig

// HeadlessInputKind names the input a claimed prompt carries.
type HeadlessInputKind = admission.HeadlessInputKind

// HeadlessSteeringInput is one pending steering entry claimed for a prompt turn.
type HeadlessSteeringInput = admission.HeadlessSteeringInput

// HeadlessInputClaim is the input one ACP prompt turn delivers.
type HeadlessInputClaim = admission.HeadlessInputClaim

// HeadlessInterruptSample is the worker's live view of the turn a Stop cancels.
type HeadlessInterruptSample = admission.HeadlessInterruptSample

// HeadlessTranscriptTurn is the transcript's mark for one client mutation.
type HeadlessTranscriptTurn = admission.HeadlessTranscriptTurn

// HeadlessCompletion is a recorded completion row's outcome.
type HeadlessCompletion = admission.HeadlessCompletion

// HeadlessTranscriptIndex is the transcript view passed to RecoverTranscribed.
type HeadlessTranscriptIndex = admission.HeadlessTranscriptIndex

// HeadlessRecoveredOutcome tells the worker to record a completion row for a
// turn the previous owner left open.
type HeadlessRecoveredOutcome = admission.HeadlessRecoveredOutcome

// HeadlessRecovery is the result of reconciling a reopened snapshot against the transcript.
type HeadlessRecovery = admission.HeadlessRecovery

// Headless input kinds returned in HeadlessInputClaim.Kind.
const (
	// HeadlessInputStart is a turn/start prompt.
	HeadlessInputStart = "start"
	// HeadlessInputQueue is a queued message becoming its turn.
	HeadlessInputQueue = "queue"
	// HeadlessInputSteering is a carrier turn whose only input is pending user steering.
	HeadlessInputSteering = "steering"
)

type headlessStore = admission.HeadlessStore

// HeadlessClientMutationStore runs client mutations for an owner with no native
// Session (an ACP worker).
type HeadlessClientMutationStore struct {
	*headlessStore
}

// NewHeadlessClientMutationStore loads the session's existing snapshot, or
// starts an empty one, and prepares the headless wrapper around it.
func NewHeadlessClientMutationStore(stateDir, sessionID string, cfg HeadlessClientMutationConfig) (*HeadlessClientMutationStore, error) {
	inner, err := admission.NewHeadlessStore(stateDir, sessionID, cfg)
	if err != nil {
		return nil, err
	}
	return &HeadlessClientMutationStore{headlessStore: inner}, nil
}

// HeadlessUserInputTurn builds the transcript row for a start or queued input.
func HeadlessUserInputTurn(clientMutationID, stableTurnID, text string, actor schema.SessionActor) schema.Turn {
	return admission.HeadlessUserInputTurn(clientMutationID, stableTurnID, text, actor)
}

// HeadlessSteeringTurn builds the user-sourced steering row for a steer.
func HeadlessSteeringTurn(steer HeadlessSteeringInput, owningTurnID string) schema.Turn {
	return admission.HeadlessSteeringTurn(steer, owningTurnID)
}

type clientMutationTranscriptItems = admission.TranscriptItems

type sessionAdmissionHost struct {
	s *Session
}

func (s *Session) admissionHost() sessionAdmissionHost {
	return sessionAdmissionHost{s: s}
}

func (s *Session) admissionDeps() admission.Deps {
	return admission.Deps{
		Emit:           s.emit,
		NotifyFallback: s.notify,
	}
}

func (h sessionAdmissionHost) ReflectInputQueue(update admission.InputQueueUpdate) events.QueueChangedData {
	h.s.mu.Lock()
	h.s.inbox.ReflectClientInput(update.Queue)
	data := h.s.inbox.QueueChangedData()
	data.Revision = update.Revision
	data.ClientMutationIDs = update.MutationIDs
	h.s.mu.Unlock()
	return data
}

func (h sessionAdmissionHost) ReflectClientSteering(client []admission.Steering[admission.InputImage]) {
	h.s.mu.Lock()
	h.s.inbox.ReflectClientSteering(client)
	h.s.mu.Unlock()
}

func (h sessionAdmissionHost) PopSteering(holds admission.Holds) (admission.Steering[admission.InputImage], bool) {
	h.s.mu.Lock()
	entry, ok := h.s.inbox.PopSteering(holds)
	h.s.mu.Unlock()
	return entry, ok
}

func (h sessionAdmissionHost) DaemonSteeringSnapshot() (stateDir, sessionID string, steering []admission.Steering[admission.InputImage]) {
	h.s.mu.Lock()
	steering = h.s.inbox.DaemonSourcedSteering()
	stateDir = h.s.stateDir
	sessionID = h.s.id
	h.s.mu.Unlock()
	return stateDir, sessionID, steering
}

func (h sessionAdmissionHost) RecordedSteeringAwaitingMark() (ids []string, states map[string]string) {
	h.s.mu.Lock()
	ids, states = h.s.inbox.RecordedSteeringAwaitingMark()
	h.s.mu.Unlock()
	return ids, states
}

func (h sessionAdmissionHost) MarkSteeringLanded(ids []string) {
	h.s.mu.Lock()
	for _, id := range ids {
		h.s.inbox.SteeringLanded(id)
	}
	h.s.mu.Unlock()
}

func (h sessionAdmissionHost) UnparkSteering() {
	h.s.mu.Lock()
	h.s.inbox.UnparkSteering()
	h.s.mu.Unlock()
}

// ClientMutationProjection returns the reconstructible retry-safe queue and
// pending-input view from one durable mutation-store generation.
func (s *Session) ClientMutationProjection() (appwire.QueueState, []appwire.PendingMutation) {
	queue, pending, _ := s.ClientMutationProjectionSnapshot()
	return queue, pending
}

// ClientMutationProjectionSnapshot returns the queue and pending-input view
// together with the mutation-store revision it was read at, from one committed
// snapshot.
func (s *Session) ClientMutationProjectionSnapshot() (appwire.QueueState, []appwire.PendingMutation, uint64) {
	if s == nil || s.clientMutations == nil {
		return appwire.QueueState{}, nil, 0
	}
	snapshot := s.clientMutations.Committed()
	queue, pending := admission.QueueProjection(snapshot)
	return queue, pending, snapshot.ConversationRevision
}

func (s *Session) ensureClientMutationStore() error {
	s.clientMutationsInitMu.Lock()
	defer s.clientMutationsInitMu.Unlock()
	if s.clientMutations != nil {
		return nil
	}
	store, err := newClientMutationStore(s.stateDir, s.id)
	if err != nil {
		return err
	}
	s.clientMutations = store
	return nil
}

// AcceptClientMutationQueue durably accepts or replays one client-authored
// queued input.
func (s *Session) AcceptClientMutationQueue(params appwire.TurnQueueParams) (appwire.TurnQueueResponse, error) {
	return s.AcceptClientMutationQueueAs(params, schema.SessionActor{Kind: "human"})
}

// AcceptClientMutationQueueAs accepts or replays a queued input attributed to actor.
func (s *Session) AcceptClientMutationQueueAs(params appwire.TurnQueueParams, actor schema.SessionActor) (appwire.TurnQueueResponse, error) {
	var response appwire.TurnQueueResponse
	lookup, err := s.acceptClientMutation(clientMutationSpec{
		actor:         actor,
		method:        mutationstore.MethodQueue,
		id:            params.ClientMutationID,
		payload:       &params,
		input:         &params.Input,
		preconditions: mutationstore.Preconditions{ExpectedAskRevision: params.ExpectedAskRevision, ExpectedAskBootGeneration: params.ExpectedAskBootGeneration},
	}, func(snapshot *mutationstore.Snapshot, record *mutationstore.Record) error {
		return admission.PrepareQueue(snapshot, record, &params, s.cfg.checkClientTurnBudget)
	}, func(snapshot *mutationstore.Snapshot, record *mutationstore.Record) error {
		return admission.ApplyQueue(s.ID(), snapshot, record, &params, &response)
	})
	if err != nil {
		return appwire.TurnQueueResponse{}, err
	}
	// Only a FRESH application unparks: a replayed accept re-runs no effect
	// callback, so it releases no QueueHeld, and a Stop that landed after the
	// original must keep the rail parked.
	if lookup.Disposition != mutationstore.DispositionReplayed {
		s.unparkRootDelegateAttention()
	}
	if lookup.Disposition == mutationstore.DispositionReplayed {
		// A retry of a queue that was accepted but never run -- the process died
		// between the commit and the wake -- must still provoke a run. Replay is
		// idempotent in the store; the wake is what makes it idempotent in
		// effect.
		s.wakeForPendingQueuedInput()
		return admission.QueueResponseFromRecord(s.ID(), lookup.Record, appwire.MutationDispositionReplayed)
	}
	s.reflectDurableInputQueue()
	// A model call waiting out a usage limit tries once more: the user may
	// know the quota came back.
	s.wakeQuotaWait()
	s.wakeForPendingQueuedInput()
	return response, nil
}

// hasPendingUserInputToRun reports whether ProcessPendingUserInput could find
// anything to run, without claiming it or taking a retirement lease. It asks
// the claim path's own questions -- a claimable queue head, or user steering
// that is neither parked nor held and has a carrier to claim -- on the
// committed store generation. It may over-report (the claims under the lease
// re-decide on the generation they commit against) but never under-reports: a
// store not yet opened may hold a durable queue, so it counts as work.
//
// It reads the generation in place. This runs once per serve-loop iteration
// since the queued-input probe landed, and the journal only ever grows, so
// taking a snapshot here would deep-copy every mutation the session has ever
// accepted to answer a question about a few scalars and two list heads.
func (s *Session) hasPendingUserInputToRun() bool {
	s.clientMutationsInitMu.Lock()
	store := s.clientMutations
	s.clientMutationsInitMu.Unlock()
	if store == nil {
		return true
	}
	// The in-flight sample comes from s.mu, and store.read holds stateMu, so
	// both samples are taken before the store read rather than inside it: the
	// store's serializer must never wait on s.mu.
	steering := s.sampleSteering()
	steeringRunnable := s.hasPendingUserSteering() && !steering.Parked
	askPending := s.HasPendingAsk()
	runnable := false
	store.Read(func(snapshot *mutationstore.Snapshot) {
		if queueHeadClaimable(snapshot, steering) {
			runnable = true
			return
		}
		if !steeringRunnable {
			return
		}
		_, turnID := admission.ClaimableSteeringCarrier(snapshot, steering.InFlight, steering.Parked, steering.NoStartRunner, askPending)
		runnable = turnID != ""
	})
	return runnable
}

// ProcessPendingUserInput runs input the user has already given but the session
// has not delivered -- a queued message, or steering with no turn to land in --
// and reports whether it ran a turn.
//
// It is the counterpart to ProcessClientMutationStart, and exists for the same
// reason: the entry gate refuses every non-user kind while a question is
// pending, so this work delivered as a notification never reaches the drain
// loop that would run it. The gate is right to refuse autonomous wakes, and
// this is not one -- it is the user speaking.
//
// A queued message enters as EntryUserInput, which is also what makes it
// supersede an unanswered question: someone who types instead of answering has
// moved past it. The drain loop also runs queued input ahead of everything
// else while awaiting.
//
// A queued message runs as its own turn. Pending steering has no turn of its
// own to run: it runs as a synthetic queued entry with no content
// (claimSteeringCarrierInput), so it passes the same pending-question gate a
// queued message does (steering is the user speaking too), and its acceptance
// drains the steering the way a queued message's would -- without a user turn
// of its own, a MaxTurns slot, or a transcript append.
//
// onRunnable, when non-nil, is called with the turn id at the moment a claim
// becomes real, so the daemon can publish the running turn and wire
// cancellation to it before the turn starts producing. For steering that id is
// the pending steer's own reserved id, not a freshly minted one, so the id the
// client was told in its Applied receipt is the id that actually runs.
func (s *Session) ProcessPendingUserInput(ctx context.Context, onRunnable func(string)) (string, bool, error) {
	// Wakes are unconditional and coalesce, so one can arrive after the work
	// it was sent for has already run. A wake that finds nothing is not
	// admitted work and must not take a retirement lease: beginning one
	// restarts the idle interval, which would move the deadline from the
	// settlement to whenever the wake happened to run. Returning without a
	// lease is safe because input queued after this check sends its own wake,
	// and until it is claimed queued input and pending steering are
	// themselves retirement evidence (retirementInputBlockers). Input that is
	// present here is claimed under the lease below, which re-decides it.
	if s.inputWaitsForDisk() || !s.hasPendingUserInputToRun() {
		return "", false, nil
	}
	release, admissionErr := s.beginRetirementMutation("turn")
	if admissionErr != nil {
		return "", false, admissionErr
	}
	defer release()
	if err := s.ensureClientMutationStore(); err != nil {
		return "", false, err
	}
	// Each claim below decides the poisoned-transcript refusal on the same
	// generation it claims on, so nothing here has to read a claimability
	// snapshot the claim might then contradict. A wake that claims nothing --
	// an idle poll, or work a Stop parked in the meantime -- stands down
	// quietly, because answering it with an error would turn every poll into a
	// logged failure for the rest of the session's life; a wake that would
	// claim a poisoned transcript refuses before announcing a turn it cannot
	// record.
	queued, refusal := s.popQueueHeadRefusingPoison()
	if refusal != nil {
		return "", false, refusal
	}
	if !queued.HasContent() && s.steeringParkedNow() {
		// A wake the daemon buffered before the last attempt failed -- the
		// steer's own acceptance wake, held while the input that then ran the
		// carrier inline was still running. That attempt spent it; the next
		// wake sender unparks (inbox.steeringParked).
		return "", false, nil
	}
	if !queued.HasContent() && s.hasPendingUserSteering() {
		carrier, carrierRefusal := s.claimSteeringCarrierInput()
		if carrierRefusal != nil {
			return "", false, carrierRefusal
		}
		if !carrier.SteeringCarrier {
			// Another mutation already owns the active-turn slot, or an
			// interrupt fence is ending one: this wake cannot name itself.
			// Stand down rather than run unaddressable -- the steering stays
			// queued for whichever turn runs next, the same stand-down
			// contract mintRunningTurnID's callers rely on.
			return "", false, nil
		}
		queued = carrier
		// The claim is handed back by the run itself, on every exit: the
		// drain loop after each turn, and the entry gate when it refuses a
		// closed session before the loop (releaseSteeringCarrierClaim). One
		// owner, so nothing here releases it a second time.
	}
	if queued.Runnable() {
		// The claims above decided their refusals on the generations they
		// committed against, so a poisoning can still land between a decision and
		// its commit; announceClaimedInput orders the announce against it.
		if err := s.announceClaimedInput(func() {
			if onRunnable != nil && queued.StableTurnID != "" {
				onRunnable(queued.StableTurnID)
			}
		}, func() error {
			if queued.SteeringCarrier {
				s.releaseSteeringCarrierClaim(queuedClientMutationIdentityOf(queued))
				return nil
			}
			if queued.ClientMutationID != "" {
				return s.completeClientMutationTurn(queued.ClientMutationID)
			}
			return nil
		}); err != nil {
			return "", false, err
		}
		if queued.SteeringCarrier {
			// The stand-down set is per-carrier-run: clear anything a previous
			// run left so this claim's membership test reads only this call's
			// stand-downs.
			s.resetSteeringCarrierStoodDown()
		}
		result, err := s.ProcessInputKind(s.claimedInputContext(ctx, queued), queued.Text, queued.Images, EntryUserInput)
		// The pop above is durable and the turn loop's gate can refuse after it,
		// when poisoning lands in between. Put the message back rather than
		// leave it in no queue and no transcript; turn completion is the queue's
		// own restore, the same one the environment-append failure uses.
		//
		// Keyed on the transcript's own refusals -- poisoned or closed -- and
		// nothing wider, deliberately. Every other pre-incorporation failure
		// either unwinds where it happened or is reclaimed by startup recovery,
		// and a wider key would re-queue a turn already recorded in the
		// transcript — an incorporation marking that fails after the entry is
		// durable would deliver the message twice. A close can land after the
		// claim and announce, so it owes the same give-back the poisoned case
		// gets; left claimed, its active turn stays pinned until a restart.
		if transcriptRefusedClaim(err) &&
			!s.clientMutationUserTranscriptIncorporated(queued.ClientMutationID, queued.StableTurnID) {
			if restoreErr := s.completeClientMutationTurn(queued.ClientMutationID); restoreErr != nil {
				err = errors.Join(err, fmt.Errorf("return queued input: %w", restoreErr))
			}
		}
		// A steering carrier that stood down ran no model turn -- its steer was
		// already gone, or its skill selection failed and nothing was carried.
		// Report ran=false so the caller clears the interrupt runner it armed
		// on the claim instead of leaving it pointed at a turn that never
		// started (issue #185 item 3).
		ran := true
		if queued.SteeringCarrier && s.steeringCarrierStoodDown(queued.StableTurnID) {
			ran = false
		}
		return result, ran, err
	}
	return "", false, nil
}

// claimSteeringCarrierInput reserves the durable turn identity for a turn whose
// only job is to carry already-accepted user steering, and returns the entry
// that turn runs as: queued input with no content, whose identity is the head
// steer's. It reuses the id that steer already reserved at its own acceptance
// -- admission.ReserveTurnID, called from AcceptClientMutationSteer/Drain/Promote
// -- rather than minting a fresh one, so the id returned in that mutation's
// Applied receipt is the id that actually runs.
//
// It returns a zero carrier when nothing is claimable: an interrupt fence is
// ending a turn, another mutation already holds the active-turn slot or goes
// first, or (a benign race with whatever cleared hasPendingUserSteering's
// answer between the caller's check and this call) no user steering is left
// pending. The caller
// treats every such case the same way -- stand down -- because the steering
// that prompted the wake, if still queued, stays queued for whichever turn runs
// next; nothing is lost by waiting.
//
// It returns a refusal instead when it would have claimed on a poisoned
// transcript. That refusal is decided on the same generation the claim acts on
// (inside the mutate below), so a poisoning or a Stop that lands after the
// caller decided the steer was runnable cannot hand the steer to a turn the
// transcript cannot record.
func (s *Session) claimSteeringCarrierInput() (queuedInput, error) {
	release, admissionErr := s.beginRetirementMutation("input")
	if admissionErr != nil {
		s.emitDiagnosticWarning(events.WarningData{Message: fmt.Sprintf("steering carrier admission failed: %v", admissionErr)})
		return queuedInput{}, nil
	}
	defer release()
	if err := s.ensureClientMutationStore(); err != nil {
		s.emit(events.WarningData{Message: fmt.Sprintf("open client mutation store: %v", err)})
		return queuedInput{}, nil
	}
	// Eligibility is decided on one sample: the store as the serializer holds
	// it, plus the in-flight set taken under s.mu just before -- the serializer
	// never waits on s.mu, and the set changes only on the input goroutine
	// that is calling here.
	steering := s.sampleSteering()
	if s.cfg.testOnly.steeringCarrierClaiming != nil {
		s.cfg.testOnly.steeringCarrierClaiming()
	}
	// The writer is sampled under s.mu here, before the serializer takes
	// clientMutations.mu; the claim reads only the writer's own lock inside, so
	// the serializer never waits on s.mu.
	writer := s.attachedTranscript()
	answerToTurnIDs := s.pendingAnswerTurnIDs()
	askPending := s.HasPendingAsk()
	var carrier queuedInput
	err := s.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
		if id, turnID := admission.ClaimableSteeringCarrier(snapshot, steering.InFlight, steering.Parked, steering.NoStartRunner, askPending); turnID != "" {
			// The refusal is part of the claim decision, on the generation this
			// claim commits against. Returning it from the mutation is what
			// keeps the refusal from committing anything -- a nil return would
			// save the generation the claim then declined to change.
			if refusal := s.refuseOnUnhealthyTranscript(writer); refusal != nil {
				return refusal
			}
			origin := conversation.SteeringOriginFromJournal(snapshot.Journal, id)
			if admission.SteeringAnswersAsk(origin.Source(), origin, "") {
				record := snapshot.Journal[id]
				if resolution := record.Preconditions.AskResolution(); resolution != nil {
					record.AnswerToTurnIDs = askResolutionTurnIDs(resolution, turnID)
				} else {
					record.AnswerToTurnIDs = admission.AppendAnswerTurnIDs(record.AnswerToTurnIDs, answerToTurnIDs...)
				}
				snapshot.Journal[id] = record
			}
			snapshot.ActiveTurnID = turnID
			carrier = queuedInput{ClientMutationID: id, StableTurnID: turnID, SteeringCarrier: true}
		}
		return nil
	})
	// A refusal is the transcript's, not the store's: distinguish it from a
	// claim write that failed, which parks the steer with a warning instead.
	if transcriptRefusedClaim(err) {
		return queuedInput{}, err
	}
	if err != nil {
		// A refused write parks the steer the way a failed append does: it
		// stays accepted and queued, runnable (hasRunnableUserSteering keeps
		// the session from resting), and nothing here arms a wake of its own
		// -- the next external wake, attach or any accepted client mutation,
		// claims it again. No paced retry. A closed rail or an occupied slot
		// returns nil above.
		s.emit(events.WarningData{Message: fmt.Sprintf("claim steering carrier turn failed: %v; the steering stays queued", err)})
		s.parkSteering()
		return queuedInput{}, nil
	}
	return carrier, nil
}

// carrierSteerOutcome is the carrier's own question after it drained: what
// became of the steer it was claimed for?
type carrierSteerOutcome int

const (
	// carrierSteerDelivered: the transcript holds the steering turn -- the
	// store marked it, or the mark is the only thing missing -- and the model
	// reads it on this turn's request.
	carrierSteerDelivered carrierSteerOutcome = iota
	// carrierSteerUndelivered: the append failed and the steer is back in the
	// queue, accepted.
	carrierSteerUndelivered
	// carrierSteerFailed: the steer's skill selection could not be prepared;
	// the failure is recorded and announced, and there is nothing to carry.
	carrierSteerFailed
)

func (s *Session) carrierSteerOutcome(identity queuedClientMutationIdentity) carrierSteerOutcome {
	if identity.ClientMutationID == "" || s.clientMutations == nil {
		return carrierSteerDelivered
	}
	snapshot := s.clientMutations.Committed()
	s.mu.Lock()
	recorded, inFlight := s.inbox.InFlightState(identity.ClientMutationID)
	s.mu.Unlock()
	if recorded == "failed" || snapshot.Journal[identity.ClientMutationID].ExecutionState == "failed" {
		return carrierSteerFailed
	}
	if _, pending := snapshot.PendingExecutions[identity.ClientMutationID]; pending && (!inFlight || recorded == "") {
		return carrierSteerUndelivered
	}
	return carrierSteerDelivered
}

// markSteeringCarrierStoodDown records that the carrier turn named turnID
// stood down without running a model turn, so ProcessPendingUserInput can
// report ran=false truthfully instead of claiming it ran a turn that never
// started (issue #185 item 3).
func (s *Session) markSteeringCarrierStoodDown(turnID string) {
	if turnID == "" {
		return
	}
	s.mu.Lock()
	if s.steeringCarrierStoodDowns == nil {
		s.steeringCarrierStoodDowns = map[string]struct{}{}
	}
	s.steeringCarrierStoodDowns[turnID] = struct{}{}
	s.mu.Unlock()
}

// steeringCarrierStoodDown reports whether the carrier turn named turnID stood
// down. Keyed by turn id so a stand-down of a different carrier drained in the
// same input cannot false-positive on this one, and stored as a set so an
// earlier stand-down is not erased by a later one (RoboRev #3437). The caller
// resets the set at the start of the next carrier run.
func (s *Session) steeringCarrierStoodDown(turnID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, stoodDown := s.steeringCarrierStoodDowns[turnID]
	return turnID != "" && stoodDown
}

// resetSteeringCarrierStoodDown empties the stand-down set so it never grows
// past the one ProcessPendingUserInput call that observes it.
func (s *Session) resetSteeringCarrierStoodDown() {
	s.mu.Lock()
	s.steeringCarrierStoodDowns = nil
	s.mu.Unlock()
}

func (c *SessionConfig) checkClientTurnBudget(snapshot *mutationstore.Snapshot) error {
	return turnBudgetError(snapshot, c.MaxTurns, true)
}

func turnBudgetError(snapshot *mutationstore.Snapshot, maxTurns int, resumable bool) error {
	if maxTurns > 0 && snapshot.AcceptedTurns+admission.ReservedTurns(snapshot) >= uint64(maxTurns) {
		return &budgetExhaustionError{Budget: exhaustedBudgetTurns, Limit: maxTurns, Resumable: resumable}
	}
	return nil
}

// claimDirectClientMutationTurn takes one turn of the budget for an input that
// comes without a client mutation. userSpeaks says that a person wrote it: like
// an accepted turn/start it ends the wait a Stop began, so what the Stop parked
// goes with this turn or runs after it. A refused prompt releases nothing.
func (s *Session) claimDirectClientMutationTurn(acceptedTurnsFloor uint64, userSpeaks bool) error {
	if err := s.ensureClientMutationStore(); err != nil {
		return err
	}
	released := false
	err := s.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
		if snapshot.AcceptedTurns < acceptedTurnsFloor {
			snapshot.AcceptedTurns = acceptedTurnsFloor
		}
		if err := turnBudgetError(snapshot, s.cfg.MaxTurns, false); err != nil {
			return err
		}
		snapshot.AcceptedTurns++
		if userSpeaks && (snapshot.QueueHeld || snapshot.SteeringHeld) {
			snapshot.QueueHeld = false
			snapshot.SteeringHeld = false
			released = true
		}
		return nil
	})
	if err == nil && released {
		s.unparkRootDelegateAttention()
	}
	return err
}

// returnClaimedDirectClientMutationTurn gives back the one turn a direct input's
// claim took. A claim is a unit and a release returns that unit, whoever else
// claimed in between: measuring against the returning caller's own floor instead
// makes the outcome depend on the order two failed inputs unwind in, and the
// order that loses leaves a turn nobody is using counted against MaxTurns for
// the rest of the session. The caller's failure path runs once per claim
// (session_lifecycle.go's environment-append failure branch), and the zero guard
// is the same one returnClaimedClientMutationStart keeps for the queued claims.
func (s *Session) returnClaimedDirectClientMutationTurn() error {
	return s.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
		if snapshot.AcceptedTurns > 0 {
			snapshot.AcceptedTurns--
		}
		return nil
	})
}

// reflectDurableInputQueue publishes the durable queue's current state as a
// QUEUE_CHANGED event. consumedClientMutationIDs names entries a caller's own
// transition just consumed (a drain folding the queue into steering) so the
// push carries that one-shot fact alongside the durable snapshot; every other
// caller passes none, and the field is absent on the wire (issue #1704).
func (s *Session) reflectDurableInputQueue(consumedClientMutationIDs ...string) {
	s.admission.ReflectInputQueue(s.admissionHost(), s.clientMutations, consumedClientMutationIDs...)
}

func queuedInputFromClientMutation(entry mutationstore.QueueEntry) queuedInput {
	queued := admission.HydrateInput(entry.Input)
	queued.ID = entry.ID
	queued.Files = cloneAttachedFiles(entry.Files)
	return queued
}

func clientMutationInputWithMentions(text string, images []ImageAttachment, skillNames []string, mentions []appwire.InputMention, commandNames ...[]string) []appwire.InputItem {
	return admission.BuildInput(admission.Input[admission.InputImage]{
		Text:         text,
		Mentions:     slices.Clone(mentions),
		Images:       images,
		SkillNames:   skillNames,
		CommandNames: slices.Concat(commandNames...),
	})
}

// AcceptClientMutationSteer durably accepts or replays one client-authored
// steering input.
func (s *Session) AcceptClientMutationSteer(params appwire.TurnSteerParams) (appwire.TurnSteerResponse, error) {
	return s.AcceptClientMutationSteerAs(params, schema.SessionActor{Kind: "human"})
}

// acceptSteeringMutation shares the fresh-vs-replay lifecycle for steer,
// drain-as-steer, and promote-queued-as-steer.
func acceptSteeringMutation[Resp any](
	s *Session,
	spec clientMutationSpec,
	response *Resp,
	receipt func(*Resp) *appwire.MutationReceipt,
	allowEmptyTerminal bool,
	reflectQueue func(),
	prepare, effect mutationstore.Effect,
) (Resp, error) {
	lookup, err := s.acceptClientMutation(spec, prepare, effect)
	if err != nil {
		var zero Resp
		return zero, err
	}
	if allowEmptyTerminal && lookup.Disposition != mutationstore.DispositionReplayed && lookup.Record.OperationState == mutationstore.OperationTerminal {
		return *response, nil
	}
	// Only a fresh application unparks; a replay releases no hold.
	if lookup.Disposition != mutationstore.DispositionReplayed {
		s.unparkRootDelegateAttention()
	}
	if lookup.Disposition == mutationstore.DispositionReplayed {
		var replayed Resp
		if err := mutationstore.Replay(lookup.Record, &replayed, receipt(&replayed)); err != nil {
			return replayed, err
		}
		s.wakeForPendingSteering()
		return replayed, nil
	}
	if reflectQueue != nil {
		reflectQueue()
	}
	s.reflectDurableClientSteering()
	s.wakeQuotaWaitForSteer()
	s.wakeForPendingSteering()
	return *response, nil
}

// AcceptClientMutationSteerAs accepts or replays steering attributed to actor.
func (s *Session) AcceptClientMutationSteerAs(params appwire.TurnSteerParams, actor schema.SessionActor) (appwire.TurnSteerResponse, error) {
	var response appwire.TurnSteerResponse
	return acceptSteeringMutation(s, clientMutationSpec{
		actor:         actor,
		method:        mutationstore.MethodSteer,
		id:            params.ClientMutationID,
		payload:       &params,
		input:         &params.Input,
		preconditions: mutationstore.Preconditions{ExpectedAskRevision: params.ExpectedAskRevision, ExpectedAskBootGeneration: params.ExpectedAskBootGeneration},
	}, &response, func(r *appwire.TurnSteerResponse) *appwire.MutationReceipt { return &r.Receipt }, false, nil,
		func(snapshot *mutationstore.Snapshot, record *mutationstore.Record) error {
			return admission.PrepareSteer(snapshot, record, &params)
		}, func(snapshot *mutationstore.Snapshot, record *mutationstore.Record) error {
			return admission.ApplySteer(s.ID(), snapshot, record, &params, &response)
		})
}

// wakeForPendingSteering asks the session to run a turn when steering is
// waiting and nothing is going to pick it up on its own.
//
// Accepting a steer is only half of landing it: steering sitting in a queue
// nobody drains is lost more quietly than the rejection it replaced. The kick
// is unconditional rather than gated on "is a turn running", because that gate
// loses a race it cannot win -- a turn can pass its final steering drain and
// still own the turn id, so a steer arriving in that window would be skipped
// here and then never looked at again.
//
// An unneeded kick is cheap and safe: the wake finds nothing to deliver and
// no-ops, repeated kicks coalesce into one parked send, and a wake that cannot
// name its turn stands down rather than running unaddressable.
func (s *Session) wakeForPendingSteering() {
	// A Stop parks pending user steering behind the SteeringHeld gate (issue
	// #174). Waking here would restart the session and deliver the steer to the
	// model anyway -- exactly the open steering rail the gate exists to close.
	// The steer stays parked in PendingExecutions/SteeringOrder until a
	// user-initiated run trigger clears the gate, so its causal provenance is
	// never at risk (issue #146, Option C — park in place).
	//
	// Only the user's own steering provokes a turn. Daemon-authored steering --
	// the current-task reminder, hook context, a transcript pointer -- is
	// context for whatever turn runs next, and the round loop drains it into
	// that turn. Waking for it would start a turn before the user has said
	// anything, which is both a turn nobody asked for and a turn that can hold
	// the session's turn identity when the opening turn/start arrives.
	s.reconcileRecordedSteering()
	if !s.hasRunnableUserSteering() {
		return
	}
	s.wakePendingUserInput()
}

// wakeForPendingQueuedInput is wakeForPendingSteering's counterpart for
// turn/queue. Control is session-scoped, so a queue is accepted with no turn
// running -- and an idle session is parked awaiting input, so nothing runs what
// was just accepted unless it is asked to.
//
// It is unconditional on turn state for the same reason steering's is: a turn
// can pass its final queue check and still own the turn id, so gating on "is a
// turn running" would skip exactly the arrival that needs the kick. An unneeded
// wake is cheap -- it finds nothing runnable and no-ops, and repeated wakes
// coalesce into one parked send.
func (s *Session) wakeForPendingQueuedInput() {
	if s.queueDepth() == 0 {
		return
	}
	s.wakePendingUserInput()
}

// AcceptClientMutationDrainAsSteer durably accepts or replays one queued-
// input drain into steering.
func (s *Session) AcceptClientMutationDrainAsSteer(params appwire.TurnDrainAsSteerParams) (appwire.TurnDrainAsSteerResponse, error) {
	return s.AcceptClientMutationDrainAsSteerAs(params, schema.SessionActor{Kind: "human"})
}

// AcceptClientMutationDrainAsSteerAs accepts or replays drain-and-steer attributed to actor.
func (s *Session) AcceptClientMutationDrainAsSteerAs(params appwire.TurnDrainAsSteerParams, actor schema.SessionActor) (appwire.TurnDrainAsSteerResponse, error) {
	var response appwire.TurnDrainAsSteerResponse
	var consumedClientMutationIDs []string
	return acceptSteeringMutation(s, clientMutationSpec{
		actor:         actor,
		method:        mutationstore.MethodDrain,
		id:            params.ClientMutationID,
		payload:       &params,
		input:         &params.Input,
		preconditions: mutationstore.Preconditions{ExpectedQueueRevision: &params.ExpectedQueueRevision},
	}, &response, func(r *appwire.TurnDrainAsSteerResponse) *appwire.MutationReceipt { return &r.Receipt }, true,
		func() { s.reflectDurableInputQueue(consumedClientMutationIDs...) },
		func(snapshot *mutationstore.Snapshot, record *mutationstore.Record) error {
			return admission.PrepareDrainAsSteer(snapshot, record, &params)
		}, func(snapshot *mutationstore.Snapshot, record *mutationstore.Record) error {
			return admission.ApplyDrainAsSteer(s.ID(), snapshot, record, &params, &response, &consumedClientMutationIDs)
		})
}

// AcceptClientMutationPromoteQueuedAsSteer durably accepts or replays one
// queued-input promotion into steering.
func (s *Session) AcceptClientMutationPromoteQueuedAsSteer(params appwire.TurnPromoteQueuedAsSteerParams) (appwire.TurnPromoteQueuedAsSteerResponse, error) {
	return s.AcceptClientMutationPromoteQueuedAsSteerAs(params, schema.SessionActor{Kind: "human"})
}

// AcceptClientMutationPromoteQueuedAsSteerAs accepts or replays promotion attributed to actor.
func (s *Session) AcceptClientMutationPromoteQueuedAsSteerAs(params appwire.TurnPromoteQueuedAsSteerParams, actor schema.SessionActor) (appwire.TurnPromoteQueuedAsSteerResponse, error) {
	var response appwire.TurnPromoteQueuedAsSteerResponse
	var consumedClientMutationIDs []string
	return acceptSteeringMutation(s, clientMutationSpec{
		actor:         actor,
		method:        mutationstore.MethodPromote,
		id:            params.ClientMutationID,
		payload:       &params,
		preconditions: mutationstore.Preconditions{ExpectedEntryID: params.ExpectedEntryID},
	}, &response, func(r *appwire.TurnPromoteQueuedAsSteerResponse) *appwire.MutationReceipt { return &r.Receipt }, true,
		func() { s.reflectDurableInputQueue(consumedClientMutationIDs...) },
		func(snapshot *mutationstore.Snapshot, record *mutationstore.Record) error {
			return admission.PreparePromoteQueued(snapshot, record, &params)
		}, func(snapshot *mutationstore.Snapshot, record *mutationstore.Record) error {
			return admission.ApplyPromoteQueued(s.ID(), snapshot, record, &params, &response, &consumedClientMutationIDs)
		})
}

// AcceptClientMutationCancelQueued durably accepts or replays one queued-
// input cancellation.
func (s *Session) AcceptClientMutationCancelQueued(params appwire.TurnCancelQueuedParams) (appwire.TurnCancelQueuedResponse, error) {
	var response appwire.TurnCancelQueuedResponse
	var consumedClientMutationIDs []string
	lookup, err := s.acceptClientMutation(clientMutationSpec{
		method:               mutationstore.MethodCancel,
		id:                   params.ClientMutationID,
		payload:              &params,
		preconditions:        mutationstore.Preconditions{ExpectedEntryID: params.ExpectedEntryID},
		allowDuringInterrupt: true,
	}, func(snapshot *mutationstore.Snapshot, record *mutationstore.Record) error {
		return admission.PrepareCancelQueued(snapshot, record, &params)
	}, func(snapshot *mutationstore.Snapshot, record *mutationstore.Record) error {
		return mutationstore.ApplyCancelQueued(s.ID(), snapshot, record, &response, &consumedClientMutationIDs)
	})
	if err != nil {
		return appwire.TurnCancelQueuedResponse{}, err
	}
	if lookup.Disposition == mutationstore.DispositionReplayed {
		var replayed appwire.TurnCancelQueuedResponse
		if err := mutationstore.Replay(lookup.Record, &replayed, &replayed.Receipt); err != nil {
			return replayed, err
		}
		return replayed, nil
	}
	s.reflectDurableInputQueue(consumedClientMutationIDs...)
	s.wakeForPendingQueuedInput()
	// The cancelled message may have been the one a waiting start stood behind.
	s.wakeRunnableClientMutationStartAfterFence()
	return response, nil
}

func (s *Session) reflectDurableClientSteering() {
	s.admission.ReflectClientSteering(s.admissionHost(), s.clientMutations)
}

func clientSteeringFromSnapshot(snapshot mutationstore.Snapshot) []steeringMessage {
	return admission.ClientSteeringFromSnapshot(snapshot)
}

// restoreDurableClientMutationQueues projects the mutation snapshot into the
// runtime queues before a restored Session becomes visible. It emits nothing:
// reconnect projections read the already-restored fields.
func (s *Session) restoreDurableClientMutationQueues() {
	s.admission.SetRecoveredTurnID(s.recoveredStartTurnID())
	restoredTurns, restoredItems := s.admission.RestoredTranscript()
	incorporated := make(map[string]string, len(restoredTurns))
	maps.Copy(incorporated, restoredTurns)
	steeringOutcome := map[string]string{}
	for id, items := range restoredItems {
		if outcome := items.SteeringOutcome(); outcome != "" {
			steeringOutcome[id] = outcome
		}
	}
	for _, turn := range s.history {
		if turn.ClientMutationID != "" {
			incorporated[turn.ClientMutationID] = turn.StableTurnID
			switch turn.Kind {
			case schema.TurnSteering:
				steeringOutcome[turn.ClientMutationID] = "incorporated"
			case schema.TurnFailure:
				steeringOutcome[turn.ClientMutationID] = "failed"
			}
		}
	}
	if err := s.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
		if snapshot.AcceptedTurns < uint64(s.turns) {
			snapshot.AcceptedTurns = uint64(s.turns)
		}
		return admission.ReconcileTranscript(snapshot, incorporated, steeringOutcome)
	}); err != nil {
		s.emit(events.WarningData{Message: fmt.Sprintf("restore client mutations failed: %v", err)})
	}
	snapshot := s.clientMutations.Committed()
	inputs := make([]queuedInput, 0, len(snapshot.InputQueue))
	for _, entry := range snapshot.InputQueue {
		inputs = append(inputs, queuedInputFromClientMutation(entry))
	}
	s.admission.RecordQueueRevision(snapshot.QueueRevision)
	s.inbox.ReflectClientInput(inputs)
	for _, entry := range clientSteeringFromSnapshot(snapshot) {
		s.inbox.AppendSteering(entry)
	}
}

// markClaimedUserTranscriptIncorporated records in the store that the
// transcript holds a claimed message. The transcript is what makes it so, so
// the mark holds whether or not the disk saves it: mutationstore.ErrUnsaved
// leaves the message incorporated and the session saving it later.
func (s *Session) markClaimedUserTranscriptIncorporated(clientMutationID string) error {
	if clientMutationID == "" {
		return nil
	}
	err := s.clientMutations.MutateSettled(func(snapshot *mutationstore.Snapshot) error {
		pending, ok := snapshot.PendingExecutions[clientMutationID]
		if !ok {
			return nil
		}
		if pending.Method != mutationstore.MethodQueue && pending.Method != mutationstore.MethodStart {
			return fmt.Errorf("client mutation %q is %q, want user input", clientMutationID, pending.Method)
		}
		record, ok := snapshot.Journal[clientMutationID]
		if !ok {
			return fmt.Errorf("claimed client mutation %q has no journal record", clientMutationID)
		}
		record.ExecutionState = "incorporated"
		record.ProjectionState = appwire.MutationProjectionReflected
		pending.ExecutionState = "incorporated"
		pending.ProjectionState = appwire.MutationProjectionReflected
		snapshot.Journal[clientMutationID] = record
		snapshot.PendingExecutions[clientMutationID] = pending
		return nil
	})
	if errors.Is(err, mutationstore.ErrUnsaved) {
		s.waitForDisk()
	}
	return err
}

func (s *Session) clientMutationUserTranscriptIncorporated(clientMutationID, stableTurnID string) bool {
	if clientMutationID == "" || s.clientMutations == nil {
		return false
	}
	pending, ok := s.clientMutations.Committed().PendingExecutions[clientMutationID]
	return ok &&
		(pending.Method == mutationstore.MethodQueue || pending.Method == mutationstore.MethodStart) &&
		pending.ExecutionState == "incorporated" &&
		pending.TurnID == stableTurnID
}

// clientMutationTranscriptHolds reports whether this session's history already
// holds a turn for this client mutation and stable turn id. It is not the store's
// incorporation mark: the user-input turn is written to the transcript before
// that mark is stored, so a mark that failed leaves an execution the store still
// calls "claimed" whose turn is already on disk. Requeueing that one appends and
// processes the message twice.
func (s *Session) clientMutationTranscriptHolds(clientMutationID, stableTurnID string) bool {
	items := s.clientMutationTranscriptItems(clientMutationID, stableTurnID)
	return items.User || items.Failure
}

// claimedQueuedRecordedInTranscript samples which of this session's claimed queue
// executions the transcript already holds, keyed by client mutation id.
//
// Callers MUST take this before they enter the store serializer: the transcript
// scan takes Session.mu, and the serializer never waits on it. It is the same
// shape as recordedSteeringAwaitingMark, which exists for the same reason.
func (s *Session) claimedQueuedRecordedInTranscript() map[string]bool {
	if s == nil || s.clientMutations == nil {
		return nil
	}
	var recorded map[string]bool
	for id, pending := range s.clientMutations.Committed().PendingExecutions {
		if pending.Method != mutationstore.MethodQueue || pending.ExecutionState != "claimed" {
			continue
		}
		if s.clientMutationTranscriptHolds(id, pending.TurnID) {
			if recorded == nil {
				recorded = make(map[string]bool)
			}
			recorded[id] = true
		}
	}
	return recorded
}

func (s *Session) beginClientMutationFailure(clientMutationID string, cause error) error {
	return s.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
		pending, ok := snapshot.PendingExecutions[clientMutationID]
		if !ok || (pending.Method != mutationstore.MethodStart && pending.Method != mutationstore.MethodQueue) {
			return fmt.Errorf("client input %q is not pending", clientMutationID)
		}
		record := snapshot.Journal[clientMutationID]
		record.ExecutionState = "failureRecording"
		record.Failure = &mutationstore.Failure{Message: cause.Error()}
		pending.ExecutionState = "failureRecording"
		snapshot.Journal[clientMutationID] = record
		snapshot.PendingExecutions[clientMutationID] = pending
		return nil
	})
}

func (s *Session) recoverClientMutationFailures(publishEnvironment bool) error {
	if s == nil || s.clientMutations == nil {
		return nil
	}
	snapshot := s.clientMutations.Snapshot()
	for id, pending := range snapshot.PendingExecutions {
		record := snapshot.Journal[id]
		if (pending.Method != mutationstore.MethodStart && pending.Method != mutationstore.MethodQueue) ||
			pending.ExecutionState != "failureRecording" ||
			record.Failure == nil {
			continue
		}
		// At restore no execution runs: the failed start's entries form its
		// own execution, which ends failed. Inside a running turn they join it.
		// A failure whose entries are all recorded has nothing to add, but a
		// crash may have left its execution open without a completion: that is
		// completed failed here, not left for a later restart to call
		// interrupted.
		items := s.clientMutationTranscriptItems(id, pending.TurnID)
		idle := s.attachedTranscript().RunningTurnID() == ""
		own := idle && (!items.User || !items.Failure)
		// Only peeked here: taking it now, before the record below runs,
		// would drop it for good if that record fails — closeAbandonedExecutions
		// can then never close the turn. It is taken below, once the record
		// that lets this branch complete the turn has actually succeeded.
		wasOpen := idle && s.hasOpenPendingExecution(pending.TurnID)
		if own {
			s.beginExecution(pending.TurnID)
		}
		err := s.recordClientMutationFailure(id, pending, record.Files, *record.Failure, publishEnvironment)
		switch {
		case own && err == nil:
			s.completeExecution(schema.TurnFailed)
			if wasOpen {
				// This turn also crashed open once before (closeCrashedExecutions
				// left the marker at restore) and is completed above, now that
				// the record it completes over has actually landed:
				// closeAbandonedExecutions must not find the marker still here
				// and complete it a second time, interrupted, over the failed
				// completion just written.
				s.takeOpenPendingExecution(pending.TurnID)
			}
		case wasOpen && err == nil:
			// Take the marker only once the completion it lets close has
			// actually landed: taking it first, before the write below runs,
			// would drop it for good if that write fails, and nothing else
			// ever completes this turn -- a later restart would then close
			// it interrupted instead of failed (the same care the "own"
			// branch above takes with this same marker).
			rec, completeErr := s.completeTurn(pending.TurnID, schema.TurnFailed)
			if retained := retainedUnsyncedError(completeErr); retained != nil {
				// Recorded but not yet durable: adopted, not an error --
				// chase durability the same way completeExecution does,
				// rather than leaving the debt with nothing to retry it.
				s.settleRetainedUnsynced(retained, "a turn completion")
			} else if completeErr != nil {
				err = fmt.Errorf("complete recovered failed turn: %w", completeErr)
			}
			if rec.Recorded {
				s.takeOpenPendingExecution(pending.TurnID)
				s.admission.MarkRecoveryAppendedTurn() // restore re-reads what it appended
			}
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *Session) recordClientMutationFailure(
	clientMutationID string,
	pending appwire.PendingMutation,
	files []schema.AttachedFile,
	failure mutationstore.Failure,
	publishEnvironment bool,
) error {
	items := s.clientMutationTranscriptItems(clientMutationID, pending.TurnID)
	queued := queuedInputFromClientMutation(mutationstore.QueueEntry{Input: pending.Input, Files: files})
	if !items.User {
		if err := s.clientMutationFailureFault("before_user"); err != nil {
			return err
		}
		if err := s.appendEnvironmentContext(publishEnvironment); err != nil {
			return fmt.Errorf("append environment context: %w", err)
		}
		// Persist the failed start's attachments before its turn is built so
		// the message can name their durable paths (agent/session_queue.go);
		// idempotent by content, so a first attempt that already wrote the
		// bytes rewrites the same path.
		queued.Images = s.persistInputImages(queued.Images)
		turn := schema.NewTurn(schema.TurnUserInput, admission.BuildSelectedUserInputMessage(queued.Text, queued.Images, s.modelFacingFiles(queued.Files), queued.SkillNames))
		turn.CommandInput = commandInputRecordFromQueued(queued)
		turn.ClientMutationID = clientMutationID
		conversation.AttachVoicePresentation(&turn, queued.VoicePresentation, clientMutationID)
		conversation.SetInputAuthor(&turn, s.clientMutationActor(clientMutationID))
		turn.StableTurnID = pending.TurnID
		turn.Files = cloneAttachedFiles(queued.Files)
		s.setClientMutationAskEvidence(&turn, clientMutationID, "")
		// The typed selection must ride the persisted failed input before the
		// journal payload cleanup below clears it: the record keeps both the
		// names and the original prose for correction and explicit retry.
		if len(queued.SkillNames) > 0 {
			turn.SkillState = &schema.SkillTurnState{Input: skillInputRecordFromQueued(queued)}
		}
		if err := s.appendTurnAfterTranscriptWrite(
			turn,
			func() error { return s.writeTranscriptSyncedLocked(turn) },
			func() {
				s.admission.MarkRecoveryAppendedTurn()
				s.history = append(s.history, turn)
			},
		); err != nil {
			return fmt.Errorf("append failed client start input: %w", err)
		}
		if err := s.clientMutationFailureFault("after_user"); err != nil {
			return err
		}
	}
	if !items.Failure {
		if err := s.clientMutationFailureFault("before_failure"); err != nil {
			return err
		}
		info := &schema.TurnFailureInfo{Message: failure.Message}
		turn := schema.NewTurn(schema.TurnFailure, llm.System(failure.Message))
		turn.ClientMutationID = clientMutationID
		turn.StableTurnID = pending.TurnID
		turn.Error = info
		if err := s.appendTurnAfterTranscriptWrite(
			turn,
			func() error { return s.writeTranscriptSyncedLocked(turn) },
			func() {
				s.admission.MarkRecoveryAppendedTurn()
				s.history = append(s.history, turn)
			},
		); err != nil {
			return fmt.Errorf("append failed client start diagnostic: %w", err)
		}
		if err := s.clientMutationFailureFault("after_failure"); err != nil {
			return err
		}
	}
	return s.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
		pending, ok := snapshot.PendingExecutions[clientMutationID]
		if !ok {
			return nil
		}
		record := snapshot.Journal[clientMutationID]
		record.OperationState = mutationstore.OperationTerminal
		record.ExecutionState = "failed"
		record.ProjectionState = appwire.MutationProjectionReflected
		record.Payload = nil
		snapshot.Journal[clientMutationID] = record
		delete(snapshot.PendingExecutions, clientMutationID)
		if snapshot.ActiveTurnID == pending.TurnID {
			snapshot.ActiveTurnID = ""
		}
		return nil
	})
}

func (s *Session) clientMutationTranscriptItems(clientMutationID, stableTurnID string) clientMutationTranscriptItems {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.admission.TranscriptItemsFor(clientMutationID, stableTurnID, s.history)
}

func (s *Session) clientMutationFailureFault(boundary string) error {
	if s.clientMutationFailureRecoveryFault == nil {
		return nil
	}
	return s.clientMutationFailureRecoveryFault(boundary)
}

// finalizeIncorporatedSteering records in the store that a client steer's
// transcript append landed: the steer is incorporated and leaves the pending
// executions and the steering order.
func (s *Session) finalizeIncorporatedSteering(clientMutationID string) error {
	if clientMutationID == "" {
		return nil
	}
	return s.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
		pending, ok := snapshot.PendingExecutions[clientMutationID]
		if !ok {
			return nil
		}
		if pending.Method == mutationstore.MethodQueue {
			return fmt.Errorf("queued input %q cannot finalize at transcript append", clientMutationID)
		}
		admission.FinalizeSteering(snapshot, clientMutationID, "incorporated")
		return nil
	})
}

// completeClientMutationTurn is the lifecycle completion hook for Task 4.
// Queue transcript incorporation retains the payload and stable turn identity;
// only durable terminal completion may remove the runnable execution.
func (s *Session) completeClientMutationTurn(clientMutationID string) error {
	_, err := s.completeClientMutationTurnWithState(clientMutationID, "terminal")
	return err
}

// completeClientMutationTurnWithState settles one client-mutation turn and
// reports whether doing so finalized an interrupt fence naming that turn --
// i.e. whether a Stop is what ended it. The drain loop needs that fact: a turn
// ended by a Stop must leave the queue head parked (wms7's ruling), while a
// turn ended by a bare host cancellation may still drain it, and by the time
// the drain loop asks, the fence this call just finalized is already gone.
//
// The turn is over whatever the disk says: a refused save does not make it run
// again. The error is then mutationstore.ErrUnsaved, and the session keeps
// trying to save the settlement.
func (s *Session) completeClientMutationTurnWithState(clientMutationID, executionState string) (stopFinalized bool, err error) {
	returned := false
	// For the fence this completion may finalize; sampled outside the mutate.
	recordedIDs, recorded := s.recordedSteeringAwaitingMark()
	// Whether the transcript already holds this execution's turn, also sampled
	// outside the mutate: the transcript scan takes Session.mu, and the store
	// serializer must never wait on it.
	claimedRecorded := s.claimedQueuedRecordedInTranscript()
	fenceFinalized := false
	err = s.clientMutations.MutateSettled(func(snapshot *mutationstore.Snapshot) error {
		pending, ok := snapshot.PendingExecutions[clientMutationID]
		if !ok {
			return nil
		}
		// A queued turn that was claimed and never recorded did not run, and
		// settling it here would lose it: the entry is already out of the input
		// queue and nothing else puts it back within this process. Return the
		// claim instead. The ordinary way to reach this is a cancelled context,
		// and a Stop is what cancels it (katas e519 + nss1).
		//
		// "claimed" is not enough: the user-input turn is written to the
		// transcript before its incorporation mark, so a mark that failed leaves
		// a claimed execution whose turn is already on disk. Requeueing that one
		// appends and processes the message a second time, so the transcript
		// decides, on the fact the caller sampled outside this serializer.
		//
		// A recorded claim is not left claimed either: that would keep the active
		// turn pinned on a message the session already ran, wedging every later
		// turn until a restart. The transcript holding the turn IS the thing
		// incorporation records, so the execution is promoted and settles through
		// the same path an incorporated one takes -- no second append, no second
		// run, and the active turn is cleared below.
		if pending.ExecutionState == "claimed" && pending.Method == mutationstore.MethodQueue {
			if claimedRecorded[clientMutationID] {
				pending.ExecutionState = "incorporated"
				snapshot.PendingExecutions[clientMutationID] = pending
			} else {
				record := snapshot.Journal[clientMutationID]
				if err := admission.ReturnClaimedQueued(snapshot, clientMutationID, pending, &record); err != nil {
					return err
				}
				record.ExecutionState = "accepted"
				snapshot.Journal[clientMutationID] = record
				snapshot.QueueRevision++
				returned = true
				// The turn-boundary half of wms7. A turn claimed out of the queue and
				// stopped during its PRE-TURN WORK ends here, not in the incorporated
				// branch below, so reporting the Stop only from there left the drain
				// loop hearing "a bare host cancellation" -- and running the very
				// message the user stopped, which it has just put back on the queue.
				//
				// Nothing is finalized here: the interrupt does that after this
				// completion returns, which is exactly why the fence is still legible
				// from this branch and why reporting it costs nothing.
				if snapshot.InterruptFence != nil && snapshot.InterruptFence.ExpectedTurnID == pending.TurnID {
					stopFinalized = true
				}
				return nil
			}
		}
		if pending.ExecutionState != "incorporated" {
			return nil
		}
		if pending.Method != mutationstore.MethodQueue && pending.Method != mutationstore.MethodStart {
			return fmt.Errorf("client mutation %q is not a user turn", clientMutationID)
		}
		record := snapshot.Journal[clientMutationID]
		record.OperationState = mutationstore.OperationTerminal
		record.ExecutionState = executionState
		if snapshot.InterruptFence != nil && snapshot.InterruptFence.ExpectedTurnID == pending.TurnID {
			record.ExecutionState = "interrupted"
		}
		record.ProjectionState = appwire.MutationProjectionReflected
		record.Payload = nil
		snapshot.Journal[clientMutationID] = record
		delete(snapshot.PendingExecutions, clientMutationID)
		if snapshot.ActiveTurnID == pending.TurnID {
			snapshot.ActiveTurnID = ""
		}
		if snapshot.InterruptFence != nil && snapshot.InterruptFence.ExpectedTurnID == pending.TurnID {
			stopFinalized = true
			fenceFinalized = true
			finalized, finalizeErr := admission.FinalizeInterrupt(snapshot, s.ID(), recorded, claimedRecorded)
			returned = returned || finalized
			return finalizeErr
		}
		return nil
	})
	if errors.Is(err, mutationstore.ErrUnsaved) {
		s.waitForDisk()
	} else if err != nil {
		return false, err
	}
	if fenceFinalized {
		s.steeringMarked(recordedIDs)
		// The Stop that fenced this turn has finalized, so a start the fence was
		// holding back can now be claimed. Nothing else wakes it: a Stop parks
		// the input queue, and wakeForPendingSteering only serves steering.
		s.wakeRunnableClientMutationStartAfterFence()
	}
	if returned {
		// The durable queue grew a message back. queueDepth,
		// WireState and the queued-input wake all read the process-local copy,
		// so without this the message is durably present and invisible -- and
		// the wake that would run it gates on that same stale depth.
		s.reflectDurableInputQueue()
		s.wakeForPendingQueuedInput()
	}
	return stopFinalized, err
}

// appendClientMutationTranscriptLocked writes a client-mutation turn's
// transcript entry; callers hold attentionMu (their append/write pair —
// appendTurnAfterTranscriptWrite). The test seam runs under that hold; seam
// closures only record turns or inject errors.
func (s *Session) appendClientMutationTranscriptLocked(turn schema.Turn) error {
	if s.clientMutationTranscriptAppend != nil {
		return s.clientMutationTranscriptAppend(turn)
	}
	// Durability owner: the client-mutation journal and the steering/user-input
	// claim consumers advance on this record, so it must be synced, not merely
	// recorded, before they do (H1).
	return s.writeTranscriptSyncedLocked(turn)
}
