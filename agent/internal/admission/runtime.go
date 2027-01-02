package admission

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/conversation"
	"primeradiant.com/evener/agent/internal/locktrace"
	"primeradiant.com/evener/agent/internal/model/replay"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

// Deps holds concrete sinks for Runtime. None depend on Session.mu.
type Deps struct {
	Emit           func(events.EventData)
	NotifyFallback func()
}

// InputQueueUpdate is the snapshot-in payload handed to Host when reflecting
// the durable input queue into Session's mutex-guarded Inbox.
type InputQueueUpdate struct {
	Queue       []Input[InputImage]
	Revision    uint64
	MutationIDs []string
}

// SteeringSample captures the Session-local steering facts needed inside a
// mutationstore callback without taking Session.mu under the store serializer.
type SteeringSample struct {
	InFlight      map[string]string
	Parked        bool
	NoStartRunner bool
}

// Host supplies narrow, self-locking Session operations to Runtime.
//
// Zero Lock, Unlock, LockMetaSave, UnlockMetaSave, or *Locked methods exist on
// this interface. Every method acquires and releases Session.mu internally (or
// takes no Session lock at all).
//
// Lock-order contract:
//   - ReflectInputQueue, ReflectClientSteering, and PopSteering may be called
//     under Runtime.queueEventsMu.
//   - DaemonSteeringSnapshot may be called under Runtime.queuePersistMu.
//   - RecordedSteeringAwaitingMark, MarkSteeringLanded, and UnparkSteering are
//     called outside all Runtime mutexes.
type Host interface {
	ReflectInputQueue(update InputQueueUpdate) events.QueueChangedData
	ReflectClientSteering(client []Steering[InputImage])
	PopSteering(holds Holds) (Steering[InputImage], bool)
	DaemonSteeringSnapshot() (stateDir, sessionID string, steering []Steering[InputImage])
	RecordedSteeringAwaitingMark() (ids []string, states map[string]string)
	MarkSteeringLanded(ids []string)
	UnparkSteering()
}

// Runtime owns a session's queue-event publication serializer, daemon-steering
// persistence serializer, restore-time client-mutation transcript indices,
// per-process recovered-turn facts, and lock-free lifecycle wake hooks.
// The zero value is ready to use.
//
// Lock order:
//   - queueEventsMu > queuePersistMu > Session.mu
//   - queuePersistMu > Session.mu
//   - mutationstore serializers are never acquired while Session.mu is held,
//     and never call back into Host methods that acquire Session.mu.
type Runtime struct {
	deps Deps

	queueEventsMu          locktrace.Mutex
	publishedQueueRevision uint64 // guarded by queueEventsMu

	queuePersistMu locktrace.Mutex

	// Restore-time transcript identity indices (written before session is shared).
	restoredTurns map[string]string
	restoredItems map[string]TranscriptItems

	// Per-process recovered turn facts (never persisted).
	recoveredTurnID            string
	recoveredTurnClaimReturned atomic.Bool

	// Set when restore recovery appended turns to the transcript.
	appendedTurn atomic.Bool

	// Lock-free wake callbacks installed by the lifecycle runner.
	startWake            atomic.Pointer[func()]
	pendingUserInputWake atomic.Pointer[func()]
}

// Init installs concrete sinks before the session is shared.
func (r *Runtime) Init(deps Deps) { r.deps = deps }

// NameLocks binds Runtime's mutexes to tracer under their canonical rule names.
func (r *Runtime) NameLocks(tracer *locktrace.Tracer) {
	r.queueEventsMu.Name("Session.queueEventsMu", tracer)
	r.queuePersistMu.Name("Session.queuePersistMu", tracer)
}

func (r *Runtime) HoldQueueEventsLock() func() { r.queueEventsMu.Lock(); return r.queueEventsMu.Unlock }
func (r *Runtime) HoldQueuePersistLock() func() {
	r.queuePersistMu.Lock()
	return r.queuePersistMu.Unlock
}
func (r *Runtime) QueueEventsLockIdentity() *locktrace.Identity  { return &r.queueEventsMu.Identity }
func (r *Runtime) QueuePersistLockIdentity() *locktrace.Identity { return &r.queuePersistMu.Identity }
func (r *Runtime) emit(data events.EventData) {
	if r.deps.Emit != nil {
		r.deps.Emit(data)
	}
}

func (r *Runtime) SetRestoredTranscript(turns map[string]string, items map[string]TranscriptItems) {
	r.restoredTurns = turns
	r.restoredItems = items
}
func (r *Runtime) RestoredTranscript() (map[string]string, map[string]TranscriptItems) {
	return r.restoredTurns, r.restoredItems
}

