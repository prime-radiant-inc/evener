package agent

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/activityquery"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/locktrace"
	"primeradiant.com/evener/agent/internal/supervision/children"
	"primeradiant.com/evener/agent/internal/supervision/delegatetree"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/identifier"
)

var (
	errDelegateNotControllable = delegatetree.ErrNotControllable
	errDelegateStaleLease      = delegatetree.ErrStaleLease
	errDelegateTargetBusy      = delegatetree.ErrTargetBusy
)

type delegateLifecycle string

const (
	delegateLifecycleRunning delegateLifecycle = "running"
	delegateLifecycleIdle    delegateLifecycle = "idle"
)

type delegateTreeControllerConfig struct {
	store               *delegatestore.Store
	tracer              *locktrace.Tracer
	rootRuntime         *Session
	rootSessionID       string
	stateDir            string
	worktreeRoot        string
	turnLimit           int
	driveLimit          int
	maxRetainedTerminal int
	now                 func() time.Time
	newDelegateID       func() string
	attentionOpen       delivery.AttentionWriterOpener
}

// delegateHoldSample is one reading of a delegate's drain hold, compared to
// decide whether the source sequence must advance. It is comparable so an
// unchanged re-read reuses the sequence it already had, and nothing is
// published for a sample that did not move.
//
// One sample carries both waits the finalization drain can hold a run open on:
// the delegate's own managed shells (heldJobs) and the descendant delegates
// still open below it (heldSubagents). They are one fact to a reader — "this
// delegate is parked, here is what it waits on" — and one order, so a client
// that saw one shape can tell a later sample from an older one.
type delegateHoldSample struct {
	heldJobs      bool
	jobCount      int
	oldestJob     time.Time
	heldSubagents bool
	subagentCount int
}

// delegateHoldEntry pairs the last sample handed out for a delegate with the
// sequence that named it.
type delegateHoldEntry struct {
	sample   delegateHoldSample
	sequence uint64
}

type delegateTreeController struct {
	mu locktrace.Mutex

	store   *delegatestore.Store
	durable delegatestore.State
	// delegateChildren is the parent→children edge set over durable — the
	// index subtreeMembersLocked walks instead of re-scanning every durable
	// record per tree level. The constructor derives it from the folded
	// journal and appendLocked maintains it on accepted delegate_created
	// events, the only event kind that writes parentage, so it stays a pure
	// function of durable. Root-level delegates contribute no edge: no
	// delegate carries the empty id, so a membership walk never follows a
	// ""-keyed edge. Guarded by mu.
	delegateChildren map[string]map[string]struct{}
	// settledStatuses keeps the roster status of each delegate with no live
	// state and no open run. Guarded by mu; see sessionSubtreeStatuses.
	settledStatuses map[string]settledDelegateStatus
	shellEvidence   shellEvidenceMemo
	activityKeys    []activityquery.Key
	// Accepted journal sequences fence activity membership independently of the creation clock.
	activityAdmissions map[string]uint64
	activityAdmission  uint64
	live               map[string]*delegateLiveState
	rootRuntime        *Session
	// holdSequences is the source-side order of the pieces of the hold a row
	// reports (drainHeld, running count, oldest start). Bumped under mu when a
	// delegate's sampled hold changes, so a receiver can apply the highest
	// sequence it has seen and reject a sample that arrived late. See
	// holdSequenceForLocked.
	holdSequences        uint64
	holdSamples          map[string]delegateHoldEntry
	publishedHoldSamples map[string]delegateHoldSample

	rootSessionID       string
	stateDir            string
	worktreeRoot        string
	now                 func() time.Time
	newDelegateID       func() string
	turnLimit           int
	driveLimit          int
	maxRetainedTerminal int
	turnsInUse          int
	drivesInUse         int
	nextToken           uint64
	reservations        map[uint64]*delegateStartRecord
	inputClaims         children.InputClaims[delegateLease]
	steeringClaims      map[uint64]*delegateSteeringClaim
	modelClaims         map[uint64]*delegateModelRequestClaim
	settlementClaims    map[uint64]*delegateSettlementClaim
	work                map[uint64]*delegateShellWork
	deliveries          map[uint64]*delegateDeliveryAdmission
	deliveryClaims      map[string]*delegateDeliveryClaim
	quietClaims         map[uint64]*delegateQuietAttentionClaim
	// attention holds each delegate's per-delegate attention bookkeeping in one
	// place (delegateAttentionState), so every path that removes a delegate
	// drops all of it at once. Process-local.
	attention             map[string]*delegateAttentionState
	attentionRestoreHolds map[string]int
	// laneHandoffs fences an in-flight worktree-lane handoff over the whole
	// subtree rooted at the key delegate. laneRestores counts cold attention
	// restore windows from their commit through runtime installation. Both are
	// guarded by mu; see delegate_lane_handoff.go.
	laneHandoffs map[string]struct{}
	laneRestores map[string]int
	// attentionDriveSeq orders selections for delegateAttentionState.driveTurn.
	attentionDriveSeq uint64
	idleReleaseTimers map[string]idleReleaseTimerHandle
	idleReleaseArmSeq uint64
	watchEnqueues     map[uint64]*delegateWatchReceipt
	watchDeliveries   map[uint64]*delegateWatchReceipt
	watchRunEnds      map[string]*delegateWatchRunEnd
	// attentionCauses carries provenance across the delegate hop; it has its
	// own lock.
	attentionCauses delivery.DelegateAttentionCauses
	reclamations    map[uint64]*delegateRuntimeReclamationClaim
	reclaiming      map[string]uint64
	// releasing records a non-terminal runtime release that has committed (its
	// subagent record unhooked and its resident pointer cleared) but whose
	// teardown has not finished. A lane handoff treats the subtree as busy
	// until it ends: the runtime can still be winding down in the lane even
	// though no live pointer names it.
	releasing       map[string]*Session
	stop            *delegateStopState
	stopDriver      *delegateStopDriver
	evidenceVersion uint64
	retirementClaim *RetirementClaim
	closing         bool
	reconcileOrder  []delegateLease
	runStarts       map[delegateLease]delegatestore.RunTrigger
	owedAdmission   bool
	emitUpdate      func(delegateUpdatePlan)
	// appendFault, when set, fails appendLocked's durable append before it
	// reaches the store. Tests inject a chosen append error; nil in
	// production.
	appendFault   func([]delegatestore.Event) error
	attentionOpen delivery.AttentionWriterOpener
}

type delegateActor struct {
	rootSessionID string
	lease         *delegateLease
}

// describe renders the actor as human-readable provenance for a cancellation
// report (kata tpb0): the caller is always either the tree's root session or
// the exact parent delegate (authorizeMutationLocked admits no other caller),
// so this is a complete account of "who cancelled this" for job_stop's own
// response. Empty for the zero value (no admitted actor).
func (a delegateActor) describe() string {
	if a.lease != nil {
		return "delegate " + a.lease.delegateID
	}
	if a.rootSessionID != "" {
		return "root session " + a.rootSessionID
	}
	return ""
}

type delegateLease struct {
	delegateID string
	generation uint64
}

func leaseForRun(id string, generation uint64) delegateLease {
	return delegateLease{delegateID: id, generation: generation}
}

func (l delegateLease) DelegateRun() (string, uint64) { return l.delegateID, l.generation }

type delegateRuntimeBinding struct {
	children.Generation[delegateLease, *Session]
	cancel    context.CancelFunc
	evidence  *children.Evidence[delegateFinish]
	watchSeal chan struct{}
}

// delegateFinalizingError refuses a start because the delegate's finished
// generation hasn't released its finalization yet. It is errDelegateTargetBusy
// to every caller, and carries the channel that closes on release.
type delegateFinalizingError struct {
	released <-chan struct{}
}

func (delegateFinalizingError) Error() string        { return errDelegateTargetBusy.Error() }
func (delegateFinalizingError) Is(target error) bool { return target == errDelegateTargetBusy }

// delegateBusyReason says why a send was refused as target_busy.
type delegateBusyReason string

const (
	// delegateBusyFinalizing: the delegate's finished generation has not
	// released its finalization within the send's wait ceiling. Clears when
	// the finalize tail releases, which no notification is guaranteed to
	// announce.
	delegateBusyFinalizing delegateBusyReason = "finalizing"
	// delegateBusyStopping: a stop is pending or in progress on the delegate;
	// it ends idle (retry succeeds) or closed (not_resumable).
	delegateBusyStopping delegateBusyReason = "stopping"
	// delegateBusyConcurrentSend: another send, drive or run holds the
	// delegate's next generation.
	delegateBusyConcurrentSend delegateBusyReason = "concurrent_send"
	// delegateBusyReclaiming: the delegate's idle runtime is being released.
	delegateBusyReclaiming delegateBusyReason = "reclaiming"
	// delegateBusyLaneHandoff: a lane handoff covers the delegate.
	delegateBusyLaneHandoff delegateBusyReason = "lane_handoff"
	// delegateBusyClosing: the controller is closing, so this session takes no
	// further sends. Permanent for this session.
	delegateBusyClosing delegateBusyReason = "closing"
	// delegateBusyNotResumable: the delegate was closed or lost its
	// resumability (turn budget exhausted, worktree disposed). Permanent.
	delegateBusyNotResumable delegateBusyReason = "not_resumable"
)

// delegateFinalizationRetryAfter is the retry hint for a send that outwaited a
// finalization: the delegate's finalize tail is slow, so an immediate retry
// fails the same way.
const delegateFinalizationRetryAfter = 5 * time.Second

// delegateBusyRetryAfter is the retry hint for refusals whose cause clears
// within moments.
const delegateBusyRetryAfter = 2 * time.Second

