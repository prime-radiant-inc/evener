package agent

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v5"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/clock"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/runetrim"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/execsupport/fsatomic"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
)

var errJobManagerClosing = errors.New("job manager is closing")
var errJobIDAllocationExhausted = errors.New("job ID allocation exhausted")

const jobIDAllocationAttempts = 8

// errJobNotFoundSentinel is wrapped by every errJobNotFound value so
// programmatic callers (the jobs-panel readers) can detect a not-found
// lookup with errors.Is instead of matching the model-facing message text.
var errJobNotFoundSentinel = errors.New("job not found")

const (
	structuredResultReasonSchemaValidationFailed = "schema_validation_failed"
	structuredResultReasonSchemaResultMissing    = "schema_result_missing"
	structuredResultReasonSchemaResultTooLarge   = "schema_result_too_large"
	structuredResultReasonSchemaCaptureFailed    = "schema_capture_failed"
)

type terminalRecordPersistError struct {
	status jobstore.Status
	err    error
}

func (e *terminalRecordPersistError) Error() string {
	return "persist terminal job record: " + e.err.Error()
}

func (e *terminalRecordPersistError) Unwrap() error {
	return e.err
}

type jobManager struct {
	// retirementOwner is installed before publication and never rebound. Unlike
	// stable-parent routing, process admission follows the Session's atomic pointer.
	retirementOwner *Session
	mu              sync.Mutex
	// liveActivityFold folds this manager's own journal for the live activity
	// path. It lives here, not in the process-wide fold cache, so the activity
	// read has a committed boundary (this manager's store), a lifetime tied to
	// its waiters, and retention a descendant-heavy tree cannot evict. See
	// liveJobFold.
	liveActivityFold       liveJobFold
	watchActivityMu        sync.Mutex
	watchActivityReceivers map[string]struct{}
	watchNotifyMu          sync.Mutex
	watchPersistMu         sync.Mutex
	// watchPersistDone is non-nil while one watch-journal transition owns the
	// process-local serialization token. Waiters observe it under watchPersistMu
	// and wait only after releasing that mutex.
	watchPersistDone chan struct{}
	dir              string
	sessionID        string
	transcriptRef    string
	store            *jobstore.Store
	running          map[string]*runningJob
	// finishing holds the done channel of each run that has left running but
	// may still be closing its output or telling its owner. closeRuntimeState
	// waits on these as it does on running. Guarded by jm.mu.
	finishing []chan struct{}
	// noticesInFlight spans job finalization start or watch retirement through
	// notification enqueue.
	// Guarded by jm.mu, like running, which includes runs still finalizing.
	noticesInFlight int
	// timerHolds counts this session's own armed timers, plus every tick between
	// its fire and the enqueue of its notice. A fired one-shot is therefore
	// either held here or visible as a queued notification, never neither.
	// Written under jm.mu; read without it, because the delegate controller
	// reads it under its own mutex and jm.mu can be held across a journal write.
	timerHolds atomic.Int32
	// owedTimerEnds holds timers endOwnTimers ended whose end records the journal
	// has not accepted. They are out of watches and can never fire. Guarded by
	// jm.mu, like the retry that records them.
	owedTimerEnds     []watchConfigTerminalSnapshot
	owedTimerEndRetry backoffTimer
	watches           map[watchKey]*watchConfig
	terminalFlush     map[*watchConfig]bool
	// hubRosterReplacement serializes roster setup through failure cleanup.
	// Initialized under jm.mu, acquired without holding jm.mu or Session.mu.
	hubRosterReplacement chan struct{}
	// watchHistory is a bounded, latest-trimmed ring of watches that have left
	// the active set, surfaced by job_list so a fired-then-removed watch stays
	// legible. Guarded by jm.mu.
	watchHistory []watchHistoryEntry
	// deliveredWatchSendIDs is the set of watch-send delivery IDs that have
	// settled delivered, keyed by delivery_id. It is the delivered() oracle the
	// self-influence depth metric consults so a coalesced-away (never delivered)
	// predecessor cannot inflate depth. Guarded by jm.mu.
	deliveredWatchSendIDs map[string]struct{}
	// transcribedWatchSends holds the caller-frame delivery IDs whose frame is
	// already in the receiver's transcript but whose delivered marker has not
	// settled, each with its count of failed settle retries. A frame in it is
	// never rendered again: the rail only retries the settle
	// (settleTranscribedWatchSend). Guarded by jm.mu.
	transcribedWatchSends map[string]int
	// deliveringWatchSends is the set of watch-send delivery IDs a process-local
	// executor currently owns. deliverPendingWatchSend claims the id under jm.mu
	// before touching the store and releases it on every exit, so two executors
	// (the ancestor drain and the child turn-boundary flush) cannot both deliver
	// one send and race a re-appended pending behind its own Delivered marker
	// (#327). Guarded by jm.mu.
	deliveringWatchSends map[string]struct{}
	// supersededWatchSends holds the claimed delivery IDs a coalesced frame
	// replaced mid-delivery. Their receipts are released when the claim is,
	// whichever way the deliverer exits. Guarded by mu.
	supersededWatchSends map[string]struct{}
	// unsettledWatchSends holds the stable frames the receiver took whose
	// acknowledgement failed, until the frame settles or its receipt is
	// otherwise released. While one stays pending the next drain redelivers
	// it; once a coalesced frame replaces it, no redelivery will come, so the
	// replacement (or the release of a claim held across it) hands it to the
	// settlement retry. Guarded by mu.
	unsettledWatchSends map[string]pendingWatchSendDelivery
	// watchesLostAtRestore holds the durable records of the watches this restore
	// ended (clearUnrestoredActiveWatches), owed a callback-cancellation or send
	// end notice by noticeUnrestoredWatchEnds. Written once at construction, read
	// once in the restore sequence, both before the manager is shared.
	watchesLostAtRestore   []*jobstore.WatchRecord
	closing                bool
	appendEvent            func(jobstore.Event) error
	appendEvents           func([]jobstore.Event) error
	createOutput           outputStoreOpener
	newJobID               func(string) (string, error)
	appendAbandonSnapshots func([]watchSendTerminalSnapshot) ([]watchSendTerminalSnapshot, error)
	appendTeardown         func([]watchSendTerminalSnapshot, []watchConfigTerminalSnapshot) error
	appendRegistry         func([]jobstore.Event) error
	finalizeShellAsync     func(string, jobstore.Status, string, *int)
	emit                   func(events.EventKind, events.EventData, *provenance.Causal)

	forward          func(jobstore.Event) error
	parentJobID      string
	parentDelegateID string
	enqueue          func(jobNotification)
	// consume removes the owner's in-memory wake after the corresponding
	// terminal status result is durable in the session transcript.
	consume func(jobID string)
	// holdWake defers the owner's notification wake until the returned release
	// runs, so a group of notices produced by ONE event reaches the model in one
	// notification turn instead of interrupting it once per notice. Only a real
	// session wires it; nil means every enqueue wakes on its own, as before.
	holdWake func() func()
	// notifySystem routes a restart-owned system notification to the session
	// that held a callback watch. It uses the durable steering queue rather than
	// the lost callback closure, so the notice survives the restore boundary.
	notifySystem func(receiverSessionID, message string) bool
	// watchAttention routes a restart-owned notice to a STABLE delegate receiver
	// as durable typed watch attention instead of steering: it appends the notice
	// under attentionID and arms its wake, reporting whether the receiver was a
	// stable delegate and took the row. A stable delegate presents a watch notice
	// only on a leased generation, and its steering queue cannot carry one.
	// nil for managers with no live session tree, which keep notifySystem.
	watchAttention func(receiverSessionID, attentionID, content string) bool
	// currentProvenance reports the owning session's active causal provenance at
	// call time. A job records this at creation so its detached lifecycle events
	// and terminal notification carry the origin of whatever input launched it.
	currentProvenance func() *provenance.Causal
	// wake kicks the owning session's drain loop (wired to Session.notify).
	// nil for test/restore-only managers. Observation paths call kick() after
	// persisting watch-send intent; they never deliver (spec §3).
	wake func()
	now  func() time.Time
	// clock is the manager's source of timers/tickers/sleeps for the finalize,
	// delegate, shell, and quiet-watchdog paths. Defaulted to clock.Real() at
	// construction and overridden (alongside now) by the owning session so the
	// whole job lifecycle runs on one injectable clock.
	// The shell decision hooks are nil in production. Deterministic tests use
	// them to resolve the otherwise scheduler-dependent instant between a select
	// receive and its timeout-flag check.
	shellBeforeWaitTimeoutDecision  func(*atomic.Bool)
	shellBeforeBlockTimeoutDecision func(*atomic.Bool)
	// testOnlyAfterNotifyPendingAppend fires after armFinalizedJob has appended
	// the NotifyPending event and marked the terminal notification-pending, but
	// BEFORE persistStableShellAttention transitions NotifyPending→NotifyDelivered.
	// It is nil in production; deterministic tests use it to force open the race
	// window where rematerializeDurablePendings observes a NotifyPending record
	// (still durable, not yet Delivered) and re-enqueues it during the drain's
	// 250ms recheck, reproducing the issue-#140 finalization provider-request leak.
	testOnlyAfterNotifyPendingAppend func(jobID string)
	// testOnlyAfterStableAttentionArm fires inside persistStableShellAttention
	// after it has armed the receiver's attention, but BEFORE it acknowledges
	// the notification as delivered and before the job leaves the running map.
	// It is nil in production; deterministic tests hold the finalization here to
	// prove a receiver woken by the arm never treats the already-told completion
	// as drainable work.
	testOnlyAfterStableAttentionArm func(jobID string)
	// testOnlyAfterRematerializeDurableLoad fires inside rematerializeDurablePendings
	// after it has read the durable records, before it decides what to re-enqueue.
	// It is nil in production; deterministic tests use it to hold a rematerialize
	// pass on its already-loaded durable snapshot while a finalization completes,
	// proving the pass cannot re-enqueue a record whose NotifyPending state is
	// stale. Read and written under jm.mu.
	testOnlyAfterRematerializeDurableLoad func()
	// stopReceiptBeforeWait observes the fatal-finalization-only join boundary.
	// It is nil in production and exists so concurrency tests can release an
	// asynchronously terminating shell only after the exact receipt is awaited.
	stopReceiptBeforeWait func(string)
	// stopReceiptsAfterCapture observes the subtree-stop boundary after exact
	// live receipts are captured and before they are consumed. Nil in production.
	stopReceiptsAfterCapture func()
	// testOnlyAfterHubWatchDetach pauses after endHubWatch detaches its config
	// and before the final terminal send is recorded. Nil in production.
	testOnlyAfterHubWatchDetach func()
	// testOnlyBeforeTerminalWatchSend runs inside endHubWatch's window between
	// releasing the config lock and persisting the terminal send, where a
	// concurrent prior-notice settlement must not strip the terminal
	// delivery's eligibility. Nil in production.
	testOnlyBeforeTerminalWatchSend func()
	// testOnlyTerminalSendRetryDelay overrides the completion send's retry
	// cadence in tests. Zero in production keeps the production delay.
	testOnlyTerminalSendRetryDelay time.Duration
	// watchReceiptBoundary observes entry into the delegate controller for a
	// stable-watch receipt. Nil in production; lock-order tests use it to prove
	// the job manager released its local persistence lock first.
	watchReceiptBoundary func()
	// stableWatchArmFailure, when set, fails arming a stable watch frame's
	// attention after the receiver took it, as a cold receiver's arm can.
	// Nil in production.
	stableWatchArmFailure func(attentionID string) error
	clock                 clock.Clock
	// longRunningTimer is the armed reminder timer for background shell jobs
	// (output-silence reminders plus bounded check-ins while a goal is parked),
	// nil while no shell job has an upcoming reminder, and longRunningTimerAt is
	// the instant it is scheduled to fire. goalHoldActive, goalHoldSince, and
	// goalHoldEpoch mirror the owning session's parked goal hold so ongoing
	// output cannot postpone a parked goal's wake indefinitely. All guarded by mu.
	longRunningTimer   clock.Timer
	longRunningTimerAt time.Time
	goalHoldActive     bool
	goalHoldSince      time.Time
	goalHoldEpoch      uint64
	// reminderClock times that cadence. It is deliberately not clock: the
	// job-lifecycle timers (foreground wait, finalize retry) must stay the only
	// waiters on the job clock, or a test counting them with BlockUntil would
	// see the silence reminder instead.
	reminderClock clock.Clock
	// closeGrace bounds how long closeRuntimeState waits for each still-running
	// job to finalize before abandoning it. Seeded from defaultCloseGrace at
	// construction so tests can shrink the graceful-shutdown window.
	closeGrace          time.Duration
	delegateController  *delegateTreeController
	delegateLease       delegateLease
	stableOwner         *Session
	stableWatchReceipts map[string]*delegateWatchReceipt
	// stableWatchSettlementRetries retains an exact process-only source
	// settlement after its receiver attention is durable but the delivered
	// marker append failed. The watch journal and receiver transcript remain the
	// durable authorities; restart reconstructs this handoff from their history.
	stableWatchSettlementRetries map[string]pendingWatchSendDelivery
	// stableWatchSettlementRetrying gives one drain exclusive ownership of the
	// process-only settlement batch. Other drains must wait for that batch before
	// visiting current cursors so one source acknowledgement is charged once.
	stableWatchSettlementRetrying bool
}