// TranscriptItemsFor returns the recorded transcript items for clientMutationID
// and stableTurnID from the restored index merged with live history.
func (r *Runtime) TranscriptItemsFor(clientMutationID, stableTurnID string, history []schema.Turn) TranscriptItems {
	items := r.restoredItems[clientMutationID]
	if items.StableTurnID != "" && items.StableTurnID != stableTurnID {
		items = TranscriptItems{}
	}
	for _, turn := range history {
		if turn.ClientMutationID != clientMutationID || turn.StableTurnID != stableTurnID {
			continue
		}
		items.StableTurnID = stableTurnID
		switch turn.Kind {
		case schema.TurnUserInput:
			items.User = true
		case schema.TurnFailure:
			items.Failure = true
		}
	}
	return items
}

func (r *Runtime) SetRecoveredTurnID(turnID string) { r.recoveredTurnID = turnID }
func (r *Runtime) RecoveredTurnID() string          { return r.recoveredTurnID }
func (r *Runtime) TryClaimRecoveredTurnReturn() bool {
	return r.recoveredTurnClaimReturned.CompareAndSwap(false, true)
}
func (r *Runtime) RecoveredTurnClaimReturned() bool { return r.recoveredTurnClaimReturned.Load() }
func (r *Runtime) MarkRecoveryAppendedTurn()        { r.appendedTurn.Store(true) }
func (r *Runtime) RecoveryAppendedTurn() bool       { return r.appendedTurn.Load() }
func (r *Runtime) RecordQueueRevision(rev uint64) {
	r.queueEventsMu.Lock()
	r.publishedQueueRevision = rev
	r.queueEventsMu.Unlock()
}

// SetStartWakeFunc installs the lifecycle runner's start wake and wakes
// immediately when hasRunnable reports accepted work waiting.
func (r *Runtime) SetStartWakeFunc(wake func(), hasRunnable func() bool) {
	if wake == nil {
		r.startWake.Store(nil)
		return
	}
	r.startWake.Store(&wake)
	if hasRunnable != nil && hasRunnable() {
		wake()
	}
}

// SetPendingUserInputWakeFunc installs the lifecycle runner's queued-input
// wake and wakes immediately when hasWork reports waiting user input.
func (r *Runtime) SetPendingUserInputWakeFunc(wake func(), hasWork func() bool, unpark func()) {
	if wake == nil {
		r.pendingUserInputWake.Store(nil)
		return
	}
	r.pendingUserInputWake.Store(&wake)
	if hasWork != nil && hasWork() {
		if unpark != nil {
			unpark()
		}
		wake()
	}
}

// HasStartRunner reports whether a serve loop claims this session's starts.
func (r *Runtime) HasStartRunner() bool {
	return r.startWake.Load() != nil
}

// WakeStart invokes the installed start wake, if any.
func (r *Runtime) WakeStart() {
	if fn := r.startWake.Load(); fn != nil && *fn != nil {
		(*fn)()
	}
}

// WakePendingUserInput unparks steering and invokes the pending-user-input
// wake, falling back to deps.NotifyFallback when no daemon runner is attached.
func (r *Runtime) WakePendingUserInput(host Host) {
	host.UnparkSteering()
	r.WakePendingUserInputPreservingPark()
}

// WakePendingUserInputPreservingPark invokes the pending-user-input wake (or
// deps.NotifyFallback) without clearing a parked-steering latch.
func (r *Runtime) WakePendingUserInputPreservingPark() {
	if fn := r.pendingUserInputWake.Load(); fn != nil && *fn != nil {
		(*fn)()
		return
	}
	if r.deps.NotifyFallback != nil {
		r.deps.NotifyFallback()
	}
}

// ReflectInputQueue atomically projects the durable input queue into the
// session's Inbox and emits QUEUE_CHANGED under queueEventsMu.
func (r *Runtime) ReflectInputQueue(host Host, store *mutationstore.Store, consumedClientMutationIDs ...string) {
	r.queueEventsMu.Lock()
	defer r.queueEventsMu.Unlock()
	snapshot := store.Committed()
	if snapshot.QueueRevision < r.publishedQueueRevision {
		return
	}
	r.publishedQueueRevision = snapshot.QueueRevision
	queue := make([]Input[InputImage], 0, len(snapshot.InputQueue))
	for _, entry := range snapshot.InputQueue {
		item := HydrateInput(entry.Input)
		item.ID = entry.ID
		item.Files = slices.Clone(entry.Files)
		queue = append(queue, item)
	}
	data := host.ReflectInputQueue(InputQueueUpdate{
		Queue:       queue,
		Revision:    snapshot.QueueRevision,
		MutationIDs: QueueMutationIDs(snapshot.InputQueue),
	})
	data.Actors = QueueActors(snapshot.InputQueue)
	data.ConsumedClientMutationIDs = consumedClientMutationIDs
	r.emit(data)
}