// delegateBusyGuidance is what the caller should do next, matching what the
// system does after the refusal. Guidance never depends on a notification:
// none is guaranteed to announce that a refusal cleared.
type delegateBusyGuidance int

const (
	// delegateBusyRetryShortly: the cause clears on its own; retry after
	// retryAfter.
	delegateBusyRetryShortly delegateBusyGuidance = iota
	// delegateBusyDoNotRetry: the cause is permanent; retrying cannot succeed.
	delegateBusyDoNotRetry
)

// delegateBusyError is errDelegateTargetBusy with the reason the model needs
// to act on it. retryAfter is set exactly when guidance is
// delegateBusyRetryShortly.
type delegateBusyError struct {
	reason     delegateBusyReason
	retryAfter time.Duration
}

// busyBecause is the refusal for reason with its default retry hint.
func busyBecause(reason delegateBusyReason) error {
	e := delegateBusyError{reason: reason}
	switch {
	case e.guidance() == delegateBusyDoNotRetry:
	case reason == delegateBusyFinalizing:
		e.retryAfter = delegateFinalizationRetryAfter
	default:
		e.retryAfter = delegateBusyRetryAfter
	}
	return e
}

func (e delegateBusyError) guidance() delegateBusyGuidance {
	switch e.reason {
	case delegateBusyClosing, delegateBusyNotResumable:
		return delegateBusyDoNotRetry
	default:
		return delegateBusyRetryShortly
	}
}

func (e delegateBusyError) Is(target error) bool { return target == errDelegateTargetBusy }

func (e delegateBusyError) Error() string {
	msg := fmt.Sprintf("%s: reason=%s", errDelegateTargetBusy.Error(), e.reason)
	switch e.reason {
	case delegateBusyNotResumable:
		return msg + ". Nothing was sent. This delegate can take no more input; start a new delegate or report what you have."
	case delegateBusyClosing:
		return msg + ". Nothing was sent. This session is shutting down and takes no further sends; do not retry."
	case delegateBusyFinalizing:
		msg += fmt.Sprintf(" retry_after_ms=%d", e.retryAfter.Milliseconds())
		return msg + ". Nothing was sent. Retry after the retry_after_ms delay; a report from the delegate may also arrive, but do not rely on one."
	default:
		msg += fmt.Sprintf(" retry_after_ms=%d", e.retryAfter.Milliseconds())
		return msg + ". Nothing was sent. Retry after the retry_after_ms delay; nothing will announce that it cleared."
	}
}

type delegateLiveState struct {
	runtime       *Session
	binding       *delegateRuntimeBinding
	pendingSteers []delegateSteeringAdmission
	attentionIDs  []string
	waiters       map[uint64]*delegateInlineWaiter
	// intent is the open generation's newest stated tool-call intent,
	// Excerpt-bounded at the report site. Display-only state: it never moves
	// any supervision clock, and it clears at both generation boundaries.
	intent string
	// intentPublishedAt is when an intent change last published a frame of its
	// own — the only clock the intent floor (delegateIntentPublishFloor)
	// measures. A pending change rides other publications without moving it, so
	// two intent-caused frames are always at least the floor apart while a
	// quiescent run's first stated line still lands the moment its call starts.
	intentPublishedAt time.Time
	recoveryRequired  bool
	// finalizationRecoveryRequired holds a generation whose finish the journal
	// did not take. The runner's own paced retry settles it, or a stop closes
	// it; nothing else may finish it.
	finalizationRecoveryRequired bool
	// recoveryRunnerPending fences stop recovery until the exact runner that
	// encountered a finalization failure has completed all retained-runtime writes,
	// and again for the length of each retry.
	recoveryRunnerPending bool
	// failedStart is the settlement of a committed start that failed while the
	// journal refused it. A paced retry appends it, or a stop closes the
	// generation; nothing else may finish it.
	failedStart []delegatestore.Event
	// discardStart takes back what a failed start kept while its generation was
	// open. It runs once whoever settles the generation has, before a stop that
	// covers it completes and admits the next start.
	discardStart func()
	activityAt   time.Time
	// activityReports counts the activity reports that advanced activityAt, so a
	// reader can tell new progress from the passing of time.
	activityReports      uint64
	productiveActivityAt time.Time
	// activityPublishedAt is the activity time ReportActivityPhase last
	// published a snapshot for; the one-second activity coalescer measures it.
	// The intent channel keeps its own publication clock (intentPublishedAt),
	// so an intent publication neither waits on this one nor moves it.
	activityPublishedAt time.Time
	quietSequence       uint64
	quietNotified       bool
	// quietNotifiedAt is when the current stretch's most recent quiet wake was
	// admitted. It re-baselines the repeat cadence: while quietNotified holds,
	// the next wake is due one more delegateQuietWindow after this instant, so a
	// permanently silent delegate keeps surfacing once per window instead of
	// going dark after a single notification. Activity clears quietNotified via
	// ReportActivityPhase, which resets the baseline to activityAt.
	quietNotifiedAt time.Time
	quietClaim      *delegateQuietAttentionClaim
	// finalizing is the generation FinishGeneration just finished, and its
	// runtime, while that runtime's own finalize tail is still running: the
	// aggregate already reads idle, and its parent may already hold the
	// result, but the child is not ready for another generation until the
	// tail reports quiescence (ReportFinalizationQuiesced) for that
	// generation. ReserveStart refuses while the runtime is still resident,
	// so idle means ready for a send.
	finalizing *children.Finalization[delegateLease, *Session]
}

type delegateSnapshot struct {
	id                 string
	parentID           string
	descriptor         delegatestore.Descriptor
	generation         uint64
	lifecycle          delegateLifecycle
	phase              delegatestore.Phase
	currentRunOpen     bool
	runStartedAt       time.Time
	resumable          bool
	needsAttention     bool
	revision           uint64
	transcriptRef      string
	notResumableReason string
	latestActivityAt   time.Time
	// latestProductiveActivityAt is the one-shot drain's liveness clock.
	// Provider retry/backoff remains ordinary activity everywhere else, but it
	// does not move this clock.
	latestProductiveActivityAt time.Time
	// activityReports is the live activity-report count; zero for a snapshot with
	// no live line.
	activityReports uint64
	// pendingStopSeq is the sequence of a subtree stop admitted against this
	// delegate and not yet completed; 0 when no stop is outstanding. It is what
	// distinguishes a delegate that was ASKED to stop from one that has.
	pendingStopSeq uint64
	// pendingStopAt is WHEN that stop was requested, and zero whenever
	// pendingStopSeq is (or when the journal predates the field). A delegate
	// under a pending stop cannot report activity at all — admitLeaseLocked
	// rejects on PendingStopSeq — so time-since-request is the only honest
	// measure of how long a stop has gone unanswered.
	pendingStopAt time.Time
	lastOutcome   *delegatestore.Outcome
	latestPacket  *delegatestore.TerminalPacket
	// latestIntent is the row's display line: the live value when non-empty,
	// else the folded journal value — the read's join, applied here so a frame
	// and a read agree for every row state.
	latestIntent string
	// diagnostics says what a read could not learn about this delegate.
	diagnostics []string
}

// delegateWorktreeSnapshot is the process-local read model used by
// worktree guards and cleanup. Descriptor and lifecycle authority come only
// from the stable delegate controller; shell jobs remain in the job store.
type delegateWorktreeSnapshot struct {
	delegateID         string
	descriptor         delegatestore.Descriptor
	phase              delegatestore.Phase
	resumable          bool
	notResumableReason string
	currentRunOpen     bool
	pendingStopSeq     uint64
	runtime            *Session
	active             bool
}

type delegateUpdatePlan struct {
	rows []delegateSnapshot
}

type delegateMutationPlans struct {
	// Reconcile retains admission until its caller applies the returned effects.
	retirementRelease     func()
	updates               []delegateUpdatePlan
	deliveries            []delegateDeliveryPlan
	attention             []delegateAttentionCleanupPlan
	attentionFinalization *delegateSettlementClaim
	shellRepairs          []delegateShellRepairPlan
	warnings              []events.WarningData
}

func openDelegateTreeController(cfg delegateTreeControllerConfig) (*delegateTreeController, error) {
	if cfg.store == nil {
		return nil, errors.New("delegate controller store is nil")
	}
	if cfg.rootSessionID == "" {
		return nil, errors.New("delegate controller root session id is empty")
	}
	if cfg.now == nil {
		cfg.now = func() time.Time { return time.Now().UTC() }
	}
	if cfg.turnLimit <= 0 {
		cfg.turnLimit = defaultMaxConcurrentDelegateTurns
	}
	if cfg.driveLimit <= 0 {
		cfg.driveLimit = defaultMaxConcurrentDriveTurns
	}
	if cfg.maxRetainedTerminal <= 0 {
		cfg.maxRetainedTerminal = defaultMaxRetainedTerminal
	}
	if cfg.newDelegateID == nil {
		cfg.newDelegateID = identifier.MustNewDelegateID
	}
	events, err := cfg.store.Load()
	if err != nil {
		return nil, err
	}
	durable, err := delegatestore.Fold(events)
	if err != nil {
		return nil, err
	}
	runStarts, reconcileOrder := delegatestore.RecoverRuns(events, durable, leaseForRun)
	c := &delegateTreeController{
		store:               cfg.store,
		durable:             durable,
		delegateChildren:    deriveDelegateChildrenIndex(durable),
		activityKeys:        activityquery.DelegateKeys(durable),
		activityAdmissions:  make(map[string]uint64),
		live:                make(map[string]*delegateLiveState),
		rootRuntime:         cfg.rootRuntime,
		rootSessionID:       cfg.rootSessionID,
		stateDir:            cfg.stateDir,
		worktreeRoot:        cfg.worktreeRoot,
		now:                 cfg.now,
		turnLimit:           cfg.turnLimit,
		driveLimit:          cfg.driveLimit,
		maxRetainedTerminal: cfg.maxRetainedTerminal,
		newDelegateID:       cfg.newDelegateID,
		attentionOpen:       cfg.attentionOpen.OrDefault(),
		reservations:        make(map[uint64]*delegateStartRecord),
		steeringClaims:      make(map[uint64]*delegateSteeringClaim),
		modelClaims:         make(map[uint64]*delegateModelRequestClaim),
		settlementClaims:    make(map[uint64]*delegateSettlementClaim),
		work:                make(map[uint64]*delegateShellWork),
		deliveries:          make(map[uint64]*delegateDeliveryAdmission),
		deliveryClaims:      make(map[string]*delegateDeliveryClaim),
		quietClaims:         make(map[uint64]*delegateQuietAttentionClaim),
		attention:           make(map[string]*delegateAttentionState),
		idleReleaseTimers:   make(map[string]idleReleaseTimerHandle),
		watchEnqueues:       make(map[uint64]*delegateWatchReceipt),
		watchDeliveries:     make(map[uint64]*delegateWatchReceipt),
		watchRunEnds:        make(map[string]*delegateWatchRunEnd),
		reclamations:        make(map[uint64]*delegateRuntimeReclamationClaim),
		reclaiming:          make(map[string]uint64),
		releasing:           make(map[string]*Session),
		reconcileOrder:      reconcileOrder,
		runStarts:           runStarts,
		owedAdmission:       true,
	}
	c.mu.Name("delegateTreeController.mu", cfg.tracer)
	for _, event := range events {
		if event.Created != nil {
			c.noteActivityAdmissionLocked(event)
		}
	}
	if err := c.restorePendingStop(events); err != nil {
		return nil, err
	}
	return c, nil
}