// defaultCloseGrace is the graceful-shutdown window closeRuntimeState gives a
// still-running job to finalize before abandoning it. Tests override it to keep
// teardown of jobs that never naturally terminate from costing real seconds.
var defaultCloseGrace = 5 * time.Second

// Delegate-lane disposal tunables (auto-delegate-lane-disposal spec §Constants).
// Package vars hold the mutex and override stack so tests can shorten the
// shipped budget without waiting wall-clock time.
const defaultLaneClosePassBudget = 30 * time.Second

var (
	laneClosePassBudgetMu sync.RWMutex
	// laneClosePassBudgetOverrides holds the active temporary budgets. The
	// override pointers let each restore closure remove its own entry even when
	// nested scopes finish out of order.
	laneClosePassBudgetOverrides []*closePassBudgetOverride
	// laneTailWarnThreshold is the lane count above which the budget-exempt
	// touch+unlock tail earns a second aggregated warning (a pathological
	// session leaked far more lanes than a close pass can collect).
	laneTailWarnThreshold = 50
	// laneSweepDelay is how long after a top-level session opens its one-shot
	// P3 residue-collection sweep fires (spec §P3): long enough to clear the
	// revival races a just-restored owner needs to re-lock its own lanes.
	laneSweepDelay = 10 * time.Minute
	// laneGrace is the minimum sidecar mtime age (spec §P3 "Grace = sidecar
	// mtime") before the P3 sweep will collect an unlocked delegate lane. Every
	// KEEP path touches the sidecar first, so a lane a close pass just released
	// stays untouched until the hand-off window has passed.
	laneGrace = 30 * time.Minute
)

type closePassBudgetOverride struct {
	budget time.Duration
}

func laneClosePassBudget() time.Duration {
	laneClosePassBudgetMu.RLock()
	defer laneClosePassBudgetMu.RUnlock()
	if n := len(laneClosePassBudgetOverrides); n > 0 {
		return laneClosePassBudgetOverrides[n-1].budget
	}
	return defaultLaneClosePassBudget
}

// SetLaneClosePassBudget installs a temporary close-cascade budget and returns
// a restore function. The restore is safe to call once, and overrides can be
// restored in any order without clobbering a still-active nested scope. This
// is intended for end-to-end tests that need to shorten the shipped budget
// without racing a close already running in the background.
func SetLaneClosePassBudget(d time.Duration) (restore func()) {
	override := &closePassBudgetOverride{budget: d}
	laneClosePassBudgetMu.Lock()
	laneClosePassBudgetOverrides = append(laneClosePassBudgetOverrides, override)
	laneClosePassBudgetMu.Unlock()

	return sync.OnceFunc(func() {
		laneClosePassBudgetMu.Lock()
		defer laneClosePassBudgetMu.Unlock()
		for i, active := range laneClosePassBudgetOverrides {
			if active != override {
				continue
			}
			laneClosePassBudgetOverrides = slices.Delete(laneClosePassBudgetOverrides, i, i+1)
			return
		}
	})
}

func (jm *jobManager) bindDelegateParent(controller *delegateTreeController, lease delegateLease, forward func(jobstore.Event) error, owner *Session) {
	jm.mu.Lock()
	jm.parentJobID = ""
	jm.parentDelegateID = lease.delegateID
	jm.forward = forward
	jm.delegateController = controller
	jm.delegateLease = lease
	jm.stableOwner = owner
	jm.mu.Unlock()
}

func (jm *jobManager) currentJobParent() (jobID, delegateID string) {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	return jm.parentJobID, jm.parentDelegateID
}

func (jm *jobManager) appendJobEvents(events []jobstore.Event) error {
	if len(events) == 0 {
		return nil
	}
	if len(events) == 1 {
		return jm.appendEvent(events[0])
	}
	return jm.appendEvents(events)
}

// currentCausalProvenance snapshots the owning session's active provenance for
// recording on a newly created job. nil when no provenance source is wired
// (test/restore-only managers) or the active set is empty.
func (jm *jobManager) currentCausalProvenance() *provenance.Causal {
	if jm == nil || jm.currentProvenance == nil {
		return nil
	}
	return provenance.Clone(jm.currentProvenance())
}

// hasSupervisedRunningJobs reports whether a live job is guaranteed to deliver
// the session another wake: either an owned background shell whose automatic
// silence-reminder budget has not yet capped out (or that is already
// transitioning to terminal), or a running job covered by a progress-interval
// watch that can still deliver a tick. Detached processes stay out of
// jm.running, and non-background kept-sync shells never arm silence reminders
// or owner completion notifications, so neither qualifies.
//
// The goal gate's hold keys on this. A hold is a promise about the future, so
// only a wake that will actually arrive may sustain it — never a dependent
// merely existing. Background shells arm automatic silence reminders
// (longRunningJobNextDue: 55m, then +55m, resetting on new output) in addition
// to their terminal completion notification, so an unwatched background shell
// is guaranteed to wake the session until its silent stretch exhausts
// longRunningJobMaxRemindersPerStretch. Once those automatic reminders stop
// for a silent stretch, only a target in transition or a progress watch that
// can still deliver a tick sustains the hold. Progress watches coalesce ticks
// that carry no new output (decideProgressTick), so after automatic silence
// reminders cap out, a watch that already delivered over a quiet target does
// not qualify until new output arrives or the target transitions.
//
// Scope caveat: the watch scan does not filter by the watch's receiver. A watch
// configured on behalf of a descendant (configureDescendantReceiverWatch)
// routes its ticks to that descendant's session, not to this one, so counting
// it would hold the goal on ticks that wake someone else. That shape is not
// reachable today — descendant-receiver watches live in the descendant's job
// manager, not this one — but a future change that mirrors them here must add
// a receiver filter or this predicate overcounts.
func (jm *jobManager) hasSupervisedRunningJobs() bool {
	if jm == nil {
		return false
	}
	jm.mu.Lock()
	defer jm.mu.Unlock()
	for _, run := range jm.running {
		if run != nil && isOwnedDrainJob(run.rec, jm.sessionID) && runningShellGuaranteesFutureWakeLocked(run) {
			return true
		}
	}
	for _, cfg := range jm.watches {
		run := jm.running[cfg.target]
		if cfg.progressIntervalMS > 0 && run != nil && watchGuaranteesFutureWakeLocked(cfg, run) {
			return true
		}
	}
	return false
}

type backgroundShellInfo struct {
	ID      string
	Command string
}