// ClientSteeringFromSnapshot converts accepted pending steering in snapshot to
// hydrated Steering entries in durable order.
func ClientSteeringFromSnapshot(snapshot mutationstore.Snapshot) []Steering[InputImage] {
	client := make([]Steering[InputImage], 0, len(snapshot.SteeringOrder))
	for _, id := range snapshot.SteeringOrder {
		pending, ok := snapshot.PendingExecutions[id]
		if !ok || pending.ExecutionState != "accepted" {
			continue
		}
		queued := HydrateInput(pending.Input)
		origin := conversation.SteeringOriginFromJournal(snapshot.Journal, id)
		client = append(client, Steering[InputImage]{
			VoicePresentation: appwire.CloneVoicePresentation(queued.VoicePresentation),
			Actor:             PendingSteeringActor(pending),
			Text:              replay.RebuiltSteeringText(origin, queued.Text),
			Images:            queued.Images,
			SkillNames:        queued.SkillNames,
			CommandNames:      queued.CommandNames,
			Source:            origin.Source(),
			Provenance:        PeerMessageProvenance(snapshot.Journal[id]),
			Kind:              origin.SteeringKind(),
			ClientMutationID:  id,
			StableTurnID:      pending.TurnID,
			Files:             slices.Clone(snapshot.Journal[id].Files),
		})
	}
	return client
}

// ReflectClientSteering atomically projects accepted client steering from the
// store into the session's Inbox under queueEventsMu.
func (r *Runtime) ReflectClientSteering(host Host, store *mutationstore.Store) {
	r.queueEventsMu.Lock()
	defer r.queueEventsMu.Unlock()
	snapshot := store.Committed()
	host.ReflectClientSteering(ClientSteeringFromSnapshot(snapshot))
}

// PopSteering removes and returns the first unheld steering message under
// queueEventsMu, persisting the shrunk daemon steering queue when the entry is
// daemon-authored.
func (r *Runtime) PopSteering(host Host, holds Holds) (Steering[InputImage], bool) {
	r.queueEventsMu.Lock()
	defer r.queueEventsMu.Unlock()
	entry, ok := host.PopSteering(holds)
	if !ok {
		return Steering[InputImage]{}, false
	}
	if entry.ClientMutationID == "" {
		r.PersistDaemonSteering(host)
	}
	return entry, true
}

// PersistDaemonSteering writes daemon-authored steering to
// <stateDir>/queues/<id>.json under queuePersistMu. Write failures emit a
// warning after queuePersistMu is released.
func (r *Runtime) PersistDaemonSteering(host Host) {
	r.queuePersistMu.Lock()
	stateDir, sessionID, steering := host.DaemonSteeringSnapshot()
	err := SaveQueues(stateDir, sessionID, steering)
	r.queuePersistMu.Unlock()
	if err != nil {
		r.emit(events.WarningData{Message: fmt.Sprintf("queue persist failed: %v", err)})
	}
}

// ReconcileRecordedSteering writes store marks for recorded in-flight steers,
// ends their in-flight windows, and reflects the durable steering queue.
func (r *Runtime) ReconcileRecordedSteering(host Host, store *mutationstore.Store) {
	ids, states := host.RecordedSteeringAwaitingMark()
	if len(ids) == 0 || store == nil {
		return
	}
	recorded := func(id string) string { return states[id] }
	if err := store.Mutate(func(snapshot *mutationstore.Snapshot) error {
		ReconcileSteering(snapshot, recorded, false)
		return nil
	}); err != nil {
		r.emit(events.WarningData{Message: fmt.Sprintf("mark recorded steering incorporated: %v; the transcript holds it", err)})
		return
	}
	host.MarkSteeringLanded(ids)
	r.ReflectClientSteering(host, store)
}

// ClaimableStartIDs returns claimable turn/start mutation IDs in oldest-first
// acceptance order, prioritizing an unparsed legacy recovered turn ID.
func (r *Runtime) ClaimableStartIDs(snapshot *mutationstore.Snapshot, steering SteeringSample) []string {
	steering.NoStartRunner = false
	if QueueHeadClaimable(snapshot, steering) {
		return nil
	}
	startIDs := make([]string, 0, len(snapshot.PendingExecutions))
	for id, pending := range snapshot.PendingExecutions {
		if !IsClaimableStartPending(pending) || StartParked(snapshot, pending) {
			continue
		}
		startIDs = append(startIDs, id)
	}
	inherited := r.recoveredTurnID
	slices.SortFunc(startIDs, func(a, b string) int {
		aID := snapshot.PendingExecutions[a].TurnID
		bID := snapshot.PendingExecutions[b].TurnID
		if inherited != "" {
			if _, inheritedParses := StartSequence(inherited); !inheritedParses {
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
		aSeq, aOK := StartSequence(aID)
		bSeq, bOK := StartSequence(bID)
		switch {
		case aOK && bOK:
			if order := cmp.Compare(aSeq, bSeq); order != 0 {
				return order
			}
		case aOK != bOK:
			if aOK {
				return -1
			}
			return 1
		}
		return strings.Compare(a, b)
	})
	if len(startIDs) > 0 && SteeringWaitsAheadOfStart(snapshot, steering.InFlight, steering.Parked, snapshot.PendingExecutions[startIDs[0]]) {
		return nil
	}
	return startIDs
}