func rootDelegateActor(rootSessionID string) delegateActor {
	return delegateActor{rootSessionID: rootSessionID}
}

func (c *delegateTreeController) appendLocked(events ...delegatestore.Event) ([]delegatestore.Event, error) {
	for _, event := range events {
		if event.ResumabilityClosed != nil && c.attentionStartBlockerLocked(event.DelegateID) != nil {
			return nil, errDelegateTargetBusy
		}
	}
	if c.appendFault != nil {
		if err := c.appendFault(events); err != nil {
			return nil, err
		}
	}
	appended, next, err := c.store.AppendBatch(c.durable, events)
	if err != nil {
		return nil, err
	}
	c.durable = next
	for _, event := range appended {
		if event.DeliveryAcknowledged != nil {
			if end := c.watchRunEnds[event.DelegateID]; end != nil && end.released == nil && !end.ready {
				end.ready = true
				if c.rootRuntime != nil {
					go c.rootRuntime.notify()
				}
			}
		}
		if event.RunStarted != nil {
			c.runStarts[leaseForRun(event.DelegateID, event.RunStarted.Generation)] = event.RunStarted.Trigger
		}
		if event.Created != nil {
			c.noteActivityAdmissionLocked(event)
			// A new delegate inserts into its owner's sorted delegate list
			// and moves every activity entry after it — the mutation a
			// resumed ResumeIndex must never be applied across. For a live
			// tree the activity clock is that fence, so a shape change moves
			// it exactly as a job starting or finishing does.
			c.rootRuntime.noteJobTreeShapeChange()
			// delegate_created is the only event kind that writes parentage,
			// so maintaining the children index here keeps it a pure
			// function of durable.
			if aggregate := c.durable[event.DelegateID]; aggregate != nil {
				c.addChildEdgeLocked(event.DelegateID, aggregate.Descriptor.ParentDelegateID)
				c.activityKeys = activityquery.InsertKey(c.activityKeys, activityquery.CreationKey(aggregate.CreatedAt, event.DelegateID))
			}
		}
	}
	return appended, nil
}

func (c *delegateTreeController) noteActivityAdmissionLocked(event delegatestore.Event) {
	c.activityAdmissions[event.DelegateID] = event.Seq
	c.activityAdmission = max(c.activityAdmission, event.Seq)
}

func (c *delegateTreeController) authorizeMutationLocked(actor delegateActor, targetID string) error {
	target := c.durable[targetID]
	if target == nil {
		return errDelegateNotControllable
	}
	if target.Descriptor.ParentDelegateID == "" {
		if actor.lease == nil && actor.rootSessionID == c.rootSessionID && target.Descriptor.OwnerSessionID == c.rootSessionID {
			return nil
		}
		return errDelegateNotControllable
	}
	if actor.lease == nil {
		return errDelegateNotControllable
	}
	if _, _, err := c.exactLeaseLocked(*actor.lease); err != nil {
		return err
	}
	if target.Descriptor.ParentDelegateID != actor.lease.delegateID {
		return errDelegateNotControllable
	}
	return nil
}

// stableWorktreeSnapshots returns immutable descriptor/lifecycle rows for all
// stable worktree delegates. It intentionally does not consult jobs.jsonl.
func (c *delegateTreeController) stableWorktreeSnapshots() []delegateWorktreeSnapshot {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	rows := make([]delegateWorktreeSnapshot, 0, len(c.durable))
	for id, aggregate := range c.durable {
		if aggregate == nil || aggregate.Descriptor.Isolation != "worktree" {
			continue
		}
		rows = append(rows, c.stableWorktreeSnapshotLocked(id, aggregate))
	}
	slices.SortFunc(rows, func(a, b delegateWorktreeSnapshot) int { return cmp.Compare(a.delegateID, b.delegateID) })
	return rows
}