// runningBackgroundShells returns live owned background shells sorted by JobID.
func (jm *jobManager) runningBackgroundShells() []backgroundShellInfo {
	if jm == nil {
		return nil
	}
	jm.mu.Lock()
	defer jm.mu.Unlock()
	var ids []string
	for id, run := range jm.running {
		if run != nil && isOwnedDrainJob(run.rec, jm.sessionID) && run.rec.Background && run.terminal == nil {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	slices.Sort(ids)
	out := make([]backgroundShellInfo, 0, len(ids))
	for _, id := range ids {
		out = append(out, backgroundShellInfo{
			ID:      id,
			Command: jm.running[id].rec.Command,
		})
	}
	return out
}

// runningShellGuaranteesFutureWakeLocked reports whether an owned live shell in
// jm.running is guaranteed to wake its owner without an explicit watch. Only
// background (or promoted) shells carry automatic silence reminders and owner
// completion notifications; a non-background kept-sync shell retrying
// persistence does neither. Once a silent stretch exhausts
// longRunningJobMaxRemindersPerStretch, longRunningJobNextDue returns false
// until new output resets silentRemindersSent or the shell enters a terminal
// transition. Caller must hold jm.mu.
func runningShellGuaranteesFutureWakeLocked(run *runningJob) bool {
	if run == nil || run.rec == nil || !run.rec.Background {
		return false
	}
	if run.isTransitioningLocked() {
		return true
	}
	if run.goalHoldRemindersSent >= longRunningJobMaxRemindersPerStretch {
		return false
	}
	_, ok := longRunningJobNextDue(run)
	return ok
}

// isTransitioningLocked reports whether run has entered terminal/finalize/stop
// handling and therefore owes a state-change wake. Caller must hold jm.mu.
func (run *runningJob) isTransitioningLocked() bool {
	return run != nil && (run.terminal != nil || run.finalize != nil || run.stopStatus != "")
}

// watchGuaranteesFutureWakeLocked reports whether one progress watch over a
// running target is certain to deliver another model-bearing tick, i.e. whether
// holding a goal on it is waiting on a wake rather than on the passage of time.
// It is the per-watch half of hasSupervisedRunningJobs and mirrors the gates
// decideProgressTick applies, so the two cannot disagree about what counts as a
// guaranteed wake: a tick is never coalesced outside those gates, and a tick
// inside them is never delivered.
//
// A target in transition answers first: its next tick is never coalesced. Then
// the two shapes that make the next tick certain to carry something — an
// undelivered first tick, and output that outruns the last delivered baseline.
// The second is certain because the store's length only ever grows and only a
// delivered tick moves the baseline, so the next tick compares a larger length
// against the same baseline. The caller must hold jm.mu.
func watchGuaranteesFutureWakeLocked(cfg *watchConfig, run *runningJob) bool {
	if run.isTransitioningLocked() {
		return true
	}
	if !cfg.tickFired {
		return true
	}
	return runOutputBytesLocked(run) > cfg.lastTickOutputBytes
}

type runningJob struct {
	rec             *jobstore.JobRecord
	output          *jobstore.OutputStore
	signal          func()
	done            chan struct{}
	doneOnce        sync.Once
	durableStarted  bool
	stopStatus      jobstore.Status
	stopReason      string
	terminal        *terminalJob
	finalize        *finalizeAttempt
	forwardDisabled bool
	// lastFedOffset is the highest stream end offset fed to this job's output
	// matcher, the monotone guard a regressed feed trips: the per-job output
	// pump is single-goroutine, so this is monotone; a regression signals a
	// caller bug and the offending chunk is dropped rather than corrupting the
	// matcher's scan-offset accounting. It lives on the run so the guard dies
	// with the job and a late feed from a draining pump cannot resurrect it
	// for an exited job. Guarded by jm.mu.
	lastFedOffset int64
	// completion distinguishes a durable terminal close of done from teardown
	// abandonment. Stop receipts must not treat both channel closes as the same
	// lifecycle proof.
	completion atomic.Uint32
	// delegateShell is the exact process receipt for a shell owned by a stable
	// delegate generation. It remains nil for root-owned shells.
	delegateShell *delegateShellReceipt
	// silentRemindersSent and lastSilentReminderAt track automatic silence
	// reminders emitted during the job's current continuous silent stretch.
	// Reset when stampLastActivityLocked observes new output.
	// goalHoldRemindersSent and lastGoalHoldReminderAt track bounded check-ins
	// delivered while an active goal is parked on this job and are NOT reset by
	// ongoing output. Guarded by jm.mu.
	silentRemindersSent    int
	lastSilentReminderAt   time.Time
	goalHoldRemindersSent  int
	lastGoalHoldReminderAt time.Time
}

// treeReservation is a single tree-counter slot held by a running delegate turn.
// release is once-only so a slot is never returned twice even when multiple
// teardown paths (finalize, abandon, abandon-all) race on the same run.
type treeReservation struct {
	counter  *treeCounter
	kind     slotKind
	released atomic.Bool
}

func (r *treeReservation) release() {
	if r == nil {
		return
	}
	if r.released.CompareAndSwap(false, true) {
		r.counter.releaseKind(r.kind)
	}
}

type finalizeAttempt struct {
	done chan struct{}
	err  error
}

type runningJobCompletion uint32

const (
	runningJobCompletionUnknown runningJobCompletion = iota
	runningJobCompletionDurable
	runningJobCompletionAbandoned
)

func (run *runningJob) closeDone() {
	run.closeDoneWith(runningJobCompletionUnknown)
}

func (run *runningJob) closeDoneDurable() {
	run.closeDoneWith(runningJobCompletionDurable)
}

func (run *runningJob) closeDoneAbandoned() {
	run.closeDoneWith(runningJobCompletionAbandoned)
}

func (run *runningJob) closeDoneWith(completion runningJobCompletion) {
	if run == nil {
		return
	}
	run.doneOnce.Do(func() {
		run.completion.Store(uint32(completion))
		close(run.done)
	})
}

// stampLastActivityLocked records now() as the running job's most recent
// parent-observable activity. Callers must hold jm.mu. A stamp replaces the
// LastActivity pointer wholesale, so a record clone that shares the pointer is
// never mutated in place. No-op when the job is not running.
func (jm *jobManager) stampLastActivityLocked(jobID string) {
	run := jm.running[jobID]
	if run == nil || run.rec == nil {
		return
	}
	now := jm.now()
	run.rec.LastActivity = &now
	if run.silentRemindersSent > 0 {
		// Fresh output ending a fully exhausted silence stretch restores both
		// the silence-reminder budget and the goal-hold budget so the job can
		// hold a waiting goal across a later phase. Ordinary output before
		// silence exhaustion leaves goalHoldRemindersSent intact so a
		// continuously printing shell still releases the hold after its two
		// bounded check-ins.
		if run.silentRemindersSent >= longRunningJobMaxRemindersPerStretch {
			run.goalHoldRemindersSent = 0
			run.lastGoalHoldReminderAt = time.Time{}
		}
		run.silentRemindersSent = 0
		run.lastSilentReminderAt = time.Time{}
		jm.reconcileLongRunningTimerLocked(now)
	}
}

// liveWorkHandle pairs a live job's launch-time working directory with a
// human-readable handle identifying it, for the manage_worktree remove/prune
// live-work guard (spec §5 remove step 4, §7 liveWorkUnder).
type liveWorkHandle struct {
	dir    string
	handle string
}

// liveShellHandles returns the launch-time working directory of every
// background SHELL job still in jm.running, paired with a handle describing it.
// It is the shell-only projection of liveWorkHandles, used by the tree-wide
// disposal walk (liveShellsUnderTree): delegate job records are excluded there
// because a retained delegate child is enumerated (and honestly labeled)
// through the subagent-tree scan instead. A shell job with no recorded working
// dir is omitted (the guard is best-effort, not a source of false refusals).
func (jm *jobManager) liveShellHandles() []liveWorkHandle {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	var out []liveWorkHandle
	for _, run := range jm.running {
		if run == nil || run.rec == nil {
			continue
		}
		if run.rec.Type == jobstore.JobShell && run.rec.WorkingDir != "" {
			out = append(out, liveWorkHandle{dir: run.rec.WorkingDir, handle: run.rec.JobID + " (shell, running)"})
		}
	}
	return out
}

type terminalJob struct {
	status                       jobstore.Status
	reason                       string
	exhaustionBudget             string
	exhaustionLimit              int
	exitCode                     *int
	endedAt                      time.Time
	outputBytes                  int64
	generation                   string
	finished                     jobstore.Event
	finishedForwarded            bool
	finishedEmitted              bool
	notificationPending          jobstore.Event
	notificationPendingAppended  bool
	notificationPendingForwarded bool
}

type jobRuntimeHandle struct {
	jobID     string
	signal    func()
	done      chan struct{}
	closeDone func()
	output    *jobstore.OutputStore
	shell     *delegateShellReceipt
}

type jobNotificationKind uint8

const (
	jobNotificationKindTerminal jobNotificationKind = iota
	jobNotificationKindWatch
)

// jobNotification is the in-memory wake record for a durable job notification.
type jobNotification struct {
	// Kind distinguishes terminal wakes from watch deliveries. Status remains
	// payload: a job.notification watch carries the completed job's status.
	Kind                                                       jobNotificationKind
	JobID, JobType, Status, Reason, Description, TranscriptRef string
	// Intent is the caller's stated rationale for the run (the shell tool
	// call's `intent` argument), projected from the job record. The web card
	// renders it on the head line beside the title.
	Intent string
	// TerminalGen is the exact durable terminal generation this terminal
	// notification represents.
	TerminalGen      string
	ExhaustionBudget string
	ExhaustionLimit  int
	Resumable        *bool
	OutputBytes      int64
	ExitCode         *int
	// Provenance is the causal origin carried with this notification: the
	// triggering watch's lineage so the notification turn it drives stamps the
	// same origin and a same-watch retrigger is suppressed.
	Provenance *provenance.Causal
	// WatchSend marks this entry as a watch-send wake token: render-by-key
	// against the owning jobManager's CURRENT pending state at accept time
	// (spec §4.3). The frame text is deliberately NOT carried here.
	WatchSend *watchSendToken
	// Watch fields (in-memory only). WatchID identifies the firing timer so
	// the session can fold repeated ticks; Fires is how many folded into this
	// entry; IntervalSeconds and Terminal carry what the timer block needs.
	// Note is the watch's own prose payload and rides every fire, timer or not.
	// Only the timer fire path stamps WatchID, and the session drops a
	// non-terminal entry whose watch key no longer resolves (an orphaned tick).
	WatchID string
	Fires   int
	// DeliveryOrdinal is this watch's own model-facing delivery count at the
	// instant this fire was built, and it is the identity of THIS fire: the
	// next fire of the same watch carries a larger one. It exists because a
	// repeating timer delivers the same watch, job and reason again and again,
	// so those three cannot name a delivery -- while a durable attention row
	// is keyed by delivery (LIFE-01, #2340). Zero means the notice carries no
	// per-fire ordinal: a diagnostic, a send token, a non-watch notice.
	DeliveryOrdinal int
	Note            string
	IntervalSeconds int
	Terminal        bool
	// OriginWatchID is the watch that produced this notification, carried for
	// display only (rendered as the watch_id frame attribute so a reader can
	// identify which watch to inspect or clear). It is NEVER consulted by
	// delivery gating: unlike WatchID above — which the session's orphan-tick
	// drop reads, and which only the timer path may stamp because only a
	// timer's key slot reconstructs from its id — stamping a timer-identity
	// field on a condition fire or teardown would swallow that notice as an
	// orphaned tick once its watch detaches. Job-targeted fires, teardown
	// notices, and send-rail diagnostics stamp this; timer fires keep WatchID.
	OriginWatchID string
	// backstopFires, when set, is how many times the originating watch has
	// delivered within watchBackstopWindow; the rendered notification then
	// carries the hourly backstop notice (watchBackstopNotice).
	backstopFires int
	// ownMessageHops, when set, is how many of the receiving session's own
	// messages this fire's event descends from; the rendered notification then
	// says the event was caused by the receiver's own message
	// (ownMessageNotice).
	ownMessageHops int
	// finalSilenceReminderJobs names the shell job IDs in a long_running_jobs
	// reminder that just reached longRunningJobMaxRemindersPerStretch for their
	// current silent stretch; Session.formatJobNotificationReminder appends a
	// system notification for them.
	finalSilenceReminderJobs []string
	// longRunningReminder carries the structured job snapshot for a
	// long_running_jobs reminder so replacing an undelivered entry in
	// pendingJobNotifs can preserve still-silent jobs without locking jm.mu.
	longRunningReminder *longRunningReminderState
	// receiverSessionID/receiverNotify route no-send watch notifications for
	// concrete descendant watches back to the ancestor session that installed
	// them. They are in-memory only; active watches are not restored without a
	// live installer. receiverHoldWake is the matching in-memory receiver rail
	// hold; it is nil for restored or otherwise non-live callbacks.
	receiverSessionID string
	receiverNotify    func(jobNotification)
	receiverHoldWake  func() func()
	// watchSendFrame is the rendered frame, populated only between filter and
	// format inside one accept pass (never persisted, never enqueued).
	watchSendFrame string
}

func (n jobNotification) isWatch() bool {
	return n.Kind == jobNotificationKindWatch
}

type listFilter struct {
	Status        jobstore.Status
	Statuses      []jobstore.Status
	Type          jobstore.JobType
	Types         []jobstore.JobType
	Limit         int
	Offset        int
	IncludeNested bool
	// IncludeDescendants drives the recursive live-subtree walk in jobListTool
	// (spec §2). It is not consulted by listWithError, which lists a single
	// store; the walk reads each descendant store independently under its own
	// lock and merges with the owner-authoritative dedupe rule.
	IncludeDescendants bool
}

// jobsDir is the session work dir the job stores, delegate journal, and
// worktrees live under; it exists so the agent package's many call sites keep
// one short name for schema.SessionWorkDir.
func jobsDir(stateDir, sessionID string) string {
	return schema.SessionWorkDir(stateDir, sessionID)
}

type jobStoreOpener func(string) (*jobstore.Store, error)
type outputStoreOpener func(string, int64) (*jobstore.OutputStore, error)

func newJobManager(stateDir, sessionID string, enqueue func(jobNotification)) (*jobManager, error) {
	return newJobManagerWithStoreOpen(stateDir, sessionID, enqueue, jobstore.Open, jobstore.CreateOutput)
}

func newJobManagerNoSync(stateDir, sessionID string, enqueue func(jobNotification)) (*jobManager, error) {
	return newJobManagerWithStoreOpen(stateDir, sessionID, enqueue, jobstore.OpenNoSync, jobstore.CreateOutputNoSync)
}

func newJobManagerWithStoreOpen(stateDir, sessionID string, enqueue func(jobNotification), openStore jobStoreOpener, createOutput outputStoreOpener) (*jobManager, error) {
	return newJobManagerWithRestore(stateDir, sessionID, enqueue, openStore, createOutput,
		(*jobManager).restoreWatchSendPending, (*jobManager).clearUnrestoredActiveWatches)
}

func newJobManagerWithRestore(stateDir, sessionID string, enqueue func(jobNotification), openStore jobStoreOpener, createOutput outputStoreOpener, restorePending, clearWatches func(*jobManager) error) (*jobManager, error) {
	dir := jobsDir(stateDir, sessionID)
	if err := fsatomic.MkdirAll(filepath.Join(dir, "jobs"), 0o755); err != nil {
		return nil, err
	}
	store, err := openStore(filepath.Join(dir, "jobs.jsonl"))
	if err != nil {
		return nil, err
	}
	jm := &jobManager{
		dir:                   dir,
		sessionID:             sessionID,
		transcriptRef:         encodeRef("", sessionID),
		store:                 store,
		running:               make(map[string]*runningJob),
		watches:               make(map[watchKey]*watchConfig),
		deliveredWatchSendIDs: make(map[string]struct{}),
		deliveringWatchSends:  make(map[string]struct{}),
		appendEvent:           store.Append,
		appendEvents:          store.AppendBatch,
		createOutput:          createOutput,
		newJobID:              identifier.NewJobID,
		enqueue:               enqueue,
		now:                   time.Now,
		clock:                 clock.Real(),
		reminderClock:         clock.Real(),
		closeGrace:            defaultCloseGrace,
		stableWatchReceipts:   make(map[string]*delegateWatchReceipt),
	}
	jm.appendAbandonSnapshots = jm.appendWatchSendTerminalSnapshots
	jm.appendTeardown = jm.appendWatchTeardownBatch
	jm.appendRegistry = jm.appendWatchRegistryEvents
	jm.finalizeShellAsync = jm.finalizeShellUntilDurable
	if err := restorePending(jm); err != nil {
		_ = store.Close()
		return nil, err
	}
	if err := clearWatches(jm); err != nil {
		_ = store.Close()
		return nil, err
	}
	if err := jm.rehydrateHistoricalWatchesFromLog(); err != nil {
		_ = store.Close()
		return nil, err
	}
	return jm, nil
}

func (jm *jobManager) rehydrateHistoricalWatchesFromLog() error {
	if jm.store == nil {
		return nil
	}
	watches, err := jm.store.LoadWatches()
	if err != nil {
		return err
	}
	var ended []*jobstore.WatchRecord
	for _, rec := range watches {
		if rec == nil || rec.Active || rec.EndReason == "runtime_lost" {
			continue
		}
		ended = append(ended, rec)
	}
	slices.SortStableFunc(ended, func(a, b *jobstore.WatchRecord) int { return cmp.Compare(a.EndedSeq, b.EndedSeq) })
	if len(ended) > watchHistoryCap {
		ended = ended[len(ended)-watchHistoryCap:]
	}
	jm.mu.Lock()
	defer jm.mu.Unlock()
	for _, rec := range ended {
		target := rec.Target
		if target == runtimeMessageAliasCaller || target == "caller" {
			target = "self"
		}
		source := rec.Source
		if source == "" {
			source = watchPublicSource(source, target)
		}
		if source == runtimeMessageAliasCaller || source == "caller" {
			source = "self"
		}
		endedAt := rec.EndedAt
		if endedAt.IsZero() {
			endedAt = jm.now()
		}
		jm.watchHistory = append(jm.watchHistory, watchHistoryEntry{
			id:                 rec.WatchID,
			source:             source,
			target:             target,
			condition:          rec.Condition,
			note:               rec.Note,
			sendTo:             rec.SendTo,
			receiverSessionID:  rec.ReceiverSessionID,
			receiverDelegateID: rec.ReceiverDelegateID,
			deliveries:         rec.Deliveries,
			endReason:          rec.EndReason,
			endedAt:            endedAt,
		})
	}
	if len(jm.watchHistory) > watchHistoryCap {
		jm.watchHistory = jm.watchHistory[len(jm.watchHistory)-watchHistoryCap:]
	}
	return nil
}

func (jm *jobManager) createJobOutput() (string, string, *jobstore.OutputStore, error) {
	for range jobIDAllocationAttempts {
		jobID, err := jm.newJobID(jm.sessionID)
		if err != nil {
			return "", "", nil, err
		}
		taken, err := jm.store.LoadJob(jobID)
		if err != nil {
			return "", "", nil, err
		}
		if taken != nil {
			continue
		}
		outputPath := filepath.Join(jm.dir, "jobs", jobID+".log")
		output, err := jm.createOutput(outputPath, maxJobOutputRetentionBytes)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return "", "", nil, err
		}
		return jobID, outputPath, output, nil
	}
	return "", "", nil, errJobIDAllocationExhausted
}

func (jm *jobManager) close() error {
	runtimeErr := jm.closeRuntimeState(context.Background())
	storeErr := jm.closeStoreOnly()
	return errors.Join(runtimeErr, storeErr)
}

// closeRuntimeState tears down the manager's process-local runtime. ctx is the
// shared close-cascade context (see ensureCloseBudget): its Done bounds the
// running-job wait so serial child teardown cannot renew a fresh closeGrace
// window per child after the inherited deadline has expired. A nil ctx carries
// no deadline, preserving the previous behavior for callers with no cascade to
// inherit from.
func (jm *jobManager) closeRuntimeState(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	jm.watchNotifyMu.Lock()
	jm.mu.Lock()
	jm.closing = true
	jm.stopLongRunningReminderLocked()
	targets := make([]watchConfigTerminalSnapshot, 0, len(jm.watches))
	for key, cfg := range jm.watches {
		targets = append(targets, watchConfigTerminalSnapshot{
			key:        key,
			cfg:        cfg,
			terminal:   watchSendTerminalSnapshotsLocked(cfg, jobstore.EventWatchSendDropped, "job manager closed", jm.now()),
			endReason:  "job_manager_closed",
			deliveries: cfg.deliveries,
		})
	}
	markWatchConfigSnapshotsRejectingLocked(targets)
	dropped := terminalSnapshots(targets)
	for cfg := range jm.terminalFlush {
		dropped = append(dropped, watchSendTerminalSnapshotsLocked(cfg, jobstore.EventWatchSendDropped, "job manager closed", jm.now()))
	}
	running := make([]jobRuntimeHandle, 0, len(jm.running))
	for _, run := range jm.running {
		running = append(running, jobRuntimeHandle{
			jobID:  run.rec.JobID,
			signal: run.signal,
			done:   run.done,
			output: run.output,
		})
	}
	for _, done := range jm.finishing {
		// The wait below may be handed a spent budget, and must not blame it
		// on a job that is already done.
		if !channelClosed(done) {
			running = append(running, jobRuntimeHandle{done: done})
		}
	}
	jm.mu.Unlock()
	jm.watchNotifyMu.Unlock()

	err := jm.appendTeardown(dropped, targets)
	if err != nil {
		jm.rollbackWatchConfigSnapshotsRejecting(targets)
		jm.closeWatchConfigSnapshots(targets)
	} else {
		jm.detachWatchConfigSnapshots(targets)
		jm.removeWatchSendTerminalSnapshots(dropped)
	}
	watchCleanupErr := errors.Join(err, jm.recordOwedTimerEnds())
	jm.mu.Lock()
	for _, handle := range running {
		if run := jm.running[handle.jobID]; run != nil && run.stopStatus == "" {
			run.stopStatus = jobstore.StatusCancelled
			run.stopReason = "stopped_by_parent"
		}
	}
	jm.mu.Unlock()
	for _, run := range running {
		if run.signal != nil {
			run.signal()
		}
	}
	deadline := jm.clock.NewTimer(jm.closeGrace)
	defer deadline.Stop()
	var waitErr error
waitLoop:
	for _, run := range running {
		select {
		case <-run.done:
		case <-ctx.Done():
			waitErr = errors.New("job manager close timed out waiting for running jobs")
			jm.abandonRunningJobs()
			break waitLoop
		case <-deadline.C():
			waitErr = errors.New("job manager close timed out waiting for running jobs")
			jm.abandonRunningJobs()
			break waitLoop
		}
	}

	return errors.Join(watchCleanupErr, waitErr)
}

func (jm *jobManager) closeStoreOnly() error {
	if jm == nil || jm.store == nil {
		return nil
	}
	if err := jm.store.Close(); err != nil {
		return fmt.Errorf("close store: %w", err)
	}
	return nil
}

// releaseQuiescentRuntime is the non-terminal counterpart of closeRuntimeState:
// it asserts the manager holds no runtime obligations, stops its process-local
// idle infrastructure, and closes the store WITHOUT cancelling running jobs or
// dropping/terminating watches. A manager still holding a running job or a
// pending terminal flush refuses rather than silently abandoning work.
func (jm *jobManager) releaseQuiescentRuntime() error {
	if jm == nil {
		return nil
	}
	jm.watchNotifyMu.Lock()
	jm.mu.Lock()
	if jm.hasRuntimeObligationsLocked() {
		jm.mu.Unlock()
		jm.watchNotifyMu.Unlock()
		return errors.New("job manager still has runtime obligations")
	}
	// Refuse new process-local work and let idle progress tickers observe
	// closing rather than being cancelled.
	jm.closing = true
	jm.stopLongRunningReminderLocked()
	jm.mu.Unlock()
	jm.watchNotifyMu.Unlock()

	return jm.closeStoreOnly()
}

// hasRuntimeObligationsLocked is the single definition of the work
// releaseQuiescentRuntime refuses to abandon: a running job or a pending
// terminal flush. releaseQuiescentRuntime consults it under watchNotifyMu plus
// jm.mu, hasRuntimeObligations under jm.mu alone, and the idle-release
// pre-gate through the latter — so a new obligation kind reaches every
// refusal at once and the pre-gate can never stop being a superset that lets
// a mid-release refusal strand an already-spent teardown pass.
func (jm *jobManager) hasRuntimeObligationsLocked() bool {
	return len(jm.running) != 0 || len(jm.terminalFlush) != 0
}

// hasRuntimeObligations reports whether the manager still holds work that
// releaseQuiescentRuntime refuses to abandon. Callers gate a non-terminal
// runtime release on this so the refusal cannot fire mid-release, after the
// single teardown pass was spent.
func (jm *jobManager) hasRuntimeObligations() bool {
	if jm == nil {
		return false
	}
	jm.mu.Lock()
	defer jm.mu.Unlock()
	return jm.hasRuntimeObligationsLocked()
}

func (jm *jobManager) abandonRunningJobs() {
	jm.mu.Lock()
	running := make([]jobRuntimeHandle, 0, len(jm.running))
	var targets []watchConfigTerminalSnapshot
	for _, run := range jm.running {
		running = append(running, jobRuntimeHandle{
			jobID:     run.rec.JobID,
			done:      run.done,
			closeDone: run.closeDoneAbandoned,
			output:    run.output,
			shell:     run.delegateShell,
		})
		delete(jm.running, run.rec.JobID)
		targets = append(targets, jm.pruneWatchedTargetWatchesLocked(run.rec.JobID, "watched target pruned", jm.now())...)
	}
	jm.mu.Unlock()
	dropped := terminalSnapshots(targets)
	applied, err := jm.appendAbandonSnapshots(dropped)
	if err != nil {
		jm.removeWatchSendTerminalSnapshots(applied)
		jm.rollbackWatchConfigSnapshotsRejecting(targets)
		jm.enqueueWatchNotifications([]jobNotification{
			watchNotification("", "watch send prune cleanup failed: "+limitWatchText(err.Error(), watchReadErrorMaxChars)),
		})
	} else {
		jm.detachWatchConfigSnapshots(targets)
		jm.removeWatchSendTerminalSnapshots(applied)
	}
	for _, run := range running {
		if run.output != nil {
			_ = run.output.Close()
		}
		run.shell.finish()
		if run.closeDone != nil {
			run.closeDone()
		}
	}
}

func (jm *jobManager) beginRetirementMutation(category string) (func(), error) {
	if jm.retirementOwner != nil {
		return jm.retirementOwner.beginRetirementMutation(category)
	}
	return func() {}, nil
}

func (jm *jobManager) list(filter listFilter) []*jobstore.JobRecord {
	jobs, _, err := jm.listWithError(filter)
	if err != nil {
		return nil
	}
	return jobs
}

// liveJobRecords snapshots the in-memory record of every durably-started
// running job, keyed by job id. It is the live overlay EVERY listing of this
// session's jobs lays over the durable fold: fields no event carries live
// only here (Background, Phase, LastActivity), so a folded record reads them
// empty however the job was launched. A run enters the snapshot only once its
// job_started event is appended, so every job here is in the durable log too.
func (jm *jobManager) liveJobRecords() map[string]*jobstore.JobRecord {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	live := make(map[string]*jobstore.JobRecord, len(jm.running))
	for jobID, run := range jm.running {
		if !run.durableStarted {
			continue
		}
		rec := run.rec.Clone()
		// OutputBytes on the live record is only stamped at terminal; a running
		// job's listing reports the live lifetime output count instead of 0.
		if rec.Status == jobstore.StatusRunning && run.output != nil {
			rec.OutputBytes = run.output.Len()
		}
		live[jobID] = rec
	}
	return live
}

func (jm *jobManager) listWithError(filter listFilter) ([]*jobstore.JobRecord, int, error) {
	total := 0
	jobs, err := jm.selectListedJobs(filter, func(jobs []*jobstore.JobRecord) []*jobstore.JobRecord {
		total = len(jobs)
		if filter.Offset > 0 {
			jobs = jobs[min(filter.Offset, len(jobs)):]
		}
		if filter.Limit > 0 && len(jobs) > filter.Limit {
			jobs = jobs[:filter.Limit]
		}
		return jobs
	})
	if err != nil {
		return nil, 0, err
	}
	return jobs, total, nil
}

// selectListedJobs returns copies of the rows choose keeps out of every row filter
// accepts, newest first. choose sees the store's own records, so it only reads
// them; copying after the choice keeps a short list cheap in a long history.
func (jm *jobManager) selectListedJobs(filter listFilter, choose func([]*jobstore.JobRecord) []*jobstore.JobRecord) ([]*jobstore.JobRecord, error) {
	live := jm.liveJobRecords()
	selected, err := jm.store.SelectJobs(func(stored map[string]*jobstore.JobRecord) []*jobstore.JobRecord {
		var jobs []*jobstore.JobRecord
		for jobID, rec := range stored {
			if _, running := live[jobID]; !running && keepListedJobRow(rec, filter, jm.sessionID) {
				jobs = append(jobs, rec)
			}
		}
		for _, rec := range live {
			if keepListedJobRow(rec, filter, jm.sessionID) {
				jobs = append(jobs, rec)
			}
		}
		slices.SortFunc(jobs, newestJobFirst)
		return choose(jobs)
	})
	if err != nil {
		return nil, err
	}
	// A running row outside the snapshot may be a job that started since it was
	// taken. The snapshot cannot be taken inside the selection: jm.mu is held
	// around store calls, never the reverse.
	startedSince := func(rec *jobstore.JobRecord) bool {
		return rec.Status == jobstore.StatusRunning && live[rec.JobID] == nil
	}
	if slices.ContainsFunc(selected, startedSince) {
		now := jm.liveJobRecords()
		for i, rec := range selected {
			if started := now[rec.JobID]; started != nil && startedSince(rec) {
				selected[i] = started
			}
		}
	}
	return selected, nil
}

// newestJobFirst is the order every job listing shows: latest start first, ties
// broken by job ID.
func newestJobFirst(a, b *jobstore.JobRecord) int {
	return cmp.Or(b.StartedAt.Compare(a.StartedAt), cmp.Compare(a.JobID, b.JobID))
}

// keepListedJobRow is the pure per-record filter decision lifted out of
// listWithError: given a record, the requested filter, and the listing
// session's ID, it reports whether the record survives the filter. The wrapper
// keeps every effect (store load, running-job overlay, cloning, sort, limit);
// it merely calls this to decide inclusion. Behavior mirrors the original
// clause order exactly.
func keepListedJobRow(rec *jobstore.JobRecord, filter listFilter, sessionID string) bool {
	if !filter.IncludeNested && (rec.ParentJobID != "" || rec.ParentDelegateID != "") && rec.OwnerSessionID != sessionID {
		return false
	}
	if filter.Status != "" && rec.Status != filter.Status {
		return false
	}
	if len(filter.Statuses) > 0 && !statusAllowed(rec.Status, filter.Statuses) {
		return false
	}
	if filter.Type != "" && rec.Type != filter.Type {
		return false
	}
	if len(filter.Types) > 0 && !typeAllowed(rec.Type, filter.Types) {
		return false
	}
	return true
}

func statusAllowed(status jobstore.Status, allowed []jobstore.Status) bool {
	return slices.Contains(allowed, status)
}

func typeAllowed(jobType jobstore.JobType, allowed []jobstore.JobType) bool {
	return slices.Contains(allowed, jobType)
}

func (jm *jobManager) emitJobStarted(e jobstore.Event, run *runningJob) {
	if jm == nil || jm.emit == nil {
		return
	}
	jobType := string(e.Type)
	task := e.Task
	originTurnID := e.OriginTurnID
	originToolCallID := e.OriginToolCallID
	originItemID := e.OriginItemID
	background := false
	command := ""
	parentDelegateID := e.ParentDelegateID
	intent := ""
	if run != nil {
		if run.rec != nil {
			if run.rec.Type != "" {
				jobType = string(run.rec.Type)
			}
			background = run.rec.Background
			command = run.rec.Command
			parentDelegateID = envvars.FirstNonEmpty(run.rec.ParentDelegateID, parentDelegateID)
			task = envvars.FirstNonEmpty(run.rec.Task, task)
			intent = run.rec.Intent
			originTurnID = envvars.FirstNonEmpty(run.rec.OriginTurnID, originTurnID)
			originToolCallID = envvars.FirstNonEmpty(run.rec.OriginToolCallID, originToolCallID)
			originItemID = envvars.FirstNonEmpty(run.rec.OriginItemID, originItemID)
		}
	}
	if jobType != string(jobstore.JobShell) {
		return
	}
	jm.emit(events.EventJobStarted, events.JobStartedData{
		JobID:            e.JobID,
		JobType:          jobType,
		Status:           string(jobstore.StatusRunning),
		Background:       background,
		Command:          command,
		ParentDelegateID: parentDelegateID,
		Task:             task,
		Intent:           intent,
		TranscriptRef:    shellTranscriptRef(e.JobID),
		OriginTurnID:     originTurnID,
		OriginToolCallID: originToolCallID,
		OriginItemID:     originItemID,
	}, provenance.Clone(e.Provenance))
}

func (jm *jobManager) emitJobFinished(e jobstore.Event, run *runningJob) {
	if jm == nil || jm.emit == nil {
		return
	}
	jobType := string(e.Type)
	task := e.Task
	originTurnID := e.OriginTurnID
	originToolCallID := e.OriginToolCallID
	originItemID := e.OriginItemID
	background := false
	command := ""
	description := ""
	intent := ""
	parentDelegateID := e.ParentDelegateID
	if run != nil && run.rec != nil {
		if run.rec.Type != "" {
			jobType = string(run.rec.Type)
		}
		background = run.rec.Background
		command = run.rec.Command
		description = run.rec.Description
		intent = run.rec.Intent
		parentDelegateID = envvars.FirstNonEmpty(run.rec.ParentDelegateID, parentDelegateID)
		task = envvars.FirstNonEmpty(run.rec.Task, task)
		originTurnID = envvars.FirstNonEmpty(run.rec.OriginTurnID, originTurnID)
		originToolCallID = envvars.FirstNonEmpty(run.rec.OriginToolCallID, originToolCallID)
		originItemID = envvars.FirstNonEmpty(run.rec.OriginItemID, originItemID)
	}
	if jobType != string(jobstore.JobShell) {
		return
	}
	jm.emit(events.EventJobFinished, events.JobFinishedData{
		JobID:            e.JobID,
		JobType:          jobType,
		Status:           string(e.Status),
		Reason:           e.Reason,
		ExhaustionBudget: e.ExhaustionBudget,
		ExhaustionLimit:  e.ExhaustionLimit,
		ExitCode:         e.ExitCode,
		OutputBytes:      e.OutputBytes,
		TranscriptRef:    shellTranscriptRef(e.JobID),
		Background:       background,
		Command:          command,
		ParentDelegateID: parentDelegateID,
		Task:             task,
		Description:      envvars.FirstNonEmpty(description, task),
		Intent:           intent,
		OriginTurnID:     originTurnID,
		OriginToolCallID: originToolCallID,
		OriginItemID:     originItemID,
	}, provenance.Clone(e.Provenance))
}

// errJobNotFound is the shared not-found error for a job lookup by id. It points
// the model at job_list to recover: an unknown id is usually a guessed value or a
// foreground command whose output rode inline and kept no durable job — in both
// cases job_list shows the ids that actually exist.
func errJobNotFound(jobID string) error {
	return &jobNotFoundError{jobID: jobID}
}

// jobNotFoundError keeps the model-facing message text byte-identical to the
// historical fmt.Errorf string while wrapping errJobNotFoundSentinel for
// errors.Is callers.
type jobNotFoundError struct{ jobID string }

func (e *jobNotFoundError) Error() string {
	return fmt.Sprintf("job %q not found — use job_list to see this session's jobs", e.jobID)
}

func (e *jobNotFoundError) Unwrap() error { return errJobNotFoundSentinel }

// isJobNotFoundErr reports whether err is (or wraps) an errJobNotFound value.
func isJobNotFoundErr(err error) bool { return errors.Is(err, errJobNotFoundSentinel) }

type jobOutputExcerptParts struct {
	head          string
	tail          string
	totalBytes    int64
	retainedStart int64
	truncated     bool
}

func (jm *jobManager) readOutput(jobID string, tailBytes int) (content string, total int64, truncated bool, err error) {
	return jm.readOutputEdge(jobID, tailBytes, false)
}

func (jm *jobManager) readOutputFromHead(jobID string, headBytes int) (content string, total int64, truncated bool, err error) {
	return jm.readOutputEdge(jobID, headBytes, true)
}

func (jm *jobManager) readOutputEdge(jobID string, maxBytes int, fromHead bool) (string, int64, bool, error) {
	run, rec, err := jm.recordForRead(jobID)
	if err != nil {
		return "", 0, false, err
	}
	if run != nil {
		if fromHead {
			b, total, truncated, err := run.output.Head(maxBytes)
			return stringOutputResult(b, total, truncated, err)
		}
		return tailOutput(run.output, maxBytes)
	}
	if rec == nil {
		return "", 0, false, errJobNotFound(jobID)
	}
	return readClosedJobOutput(jm.outputPathForJob(rec, jobID), rec, maxBytes, fromHead)
}

func (jm *jobManager) readOutputHeadTail(jobID string, inlineMaxBytes, headBytes, tailBytes int) (jobOutputExcerptParts, error) {
	run, rec, err := jm.recordForRead(jobID)
	if err != nil {
		return jobOutputExcerptParts{}, err
	}
	if run != nil {
		return readJobOutputHeadTail(liveJobOutputEdgeReader(run.output), inlineMaxBytes, headBytes, tailBytes)
	}
	if rec == nil {
		return jobOutputExcerptParts{}, errJobNotFound(jobID)
	}
	return readJobOutputHeadTail(closedJobOutputEdgeReader(jm.outputPathForJob(rec, jobID), rec), inlineMaxBytes, headBytes, tailBytes)
}

// readOutputPage resolves the live owner first and reads one coherent raw
// page. The record it resolved is the projection's one source, so the rider
// never pairs this page's bytes with a record a second lookup re-resolved
// (settlement can land between the two).
func (jm *jobManager) readOutputPage(jobID string, beforeBytes *int64, maxBytes int) (jobstore.OutputWindowSnapshot, *jobstore.JobRecord, bool, error) {
	run, rec, err := jm.recordForRead(jobID)
	if err != nil {
		return jobstore.OutputWindowSnapshot{}, nil, false, err
	}
	if run != nil {
		page, err := run.output.ReadPage(beforeBytes, maxBytes)
		return page, rec, true, err
	}
	if rec == nil {
		return jobstore.OutputWindowSnapshot{}, nil, false, nil
	}
	page, err := readJobOutputPageForRecord(jm.outputPathForJob(rec, jobID), rec, beforeBytes, maxBytes)
	return page, rec, true, err
}

func readJobOutputPageForRecord(path string, rec *jobstore.JobRecord, beforeBytes *int64, maxBytes int) (jobstore.OutputWindowSnapshot, error) {
	page, err := readLocalJobOutputPageSnapshot(path, beforeBytes, maxBytes)
	if err == nil || errors.Is(err, jobstore.ErrOutputPruned) || errors.Is(err, jobstore.ErrInvalidOffset) {
		if err := checkOutputTotalForRecord(rec, page.TotalBytes); err != nil {
			return jobstore.OutputWindowSnapshot{}, err
		}
		if err := checkOutputFileNotGrownPastRecord(rec, page.FileBytes, page.TotalBytes); err != nil {
			return jobstore.OutputWindowSnapshot{}, err
		}
	}
	return page, err
}

// recordForRead resolves jobID's record with the live-first order both
// readOutputPage and Session.JobGet depend on: the running record when the
// job is live, else the store's folded record. run is non-nil only when a live
// job owns jobID (readOutputPage reads the live output buffer through it);
// rec is a SNAPSHOT of the live record when the job is running, else the
// store's already-folded record, and nil when neither holds the job.
//
// The live record is cloned under jm.mu: the job path mutates it in place
// there (finalizeJob, stampLastActivityLocked, noteJobActivity), and a caller
// reads the returned record after the lock is released - the same reason every
// other live-record reader in this file clones under the lock.
func (jm *jobManager) recordForRead(jobID string) (run *runningJob, rec *jobstore.JobRecord, err error) {
	if jm == nil {
		return nil, nil, nil
	}
	jm.mu.Lock()
	run = jm.running[jobID]
	var snapshot *jobstore.JobRecord
	if run != nil {
		snapshot = run.rec.Clone()
	}
	jm.mu.Unlock()
	if run != nil {
		return run, snapshot, nil
	}
	rec, err = jm.store.LoadJob(jobID)
	return nil, rec, err
}

func (jm *jobManager) appendJobOutput(jobID string, output *jobstore.OutputStore, b []byte) (int, error) {
	return jm.appendJobOutputWithProvenance(jobID, output, b, nil)
}

func (jm *jobManager) appendJobOutputWithProvenance(jobID string, output *jobstore.OutputStore, b []byte, p *provenance.Causal) (int, error) {
	if output == nil {
		return 0, nil
	}
	n, err := output.Append(b)
	if err == nil && n > 0 {
		// Len is the post-append lifetime byte count, the offset space the output
		// matcher scans in; pass it as the chunk's end offset.
		jm.feedJobOutputWithProvenance(jobID, b[:n], output.Len(), p)
	}
	return n, err
}

func (jm *jobManager) reconcileLostJobs() error {
	loadRunning := func() (map[string]*jobstore.JobRecord, error) {
		return jm.store.LoadJobsWhere(func(rec *jobstore.JobRecord) bool { return rec.Status == jobstore.StatusRunning })
	}
	return jm.reconcileLostJobsWithLoad(loadRunning, jm.store.LoadWatches)
}

func (jm *jobManager) reconcileLostJobsWithLoad(loadJobs func() (map[string]*jobstore.JobRecord, error), loadWatches func() (map[string]*jobstore.WatchRecord, error)) error {
	recs, err := loadJobs()
	if err != nil {
		return err
	}
	watches, err := loadWatches()
	if err != nil {
		return err
	}

	jm.mu.Lock()
	live := make(map[string]bool, len(jm.running))
	for jobID := range jm.running {
		live[jobID] = true
	}
	jm.mu.Unlock()

	localRecs := make(map[string]*jobstore.JobRecord, len(recs))
	copies := make(map[string]*jobstore.JobRecord)
	for jobID, rec := range recs {
		if rec.OwnerSessionID != "" && rec.OwnerSessionID != jm.sessionID {
			copies[jobID] = rec
			continue
		}
		localRecs[jobID] = rec
	}
	// The owner forwards an end once, when it has one. A copy that missed it
	// takes it from the owner's journal, whether or not the owner opens again.
	// The delegate tree has read the journals of its own delegates by now. One
	// that cannot be read belongs to a delegate the tree no longer knows: its
	// copies stay as they are for the next restore.
	ends, err := endsRecordedByOwners(jm.dir, copies, jm.now())
	if err != nil && jm.emit != nil {
		jm.emit(events.EventWarning, warningDataFromError("the state of a delegate's commands may be out of date, because its record of them could not be read", err), nil)
	}
	for _, jobID := range slices.Sorted(maps.Keys(ends)) {
		if err := jm.forwardEvent(ends[jobID]); err != nil {
			return err
		}
	}

	for _, finished := range jobstore.Reconcile(localRecs, live, jm.now()) {
		rec := localRecs[finished.JobID]
		// The runtime that owned this job is gone. A background shell job's
		// process group survived it, adopted by init: reap it before recording
		// the loss, so the job does not outlive its session (#4843). The reap
		// re-verifies the group's start time, so a recycled pgid stays safe.
		reapBackgroundProcessGroup(rec)
		// A retired delegate's output belongs to the runtime that wrote it and is
		// never read, so its unreadable artifacts cannot stop the restore.
		if string(rec.Type) != delegateResourceType {
			// Commit recovered output before recording its count: bytes batched in
			// the page cache survive a process-only crash, and a durable count
			// naming them would be rejected once a later power loss dropped them.
			if total, err := jobstore.CommitOutput(jm.outputPathForJob(rec, finished.JobID)); err == nil {
				finished.OutputBytes = total
			} else if !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		finished.Provenance = provenance.Clone(rec.Provenance)
		pending := jobstore.Event{
			Kind:        jobstore.EventJobNotificationPending,
			TS:          finished.TS,
			JobID:       finished.JobID,
			TerminalGen: finished.TerminalGen,
			Provenance:  provenance.Clone(rec.Provenance),
		}
		events := []jobstore.Event{finished, pending}
		events = append(events, recoveredTerminalWatchClearEvents(watches, finished.JobID, finished.TS)...)
		if err := jm.appendJobEvents(events); err != nil {
			return err
		}
		if jm.enqueue != nil {
			// The reconcile event's terminal facts are fresher than the
			// loaded record's; every other field projects from the record
			// through the shared constructor.
			notification := jobNotificationFromRecord(rec)
			notification.TerminalGen = finished.TerminalGen
			notification.Status = string(finished.Status)
			notification.Reason = finished.Reason
			notification.ExhaustionBudget = finished.ExhaustionBudget
			notification.ExhaustionLimit = finished.ExhaustionLimit
			notification.OutputBytes = finished.OutputBytes
			notification.ExitCode = finished.ExitCode
			jm.enqueue(notification)
		}
	}
	return nil
}

func recoveredTerminalWatchClearEvents(watches map[string]*jobstore.WatchRecord, jobID string, ts time.Time) []jobstore.Event {
	return watchClearEventsForRecords(watches, ts, "auto_removed_terminal", func(watch *jobstore.WatchRecord) bool {
		return watch.Target == jobID
	})
}

func (jm *jobManager) clearUnrestoredActiveWatches() error {
	watches, err := jm.store.LoadWatches()
	if err != nil {
		return err
	}
	cleared := watchClearEventsForRecords(watches, jm.now(), "runtime_lost", includeAllWatchRecords)
	if err := jm.appendJobEvents(cleared); err != nil {
		return err
	}
	// Nothing has told these watchers their watch is gone. This runs inside the
	// constructor, before the session wires the notification and send rails and
	// before reconcileLostJobs makes the targets' terminal outcomes durable, so
	// the callback-cancellation or send notice is left to
	// noticeUnrestoredWatchEnds later in the restore sequence; the records are
	// what it has to speak from.
	for _, event := range cleared {
		if watch := watches[event.WatchID]; watch != nil {
			jm.watchesLostAtRestore = append(jm.watchesLostAtRestore, watch)
		}
	}
	return nil
}

func includeAllWatchRecords(*jobstore.WatchRecord) bool { return true }

func watchClearEventsForRecords(watches map[string]*jobstore.WatchRecord, ts time.Time, endReason string, include func(*jobstore.WatchRecord) bool) []jobstore.Event {
	if len(watches) == 0 {
		return nil
	}
	var watchIDs []string
	for watchID, watch := range watches {
		if watch == nil || !watch.Active || watch.Generation == "" || !include(watch) {
			continue
		}
		watchIDs = append(watchIDs, watchID)
	}
	slices.Sort(watchIDs)
	events := make([]jobstore.Event, 0, len(watchIDs))
	for _, watchID := range watchIDs {
		watch := watches[watchID]
		events = append(events, jobstore.Event{
			Kind:    jobstore.EventWatchCleared,
			TS:      ts,
			WatchID: watchID,
			Watch: &jobstore.WatchEvent{
				Generation: watch.Generation,
				EndReason:  endReason,
			},
		})
	}
	return events
}

func (jm *jobManager) outputPathForJob(rec *jobstore.JobRecord, jobID string) string {
	if rec != nil && rec.OutputPath != "" {
		return rec.OutputPath
	}
	return filepath.Join(jm.dir, "jobs", jobID+".log")
}

// runningJobIDs returns a snapshot of the durably-started running job IDs.
func (jm *jobManager) runningJobIDs() []string {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	ids := make([]string, 0, len(jm.running))
	for jobID, run := range jm.running {
		if run.durableStarted {
			ids = append(ids, jobID)
		}
	}
	return ids
}

// jobStopReceipt is the exact process-local completion boundary for the run
// observed by stopWithReceipt. It is captured while jm.mu still protects that
// run, before its signal callback can begin asynchronous termination.
type jobStopReceipt struct {
	manager *jobManager
	jobID   string
	run     *runningJob
}

func (r jobStopReceipt) wait() error {
	if r.manager != nil && r.manager.stopReceiptBeforeWait != nil {
		r.manager.stopReceiptBeforeWait(r.jobID)
	}
	if r.run == nil || r.run.done == nil {
		return fmt.Errorf("owned job %s has no completion receipt", r.jobID)
	}
	<-r.run.done
	if runningJobCompletion(r.run.completion.Load()) != runningJobCompletionDurable {
		return fmt.Errorf("owned job %s ended without durable completion", r.jobID)
	}
	return nil
}

func (jm *jobManager) stop(jobID string) (*jobstore.JobRecord, error) {
	rec, _, err := jm.stopWithReceipt(jobID)
	return rec, err
}

func (jm *jobManager) stopRunningJobLocked(jobID string, run *runningJob) (*jobstore.JobRecord, *jobStopReceipt, func(), error) {
	rec := run.rec.Clone()
	receipt := &jobStopReceipt{manager: jm, jobID: jobID, run: run}
	if run.finalize != nil || run.terminal != nil || run.rec.Status.IsTerminal() {
		return rec, receipt, nil, nil
	}
	run.stopStatus = jobstore.StatusCancelled
	run.stopReason = "stopped_by_parent"
	rec.Status = run.stopStatus
	rec.Reason = run.stopReason
	return rec, receipt, run.signal, nil
}

// stopRunningWithReceipts captures every durably-started run and accepts its
// stop while one jm.mu critical section excludes finalization and abandonment.
// Signal callbacks run only after the lock is released.
func (jm *jobManager) stopRunningWithReceipts() ([]*jobstore.JobRecord, []jobStopReceipt, error) {
	jm.mu.Lock()
	var stopped []*jobstore.JobRecord
	var receipts []jobStopReceipt
	var signals []func()
	var stopErr error
	for jobID, run := range jm.running {
		if !run.durableStarted {
			continue
		}
		rec, receipt, signal, err := jm.stopRunningJobLocked(jobID, run)
		if err != nil {
			stopErr = errors.Join(stopErr, err)
			continue
		}
		if rec != nil {
			stopped = append(stopped, rec)
		}
		if receipt != nil {
			receipts = append(receipts, *receipt)
		}
		if signal != nil {
			signals = append(signals, signal)
		}
	}
	jm.mu.Unlock()
	for _, signal := range signals {
		signal()
	}
	return stopped, receipts, stopErr
}

// stopWithReceipt preserves stop's nonblocking contract while giving the
// delegate fatal-finalization path an exact run receipt to join. Callers must
// wait only after all subtree jobs have been signalled and no manager or
// session lock is held.
func (jm *jobManager) stopWithReceipt(jobID string) (*jobstore.JobRecord, *jobStopReceipt, error) {
	jm.mu.Lock()
	run := jm.running[jobID]
	if run != nil {
		rec, receipt, signal, err := jm.stopRunningJobLocked(jobID, run)
		jm.mu.Unlock()
		if err != nil {
			return nil, nil, err
		}
		if signal != nil {
			signal()
		}
		return rec, receipt, nil
	}
	jm.mu.Unlock()

	rec, err := jm.store.LoadJob(jobID)
	if err != nil {
		return nil, nil, err
	}
	if rec == nil {
		return nil, nil, errJobNotFound(jobID)
	}
	return rec, nil, nil
}

// leaveRunningLocked removes a run whose caller still has to close its output,
// tell its owner and signal done, and records that work for closeRuntimeState.
// The run leaves first because the owner's activity report counts the running
// map and whoever wakes on done expects the run to be out of it. Callers must
// hold jm.mu.
func (jm *jobManager) leaveRunningLocked(run *runningJob) {
	delete(jm.running, run.rec.JobID)
	jm.finishing = slices.DeleteFunc(jm.finishing, func(done chan struct{}) bool { return channelClosed(done) })
	jm.finishing = append(jm.finishing, run.done)
}

func (jm *jobManager) finalize(jobID string, status jobstore.Status, reason string, exitCode *int) error {
	return jm.finalizeWithRun(jobID, func(run *runningJob) (jobstore.Status, string, *int, error) {
		return status, reason, exitCode, nil
	})
}

// finalizeKeptSync finalizes a within-bound shell job that is being kept
// (complete-or-handle, spec §0.6). It fires watches but does NOT append
// EventJobNotificationPending or enqueue an owner notification — the model
// already received the complete result inline (spec §6.4d).
func (jm *jobManager) finalizeKeptSync(run *runningJob, status jobstore.Status, reason string, exitCode *int) error {
	defer jm.publishWatchActivity()
	jm.mu.Lock()
	terminal := run.terminal
	jm.mu.Unlock()
	if terminal == nil {
		var err error
		terminal, err = jm.writeFinishJob(run, status, reason, exitCode)
		if err != nil {
			return err
		}
	}
	if err := jm.forwardFinishedJob(run, terminal); err != nil {
		return err
	}
	jm.emitFinishedJob(run, terminal)

	jm.mu.Lock()
	if jm.running[run.rec.JobID] != run || run.terminal != terminal {
		jm.mu.Unlock()
		return nil
	}
	watchRegistryEvents, expiredWatches, watchRootProvenance := jm.expireJobWatchesLocked(run.rec.JobID)
	if err := jm.appendRegistry(watchRegistryEvents); err != nil {
		jm.mu.Unlock()
		return err
	}
	watchNotifications, watchDeliveries := jm.completeExpiredJobWatchesLocked(run.rec.JobID, expiredWatches, watchRootProvenance)
	jm.mu.Unlock()
	jm.enqueueWatchNotifications(watchNotifications)
	jm.recordWatchSendsAndKick(watchDeliveries)
	// No EventJobNotificationPending, no jm.enqueue call: kept within-bound
	// jobs completed before the tool returned (spec §6.4d).

	jm.mu.Lock()
	leavingRunning := false
	if jm.running[run.rec.JobID] == run && run.terminal == terminal {
		jm.leaveRunningLocked(run)
		leavingRunning = true
	}
	owner := jm.stableOwner
	jm.mu.Unlock()
	if leavingRunning && owner != nil {
		owner.managedJobFinished()
	}
	_ = run.output.Close()
	run.delegateShell.finish()
	run.closeDoneDurable()
	return nil
}

func (jm *jobManager) finalizeWithRun(jobID string, prepare func(*runningJob) (jobstore.Status, string, *int, error)) error {
	return jm.finalizeWithRunMode(jobID, prepare, true)
}

func (jm *jobManager) finalizeWithRunMode(jobID string, prepare func(*runningJob) (jobstore.Status, string, *int, error), armNotification bool) error {
	jm.mu.Lock()
	run := jm.running[jobID]
	if run == nil {
		jm.mu.Unlock()
		return nil
	}
	if run.finalize != nil {
		attempt := run.finalize
		jm.mu.Unlock()
		<-attempt.done
		return attempt.err
	}
	attempt := &finalizeAttempt{done: make(chan struct{})}
	run.finalize = attempt
	terminal := run.terminal
	jm.mu.Unlock()

	var err error
	if terminal == nil {
		status, reason, exitCode, prepareErr := prepare(run)
		if prepareErr != nil {
			err = prepareErr
		} else if armNotification {
			err = jm.finishJob(run, status, reason, exitCode)
		} else {
			err = jm.finalizeKeptSync(run, status, reason, exitCode)
		}
	} else {
		if armNotification {
			err = jm.forwardFinishedJob(run, terminal)
			if err == nil {
				jm.emitFinishedJob(run, terminal)
				err = jm.armFinalizedJob(run, terminal)
			}
		} else {
			err = jm.finalizeKeptSync(run, "", "", nil)
		}
	}

	attempt.err = err
	close(attempt.done)

	jm.mu.Lock()
	if jm.running[jobID] == run && run.finalize == attempt {
		run.finalize = nil
	}
	jm.mu.Unlock()

	return err
}

func (jm *jobManager) finishJob(run *runningJob, status jobstore.Status, reason string, exitCode *int) error {
	terminal, err := jm.writeFinishJob(run, status, reason, exitCode)
	if err != nil {
		return err
	}
	return jm.armFinalizedJob(run, terminal)
}

// writeFinishJob writes EventJobFinished and updates the in-memory record but
// does not arm owner notification. It is split out so finalizeKeptSync can
// finalize without notification-arming (spec §6.4d).
func (jm *jobManager) writeFinishJob(run *runningJob, status jobstore.Status, reason string, exitCode *int) (*terminalJob, error) {
	var outputBytes int64
	// Append batches its barriers now, so the finish seam is where the log and
	// its metadata become durable together. The record written below names
	// outputBytes, and every later reader compares that count against the
	// metadata's total.
	if err := run.output.Flush(); err != nil {
		return nil, &terminalRecordPersistError{status: status, err: err}
	}
	if _, total, _, err := run.output.Tail(0); err == nil {
		outputBytes = total
	}

	endedAt := jm.now()
	terminal := &terminalJob{
		status:      status,
		reason:      reason,
		exitCode:    exitCode,
		endedAt:     endedAt,
		outputBytes: outputBytes,
		generation:  jobstore.NewTerminalGeneration(),
	}
	finished := jobstore.Event{
		Kind:             jobstore.EventJobFinished,
		TS:               endedAt,
		JobID:            run.rec.JobID,
		Status:           terminal.status,
		Reason:           terminal.reason,
		ExhaustionBudget: terminal.exhaustionBudget,
		ExhaustionLimit:  terminal.exhaustionLimit,
		ExitCode:         terminal.exitCode,
		EndedAt:          &endedAt,
		OutputBytes:      terminal.outputBytes,
		TerminalGen:      terminal.generation,
		Provenance:       provenance.Clone(run.rec.Provenance),
	}
	terminal.finished = finished
	if err := jm.appendEvent(finished); err != nil {
		return nil, &terminalRecordPersistError{status: finished.Status, err: err}
	}

	jm.mu.Lock()
	if jm.running[run.rec.JobID] == run {
		run.terminal = terminal
		run.rec.Status = terminal.status
		run.rec.Reason = terminal.reason
		run.rec.ExhaustionBudget = terminal.exhaustionBudget
		run.rec.ExhaustionLimit = terminal.exhaustionLimit
		run.rec.ExitCode = terminal.exitCode
		run.rec.EndedAt = &terminal.endedAt
		run.rec.OutputBytes = terminal.outputBytes
		run.rec.TerminalGen = terminal.generation
	}
	jm.mu.Unlock()

	if err := jm.forwardFinishedJob(run, terminal); err != nil {
		return nil, err
	}
	jm.emitFinishedJob(run, terminal)
	return terminal, nil
}

func (jm *jobManager) forwardFinishedJob(run *runningJob, terminal *terminalJob) error {
	if terminal == nil || terminal.finishedForwarded {
		return nil
	}
	if jm.forwardDisabled(run) {
		return nil
	}
	if err := jm.forwardSnapshot(terminal.finished); err != nil {
		return err
	}
	jm.mu.Lock()
	if jm.running[run.rec.JobID] == run && run.terminal == terminal {
		terminal.finishedForwarded = true
	}
	jm.mu.Unlock()
	return nil
}

func (jm *jobManager) emitFinishedJob(run *runningJob, terminal *terminalJob) {
	if terminal == nil || terminal.finishedEmitted {
		return
	}
	jm.emitJobFinished(terminal.finished, run)
	jm.mu.Lock()
	if jm.running[run.rec.JobID] == run && run.terminal == terminal {
		terminal.finishedEmitted = true
	}
	jm.mu.Unlock()
}

func (jm *jobManager) appendStartForwardFailure(jobID string, output *jobstore.OutputStore, p *provenance.Causal) error {
	var outputBytes int64
	if output != nil {
		if err := output.Flush(); err != nil {
			return &terminalRecordPersistError{status: jobstore.StatusFailed, err: err}
		}
		if _, total, _, err := output.Tail(0); err == nil {
			outputBytes = total
		}
	}
	endedAt := jm.now()
	return jm.appendEvent(jobstore.Event{
		Kind:        jobstore.EventJobFinished,
		TS:          endedAt,
		JobID:       jobID,
		Status:      jobstore.StatusFailed,
		Reason:      "forward_failed",
		EndedAt:     &endedAt,
		OutputBytes: outputBytes,
		TerminalGen: jobstore.NewTerminalGeneration(),
		Provenance:  provenance.Clone(p),
	})
}

func validateStructuredResult(value any, resultSchema any) (err error) {
	return validateStructuredResultWithAddResource(value, resultSchema, func(c *jsonschema.Compiler, uri string, r io.Reader) error {
		return c.AddResource(uri, r)
	})
}

func validateStructuredResultWithAddResource(value any, resultSchema any, addResource func(*jsonschema.Compiler, string, io.Reader) error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("schema validation panicked: %v", r)
		}
	}()

	b, err := json.Marshal(resultSchema)
	if err != nil {
		return err
	}
	c := llm.NewClosedSchemaCompiler()
	const schemaURI = "urn:evener:delegate-result-schema"
	if err := addResource(c, schemaURI, bytes.NewReader(b)); err != nil {
		return err
	}
	compiled, err := c.Compile(schemaURI)
	if err != nil {
		return err
	}
	return compiled.Validate(value)
}

