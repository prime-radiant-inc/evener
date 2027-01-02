package agent

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"html"
	"io/fs"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/attentionfold"
	"primeradiant.com/evener/agent/internal/backoff"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm/registry"
)

type coldDelegateAttentionRef struct {
	delegateID    string
	transcriptRef string
}

// delegateAttentionState is one delegate's transient attention bookkeeping.
// The durable queue (delegatestore.Aggregate.PendingAttention) owns which rows
// the delegate owes and which of them have published a wake; this state holds
// only process-local scheduling and retry hints around it. New attention
// starts the delegate's delivery attempts over — clearing restoreFailures and
// parked — while its driveTurn stays, and the bootstrap rebuild replaces the
// whole map at once, so no path can leave one field behind for a delegate that
// owes a fresh row.
type delegateAttentionState struct {
	// restoreFailures counts consecutive cold restores of this delegate's
	// runtime that failed for a reason that is not transient
	// (isTransientStartFailure); the drive gives up at
	// maxDelegateAttentionRestoreFailures.
	restoreFailures int
	// parked is set when the attention could be neither delivered nor handed to
	// the root: the drive stops cold-restoring the delegate until new attention
	// arrives or the daemon restarts.
	parked bool
	// laneHeldQuiet is set when a foreign-held lane left owed attention
	// undeliverable, whether a launch refused the lane or a cold scheduled
	// restore refused it before any launch ran. The wake stays owed and
	// retried, but the drain's quiescence scans do not count it, so the one-shot
	// drain can still give up. A successful lane revalidation ends the quiet.
	laneHeldQuiet bool
	// driveTurn records when the attention drive last selected the delegate
	// (attentionDriveSeq order): the drive picks the delegate it has not picked
	// yet, else the one picked longest ago, so eligible delegates take turns and
	// none, failing or not, holds the others back.
	driveTurn uint64
}

var attentionReader attentionfold.Reader = attentionfold.ReadCheckpointed

