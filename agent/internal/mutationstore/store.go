package mutationstore

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/spf13/afero"

	"primeradiant.com/evener/appwire"
)

var (
	// ErrMismatch reports a reused client mutation ID with a different method
	// or payload.
	ErrMismatch = errors.New("client mutation ID reused with a different method or payload")
	errOwner    = errors.New("client mutation owner is no longer active")
	// ErrUnsaved marks a generation the store holds in memory only: it is in
	// force, and SaveUnsaved or any later write puts it on disk.
	ErrUnsaved = errors.New("client mutations not saved")
)

// Faults are the store's durable-write seams. Tests use them to inject a
// refused reservation or effect write and observe what stays committed.
type Faults struct {
	AfterReservation           func() error
	BeforeEffectSnapshotRename func() error
	AfterEffectSnapshotRename  func() error
}

// Prepare atomically claims stable IDs, sequence numbers, and reserved
// resources for an unseen mutation. The store invokes it only while holding
// its serializer and before the mutation's first snapshot write.
type Prepare func(*Snapshot, *Record) error

// Effect applies a mutation's committed state change to a cloned successor
// snapshot. The store invokes it while holding its serializer.
type Effect func(*Snapshot, *Record) error

type owner struct {
	token             uint64
	attemptGeneration uint64
	done              chan struct{}
}

// Store owns one session's durable client-mutation journal. Its serializer
// holds one read-modify-write at a time across the durable write, while the
// committed generation is published under a separate reader lock that is never
// held across I/O.
type Store struct {
	// fs, stateDir and sessionID name the durable file this store owns.
	fs        afero.Fs
	stateDir  string
	sessionID string
	// Faults injects durable-write failures for tests.
	Faults Faults

	// mu is the store serializer: one read-modify-write at a time, held across
	// the durable write so a second mutation cannot interleave between
	// validation and commit.
	mu sync.Mutex
	// stateMu guards the committed generation alone and is never held across a
	// durable write. It exists so Snapshot, a pure read of the last committed
	// generation, does not queue behind another mutation's fsync -- the daemon
	// projects that snapshot into thread/read while it holds the AppWire
	// projection gate, where a stall blocks the whole session event bridge.
	stateMu sync.RWMutex
	state   Snapshot
	// unsaved is whether the disk refused state. Committing a saved generation
	// clears it.
	unsaved                     bool
	owners                      map[string]owner
	interruptCallbacksCompleted map[string]struct{}
	nextOwnerToken              uint64
	// dirNamed is set once a sync covered the name of the directory the
	// snapshots are in, which the session may be the first to use.
	dirNamed bool
}

// Lease is one attempt's exclusive ownership of an in-flight mutation record.
type Lease struct {
	store             *Store
	clientMutationID  string
	token             uint64
	attemptGeneration uint64
}

// Release relinquishes the attempt. It is a no-op for a lease whose attempt
// already ended.
func (l *Lease) Release() {
	if l == nil || l.store == nil {
		return
	}
	l.store.release(l)
}

// Lookup is the store's answer to reserving or replaying a mutation.
type Lookup struct {
	Disposition            Disposition
	Record                 Record
	Lease                  *Lease
	OwnerDone              <-chan struct{}
	OwnerAttemptGeneration uint64
}

// New loads the session's existing snapshot, or starts an empty one.
func New(fs afero.Fs, stateDir, sessionID string, faults Faults) (*Store, error) {
	state, err := Load(fs, stateDir, sessionID)
	if err != nil {
		return nil, err
	}
	return &Store{
		fs:                          fs,
		stateDir:                    stateDir,
		sessionID:                   sessionID,
		Faults:                      faults,
		state:                       state,
		owners:                      make(map[string]owner),
		interruptCallbacksCompleted: make(map[string]struct{}),
	}, nil
}

// SessionID reports the session whose snapshot this store owns.
func (s *Store) SessionID() string {
	return s.sessionID
}

// Reserve reserves or joins an unseen mutation's attempt.
func (s *Store) Reserve(request Request) (Lookup, error) {
	return s.ReservePrepared(request, nil)
}