func (jm *jobManager) hasLiveRuns() bool {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	return len(jm.running) > 0
}

func (jm *jobManager) hasNoticeEmissionInFlight() bool {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	return jm.noticesInFlight > 0
}

func (jm *jobManager) noteNoticeEmission(delta int) {
	jm.mu.Lock()
	jm.noticesInFlight += delta
	jm.mu.Unlock()
}

// enqueueNotifications queues a group of notifications onto the owner's rail
// and wakes it ONCE, reporting whether anything was queued (a manager with no
// rail wired queues nothing, and its owner still owes a kick). Every notice
// still travels the same single enqueue rail; only the wake is held, so one
// event that has several things to say costs the model one turn, not one turn
// per thing. Without a session-wired hold it degrades to a wake per notice,
// which is the old behavior and still correct — just noisier.
func (jm *jobManager) enqueueNotifications(notifs []jobNotification) bool {
	if len(notifs) == 0 || jm.enqueue == nil {
		return false
	}
	release := func() {}
	if jm.holdWake != nil {
		release = jm.holdWake()
	}
	defer release()
	for _, n := range notifs {
		jm.enqueue(n)
	}
	return true
}

func (jm *jobManager) armFinalizedJob(run *runningJob, terminal *terminalJob) error {
	defer jm.publishWatchActivity()
	jm.noteNoticeEmission(1)
	defer jm.noteNoticeEmission(-1)
	jm.mu.Lock()
	if jm.running[run.rec.JobID] != run || run.terminal != terminal {
		jm.mu.Unlock()
		return nil
	}
	pendingAppended := terminal.notificationPendingAppended
	var watchNotifications []jobNotification
	var watchDeliveries []watchSendDelivery
	var watchRegistryEvents []jobstore.Event
	var expiredWatches []expiredJobWatch
	var watchRootProvenance *provenance.Causal
	if !pendingAppended {
		watchRegistryEvents, expiredWatches, watchRootProvenance = jm.expireJobWatchesLocked(run.rec.JobID)
	}

	// A completion is ONE event with two things to say: the watches it settled
	// and the job's own terminal status. They are collected here and queued
	// together at the end, so an idle owner is woken once and reads both in the
	// same notification turn instead of being interrupted twice about the same
	// completion. Only the wake is coalesced — every durable record below is
	// written exactly where and when it was before.
	var ownNotices []jobNotification
	var watchSendRecorded bool
	flushNotices := func() {
		if queued := jm.enqueueNotifications(ownNotices); watchSendRecorded && !queued {
			jm.kick()
		}
		ownNotices = nil
		watchSendRecorded = false
	}

	if !pendingAppended {
		if err := jm.appendRegistry(watchRegistryEvents); err != nil {
			jm.mu.Unlock()
			return err
		}
		watchNotifications, watchDeliveries = jm.completeExpiredJobWatchesLocked(run.rec.JobID, expiredWatches, watchRootProvenance)
		jm.mu.Unlock()
		ownNotices = jm.routeWatchNotifications(watchNotifications)
		var tokens []jobNotification
		tokens, watchSendRecorded, _ = jm.recordWatchSends(watchDeliveries)
		ownNotices = append(ownNotices, tokens...)
	} else {
		jm.mu.Unlock()
	}

	if !pendingAppended {
		pending := jobstore.Event{
			Kind:        jobstore.EventJobNotificationPending,
			TS:          terminal.endedAt,
			JobID:       run.rec.JobID,
			TerminalGen: terminal.generation,
			Provenance:  provenance.Clone(run.rec.Provenance),
		}
		if err := jm.appendEvent(pending); err != nil {
			flushNotices()
			return err
		}
		jm.mu.Lock()
		if jm.running[run.rec.JobID] == run && run.terminal == terminal {
			terminal.notificationPending = pending
			terminal.notificationPendingAppended = true
		}
		jm.mu.Unlock()
	}

	if hook := jm.testOnlyAfterNotifyPendingAppend; hook != nil && terminal.notificationPendingAppended {
		hook(run.rec.JobID)
	}

	if err := jm.forwardPendingJobNotification(run, terminal); err != nil {
		flushNotices()
		return err
	}
	_, stableOwner, err := jm.persistStableShellAttention(run.rec.JobID)
	if err != nil {
		flushNotices()
		return err
	}

	jm.mu.Lock()
	if jm.running[run.rec.JobID] == run {
		jm.leaveRunningLocked(run)
	} else {
		jm.mu.Unlock()
		flushNotices()
		return nil
	}
	owner := jm.stableOwner
	jm.mu.Unlock()
	if owner != nil {
		owner.managedJobFinished()
	}

	_ = run.output.Close()

	if stableOwner == nil {
		// Enqueue the terminal owner notification BEFORE closing done: anything that
		// wakes on done (blocked reads, boundary checks) must find the notification
		// already queued, or a notification turn driven right after the wake drains
		// an empty queue and the delivery slips a boundary. The watch settlements
		// collected above ride the same enqueue, in the documented order — watch
		// notices first, then the terminal.
		// The terminal struct's facts are fresher than the start-time
		// record; every other field projects from the record through the
		// shared constructor.
		ownNotice := jobNotificationFromRecord(run.rec)
		ownNotice.TerminalGen = terminal.generation
		ownNotice.Status = string(terminal.status)
		ownNotice.Reason = terminal.reason
		ownNotice.ExhaustionBudget = terminal.exhaustionBudget
		ownNotice.ExhaustionLimit = terminal.exhaustionLimit
		ownNotice.OutputBytes = terminal.outputBytes
		ownNotice.ExitCode = terminal.exitCode
		ownNotices = append(ownNotices, ownNotice)
	}
	flushNotices()
	run.delegateShell.finish()
	run.closeDoneDurable()
	return nil
}

