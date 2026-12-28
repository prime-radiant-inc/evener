package agent

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/internal/sysmsg"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

func validateSessionActor(actor schema.SessionActor, method string) error {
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

func wireSessionActor(actor schema.SessionActor) appwire.SessionActor {
	if actor.Kind == "" {
		actor.Kind = "human"
	} // transcripts predating actor metadata
	return appwire.SessionActor(actor)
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
// structured AppWire contract at the daemon boundary. Existing WireErrors are
// already authoritative. A reused ID with different content is a protocol
// error; any other unclassified failure means the journal could not prove the
// outcome and retry must remain blocked until persistence recovers.
func NormalizeClientMutationError(clientMutationID string, err error) error {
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
	var uploadsDir string
	var staged []stagedAttachmentFile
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
			uploadsDir, staged, err = s.stageClientMutationFiles(*spec.input)
			if err != nil {
				if inFlight {
					return mutationstore.Lookup{}, err
				}
				return mutationstore.Lookup{}, appwire.InternalError("stage attached files: " + err.Error()).NotAccepted(spec.id)
			}
			defer removeStagedAttachmentFiles(staged)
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
			files, promoteErr := promoteClientMutationFiles(uploadsDir, staged)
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
		askCapture, askErr := captureAskFence(askQuestion, askState, spec.preconditions.ExpectedAskRevision, spec.preconditions.ExpectedAskBootGeneration)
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
			nameConversationInputs(snapshot, record, spec.input != nil && len(*spec.input) > 0)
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

func attachmentMarker(metadata map[string]string) int {
	marker, _ := strconv.Atoi(metadata["marker"])
	return marker
}

// canonicalFilesFromStaged builds the journal's hash-matched file descriptors
// from already-staged files so accepted mutations hash and sniff bytes once.
func canonicalFilesFromStaged(staged []stagedAttachmentFile) []mutationstore.CanonicalFile {
	files := make([]mutationstore.CanonicalFile, len(staged))
	for i, file := range staged {
		files[i] = mutationstore.CanonicalFile{
			Name:      file.OrigName,
			MediaType: file.MediaType,
			Marker:    file.Marker,
			SHA:       file.SHA,
			Size:      file.Size,
		}
	}
	return files
}

// canonicalClientMutationFiles describes every file item in input without
// carrying its bytes. Used for settled-record replays that skip staging.
func canonicalClientMutationFiles(input []appwire.InputItem) []mutationstore.CanonicalFile {
	var files []mutationstore.CanonicalFile
	for _, item := range input {
		if item.Type != "file" {
			continue
		}
		sum := sha256.Sum256(item.Data)
		files = append(files, mutationstore.CanonicalFile{
			Name:      item.Name,
			MediaType: detectAttachmentMediaType(item.Name, item.MediaType, item.Data),
			Marker:    attachmentMarker(item.Metadata),
			SHA:       hex.EncodeToString(sum[:]),
			Size:      int64(len(item.Data)),
		})
	}
	return files
}

// stageClientMutationFiles writes every file item's bytes into the session
// scratch and returns the staging descriptors. The caller owns the temps:
// promotion removes them, and a mutation that never reaches its effect removes
// them on return.
func (s *Session) stageClientMutationFiles(input []appwire.InputItem) (string, []stagedAttachmentFile, error) {
	uploadsDir, createdScratch, err := s.ensureUploadsDir()
	if err != nil {
		return "", nil, err
	}
	if createdScratch {
		// The scratch is new, so the session metadata that names it must land
		// before any turn can reference a path inside it. The store serializer
		// is not held here, which is what lets this take the meta locks.
		if err := s.saveMeta(); err != nil {
			return "", nil, fmt.Errorf("persist session scratch: %w", err)
		}
	}
	var staged []stagedAttachmentFile
	for _, item := range input {
		if item.Type != "file" {
			continue
		}
		file, err := stageAttachmentBytes(uploadsDir, item.Data, item.Name, item.MediaType, attachmentMarker(item.Metadata))
		if err != nil {
			removeStagedAttachmentFiles(staged)
			return "", nil, err
		}
		staged = append(staged, file)
	}
	return uploadsDir, staged, nil
}

// removeStagedAttachmentFiles drops staging temps a mutation never promoted.
func removeStagedAttachmentFiles(staged []stagedAttachmentFile) {
	for _, file := range staged {
		_ = os.Remove(file.TempPath)
	}
}

// promoteClientMutationFiles links the staged files into place and returns the
// recorded attachments. Promotion dedupes identical bytes, so a crash takeover
// that stages and promotes again lands on the same paths.
func promoteClientMutationFiles(uploadsDir string, staged []stagedAttachmentFile) ([]schema.AttachedFile, error) {
	if len(staged) == 0 {
		return nil, nil
	}
	files := make([]schema.AttachedFile, 0, len(staged))
	for _, file := range staged {
		promoted, err := promoteStagedAttachment(uploadsDir, file)
		if err != nil {
			return nil, err
		}
		files = append(files, promoted)
	}
	return files, nil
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

// missingScratchAttachment reports the first recorded attachment whose
// materialized file is gone or is no longer a regular file. A path is the
// authority: the display name is the sanitized original and need not match the
// on-disk entry after a name collision.
func missingScratchAttachment(files []schema.AttachedFile) error {
	for _, file := range files {
		if file.Path == "" {
			continue
		}
		info, err := os.Stat(file.Path)
		if err != nil {
			return fmt.Errorf("attachment %q is no longer available: %w", file.Name, err)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("attachment %q is no longer a regular file", file.Name)
		}
	}
	return nil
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
	receipts := make([]appwire.MutationReceipt, 0, len(ids))
	for _, id := range ids {
		record, ok := snapshot.Journal[id]
		if !ok {
			continue
		}
		switch record.OperationState {
		case mutationstore.OperationApplied, mutationstore.OperationTerminal:
			receipt := mutationstore.Receipt(threadID, record, appwire.MutationDispositionApplied, record.ProjectionState)
			if consumed := consumedMutationIDsFromResult(record.Result); len(consumed) > 0 {
				receipt.ConsumedClientMutationIDs = consumed
			}
			receipts = append(receipts, receipt)
		}
	}
	return receipts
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
	if len(raw) == 0 {
		return nil
	}
	var envelope struct {
		Receipt appwire.MutationReceipt `json:"receipt"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil || len(envelope.Receipt.ConsumedClientMutationIDs) == 0 {
		return nil
	}
	return slices.Clone(envelope.Receipt.ConsumedClientMutationIDs)
}

func hasPendingClientExecution(snapshot *mutationstore.Snapshot) bool {
	for _, pending := range snapshot.PendingExecutions {
		switch pending.Method {
		case mutationstore.MethodStart, mutationstore.MethodQueue, appwire.MethodTurnSteer, appwire.MethodTurnPromoteQueuedAsSteer, appwire.MethodTurnDrainAsSteer, appwire.MethodNotesHumanSet:
			if pending.ExecutionState != "incorporated" {
				return true
			}
		}
	}
	return false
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
		if len(params.Input) == 0 {
			mutationstore.Reject(record, appwire.InvalidParams("input is required"))
			return nil
		}
		if params.RequireIdle {
			if snapshot.ActiveTurnID != "" || len(snapshot.InputQueue) > 0 || hasPendingClientExecution(snapshot) {
				return appwire.TargetBusy("target session is busy").NotAccepted(record.ClientMutationID)
			}
		}
		// A start that meets a running turn, or work accepted before it, waits
		// behind it: the turn began in the moment the person sent, and the
		// message runs in its accepted order. The reply to a question is the
		// exception. A question takes one reply, so a second one, from a client
		// that has not seen the first, goes back instead of running as a message
		// about a question nobody asks any more.
		if answersQuestion(params) && (startWaitsToRun(snapshot) || snapshot.ActiveTurnID != "" && !questionOpen) {
			mutationstore.Reject(record, appwire.Conflict("turn is already active"))
			return nil
		}
		if s.cfg.MaxTurns > 0 && snapshot.AcceptedTurns+reservedClientMutationTurns(snapshot) >= uint64(s.cfg.MaxTurns) {
			mutationstore.Reject(record, appwire.Conflict((&budgetExhaustionError{
				Budget: exhaustedBudgetTurns, Limit: s.cfg.MaxTurns, Resumable: true,
			}).Error()))
			return nil
		}
		reserveClientMutationTurnID(snapshot, record)
		if !params.RequireIdle {
			// The user is speaking again, so the wait a Stop started is over. Their
			// new turn runs first and the drain loop takes the parked messages after
			// it, which is the ordinary queue behaviour they were promised (wms7).
			// A user-initiated run releases the parked steer too: the opening turn
			// will drain the steering queue at its boundary, so the steer the Stop
			// parked is delivered into it (issue #174).
			releaseHoldsBehindStart(snapshot)
		}
		record.ExecutionState = "accepted"
		snapshot.BudgetReservations[record.ClientMutationID] = mutationstore.BudgetReservation{
			TurnID: record.StableTurnID,
			Slots:  1,
		}
		return nil
	}, func(snapshot *mutationstore.Snapshot, record *mutationstore.Record) error {
		return applyStartInput(s.ID(), snapshot, record, &params, &response)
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

// answersQuestion reports whether a start is a reply to the questions that are
// open: it names their revision, or a question form composed its text.
func answersQuestion(params appwire.TurnStartParams) bool {
	return params.ExpectedAskRevision != nil || slices.ContainsFunc(params.Input, func(item appwire.InputItem) bool {
		firstLine, _, _ := strings.Cut(item.Text, "\n")
		return item.Type == "text" && firstLine == sysmsg.AnswersMarker
	})
}

// hasPendingAnswerPrompt reports whether a pending question or awaited reply is
// still waiting for the human's answer. It is sampled before entering the
// mutation serializer, whose callbacks must never wait on s.mu.
func (s *Session) hasPendingAnswerPrompt() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.askPending) > 0 || s.awaitingAnswer || s.awaitingAnswerTurnID != ""
}

// startWaitsToRun reports whether an accepted turn/start has not recorded its
// message yet.
func startWaitsToRun(snapshot *mutationstore.Snapshot) bool {
	for _, pending := range snapshot.PendingExecutions {
		if pending.Method == mutationstore.MethodStart &&
			(pending.ExecutionState == "accepted" || pending.ExecutionState == "claimed") {
			return true
		}
	}
	return false
}

// activeIncorporatedQueueMutation finds the incorporated queue row that owns
// the active slot. Recovery resumes it ahead of any accepted answer waiting
// behind it, so the queued turn can settle and the answer can be claimed next.
func activeIncorporatedQueueMutation(snapshot *mutationstore.Snapshot) (string, appwire.PendingMutation, bool) {
	if snapshot.ActiveTurnID == "" {
		return "", appwire.PendingMutation{}, false
	}
	for id, pending := range snapshot.PendingExecutions {
		if pending.Method == mutationstore.MethodQueue &&
			pending.ExecutionState == "incorporated" &&
			pending.TurnID == snapshot.ActiveTurnID {
			return id, pending, true
		}
	}
	return "", appwire.PendingMutation{}, false
}

func isClaimableStartPending(pending appwire.PendingMutation) bool {
	return pending.Method == mutationstore.MethodStart &&
		(pending.ExecutionState == "accepted" || pending.ExecutionState == "incorporated")
}

// startParked reports whether a Stop's hold keeps a waiting start: a message or
// a person's steer it parked was accepted first, so the start waits behind it
// until the hold is released.
func startParked(snapshot *mutationstore.Snapshot, pending appwire.PendingMutation) bool {
	place, ordered := clientMutationStartSequence(pending.TurnID)
	if !ordered || pending.ExecutionState != "accepted" {
		return false
	}
	ahead := func(id string) bool {
		parked, ordered := clientMutationStartSequence(snapshot.Journal[id].StableTurnID)
		return ordered && parked < place
	}
	return snapshot.QueueHeld && slices.ContainsFunc(clientMutationQueueClientMutationIDs(snapshot.InputQueue), ahead) ||
		snapshot.SteeringHeld && slices.ContainsFunc(snapshot.SteeringOrder, func(id string) bool {
			return isSentSteering(snapshot.PendingExecutions[id].Method) && ahead(id)
		})
}

// claimableClientMutationStartIDs returns the mutation ids of the starts the
// claim path may claim, in the order the user spoke them: the inherited
// recovered turn first, then each follow-up in reserved turn sequence order.
//
// Turn ids are appwire.ClientMutationTurnID(sequence) ("turn_m<N>"), reserved
// monotonically from snapshot.NextTurnSequence, so the numeric suffix orders
// them exactly. That order is the order the user spoke: the lowest sequence is
// the oldest prompt. The sort is the whole point -- PendingExecutions is a map,
// and ranging it directly gives no order at all, so the serve loop could claim
// and run a follow-up before the turn the user spoke first. Both the claim path
// (which takes the head as the one start it claims) and the runnable predicate
// (which must name that same head) call this, so the two can never disagree.
//
// It names none while the queue head may run: that message was accepted before
// every waiting start (queueHeadClaimable), so it runs first. Nor does it while
// leftover steering accepted before the oldest start waits for its carrier. A
// start behind something a Stop parked waits with it (startParked).
func (s *Session) claimableClientMutationStartIDs(snapshot *mutationstore.Snapshot, steering steeringSample) []string {
	steering.noStartRunner = false // The question is what a runner would claim.
	if queueHeadClaimable(snapshot, steering) {
		return nil
	}
	startIDs := make([]string, 0, len(snapshot.PendingExecutions))
	for id, pending := range snapshot.PendingExecutions {
		if !isClaimableStartPending(pending) || startParked(snapshot, pending) {
			continue
		}
		startIDs = append(startIDs, id)
	}
	slices.SortFunc(startIDs, func(a, b string) int {
		aID := snapshot.PendingExecutions[a].TurnID
		bID := snapshot.PendingExecutions[b].TurnID
		// The inherited turn is the user's OLDER prompt -- it was already
		// accepted, and spoken, when the process died -- so it runs before
		// every follow-up admitted behind it, whatever the two ids look
		// like. It cannot be ordered by a reserved sequence: the id a
		// resume carries is a legacy "turn_11" spelling as often as it is
		// "turn_m<N>", and a legacy id has no sequence to compare, which
		// would sort it LAST and run the newest prompt first. Prioritising
		// it here is what makes recovery order independent of the id
		// spelling. The rest keep the sequence order below.
		// Prioritise the inherited turn ONLY when its id carries no reserved
		// sequence to compare -- the legacy "turn_11" spelling this exists for.
		// When it parses as turn_m<N> the sequence comparison below already
		// orders it: a genuinely inherited running turn was reserved before any
		// follow-up admitted behind it, so sequence order puts it first anyway.
		// Prioritising it unconditionally would reorder prompts after a crash:
		// once the recovered turn completes, the accept side may name a NEWER
		// follow-up in the freed slot (accept names the slot only when free), and
		// a process that dies before the claim re-names it restores that NEWER
		// turn as the inherited one -- which must not outrank the older follow-up
		// still pending accepted.
		if inherited := s.recoveredTurnID; inherited != "" {
			if _, inheritedParses := clientMutationStartSequence(inherited); !inheritedParses {
				aInherited := aID == inherited
				bInherited := bID == inherited
				if aInherited != bInherited {
					if aInherited {
						return -1
					}
					return 1
				}
			}
		}
		aSeq, aOK := clientMutationStartSequence(aID)
		bSeq, bOK := clientMutationStartSequence(bID)
		switch {
		case aOK && bOK:
			if order := cmp.Compare(aSeq, bSeq); order != 0 {
				return order
			}
		case aOK != bOK:
			// An id that does not parse -- a hand-written or legacy name --
			// has no sequence to order by, so it sorts last.
			if aOK {
				return -1
			}
			return 1
		}
		// Deterministic tie-break: equal sequences cannot happen (a
		// sequence is reserved once) and two unparsed ids have no order of
		// their own, so the mutation id decides rather than the map.
		return strings.Compare(a, b)
	})
	if len(startIDs) > 0 && steeringWaitsAheadOfStart(snapshot, steering, snapshot.PendingExecutions[startIDs[0]]) {
		return nil
	}
	return startIDs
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
				if pending.ExecutionState == "accepted" {
					record.ExecutionState = "claimed"
					pending.ExecutionState = "claimed"
					delete(snapshot.BudgetReservations, id)
					snapshot.AcceptedTurns++
					// No transcript item exists for this claim yet, so it must
					// report pending, not reflected. When ExecutionState was
					// already "incorporated" (a crash-recovery reclaim of a start
					// whose transcript append already landed), this branch is
					// skipped and the reflected state markClaimedUserTranscriptIncorporated
					// set earlier is left untouched.
					record.ProjectionState = mutationstore.AcceptedProjection(record.Method)
					pending.ProjectionState = mutationstore.AcceptedProjection(record.Method)
				}
				// The claim is the AUTHORITY on the slot, so it names this turn
				// UNCONDITIONALLY. The accept-side rule names a turn only when the
				// slot is free, because an accepted-but-unrun follow-up must not
				// steal the running turn's name; that rule alone is not enough.
				// After a running turn releases the slot, a later follow-up can be
				// accepted into the now-free slot before the serve loop claims the
				// OLDEST pending start, so the slot would name that follow-up. A
				// claim happens at a turn boundary and the sort above
				// deterministically selects the oldest pending start, so the turn
				// being named here is the one about to run -- never a concurrently
				// running turn -- and leaving the slot pointed at the follow-up
				// would aim a Stop at the wrong turn while the claimed turn ran
				// unfenced. A Stop fences the claimed turn.
				snapshot.ActiveTurnID = pending.TurnID
				snapshot.Journal[id] = record
				snapshot.PendingExecutions[id] = pending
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
		entry, record, ok := claimQueueHeadInput(snapshot, queueHeadClaimOptions{})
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

// clientMutationStartSequence parses the reserved turn sequence out of
// appwire.ClientMutationTurnID's "turn_m<N>" spelling, so accepted starts can
// be claimed in the order they were reserved. It reports false for any id that
// is not one of these, which callers order last rather than treat as sequence 0.
func clientMutationStartSequence(turnID string) (uint64, bool) {
	digits, ok := strings.CutPrefix(turnID, "turn_m")
	if !ok || digits == "" {
		return 0, false
	}
	sequence, err := strconv.ParseUint(digits, 10, 64)
	if err != nil {
		return 0, false
	}
	return sequence, true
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
	if err != nil && claimed.StableTurnID == s.recoveredTurnID &&
		!transcriptRefusedClaim(err) &&
		!s.recoveredTurnClaimReturned &&
		!s.clientMutationTranscriptHolds(claimed.ClientMutationID, claimed.StableTurnID) {
		if returnErr := s.returnUnrunStartClaim(claimed); returnErr != nil {
			err = errors.Join(err, fmt.Errorf("return claimed input: %w", returnErr))
		}
		s.recoveredTurnClaimReturned = true
	}
	return result, true, err
}

// sessionIsQuiesced is the agent's one answer to "has this session stopped
// doing anything", and it is the precondition every session-scoped control
// mutation gets to consult. Control mutations name no turn (appwire v3 dropped
// expectedTurnId from all of them), so an id the client happens to hold is
// never the question; whether there is work to act on is.
//
// It takes TWO facts because there is a window where each is false on its own
// and the session is nonetheless working:
//
//   - running: the session has entered SessionProcessing, or has work queued
//     that will resume it without the user (Session.WireState).
//   - claimedTurnID: a turn accepted by turn/start and claimed by the drain
//     loop, which has not completed. Between the claim and SessionProcessing
//     lies every turn's PRE-TURN WORK -- slash-command expansion runs an inline
//     shell span there, seconds wide -- and throughout it the DAEMON reports the
//     thread active while the SESSION still reports itself settled. Stop was
//     refused for the whole of that window, to users looking straight at a Stop
//     button (kata vewa).
//
// The daemon reports active there off its own `processing` flag, which it holds
// across the whole of an input rather than only the model round. An earlier
// version of this comment blamed a turn reservation; that was wrong, and
// measurably so -- 12 of 12 samples inside the window on a live stack showed
// processing=true with no reservation set. The disagreement is between two
// different objects' idea of "running", not between a reservation and a flag.
//
// The two facts are sampled separately, and must be: WireState reaches for locks
// the mutation-store serializer may never wait on, so it cannot be read from
// inside the serialized callback that reads the snapshot. This function is where
// that constraint is written down rather than left as an anonymous condition.
//
// The daemon's own answer (server/appwire_thread_projection.go's appStatus) is this same
// predicate projected onto what the daemon can see. They are deliberately the
// same shape: the status the wire publishes, the capabilities published beside
// it, and the precondition that decides whether Stop lands must not be able to
// disagree.
func sessionIsQuiesced(running bool, claimedTurnID string) bool {
	return !running && strings.TrimSpace(claimedTurnID) == ""
}

// activeTurnIsUnrunReservation reports whether the durable active turn names a
// mutation that was accepted but never claimed: the reserved slot an unnamed
// continuation runs beside. A claimed or incorporated mutation owns the slot as
// the turn that is running, even when recovery runs it under a fresh execution
// id, and its pending name is the one finalization must match.
func activeTurnIsUnrunReservation(snapshot *mutationstore.Snapshot) bool {
	return pendingTurnIsUnrunReservation(snapshot, snapshot.ActiveTurnID)
}

// pendingTurnIsUnrunReservation reports whether turnID names a mutation that
// was accepted but never claimed. Such a pending execution has not started, so
// a Stop must not retire it as the turn it cancelled.
func pendingTurnIsUnrunReservation(snapshot *mutationstore.Snapshot, turnID string) bool {
	if turnID == "" {
		return false
	}
	for _, pending := range snapshot.PendingExecutions {
		if pending.TurnID == turnID {
			return pending.ExecutionState == "accepted"
		}
	}
	return false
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
	// Half of sessionIsQuiesced, sampled HERE rather than inside the callback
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
		if snapshot.InterruptFence != nil {
			mutationstore.Reject(record, appwire.Conflict("turn interrupt is already pending"))
			return nil
		}
		if sessionIsQuiesced(sessionRunning, snapshot.ActiveTurnID) {
			mutationstore.Reject(record, appwire.TurnNotRunning())
			return nil
		}
		// The fence records the durable name of the mutation this interrupt is
		// actually cancelling, which is the name finalization and recovery match
		// against. A claimed or recovered mutation keeps its pending name even
		// when the execution runs under a fresh id (#5802), and a successor
		// claimed between the sample above and this reservation keeps its own
		// name rather than inheriting the stale execution's.
		//
		// The durable slot answers differently only while a continuation runs
		// beside an accepted-but-unrun start (processing, or idle at a
		// communicate boundary with its execution not yet completed): an unnamed
		// continuation owns no slot entry, so the start is a bystander the Stop
		// must not retire. Name the execution when the sample already saw it;
		// when admission has not registered one yet, name nothing. The empty
		// target matches no pending execution, which is right -- cancelling the
		// continuation ends the turn and the accepted input stays for its next
		// run.
		target := snapshot.ActiveTurnID
		if (sessionProcessing || execution.running) && activeTurnIsUnrunReservation(snapshot) {
			target = ""
			if execution.running && execution.turnID != "" &&
				!pendingTurnIsUnrunReservation(snapshot, execution.turnID) {
				target = execution.turnID
			}
		}

		record.StableTurnID = target
		record.ExecutionState = "interruptRequested"
		snapshot.InterruptFence = &mutationstore.InterruptFence{
			ClientMutationID: params.ClientMutationID,
			ExpectedTurnID:   target,
		}
		// Park the queue from the moment the Stop is ACCEPTED, not when the fence
		// finalizes. The claim this Stop cancels is returned to the queue by the
		// runner on its way out and the drain loop is right behind it, so holding
		// only at finalize leaves exactly the window the restart used (wms7).
		snapshot.QueueHeld = true
		// Park pending user steering at the same moment, mirroring QueueHeld
		// (issue #174). Without this gate the steering rail stays OPEN after a
		// Stop lands at a turn boundary: wakeForPendingSteering fires
		// unconditionally below, restarts the session, and delivers the steer to
		// the model anyway. The steer stays in PendingExecutions/SteeringOrder
		// -- it never moves storage, so its causal provenance is never at risk
		// (issue #146, Option C — park in place).
		//
		// Only when there is steering to park, though. A hold armed over an
		// empty rail catches nothing this Stop cancelled and everything the
		// user steers afterwards: that steer is Applied, then parked behind a
		// gate only turn/start, turn/queue, drainAsSteer or promote can clear,
		// so it never reaches the model and never becomes a steering item in
		// the transcript (issue #710). Nothing pending, nothing held.
		//
		// Assigned rather than set, so the hold is a total function of what is
		// actually parked and cannot drift from it. No reachable path accepts
		// a Stop with the hold already armed (a held session reads idle, and
		// an idle session's Stop is refused), so this never clears one today;
		// restore is where a hold persisted by the old unconditional write is
		// released.
		snapshot.SteeringHeld = snapshotHasPendingUserSteering(snapshot)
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
		return interruptResponseFromRecord(lookup.Record, appwire.MutationDispositionReplayed)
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
			return interruptResponseFromRecord(current, appwire.MutationDispositionApplied)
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
		return interruptResponseFromRecord(current, appwire.MutationDispositionApplied)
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
		returned, finalizeErr := finalizeClientMutationInterrupt(snapshot, s.ID(), recorded, claimedRecorded)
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
			return interruptResponseFromRecord(current, appwire.MutationDispositionApplied)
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
	return interruptResponseFromRecord(
		s.clientMutations.Committed().Journal[params.ClientMutationID],
		appwire.MutationDispositionApplied,
	)
}

func interruptResponseFromRecord(
	record mutationstore.Record,
	disposition appwire.MutationDisposition,
) (appwire.TurnInterruptResponse, error) {
	var response appwire.TurnInterruptResponse
	if err := mutationstore.ReplayResult(record, &response); err != nil {
		return response, err
	}
	response.Receipt.Disposition = disposition
	response.Receipt.ProjectionState = record.ProjectionState
	return response, nil
}

// finalizeClientMutationInterrupt settles the fence a Stop left: every user
// turn naming the cancelled turn is retired as interrupted, and pending client
// steering goes through reconcileClientSteering with stopping set: a steer the
// transcript holds (recorded, the caller's sample of the in-flight set) is
// finalized, and every other is parked, the way a queued message a Stop
// returns is (wms7) -- a steer the cancelled turn never recorded, whether a
// carrier claim it landed on before the carrier drained it or an append that
// failed under it, is still accepted in the store and waits for the user's
// next run. Steering entries are never retired here.
// It reports whether it put a claimed queue entry back on the queue. The caller
// owns the reflection that makes that message visible, because only the caller
// knows whether the queue may be woken: a Stop parks the queue, so the interrupt
// path reflects the returned message without waking it.
//
// It is a pure function of the snapshot: everything it needs from the session is
// sampled by the caller BEFORE the store serializer, and handed in. The
// serializer never waits on Session.mu, and the transcript scan that would take
// it is exactly such a wait.
func finalizeClientMutationInterrupt(
	snapshot *mutationstore.Snapshot,
	threadID string,
	recorded func(string) string,
	claimedRecorded map[string]bool,
) (returned bool, err error) {
	fence := snapshot.InterruptFence
	if fence == nil {
		return false, nil
	}
	record, ok := snapshot.Journal[fence.ClientMutationID]
	if !ok {
		return false, fmt.Errorf("interrupt fence %q has no journal record", fence.ClientMutationID)
	}
	reconcileClientSteering(snapshot, recorded, true)
	for id, pending := range snapshot.PendingExecutions {
		if pending.TurnID != fence.ExpectedTurnID {
			continue
		}
		if slices.Contains(snapshot.SteeringOrder, id) {
			continue
		}
		target, ok := snapshot.Journal[id]
		if !ok {
			return false, fmt.Errorf("interrupt target %q has no journal record", id)
		}
		// A queue entry claimed and never incorporated did not run: the Stop
		// cancelled a turn that recorded nothing. Retiring it as interrupted
		// would drop a durably accepted message (and its turn id would pin
		// ActiveTurnID), so it goes back to the queue the way
		// completeClientMutationTurnWithState returns a claimed queue turn a
		// cancellation ended. The queue is held by this Stop, so the returned
		// message waits rather than auto-running.
		//
		// "claimed" alone does not mean "never recorded": the user-input turn is
		// written to the transcript before its incorporation mark, so a mark that
		// failed leaves a claimed execution whose turn is already on disk.
		// Requeueing that one would append and run it twice. The transcript
		// itself decides -- not the store's mark, which is exactly what failed --
		// and a recorded claim falls through to the interrupted retirement below.
		// The fact is sampled by the caller, outside this serializer.
		if pending.Method == mutationstore.MethodQueue && pending.ExecutionState == "claimed" &&
			!claimedRecorded[id] {
			if returnErr := returnClaimedQueuedMutation(snapshot, id, pending, &target); returnErr != nil {
				return false, returnErr
			}
			target.ExecutionState = "accepted"
			snapshot.Journal[id] = target
			snapshot.QueueRevision++
			returned = true
			continue
		}
		target.OperationState = mutationstore.OperationTerminal
		target.ExecutionState = "interrupted"
		// reflected, not removed, and the choice is deliberate. An interrupt
		// ends the turn these inputs were accepted into; it does not un-accept
		// them, and the transcript keeps whatever they produced before the
		// cancel landed. removed means "this input is gone, drop your optimistic
		// copy and show nothing", which would be a lie about input the session
		// did act on. Both states retire the optimistic copy the same way in the
		// browser, so nothing observable pins this today -- the difference is
		// what the daemon is asserting, and it is asserting the input was
		// incorporated.
		target.ProjectionState = appwire.MutationProjectionReflected
		target.Payload = nil
		snapshot.Journal[id] = target
		delete(snapshot.PendingExecutions, id)
		delete(snapshot.BudgetReservations, id)
	}
	record.StableTurnID = fence.ExpectedTurnID
	response := appwire.TurnInterruptResponse{
		Receipt: mutationstore.Receipt(threadID, record, appwire.MutationDispositionApplied, mutationstore.AcceptedProjection(record.Method)),
	}
	result, err := json.Marshal(response)
	if err != nil {
		return returned, err
	}
	record.OperationState = mutationstore.OperationTerminal
	record.ExecutionState = "interrupted"
	// The durable record and the serialized receipt above must come from the
	// same helper. interruptResponseFromRecord overwrites the deserialized
	// receipt with this field on every replay, so a literal here would make
	// the receipt's own projection state dead and let the two drift silently.
	record.ProjectionState = mutationstore.AcceptedProjection(record.Method)
	record.Payload = nil
	record.Result = result
	snapshot.Journal[fence.ClientMutationID] = record
	snapshot.ActiveTurnID = ""
	snapshot.InterruptFence = nil
	return returned, nil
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
		returned, finalizeErr := finalizeClientMutationInterrupt(snapshot, s.ID(), recorded, claimedRecorded)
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
		record.ExecutionState = "accepted"
		pending.ExecutionState = "accepted"
		snapshot.Journal[clientMutationID] = record
		snapshot.PendingExecutions[clientMutationID] = pending
		if snapshot.AcceptedTurns > 0 {
			snapshot.AcceptedTurns--
		}
		snapshot.BudgetReservations[clientMutationID] = mutationstore.BudgetReservation{
			TurnID: pending.TurnID,
			Slots:  1,
		}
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
	s.mu.Lock()
	s.clientMutationStartWake = wake
	s.mu.Unlock()
	if wake != nil && s.hasRunnableClientMutationStart() {
		wake()
	}
}

// SetPendingUserInputWakeFunc installs the daemon's queued-input wake. Setting it
// after restore immediately wakes a queue the journal already owns, which is
// how a message that survived a crash gets run without waiting for the user to
// do something unrelated.
func (s *Session) SetPendingUserInputWakeFunc(wake func()) {
	s.mu.Lock()
	s.pendingUserInputWake = wake
	s.mu.Unlock()
	// A steer parked by a Stop (SteeringHeld) is not work to resume: waking for
	// it at attach would restart the session and deliver the steer the user
	// just stopped (issue #174, #146 Option C — park in place).
	if wake != nil && (s.queueDepth() > 0 || s.hasRunnableUserSteering()) {
		// Attach is an external wake: it unparks steering a failed attempt
		// left (Session.steeringParked).
		s.mu.Lock()
		s.steeringParked = false
		s.mu.Unlock()
		wake()
	}
}

func (s *Session) wakePendingUserInput() {
	s.mu.Lock()
	wake := s.pendingUserInputWake
	// Every sender of this wake is an event outside the failed attempt that
	// parked steering -- an accepted client mutation, a store write that
	// landed -- so the wake it sends is the one the parked steer waits for.
	s.steeringParked = false
	s.mu.Unlock()
	if wake != nil {
		wake()
		return
	}
	// No daemon is driving this session (a bare ProcessInput caller, or a
	// subagent). notify is the only wake such a session has, and it is what the
	// queue relied on before this path existed.
	s.notify()
}

func (s *Session) wakeClientMutationStart() {
	s.mu.Lock()
	wake := s.clientMutationStartWake
	s.mu.Unlock()
	if wake != nil {
		wake()
	}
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
			if !isClaimableStartPending(pending) || pending.TurnID == "" || startParked(snapshot, pending) {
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
// clears the failed-attempt park (Session.steeringParked), and a return to
// resident is not an event outside the failed attempt. Clearing it here would
// make every idle-interval refusal the next wake sender and retry a failing
// steer once per interval -- the paced retry the queue path declines. A steer
// parked by a Stop is the durable SteeringHeld flag instead, which the
// hasPendingUserInputToRun gate and steeringCarrierRailOpen already honour.
func (s *Session) wakeRunnableInputAfterResidency() {
	// A pending start is admitted through the same lease, and its own wake
	// (sent once at acceptance) has already been consumed by the refused
	// probe. The fence-clear wake is the same re-probe the Stop path uses: it
	// fires only when a start is claimable right now.
	s.wakeRunnableClientMutationStartAfterFence()
	if !s.hasPendingUserInputToRun() {
		return
	}
	s.mu.Lock()
	wake := s.pendingUserInputWake
	s.mu.Unlock()
	if wake != nil {
		wake()
		return
	}
	// No daemon drives this session (a bare caller, or a subagent): notify is
	// the only wake it has.
	s.notify()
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
	if len(snapshot.InputQueue) == 0 || snapshot.InterruptFence != nil || snapshot.QueueHeld {
		return "", false
	}
	record := snapshot.Journal[snapshot.InputQueue[0].ClientMutationID]
	if record.Method != mutationstore.MethodQueue ||
		record.StableTurnID == "" ||
		snapshot.ActiveTurnID != record.StableTurnID {
		return "", false
	}
	return record.StableTurnID, true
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

// humanNoteValue normalizes a requested human note and reports whether it
// differs from the committed value.
func humanNoteValue(snapshot *mutationstore.Snapshot, note string) (stored string, changed bool) {
	current := ""
	if snapshot.HumanNote != nil {
		current = *snapshot.HumanNote
	}
	stored = normalizeWhiteboard(note)
	return stored, stored != current
}

// applyHumanNoteCommit stores the canonical note and returns the projection its
// receipt reports. A changed note arms pending steering for the next turn
// boundary and reports pending, which is what clients render as a queued edit.
func applyHumanNoteCommit(snapshot *mutationstore.Snapshot, record *mutationstore.Record, stored string, changed bool) appwire.MutationProjectionState {
	projection := appwire.MutationProjectionRemoved
	if changed {
		reserveClientMutationTurnID(snapshot, record)
		record.SteeringKind = events.SteeringKindHumanNote
		// The note's lines indent under the prefix as the notes block
		// indents them; clients that show the note strip that indent.
		var text string
		if stored == "" {
			text = humanNoteSteerPrefix + " (whiteboard cleared)"
		} else {
			text = formatNotesField(humanNoteSteerPrefix, stored)
		}
		addPendingSteering(snapshot, record, []appwire.InputItem{{Type: "text", Text: text}})
		projection = mutationstore.AcceptedProjection(record.Method)
	}
	snapshot.HumanNote = &stored
	return projection
}

// HeadlessClientMutationConfig configures a headless client-mutation store.
type HeadlessClientMutationConfig struct {
	// UpdateMeta persists URL removals into session metadata before the removal
	// receipt is marked reflected. Human notes live directly in the canonical
	// client-mutation journal and do not touch session metadata. Nil skips the
	// metadata projection.
	UpdateMeta func(mutate func(*schema.SessionMeta)) error
}

// HeadlessClientMutationStore runs the notes and urls client mutations for an
// owner with no native Session (an ACP worker), over the same durable journal
// and strict snapshot validation the native daemon uses. It is safe for
// concurrent callers.
type HeadlessClientMutationStore struct {
	mu    sync.Mutex
	store *mutationstore.Store
	cfg   HeadlessClientMutationConfig
}

// NewHeadlessClientMutationStore loads the session's existing snapshot, or
// starts an empty one, and prepares the headless wrapper around it.
func NewHeadlessClientMutationStore(stateDir, sessionID string, cfg HeadlessClientMutationConfig) (*HeadlessClientMutationStore, error) {
	if err := schema.ValidateSessionID(sessionID); err != nil {
		return nil, err
	}
	store, err := newClientMutationStore(stateDir, sessionID)
	if err != nil {
		return nil, err
	}
	return &HeadlessClientMutationStore{store: store, cfg: cfg}, nil
}

// SetHumanNote atomically commits a human-note whiteboard mutation the way the
// native daemon does: canonical normalization, a journaled retry-safe payload,
// and a reflected receipt in the same commit. The client-mutation journal is
// the canonical authority for the human note.
func (s *HeadlessClientMutationStore) SetHumanNote(clientMutationID, note string) (appwire.NotesHumanSetResponse, error) {
	clientMutationID = strings.TrimSpace(clientMutationID)
	if clientMutationID == "" {
		return appwire.NotesHumanSetResponse{}, appwire.InvalidParams("clientMutationId is required")
	}
	request, err := mutationstore.NewRequest(mutationstore.MethodNotesHumanSet, clientMutationID, struct{ Note string }{Note: note})
	if err != nil {
		return appwire.NotesHumanSetResponse{}, NormalizeClientMutationError(clientMutationID, err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	lookup, err := s.store.ExecuteAtomic(request, nil, func(snapshot *mutationstore.Snapshot, record *mutationstore.Record) error {
		stored, changed := humanNoteValue(snapshot, note)
		if changed && snapshot.InterruptFence != nil {
			mutationstore.Reject(record, appwire.Conflict("turn interrupt is pending"))
			return nil
		}
		projection := applyHumanNoteCommit(snapshot, record, stored, changed)
		response := appwire.NotesHumanSetResponse{Note: stored, Receipt: mutationstore.Receipt(s.store.SessionID(), *record, appwire.MutationDispositionApplied, projection)}
		result, err := json.Marshal(response)
		if err != nil {
			return err
		}
		mutationstore.ApplyRecord(record, result, projection)
		return nil
	})
	if err != nil {
		return appwire.NotesHumanSetResponse{}, NormalizeClientMutationError(clientMutationID, err)
	}
	return replayNotesHumanSetResponse(s.store.SessionID(), clientMutationID, lookup)
}

// RemoveSessionURL commits the removal of one URL entry. It reserves an
// in-flight journal entry after verifying the id exists in fresh metadata,
// applies the metadata removal before marking the receipt reflected, and
// leaves the reservation in flight until retried if either persistence step
// fails. A retry of that reservation accepts an already-absent entry, while a
// fresh request for an unknown id fails without journaling.
func (s *HeadlessClientMutationStore) RemoveSessionURL(clientMutationID, id string) (bool, error) {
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
		return false, NormalizeClientMutationError(clientMutationID, err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// The id is caller-supplied and this message is printed by terminals, so
	// quote it: %q escapes any control sequence. A fresh mutation whose id is
	// absent is refused BEFORE the journal write; a replayed mutation never
	// reaches here (reservePrepared answers a settled record first), which is
	// what keeps a retry of a successful removal a replay rather than an
	// unknown-id error.
	unknown := appwire.InvalidParams(fmt.Sprintf("no URL entry with id %q", id))
	lookup, err := s.store.ReservePrepared(request, func(_ *mutationstore.Snapshot, _ *mutationstore.Record) error {
		urls, verifiable, err := s.sessionURLs()
		if err != nil {
			return err
		}
		// A nil metadata seam cannot say the id is absent, so it cannot refuse
		// the removal either; the journaled removal stands on its own.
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
		return false, NormalizeClientMutationError(clientMutationID, err)
	}
	switch {
	case lookup.Record.OperationState == mutationstore.OperationRejected:
		return false, mutationstore.RejectionError(lookup.Record)
	case lookup.Disposition == mutationstore.DispositionReplayed:
		var recorded appwire.UrlsRemoveResponse
		if err := mutationstore.ReplayResult(lookup.Record, &recorded); err != nil {
			return false, NormalizeClientMutationError(clientMutationID, err)
		}
		return true, nil
	}
	if lookup.Lease == nil {
		return false, appwire.InternalError("notes mutation owner is missing")
	}
	if s.cfg.UpdateMeta != nil {
		// Apply the metadata removal BEFORE marking the receipt reflected so
		// mutation/status never sees a reflected receipt for a removal that
		// has not yet landed. Computing against fresh metadata under UpdateMeta
		// preserves any concurrent URL additions.
		missing := false
		err := s.cfg.UpdateMeta(func(meta *schema.SessionMeta) {
			if !ApplySessionURLRemove(&meta.SessionURLs, id) {
				missing = true
			}
		})
		if err != nil {
			lookup.Lease.Release()
			return false, NormalizeClientMutationError(clientMutationID, err)
		}
		if missing && lookup.Record.AttemptGeneration == 1 {
			if err := s.store.Update(lookup.Lease, func(_ *mutationstore.Snapshot, record *mutationstore.Record) error {
				mutationstore.Reject(record, unknown)
				return nil
			}); err != nil {
				return false, NormalizeClientMutationError(clientMutationID, err)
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
		return false, NormalizeClientMutationError(clientMutationID, err)
	}
	return true, nil
}

// sessionURLs reports the URL list held by session metadata as of now. The
// mutate step changes nothing, so UpdateMeta performs no write; verifiable is
// false when no metadata seam is configured and the list is unknowable.
func (s *HeadlessClientMutationStore) sessionURLs() (urls []schema.SessionURL, verifiable bool, err error) {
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