// isolatedLaneForDelegate resolves the isolation lane a delegate's turn runs
// in: the delegate's own lane when it is worktree-isolated, and otherwise the
// nearest isolated ancestor's — the checkout a non-isolated descendant
// shares. The lane's marker names the session that spawned the lane-owning
// delegate, the parent whose disposal lifecycle the orphan reclaim consults.
// ok=false: the delegate runs in no lane this tree holds.
func (c *delegateTreeController) isolatedLaneForDelegate(delegateID string) (isolationLane, bool) {
	if c == nil || delegateID == "" {
		return isolationLane{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	id := delegateID
	for {
		aggregate := c.durable[id]
		if aggregate == nil {
			return isolationLane{}, false
		}
		if aggregate.Descriptor.Isolation == "worktree" && aggregate.Descriptor.WorkingDir != "" {
			return isolationLane{
				delegateID:      id,
				path:            aggregate.Descriptor.WorkingDir,
				markerSessionID: c.markerSessionIDLocked(aggregate),
			}, true
		}
		if parent := aggregate.Descriptor.ParentDelegateID; parent != "" {
			id = parent
			continue
		}
		return isolationLane{}, false
	}
}

// markerSessionIDLocked names the session the lane-owning delegate's marker
// carries: the one that spawned it. A root-owned lane names the root session
// on its descriptor; a delegate-owned lane names the parent delegate's own
// session, whose spawn wrote the marker. Callers hold c.mu.
func (c *delegateTreeController) markerSessionIDLocked(aggregate *delegatestore.Aggregate) string {
	if parent := aggregate.Descriptor.ParentDelegateID; parent != "" {
		if parentAggregate := c.durable[parent]; parentAggregate != nil && parentAggregate.Descriptor.ChildSessionID != "" {
			return parentAggregate.Descriptor.ChildSessionID
		}
	}
	return aggregate.Descriptor.OwnerSessionID
}

// ownedStableSnapshots returns every direct child delegate of owner, whatever
// its isolation. ParentDelegateID is the direct-owner relation; OwnerSessionID
// authenticates root-owned rows against this controller's root session.
func (c *delegateTreeController) ownedStableSnapshots(owner *Session) []delegateWorktreeSnapshot {
	if c == nil || owner == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	rows := make([]delegateWorktreeSnapshot, 0)
	for id, aggregate := range c.durable {
		if aggregate == nil || !c.delegateOwnedBySessionLocked(owner, aggregate) {
			continue
		}
		rows = append(rows, c.stableWorktreeSnapshotLocked(id, aggregate))
	}
	slices.SortFunc(rows, func(a, b delegateWorktreeSnapshot) int { return cmp.Compare(a.delegateID, b.delegateID) })
	return rows
}

// ownedStableWorktreeSnapshots returns only direct worktree children of owner.
func (c *delegateTreeController) ownedStableWorktreeSnapshots(owner *Session) []delegateWorktreeSnapshot {
	rows := c.ownedStableSnapshots(owner)
	worktreeRows := make([]delegateWorktreeSnapshot, 0, len(rows))
	for _, row := range rows {
		if row.descriptor.Isolation == "worktree" {
			worktreeRows = append(worktreeRows, row)
		}
	}
	return worktreeRows
}

// delegateIsAncestorLocked reports whether ancestorID is receiverID or any of
// its transitive parents in the delegate tree. Callers must hold c.mu. The
// walk is cycle-guarded: a corrupt journal with a parent loop cannot hang the
// controller mutex (the same property subtreeMembersLocked's visited-set
// closure provides downward).
func (c *delegateTreeController) delegateIsAncestorLocked(ancestorID, receiverID string) bool {
	if ancestorID == "" || receiverID == "" {
		return false
	}
	visited := make(map[string]struct{})
	current := c.durable[receiverID]
	for current != nil {
		if receiverID == ancestorID {
			return true
		}
		if current.Descriptor.ParentDelegateID == "" {
			return false
		}
		if _, seen := visited[receiverID]; seen {
			return false
		}
		visited[receiverID] = struct{}{}
		receiverID = current.Descriptor.ParentDelegateID
		current = c.durable[receiverID]
	}
	return false
}

// receiverWatchKey is one receiver identity an armed watch may be keyed to. A
// delegate-keyed watch (the observer shape) carries both the member session and
// its delegate; a session-keyed watch (the configureDescendantReceiverWatch
// shape) carries only the session.
type receiverWatchKey struct {
	sessionID  string
	delegateID string
}

// subtreeReceiverKeysForDelegate returns the receiver keys for delegateID and
// every member of the subtree rooted at it — the identities a stop of
// delegateID leaves with surviving watches. Each member contributes its
// delegate-keyed pair (session, delegate) and its session-keyed pair
// (session, ""); each member's live runtime also contributes a session-keyed key
// for every ordinary nested subagent session below it, because a
// configureDescendantReceiverWatch installed by such a subagent keys the watch
// to that subagent's session, which is never any delegate's ChildSessionID.
//
// Takes c.mu for the durable walk, then releases it before walking the runtime
// trees (liveSubagentSessions takes subagent locks, which must not nest under
// c.mu).
func (c *delegateTreeController) subtreeReceiverKeysForDelegate(delegateID string) []receiverWatchKey {
	if c == nil || delegateID == "" {
		return nil
	}
	type memberReceiver struct {
		delegateID string
		sessionID  string
		runtime    *Session
	}
	c.mu.Lock()
	members := c.subtreeMembersLocked(delegateID)
	memberReceivers := make([]memberReceiver, 0, len(members))
	for id, aggregate := range c.durable {
		if aggregate == nil {
			continue
		}
		if _, member := members[id]; !member {
			continue
		}
		child := aggregate.Descriptor.ChildSessionID
		if child == "" {
			continue
		}
		receiver := memberReceiver{delegateID: id, sessionID: child}
		if live := c.live[id]; live != nil {
			receiver.runtime = live.runtime
		}
		memberReceivers = append(memberReceivers, receiver)
	}
	_, delegateSessions := c.liveDelegateRuntimesLocked()
	c.mu.Unlock()

	keys := make([]receiverWatchKey, 0, 2*len(memberReceivers))
	seenSessions := make(map[string]struct{}, 2*len(memberReceivers))
	addSessionKey := func(sessionID string) {
		if sessionID == "" {
			return
		}
		if _, seen := seenSessions[sessionID]; seen {
			return
		}
		seenSessions[sessionID] = struct{}{}
		keys = append(keys, receiverWatchKey{sessionID: sessionID})
	}
	for _, receiver := range memberReceivers {
		keys = append(keys, receiverWatchKey{sessionID: receiver.sessionID, delegateID: receiver.delegateID})
		addSessionKey(receiver.sessionID)
		if receiver.runtime == nil {
			continue
		}
		for _, descendant := range receiver.runtime.liveSubagentSessionsBounded(delegateSessions) {
			if descendant == nil {
				continue
			}
			addSessionKey(descendant.ID())
		}
	}
	return keys
}

// liveDelegateRuntimesLocked returns delegateID -> live runtime session and the
// set of session IDs that are themselves live delegate runtimes (from each
// live runtime's ID and every durable delegate's ChildSessionID). Takes c.mu.
func (c *delegateTreeController) liveDelegateRuntimesLocked() (map[string]*Session, map[string]struct{}) {
	runtimes := make(map[string]*Session, len(c.live))
	delegateSessions := make(map[string]struct{}, len(c.live))
	for id, live := range c.live {
		if live == nil || live.runtime == nil {
			continue
		}
		runtimes[id] = live.runtime
		if sessionID := live.runtime.ID(); sessionID != "" {
			delegateSessions[sessionID] = struct{}{}
		}
	}
	for _, aggregate := range c.durable {
		if aggregate == nil {
			continue
		}
		if sessionID := aggregate.Descriptor.ChildSessionID; sessionID != "" {
			delegateSessions[sessionID] = struct{}{}
		}
	}
	return runtimes, delegateSessions
}

// delegateAnchoringSession returns the delegate whose receiver authority covers
// sessionID: the delegate whose ChildSessionID is sessionID, or the delegate
// whose live runtime's ordinary-subagent subtree contains it. Returns "" when no
// durable delegate anchors it (for example an ordinary subagent of the root
// runtime). Resolves the runtime-tree walk outside c.mu because
// liveSubagentSessions takes subagent locks, which must not nest under c.mu. The
// walk stops at live delegate runtimes, so a session belongs to exactly its
// NEAREST delegate ancestor and the result does not depend on map order.
func (c *delegateTreeController) delegateAnchoringSession(sessionID string) string {
	if c == nil || sessionID == "" {
		return ""
	}
	c.mu.Lock()
	if owner := c.delegateOwnerOfSessionLocked(sessionID); owner != "" {
		c.mu.Unlock()
		return owner
	}
	runtimes, delegateSessions := c.liveDelegateRuntimesLocked()
	c.mu.Unlock()
	for id, runtime := range runtimes {
		for _, descendant := range runtime.liveSubagentSessionsBounded(delegateSessions) {
			if descendant != nil && descendant.ID() == sessionID {
				return id
			}
		}
	}
	return ""
}

// delegateOwnerOfSessionLocked returns the delegate whose descriptor names
// sessionID as its child session, or "" when no durable delegate owns it. A
// delegate's ChildSessionID is freshly minted (identifier.MustNewSessionID), so
// at most one durable delegate owns a session and the walk is deterministic.
// Takes c.mu.
func (c *delegateTreeController) delegateOwnerOfSessionLocked(sessionID string) string {
	if sessionID == "" {
		return ""
	}
	for id, aggregate := range c.durable {
		if aggregate != nil && aggregate.Descriptor.ChildSessionID == sessionID {
			return id
		}
	}
	return ""
}

func (c *delegateTreeController) liveRuntimeLocked(delegateID string) *Session {
	if live := c.live[delegateID]; live != nil {
		return live.runtime
	}
	return nil
}

// sampleDrainHoldLocked reads what the delegate's run is held open on, without
// advancing the sequence. It is the pure half of the join so that callers which
// only need to compare a sample — changedDrainHoldAncestorsLocked — cannot
// publish a sequence bump as a side effect of asking.
//
// The caller holds c.mu. The hold is the session's own state: its child session
// must be inside its finalization drain (Session.drainHeld). Only then do the
// two things it can wait on count:
//
//   - its own managed shells (runningOwnedShellJobs, filtered by job.OwnedShell), and
//   - the descendant delegates still open below it, from this delegate's own
//     subtree minus any run that is terminal and minus any branch the drain
//     abandoned at its current generation.
//
// A delegate mid-turn that merely started a background shell or a subagent has
// the counts and no hold — it is still working, and its row must keep saying
// so.
//
// A delegate with no live runtime — a retained read, or a released delegate —
// is not held, because entering the drain appends no durable event for a
// retained read to fold. Both callers leave the row's fields at their zero
// value then, and the wire omits them: "no fact", never "known free".
//
// An unstated start time counts as neither the oldest nor zero: a job whose
// record has no start cannot claim to be the oldest wait.
func (c *delegateTreeController) sampleDrainHoldLocked(delegateID string) delegateHoldSample {
	if c == nil || delegateID == "" {
		return delegateHoldSample{}
	}
	runtime := c.liveRuntimeLocked(delegateID)
	if runtime == nil || !runtime.drainHeld.Load() {
		return delegateHoldSample{}
	}
	var sample delegateHoldSample
	if runtime.jobManager != nil {
		if count, oldest := runtime.jobManager.runningOwnedShellJobs(); count > 0 {
			sample.heldJobs, sample.jobCount, sample.oldestJob = true, count, oldest
		}
	}
	running := 0
	c.walkSubtreeLocked(delegateID, func(parentID, childID string) bool {
		aggregate := c.durable[childID]
		if c.childDrainAbandonedLocked(parentID, aggregate) {
			// Match treeHasOutstandingWorkBesidesOwnJobs: an abandoned branch
			// is not a wait.
			return false
		}
		if aggregate != nil && !delegateRunTerminal(aggregate.LatestOutcome, aggregate.CurrentRunOpen) {
			running++
		}
		return true
	})
	if running > 0 {
		sample.heldSubagents, sample.subagentCount = true, running
	}
	return sample
}

// childDrainAbandonedLocked reports whether the parent delegate's own session
// gave up waiting on childID's current generation. The stamp lives on that
// session's delegateDrain policy, whose mutex session.go documents as a leaf,
// so reading it here costs no lock-order inversion. The caller holds c.mu.
func (c *delegateTreeController) childDrainAbandonedLocked(parentID string, aggregate *delegatestore.Aggregate) bool {
	if aggregate == nil || aggregate.Descriptor.ChildSessionID == "" {
		return false
	}
	parent := c.liveRuntimeLocked(parentID)
	if parent == nil {
		return false
	}
	parent.delegateDrain.Lock()
	defer parent.delegateDrain.Unlock()
	return parent.delegateDrain.AbandonedAtGenerationLocked(aggregate.Descriptor.ChildSessionID, aggregate.Generation)
}

// drainHoldForDelegateLocked samples the delegate's hold and returns the
// sequence that orders it. The caller holds c.mu.
func (c *delegateTreeController) drainHoldForDelegateLocked(delegateID string) (delegateHoldSample, uint64) {
	if c == nil || delegateID == "" {
		return delegateHoldSample{}, 0
	}
	if c.liveRuntimeLocked(delegateID) == nil {
		return delegateHoldSample{}, 0
	}
	sample := c.sampleDrainHoldLocked(delegateID)
	return sample, c.holdSequenceForLocked(delegateID, sample)
}

// changedDrainHoldAncestorsLocked returns snapshots of the live ancestors whose
// drain hold has moved but which the plan does not already publish.
//
// An ancestor parked in its drain publishes nothing of its own when the shape
// of its wait changes: a descendant finishing appends no event for the
// ancestor, and its drainHeld flag does not move. Only an event from the
// descendant itself reaches the tree, so the descendant's publication must also
// carry the ancestors whose sampled hold it just changed — otherwise a
// coordinator's row would keep the count it had when it parked.
//
// The walk is cycle-safe over a corrupt journal's parent loop, and it stops at
// a released ancestor (no live runtime), whose own release frame closes the
// wait it could have been reporting. The caller holds c.mu.
func (c *delegateTreeController) changedDrainHoldAncestorsLocked(rows []delegateSnapshot) []delegateSnapshot {
	if c == nil || len(rows) == 0 {
		return nil
	}
	already := make(map[string]struct{}, len(rows))
	for _, row := range rows {
		already[row.id] = struct{}{}
	}
	visited := make(map[string]struct{})
	changed := make([]string, 0, len(rows))
	for _, row := range rows {
		current := row.parentID
		for current != "" {
			if _, seen := visited[current]; seen {
				break
			}
			visited[current] = struct{}{}
			aggregate := c.durable[current]
			if aggregate == nil {
				break
			}
			if _, dup := already[current]; !dup {
				if c.liveRuntimeLocked(current) != nil {
					sample := c.sampleDrainHoldLocked(current)
					prior, known := c.publishedHoldSamples[current]
					// Never published: a nonzero sample is news, the zero one is not.
					moved := sample != (delegateHoldSample{})
					if known {
						moved = prior != sample
					}
					if moved {
						changed = append(changed, current)
					}
				}
			}
			current = aggregate.Descriptor.ParentDelegateID
		}
	}
	if len(changed) == 0 {
		return nil
	}
	slices.Sort(changed)
	return c.captureDelegateSnapshotsLocked(changed)
}

// holdSequenceForLocked returns the sequence number of this delegate's sampled
// hold, bumping it when the sample differs from the last one handed out.
//
// The hold is a per-row fact, but its samples travel through code that can
// reorder them: a publisher that sampled the hold and then paused can send
// after a later sample, and a client can receive a page captured before a
// frame after that frame. Ordering by the projection revision cannot fix that,
// because both edges of the hold arrive at the revision the row already
// carries. One counter bumped here — under the same controller lock that
// guards live state — gives every consumer a single order to obey: apply the
// highest sequence, ignore anything older.
//
// The bump is keyed on the sampled value, so re-reading an unchanged hold
// returns the same sequence and publishes nothing. The caller holds c.mu.
func (c *delegateTreeController) holdSequenceForLocked(delegateID string, sample delegateHoldSample) uint64 {
	prior, ok := c.holdSamples[delegateID]
	if ok && prior.sample == sample {
		return prior.sequence
	}
	if !ok && sample == (delegateHoldSample{}) {
		return 0
	}
	c.holdSequences++
	if c.holdSamples == nil {
		c.holdSamples = make(map[string]delegateHoldEntry, len(c.live))
	}
	c.holdSamples[delegateID] = delegateHoldEntry{sample: sample, sequence: c.holdSequences}
	return c.holdSequences
}

// recordPublishedHoldSampleLocked records the last hold sample emitted in a
// delegate/updated frame so ancestor change detection ignores read-only samples.
// The caller holds c.mu.
func (c *delegateTreeController) recordPublishedHoldSampleLocked(delegateID string, sample delegateHoldSample) {
	if c == nil || delegateID == "" {
		return
	}
	if _, ok := c.publishedHoldSamples[delegateID]; !ok && sample == (delegateHoldSample{}) {
		return
	}
	if c.publishedHoldSamples == nil {
		c.publishedHoldSamples = make(map[string]delegateHoldSample, len(c.live))
	}
	c.publishedHoldSamples[delegateID] = sample
}

// watchClearAuthority reports whether the calling session may clear a
// receiver-keyed watch. Clear authority follows receiver direction — a source
// delegate may NOT clear its ancestor's watch on it, and a sibling may not
// clear another sibling's. actorSessionID verifies root identity directly: an
// empty owningDelegateID alone is NOT evidence of being the root (a
// non-delegate subagent that inherits the controller also has one), so only the
// session that IS the root runtime gets the root grant.
//
// For a delegate-keyed receiver the actor must be the receiver delegate's
// ancestor (or root). For a session-keyed receiver (empty receiverDelegateID,
// the configureDescendantReceiverWatch shape) the receiver session itself may
// always clear, root may clear any, and a delegate may clear when it is an
// ancestor of the delegate that anchors the receiver session — the delegate that
// owns it directly, or the nearest delegate ancestor of an ordinary nested
// subagent session. Both shapes resolve to one anchor delegate, so the
// root/ancestor rule is applied once.
func (c *delegateTreeController) watchClearAuthority(actorSessionID, actorDelegateID, receiverSessionID, receiverDelegateID string) bool {
	if c == nil {
		return false
	}
	anchor := receiverDelegateID
	if anchor == "" {
		if receiverSessionID == "" {
			return false
		}
		// The receiving session may always clear a watch that delivers to it.
		if receiverSessionID == actorSessionID {
			return true
		}
		// Resolved before taking c.mu: the runtime-tree walk takes subagent
		// locks, which must not nest under c.mu.
		anchor = c.delegateAnchoringSession(receiverSessionID)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if actorDelegateID == "" {
		if actorSessionID != c.rootSessionID {
			// A non-delegate subagent that inherited the controller: no
			// receiver-keyed watch authority at all — it is nobody's
			// ancestor in the delegate tree.
			return false
		}
		// The root session is the ancestor of every delegate it can stop
		// (authorizeMutationLocked admits only direct children, plus root).
		return true
	}
	return anchor != "" && c.delegateIsAncestorLocked(actorDelegateID, anchor)
}

func (c *delegateTreeController) stableWorktreeSnapshotForOwner(owner *Session, delegateID string) (delegateWorktreeSnapshot, error) {
	if c == nil || owner == nil {
		return delegateWorktreeSnapshot{}, errDelegateNotControllable
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	aggregate, err := c.stableWorktreeOwnedAggregateLocked(owner, delegateID)
	if err != nil {
		return delegateWorktreeSnapshot{}, err
	}
	return c.stableWorktreeSnapshotLocked(delegateID, aggregate), nil
}

// stableWorktreeOwnerError validates only the ownership and isolation checks a
// dispose refusal needs, without building the full snapshot.
func (c *delegateTreeController) stableWorktreeOwnerError(owner *Session, delegateID string) error {
	if c == nil || owner == nil {
		return errDelegateNotControllable
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	_, err := c.stableWorktreeOwnedAggregateLocked(owner, delegateID)
	return err
}

// stableWorktreeOwnedAggregateLocked is the shared ownership/isolation gate.
// Callers must hold c.mu.
func (c *delegateTreeController) stableWorktreeOwnedAggregateLocked(owner *Session, delegateID string) (*delegatestore.Aggregate, error) {
	aggregate := c.durable[delegateID]
	if aggregate == nil {
		return nil, errDelegateNotControllable
	}
	if !c.delegateOwnedBySessionLocked(owner, aggregate) {
		return nil, errDelegateNotControllable
	}
	if aggregate.Descriptor.Isolation != "worktree" {
		return nil, fmt.Errorf("delegate %s is not worktree-isolated", delegateID)
	}
	return aggregate, nil
}

func (c *delegateTreeController) stableWorktreeSnapshotLocked(delegateID string, aggregate *delegatestore.Aggregate) delegateWorktreeSnapshot {
	row := delegateWorktreeSnapshot{
		delegateID:         delegateID,
		descriptor:         cloneDelegateStartDescriptor(aggregate.Descriptor),
		phase:              aggregate.Phase,
		resumable:          aggregate.Resumable,
		notResumableReason: aggregate.NotResumableReason,
		currentRunOpen:     aggregate.CurrentRunOpen,
		pendingStopSeq:     aggregate.PendingStopSeq,
	}
	if live := c.live[delegateID]; live != nil {
		row.runtime = live.runtime
	}
	members := c.subtreeMembersLocked(delegateID)
	row.active = c.stableWorktreeSubtreeActiveLocked(members) || c.runtimeReclamationIntersectsProcessWorkLocked(members)
	return row
}

func (c *delegateTreeController) stableWorktreeSubtreeActiveLocked(members map[string]struct{}) bool {
	for id := range members {
		aggregate := c.durable[id]
		if aggregate == nil {
			continue
		}
		if aggregate.CurrentRunOpen || aggregate.PendingStopSeq != 0 || aggregate.Phase == delegatestore.PhaseRunning || aggregate.Phase == delegatestore.PhaseSettling || aggregate.Phase == delegatestore.PhaseStopping {
			return true
		}
	}
	return false
}

func (c *delegateTreeController) delegateOwnedBySessionLocked(owner *Session, aggregate *delegatestore.Aggregate) bool {
	if owner == nil || aggregate == nil || owner.delegateController != c {
		return false
	}
	parentID := aggregate.Descriptor.ParentDelegateID
	if owner.owningDelegateID == "" {
		return parentID == "" && owner.id == c.rootSessionID && aggregate.Descriptor.OwnerSessionID == c.rootSessionID
	}
	return parentID == owner.owningDelegateID
}

// delegateOwnerCanInstructTool resolves the direct parent that will receive a
// delegate's report. Terminal reports are assembled by the root runtime, so
// the reporter's own tool registry is not necessarily the recipient's.
func (c *delegateTreeController) delegateOwnerCanInstructTool(reporter *Session, desc delegatestore.Descriptor, toolName string) bool {
	if c == nil || reporter == nil || reporter.delegateController != c || desc.OwnerSessionID != c.rootSessionID {
		return false
	}
	if desc.ParentDelegateID == "" {
		return reporter.id == c.rootSessionID && reporter.owningDelegateID == "" && reporter.canInstructTool(toolName)
	}

	c.mu.Lock()
	parent := c.durable[desc.ParentDelegateID]
	if parent == nil || parent.Descriptor.OwnerSessionID != c.rootSessionID {
		c.mu.Unlock()
		return false
	}
	parentSessionID := parent.Descriptor.ChildSessionID
	toolCeiling := append([]string(nil), parent.Descriptor.ToolNameCeiling...)
	var ownerRuntime *Session
	if live := c.live[desc.ParentDelegateID]; live != nil {
		ownerRuntime = live.runtime
		if ownerRuntime == nil && live.binding != nil {
			ownerRuntime = live.binding.Runtime()
		}
	}
	c.mu.Unlock()

	if reporter.id == parentSessionID && reporter.owningDelegateID == desc.ParentDelegateID {
		return reporter.canInstructTool(toolName)
	}
	if ownerRuntime != nil {
		if ownerRuntime.id != parentSessionID || ownerRuntime.owningDelegateID != desc.ParentDelegateID || ownerRuntime.delegateController != c {
			return false
		}
		return ownerRuntime.canInstructTool(toolName)
	}
	return slices.Contains(toolCeiling, toolName)
}

// hasWakePendingDelegateFor reports whether owner has any direct delegate in a
// non-terminal phase (running/settling/stopping — a report or terminal
// notification is guaranteed). It is the goal gate's early-exit existence
// scan: same delegateRowVisibleTo base-row filter as delegateRowsForSession
// (see that helper for the visibility rule) and the same wake-capable phase
// set as Session.hasWakePendingDependents, so the hold keys on exactly the
// delegates the session can see — but without Snapshot()'s full-tree JSON
// clones and row sort.
func (c *delegateTreeController) hasWakePendingDelegateFor(owner *Session) bool {
	return c.wakePendingDelegateCountFor(owner, 1) > 0
}

// wakePendingDelegateCountFor counts visible running/settling/stopping
// delegates owned by owner, stopping early once limit > 0 matches are found.
func (c *delegateTreeController) wakePendingDelegateCountFor(owner *Session, limit int) int {
	if c == nil || owner == nil || owner.delegateController != c {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	count := 0
	for _, aggregate := range c.durable {
		if aggregate.Phase != delegatestore.PhaseRunning && aggregate.Phase != delegatestore.PhaseSettling && aggregate.Phase != delegatestore.PhaseStopping {
			continue
		}
		if !delegateRowVisibleTo(owner, aggregate.Descriptor.ParentDelegateID, aggregate.Descriptor.OwnerSessionID, aggregate.Descriptor.VisibleSessionID) {
			continue
		}
		count++
		if limit > 0 && count >= limit {
			return count
		}
	}
	return count
}

// delegateRowVisibleTo is the base-row visibility filter the session's stable
// delegate listings are built on: a row is visible to s when it hangs off s's
// own delegate slot (parentID == s.owningDelegateID) and was created within it.
// ParentDelegateID identifies logical ownership and a delegate id belongs to one
// creator, so for a nested row the parentage check alone proves the row came
// from s's delegation chain, including a non-delegate subagent running under s.
// Root-level rows belong to the physical root that admitted the runtime
// (OwnerSessionID) and to the session that ran the create
// (VisibleSessionID, issue #4904; descriptors that predate it fall back to the
// owner). delegateRowsForSession and the goal gate's
// hasWakePendingDelegateFor both key on it so the hold cannot see a delegate
// the session's own listings would not show.
func delegateRowVisibleTo(s *Session, parentID, ownerSessionID, visibleSessionID string) bool {
	if parentID != s.owningDelegateID {
		return false
	}
	if parentID != "" {
		return true
	}
	creator := delegateCreatorSessionID(visibleSessionID, ownerSessionID)
	return ownerSessionID == "" || creator == s.id || ownerSessionID == s.id
}

// delegateCreatorSessionID is the session that ran a delegate's create — the
// identity a session's own delegate listings must key on. ReserveCreate
// records the physical root that admitted the runtime as OwnerSessionID and
// the creating session as VisibleSessionID (issue #4904); only descriptors
// written before that split fall back to the owner.
func delegateCreatorSessionID(visibleSessionID, ownerSessionID string) string {
	if visibleSessionID != "" {
		return visibleSessionID
	}
	return ownerSessionID
}

// closeStableWorktreeResumability atomically revalidates that a direct-owned
// subtree is quiescent and fsyncs its permanent worktree-disposal closure.
// allowControllerClose is used only by the already-fenced root close path.
func (c *delegateTreeController) closeStableWorktreeResumability(owner *Session, delegateID, reason string, allowControllerClose bool) (delegateWorktreeSnapshot, bool, delegateMutationPlans, error) {
	if c == nil || owner == nil {
		return delegateWorktreeSnapshot{}, false, delegateMutationPlans{}, errDelegateNotControllable
	}
	c.mu.Lock()
	for {
		if c.closing && !allowControllerClose {
			c.mu.Unlock()
			return delegateWorktreeSnapshot{}, false, delegateMutationPlans{}, errDelegateTargetBusy
		}
		if blocker := c.attentionStartBlockerLocked(delegateID); blocker != nil {
			c.mu.Unlock()
			<-blocker
			c.mu.Lock()
			continue
		}
		break
	}
	defer c.mu.Unlock()
	aggregate := c.durable[delegateID]
	if aggregate == nil || !c.delegateOwnedBySessionLocked(owner, aggregate) {
		return delegateWorktreeSnapshot{}, false, delegateMutationPlans{}, errDelegateNotControllable
	}
	if aggregate.Descriptor.Isolation != "worktree" {
		return delegateWorktreeSnapshot{}, false, delegateMutationPlans{}, fmt.Errorf("delegate %s is not worktree-isolated", delegateID)
	}
	members := c.subtreeMembersLocked(delegateID)
	if c.stableWorktreeSubtreeActiveLocked(members) || c.runtimeReclamationIntersectsProcessWorkLocked(members) {
		return delegateWorktreeSnapshot{}, false, delegateMutationPlans{}, errDelegateTargetBusy
	}
	if strings.TrimSpace(reason) == "" {
		return delegateWorktreeSnapshot{}, false, delegateMutationPlans{}, errDelegateTargetBusy
	}
	if !aggregate.Resumable {
		return c.stableWorktreeSnapshotLocked(delegateID, aggregate), true, delegateMutationPlans{}, nil
	}
	plan, err := c.appendResumabilityClosureLocked(delegateID, delegatestore.Event{
		Kind:       delegatestore.EventDelegateResumabilityClosed,
		DelegateID: delegateID,
		ResumabilityClosed: &delegatestore.ResumabilityClosed{
			Reason: reason,
		},
	})
	if err != nil {
		return delegateWorktreeSnapshot{}, false, delegateMutationPlans{}, err
	}
	row := c.stableWorktreeSnapshotLocked(delegateID, c.durable[delegateID])
	return row, false, delegateMutationPlans{updates: []delegateUpdatePlan{plan}}, nil
}

// sharedWorkspaceLaneRemovalReason is the durable resumability-closure reason
// for a non-worktree delegate whose shared workspace lane is removed. The
// delegate ran in the lane itself; once the lane is gone there is no working
// directory to resume it into.
const sharedWorkspaceLaneRemovalReason = "workspace_lane_removed"

// closeSharedDelegateResumability permanently closes a direct-owned,
// non-worktree delegate's resumability. It is the shared-workspace sibling of
// closeStableWorktreeResumability: no lane is torn down here, but the record
// must stop looking resumable at a working directory this operation is about to
// remove (#1610). Quiescence is revalidated under the controller lock, so a
// child that became active after the caller's scan refuses with
// errDelegateTargetBusy.
func (c *delegateTreeController) closeSharedDelegateResumability(owner *Session, delegateID, reason string) (delegateMutationPlans, error) {
	if c == nil || owner == nil {
		return delegateMutationPlans{}, errDelegateNotControllable
	}
	c.mu.Lock()
	for {
		if c.closing {
			c.mu.Unlock()
			return delegateMutationPlans{}, errDelegateTargetBusy
		}
		if blocker := c.attentionStartBlockerLocked(delegateID); blocker != nil {
			c.mu.Unlock()
			<-blocker
			c.mu.Lock()
			continue
		}
		break
	}
	defer c.mu.Unlock()
	aggregate := c.durable[delegateID]
	if aggregate == nil || !c.delegateOwnedBySessionLocked(owner, aggregate) {
		return delegateMutationPlans{}, errDelegateNotControllable
	}
	if aggregate.Descriptor.Isolation == "worktree" {
		return delegateMutationPlans{}, fmt.Errorf("delegate %s is worktree-isolated", delegateID)
	}
	members := c.subtreeMembersLocked(delegateID)
	if c.stableWorktreeSubtreeActiveLocked(members) || c.runtimeReclamationIntersectsProcessWorkLocked(members) {
		return delegateMutationPlans{}, errDelegateTargetBusy
	}
	if strings.TrimSpace(reason) == "" {
		return delegateMutationPlans{}, errDelegateTargetBusy
	}
	if !aggregate.Resumable {
		return delegateMutationPlans{}, nil
	}
	plan, err := c.appendResumabilityClosureLocked(delegateID, delegatestore.Event{
		Kind:       delegatestore.EventDelegateResumabilityClosed,
		DelegateID: delegateID,
		ResumabilityClosed: &delegatestore.ResumabilityClosed{
			Reason: reason,
		},
	})
	if err != nil {
		return delegateMutationPlans{}, err
	}
	return delegateMutationPlans{updates: []delegateUpdatePlan{plan}}, nil
}

func (c *delegateTreeController) exactLeaseLocked(lease delegateLease) (*delegatestore.Aggregate, *delegateLiveState, error) {
	aggregate := c.durable[lease.delegateID]
	live := c.live[lease.delegateID]
	var binding *children.Generation[delegateLease, *Session]
	if live != nil && live.binding != nil {
		binding = &live.binding.Generation
	}
	switch binding.Check(lease, aggregate) {
	case children.Expired:
		return nil, nil, fmt.Errorf("%w: %s generation %d", errDelegateStaleLease, lease.delegateID, lease.generation)
	case children.Unbound:
		return nil, nil, fmt.Errorf("%w: %s generation %d has no exact binding", errDelegateStaleLease, lease.delegateID, lease.generation)
	}
	return aggregate, live, nil
}

func (c *delegateTreeController) completionEvidenceLocked(lease delegateLease) (*children.Evidence[delegateFinish], error) {
	_, live, err := c.exactLeaseLocked(lease)
	if err != nil {
		return nil, err
	}
	if live.binding.evidence == nil {
		return nil, fmt.Errorf("%w: %s generation %d has no exact evidence", errDelegateStaleLease, lease.delegateID, lease.generation)
	}
	return live.binding.evidence, nil
}

func (c *delegateTreeController) escalateCompletionRequirement(lease delegateLease) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.escalateCompletionRequirementLocked(lease)
}

func (c *delegateTreeController) escalateCompletionRequirementLocked(lease delegateLease) error {
	decision := c.reduceWorkAdmittedIntent(finishIntent{lease: lease})
	return decision.err
}

func (c *delegateTreeController) canRecordAttentionNoAction(lease delegateLease) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	decision := c.reduceCanAttentionNoActionIntent(finishIntent{lease: lease})
	return decision.recorded, decision.err
}

func (c *delegateTreeController) recordAttentionNoAction(lease delegateLease) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	decision := c.reduceAttentionNoActionIntent(finishIntent{lease: lease})
	return decision.recorded, decision.err
}

func (c *delegateTreeController) recordTerminalSeen(lease delegateLease) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	decision := c.reduceTerminalSeenIntent(finishIntent{lease: lease})
	return decision.err
}

func (c *delegateTreeController) admitLeaseLocked(lease delegateLease, phases ...delegatestore.Phase) (*delegatestore.Aggregate, *delegateLiveState, error) {
	if c.closing {
		return nil, nil, errDelegateTargetBusy
	}
	if c.reclamationCoversLocked(lease.delegateID) {
		return nil, nil, errDelegateTargetBusy
	}
	aggregate, live, err := c.exactLeaseLocked(lease)
	if err != nil {
		return nil, nil, err
	}
	if live.recoveryRequired || aggregate.PendingStopSeq != 0 || !aggregate.Resumable || live.binding == nil || !live.binding.Ready() {
		return nil, nil, errDelegateTargetBusy
	}
	if blocked, _ := c.ancestorFenceLocked(aggregate.Descriptor.ParentDelegateID); blocked {
		return nil, nil, errDelegateTargetBusy
	}
	if slices.Contains(phases, aggregate.Phase) {
		return aggregate, live, nil
	}
	return nil, nil, errDelegateTargetBusy
}

// ancestorFenceLocked walks the ancestor chain starting at parentID and
// reports whether any ancestor refuses work under it -- the same policy
// admitLeaseLocked applies to running leases. closedAncestorID identifies the
// nearest ancestor whose refusal is permanent: resumability closes
// monotonically (no event reopens it), so a missing or non-resumable ancestor
// can never admit this subtree again. PhaseClosed needs no separate check
// because every fold transition into it requires !Resumable.
//
// A blocked result with an empty closedAncestorID is transient -- a pending
// subtree stop that clears when the stop completes. The controller's own APIs
// never leave a delegate outside the stop that covers its ancestor (the stop
// request marks whole subtrees and creation under a stop is refused), so
// callers that already checked the delegate's own PendingStopSeq reach this
// branch only through a journal the fold accepts but this controller did not
// emit; parking, not escalating, is the safe answer for such a journal.
func (c *delegateTreeController) ancestorFenceLocked(parentID string) (blocked bool, closedAncestorID string) {
	for ancestorID := parentID; ancestorID != ""; {
		ancestor := c.durable[ancestorID]
		if ancestor == nil || !ancestor.Resumable {
			return true, ancestorID
		}
		if ancestor.PendingStopSeq != 0 {
			return true, ""
		}
		ancestorID = ancestor.Descriptor.ParentDelegateID
	}
	return false, ""
}

func (c *delegateTreeController) Snapshot() delegateUpdatePlan {
	c.mu.Lock()
	defer c.mu.Unlock()
	ids := make([]string, 0, len(c.durable))
	for id := range c.durable {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return delegateUpdatePlan{rows: c.captureDelegateSnapshotsLocked(ids)}
}

// settledDelegateStatus is a delegate's status and the aggregate it projects.
type settledDelegateStatus struct {
	aggregate *delegatestore.Aggregate
	status    DelegateStatusInfo
}

// sessionSubtreeStatuses projects, in id order, the delegates in sessionID's
// subtree (activityquery.SubtreeDelegateIDs): a session's own delegate roster. The
// status of a delegate that is not running is a function of its aggregate
// alone, and the store replaces an aggregate whenever it changes, so that
// status is projected once per aggregate. Rows share what they point at with
// later samples and are read-only.
func (c *delegateTreeController) sessionSubtreeStatuses(now time.Time, sessionID string) []DelegateStatusInfo {
	c.mu.Lock()
	defer c.mu.Unlock()
	ids := activityquery.SubtreeDelegateIDs(c.durable, sessionID)
	if len(ids) == 0 {
		return nil
	}
	if c.settledStatuses == nil {
		c.settledStatuses = make(map[string]settledDelegateStatus)
	}
	statuses := make([]DelegateStatusInfo, 0, len(ids))
	for _, id := range ids {
		aggregate := c.durable[id]
		settled := c.live[id] == nil && !aggregate.CurrentRunOpen
		if kept, ok := c.settledStatuses[id]; settled && ok && kept.aggregate == aggregate {
			statuses = append(statuses, kept.status)
			continue
		}
		status := delegateStatusInfoFromSnapshot(now, c.rootSessionID, c.captureDelegateSnapshotLocked(id))
		if settled {
			c.settledStatuses[id] = settledDelegateStatus{aggregate: aggregate, status: status}
		} else {
			delete(c.settledStatuses, id)
		}
		statuses = append(statuses, status)
	}
	return statuses
}

// snapshotsForChildSession captures, in id order, only the delegates whose
// descriptor names childSessionID. The per-child drive gates ask for one
// child's row every round, so capturing the whole tree here would make a
// round cost O(children^2) copies.
func (c *delegateTreeController) snapshotsForChildSession(childSessionID string) []delegateSnapshot {
	c.mu.Lock()
	defer c.mu.Unlock()
	var ids []string
	for id, aggregate := range c.durable {
		if aggregate != nil && aggregate.Descriptor.ChildSessionID == childSessionID {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return c.captureDelegateSnapshotsLocked(ids)
}

// blockingDelegateIDs returns this session's direct child delegates whose
// current run has a live inline waiter. The controller owns both pieces of
// state, so this is the authoritative dependency check: a running delegate
// without a waiter is background work, while a waiter that outlived its
// current run is stale.
func (c *delegateTreeController) blockingDelegateIDs(rootSessionID, parentDelegateID string) []string {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if rootSessionID == "" {
		rootSessionID = c.rootSessionID
	}
	ids := make([]string, 0)
	for id, aggregate := range c.durable {
		if aggregate == nil || aggregate.Descriptor.OwnerSessionID != rootSessionID || aggregate.Descriptor.ParentDelegateID != parentDelegateID || !aggregate.CurrentRunOpen {
			continue
		}
		live := c.live[id]
		if live == nil || len(live.waiters) == 0 {
			continue
		}
		for generation, waiter := range live.waiters {
			if waiter != nil && generation == aggregate.Generation && waiter.generation == aggregate.Generation {
				ids = append(ids, id)
				break
			}
		}
	}
	slices.Sort(ids)
	return ids
}

func (c *delegateTreeController) emitDelegateUpdate(plan delegateUpdatePlan) {
	if c == nil {
		return
	}
	c.mu.Lock()
	emit := c.emitUpdate
	c.mu.Unlock()
	if emit != nil {
		emit(plan)
	}
}

func (c *delegateTreeController) emitDelegateUpdates(plans delegateMutationPlans) {
	for _, plan := range plans.updates {
		c.emitDelegateUpdate(plan)
	}
}

func (c *delegateTreeController) capturedPlanLocked(id string) delegateUpdatePlan {
	return delegateUpdatePlan{rows: []delegateSnapshot{c.captureDelegateSnapshotLocked(id)}}
}

// publishDelegateHold emits one delegate update for delegateID so a loaded row
// learns that its drain hold just changed. A row loaded before the hold was
// set has no other signal: the transition moves no durable field, and the
// client drops a same-revision frame whose mutating fields it cannot order, so
// a plain notification would not land. The plan is captured under the
// controller lock and emitted outside it, exactly as the other publications do.
//
// A clear sample is skipped when no hold can still be showing to a consumer:
// the last sample a read handed out and the last sample published in a frame
// are both clear. No row can carry a wait then, so the emit would only make an
// open activity view reread an unchanged row. A clear that ends an outstanding
// hold still publishes, whether the hold was seen by a read or by a published
// frame, because that consumer's row carries the wait.
func (c *delegateTreeController) publishDelegateHold(sessionID, delegateID string) {
	if c == nil || delegateID == "" {
		return
	}
	c.mu.Lock()
	if live := c.live[delegateID]; live == nil || live.runtime == nil || live.runtime.ID() != sessionID {
		// Not this delegate's live runtime: a released or replaced child cannot
		// hold anything open, and naming its row would resurrect a settled one.
		c.mu.Unlock()
		return
	}
	if !c.holdOutstandingLocked(delegateID) && c.sampleDrainHoldLocked(delegateID) == (delegateHoldSample{}) {
		c.mu.Unlock()
		return
	}
	plan := c.capturedPlanLocked(delegateID)
	c.mu.Unlock()
	c.emitDelegateUpdate(plan)
}

// publishAncestorHoldsAfterAbandonment publishes the abandoned delegate's row
// so the ancestor join republishes every parked ancestor whose count changed.
// The abandoned delegate's immediate parent may be mid-turn with no hold of its
// own, so seeding from the holder's row would publish nothing; the abandoned
// row's own event is what carries the ancestors.
func (c *delegateTreeController) publishAncestorHoldsAfterAbandonment(delegateID string) {
	if c == nil || delegateID == "" {
		return
	}
	c.mu.Lock()
	aggregate := c.durable[delegateID]
	if aggregate == nil || aggregate.Descriptor.ParentDelegateID == "" {
		c.mu.Unlock()
		return
	}
	plan := c.capturedPlanLocked(delegateID)
	c.mu.Unlock()
	c.emitDelegateUpdate(plan)
}

// holdOutstandingLocked reports whether a drain hold for delegateID may still
// be showing to a consumer: the last sample a read handed out or a frame
// published was nonzero and has not been cleared since. The caller holds c.mu.
func (c *delegateTreeController) holdOutstandingLocked(delegateID string) bool {
	return c.holdSamples[delegateID].sample != (delegateHoldSample{}) ||
		c.publishedHoldSamples[delegateID] != (delegateHoldSample{})
}

func (c *delegateTreeController) appendResumabilityClosureLocked(delegateID string, events ...delegatestore.Event) (delegateUpdatePlan, error) {
	members := c.subtreeMembersLocked(delegateID)
	revisions := make(map[string]uint64, len(members))
	for id := range members {
		revisions[id] = c.durable[id].ProjectionRevision
	}
	if _, err := c.appendLocked(events...); err != nil {
		return delegateUpdatePlan{}, err
	}
	ids := make([]string, 0, len(members))
	for id, revision := range revisions {
		if c.durable[id].ProjectionRevision != revision {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return delegateUpdatePlan{rows: c.captureDelegateSnapshotsLocked(ids)}, nil
}

// captureDelegateSnapshotsLocked captures ids' rows, in the order given.
func (c *delegateTreeController) captureDelegateSnapshotsLocked(ids []string) []delegateSnapshot {
	rows := make([]delegateSnapshot, 0, len(ids))
	for _, id := range ids {
		rows = append(rows, c.captureDelegateSnapshotLocked(id))
	}
	return rows
}

func (c *delegateTreeController) captureDelegateSnapshotLocked(id string) delegateSnapshot {
	snapshot := captureDelegateSnapshot(c.durable[id])
	if live := c.live[id]; live != nil {
		if live.activityAt.After(snapshot.latestActivityAt) {
			snapshot.latestActivityAt = live.activityAt
		}
		snapshot.activityReports = live.activityReports
		if live.productiveActivityAt.After(snapshot.latestProductiveActivityAt) {
			snapshot.latestProductiveActivityAt = live.productiveActivityAt
		}
		// The live line overlays only an open run. A settled generation's
		// live state is cleared at release, after the non-resumable closure
		// plan has already captured its terminal rows — an ungated overlay
		// would resurrect the settled run's intent in that terminal frame
		// while the read after release shows it cleared.
		if snapshot.currentRunOpen {
			snapshot.latestIntent = activityquery.DelegateDisplayIntent(live.intent, snapshot.latestIntent)
		}
	}
	return snapshot
}

// admittedTurns reports the live admitted delegate-turn count and its cap under
// the controller lock, so callers read one consistent occupancy snapshot.
func (c *delegateTreeController) admittedTurns() (inUse, limit int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return int64(c.turnsInUse), int64(c.turnLimit)
}

// admittedDrives reports the live admitted attention-drive count under the
// controller lock, so callers read one consistent occupancy snapshot.
func (c *delegateTreeController) admittedDrives() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return int64(c.drivesInUse)
}

// captureDelegateSnapshot projects one aggregate. The store replaces an
// aggregate an event reaches and never edits one in place, so the snapshot
// shares its terminal packet, which is read-only to every holder.
func captureDelegateSnapshot(aggregate *delegatestore.Aggregate) delegateSnapshot {
	lifecycle := delegateLifecycleRunning
	if aggregate.Phase == delegatestore.PhaseIdle || aggregate.Phase == delegatestore.PhaseClosed {
		lifecycle = delegateLifecycleIdle
	}
	var outcome *delegatestore.Outcome
	if aggregate.LatestOutcome != nil {
		value := *aggregate.LatestOutcome
		if aggregate.LatestOutcome.Resumable != nil {
			resumable := *aggregate.LatestOutcome.Resumable
			value.Resumable = &resumable
		}
		outcome = &value
	}
	return delegateSnapshot{
		id:                         aggregate.DelegateID,
		parentID:                   aggregate.Descriptor.ParentDelegateID,
		descriptor:                 cloneDelegateStartDescriptor(aggregate.Descriptor),
		generation:                 aggregate.Generation,
		lifecycle:                  lifecycle,
		phase:                      aggregate.Phase,
		currentRunOpen:             aggregate.CurrentRunOpen,
		runStartedAt:               aggregate.RunStartedAt,
		resumable:                  aggregate.Resumable,
		needsAttention:             aggregate.NeedsAttention,
		revision:                   aggregate.ProjectionRevision,
		transcriptRef:              aggregate.Descriptor.TranscriptRef,
		notResumableReason:         aggregate.NotResumableReason,
		latestActivityAt:           aggregate.LatestActivityAt,
		latestProductiveActivityAt: aggregate.LatestActivityAt,
		pendingStopSeq:             aggregate.PendingStopSeq,
		pendingStopAt:              aggregate.PendingStopAt,
		lastOutcome:                outcome,
		latestPacket:               aggregate.LatestPacket,
		latestIntent:               aggregate.LatestIntent,
	}
}

// SavedDelegateMeta delegates to delegatetree.SavedDelegateMeta using the
// package's shared historical fold cache.
func SavedDelegateMeta(ctx context.Context, stateDir, childSessionID string) (schema.SessionMeta, error) {
	return delegatetree.SavedDelegateMeta(ctx, stateDir, childSessionID, historicalDelegateFoldCache, scanDelegateJournal)
}

func advertiseArtifactsDir(dir string) string {
	return delegatetree.AdvertiseArtifactsDir(dir)
}

type delegateWorkToken struct{ processID uint64 }

type delegateShellWork struct {
	token     delegateWorkToken
	owner     delegateLease
	jobID     string
	cancel    context.CancelFunc
	committed bool
}

func (c *delegateTreeController) shellAdmission(owner delegateLease) job.ShellAdmission {
	if c == nil || owner.delegateID == "" {
		return nil
	}
	return func(jobID string) (*job.ShellReceipt, error) {
		token, err := c.BeginShellWork(owner)
		if err != nil {
			return nil, err
		}
		return job.NewShellReceipt(
			func(cancel context.CancelFunc) (bool, error) { return c.CommitShellWork(token, jobID, cancel) },
			func() { _ = c.AbortShellWork(token) },
			func() { _, _ = c.ReportShellFinished(token, jobID) },
		), nil
	}
}

func (c *delegateTreeController) BeginShellWork(owner delegateLease) (delegateWorkToken, error) {
	release, err := c.beginRetirementMutation()
	if err != nil {
		return delegateWorkToken{}, err
	}
	defer release()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closing {
		return delegateWorkToken{}, errDelegateTargetBusy
	}
	if _, _, err := c.admitLeaseLocked(owner, delegatestore.PhaseRunning); err != nil {
		return delegateWorkToken{}, err
	}
	c.nextToken++
	token := delegateWorkToken{processID: c.nextToken}
	c.work[token.processID] = &delegateShellWork{token: token, owner: owner}
	c.evidenceVersion++
	return token, nil
}

func (c *delegateTreeController) CommitShellWork(token delegateWorkToken, shellJobID string, cancel context.CancelFunc) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	work := c.work[token.processID]
	stopCovered := work != nil && c.stopCoversLocked(work.owner.delegateID)
	cancelNow, err := delegatetree.ValidateShellWorkCommit(work != nil, work != nil && work.token == token, work != nil && work.committed, shellJobID, cancel, c.closing, stopCovered)
	if err != nil {
		return false, err
	}
	work.jobID, work.cancel, work.committed = shellJobID, cancel, true
	if stopCovered {
		c.stop.work[token] = shellJobID
	}
	c.evidenceVersion++
	return cancelNow, nil
}

func (c *delegateTreeController) deleteShellWorkLocked(token delegateWorkToken) {
	delete(c.work, token.processID)
	untrackStopLocked(c, func(s *delegateStopState) map[delegateWorkToken]string { return s.work }, token)
	c.evidenceVersion++
}

func (c *delegateTreeController) AbortShellWork(token delegateWorkToken) error {
	defer c.retirementChanged()
	c.mu.Lock()
	defer c.mu.Unlock()
	if work := c.work[token.processID]; work == nil || work.token != token || work.committed {
		return errDelegateStaleLease
	}
	c.deleteShellWorkLocked(token)
	return nil
}

func (c *delegateTreeController) ReportShellFinished(token delegateWorkToken, shellJobID string) (delegateMutationPlans, error) {
	defer c.retirementChanged()
	c.mu.Lock()
	defer c.mu.Unlock()
	if work := c.work[token.processID]; work == nil || work.token != token || !work.committed || work.jobID != shellJobID {
		return delegateMutationPlans{}, errDelegateStaleLease
	}
	c.deleteShellWorkLocked(token)
	return delegateMutationPlans{}, nil
}