func stableShellAttentionID(jobID, terminalGeneration string) string {
	return "shell:" + jobID + ":" + terminalGeneration
}

func (jm *jobManager) persistStableShellAttention(jobID string) (string, *Session, error) {
	jm.mu.Lock()
	owner := jm.stableOwner
	parentDelegateID := jm.parentDelegateID
	jm.mu.Unlock()
	if owner == nil || parentDelegateID == "" {
		return "", nil, nil
	}
	record, err := jm.store.LoadJob(jobID)
	if err != nil {
		return "", owner, err
	}
	if record == nil || record.Type != jobstore.JobShell || record.ParentDelegateID != parentDelegateID || record.TerminalGen == "" || !record.Status.IsTerminal() {
		return "", owner, errors.New("stable shell attention source is incomplete")
	}
	attentionID := stableShellAttentionID(record.JobID, record.TerminalGen)
	notification := jobNotificationFromRecord(record)
	content := owner.formatJobNotificationReminder([]deliverableJobNotification{{notification: notification, terminalGen: record.TerminalGen}})
	if _, err := owner.appendDelegateNotificationDurably(attentionID, content); err != nil {
		return "", owner, err
	}
	// Arm before acknowledging delivery: a failed arm must leave the record
	// NotifyPending so retry and recovery know the wake did not publish. Once
	// the arm returns, the receiver can wake and ask whether this job is still
	// drainable work; outstandingDrainJobIDsByBackground reads the committed
	// attention row rather than waiting for the acknowledgement below.
	if err := owner.armDelegateAttention(attentionID); err != nil {
		return "", owner, err
	}
	if hook := jm.testOnlyAfterStableAttentionArm; hook != nil {
		hook(record.JobID)
	}
	if record.NotifyState != jobstore.NotifyDelivered {
		delivered := jobstore.Event{
			Kind:        jobstore.EventJobNotificationDelivered,
			TS:          jm.now(),
			JobID:       record.JobID,
			TerminalGen: record.TerminalGen,
		}
		if err := jm.appendEvent(delivered); err != nil {
			return "", owner, err
		}
		if err := jm.forwardSnapshot(delivered); err != nil {
			owner.emit(warningDataFromError("forward stable shell attention acknowledgement", err))
		}
	}
	return attentionID, owner, nil
}