// reconcileDelegateAttentionFromTranscriptsPreserving is the final bootstrap
// boundary. It folds every eligible receiver, queues the rows the fold still
// holds and resolves the rows it no longer carries in one journal batch per
// delegate, and lowers a rowless legacy boolean through the legacy event. The
// rows in preserved are kept: bootstrap passes the owed starts it just
// committed, whose legacy consumed markers hide them from the transcript's
// pending set, but the recovered generation still owes them, so resolving them
// here would lose its wake.
func (c *delegateTreeController) reconcileDelegateAttentionFromTranscriptsPreserving(preserved map[string]map[string]struct{}) error {
	if c == nil {
		return errors.New("delegate attention controller is nil")
	}
	release, err := c.beginRetirementMutation()
	if err != nil {
		return err
	}
	defer release()
	c.mu.Lock()
	stateDir := c.stateDir
	refs := make([]coldDelegateAttentionRef, 0, len(c.durable))
	for id, aggregate := range c.durable {
		if aggregate == nil || !delegatestore.AttentionProjectionEligible(c.durable, id) {
			continue
		}
		refs = append(refs, coldDelegateAttentionRef{delegateID: id, transcriptRef: aggregate.Descriptor.TranscriptRef})
	}
	c.mu.Unlock()
	slices.SortFunc(refs, func(a, b coldDelegateAttentionRef) int { return cmp.Compare(a.delegateID, b.delegateID) })

	pending := make(map[string][]string, len(refs))
	for _, ref := range refs {
		path, sessionID, err := delivery.DelegateTranscriptPathFromRef(stateDir, ref.transcriptRef)
		if err != nil {
			return fmt.Errorf("delegate %s attention transcript: %w", ref.delegateID, err)
		}
		fold, err := attentionReader.Existing(path, sessionID)
		if err != nil {
			return fmt.Errorf("delegate %s attention transcript: %w", ref.delegateID, err)
		}
		if ids := fold.PendingIDs(); len(ids) != 0 {
			pending[ref.delegateID] = ids
		}
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	ids := make([]string, 0, len(c.durable))
	for id := range c.durable {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	events := make([]delegatestore.Event, 0, len(ids))
	for _, id := range ids {
		aggregate := c.durable[id]
		if aggregate == nil {
			continue
		}
		want := make(map[string]struct{}, len(pending[id]))
		for _, attentionID := range pending[id] {
			want[attentionID] = struct{}{}
		}
		have := make(map[string]struct{}, len(aggregate.PendingAttention))
		for _, row := range aggregate.PendingAttention {
			have[row.AttentionID] = struct{}{}
			if _, keep := want[row.AttentionID]; !keep {
				if _, recovered := preserved[id][row.AttentionID]; recovered {
					continue
				}
				events = append(events, attentionResolvedEvent(id, row.AttentionID))
			}
		}
		// Backfill the transcript's pending rows a pre-queue journal never
		// carried. The bootstrap publishes the set it reconciles, so every row
		// it adds counts as a committed wake: this is where a restart's owed
		// rows enter the drive. A row the journal already resolved stays out:
		// a child delegate's transcript keeps the rendered message after its
		// presentation because the resolution lives in the journal, so only a
		// genuinely unjournaled row is a pre-upgrade entry.
		added := make([]string, 0, len(want))
		for attentionID := range want {
			if _, exists := have[attentionID]; exists {
				continue
			}
			if _, resolved := aggregate.ResolvedAttention[attentionID]; resolved {
				continue
			}
			added = append(added, attentionID)
		}
		slices.Sort(added)
		for _, attentionID := range added {
			events = append(events, attentionQueuedEvent(id, attentionID, true))
		}
		// A pre-queue journal can also carry the legacy boolean with no rows to
		// derive it from. The bootstrap is the one migration boundary allowed to
		// lower it; steady-state production never emits the legacy event again.
		if len(aggregate.PendingAttention) == 0 && len(want) == 0 && aggregate.NeedsAttention {
			events = append(events, delegatestore.Event{
				Kind:       delegatestore.EventDelegateAttentionChanged,
				DelegateID: id,
				AttentionChanged: &delegatestore.DelegateAttentionChanged{
					NeedsAttention: false,
				},
			})
		}
	}
	if len(events) != 0 {
		if _, err := c.appendLocked(events...); err != nil {
			return fmt.Errorf("repair delegate attention projection: %w", err)
		}
		c.evidenceVersion++
	}
	// A delegate that still owes attention keeps its other per-delegate state —
	// drive turn, park and failure count — so a reconcile does not reset the
	// drive's scheduling; one that no longer owes any leaves the drive's line
	// entirely.
	rebuilt := make(map[string]*delegateAttentionState, len(pending))
	for id := range pending {
		if !delegatestore.AttentionProjectionEligible(c.durable, id) {
			continue
		}
		state := c.attention[id]
		if state == nil {
			state = &delegateAttentionState{}
		}
		rebuilt[id] = state
	}
	c.attention = rebuilt
	return nil
}

// openDelegateAttention serializes a transcript-derived open against accepted
// answer consumption for the same child. Delivery opens use their larger
// owner-open/source-ack batch; watch and quiet opens use this single-event path.
func (c *delegateTreeController) openDelegateAttention(delegateID, attentionID string) (bool, error) {
	release, err := c.beginRetirementMutation()
	if err != nil {
		return false, err
	}
	defer release()
	for {
		added, blocker, plan, emit, err := c.tryOpenDelegateAttention(delegateID, attentionID)
		if err != nil {
			return false, err
		}
		if blocker != nil {
			<-blocker
			continue
		}
		if emit {
			c.emitDelegateUpdate(plan)
		}
		return added, nil
	}
}

// tryOpenDelegateAttention performs one nonblocking projection-open attempt.
// A reservation blocker is returned to the caller without waiting so callers
// that hold a Session attention claim can release it before waiting.
// The admitted wake's superseded generation is returned with it, so a caller
// that holds session state ordered against that wake uses the journaled
// value rather than sampling one of its own.
func (c *delegateTreeController) tryOpenDelegateAttention(delegateID, attentionID string) (bool, <-chan struct{}, delegateUpdatePlan, bool, error) {
	if c == nil || delegateID == "" || attentionID == "" {
		return false, nil, delegateUpdatePlan{}, false, errDelegateNotControllable
	}
	release, err := c.beginRetirementMutation()
	if err != nil {
		return false, nil, delegateUpdatePlan{}, false, err
	}
	defer release()
	c.mu.Lock()
	added, blocker, plan, emit, err := c.openDelegateAttentionLocked(delegateID, attentionID)
	c.mu.Unlock()
	// A newly raised projection has to reach the root's drive: an arm that
	// lands while its delegate runs wakes no one by itself, and a lost raise
	// strands the row until some unrelated wake arrives.
	if err == nil && emit {
		c.retryDelegateAttentionLater()
	}
	return added, blocker, plan, emit, err
}

// openDelegateAttentionLocked is one admission attempt with the controller lock
// held. Callers must hold c.mu.
func (c *delegateTreeController) openDelegateAttentionLocked(delegateID, attentionID string) (bool, <-chan struct{}, delegateUpdatePlan, bool, error) {
	var blocker <-chan struct{}
	for _, record := range c.reservations {
		if record != nil && record.delegateID == delegateID && record.trigger == delegatestore.TriggerAttention && record.done != nil {
			blocker = record.done
			break
		}
	}
	if blocker != nil {
		return false, blocker, delegateUpdatePlan{}, false, nil
	}
	if c.durable[delegateID] == nil {
		return false, nil, delegateUpdatePlan{}, false, errDelegateNotControllable
	}
	// A row the journal already resolved is spent: a late arm must not resurrect
	// a report a stop or an earlier turn discarded after this caller read the
	// pending set outside the lock.
	if _, resolved := c.durable[delegateID].ResolvedAttention[attentionID]; resolved {
		return false, nil, delegateUpdatePlan{}, false, nil
	}
	// A row the queue holds but no wake has published is a rider a start commit
	// copied from the transcript: it still owes the arm's own wake. Only a
	// committed row is the duplicate. A committed row's wake also clears every
	// user-stop hold in the store, which is the only place the release lives.
	if c.delegateAttentionCommittedLocked(delegateID, attentionID) {
		return false, nil, delegateUpdatePlan{}, false, nil
	}
	raised := c.delegateAttentionWillRaiseLocked(delegateID)
	if _, err := c.appendLocked(attentionQueuedEvent(delegateID, attentionID, true)); err != nil {
		return false, nil, delegateUpdatePlan{}, false, err
	}
	c.resetDelegateAttentionAttemptsLocked(delegateID)
	var plan delegateUpdatePlan
	if raised {
		plan = c.capturedPlanLocked(delegateID)
	}
	c.evidenceVersion++
	return true, nil, plan, raised, nil
}

// attentionQueuedEvent builds the durable queue event that marks
// attentionID owed for delegateID. committed is true when the wake publishing
// the row is in this batch; a start commit copies riders with committed false
// and their own arm commits them later.
func attentionQueuedEvent(delegateID, attentionID string, committed bool) delegatestore.Event {
	return delegatestore.Event{
		Kind:       delegatestore.EventDelegateAttentionQueued,
		DelegateID: delegateID,
		AttentionQueued: &delegatestore.AttentionQueued{
			AttentionID: attentionID,
			Committed:   committed,
		},
	}
}

// attentionHeldEvent builds the durable stop quiet for one queued row. The
// caller appends it in the same batch as the evidence that explains it, so the
// row can never become runnable again between the two.
func attentionHeldEvent(delegateID, attentionID string, generation uint64) delegatestore.Event {
	return delegatestore.Event{
		Kind:       delegatestore.EventDelegateAttentionHeld,
		DelegateID: delegateID,
		AttentionHeld: &delegatestore.AttentionHeld{
			AttentionID: attentionID,
			Generation:  generation,
		},
	}
}

// ensureDelegateAttentionQueuedIfUnresolved puts a durably appended child
// attention message into the delegate's queue without publishing its wake; the
// arm that publishes the wake commits the row (Committed true and the hold
// release) later. The store queue is the only authority for a child's pending
// attention. The call repairs the one window a durable transcript append can
// leave open: the message reached the transcript but the journal never took its
// queue event, because the append between the two failed. A resolved id is
// never repaired — the delegate already presented and answered that report —
// and a still-queued id needs nothing. A raise schedules the root's drive,
// because an arm landing while its delegate runs wakes no one by itself.
func (c *delegateTreeController) ensureDelegateAttentionQueuedIfUnresolved(delegateID, attentionID string) error {
	if c == nil || delegateID == "" || attentionID == "" {
		return nil
	}
	defer c.retirementChanged()
	c.mu.Lock()
	aggregate := c.durable[delegateID]
	if aggregate == nil {
		c.mu.Unlock()
		return fmt.Errorf("delegate %q has no journal aggregate", delegateID)
	}
	if _, resolved := aggregate.ResolvedAttention[attentionID]; resolved {
		c.mu.Unlock()
		return nil
	}
	for _, row := range aggregate.PendingAttention {
		if row.AttentionID == attentionID {
			c.mu.Unlock()
			return nil
		}
	}
	raised := c.delegateAttentionWillRaiseLocked(delegateID)
	_, err := c.appendLocked(attentionQueuedEvent(delegateID, attentionID, false))
	c.mu.Unlock()
	if err == nil && raised {
		c.retryDelegateAttentionLater()
	}
	return err
}

func attentionResolvedEvent(delegateID, attentionID string) delegatestore.Event {
	return delegatestore.Event{
		Kind:       delegatestore.EventDelegateAttentionResolved,
		DelegateID: delegateID,
		AttentionResolved: &delegatestore.AttentionResolved{
			AttentionID: attentionID,
		},
	}
}

// delegateAttentionCommittedLocked reports whether attentionID is a row whose
// wake has already published for delegateID.
func (c *delegateTreeController) delegateAttentionCommittedLocked(delegateID, attentionID string) bool {
	aggregate := c.durable[delegateID]
	if aggregate == nil {
		return false
	}
	for _, row := range aggregate.PendingAttention {
		if row.AttentionID == attentionID {
			return row.Committed
		}
	}
	return false
}

// delegateAttentionCommittedOrResolved reports whether attentionID has already
// reached delegateID's attention rail: its wake is committed, or the receiver
// has presented and resolved it. It is the lock-taking form for callers that
// cannot prove they hold c.mu; the job manager asks it after releasing jm.mu,
// because delegateController.mu must never nest inside jm.mu.
func (c *delegateTreeController) delegateAttentionCommittedOrResolved(delegateID, attentionID string) bool {
	if c == nil || delegateID == "" || attentionID == "" {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if aggregate := c.durable[delegateID]; aggregate != nil {
		if _, resolved := aggregate.ResolvedAttention[attentionID]; resolved {
			return true
		}
	}
	return c.delegateAttentionCommittedLocked(delegateID, attentionID)
}

// delegateAttentionWillRaiseLocked reports whether queueing one more unheld row
// would raise delegateID's NeedsAttention projection in the same Apply: the
// flag is down and the delegate is eligible to need attention. Held rows keep
// the flag down, so queueing one more row raises it there too.
func (c *delegateTreeController) delegateAttentionWillRaiseLocked(delegateID string) bool {
	aggregate := c.durable[delegateID]
	return aggregate != nil && !aggregate.NeedsAttention &&
		delegatestore.AttentionProjectionEligible(c.durable, delegateID)
}

// appendAttentionResolvedLocked removes ids from delegateID's durable queue in
// one journal batch. An identity the queue no longer holds appends nothing, so
// overlapping resolvers cannot duplicate an event. A successful batch also
// forgets the resolved ids' causes, so a later full-history turn cannot adopt
// lineage for attention that is already spent. keepCauses is for a transfer: the
// id is resolved here but the root receives the same identity, so its receiving
// turn still needs the cause.
func (c *delegateTreeController) appendAttentionResolvedLocked(delegateID string, ids map[string]struct{}, keepCauses bool) error {
	aggregate := c.durable[delegateID]
	if aggregate == nil || len(ids) == 0 {
		return nil
	}
	events := make([]delegatestore.Event, 0, len(ids))
	ordered := make([]string, 0, len(ids))
	for attentionID := range ids {
		if attentionID == "" {
			continue
		}
		if _, resolved := aggregate.ResolvedAttention[attentionID]; resolved {
			continue
		}
		ordered = append(ordered, attentionID)
	}
	slices.Sort(ordered)
	for _, attentionID := range ordered {
		events = append(events, attentionResolvedEvent(delegateID, attentionID))
	}
	if len(events) == 0 {
		return nil
	}
	if _, err := c.appendLocked(events...); err != nil {
		return err
	}
	if !keepCauses {
		c.attentionCauses.Forget(ordered...)
	}
	c.clearTransientAttentionIfResolvedLocked(delegateID)
	return nil
}

// clearTransientAttentionIfResolvedLocked drops the process-local scheduling
// state once the durable queue holds no rows for delegateID. Parked, counted
// restore failures, the lane-held quiet and driveTurn all describe a retry for
// rows that no longer exist; leaving one behind would make a delegate that owes
// fresh attention look parked or tried.
func (c *delegateTreeController) clearTransientAttentionIfResolvedLocked(delegateID string) {
	if aggregate := c.durable[delegateID]; aggregate == nil || len(aggregate.PendingAttention) == 0 {
		delete(c.attention, delegateID)
	}
}

// forgetDelegateAttentionLocked resolves one queue row. An id the journal
// already resolved appends nothing, so a repeat forget is a no-op. An id the
// queue never held still records its resolution: a pre-upgrade transcript row
// is pending without a queue row, and the recorded resolution is what retires
// it.
func (c *delegateTreeController) forgetDelegateAttentionLocked(delegateID, attentionID string) error {
	if c == nil || delegateID == "" || attentionID == "" {
		return nil
	}
	return c.appendAttentionResolvedLocked(delegateID, map[string]struct{}{attentionID: {}}, false)
}

// attentionStateLocked returns delegateID's attention bookkeeping, creating it
// on first use. Callers must hold c.mu.
func (c *delegateTreeController) attentionStateLocked(delegateID string) *delegateAttentionState {
	state := c.attention[delegateID]
	if state == nil {
		state = &delegateAttentionState{}
		if c.attention == nil {
			c.attention = make(map[string]*delegateAttentionState)
		}
		c.attention[delegateID] = state
	}
	return state
}

// resetDelegateAttentionAttemptsLocked starts delegateID's delivery attempts
// over: no counted restore failures, and not parked.
func (c *delegateTreeController) resetDelegateAttentionAttemptsLocked(delegateID string) {
	state := c.attention[delegateID]
	if state == nil {
		return
	}
	state.parked = false
	state.restoreFailures = 0
}

// recordDelegateAttentionRestoreFailure records one more counted restore
// failure for delegateID and returns the consecutive count.
func (c *delegateTreeController) recordDelegateAttentionRestoreFailure(delegateID string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	state := c.attentionStateLocked(delegateID)
	state.restoreFailures++
	return state.restoreFailures
}

// delegateAttentionRestored ends delegateID's run of counted failures.
func (c *delegateTreeController) delegateAttentionRestored(delegateID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if state := c.attention[delegateID]; state != nil {
		state.restoreFailures = 0
	}
}

// parkDelegateAttention stops the drive's cold restores of delegateID until
// new attention is queued for it or the daemon
// restarts (coldRestoreDriveCandidateLocked says what the park leaves). It
// reports whether this call parked it, so overlapping passes say so once.
func (c *delegateTreeController) parkDelegateAttention(delegateID string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	state := c.attentionStateLocked(delegateID)
	state.restoreFailures = 0
	if state.parked {
		return false
	}
	state.parked = true
	return true
}

// giveUpAttentionPlan is the hand-over of delegateID's owed attention to the
// root, in the shape fenced attention escalates in, or false when it owes
// none.
func (c *delegateTreeController) giveUpAttentionPlan(delegateID string) (delegateFencedAttentionEscalation, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	aggregate := c.durable[delegateID]
	if aggregate == nil || len(c.delegateAttentionUnheldIDsLocked(delegateID)) == 0 {
		return delegateFencedAttentionEscalation{}, false
	}
	return c.escalationPlanLocked(delegateID, aggregate, c.delegateAttentionWakeIDsLocked(delegateID)), true
}

// escalationPlanLocked is the transfer of delegateID's owed attention ids to
// the root, in id order.
func (c *delegateTreeController) escalationPlanLocked(delegateID string, aggregate *delegatestore.Aggregate, ids map[string]struct{}) delegateFencedAttentionEscalation {
	attentionIDs := make([]string, 0, len(ids))
	for attentionID := range ids {
		attentionIDs = append(attentionIDs, attentionID)
	}
	slices.Sort(attentionIDs)
	var runtime *Session
	if live := c.live[delegateID]; live != nil {
		runtime = live.runtime
	}
	return delegateFencedAttentionEscalation{
		delegateID:    delegateID,
		transcriptRef: aggregate.Descriptor.TranscriptRef,
		attentionIDs:  attentionIDs,
		runtime:       runtime,
	}
}

// delegateAttentionUnheldIDsLocked returns the queue rows no user stop holds.
// Only these rows raise NeedsAttention, count as runnable wakes, or may be
// presented; a held row stays durably queued until a committed wake or an
// explicit send clears its hold in the same store.
func (c *delegateTreeController) delegateAttentionUnheldIDsLocked(delegateID string) map[string]struct{} {
	aggregate := c.durable[delegateID]
	if aggregate == nil || len(aggregate.PendingAttention) == 0 {
		return nil
	}
	ids := make(map[string]struct{}, len(aggregate.PendingAttention))
	for _, row := range aggregate.PendingAttention {
		if row.HeldThrough == 0 {
			ids[row.AttentionID] = struct{}{}
		}
	}
	if len(ids) == 0 {
		return nil
	}
	return ids
}

// delegateAttentionWakeIDsLocked returns a copy of delegateID's unheld durable
// queue IDs.
func (c *delegateTreeController) delegateAttentionWakeIDsLocked(delegateID string) map[string]struct{} {
	return c.delegateAttentionUnheldIDsLocked(delegateID)
}

// unheldDelegateAttentionIDs lists delegateID's pending rows no stop holds, in
// id order. It is the drive's selection list as well as the set of rows an
// automatic request may present.
func (c *delegateTreeController) unheldDelegateAttentionIDs(delegateID string) []string {
	if c == nil || delegateID == "" {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	ids := c.delegateAttentionUnheldIDsLocked(delegateID)
	out := make([]string, 0, len(ids))
	for id := range ids {
		out = append(out, id)
	}
	slices.Sort(out)
	return out
}

// heldDelegateAttentionIDs reports which of delegateID's queued rows a user
// stop holds. Their turns stay out of an automatic drive's model history.
func (c *delegateTreeController) heldDelegateAttentionIDs(delegateID string) map[string]struct{} {
	if c == nil || delegateID == "" {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	aggregate := c.durable[delegateID]
	if aggregate == nil {
		return nil
	}
	held := make(map[string]struct{})
	for _, row := range aggregate.PendingAttention {
		if row.HeldThrough != 0 {
			held[row.AttentionID] = struct{}{}
		}
	}
	if len(held) == 0 {
		return nil
	}
	return held
}

// delegateAttentionResolved reports whether the delegate's journal already
// resolved attentionID. A child settles attention in delegatestore, so a reader
// that only sees the transcript must consult it before treating a presented row
// as still owed.
func (c *delegateTreeController) delegateAttentionResolved(delegateID, attentionID string) bool {
	if c == nil || delegateID == "" || attentionID == "" {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	aggregate := c.durable[delegateID]
	if aggregate == nil {
		return false
	}
	_, resolved := aggregate.ResolvedAttention[attentionID]
	return resolved
}

// owesDelegateAttention reports whether delegateID still has attention the
// driver has yet to deliver, escalate or forget.
func (c *delegateTreeController) owesDelegateAttention(delegateID string) bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.delegateAttentionUnheldIDsLocked(delegateID)) != 0
}

func (c *delegateTreeController) hasPendingDelegateAttention() bool {
	return c.hasOwedDelegateAttentionLocked(nil)
}

// hasDeliverableDelegateAttention is hasPendingDelegateAttention for the
// drain's give-up scans: attention held behind a foreign lane is owed and
// retried, but it is not deliverable work the one-shot drain can wait on.
func (c *delegateTreeController) hasDeliverableDelegateAttention() bool {
	return c.hasOwedDelegateAttentionLocked(func(state *delegateAttentionState) bool {
		return state.laneHeldQuiet
	})
}

// hasOwedDelegateAttentionLocked reports whether any delegate owes attention
// that skip does not hold back. parked is always held back: a parked delegate's
// own paths say why in their own warning.
func (c *delegateTreeController) hasOwedDelegateAttentionLocked(skip func(*delegateAttentionState) bool) bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for delegateID, aggregate := range c.durable {
		if aggregate == nil || len(c.delegateAttentionUnheldIDsLocked(delegateID)) == 0 {
			continue
		}
		if state := c.attention[delegateID]; state != nil && (state.parked || (skip != nil && skip(state))) {
			continue
		}
		// Resumable alone excludes a closed delegate: every fold transition
		// into PhaseClosed requires !Resumable.
		if aggregate.Resumable && aggregate.PendingStopSeq == 0 {
			return true
		}
	}
	return false
}

// quietLaneHeldAttention marks delegateID's owed attention as held behind a
// lane another session owns, whether a launch refusal or a cold scheduled
// restore found it held. The state is created when absent so the refusal that
// dropped the committed start's wake and the reopen that restores it cannot
// land in either order and leave the drain counting the row.
func (c *delegateTreeController) quietLaneHeldAttention(delegateID string) {
	if c == nil || delegateID == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.durable[delegateID] == nil {
		return
	}
	c.attentionStateLocked(delegateID).laneHeldQuiet = true
}

// clearLaneHeldAttention ends the quiet a successful lane revalidation
// resolves, so the next drive selects the owed row normally.
func (c *delegateTreeController) clearLaneHeldAttention(delegateID string) {
	if c == nil || delegateID == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if state := c.attention[delegateID]; state != nil {
		state.laneHeldQuiet = false
	}
}

// delegateAttentionWakeEligibleLocked reports whether delegateID could accept
// an attention wake or an escalation right now, before the ancestor fence is
// consulted. ReserveAttention and every wake-cache scan start from it; the
// cold-restore drive then also skips parked delegates
// (coldRestoreDriveCandidateLocked), a park it does not know about, so a
// parked delegate's own runtime can still reserve and the escalation still
// reaches it. Every guard that makes this false must be classified in
// delegateAttentionRefusalLocked — as a refusal token, or as one of its
// documented deliberate silences — or that guard's refusals go invisible
// again (#6330).
func (c *delegateTreeController) delegateAttentionWakeEligibleLocked(delegateID string) bool {
	if !c.idleRestorableLocked(delegateID) {
		return false
	}
	if live := c.live[delegateID]; live != nil && (live.binding != nil || live.recoveryRequired) {
		return false
	}
	// A finished generation still finalizing hasn't announced its result: an
	// attention successor waits for the release, as a send does, so it can't
	// start ahead of that result. Every release wakes the root's drive for
	// attention it skipped here (releaseFinalizationLocked).
	if c.finalizingLocked(delegateID) != nil || c.handingOffWatchesLocked(delegateID) {
		return false
	}
	if record := c.reservationForDelegateLocked(delegateID); record != nil {
		return record.trigger == delegatestore.TriggerAttention
	}
	return true
}

// reservationForDelegateLocked returns the delegate's one start reservation,
// if any. Admission refuses a second reservation for the same delegate
// (ReserveAttention and the send path both decline when a record exists), so
// one record per delegate is an invariant both wake predicates rely on: the
// record found is the delegate's reservation.
func (c *delegateTreeController) reservationForDelegateLocked(delegateID string) *delegateStartRecord {
	for _, record := range c.reservations {
		if record != nil && record.delegateID == delegateID {
			return record
		}
	}
	return nil
}

// The guard predicates that refuse a delegate attention wake. These are stable
// machine tokens carried by the refusal warning's structured field, never
// prose: a lane stranded by a refusal must be distinguishable from a quiet
// one by which predicate held it (#6330), and tests pin the token.
const (
	// delegateAttentionRefusedBinding: the delegate's live runtime still
	// holds an open generation binding — a finishing generation that has not
	// released, or one the recovery latch holds.
	delegateAttentionRefusedBinding = "binding"
	// delegateAttentionRefusedRecoveryRequired: the delegate's last
	// generation failed its finish and is held behind the recovery latch.
	delegateAttentionRefusedRecoveryRequired = "recovery_required"
	// delegateAttentionRefusedFinalizing: a finished generation is still
	// finalizing on the delegate's runtime.
	delegateAttentionRefusedFinalizing = "finalizing"
	// delegateAttentionRefusedReservation: a non-attention start is
	// reserved for the delegate (a send), which owns its next generation.
	delegateAttentionRefusedReservation = "reservation"
	// delegateAttentionRefusedStartBlocked: the drive guard refused — the
	// delegate's runtime has a run, drive or finalizer in flight, or worktree
	// disposal holds it.
	delegateAttentionRefusedStartBlocked = "start_blocked"
	// delegateAttentionRefusedFatalRunGated: the delegate's runtime is gated
	// after a failed turn.
	delegateAttentionRefusedFatalRunGated = "fatal_run_gated"
)

// delegateAttentionRefusal is one delegate that owes attention and the guard
// predicate refusing its wake right now.
type delegateAttentionRefusal struct {
	delegateID string
	predicate  string
}

// pendingDelegateAttentionRefusals names every delegate that owes attention
// whose wake a guard predicate refuses, so the drive can warn which predicate
// holds each one (#6330). States that are deliberate or self-consuming are
// not refusals: a run still open is presenting what it owes, a closing,
// stopping, parked (the undeliverable warning already said so) or reclaimed
// delegate is owned by its teardown or escalation (which says so in its own
// warning), and an ancestor chain that is not restorable yet is a transitive
// wait. The caller holds no lock.
func (c *delegateTreeController) pendingDelegateAttentionRefusals() []delegateAttentionRefusal {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	refusals := make([]delegateAttentionRefusal, 0, len(c.durable))
	for delegateID, aggregate := range c.durable {
		if aggregate == nil || len(c.delegateAttentionUnheldIDsLocked(delegateID)) == 0 {
			continue
		}
		if state := c.attention[delegateID]; state != nil && state.parked {
			continue
		}
		if predicate := c.delegateAttentionRefusalLocked(delegateID); predicate != "" {
			refusals = append(refusals, delegateAttentionRefusal{delegateID: delegateID, predicate: predicate})
		}
	}
	slices.SortFunc(refusals, func(a, b delegateAttentionRefusal) int { return cmp.Compare(a.delegateID, b.delegateID) })
	return refusals
}

// delegateAttentionRefusalLocked names the guard predicate refusing
// delegateID's attention wake eligibility right now — one of the
// delegateAttentionRefused* tokens, or empty when nothing holds the wake. The
// deliberate silences: an eligible delegate (the leading check pins this
// classifier to delegateAttentionWakeEligibleLocked, so a guard later added
// there cannot leave a state this one warns about), a run still open that is
// presenting what it owes, a delegate owned by its teardown or escalation (a
// closing, stopping or reclaimed one — their own paths report), a delegate
// with neither a durable aggregate nor a live runtime (the post-restart
// window before generation recovery rebuilds them, a transitive wait), and a
// delegate the drive parked (the undeliverable warning already said so). The
// caller holds c.mu.
func (c *delegateTreeController) delegateAttentionRefusalLocked(delegateID string) string {
	if c.delegateAttentionWakeEligibleLocked(delegateID) {
		return ""
	}
	aggregate := c.durable[delegateID]
	if aggregate == nil {
		return ""
	}
	live := c.live[delegateID]
	// A recovery latched below keeps its refusal visible even in states that
	// otherwise read as teardown or a consuming run: the durable generation
	// never settled, so nothing else will ever present the owed attention.
	recovery := live != nil && live.recoveryRequired
	if c.closing || aggregate.PendingStopSeq != 0 || !aggregate.Resumable || aggregate.Phase == delegatestore.PhaseClosed || aggregate.Phase == delegatestore.PhaseStopping || c.reclamationCoversLocked(delegateID) {
		if recovery {
			return delegateAttentionRefusedRecoveryRequired
		}
		return ""
	}
	if live != nil && live.binding != nil {
		if aggregate.CurrentRunOpen && !recovery {
			// An open run presents what it owes in its own requests.
			return ""
		}
		return delegateAttentionRefusedBinding
	}
	if recovery {
		return delegateAttentionRefusedRecoveryRequired
	}
	if c.finalizingLocked(delegateID) != nil || c.handingOffWatchesLocked(delegateID) {
		return delegateAttentionRefusedFinalizing
	}
	if record := c.reservationForDelegateLocked(delegateID); record != nil && record.trigger != delegatestore.TriggerAttention {
		return delegateAttentionRefusedReservation
	}
	// Nothing holds the wake: the delegate is idle and restorable, so the
	// drive selects it, or its teardown or escalation owns the attention.
	return ""
}

// hasRunnableDelegateAttention reports whether the root driver has actionable
// attention work: a wake it may commit, or attention it must escalate because
// a permanently closed ancestor fences the wake off forever. Attention parked
// under a transient ancestor stop, or under an ancestor chain its restore
// cannot make resident yet, is pending, not runnable.
func (c *delegateTreeController) hasRunnableDelegateAttention() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for delegateID, aggregate := range c.durable {
		if aggregate == nil || len(c.delegateAttentionUnheldIDsLocked(delegateID)) == 0 || !c.delegateAttentionWakeEligibleLocked(delegateID) {
			continue
		}
		// Attention a closed ancestor fenced off is the escalation's work,
		// parked or not.
		if _, closedAncestorID := c.attentionWakeAncestorGateLocked(delegateID); closedAncestorID != "" {
			return true
		}
		if c.coldRestoreDriveCandidateLocked(delegateID) {
			return true
		}
	}
	return false
}

func (c *delegateTreeController) retryDelegateAttentionLater() {
	if c == nil {
		return
	}
	c.mu.Lock()
	root := c.rootRuntime
	c.mu.Unlock()
	if root != nil {
		root.scheduleDelegateAttentionRetry()
	}
}

// selectDelegateAttentionWake is the wake driver's selection: it returns the
// next eligible delegate with pending attention and takes this pass's hold
// in one critical section, so no release claim can slip between selection
// and hold. The pass MUST release the hold on every exit; overlapping passes
// each hold their own reference.
func (c *delegateTreeController) selectDelegateAttentionWake() (string, string, bool) {
	if c == nil {
		return "", "", false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	delegateID, attentionID, pending := c.nextIdleDelegateAttentionLocked()
	if !pending {
		return "", "", false
	}
	// Taking its turn sends the delegate to the back of the line, whatever
	// this pass then does with it.
	c.attentionDriveSeq++
	c.attentionStateLocked(delegateID).driveTurn = c.attentionDriveSeq
	c.holdAttentionRestoreLocked(delegateID)
	return delegateID, attentionID, true
}

// attentionWakeAncestorGateLocked is the ancestor side of an attention wake,
// shared by every wake-cache scan so the runnable check, selection, and
// escalation cannot disagree. ready means no ancestor fences the wake and the
// cold restore can make the owner chain resident; closedAncestorID names a
// permanently closed ancestor, whose fence escalates rather than waits.
func (c *delegateTreeController) attentionWakeAncestorGateLocked(delegateID string) (ready bool, closedAncestorID string) {
	parentID := c.durable[delegateID].Descriptor.ParentDelegateID
	blocked, closedAncestorID := c.ancestorFenceLocked(parentID)
	return !blocked && c.ancestorChainRestorableLocked(parentID), closedAncestorID
}

// coldRestoreDriveCandidateLocked reports whether the attention drive may
// cold-restore delegateID to deliver its wake-eligible attention: the drive
// has not parked it and the ancestor gate is ready. The park stops this
// drive's cold restores of a delegate that could not be restored or handed
// over, and only that: its own live runtime can still reserve its attention
// (ReserveAttention), and the fenced escalation still reaches it.
func (c *delegateTreeController) coldRestoreDriveCandidateLocked(delegateID string) bool {
	if state := c.attention[delegateID]; state != nil && state.parked {
		return false
	}
	ready, _ := c.attentionWakeAncestorGateLocked(delegateID)
	return ready
}

// ancestorChainRestorableLocked reports whether a child's cold restore can
// make its owner chain resident: walking up from parentID, each ancestor is
// either resident already or idle and restorable, the two conditions the
// restore itself applies (restoreColdDelegateOwnerRuntime). A running
// ancestor with no resident runtime (after a restart, until its generation
// is recovered) fails every restore beneath it target_busy, so its
// descendants wait rather than being selected pass after pass.
func (c *delegateTreeController) ancestorChainRestorableLocked(parentID string) bool {
	for ancestorID := parentID; ancestorID != ""; ancestorID = c.durable[ancestorID].Descriptor.ParentDelegateID {
		if c.residentDelegateRuntimeLocked(ancestorID) != nil {
			return true
		}
		if !c.idleRestorableLocked(ancestorID) {
			return false
		}
	}
	return true
}

func (c *delegateTreeController) nextIdleDelegateAttentionLocked() (string, string, bool) {
	delegateIDs := make([]string, 0, len(c.durable))
	for delegateID, aggregate := range c.durable {
		if aggregate == nil || len(c.delegateAttentionUnheldIDsLocked(delegateID)) == 0 || !c.delegateAttentionWakeEligibleLocked(delegateID) {
			continue
		}
		if !c.coldRestoreDriveCandidateLocked(delegateID) {
			continue
		}
		delegateIDs = append(delegateIDs, delegateID)
	}
	if len(delegateIDs) == 0 {
		return "", "", false
	}
	// Turns: a delegate the drive has not picked yet first, in id order,
	// then the one it picked longest ago. One delegate that can't be restored,
	// or whose drive keeps declining, must not hold every sibling back.
	delegateID := slices.MinFunc(delegateIDs, func(left, right string) int {
		return cmp.Or(cmp.Compare(c.attentionDriveTurnLocked(left), c.attentionDriveTurnLocked(right)), cmp.Compare(left, right))
	})
	rows := c.durable[delegateID].PendingAttention
	attentionIDs := make([]string, 0, len(rows))
	for _, row := range rows {
		if row.HeldThrough == 0 {
			attentionIDs = append(attentionIDs, row.AttentionID)
		}
	}
	slices.Sort(attentionIDs)
	return delegateID, attentionIDs[0], true
}

// attentionDriveTurnLocked is the delegate's last drive turn, zero before its
// first selection.
func (c *delegateTreeController) attentionDriveTurnLocked(delegateID string) uint64 {
	if state := c.attention[delegateID]; state != nil {
		return state.driveTurn
	}
	return 0
}

// delegateFencedAttentionEscalation is one delegate's pending attention that a
// permanently closed ancestor fences off forever. The root transfers each
// message to itself under the original identity and resolves the source.
type delegateFencedAttentionEscalation struct {
	delegateID    string
	transcriptRef string
	attentionIDs  []string
	runtime       *Session
	// parked: the drive gave up on this delegate, and its hand-over failed
	// once already. Its escalation reads the transcript strictly, so a
	// missing one keeps the attention owed instead of forgetting it.
	parked bool
}

// permanentlyFencedDelegateAttention lists pending attention wakes whose
// target sits under an ancestor that can never become resumable again. No
// generation can ever deliver them, so the root escalates and resolves them
// instead of retrying forever. Delegates that are not wake-eligible (in-flight
// generation, reservation, recovery, reclamation) are skipped and picked up on
// a later pass.
func (c *delegateTreeController) permanentlyFencedDelegateAttention() []delegateFencedAttentionEscalation {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	plans := make([]delegateFencedAttentionEscalation, 0)
	for delegateID, aggregate := range c.durable {
		if aggregate == nil || len(c.delegateAttentionUnheldIDsLocked(delegateID)) == 0 || !c.delegateAttentionWakeEligibleLocked(delegateID) {
			continue
		}
		if _, closedAncestorID := c.attentionWakeAncestorGateLocked(delegateID); closedAncestorID == "" {
			continue
		}
		plan := c.escalationPlanLocked(delegateID, aggregate, c.delegateAttentionWakeIDsLocked(delegateID))
		if state := c.attention[delegateID]; state != nil {
			plan.parked = state.parked
		}
		plans = append(plans, plan)
	}
	slices.SortFunc(plans, func(a, b delegateFencedAttentionEscalation) int { return cmp.Compare(a.delegateID, b.delegateID) })
	return plans
}

func (c *delegateTreeController) forgetDelegateAttention(delegateID string, attentionIDs ...string) error {
	return c.forgetDelegateAttentionCauses(false, delegateID, attentionIDs...)
}

// forgetTransferredDelegateAttention resolves a row whose message has been
// handed to the root under the same attention identity. The cause stays in the
// registry for the root's receiving turn; the root's own resolution forgets it.
func (c *delegateTreeController) forgetTransferredDelegateAttention(delegateID, attentionID string) error {
	return c.forgetDelegateAttentionCauses(true, delegateID, attentionID)
}

func (c *delegateTreeController) forgetDelegateAttentionCauses(keepCauses bool, delegateID string, attentionIDs ...string) error {
	defer c.retirementChanged()
	if c == nil {
		return nil
	}
	c.mu.Lock()
	wasNeeding := false
	if aggregate := c.durable[delegateID]; aggregate != nil {
		wasNeeding = aggregate.NeedsAttention
	}
	ids := make(map[string]struct{}, len(attentionIDs))
	for _, attentionID := range attentionIDs {
		if attentionID != "" {
			ids[attentionID] = struct{}{}
		}
	}
	err := c.appendAttentionResolvedLocked(delegateID, ids, keepCauses)
	var plan delegateUpdatePlan
	publish := false
	if err == nil && wasNeeding {
		if aggregate := c.durable[delegateID]; aggregate != nil && !aggregate.NeedsAttention {
			plan = c.capturedPlanLocked(delegateID)
			publish = true
		}
	}
	c.mu.Unlock()
	if publish {
		c.emitDelegateUpdate(plan)
	}
	return err
}

// holdDelegateAttention stamps a user-stop quiet on one queued row in the same
// store Apply that recomputes NeedsAttention, exactly as forgetDelegateAttention
// resolves a row. A held row stays durably pending but stops counting as a
// runnable wake, so the delegate retires cleanly instead of looping on a report
// its stop deliberately withheld. A generation of zero is a no-op: the store
// rejects it, because every hold must name the settled generation it stands for.
func (c *delegateTreeController) holdDelegateAttention(delegateID, attentionID string, generation uint64) error {
	defer c.retirementChanged()
	if c == nil || delegateID == "" || attentionID == "" || generation == 0 {
		return nil
	}
	c.mu.Lock()
	wasNeeding := false
	if aggregate := c.durable[delegateID]; aggregate != nil {
		wasNeeding = aggregate.NeedsAttention
	}
	event := delegatestore.Event{
		Kind:       delegatestore.EventDelegateAttentionHeld,
		DelegateID: delegateID,
		AttentionHeld: &delegatestore.AttentionHeld{
			AttentionID: attentionID,
			Generation:  generation,
		},
	}
	_, err := c.appendLocked(event)
	var plan delegateUpdatePlan
	publish := false
	if err == nil && wasNeeding {
		if aggregate := c.durable[delegateID]; aggregate != nil && !aggregate.NeedsAttention {
			plan = c.capturedPlanLocked(delegateID)
			publish = true
		}
	}
	c.mu.Unlock()
	if publish {
		c.emitDelegateUpdate(plan)
	}
	return err
}

// holdAttentionRestoreLocked marks delegateID as owned by an attention wake
// pass: its runtime was restored cold and the pass is between that restore and
// its reservation decision. Release claims must not reap the runtime inside
// that span, because the reservation would commit against a husk and the wake
// retry would pay a second cold restore. The pass releases the hold at exit,
// whichever way it decides. Holds count, so overlapping wake passes each keep
// their own reference and one pass's exit cannot drop another's hold. Callers
// must hold c.mu.
func (c *delegateTreeController) holdAttentionRestoreLocked(delegateID string) {
	if c.attentionRestoreHolds == nil {
		c.attentionRestoreHolds = make(map[string]int)
	}
	c.attentionRestoreHolds[delegateID]++
}

// releaseAttentionRestoreHold drops this wake pass's hold. Releasing an
// unheld delegate is a no-op, so a declined or failed pass cannot leak the
// hold by clearing twice or out of order, and the last reference out clears
// the delegate for claims again.
func (c *delegateTreeController) releaseAttentionRestoreHold(delegateID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	releaseCountedLocked(c.attentionRestoreHolds, delegateID)
}

// attentionRestoreHeldLocked reports whether an attention wake pass holds
// delegateID between its cold restore and its reservation decision. Callers
// must hold c.mu.
func (c *delegateTreeController) attentionRestoreHeldLocked(delegateID string) bool {
	return c.attentionRestoreHolds[delegateID] > 0
}

// armColdDelegateAttention admits a wake only after re-folding the exact cold
// receiver transcript. It publishes directly into the controller's one
// unresolved-ID set; the caller retains responsibility for retrying a failed
// transcript read.
func (c *delegateTreeController) armColdDelegateAttention(delegateID, attentionID string) error {
	release, err := c.beginRetirementMutation()
	if err != nil {
		return err
	}
	defer release()
	armed, err := c.armColdDelegateAttentionOnce(delegateID, attentionID)
	c.mu.Lock()
	root := c.rootRuntime
	c.mu.Unlock()
	if err == nil && armed && root != nil {
		root.notify()
	}
	return err
}

func (c *delegateTreeController) armColdDelegateAttentionOnce(delegateID, attentionID string) (bool, error) {
	if c == nil || delegateID == "" || attentionID == "" {
		return false, errors.New("cold delegate attention identity is incomplete")
	}
	release, err := c.beginRetirementMutation()
	if err != nil {
		return false, err
	}
	defer release()
	c.mu.Lock()
	aggregate := c.durable[delegateID]
	stateDir := c.stateDir
	transcriptRef := ""
	if aggregate != nil {
		transcriptRef = aggregate.Descriptor.TranscriptRef
	}
	c.mu.Unlock()
	if transcriptRef == "" {
		return false, errDelegateNotControllable
	}
	path, sessionID, err := delivery.DelegateTranscriptPathFromRef(stateDir, transcriptRef)
	if err != nil {
		return false, err
	}
	ids, err := attentionReader.Pending(path, sessionID)
	if err != nil {
		return false, err
	}
	if !slices.Contains(ids, attentionID) {
		return false, nil
	}
	return c.openDelegateAttention(delegateID, attentionID)
}

func (c *delegateTreeController) idleDelegateRestoreCommit(delegateID string) (delegateStartCommit, string, error) {
	if c == nil || delegateID == "" {
		return delegateStartCommit{}, "", errDelegateNotControllable
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.idleRestorableLocked(delegateID) {
		return delegateStartCommit{}, "", errDelegateTargetBusy
	}
	aggregate := c.durable[delegateID]
	if c.laneHandoffCoversLocked(delegateID) {
		return delegateStartCommit{}, "", errDelegateTargetBusy
	}
	// The cold path never runs CommitStart, so it owns the ancestor check the
	// ordinary start paths get at commit: a closed ancestor must not be revived
	// into a lane that was already handed off.
	if blocked, _ := c.ancestorFenceLocked(aggregate.Descriptor.ParentDelegateID); blocked {
		return delegateStartCommit{}, "", errDelegateTargetBusy
	}
	descriptor := cloneDelegateStartDescriptor(aggregate.Descriptor)
	worktreePath := ""
	if descriptor.Isolation == "worktree" {
		worktreePath = descriptor.WorkingDir
	}
	return delegateStartCommit{
		lease:          delegateLease{delegateID: delegateID, generation: aggregate.Generation},
		ctx:            context.Background(),
		descriptor:     descriptor,
		transcriptPath: schema.SessionTranscriptPath(c.stateDir, descriptor.ChildSessionID),
		worktreePath:   worktreePath,
	}, descriptor.ParentDelegateID, nil
}

func (c *delegateTreeController) residentDelegateRuntime(delegateID string) *Session {
	if c == nil || delegateID == "" {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.residentDelegateRuntimeLocked(delegateID)
}

// residentDelegateRuntimeLocked is delegateID's live runtime when it is
// resident and neither closed nor stopping, else nil.
func (c *delegateTreeController) residentDelegateRuntimeLocked(delegateID string) *Session {
	aggregate := c.durable[delegateID]
	live := c.live[delegateID]
	if aggregate == nil || aggregate.Phase == delegatestore.PhaseClosed || aggregate.PendingStopSeq != 0 || live == nil {
		return nil
	}
	return live.runtime
}

// idleRestorableLocked reports whether delegateID can be restored cold for
// an attention wake: idle, resumable, not stopping, not being reclaimed, on
// a controller that is not closing.
func (c *delegateTreeController) idleRestorableLocked(delegateID string) bool {
	aggregate := c.durable[delegateID]
	return !c.closing && aggregate != nil && aggregate.Phase == delegatestore.PhaseIdle && aggregate.Resumable && aggregate.PendingStopSeq == 0 && !c.reclamationCoversLocked(delegateID)
}

// An installation owns admission across manager bind and publication. Its
// creator must release it only after the manager has dropped its owner lock.
type delegateIdleRuntimeInstallation struct {
	controller *delegateTreeController
	delegateID string
	release    func()
}

func (c *delegateTreeController) beginIdleRuntimeInstallation(delegateID string) (*delegateIdleRuntimeInstallation, error) {
	release, err := c.beginRetirementMutation()
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	refused := c.closing || c.laneHandoffCoversLocked(delegateID)
	c.mu.Unlock()
	if refused {
		release()
		return nil, errDelegateTargetBusy
	}
	return &delegateIdleRuntimeInstallation{controller: c, delegateID: delegateID, release: release}, nil
}

func (installation *delegateIdleRuntimeInstallation) attach(runtime *Session) error {
	c, delegateID := installation.controller, installation.delegateID
	if c == nil || runtime == nil || delegateID == "" {
		return errDelegateTargetBusy
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	aggregate := c.durable[delegateID]
	if c.closing || aggregate == nil || aggregate.Phase != delegatestore.PhaseIdle || !aggregate.Resumable || aggregate.PendingStopSeq != 0 || runtime.delegateController != c || runtime.owningDelegateID != delegateID || runtime.ID() != aggregate.Descriptor.ChildSessionID {
		return errDelegateTargetBusy
	}
	if c.laneHandoffCoversLocked(delegateID) {
		return errDelegateTargetBusy
	}
	live := c.live[delegateID]
	if live == nil {
		live = &delegateLiveState{}
		c.live[delegateID] = live
	}
	if live.binding != nil || live.recoveryRequired || live.runtime != nil && live.runtime != runtime {
		return errDelegateTargetBusy
	}
	ownerID, owner, err := c.runtimeOwnerLocked(runtime)
	if err != nil || owner != nil && owner != live || ownerID != "" && ownerID != delegateID {
		return errDelegateTargetBusy
	}
	c.setResidentRuntimeLocked(live, runtime)
	c.evidenceVersion++
	return nil
}

func bindDelegateActivity(child *Session, controller *delegateTreeController, lease delegateLease) {
	if child == nil || controller == nil {
		return
	}
	owner := controller.delegateOwnerRuntime(lease)
	bindDelegateActivityToOwner(child, controller, lease, owner)
}

// parentReportBinding is how a delegate's child reports on the one run its lease
// names. The controller refuses a report whose run is no longer current.
type parentReportBinding struct {
	// activity reports parent-observable progress.
	activity func(phase string)
	// intent states the newest tool-call intent: a stated line, or the explicit
	// empty clear at an execution start. A call stating no intent reports nothing.
	intent func(intent string)
}

func (s *Session) stableJobBinding() *job.StableParent {
	return &job.StableParent{
		Started:  s.managedJobStarted,
		Finished: s.managedJobFinished,
		ArmShellAttention: func(attentionID string, n delivery.JobNotification) error {
			content := s.formatJobNotificationReminder([]deliverableJobNotification{{Notification: n, TerminalGen: n.TerminalGen}})
			if _, err := s.appendDelegateNotificationDurably(attentionID, content); err != nil {
				return err
			}
			return s.armDelegateAttention(attentionID)
		},
		CoversShellAttention: func(delegateID, attentionID string) bool {
			return s.delegateController.delegateAttentionCommittedOrResolved(delegateID, attentionID) ||
				s.hasPresentedAttentionInActiveTurn(attentionID)
		},
		WarnForwardFailure: func(err error) {
			s.emit(delivery.WarningDataFromError("forward stable shell attention acknowledgement", err))
		},
	}
}

// bindDelegateActivityToOwner points child's reports and job events at lease. The
// child may be running a turn, which reads its config without a lock, so binding
// leaves the config alone.
func bindDelegateActivityToOwner(child *Session, controller *delegateTreeController, lease delegateLease, owner *Session) {
	if child == nil || controller == nil {
		return
	}
	var forward func(jobstore.Event) error
	if owner != nil && owner.jobManager != nil {
		forward = owner.jobManager.forwardEvent
	}
	// Both closures bind to this child's own lease, the fence that keeps a
	// descendant's reports off every other row: each child reports to its own
	// delegate id, never its parent's.
	child.parentReports.Store(&parentReportBinding{
		activity: func(phase string) {
			_ = controller.ReportActivityPhase(lease, child.sclock().Now(), phase)
		},
		intent: func(intent string) {
			_ = controller.ReportIntent(lease, child.sclock().Now(), intent)
		},
	})
	child.mu.Lock()
	jm := child.jobManager
	child.mu.Unlock()
	if jm != nil {
		jm.bindDelegateParent(controller, lease.delegateID, controller.shellAdmission(lease), forward, child.stableJobBinding())
	}
}

func (s *Session) driveDelegateAttention(sub *subagent) bool {
	if s == nil || sub == nil || sub.sess == nil || sub.sess.owningDelegateID == "" || s.delegateController == nil || sub.sess.delegateController != s.delegateController {
		return false
	}
	// A row a settled request already presented whose resolution append failed
	// must leave the queue before any drive may select this delegate again: the
	// model read it, so the only work left is the retried resolution.
	if err := sub.sess.flushAwaitingDelegateAttentionResolutions(); err != nil {
		sub.sess.warnDelegateAttentionFailed(delegateAttentionResolveLabel, sub.sess.owningDelegateID, err)
		s.delegateController.retryDelegateAttentionLater()
		return true
	}
	ids, err := sub.sess.automaticDelegateAttentionIDs()
	if err != nil {
		s.emit(delivery.WarningDataFromError("inspect delegate attention", err))
		return true
	}
	if len(ids) == 0 {
		// The durable queue holds no unheld row, so this delegate owes no
		// attention a drive could present. Let the notification drive proceed.
		return false
	}
	if observer := s.cfg.testOnly.delegateAttentionBeforeDriveClaim; observer != nil {
		observer(sub)
	}
	// Claim the child for the WHOLE start, not just for this check. Everything
	// between here and launchAcceptedDelegateAttention is durable work
	// (ReserveAttention, CommitStart, the delegate update emit), and the run
	// goroutine only sets
	// running at the far end of it. Without the claim a wake-edge drive landing
	// in that gap reads an idle child: the reservation is already consumed and
	// the attention is no longer pending, so driveDelegateAttention itself
	// declines, and driveChildIfNotStopGated falls through to
	// driveSubagentNotificationTurn, which starts a second, UNLEASED turn on the
	// session this generation is about to run. The two turns then share one
	// drain ladder and the unleased one can pop the run's follow-up, leaving the
	// generation to settle attention-only instead of report-required. The claim
	// is the drive flag every other guard already reads, and it is handed over
	// under the same sub.mu hold that sets running.
	sub.mu.Lock()
	// childCommittedSendStart is consulted here, at the decision point, so every
	// path into the attention drive is gated at the depth the decision is made
	// rather than relying on each caller to remember (#940).
	// drivePendingDelegateAttention reaches this primitive directly with no
	// caller-side gate.
	// startBlockedLocked is the shared drive-guard predicate delegate_send reads
	// through takeSendDriveGuard, so the two busy lists cannot drift. The
	// attention-only extras are layered on top.
	blocked := sub.startBlockedLocked() || sub.closed || sub.fatalRunGated || s.childCommittedSend.held(sub.sess.id)
	// Only the strand-shaped holds name a predicate in the refusal warning
	// (#6330): a busy run, a concurrent drive claim or a disposal gate is
	// presenting or about to present the attention itself, and a closed child
	// or a committed send leaves the resolution to its teardown or reply, so
	// warning on those healthy shapes would bury the strand signal in noise.
	// The holds that strand a lane are a finalizing runtime — its drain takes
	// no turn for a report — and the fatal-run gate.
	refusal := ""
	switch {
	case sub.fatalRunGated:
		refusal = delegateAttentionRefusedFatalRunGated
	case sub.finalizing:
		refusal = delegateAttentionRefusedStartBlocked
	}
	if blocked && sub.driving {
		sub.attentionDriveRefused = true
	}
	if !blocked {
		sub.driving = true
	}
	sub.mu.Unlock()
	if blocked {
		if refusal != "" {
			s.warnDelegateAttentionRefused(sub.sess.owningDelegateID, refusal)
		}
		return true
	}
	launched := false
	defer func() {
		if launched {
			return
		}
		if observer := s.cfg.testOnly.delegateAttentionBeforeGuardRelease; observer != nil {
			observer(sub)
		}
		// The re-drive re-drives again only if a drive is refused on its own
		// guard, so one that keeps losing stops (#3723).
		if releaseDriveGuard(sub) {
			s.redriveLiveChild(sub.sess.id)
		}
	}()
	s.mu.Lock()
	closed := s.closingOrClosedLocked()
	s.mu.Unlock()
	// A shutdown cancels the context the whole tree lives under before it marks
	// any session closing. A run started then ends unread, and its end would
	// drive the same row again: the row stays queued for the close to settle.
	if closed || sub.sess.sessionContext().Err() != nil {
		return true
	}
	// The first read precedes the child claim. Another drive may present and
	// finish that attention generation before this drive takes the claim, so
	// select again while the claim fences every competing drive. The durable
	// queue is the authority: a row another generation consumed is simply
	// gone.
	pending, err := sub.sess.automaticDelegateAttentionIDs()
	if err != nil {
		s.emit(delivery.WarningDataFromError("inspect delegate attention", err))
		return true
	}
	if len(pending) == 0 {
		return false
	}
	ids = pending
	reservation, err := s.delegateController.ReserveAttention(sub.sess, ids[0])
	if err != nil {
		if !errors.Is(err, errDelegateTargetBusy) && !errors.Is(err, errTreeAtCapacity) {
			s.emit(delivery.WarningDataFromError("reserve delegate attention", err))
		}
		s.delegateController.retryDelegateAttentionLater()
		return true
	}
	var commitErr error
	// The seam is runtime-mutable through updateSessionTestConfig, so its
	// read shares the setter's session mutex — the convention every
	// mid-run-mutable test seam follows.
	s.mu.Lock()
	fault := s.cfg.testOnly.delegateAttentionCommitStartFault
	s.mu.Unlock()
	if fault != nil {
		// A test seam, nil in production: its error stands in for a commit the
		// controller refused, so the recovery arms below can be pinned without
		// racing a real refusal. The common failure branch below aborts the
		// start, which is a no-op for a reservation the refusal already
		// released.
		commitErr = fault()
	}
	var started delegateStartCommit
	if commitErr == nil {
		started, commitErr = s.delegateController.CommitStart(reservation)
	}
	if commitErr != nil {
		s.emit(delivery.WarningDataFromError("commit delegate attention", commitErr))
		// The trigger was never consumed, so there is nothing to reopen: the
		// row is still durably queued and the next drive selects it again. A
		// busy commit already released the reservation; an append failure kept
		// it, so abort it here either way.
		_ = s.delegateController.AbortStart(reservation)
		s.delegateController.retryDelegateAttentionLater()
		return true
	}
	if observer := s.cfg.testOnly.delegateAttentionStartCommitted; observer != nil {
		observer(sub)
	}
	s.delegateController.emitDelegateUpdate(started.plan)
	// The generation carries ids[0]. Latch it so the fold keeps its turn and
	// the exit rule can name it; the row itself stays durably queued until a
	// settled request presents it.
	sub.sess.holdAcceptedTrigger(ids[0])
	launchErr := s.launchAcceptedDelegateAttention(sub, started)
	launched = launchErr == nil
	if launchErr == nil {
		// The generation owns the attention now, so this delegate's refusal
		// episode ends: a later refusal warns afresh under its own predicate.
		s.delegateAttentionWarningResolved(delegateAttentionDriveLabel, sub.sess.owningDelegateID)
	}
	if launchErr != nil {
		// FinishGeneration, not FailCommittedRestart: an attention
		// generation's binding is born ready, and FailCommittedRestart refuses
		// ready bindings — its cleanup would no-op and leave the delegate
		// running in the controller's live state forever, ineligible for every
		// later start. The launch refused after the commit, so the generation
		// is failed the way a finished run is settled, quiescence report
		// included, or the delegate stays refused as still finalizing.
		failed := subagentFinalize{
			finish:    delegatePermanentStartFailure(launchErr, "launch_failed"),
			lease:     started.lease,
			stableRun: true,
		}
		failed.finish.endedAt = sub.sess.sclock().Now()
		finishErr := sub.settleRun(failed)
		s.emit(delivery.WarningDataFromError("launch delegate attention", errors.Join(launchErr, finishErr)))
		// The run never started, so no request presented the trigger. Drop the
		// latch and leave the row durably queued for the next drive.
		sub.sess.clearAcceptedDelegateTrigger()
		if s.delegateController.finalizationRetryOwed(started.lease, finishErr) {
			sub.scheduleFinalizationRetry(failed, backoff.InitialDelay)
		}
		s.delegateController.retryDelegateAttentionLater()
	}
	return true
}

func (s *Session) launchAcceptedDelegateAttention(sub *subagent, started delegateStartCommit) error {
	if s == nil || sub == nil || sub.sess == nil || s.delegateController == nil {
		return errDelegateDeliveryReceiverUnavailable
	}
	if err := s.reviveValidateIsolationLane(started); err != nil {
		// The refused lane strands the attention this drive owed exactly as
		// a refused notification drive strands its pending: without the
		// stamp every later drive retries the revalidation and the drain
		// counts the owed attention as live deliverable work. A later revive
		// that revalidates the lane successfully clears it.
		s.recordDrainAbandonedChildOnLaneRefusal(sub, "its lane failed revalidation before an attention launch")
		return err
	}
	s.mu.Lock()
	if s.closingOrClosedLocked() {
		s.mu.Unlock()
		return errors.New("delegate attention owner is closed")
	}
	s.sendersWG.Add(1)
	s.mu.Unlock()
	runCtx, runCancel := context.WithCancel(started.ctx)
	runCtx = context.WithValue(runCtx, delegateRunLeaseContextKey{}, started.lease)
	runCtx = context.WithValue(runCtx, delegateAttentionRunContextKey{}, struct{}{})
	sub.mu.Lock()
	sub.fatalRunGated = false
	resetSubagentForRunLocked(sub, runCancel, started.startedAt)
	// Hand the start claim over to the run under one hold, so the child never
	// reads idle between the committed start and the run that owns it. The
	// clear is unconditional: the owed-attention bootstrap reaches here
	// without having taken the claim, and clearing a flag it never set is
	// harmless because running is already true under this same hold.
	sub.driving = false
	sub.mu.Unlock()
	bindDelegateActivity(sub.sess, s.delegateController, started.lease)
	s.launchSubagentRun(runCtx, sub, runCancel, "", descriptorProvenance(started.descriptor))
	s.startDelegateQuietWatchdog(started.ctx, started.lease)
	return nil
}

func (s *Session) restoreColdDelegateAttentionRuntime(delegateID string, gates ...*owedBootstrapRestore) (*Session, *subagent, error) {
	if s == nil || s.delegateController == nil || delegateID == "" {
		return nil, nil, errors.New("cold delegate attention restore identity is incomplete")
	}
	retirementRelease, retirementErr := s.beginRetirementMutation("delegate")
	if retirementErr != nil {
		return nil, nil, retirementErr
	}
	defer retirementRelease()
	// Hold the restore window from before the commit through installation, so a
	// lane handoff starting in this span refuses instead of tearing the lane down
	// under the runtime being installed.
	if err := s.delegateController.beginLaneRestore(delegateID); err != nil {
		return nil, nil, err
	}
	defer s.delegateController.endLaneRestore(delegateID)
	started, parentID, err := s.delegateController.idleDelegateRestoreCommit(delegateID)
	if err != nil {
		return nil, nil, err
	}
	if observer := s.delegateRestoreAfterCommit; observer != nil {
		observer(delegateID)
	}
	owner, err := s.restoreColdDelegateOwnerRuntime(parentID, gates...)
	if err != nil {
		return nil, nil, err
	}

	sub, err := s.reconstructDelegateAttentionRuntime(owner, started, delegateRuntimeAttachIdle, gates...)
	return owner, sub, err
}

func (s *Session) reconstructDelegateAttentionRuntime(owner *Session, started delegateStartCommit, mode delegateRuntimeAttachMode, gates ...*owedBootstrapRestore) (*subagent, error) {
	runtime := delegateRuntime{owner: owner}
	sub, restored, finishRestore, err := runtime.restoreIdleForSend(started)
	if err != nil {
		finishRestore(nil, err)
		return nil, err
	}
	if sub == nil || sub.sess == nil {
		err = errors.New("delegate attention runtime is unavailable")
		finishRestore(nil, err)
		return nil, err
	}
	var installation *delegateIdleRuntimeInstallation
	if mode == delegateRuntimeAttachIdle {
		installation, err = s.delegateController.beginIdleRuntimeInstallation(started.lease.delegateID)
		if err != nil {
			if restored {
				sub.sess.discardRestoredCandidate()
			}
			finishRestore(nil, err)
			return nil, err
		}
		defer installation.release()
	}
	attach := func(selected *subagent) error {
		switch mode {
		case delegateRuntimeAttachIdle:
			return installation.attach(selected.sess)
		case delegateRuntimeAttachStarted:
			return s.delegateController.AttachRuntime(started.lease, selected.sess)
		default:
			return errDelegateTargetBusy
		}
	}
	if restored {
		candidate := sub
		// Bind before admission: once admitted, a wake can start the child's
		// next generation, whose lease a later bind would replace. A resident
		// child keeps the binding of its last start for the same reason.
		bindDelegateActivityToOwner(candidate.sess, s.delegateController, started.lease, owner)
		tracked, inserted, trackErr := owner.subagents.admitReconstructed(candidate, attach)
		if trackErr != nil {
			candidate.sess.discardRestoredCandidate()
			finishRestore(nil, trackErr)
			return nil, trackErr
		}
		if !inserted {
			candidate.sess.discardRestoredCandidate()
			sub = tracked
			restored = false
		}
	} else if err := attach(sub); err != nil {
		finishRestore(nil, err)
		return nil, err
	}
	if restored && owner.delegateRestoreBeforeSideEffects != nil {
		owner.delegateRestoreBeforeSideEffects(sub.sess)
	}
	if restored && len(gates) != 0 {
		if err := gates[0].add(owner, sub, started); err != nil {
			finishRestore(nil, err)
			return nil, err
		}
	} else if restored {
		if err := sub.sess.runDeferredRestoreSideEffects(); err != nil {
			sub.sess.emit(delivery.WarningDataFromError("restored delegate side effects incomplete", err))
		}
	}
	finishRestore(sub, nil)
	return sub, nil
}
func (s *Session) restoreColdDelegateOwnerRuntime(parentID string, gates ...*owedBootstrapRestore) (*Session, error) {
	if parentID == "" {
		return s, nil
	}
	if resident := s.delegateController.residentDelegateRuntime(parentID); resident != nil {
		return resident, nil
	}
	_, parent, err := s.restoreColdDelegateAttentionRuntime(parentID, gates...)
	if err != nil {
		return nil, err
	}
	if parent == nil || parent.sess == nil {
		return nil, errors.New("cold delegate attention parent runtime is unavailable")
	}
	return parent.sess, nil
}

func (s *Session) drivePendingDelegateAttention() bool {
	if s == nil || s.delegateController == nil || !s.isRootDelegateAttentionReceiver() {
		return false
	}
	s.forgetSettledDelegateAttentionWarnings()
	escalated := s.escalateUnreachableDelegateAttention()
	// Every wake this pass cannot drive says which guard predicate holds it
	// (#6330): a refusal here used to be silent, so a stranded lane was
	// indistinguishable from a quiet one.
	for _, refusal := range s.delegateController.pendingDelegateAttentionRefusals() {
		s.warnDelegateAttentionRefused(refusal.delegateID, refusal.predicate)
	}
	delegateID, _, pending := s.delegateController.selectDelegateAttentionWake()
	if !pending {
		return escalated
	}
	// The selection already took this pass's hold under the controller lock,
	// closing the selection-to-hold gap a release claim could slip through.
	// The defer releases it on every pass exit — reservation committed or
	// drive declined — so it can never pin the runtime warm, and overlapping
	// passes each keep their own reference.
	defer s.delegateController.releaseAttentionRestoreHold(delegateID)
	owner, sub, err := s.restoreColdDelegateAttentionRuntime(delegateID)
	if err != nil {
		s.warnDelegateAttentionFailed(delegateAttentionRestoreLabel, delegateID, err)
		if errors.Is(err, errDelegateLaneHeld) {
			// The refusal happened before any launch ran, so no launch-side stamp
			// marks this delegate: a cold runtime in particular has no child to
			// stamp. Keep the owed row for the paced retry but out of the drain's
			// quiescence scans, which would otherwise wait on a lane another
			// session holds forever. A later restore that revalidates the lane
			// clears the quiet (reviveValidateIsolationLane).
			s.delegateController.quietLaneHeldAttention(delegateID)
		}
		s.countDelegateAttentionRestoreFailure(delegateID, err)
		s.scheduleDelegateAttentionRetry()
		return true
	}
	s.delegateController.delegateAttentionRestored(delegateID)
	s.delegateAttentionWarningResolved(delegateAttentionRestoreLabel, delegateID)
	if hook := s.cfg.testOnly.afterDelegateAttentionRestore; hook != nil {
		hook(delegateID, sub)
	}
	owner.driveDelegateAttention(sub)
	if s.delegateController.hasPendingDelegateAttention() {
		s.scheduleDelegateAttentionRetry()
	} else {
		s.resetDelegateAttentionRetry()
	}
	return true
}

// isTransientStartFailure reports whether a delegate start or restore failed
// for a reason that clears on its own: the target was busy (a race with a
// reservation, a stop or a reclamation), retirement had closed admission, or
// another session holds the delegate's isolation lane and may give it back.
// Those are retried as they stand. Any other failure is permanent for the
// purposes of giving up: the attention drive counts it toward handing the
// attention to the root.
func isTransientStartFailure(err error) bool {
	return errors.Is(err, errDelegateTargetBusy) ||
		errors.Is(err, ErrRetirementUnavailable) ||
		errors.Is(err, errDelegateLaneHeld)
}

// errDelegateAttentionSourceMissing marks an escalation that failed because
// the delegate's own transcript, the source of the attention it hands over,
// does not exist.
var errDelegateAttentionSourceMissing = errors.New("delegate attention source transcript missing")

// parkedEscalationStandsDown reports whether a parked delegate's failed
// escalation should wait with it (new attention or a restart) instead of
// re-arming the retry: only when its transcript is gone, which no retry can
// bring back. The delegate already said it is undeliverable. Any other
// failure (appending the hand-over to the root, resolving the source) may
// clear, so it keeps the retry.
func parkedEscalationStandsDown(err error) bool {
	return errors.Is(err, errDelegateAttentionSourceMissing)
}

// escalateUnreachableDelegateAttention transfers permanently fenced wakes to
// the root, preserving identity/content and idempotent crash replay.
func (s *Session) escalateUnreachableDelegateAttention() bool {
	progressed, failed := false, false
	for _, plan := range s.delegateController.permanentlyFencedDelegateAttention() {
		readFold := attentionfold.Read
		if plan.parked {
			readFold = attentionReader.Existing
		}
		if err := s.escalateOneUnreachableDelegateAttention(plan, readFold); err != nil {
			s.warnDelegateAttentionFailed(delegateAttentionEscalateLabel, plan.delegateID, err)
			failed = failed || !plan.parked || !parkedEscalationStandsDown(err)
			continue
		}
		s.delegateAttentionWarningResolved(delegateAttentionEscalateLabel, plan.delegateID)
		progressed = true
	}
	if failed {
		s.scheduleDelegateAttentionRetry()
	} else if progressed {
		s.resetDelegateAttentionRetryDelay()
	}
	return progressed
}

// escalateOneUnreachableDelegateAttention transfers plan's attention to the
// root, reading the source transcript's fold with readFold.
func (s *Session) escalateOneUnreachableDelegateAttention(plan delegateFencedAttentionEscalation, readFold func(path, expectedSessionID string) (attentionfold.Fold, error)) error {
	sourcePath, sourceSessionID, err := delivery.DelegateTranscriptPathFromRef(s.delegateController.stateDir, plan.transcriptRef)
	if err != nil {
		return err
	}
	fold, err := readFold(sourcePath, sourceSessionID)
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%w: %w", errDelegateAttentionSourceMissing, err)
	}
	if err != nil {
		return err
	}
	for _, attentionID := range plan.attentionIDs {
		message, exists := fold.Content[attentionID]
		if _, resolved := fold.Resolutions[attentionID]; resolved || !exists {
			// Already durably resolved (or never durable): only the stale
			// process-local wake remains.
			if err := s.delegateController.forgetDelegateAttention(plan.delegateID, attentionID); err != nil {
				return err
			}
			continue
		}
		if _, err := s.appendDelegateAttentionMessageDurably(attentionID, message); err != nil {
			return err
		}
		if err := s.armDelegateAttention(attentionID); err != nil {
			return err
		}
		// The root's transcript turn above is the hand-over; the source row is
		// resolved in delegatestore alone, so no source transcript marker is
		// written and a cold source needs no writer.
		if err := s.delegateController.forgetTransferredDelegateAttention(plan.delegateID, attentionID); err != nil {
			return err
		}
	}
	return nil
}

// The failing delegate-attention actions the retry loop warns about.
const (
	delegateAttentionRestoreLabel  = "restore delegate attention"
	delegateAttentionEscalateLabel = "escalate unreachable delegate attention"
	delegateAttentionResolveLabel  = "resolve delegate attention"
	// delegateAttentionDriveLabel names the wake the refusal warning reports:
	// the drive that would start the delegate's consumption generation, or
	// the eligibility check that keeps it out of the drive's selection.
	delegateAttentionDriveLabel = "drive delegate attention"
)

// delegateAttentionWarning names one failure episode: an action failing for
// one delegate.
type delegateAttentionWarning struct {
	action     string
	delegateID string
}

// warnDelegateAttentionFailed reports that action failed for delegateID,
// once per failure episode. The drive retries with backoff (up to every 5s)
// for as long as the attention is owed, and one warning per attempt flooded
// the transcript with the same line. It warns again when the error changes,
// and after the episode ends (delegateAttentionWarningResolved, or
// forgetSettledDelegateAttentionWarnings once the attention is no longer
// owed). The message carries the error, bounded (delivery.WarningDataFromError); the
// warning has its own code, so clients show it only at their most detailed
// level; and the daemon log gets the whole error, recoverable wherever the
// transcript hides it.
// recordDelegateAttentionWarningDetail stores detail as key's warned episode
// and reports whether this call says something new — a first warning for the
// episode, or a changed detail — so each warner logs and emits only then.
func (s *Session) recordDelegateAttentionWarningDetail(key delegateAttentionWarning, detail string) bool {
	s.delegateAttentionWarnMu.Lock()
	previous, warned := s.delegateAttentionWarned[key]
	if s.delegateAttentionWarned == nil {
		s.delegateAttentionWarned = make(map[delegateAttentionWarning]string)
	}
	s.delegateAttentionWarned[key] = detail
	s.delegateAttentionWarnMu.Unlock()
	return !warned || previous != detail
}

func (s *Session) warnDelegateAttentionFailed(action, delegateID string, err error) {
	cause := err.Error()
	key := delegateAttentionWarning{action: action, delegateID: delegateID}
	if !s.recordDelegateAttentionWarningDetail(key, cause) {
		return
	}
	slog.Warn("delegate attention failed", "action", action, "session", s.ID(), "delegate", delegateID, "error", cause)
	data := delivery.WarningDataFromError(action, err)
	data.Code = events.WarningCodeDelegateAttentionRestore
	s.emit(data)
}

// delegateAttentionWarningResolved ends action's failure episode for
// delegateID, so the next failure warns again.
func (s *Session) delegateAttentionWarningResolved(action, delegateID string) {
	s.delegateAttentionWarnMu.Lock()
	delete(s.delegateAttentionWarned, delegateAttentionWarning{action: action, delegateID: delegateID})
	s.delegateAttentionWarnMu.Unlock()
}

// warnDelegateAttentionRefused reports that predicate refused one of
// delegateID's attention wakes or drive starts, once per refusal episode. A
// guard that silently refused left a stranded lane indistinguishable from a
// quiet one (#6330), so every refusal says which predicate held the wake: the
// predicate rides the warning's structured RefusedPredicate field (a stable
// token, never prose) beside the delegate it held. The episode ends when the
// delegate no longer owes attention (forgetSettledDelegateAttentionWarnings)
// or the predicate changes, which warns again under the new token. The
// warning has its own code, so clients show it only at their most detailed
// level; the daemon log gets the same facts.
func (s *Session) warnDelegateAttentionRefused(delegateID, predicate string) {
	if predicate == "" {
		return
	}
	key := delegateAttentionWarning{action: delegateAttentionDriveLabel, delegateID: delegateID}
	if !s.recordDelegateAttentionWarningDetail(key, predicate) {
		return
	}
	slog.Warn("delegate attention drive refused", "action", delegateAttentionDriveLabel, "session", s.ID(), "delegate", delegateID, "predicate", predicate)
	// The message names the delegate: clients that render only the warning's
	// text (web and native systemEventWords) would otherwise show one
	// identical line for every delegate the same predicate holds, and the
	// structured fields are the machine contract, not the display.
	s.emit(events.WarningData{
		Message:          delegateAttentionDriveLabel + " refused for delegate " + delegateID + ": " + predicate,
		Source:           "delegate",
		Code:             events.WarningCodeDelegateAttentionDriveRefused,
		DelegateID:       delegateID,
		RefusedPredicate: predicate,
	})
}

// forgetSettledDelegateAttentionWarnings ends the failure episode of every
// delegate that no longer owes attention (delivered, retired, escalated or
// fenced), so attention owed again later warns afresh.
func (s *Session) forgetSettledDelegateAttentionWarnings() {
	s.delegateAttentionWarnMu.Lock()
	defer s.delegateAttentionWarnMu.Unlock()
	for key := range s.delegateAttentionWarned {
		if !s.delegateController.owesDelegateAttention(key.delegateID) {
			delete(s.delegateAttentionWarned, key)
		}
	}
}

// maxDelegateAttentionRestoreFailures is how many consecutive restores of a
// delegate's cold runtime may fail, for a reason that is not transient,
// before the drive stops retrying. It counts attempts, not time: at the
// retry's 5s cap it is about five minutes, but every pass counts, and a
// busy root (deliveries, job events) drives passes sooner, so it can come
// earlier.
const maxDelegateAttentionRestoreFailures = 64

// removedFromSettings reports whether a restore failed because the settings no
// longer hold the delegate's account, or switch its model off. An account that
// is signed out, unreachable or fails to load is still there.
func removedFromSettings(err error) bool {
	return errors.Is(err, registry.ErrUnknownInstance) || errors.Is(err, registry.ErrModelDisabled)
}

// countDelegateAttentionRestoreFailure records a failed restore of
// delegateID's cold runtime and gives up on it at the limit, or at once when
// only a change of the settings could make it succeed. A transient failure
// (isTransientStartFailure) clears on its own and is not counted.
func (s *Session) countDelegateAttentionRestoreFailure(delegateID string, err error) {
	if err == nil || isTransientStartFailure(err) {
		return
	}
	failures := s.delegateController.recordDelegateAttentionRestoreFailure(delegateID)
	if removedFromSettings(err) || failures >= s.delegateAttentionGiveUpAfter() {
		s.giveUpDelegateAttention(delegateID, err)
	}
}

func (s *Session) delegateAttentionGiveUpAfter() int {
	if n := s.cfg.testOnly.delegateAttentionGiveUpAfter; n > 0 {
		return n
	}
	return maxDelegateAttentionRestoreFailures
}

// giveUpDelegateAttention stops retrying delegateID's restore and hands its
// owed attention to the root, the way attention a closed ancestor fences off
// is escalated: the root receives each message under its original identity
// and the source is resolved, so nothing is dropped. When the hand-over
// fails too, the delegate is parked, out of the drive's cold restores until
// new attention arrives or the daemon restarts, and the session says so once
// at every level and in the daemon log.
func (s *Session) giveUpDelegateAttention(delegateID string, restoreErr error) {
	plan, ok := s.delegateController.giveUpAttentionPlan(delegateID)
	if !ok {
		return
	}
	// The fenced escalation's lenient read treats a missing transcript as
	// empty (attention never made durable) and forgets the ids, which here
	// would drop owed attention as though delivered. A delegate whose
	// transcript is gone has nothing to hand over, so the hand-over reads it
	// strictly and a missing transcript fails it, in the same read the
	// transfer uses.
	escalateErr := s.escalateOneUnreachableDelegateAttention(plan, attentionReader.Existing)
	if escalateErr == nil {
		s.delegateController.delegateAttentionRestored(delegateID)
		s.delegateAttentionWarningResolved(delegateAttentionRestoreLabel, delegateID)
		slog.Warn("delegate attention handed to the root after failed restores", "session", s.ID(), "delegate", delegateID, "error", restoreErr.Error())
		return
	}
	// Overlapping passes may both give up; only the one that parks says so.
	if !s.delegateController.parkDelegateAttention(delegateID) {
		return
	}
	slog.Warn("delegate attention undeliverable", "session", s.ID(), "delegate", delegateID, "restore_cause", restoreErr.Error(), "handover_cause", escalateErr.Error())
	data := delivery.WarningDataFromError("Evener stopped trying to deliver a subagent's message until the subagent has something new or Evener restarts: it could not be restored or handed to this session", escalateErr)
	data.Code = events.WarningCodeDelegateAttentionUndeliverable
	data.DelegateID = delegateID
	s.emit(data)
}

type delegateQuietAttentionClaim struct {
	token      uint64
	lease      delegateLease
	sequence   uint64
	activityAt time.Time
	// notifiedAt is the tick instant that admitted this claim; a commit
	// re-baselines the repeat cadence on it so the next wake is one further
	// window out.
	notifiedAt  time.Time
	attentionID string
	content     string
	receiver    *Session
	done        chan struct{}
}

// quietRearmPendingLocked reports whether new activity must re-baseline the
// quiet cadence: a wake was committed, or a first wake's claim is still in
// flight for the current sequence. It is ReportActivityPhase's rearm predicate,
// shared so the controller paths that advance activityAt directly (steer
// persistence) rearm exactly the same way.
func (live *delegateLiveState) quietRearmPendingLocked() bool {
	return live.quietNotified || live.quietClaim != nil && live.quietClaim.sequence == live.quietSequence
}

// rearmQuietCadenceLocked clears a pending quiet wake and advances the stretch
// identity so the next watchdog window is measured from fresh activity and gets
// a fresh attention id. Advancing the sequence is what retires an in-flight
// claim: CompleteQuietAttention rejects it as stale, and without the advance the
// next wake would reuse the consumed id with a newer activity timestamp, which
// folds as a permanent "conflicting content" failure.
func (live *delegateLiveState) rearmQuietCadenceLocked() {
	if !live.quietRearmPendingLocked() {
		return
	}
	live.quietNotified = false
	live.quietNotifiedAt = time.Time{}
	live.quietSequence++
}

func (s *Session) runDelegateQuietWatchdogTick(lease delegateLease, now time.Time) error {
	if s == nil || s.delegateController == nil {
		return errDelegateDeliveryReceiverUnavailable
	}
	claim, err := s.delegateController.BeginQuietAttention(s, lease, now)
	if err != nil || claim == nil {
		return err
	}
	deferred, appendErr := s.appendQuietAttentionAtTurnBoundary(claim.attentionID, claim.content)
	if deferred {
		return s.delegateController.CompleteQuietAttention(claim, false)
	}
	return s.completeQuietWatchdogClaim(claim, appendErr)
}

// completeQuietWatchdogClaim commits an admitted quiet claim after its durable
// append attempt and arms the wake. The append is durable even when completion
// then finds the claim stale, so the wake is armed in that case too: a wake that
// is never armed leaves the durable attention pending with nothing to deliver
// it. armDelegateAttention is idempotent and no-ops when the attention is no
// longer pending, so an identity retired by a covering stop is not resurrected.
func (s *Session) completeQuietWatchdogClaim(claim *delegateQuietAttentionClaim, appendErr error) error {
	completionErr := s.delegateController.CompleteQuietAttention(claim, appendErr == nil)
	if appendErr == nil {
		completionErr = errors.Join(completionErr, s.armDelegateAttention(claim.attentionID))
	}
	return errors.Join(appendErr, completionErr)
}

// delegateQuietWatchEntry is one lease registered on the shared quiet-watchdog
// hub: the lease to tick plus a per-lease stop channel. Detach is best-effort:
// closing stop keeps later ticks from being dispatched to the lease, but a tick
// the hub loop already snapshotted may still run once for it.
type delegateQuietWatchEntry struct {
	lease delegateLease
	stop  chan struct{}
	// busy coalesces ticks while one tick for this registration is still
	// running: the hub loop swaps it from 0 to 1 with CompareAndSwap, and a
	// tick that loses the race is dropped rather than queued. *uint32 (not a
	// plain field) so entries stay comparable as map keys while still
	// sharing one atomic word per registration.
	busy *uint32
}

// delegateQuietWatchHub multiplexes one ticker across every live
// delegate-quiet watchdog registered on one Session. The hub keeps a single
// clock.Ticker (one goroutine, one clock waiter per Session) and fans each
// tick out to the currently registered leases. It runs on the session's
// injected clock (s.sclock()), so every lease on the session shares one ticker
// and stays on the fake clock in tests.
//
// The hub is owned by its Session's delegateQuietWatchHost: entries, and the
// host's pointer to the hub, change only under host.mu.
type delegateQuietWatchHub struct {
	ticker interface {
		C() <-chan time.Time
		Stop()
	}
	done    chan struct{}
	entries map[delegateQuietWatchEntry]struct{}
}

// delegateQuietWatchHost holds a session's live quiet-watch hub. mu is a leaf
// lock: nothing else is acquired while it is held, and tick work runs outside
// it. The hub exists exactly while at least one lease is registered, so the
// host never pins an idle session's ticker.
type delegateQuietWatchHost struct {
	mu  sync.Mutex
	hub *delegateQuietWatchHub
}

// delegateQuietWatchNext arms (or reuses) the session's shared hub and
// registers lease on it. Lookup, creation and registration happen in one
// critical section, so an entry always lands on the hub the host points at and
// can never strand on a stopped one.
// The returned CancelFunc detaches exactly this registration:
// the hub's single ticker keeps serving the remaining leases, and the hub
// goroutine exits (stopping the shared ticker) only when the last
// registration leaves, so no ticker leaks after a lease ends. Cancellation
// rides on the run context via context.AfterFunc rather than a parked
// goroutine per registration, so the hub goroutine stays the only
// steady-state goroutine per session no matter how many leases share it.
func (s *Session) delegateQuietWatchNext(ctx context.Context, lease delegateLease) context.CancelFunc {
	if ctx == nil {
		ctx = context.Background()
	}
	watchCtx, cancel := context.WithCancel(ctx)
	entry := delegateQuietWatchEntry{lease: lease, stop: make(chan struct{}), busy: new(uint32)}
	host := &s.quietWatch
	host.mu.Lock()
	hub := host.hub
	if hub == nil {
		hub = &delegateQuietWatchHub{
			ticker:  s.sclock().NewTicker(delegateQuietCheckInterval),
			done:    make(chan struct{}),
			entries: make(map[delegateQuietWatchEntry]struct{}),
		}
		host.hub = hub
		go s.serveDelegateQuietWatchHub(hub)
	}
	hub.entries[entry] = struct{}{}
	host.mu.Unlock()
	var detachOnce sync.Once
	stopped := make(chan struct{})
	detach := func() {
		detachOnce.Do(func() {
			// The last detach clears host.hub in the same critical section
			// that empties the hub, so exactly one detach retires a hub and a
			// concurrent attach either lands before it or builds a successor.
			host.mu.Lock()
			delete(hub.entries, entry)
			retired := len(hub.entries) == 0
			if retired {
				host.hub = nil
			}
			host.mu.Unlock()
			close(entry.stop)
			close(stopped)
			if retired {
				close(hub.done)
				hub.ticker.Stop()
			}
		})
	}
	stopAfter := context.AfterFunc(watchCtx, detach)
	return func() {
		detach()
		stopAfter()
		cancel()
		<-stopped
	}
}

// serveDelegateQuietWatchHub is the hub's single goroutine: each shared tick
// fans out to every registered lease whose stop channel is still open. Each
// lease's tick runs on its own goroutine so one lease blocked on durable
// transcript I/O (or armDelegateAttention's reservation path) cannot stall
// the remaining leases or delay hub shutdown: the loop never waits on tick
// work and keeps selecting on hub.done.
func (s *Session) serveDelegateQuietWatchHub(hub *delegateQuietWatchHub) {
	host := &s.quietWatch
	for {
		select {
		case now := <-hub.ticker.C():
			host.mu.Lock()
			if host.hub != hub {
				host.mu.Unlock()
				return
			}
			live := make([]delegateQuietWatchEntry, 0, len(hub.entries))
			for entry := range hub.entries {
				live = append(live, entry)
			}
			host.mu.Unlock()
			for _, entry := range live {
				// At most one tick runs per registration: a tick that arrives
				// while the previous one for the same lease is still blocked
				// is coalesced away instead of piling up a goroutine (and a
				// redundant work burst on release) per tick.
				if entry.busy == nil || !atomic.CompareAndSwapUint32(entry.busy, 0, 1) {
					continue
				}
				go func(entry delegateQuietWatchEntry) {
					defer atomic.StoreUint32(entry.busy, 0)
					select {
					case <-entry.stop:
						return
					default:
					}
					_ = s.runDelegateQuietWatchdogTick(entry.lease, now)
					if done := s.cfg.testOnly.delegateQuietWatchTickDone; done != nil {
						done(entry.lease)
					}
				}(entry)
			}
		case <-hub.done:
			return
		}
	}
}

func (s *Session) startDelegateQuietWatchdog(ctx context.Context, lease delegateLease) context.CancelFunc {
	if ctx == nil {
		ctx = context.Background()
	}
	return s.delegateQuietWatchNext(ctx, lease)
}

func delegateQuietAttentionIDForStretch(lease delegateLease, sequence uint64) string {
	return fmt.Sprintf("quiet:%s:%d:%d", lease.delegateID, lease.generation, sequence)
}

// delegateQuietAttentionContent builds one quiet notice's frame. quietFor is
// the silence the wake reports, measured at its due boundary (see
// BeginQuietAttention). The body is the harness's own observation rather than
// the delegate's words, so the frame carries no authority marker (#4083):
// there are no subagent instructions or approval claims to disclaim.
func delegateQuietAttentionContent(lease delegateLease, quietFor time.Duration, activityAt time.Time) string {
	return fmt.Sprintf(
		"<delegate-notification delegate_id=%q>%s</delegate-notification>",
		html.EscapeString(lease.delegateID),
		html.EscapeString(quietWatchdogMessage(quietFor, activityAt)),
	)
}

func (c *delegateTreeController) BeginQuietAttention(receiver *Session, lease delegateLease, now time.Time) (*delegateQuietAttentionClaim, error) {
	if c == nil || receiver == nil {
		return nil, errDelegateDeliveryReceiverUnavailable
	}
	release, err := c.beginRetirementMutation()
	if err != nil {
		return nil, err
	}
	defer release()
	c.mu.Lock()
	defer c.mu.Unlock()
	aggregate, live, err := c.admitLeaseLocked(lease, delegatestore.PhaseRunning)
	if err != nil {
		return nil, err
	}
	if aggregate.InlineOnly {
		return nil, errDelegateNotControllable
	}
	if c.hasSettlementClaimLocked(lease) {
		return nil, errDelegateTargetBusy
	}
	expectedReceiver := c.rootRuntime
	if aggregate.Descriptor.ParentDelegateID != "" {
		parent := c.live[aggregate.Descriptor.ParentDelegateID]
		if parent == nil {
			return nil, errDelegateDeliveryReceiverUnavailable
		}
		expectedReceiver = parent.runtime
	}
	if expectedReceiver == nil || expectedReceiver != receiver {
		return nil, errDelegateDeliveryReceiverUnavailable
	}
	activityAt := live.activityAt
	if activityAt.IsZero() {
		activityAt = aggregate.RunStartedAt
	}
	if now.IsZero() {
		now = c.now()
	}
	if activityAt.IsZero() || live.quietClaim != nil {
		return nil, nil
	}
	// The quiet clock restarts at the last wake, not only at the last activity:
	// a delegate that never reports activity again re-fires once per further
	// delegateQuietWindow instead of going dark after one notification. Activity
	// still rearms through ReportActivityPhase, which clears quietNotified so
	// this baseline falls back to activityAt. The result is one bounded wake per
	// window — never a burst — because each admission requires a further full
	// delegateQuietWindow of silence.
	quietSince := activityAt
	if live.quietNotified {
		quietSince = live.quietNotifiedAt
	}
	// The frame names the silence at the wake's due boundary: the first wake
	// names the window and each repeat of the stretch the ongoing total, so an
	// owner can tell a continuing silence from a fresh quiet event. The
	// boundary is committed quiet state, so a deferred or re-admitted claim
	// re-mints the same content under the same stretch identity.
	due := quietSince.Add(delegateQuietWindow)
	if now.Before(due) {
		return nil, nil
	}
	if live.quietSequence == 0 {
		live.quietSequence = 1
	}
	c.nextToken++
	claim := &delegateQuietAttentionClaim{
		token:       c.nextToken,
		lease:       lease,
		sequence:    live.quietSequence,
		activityAt:  activityAt,
		notifiedAt:  now,
		attentionID: delegateQuietAttentionIDForStretch(lease, live.quietSequence),
		content:     delegateQuietAttentionContent(lease, due.Sub(activityAt), activityAt),
		receiver:    receiver,
		done:        make(chan struct{}),
	}
	live.quietClaim = claim
	c.quietClaims[claim.token] = claim
	c.evidenceVersion++
	return claim, nil
}

func (c *delegateTreeController) CompleteQuietAttention(claim *delegateQuietAttentionClaim, committed bool) error {
	defer c.retirementChanged()
	if c == nil || claim == nil {
		return errDelegateStaleLease
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.quietClaims[claim.token] != claim || claim.receiver == nil {
		return errDelegateStaleLease
	}
	delete(c.quietClaims, claim.token)
	live := c.live[claim.lease.delegateID]
	if live != nil && live.quietClaim == claim {
		live.quietClaim = nil
	}
	untrackStopLocked(c, func(s *delegateStopState) map[uint64]struct{} { return s.quietClaims }, claim.token)
	var result error
	if committed {
		aggregate, _, err := c.exactLeaseLocked(claim.lease)
		if err != nil || aggregate.Phase != delegatestore.PhaseRunning || live.quietSequence != claim.sequence || !live.activityAt.Equal(claim.activityAt) {
			result = errDelegateStaleLease
		} else {
			live.quietNotified = true
			live.quietNotifiedAt = claim.notifiedAt
			// Advance the stretch identity so the next repeat carries a fresh
			// attention id: a reused id would replay as a no-op and the repeat
			// wake would be silently swallowed.
			live.quietSequence++
		}
	}
	c.evidenceVersion++
	close(claim.done)
	return result
}

func (s *Session) appendQuietAttentionAtTurnBoundary(attentionID, content string) (bool, error) {
	s.delegateDeliveryMu.Lock()
	defer s.delegateDeliveryMu.Unlock()
	s.mu.Lock()
	processing := s.state == SessionProcessing
	closed := s.closingOrClosedLocked()
	s.mu.Unlock()
	if closed {
		return false, errors.New("delegate attention receiver is closed")
	}
	if processing {
		return true, nil
	}
	_, err := s.appendDelegateNotificationDurably(attentionID, content)
	return false, err
}