// ExecuteAtomic is the serialized transition primitive. It deliberately keeps
// the store serializer from journal lookup through precondition validation,
// reservation persistence, effect persistence, and publication. Queue and
// steering mutations must not use ReservePrepared followed by Update: that
// split is appropriate for long-running execution ownership, but would let a
// different queue mutation invalidate an index, entry ID, turn, revision, or
// budget between validation and effect.
func (s *Store) ExecuteAtomic(
	request Request,
	prepare Prepare,
	effect Effect,
) (Lookup, error) {
	if err := validateClientMutationRequest(request); err != nil {
		return Lookup{}, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	current, exists := s.state.Journal[request.ClientMutationID]
	if exists {
		if !current.answers(request) {
			return Lookup{}, ErrMismatch
		}
		switch current.OperationState {
		case OperationApplied, OperationRejected, OperationTerminal:
			return Lookup{
				Disposition: DispositionReplayed,
				Record:      CloneRecord(current),
			}, nil
		case OperationInFlight:
			// An in-flight record with no serializer holder is a crash-recovery
			// takeover. Stable IDs and reservations already live in the snapshot;
			// prepare must not run again.
		default:
			return Lookup{}, fmt.Errorf("client mutation %q has invalid operation state %q", request.ClientMutationID, current.OperationState)
		}
	}

	next := CloneSnapshot(s.state)
	if !exists {
		current = Record{
			Actor:            request.Actor,
			ClientMutationID: request.ClientMutationID,
			Method:           request.Method,
			Payload:          append(json.RawMessage(nil), request.Payload...),
			PayloadHash:      request.PayloadHash,
			Preconditions:    ClonePreconditions(request.Preconditions),
			OperationState:   OperationInFlight,
			ExecutionState:   "pending",
			ProjectionState:  appwire.MutationProjectionPending,
		}
		if prepare != nil {
			if err := prepare(&next, &current); err != nil {
				return Lookup{}, err
			}
		}
		current.AttemptGeneration++
		next.Journal[request.ClientMutationID] = current
		next = CloneSnapshot(next)
		compactSettledClientMutationJournal(&next)
		current = next.Journal[request.ClientMutationID]
	} else {
		if current.reservationReleased {
			retakeQueueReservation(&next, &current)
		}
		current.AttemptGeneration++
		next.Journal[request.ClientMutationID] = current
	}
	next.ConversationRevision = s.state.ConversationRevision + 1
	if _, err := s.save(next, writeReservation); err != nil {
		return Lookup{}, err
	}
	s.commitStateLocked(next)
	if current.OperationState != OperationInFlight {
		return Lookup{
			Disposition: DispositionReserved,
			Record:      CloneRecord(current),
		}, nil
	}
	if s.Faults.AfterReservation != nil {
		if err := s.Faults.AfterReservation(); err != nil {
			return Lookup{}, err
		}
	}

	committed := false
	defer func() {
		if !committed {
			s.settleAbandonedReservationsLocked()
		}
	}()
	next = CloneSnapshot(s.state)
	current = next.Journal[request.ClientMutationID]
	if effect != nil {
		if err := effect(&next, &current); err != nil {
			return Lookup{}, err
		}
	}
	next.Journal[request.ClientMutationID] = current
	next = CloneSnapshot(next)
	compactSettledClientMutationJournal(&next)
	if err := validateClientMutationSnapshot(next, s.sessionID); err != nil {
		return Lookup{}, err
	}
	next.ConversationRevision = s.state.ConversationRevision + 1
	renamed, err := s.save(next, writeEffect)
	// The reservation on disk is enough for a restart to carry a cancellation
	// out, so it stands although the disk refused its effect.
	stands := !renamed && current.Method == MethodCancel
	if renamed || stands {
		s.commitStateLocked(next)
		s.unsaved = stands
		committed = true
	}
	if err != nil && !stands {
		return Lookup{}, err
	}
	if !committed {
		return Lookup{}, errors.New("client mutation snapshot was not committed")
	}
	return Lookup{
		Disposition: DispositionReserved,
		Record:      CloneRecord(current),
	}, nil
}

// settleAbandonedReservationsLocked decides, as a restart would, a command that
// ended without its effect. Its sender may never retry it, and neither the
// messages it holds nor an idle daemon must wait for that. A command without an
// owner runs under s.mu from its reservation to its effect, so an in-flight one
// is abandoned.
func (s *Store) settleAbandonedReservationsLocked() {
	next := CloneSnapshot(s.state)
	if err := settleDeadReservations(&next, s.sessionID, s.owners); err == nil {
		s.commitStateLocked(next)
	}
}

// OwesSave reports whether the disk still has to take a generation.
func (s *Store) OwesSave() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.unsaved
}