func (jm *jobManager) forwardPendingJobNotification(run *runningJob, terminal *terminalJob) error {
	if terminal == nil || terminal.notificationPendingForwarded || !terminal.notificationPendingAppended {
		return nil
	}
	if jm.forwardDisabled(run) {
		return nil
	}
	if err := jm.forwardSnapshot(terminal.notificationPending); err != nil {
		return err
	}
	jm.mu.Lock()
	if jm.running[run.rec.JobID] == run && run.terminal == terminal {
		terminal.notificationPendingForwarded = true
	}
	jm.mu.Unlock()
	return nil
}

func (jm *jobManager) forwardDisabled(run *runningJob) bool {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	return run != nil && run.forwardDisabled
}

// rearmTerminalNotificationDecision is the pure per-record decision lifted out
// of armPendingTerminalNotifications: on restore a session re-arms only its own
// terminal records that still carry a terminal generation and have not yet
// delivered (spec §3 settle). rearm reports whether the record is re-armed and
// enqueued; appendEvent reports whether a fresh pending event must first be
// persisted (only for a not-yet-armed record). appendEvent implies rearm.
func rearmTerminalNotificationDecision(rec *jobstore.JobRecord, sessionID string) (rearm, appendEvent bool) {
	if rec.OwnerSessionID != "" && rec.OwnerSessionID != sessionID {
		return false, false
	}
	terminalPending := rec.Status.IsTerminal() && rec.TerminalGen != "" &&
		(rec.NotifyState == jobstore.NotifyNotArmed || rec.NotifyState == jobstore.NotifyPending)
	if !terminalPending {
		return false, false
	}
	return true, rec.NotifyState == jobstore.NotifyNotArmed
}