// ReservePrepared reserves a mutation and, for an in-flight attempt that runs
// beyond this call, returns a Lease the caller must release.
func (s *Store) ReservePrepared(
	request Request,
	prepare Prepare,
) (Lookup, error) {
	if err := validateClientMutationRequest(request); err != nil {
		return Lookup{}, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	current, exists := s.state.Journal[request.ClientMutationID]
	if exists {
		if !current.answers(request) {
			return Lookup{}, ErrMismatch
		}
		switch current.OperationState {
		case OperationApplied, OperationRejected, OperationTerminal:
			return Lookup{
				Disposition: DispositionReplayed,
				Record:      CloneRecord(current),
			}, nil
		case OperationInFlight:
			if owner, ok := s.owners[request.ClientMutationID]; ok &&
				owner.attemptGeneration == current.AttemptGeneration {
				return Lookup{
					Disposition:            DispositionJoined,
					Record:                 CloneRecord(current),
					OwnerDone:              owner.done,
					OwnerAttemptGeneration: owner.attemptGeneration,
				}, nil
			}
		default:
			return Lookup{}, fmt.Errorf("client mutation %q has invalid operation state %q", request.ClientMutationID, current.OperationState)
		}
	}

	next := CloneSnapshot(s.state)
	record := current
	if !exists {
		record = Record{
			ClientMutationID: request.ClientMutationID,
			Method:           request.Method,
			Payload:          append(json.RawMessage(nil), request.Payload...),
			PayloadHash:      request.PayloadHash,
			Preconditions:    ClonePreconditions(request.Preconditions),
			OperationState:   OperationInFlight,
			ExecutionState:   "pending",
			ProjectionState:  appwire.MutationProjectionPending,
		}
		if prepare != nil {
			if err := prepare(&next, &record); err != nil {
				return Lookup{}, err
			}
		}
	}
	record.reservationReleased = false
	record.AttemptGeneration++
	next.Journal[request.ClientMutationID] = record
	next = CloneSnapshot(next)
	compactSettledClientMutationJournal(&next)
	record = next.Journal[request.ClientMutationID]
	next.ConversationRevision = s.state.ConversationRevision + 1
	if _, err := s.save(next, writeReservation); err != nil {
		return Lookup{}, err
	}
	s.commitStateLocked(next)

	if record.OperationState != OperationInFlight {
		return Lookup{
			Disposition: DispositionReserved,
			Record:      CloneRecord(record),
		}, nil
	}

	s.nextOwnerToken++
	own := owner{
		token:             s.nextOwnerToken,
		attemptGeneration: record.AttemptGeneration,
		done:              make(chan struct{}),
	}
	s.owners[request.ClientMutationID] = own
	lease := &Lease{
		store:             s,
		clientMutationID:  request.ClientMutationID,
		token:             own.token,
		attemptGeneration: own.attemptGeneration,
	}
	if s.Faults.AfterReservation != nil {
		if err := s.Faults.AfterReservation(); err != nil {
			s.releaseOwnerLocked(lease)
			return Lookup{}, err
		}
	}
	return Lookup{
		Disposition: DispositionReserved,
		Record:      CloneRecord(record),
		Lease:       lease,
	}, nil
}

// Update commits the effect of an owned in-flight mutation and releases its
// lease.
func (s *Store) Update(lease *Lease, mutate func(*Snapshot, *Record) error) error {
	if lease == nil || lease.store != s {
		return errOwner
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	own, ok := s.owners[lease.clientMutationID]
	if !ok || own.token != lease.token || own.attemptGeneration != lease.attemptGeneration {
		return errOwner
	}
	defer s.releaseOwnerLocked(lease)

	next := CloneSnapshot(s.state)
	record, ok := next.Journal[lease.clientMutationID]
	if !ok || record.AttemptGeneration != lease.attemptGeneration ||
		record.OperationState != OperationInFlight {
		return errOwner
	}
	if mutate != nil {
		if err := mutate(&next, &record); err != nil {
			return err
		}
	}
	next.Journal[lease.clientMutationID] = record
	next = CloneSnapshot(next)
	compactSettledClientMutationJournal(&next)
	if err := validateClientMutationSnapshot(next, s.sessionID); err != nil {
		return err
	}

	next.ConversationRevision = s.state.ConversationRevision + 1
	renamed, err := s.save(next, writeEffect)
	if renamed {
		s.commitStateLocked(next)
	}
	if err != nil {
		return err
	}
	if !renamed {
		return errors.New("client mutation snapshot was not committed")
	}
	return nil
}

// InterruptCallbackCompleted reports whether the store recorded that an
// interrupt owner already ran its cancellation callback.
func (s *Store) InterruptCallbackCompleted(clientMutationID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.interruptCallbacksCompleted[clientMutationID]
	return ok
}

// MarkInterruptCallbackCompleted records that the lease holder's cancellation
// callback returned. terminal reports that the record is already settled, in
// which case it returns that terminal record.
func (s *Store) MarkInterruptCallbackCompleted(
	lease *Lease,
) (Record, bool, error) {
	if lease == nil || lease.store != s {
		return Record{}, false, errOwner
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	own, ok := s.owners[lease.clientMutationID]
	if !ok || own.token != lease.token || own.attemptGeneration != lease.attemptGeneration {
		return Record{}, false, errOwner
	}
	record, ok := s.state.Journal[lease.clientMutationID]
	if !ok || record.AttemptGeneration != lease.attemptGeneration {
		return Record{}, false, errOwner
	}
	if record.OperationState == OperationTerminal {
		return CloneRecord(record), true, nil
	}
	if record.OperationState != OperationInFlight {
		return Record{}, false, errOwner
	}
	s.interruptCallbacksCompleted[lease.clientMutationID] = struct{}{}
	return CloneRecord(record), false, nil
}

// ClearInterruptCallbackCompleted drops the process-local callback marker for
// one interrupt.
func (s *Store) ClearInterruptCallbackCompleted(clientMutationID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.interruptCallbacksCompleted, clientMutationID)
}

// commitStateLocked publishes a generation that is already durable. The caller
// holds mu for the whole read-modify-write; this narrows the window a reader
// can contend on to the assignment itself.
func (s *Store) commitStateLocked(next Snapshot) {
	s.stateMu.Lock()
	s.state = next
	s.stateMu.Unlock()
	s.unsaved = false
}

// RaiseTurnSequence makes the store's next reserved turn id exceed
// turn_m<floor>: a transcript can name turns this store never reserved (a
// fork's copied prefix). The raise is in memory; the next mutation persists
// it, and a restart that finds none recomputes the floor from the transcript.
func (s *Store) RaiseTurnSequence(floor uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	s.state.NextTurnSequence = max(s.state.NextTurnSequence, floor)
}

// Snapshot returns the last committed generation. It takes only stateMu, so it
// answers while another mutation is still writing its own generation to disk --
// the answer is the same either way, since an uncommitted generation is not
// state yet.
func (s *Store) Snapshot() Snapshot {
	s.stateMu.RLock()
	defer s.stateMu.RUnlock()
	return CloneSnapshot(s.state)
}

// Committed returns the last committed generation without cloning it, so its
// cost does not grow with the journal. A published generation is immutable
// (see Read), so a caller may inspect it after the lock is released and while
// it takes other locks, but must copy whatever it changes or hands on.
func (s *Store) Committed() Snapshot {
	s.stateMu.RLock()
	defer s.stateMu.RUnlock()
	return s.state
}

// Read runs read over the committed generation without cloning it. The answer
// must be a question about the generation and nothing else: read is called
// under stateMu.RLock, so it may not take another lock or retain a reference it
// wrote through.
//
// A published generation is immutable -- Mutate builds its successor on a
// clone and commitStateLocked replaces the whole snapshot -- so a reader that
// only inspects fields sees exactly what Snapshot would have handed it, at
// no allocation.
func (s *Store) Read(read func(*Snapshot)) {
	s.stateMu.RLock()
	defer s.stateMu.RUnlock()
	read(&s.state)
}

// Mutate runs mutate over a cloned successor and commits it durably.
func (s *Store) Mutate(mutate func(*Snapshot) error) error {
	return s.mutateState(mutate, false)
}

// MutateSettled is Mutate for a fact no refused save can undo, such as the end
// of a turn that ran: the generation commits either way, and a refused save is
// reported as ErrUnsaved.
func (s *Store) MutateSettled(mutate func(*Snapshot) error) error {
	return s.mutateState(mutate, true)
}

// SaveUnsaved saves the generation a refused save left in memory, if any.
func (s *Store) SaveUnsaved() error {
	if !s.OwesSave() {
		return nil
	}
	return s.Mutate(func(*Snapshot) error { return nil })
}

func (s *Store) mutateState(mutate func(*Snapshot) error, settled bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := CloneSnapshot(s.state)
	if err := mutate(&next); err != nil {
		return err
	}
	next = CloneSnapshot(next)
	compactSettledClientMutationJournal(&next)
	if err := validateClientMutationSnapshot(next, s.sessionID); err != nil {
		return err
	}
	next.ConversationRevision = s.state.ConversationRevision + 1
	renamed, err := s.save(next, writeEffect)
	if renamed || settled {
		s.commitStateLocked(next)
		s.unsaved = !renamed
	}
	if settled && !renamed {
		return fmt.Errorf("%w: %w", ErrUnsaved, err)
	}
	if err != nil {
		return err
	}
	if !renamed {
		return errors.New("client mutation snapshot was not committed")
	}
	return nil
}

func (s *Store) release(lease *Lease) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.releaseOwnerLocked(lease)
}

func (s *Store) releaseOwnerLocked(lease *Lease) {
	own, ok := s.owners[lease.clientMutationID]
	if !ok || own.token != lease.token || own.attemptGeneration != lease.attemptGeneration {
		return
	}
	delete(s.owners, lease.clientMutationID)
	close(own.done)
}

// CheckRetirementReady rereads this store's committed snapshot from its primary
// file with the production strict parser under the store serializer, so a
// concurrent mutation cannot interleave and a corrupt primary is surfaced
// rather than silently replaced by the in-memory generation. It never writes,
// repairs or closes the store.
func (s *Store) CheckRetirementReady() error {
	if s == nil || s.stateDir == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := Load(s.fs, s.stateDir, s.sessionID); err != nil {
		return err
	}
	return nil
}

// RetirementInputPending reports read-only eligibility evidence, not historical
// payloads or input bytes. Like QueueHeld, this reads the committed generation
// under stateMu, never the serializer that may be holding an in-progress
// filesystem write.
func (s *Store) RetirementInputPending() bool {
	s.stateMu.RLock()
	defer s.stateMu.RUnlock()
	state := &s.state
	if state.ActiveTurnID != "" || len(state.InputQueue) != 0 || len(state.PendingExecutions) != 0 || state.InterruptFence != nil || len(state.SteeringOrder) != 0 {
		return true
	}
	// A dead process's request runs only if its client retries it, so neither it
	// nor the turn it reserved owes this daemon anything.
	for id := range state.BudgetReservations {
		if !state.Journal[id].reservationReleased {
			return true
		}
	}
	for _, record := range state.Journal {
		if record.reservationReleased {
			continue
		}
		if record.OperationState == OperationInFlight || record.ExecutionState == "accepted" || record.ExecutionState == "claimed" {
			return true
		}
	}
	return false
}

// SerializerFreeForTest reports whether the store serializer is currently free
// and releases it immediately. Tests use it to observe whether a callback runs
// outside (or inside) the serialized section; production never calls it.
func (s *Store) SerializerFreeForTest() bool {
	if !s.mu.TryLock() {
		return false
	}
	s.mu.Unlock()
	return true
}

// ConversationInputIDs returns caller-owned IDs from one committed record
// without cloning the rest of the journal.
func (s *Store) ConversationInputIDs(mutationID string) []string {
	s.stateMu.RLock()
	defer s.stateMu.RUnlock()
	return slices.Clone(s.state.Journal[mutationID].ConversationInputIDs)
}

// CommandPreparations returns a caller-owned copy of the selected command
// preparation rows stored for one mutation.
func (s *Store) CommandPreparations(clientMutationID string) []CommandPreparation {
	var preparations []CommandPreparation
	s.Read(func(snapshot *Snapshot) {
		preparations = slices.Clone(snapshot.Journal[clientMutationID].CommandPreparations)
	})
	return preparations
}

// SaveCommandPreparation records or advances one selected command's durable
// preparation row. Preparation evidence is keyed by command name: a running
// row cannot be recorded again and completed evidence cannot change.
func (s *Store) SaveCommandPreparation(clientMutationID string, prepared CommandPreparation) error {
	return s.Mutate(func(snapshot *Snapshot) error {
		record, ok := snapshot.Journal[clientMutationID]
		if !ok {
			return fmt.Errorf("selected command input %q has no durable owner", clientMutationID)
		}
		index := slices.IndexFunc(record.CommandPreparations, func(row CommandPreparation) bool { return row.Name == prepared.Name })
		if index < 0 {
			record.CommandPreparations = append(record.CommandPreparations, prepared)
		} else {
			if prepared.State == "in_progress" || record.CommandPreparations[index].State == "completed" {
				return fmt.Errorf("selected command %q already has preparation evidence", prepared.Name)
			}
			record.CommandPreparations[index] = prepared
		}
		snapshot.Journal[clientMutationID] = record
		return nil
	})
}