func (jm *jobManager) armPendingTerminalNotifications() error {
	recs, err := jm.store.LoadJobsWhere(func(rec *jobstore.JobRecord) bool {
		// Restore re-arm filters to OWNED records (spec §3 settle). A forwarded
		// copy of a direct child's own job (OwnerSessionID is the child, not this
		// session) is a DRIVE SIGNAL, not the parent's render: re-arming it onto
		// the parent's rail would wake-storm the parent about jobs it does not own
		// at every restart. The child's own ledger re-arms in the child's own
		// restore and renders in the child's own turn; the parent drives it.
		rearm, _ := rearmTerminalNotificationDecision(rec, jm.sessionID)
		return rearm
	})
	if err != nil {
		return err
	}
	for _, rec := range slices.SortedFunc(maps.Values(recs), newestJobFirst) {
		pending := jobstore.Event{
			Kind:        jobstore.EventJobNotificationPending,
			TS:          jm.now(),
			JobID:       rec.JobID,
			TerminalGen: rec.TerminalGen,
			Provenance:  provenance.Clone(rec.Provenance),
		}
		if _, appendEvent := rearmTerminalNotificationDecision(rec, jm.sessionID); appendEvent {
			if err := jm.appendEvent(pending); err != nil {
				return err
			}
		}
		_, owner, err := jm.persistStableShellAttention(rec.JobID)
		if err != nil {
			return err
		}
		if owner != nil {
			continue
		}
		if jm.enqueue != nil {
			jm.enqueue(jobNotificationFromRecord(rec))
		}
	}
	return nil
}

func tailOutput(output *jobstore.OutputStore, tailBytes int) (string, int64, bool, error) {
	b, total, truncated, err := output.Tail(tailBytes)
	return stringOutputResult(b, total, truncated, err)
}

func stringOutputResult(b []byte, total int64, truncated bool, err error) (string, int64, bool, error) {
	if err != nil {
		return "", total, truncated, err
	}
	return string(b), total, truncated, nil
}

// checkOutputTotalForRecord rejects a finished job's output file whose
// lifetime total disagrees with the job record.
func checkOutputTotalForRecord(rec *jobstore.JobRecord, total int64) error {
	if rec != nil && rec.Status.IsTerminal() && rec.OutputBytes != total {
		return fmt.Errorf("jobstore: output metadata total %d does not match job record total %d", total, rec.OutputBytes)
	}
	return nil
}

// checkOutputFileNotGrownPastRecord refuses a terminal job's output file whose
// physical length exceeds the bytes its metadata vouches for. A finished record
// is durable before the file grows, so growth is an append made outside the
// store, not a lost tail: serving it would hand out bytes nothing checksummed.
func checkOutputFileNotGrownPastRecord(rec *jobstore.JobRecord, fileBytes, total int64) error {
	if rec != nil && rec.Status.IsTerminal() && fileBytes > total {
		return fmt.Errorf("jobstore: output file holds %d bytes but its record vouches for %d", fileBytes, total)
	}
	return nil
}

// readClosedJobOutput reads a head or tail window of a closed job's visible
// output. The window and the metadata describing it come from one opened
// regular file (readLocalJobOutputSnapshot reopens once on a concurrent
// change), and output whose lifetime total disagrees with rec is refused.
func readClosedJobOutput(path string, rec *jobstore.JobRecord, maxBytes int, fromHead bool) (output string, totalBytes int64, truncated bool, err error) {
	snapshot, err := readLocalJobOutputSnapshot(path, maxBytes, fromHead)
	snapshot, err = validateClosedJobOutputSnapshot(rec, snapshot, err)
	if err != nil {
		return "", 0, false, err
	}
	return string(snapshot.Content), snapshot.TotalBytes, snapshot.Truncated, nil
}

type outputEdgeReader func(maxBytes int, fromHead bool) (string, int64, int64, bool, error)

func liveJobOutputEdgeReader(output *jobstore.OutputStore) outputEdgeReader {
	return func(maxBytes int, fromHead bool) (string, int64, int64, bool, error) {
		var b []byte
		var total int64
		var truncated bool
		var err error
		if fromHead {
			b, total, truncated, err = output.Head(maxBytes)
		} else {
			b, total, truncated, err = output.Tail(maxBytes)
		}
		if err != nil {
			return "", 0, 0, false, err
		}
		return string(b), total, output.RetainedStart(), truncated, nil
	}
}

func closedJobOutputEdgeReader(path string, rec *jobstore.JobRecord) outputEdgeReader {
	return func(maxBytes int, fromHead bool) (string, int64, int64, bool, error) {
		snap, err := readLocalJobOutputSnapshot(path, maxBytes, fromHead)
		snap, err = validateClosedJobOutputSnapshot(rec, snap, err)
		if err != nil {
			return "", 0, 0, false, err
		}
		return string(snap.Content), snap.TotalBytes, snap.RetainedStart, snap.Truncated, nil
	}
}

func validateClosedJobOutputSnapshot(rec *jobstore.JobRecord, snapshot jobstore.OutputSnapshot, err error) (jobstore.OutputSnapshot, error) {
	if err != nil {
		return jobstore.OutputSnapshot{}, err
	}
	if totalErr := checkOutputTotalForRecord(rec, snapshot.TotalBytes); totalErr != nil {
		return jobstore.OutputSnapshot{}, totalErr
	}
	if grownErr := checkOutputFileNotGrownPastRecord(rec, snapshot.FileBytes, snapshot.TotalBytes); grownErr != nil {
		return jobstore.OutputSnapshot{}, grownErr
	}
	return snapshot, nil
}

func readJobOutputHeadTail(readEdge outputEdgeReader, inlineMaxBytes, headBytes, tailBytes int) (jobOutputExcerptParts, error) {
	content, total, retainedStart, truncated, err := readEdge(inlineMaxBytes, false)
	if err != nil {
		return jobOutputExcerptParts{}, err
	}
	if total-retainedStart <= int64(inlineMaxBytes) {
		return jobOutputExcerptParts{head: content, totalBytes: total, retainedStart: retainedStart, truncated: truncated}, nil
	}
	head, headTotal, _, _, err := readEdge(headBytes, true)
	if err != nil {
		return jobOutputExcerptParts{}, err
	}
	var tail string
	tailTotal, tailRetainedStart := total, retainedStart
	switch {
	case tailBytes == 0:
		tail = ""
	case tailBytes > 0 && tailBytes <= inlineMaxBytes && len(content) >= tailBytes:
		tail = string(runetrim.TrimLeadingPartial([]byte(content[len(content)-tailBytes:])))
	default:
		tail, tailTotal, tailRetainedStart, _, err = readEdge(tailBytes, false)
		if err != nil {
			return jobOutputExcerptParts{}, err
		}
	}
	return jobOutputExcerptParts{head: head, tail: tail, totalBytes: max(headTotal, tailTotal), retainedStart: tailRetainedStart, truncated: true}, nil
}

// grepOutputFile greps a closed job's visible output through one opened
// regular file (reopened once on a concurrent change), refusing it before any
// scanning when its metadata total disagrees with rec.
func grepOutputFile(path string, re *regexp.Regexp, limitBytes int, rec *jobstore.JobRecord) ([]jobstore.Match, error) {
	return readOpenedJobOutput(path, func(f *os.File) ([]jobstore.Match, error) {
		return jobstore.GrepOutputFileLimitFromFile(path, f, re, limitBytes, maxJobGrepMatches, maxJobGrepLineBytes, func(total, fileBytes int64) error {
			if totalErr := checkOutputTotalForRecord(rec, total); totalErr != nil {
				return totalErr
			}
			return checkOutputFileNotGrownPastRecord(rec, fileBytes, total)
		})
	})
}
