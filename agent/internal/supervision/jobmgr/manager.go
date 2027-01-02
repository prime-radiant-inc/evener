package jobmgr

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/backoff"
	"primeradiant.com/evener/agent/internal/bucketref"
	"primeradiant.com/evener/agent/internal/clock"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/jobview"
	"primeradiant.com/evener/agent/internal/locktrace"
	"primeradiant.com/evener/agent/internal/retirement"
	"primeradiant.com/evener/agent/internal/supervision"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/execsupport/fsatomic"
	"primeradiant.com/evener/identifier"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ErrNoJobStore marks a durable read through a manager without a bound job store.
var ErrNoJobStore = errors.New("job manager has no job store")
var errNoJobStore = ErrNoJobStore

var ErrClosing = errors.New("job manager is closing")

type Manager struct {
	// Bound once before publication. Each call consults the current retirement
	// controller or receiver ancestry, independent of stable-parent routing.
	admitMutation     func(category string) (func(), error)
	emitWatchActivity func(ctx context.Context, receiver string) bool
	mu                locktrace.Mutex
	// liveActivityFold folds this manager's own journal for the live activity
	// path. It lives here, not in the process-wide fold cache, so the activity
	// read has a committed boundary (this manager's store), a lifetime tied to
	// its waiters, and retention a descendant-heavy tree cannot evict. See
	// jobstore.LiveFold.
	liveActivityFold       jobstore.LiveFold
	watchActivityMu        sync.Mutex
	watchActivityReceivers map[string]struct{}
	watchNotifyMu          locktrace.Mutex
	watchPersistMu         sync.Mutex
	// watchPersistDone is non-nil while one watch-journal transition owns the
	// process-local serialization token. Waiters observe it under watchPersistMu
	// and wait only after releasing that mutex.
	watchPersistDone chan struct{}
	dir              string
	sessionID        string
	transcriptRef    string
	store            *jobstore.Store
	// mu guards runs and watches together so readers see one lifecycle state.
	runs job.Registry
	// noticesInFlight spans job finalization start or watch retirement through
	// notification enqueue.
	// Guarded by jm.mu, like runs, which includes runs still finalizing.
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
	owedTimerEndRetry backoff.Timer
	// watches holds this manager's active watch configurations and the
	// configurations that have left the active set but still owe a terminal
	// flush. It has no lock of its own: callers hold jm.mu throughout each
	// registry operation, including iteration, and every mutable watchConfig
	// field is guarded by jm.mu.
	watches watch.Registry[watchKey, *watchConfig]
	// hubRosterReplacement serializes roster setup through failure cleanup.
	// Initialized under jm.mu, acquired without holding jm.mu or Session.mu.
	hubRosterReplacement chan struct{}
	// watchHistory is a bounded, latest-trimmed ring of watches that have left
	// the active set, surfaced by job_list so a fired-then-removed watch stays
	// legible. Guarded by jm.mu.
	watchHistory []watchHistoryEntry
	// watchSends is the ledger of watch-send delivery claims, supersession,
	// transcription, delivered markers, delegate receipts and settlement
	// retries. Its state is private to it; every transition runs under jm.mu,
	// and the receipt, wake and count effects it hands back run outside that
	// lock.
	watchSends watch.Ledger[*watchConfig, watch.Receipt]
	// watchesLostAtRestore holds the durable records of the watches this restore
	// ended (clearUnrestoredActiveWatches), owed a callback-cancellation or send
	// end notice by noticeUnrestoredWatchEnds. Written once at construction, read
	// once in the restore sequence, both before the manager is shared.
	watchesLostAtRestore   []*jobstore.WatchRecord
	closing                bool
	appendEvent            func(jobstore.Event) error
	appendEvents           func([]jobstore.Event) error
	createOutput           OutputStoreOpener
	newJobID               func(string) (string, error)
	appendAbandonSnapshots func([]watchSendTerminalSnapshot) ([]watchSendTerminalSnapshot, error)
	appendTeardown         func([]watchSendTerminalSnapshot, []watchConfigTerminalSnapshot) error
	appendRegistry         func([]jobstore.Event) error
	emit                   func(events.EventKind, events.EventData, *provenance.Causal)

	forward          func(jobstore.Event) error
	parentJobID      string
	parentDelegateID string
	enqueue          func(delivery.JobNotification)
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
	// the notification as delivered and before the job leaves the run registry.
	// It is nil in production; deterministic tests hold the finalization here to
	// prove a receiver woken by the arm never treats the already-told completion
	// as drainable work.
	testOnlyAfterStableAttentionArm func(jobID string)
	// testOnlyAfterRematerializeDurableLoad fires after selecting stranded shell
	// notifications, before re-enqueueing them.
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
	// the instant it is scheduled to fire. goalHold mirrors the session's
	// parked goal so ongoing output cannot postpone its wake indefinitely.
	// All guarded by mu.
	longRunningTimer   clock.Timer
	longRunningTimerAt time.Time
	goalHold           job.GoalHold
	// reminderClock times that cadence. It is deliberately not clock: the
	// job-lifecycle timers (foreground wait, finalize retry) must stay the only
	// waiters on the job clock, or a test counting them with BlockUntil would
	// see the silence reminder instead.
	reminderClock clock.Clock
	// closeGrace bounds how long closeRuntimeState waits for each still-running
	// job to finalize before abandoning it. Seeded from DefaultCloseGrace at
	// construction so tests can shrink the graceful-shutdown window.
	closeGrace   time.Duration
	watchTree    watch.Tree
	beginShell   job.ShellAdmission
	stableParent *job.StableParent
}

// DefaultCloseGrace is the graceful-shutdown window closeRuntimeState gives a
// still-running job to finalize before abandoning it. Tests override it to keep
// teardown of jobs that never naturally terminate from costing real seconds.
var DefaultCloseGrace = 5 * time.Second

// OwnerBinding carries a session's effects, clock and initial routing for
// one prepublication attachment to a job manager. It is a value rather than
// stored state: bindOwner copies each field once into the manager.
// OwnerBinding carries a session's leaf-lock effects, clock and initial routing
// for one prepublication attachment to a Manager. It is a value rather than
// stored state: BindOwner copies each field once into the manager.
// INVARIANT: None of these hooks may acquire Session.responseSideEffectsMu or
// re-enter Session synchronously; they record durable intent, enqueue, emit, or
// wake only (docs/internals/architecture.md, "Ownership and mailboxes").
type OwnerBinding struct {
	Enqueue           func(delivery.JobNotification)
	Forward           func(jobstore.Event) error
	ParentDelegateID  string
	Consume           func(string)
	HoldWake          func() func()
	NotifySystem      func(receiverSessionID, message string) bool
	WatchAttention    func(receiverSessionID, attentionID, content string) bool
	Wake              func()
	Emit              func(events.EventKind, events.EventData, *provenance.Causal)
	CurrentProvenance func() *provenance.Causal
	Clock             clock.Clock
	WatchTree         watch.Tree
	AdmitMutation     func(category string) (func(), error)
	EmitWatchActivity func(ctx context.Context, receiver string) bool
}

func (jm *Manager) BindOwner(binding OwnerBinding) {
	jm.enqueue = binding.Enqueue
	jm.forward = binding.Forward
	jm.parentDelegateID = binding.ParentDelegateID
	jm.consume = binding.Consume
	jm.holdWake = binding.HoldWake
	jm.notifySystem = binding.NotifySystem
	jm.watchAttention = binding.WatchAttention
	jm.wake = binding.Wake
	jm.emit = binding.Emit
	jm.currentProvenance = binding.CurrentProvenance
	jm.clock = binding.Clock
	jm.now = binding.Clock.Now
	if binding.WatchTree != nil {
		jm.watchTree = binding.WatchTree
	}
	jm.admitMutation = binding.AdmitMutation
	jm.emitWatchActivity = binding.EmitWatchActivity
}

// WatchCount returns the number of currently registered live watches.
func (jm *Manager) WatchCount() int {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	return jm.watches.Len()
}

// SessionID returns the owning session ID.
func (jm *Manager) SessionID() string { return jm.sessionID }

// Dir returns the manager's job directory.
func (jm *Manager) Dir() string { return jm.dir }

// Store returns the manager's durable job store.
func (jm *Manager) Store() *jobstore.Store { return jm.store }

// Clock returns the manager's lifecycle clock.
func (jm *Manager) Clock() clock.Clock { return jm.clock }

// Now returns the manager's current wall/injected time.
func (jm *Manager) Now() time.Time { return jm.now() }

// SetCloseGrace overrides the graceful-shutdown wait window (intended for tests).
func (jm *Manager) SetCloseGrace(d time.Duration) { jm.closeGrace = d }

// SetReminderClock overrides the silence-reminder clock (intended for tests).
func (jm *Manager) SetReminderClock(c clock.Clock) { jm.reminderClock = c }

// ParentJobID returns the bound parent job ID under mu.
func (jm *Manager) ParentJobID() string {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	return jm.parentJobID
}

// ParentDelegateID returns the bound parent delegate ID under mu.
func (jm *Manager) ParentDelegateID() string {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	return jm.parentDelegateID
}

func (jm *Manager) BindDelegateParent(tree watch.Tree, delegateID string, begin job.ShellAdmission, forward func(jobstore.Event) error, parent *job.StableParent) {
	jm.mu.Lock()
	jm.parentJobID = ""
	jm.parentDelegateID = delegateID
	jm.forward = forward
	jm.watchTree = tree
	jm.beginShell = begin
	jm.stableParent = parent
	jm.mu.Unlock()
}

func (jm *Manager) currentJobParent() (jobID, delegateID string, begin job.ShellAdmission) {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	return jm.parentJobID, jm.parentDelegateID, jm.beginShell
}

func (jm *Manager) appendJobEvents(events []jobstore.Event) error {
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
func (jm *Manager) currentCausalProvenance() *provenance.Causal {
	if jm == nil || jm.currentProvenance == nil {
		return nil
	}
	return provenance.Clone(jm.currentProvenance())
}

// hasSupervisedRunningJobs reports whether a live job is guaranteed to deliver
// the session another wake. An owned background shell can hold the goal
// until either reminder budget runs out, or while transitioning to terminal.
// Detached processes stay out of jm.runs, and kept-sync foreground shells
// owe no owner completion.
//
// A progress watch can sustain the hold independently, but it coalesces ticks
// with no new output (watch.Clock.DecideTick). A watch that already delivered
// over a quiet target needs fresh output or a transition to qualify again.
//
// Scope caveat: the watch scan does not filter by the watch's receiver. A watch
// configured on behalf of a descendant (configureDescendantReceiverWatch)
// routes its ticks to that descendant's session, not to this one, so counting
// it would hold the goal on ticks that wake someone else. That shape is not
// reachable today — descendant-receiver watches live in the descendant's job
// manager, not this one — but a future change that mirrors them here must add
// a receiver filter or this predicate overcounts.
func (jm *Manager) HasSupervisedRunningJobs() bool {
	if jm == nil {
		return false
	}
	jm.mu.Lock()
	defer jm.mu.Unlock()
	for _, run := range jm.runs.All() {
		if jm.reminderRunLocked(run).GuaranteesWake() {
			return true
		}
	}
	for cfg := range jm.watches.Values() {
		run := jm.runs.Get(cfg.target)
		if cfg.progressIntervalMS > 0 && run != nil && watchGuaranteesFutureWakeLocked(cfg, run) {
			return true
		}
	}
	return false
}

type BackgroundShellInfo struct {
	ID      string
	Command string
}

// runningBackgroundShells returns live owned background shells sorted by JobID.
func (jm *Manager) RunningBackgroundShells() []BackgroundShellInfo {
	if jm == nil {
		return nil
	}
	jm.mu.Lock()
	defer jm.mu.Unlock()
	var out []BackgroundShellInfo
	for id, run := range jm.runs.All() {
		if job.OwnedShell(run.Rec, jm.sessionID) && run.Rec.Background && run.Terminal == nil {
			out = append(out, BackgroundShellInfo{ID: id, Command: run.Rec.Command})
		}
	}
	slices.SortFunc(out, func(a, b BackgroundShellInfo) int { return cmp.Compare(a.ID, b.ID) })
	return out
}

// watchGuaranteesFutureWakeLocked reports whether one progress watch over a
// running target is certain to deliver another model-bearing tick, i.e. whether
// holding a goal on it is waiting on a wake rather than on the passage of time.
// It uses the same output gates as watch.Clock.DecideTick.
//
// A target in transition answers first: its next tick is never coalesced. Then
// the two shapes that make the next tick certain to carry something — an
// undelivered first tick, and output that outruns the last delivered baseline.
// The second is certain because the store's length only ever grows and only a
// delivered tick moves the baseline, so the next tick compares a larger length
// against the same baseline. The caller must hold jm.mu.
func watchGuaranteesFutureWakeLocked(cfg *watchConfig, run *job.Run) bool {
	return !cfg.clock.NeedsOutput(run.IsTransitioningLocked()) ||
		cfg.clock.HasNewOutput(runOutputBytesLocked(run))
}

// stampLastActivityLocked records now() as the running job's most recent
// parent-observable activity. Callers must hold jm.mu. A stamp replaces the
// LastActivity pointer wholesale, so a record clone that shares the pointer is
// never mutated in place. No-op when the job is not running.
func (jm *Manager) stampLastActivityLocked(jobID string) {
	run := jm.runs.Get(jobID)
	if run == nil {
		return
	}
	now := jm.now()
	run.Rec.LastActivity = &now
	if run.Reminders.ResetOnOutput() {
		jm.reconcileLongRunningTimerLocked(now)
	}
}

// LiveWorkHandle pairs a live job's launch-time working directory with a
// human-readable handle identifying it, for the manage_worktree remove/sweep
// live-work guard (spec §5 remove step 4, §7 liveWorkUnder).
type LiveWorkHandle struct {
	Dir    string
	Handle string
}

// liveShellHandles returns the launch-time working directory of every
// background SHELL job still in jm.runs, paired with a handle describing it.
// The tree-wide disposal walk (liveShellsUnderTree) uses it: delegate job
// records are excluded because a retained delegate child is enumerated (and
// honestly labeled) through the subagent-tree scan instead. A shell job with no
// recorded working dir is omitted (the guard is best-effort, not a source of
// false refusals).
func (jm *Manager) LiveShellHandles() []LiveWorkHandle {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	var out []LiveWorkHandle
	for _, run := range jm.runs.All() {
		if run.Rec.Type == jobstore.JobShell && run.Rec.WorkingDir != "" {
			out = append(out, LiveWorkHandle{Dir: run.Rec.WorkingDir, Handle: run.Rec.JobID + " (shell, running)"})
		}
	}
	return out
}

type jobRuntimeHandle struct {
	jobID     string
	signal    func()
	done      <-chan struct{}
	closeDone func()
	output    *jobstore.OutputStore
	shell     *job.ShellReceipt
}

// JobsDir is the session work dir the job stores, delegate journal, and
// worktrees live under; it exists so the agent package's many call sites keep
// one short name for schema.SessionWorkDir.
func JobsDir(stateDir, sessionID string) string {
	return schema.SessionWorkDir(stateDir, sessionID)
}

type StoreOpener func(string) (*jobstore.Store, error)
type OutputStoreOpener func(string, int64) (*jobstore.OutputStore, error)

func (jm *Manager) NameLocks(tracer *locktrace.Tracer) {
	jm.mu.Name("jobManager.mu", tracer)
	jm.watchNotifyMu.Name("jobManager.watchNotifyMu", tracer)
}

func New(stateDir, sessionID string, enqueue func(delivery.JobNotification)) (*Manager, error) {
	return NewWithStoreOpen(stateDir, sessionID, enqueue, jobstore.Open, jobstore.CreateOutput)
}

func NewNoSync(stateDir, sessionID string, enqueue func(delivery.JobNotification)) (*Manager, error) {
	return NewWithStoreOpen(stateDir, sessionID, enqueue, jobstore.OpenNoSync, jobstore.CreateOutputNoSync)
}

func NewWithStoreOpen(stateDir, sessionID string, enqueue func(delivery.JobNotification), openStore StoreOpener, createOutput OutputStoreOpener) (*Manager, error) {
	return NewWithRestore(stateDir, sessionID, enqueue, openStore, createOutput,
		(*Manager).restoreWatchSendPending, (*Manager).clearUnrestoredActiveWatches)
}

func NewWithRestore(stateDir, sessionID string, enqueue func(delivery.JobNotification), openStore StoreOpener, createOutput OutputStoreOpener, restorePending, clearWatches func(*Manager) error) (*Manager, error) {
	dir := schema.SessionWorkDir(stateDir, sessionID)
	if err := fsatomic.MkdirAll(filepath.Join(dir, "jobs"), 0o755); err != nil {
		return nil, err
	}
	store, err := openStore(filepath.Join(dir, "jobs.jsonl"))
	if err != nil {
		return nil, err
	}
	jm := &Manager{
		dir:           dir,
		sessionID:     sessionID,
		transcriptRef: bucketref.RefFor("", sessionID),
		store:         store,
		appendEvent:   store.Append,
		appendEvents:  store.AppendBatch,
		createOutput:  createOutput,
		newJobID:      identifier.NewJobID,
		enqueue:       enqueue,
		now:           time.Now,
		clock:         clock.Real(),
		reminderClock: clock.Real(),
		closeGrace:    DefaultCloseGrace,
	}
	jm.appendAbandonSnapshots = jm.appendWatchSendTerminalSnapshots
	jm.appendTeardown = jm.appendWatchTeardownBatch
	jm.appendRegistry = jm.appendWatchRegistryEvents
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

func (jm *Manager) rehydrateHistoricalWatchesFromLog() error {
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
	if len(ended) > WatchHistoryCap {
		ended = ended[len(ended)-WatchHistoryCap:]
	}
	jm.mu.Lock()
	defer jm.mu.Unlock()
	for _, rec := range ended {
		target := rec.Target
		if target == watch.Caller || target == "caller" {
			target = "self"
		}
		source := rec.Source
		if source == "" {
			source = watch.PublicSource(source, target)
		}
		if source == watch.Caller || source == "caller" {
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
	if len(jm.watchHistory) > WatchHistoryCap {
		jm.watchHistory = jm.watchHistory[len(jm.watchHistory)-WatchHistoryCap:]
	}
	return nil
}

func (jm *Manager) Close() error {
	runtimeErr := jm.CloseRuntimeState(context.Background())
	storeErr := jm.CloseStoreOnly()
	return errors.Join(runtimeErr, storeErr)
}

// closeRuntimeState tears down the manager's process-local runtime. ctx is the
// shared close-cascade context (see ensureCloseBudget): its Done bounds the
// running-job wait so serial child teardown cannot renew a fresh closeGrace
// window per child after the inherited deadline has expired. A nil ctx carries
// no deadline, preserving the previous behavior for callers with no cascade to
// inherit from.
func (jm *Manager) CloseRuntimeState(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	jm.watchNotifyMu.Lock()
	jm.mu.Lock()
	jm.closing = true
	jm.stopLongRunningReminderLocked()
	targets := make([]watchConfigTerminalSnapshot, 0, jm.watches.Len())
	for key, cfg := range jm.watches.All() {
		targets = append(targets, watchConfigTerminalSnapshot{
			key:        key,
			cfg:        cfg,
			terminal:   watchSendTerminalSnapshotsLocked(cfg, jobstore.EventWatchSendDropped, "job manager closed", jm.now()),
			endReason:  "job_manager_closed",
			deliveries: cfg.accounting.Deliveries(),
		})
	}
	markWatchConfigSnapshotsRejectingLocked(targets)
	dropped := terminalSnapshots(targets)
	for cfg := range jm.watches.Detached() {
		dropped = append(dropped, watchSendTerminalSnapshotsLocked(cfg, jobstore.EventWatchSendDropped, "job manager closed", jm.now()))
	}
	running := make([]jobRuntimeHandle, 0, jm.runs.Len())
	for id, run := range jm.runs.All() {
		running = append(running, jobRuntimeHandle{
			jobID:  id,
			signal: run.Signal,
			done:   run.Done(),
			output: run.Output,
		})
	}
	for done := range jm.runs.Finishing() {
		// The wait below may be handed a spent budget, and must not blame it
		// on a job that is already done.
		if !supervision.ChannelClosed(done) {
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
	watchCleanupErr := errors.Join(err, jm.RecordOwedTimerEnds())
	jm.mu.Lock()
	for _, handle := range running {
		if run := jm.runs.Get(handle.jobID); run != nil && run.StopStatus == "" {
			run.StopStatus = jobstore.StatusCancelled
			run.StopReason = "stopped_by_parent"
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
			jm.AbandonRunningJobs()
			break waitLoop
		case <-deadline.C():
			waitErr = errors.New("job manager close timed out waiting for running jobs")
			jm.AbandonRunningJobs()
			break waitLoop
		}
	}

	return errors.Join(watchCleanupErr, waitErr)
}

func (jm *Manager) CloseStoreOnly() error {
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
func (jm *Manager) ReleaseQuiescentRuntime() error {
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

	return jm.CloseStoreOnly()
}

// hasRuntimeObligationsLocked is the single definition of the work
// releaseQuiescentRuntime refuses to abandon: a running job or a pending
// terminal flush. releaseQuiescentRuntime consults it under watchNotifyMu plus
// jm.mu, hasRuntimeObligations under jm.mu alone, and the idle-release
// pre-gate through the latter — so a new obligation kind reaches every
// refusal at once and the pre-gate can never stop being a superset that lets
// a mid-release refusal strand an already-spent teardown pass.
func (jm *Manager) hasRuntimeObligationsLocked() bool {
	return jm.runs.Len() != 0 || jm.watches.LenDetached() != 0
}

// hasRuntimeObligations reports whether the manager still holds work that
// releaseQuiescentRuntime refuses to abandon. Callers gate a non-terminal
// runtime release on this so the refusal cannot fire mid-release, after the
// single teardown pass was spent.
func (jm *Manager) HasRuntimeObligations() bool {
	if jm == nil {
		return false
	}
	jm.mu.Lock()
	defer jm.mu.Unlock()
	return jm.hasRuntimeObligationsLocked()
}

func (jm *Manager) AbandonRunningJobs() {
	jm.mu.Lock()
	running := make([]jobRuntimeHandle, 0, jm.runs.Len())
	var targets []watchConfigTerminalSnapshot
	for id, run := range jm.runs.All() {
		running = append(running, jobRuntimeHandle{
			jobID:     id,
			done:      run.Done(),
			closeDone: run.CloseDoneAbandoned,
			output:    run.Output,
			shell:     run.DelegateShell,
		})
		jm.runs.Remove(id)
		targets = append(targets, jm.pruneWatchedTargetWatchesLocked(id, "watched target pruned", jm.now())...)
	}
	jm.mu.Unlock()
	dropped := terminalSnapshots(targets)
	applied, err := jm.appendAbandonSnapshots(dropped)
	if err != nil {
		jm.removeWatchSendTerminalSnapshots(applied)
		jm.rollbackWatchConfigSnapshotsRejecting(targets)
		jm.enqueueWatchNotifications([]delivery.JobNotification{
			delivery.WatchNotification("", "watch send prune cleanup failed: "+delivery.LimitWatchText(err.Error(), WatchReadErrorMaxChars)),
		})
	} else {
		jm.detachWatchConfigSnapshots(targets)
		jm.removeWatchSendTerminalSnapshots(applied)
	}
	for _, run := range running {
		if run.output != nil {
			_ = run.output.Close()
		}
		if run.shell != nil {
			run.shell.Finish()
		}
		if run.closeDone != nil {
			run.closeDone()
		}
	}
}

func (jm *Manager) beginRetirementMutation(category string) (func(), error) {
	if jm.admitMutation != nil {
		return jm.admitMutation(category)
	}
	return func() {}, nil
}

var forwardEventAfterAppend func(*Manager)

// loadStoredJob reads one persisted job record without overlaying a newer live
// snapshot. Callers resolving an owner use this stored evidence; findJobRecord
// is the current-record read.
func (jm *Manager) LoadStoredJob(jobID string) (*jobstore.JobRecord, error) {
	if jm == nil || jm.store == nil {
		return nil, errNoJobStore
	}
	return jm.store.LoadJob(jobID)
}

// ownsSession reports whether sessionID is this manager's own session.
func (jm *Manager) OwnsSession(sessionID string) bool {
	return jm != nil && sessionID == jm.sessionID
}

// activeChildJobs returns this manager's persisted non-terminal child jobs for
// parentJobID.
func (jm *Manager) ActiveChildJobs(parentJobID string) (map[string]*jobstore.JobRecord, error) {
	if jm == nil || jm.store == nil {
		return nil, errNoJobStore
	}
	return jm.store.LoadJobsWhere(func(rec *jobstore.JobRecord) bool {
		return rec.ParentJobID == parentJobID && !rec.Status.IsTerminal()
	})
}

func (jm *Manager) forwardLocked(e jobstore.Event) error {
	if jm.forward == nil || (jm.parentJobID == "" && jm.parentDelegateID == "") {
		return nil
	}
	return jm.forward(e)
}

func (jm *Manager) ForwardSnapshot(e jobstore.Event) error {
	jm.mu.Lock()
	forward := jm.forward
	parentJobID := jm.parentJobID
	parentDelegateID := jm.parentDelegateID
	jm.mu.Unlock()
	if forward == nil || (parentJobID == "" && parentDelegateID == "") {
		return nil
	}
	return forward(e)
}

func (jm *Manager) RecoverForwardedTerminalEvents() error {
	jm.mu.Lock()
	forward := jm.forward
	parentJobID := jm.parentJobID
	parentDelegateID := jm.parentDelegateID
	jm.mu.Unlock()
	if forward == nil || (parentJobID == "" && parentDelegateID == "") {
		return nil
	}

	child := job.ChildJournal{
		Store: jm.store, OwnerSessionID: jm.sessionID,
		ParentJobID: parentJobID, ParentDelegateID: parentDelegateID,
	}
	replay, err := child.TerminalEvents(jm.now)
	if err != nil {
		return err
	}
	for event := range replay {
		if err := forward(event); err != nil {
			return err
		}
	}
	return nil
}

func (jm *Manager) RecoverForwardedPendingNotifications() error {
	jm.mu.Lock()
	forward := jm.forward
	parentJobID := jm.parentJobID
	parentDelegateID := jm.parentDelegateID
	jm.mu.Unlock()
	if forward == nil || (parentJobID == "" && parentDelegateID == "") {
		return nil
	}

	child := job.ChildJournal{
		Store: jm.store, OwnerSessionID: jm.sessionID,
		ParentJobID: parentJobID, ParentDelegateID: parentDelegateID,
	}
	recs, err := child.PendingNotifications()
	if err != nil {
		return err
	}
	for _, rec := range recs {
		if err := forward(jobstore.Event{
			Kind:        jobstore.EventJobNotificationPending,
			TS:          job.RecoveredEventTime(rec, jm.now),
			JobID:       rec.JobID,
			TerminalGen: rec.TerminalGen,
			Provenance:  provenance.Clone(delivery.RecordNotificationProvenance(rec)),
		}); err != nil {
			return err
		}
	}
	return nil
}

func (jm *Manager) ForwardEvent(e jobstore.Event) error {
	e.VisibleToSession = jm.sessionID
	// The copy lands in an ancestor's journal, which a crash reap or a sibling
	// branch's repair scans; the live group identity stays in the owner's own
	// journal, where only the owner's loss may reap it (#4843 review).
	e.ProcessGroupID, e.ProcessStartTime = 0, nil
	if held, err := job.AlreadyForwarded(jm.store, e); err != nil {
		return err
	} else if held {
		return nil
	}
	if err := jm.store.Append(e); err != nil {
		return err
	}
	if forwardEventAfterAppend != nil {
		forwardEventAfterAppend(jm)
	}
	if e.Kind != jobstore.EventJobNotificationPending || jm.enqueue == nil {
		return nil
	}
	rec, err := jm.store.LoadJob(e.JobID)
	if err != nil {
		return err
	}
	if rec == nil || !jobstore.ShouldDeliver(rec) {
		return nil
	}
	// Owner-scoped notifications (spec §3/§10 drive-down): a forwarded event only
	// ever arrives from a CHILD, so the record is owned by a descendant, never by
	// this session. Appending it above preserves visibility (the parent can still
	// job_list down the tree) and the drive signal, but pushing it onto this
	// session's rail would interrupt the parent about a job it did not create. The
	// owner (the subagent) renders it on its own rail and is driven; this session
	// is notified only about its own jobs (incl. its direct delegates, which
	// finalize through the parent's own jm.enqueue, not forwardEvent). This is the
	// live counterpart of the restore-path filter in armPendingTerminalNotifications.
	if rec.OwnerSessionID != "" && rec.OwnerSessionID != jm.sessionID {
		return nil
	}
	jm.enqueue(delivery.FromRecord(rec))
	return nil
}

func (jm *Manager) noteWatchActivity(receiver string) {
	if receiver == "" {
		receiver = jm.sessionID
	}
	jm.watchActivityMu.Lock()
	if jm.watchActivityReceivers == nil {
		jm.watchActivityReceivers = make(map[string]struct{})
	}
	jm.watchActivityReceivers[receiver] = struct{}{}
	jm.watchActivityMu.Unlock()
}

func (jm *Manager) PublishWatchActivity() {
	jm.publishWatchActivityContext(delivery.NoBound{})
}

// publishWatchActivityContext flushes the receivers whose watch activity moved,
// on the bound of the caller that caused the move. delivery.NoBound is the
// ordinary path and keeps today's behavior exactly: the session's published
// close budget when there is one, and no caller deadline otherwise.
//
// It exists because the flush is SYNCHRONOUS with the send that triggered it.
// A close drain publishing a lost-result warning can take the last slot in a
// full authoritative stream; the flush that follows then runs on the drain's
// goroutine, and on the ordinary path it waits out the whole close cascade --
// spending the budget the worktree removals need, after the warning itself was
// already correctly bounded. Undelivered invalidations are simply not published;
// the receiver's next ordinary event publishes them, exactly as before.
func (jm *Manager) publishWatchActivityContext(ctx context.Context) {
	if jm == nil || jm.emitWatchActivity == nil {
		return
	}
	for receiver := range jm.takeWatchActivity() {
		if !jm.emitWatchActivity(ctx, receiver) {
			// The bounded send expired with the receiver's invalidation still
			// in it. Dropping it here is permanent: the set was cleared before
			// the sends, so the next ordinary flush would see nothing pending
			// and an open Watches view would stay stale until a manual
			// refresh. Requeue instead; noteWatchActivity merges with any
			// change recorded while this flush was running.
			jm.noteWatchActivity(receiver)
		}
	}
}

// takeWatchActivity claims the receivers whose watch activity awaits a flush.
func (jm *Manager) takeWatchActivity() map[string]struct{} {
	jm.watchActivityMu.Lock()
	defer jm.watchActivityMu.Unlock()
	receivers := jm.watchActivityReceivers
	jm.watchActivityReceivers = nil
	return receivers
}

func (jm *Manager) noteAcceptedWatchEvents(batch []jobstore.Event) {
	for _, event := range batch {
		if event.Kind == jobstore.EventWatchRegistered && event.Watch != nil {
			receiver := ""
			if config := event.Watch.Config; config != nil {
				receiver = config.ReceiverSessionID
			}
			jm.noteWatchActivity(receiver)
		}
	}
}

// outstandingDrainJobCount reports how many managed jobs still owe this session
// a completion notification turn. A managed job counts while it is either still
// in the run registry (not yet finalized) or recorded terminal with an owner
// notification that is pending but not yet delivered. A finalizing job has
// handed its completion to the owner once its record reads NotifyDelivered or
// NotifyConsumed, or, for a stable delegate owner, once its exact completion
// attention is committed or resolved in the delegate store or already presented
// in the owner's active turn. Any of those states means the wake published or
// the receiver already presented it, so the job only waits for
// its running-map delete and no longer counts.
//
// Both halves are needed to be race-free against the finalization sequence
// (jobs.go armFinalizedJob): the running-map membership covers the window from
// EventJobFinished until the durable EventJobNotificationPending is written; the
// NotifyPending record covers the later window after the job is deleted from the
// run registry but before its in-memory notification is enqueued. A suppressed
// (watch-origin) notification never reaches NotifyPending, so it correctly stops
// counting once the job leaves the run registry — the drain must not wait on a
// notification that will never arrive.
//
// The durable snapshot and the running-map read are taken under the SAME jm.mu
// hold. armFinalizedJob deletes from the run registry under jm.mu and appends
// EventJobNotificationPending before that delete, so while this holds jm.mu a
// finalizing managed job is either still in the run registry (delete blocked) or its
// NotifyPending record is already durable (delete done, its earlier append
// visible to Load). Loading the store outside the lock would reopen the
// stale-snapshot window. Store never acquires jm.mu, so jm.mu -> store.mu is a
// consistent order with no inverse. The committed-attention probe needs the
// delegate controller's lock, which never nests inside jm.mu: candidates are
// snapshotted under jm.mu and probed only after it is released. The probe state
// is monotonic (uncommitted -> committed -> resolved), so answering it late can
// only stop counting a job whose completion has already published. A store read
// error is returned, never folded into a zero count: an unreadable store is not
// quiescence.
func (jm *Manager) OutstandingDrainJobCount() (int, error) {
	ids, err := jm.OutstandingDrainJobIDs()
	return len(ids), err
}

// outstandingDrainJobIDs lists the job ids outstandingDrainJobCount counts: this
// session's own managed jobs still in the run registry, plus its own managed jobs
// recorded terminal with a NotifyPending owner notification. The stall watchdog
// uses the ids to name the stuck managed job(s) in its warning; the count is just
// len() of this list, so the two can never disagree.
func (jm *Manager) OutstandingDrainJobIDs() ([]string, error) {
	ids, _, err := jm.OutstandingDrainJobIDsByBackground()
	return ids, err
}

// outstandingDrainJobIDsByBackground returns outstandingDrainJobIDs together
// with the subset of them that are LIVE background shells, read from one
// running-map snapshot so the two lists can never disagree.
func (jm *Manager) OutstandingDrainJobIDsByBackground() (all, background []string, err error) {
	jm.mu.Lock()
	parent := jm.stableParent
	var parentDelegateID string
	if parent != nil {
		parentDelegateID = jm.parentDelegateID
	}
	drain, err := job.LoadDrain(jm.store, jm.sessionID, parentDelegateID, func(id string) bool {
		return jm.runs.Get(id) != nil
	})
	if err != nil {
		jm.mu.Unlock()
		return nil, nil, err
	}
	for id, run := range jm.runs.All() {
		var terminalGen *string
		if run.Terminal != nil {
			terminalGen = &run.Terminal.Generation
		}
		drain.AddRunning(id, run.Rec, run.StopStatus, terminalGen)
	}
	ids, background, finalizing := drain.Outstanding()
	jm.mu.Unlock()
	// Probe the delegate store only after releasing jm.mu: the controller lock
	// must never nest inside the job manager's, and a committed attention row
	// already means the wake published (the arm commits before it notifies). A
	// drain recheck can also present an uncommitted row queued by
	// appendDelegateNotificationDurably before the arm commits, so active-turn
	// coverage of that attention ID already hands the completion off too.
	return parent.Uncovered(parentDelegateID, ids, finalizing), background, nil
}

// hasRunningDrainJob reports whether any managed job is still in the running
// map — a managed job that has not finalized is LIVE work (a long build, a slow
// tool), never a stall. The drain stall watchdog treats a running managed job
// anywhere in the subtree as a reason to keep waiting.
func (jm *Manager) HasRunningDrainJob() bool {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	for _, run := range jm.runs.All() {
		if job.OwnedShell(run.Rec, jm.sessionID) {
			return true
		}
	}
	return false
}

// runningOwnedShellJobs reports how many of this session's own managed shell
// jobs are still in the run registry, and when the oldest of them started. It is
// the same set hasRunningDrainJob tests, counted instead of tested, so a row
// that says a delegate waits names exactly the jobs holding it open.
//
// One jm.mu hold covers both answers: a finalizing job leaves the map under the
// same lock, so a caller can never pair a count taken before that delete with a
// start taken after it. An unstated start is skipped rather than reported as
// the zero time — a job with no start cannot claim to be the oldest wait.
func (jm *Manager) RunningOwnedShellJobs() (int, time.Time) {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	count := 0
	var oldest time.Time
	for _, run := range jm.runs.All() {
		if !job.OwnedShell(run.Rec, jm.sessionID) {
			continue
		}
		count++
		started := run.Rec.StartedAt
		if started.IsZero() {
			continue
		}
		if oldest.IsZero() || started.Before(oldest) {
			oldest = started
		}
	}
	return count, oldest
}

func (jm *Manager) WatchHistoryIDs() map[string]struct{} {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	seen := make(map[string]struct{}, len(jm.watchHistory))
	for _, entry := range jm.watchHistory {
		seen[entry.id] = struct{}{}
	}
	return seen
}

func (jm *Manager) HasNewWatchEndOnTargets(targets []string, seen map[string]struct{}) bool {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	targetSet := make(map[string]struct{}, len(targets))
	for _, target := range targets {
		targetSet[target] = struct{}{}
	}
	newEnd := false
	for _, entry := range jm.watchHistory {
		if _, known := seen[entry.id]; known {
			continue
		}
		seen[entry.id] = struct{}{}
		if _, matches := targetSet[entry.target]; matches {
			newEnd = true
		}
	}
	return newEnd
}

// describeUndisposedJobs renders the killed-jobs report: id, command text,
// runtime, and quiet time per job, off the live record. A bare job id is not
// diagnosable after the process has exited; the command is what tells an
// operator what actually died.
func (jm *Manager) DescribeUndisposedJobs(ids []string) string {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	now := jm.clock.Now()
	parts := make([]string, 0, len(ids))
	for _, id := range ids {
		run := jm.runs.Get(id)
		if run == nil || run.Rec == nil {
			parts = append(parts, id)
			continue
		}
		quiet := now.Sub(run.Rec.StartedAt)
		if run.Rec.LastActivity != nil {
			quiet = now.Sub(*run.Rec.LastActivity)
		}
		parts = append(parts, fmt.Sprintf("%s (%q, ran %s, quiet %s)",
			id, run.Rec.Command, now.Sub(run.Rec.StartedAt).Round(time.Second), quiet.Round(time.Second)))
	}
	return strings.Join(parts, ", ")
}

// armFinalizedJob owns the notification until it removes the run under jm.mu.
// Exclude those runs during the durable load under the same lock: testing live
// membership later could re-enqueue a pending already delivered by the arm.
func (jm *Manager) EnqueueStrandedShellNotifications() error {
	jm.mu.Lock()
	recs, err := jm.store.LoadJobsWhere(func(rec *jobstore.JobRecord) bool {
		if rec.TerminalGen == "" || !job.PendingShell(rec, jm.sessionID) {
			return false
		}
		return jm.runs.Get(rec.JobID) == nil
	})
	if err != nil {
		jm.mu.Unlock()
		return err
	}
	hook := jm.testOnlyAfterRematerializeDurableLoad
	jm.mu.Unlock()
	if hook != nil {
		hook()
	}
	for _, rec := range recs {
		if jm.enqueue != nil {
			jm.enqueue(delivery.FromRecord(rec))
		}
	}
	return nil
}

// loadNotificationJobRecords reads the durable job records named by the
// drained completion notifications. Delivery policy remains with the caller.
func (jm *Manager) LoadNotificationJobRecords(notifs []delivery.JobNotification) (map[string]*jobstore.JobRecord, error) {
	named := make(map[string]bool, len(notifs))
	for _, n := range notifs {
		named[n.JobID] = true
	}
	return jm.store.LoadJobsWhere(func(rec *jobstore.JobRecord) bool { return named[rec.JobID] })
}

// timerWatchIsLive reports whether the timer with this id is still installed.
// A timer's key is reconstructible from its id because its slot is the id, so
// this is one map lookup under jm.mu, taken with pendingJobNotifsMu released.
// With a nil manager it fails OPEN: this answer only ever decides a drop, and
// delivering a tick whose timer cannot be checked beats losing it.
func (jm *Manager) TimerWatchIsLive(watchID string) bool {
	if jm == nil {
		return true
	}
	keySelf := watchKey{VisibleSessionID: jm.sessionID, Target: "self", Slot: watchID}
	keyCaller := watchKey{VisibleSessionID: jm.sessionID, Target: watch.Caller, Slot: watchID}
	jm.mu.Lock()
	defer jm.mu.Unlock()
	return jm.watches.Get(keySelf) != nil || jm.watches.Get(keyCaller) != nil
}

// markJobNotificationDelivered journals a terminal notification's delivery and
// forwards the settle up so the parent's forwarded copy of a child-owned job
// settles too: the child forwards only the Pending up, so without this the
// parent's copy stays NotifyPending after the child self-delivers and
// is later falsely escalated as "child unreachable:". The forward is best-effort
// and no-op for root sessions and non-forwarded terminals (forwardSnapshot
// guards on the configured parent resource); the parent intake (forwardEvent)
// settles the copy without enqueueing, so no spurious render. The local mark and
// forward take independent timestamps; a failed mark returns before forwarding,
// and a failed forward does not undo the mark.
func (jm *Manager) MarkJobNotificationDelivered(jobID, terminalGen string) (markErr, forwardErr error) {
	if err := jm.AppendJobNotificationDelivered(jobID, terminalGen); err != nil {
		return err, nil
	}
	return nil, jm.ForwardSnapshot(jobstore.Event{
		Kind:        jobstore.EventJobNotificationDelivered,
		TS:          jm.now(),
		JobID:       jobID,
		TerminalGen: terminalGen,
	})
}

// appendJobNotificationDelivered journals one delivered record for a terminal
// notification without forwarding it.
func (jm *Manager) AppendJobNotificationDelivered(jobID, terminalGen string) error {
	return jm.appendEvent(jobstore.Event{
		Kind:        jobstore.EventJobNotificationDelivered,
		TS:          jm.now(),
		JobID:       jobID,
		TerminalGen: terminalGen,
	})
}

type WatchSendDrainResult struct {
	ObserverHandoff bool
}

// owesDescendantNotification reports whether rec is a descendant's finished job
// whose notification this session can see and nobody has delivered.
func (jm *Manager) OwesDescendantNotification(rec *jobstore.JobRecord) bool {
	return rec.OwnerSessionID != "" &&
		rec.OwnerSessionID != jm.sessionID &&
		rec.VisibleToSession == jm.sessionID &&
		rec.TerminalGen != "" &&
		rec.NotifyState == jobstore.NotifyPending
}

// loadDescendantPendingJobRecords reads the durable finished jobs whose pending
// notification this session shows on behalf of a descendant. The caller decides
// which child sessions are live, resumable, or driven.
func (jm *Manager) LoadDescendantPendingJobRecords() (map[string]*jobstore.JobRecord, error) {
	return jm.store.LoadJobsWhere(jm.OwesDescendantNotification)
}

// loadDrivenChildForwardedPendingJobRecords reads the parent's forwarded pending
// job copies owned by the child just handed a drive turn.
func (jm *Manager) LoadDrivenChildForwardedPendingJobRecords(childSessionID string) (map[string]*jobstore.JobRecord, error) {
	return jm.store.LoadJobsWhere(func(rec *jobstore.JobRecord) bool {
		return rec.OwnerSessionID == childSessionID && jm.OwesDescendantNotification(rec)
	})
}

// loadPendingWatchSends reads the durable pending watch sends the parent store
// holds, including forwarded child sends the runtime does not track.
func (jm *Manager) LoadPendingWatchSends() (jobstore.WatchSendRecord, error) {
	return jm.store.LoadWatchSends()
}

// dropUnreachableChildWatchSend journals a forwarded child watch send as
// dropped with its diagnostic reason and clears its runtime pending copy. It
// does not enqueue a diagnostic of its own: the caller owns the parent's
// fallback notice.
func (jm *Manager) DropUnreachableChildWatchSend(state jobstore.WatchSendState, diagnosticReason string) error {
	dropped := state
	dropped.DiagnosticReason = diagnosticReason
	if err := jm.AppendWatchSendEvents([]jobstore.Event{{
		Kind:      jobstore.EventWatchSendDropped,
		TS:        jm.now(),
		WatchSend: &dropped,
	}}); err != nil {
		return err
	}
	jm.RemoveRuntimePendingWatchSend(dropped)
	return nil
}

// enqueueOwnCallerWatchSendTokens enqueues this manager's pending caller-targeted
// watch-send tokens onto its owner's OWN rail. A drive turn launched on the
// hasPendingWatchSends signal (drive signal b) may have no token queued yet; this
// puts the caller frames on the rail so they render in the same drive turn. It is
// caller-only — it does not deliver delegate-targeted observer frames, which the loop
// boundary handles — so it never duplicates a sidecar delivery.
func (jm *Manager) EnqueueOwnCallerWatchSendTokens() {
	if jm == nil || jm.enqueue == nil {
		return
	}
	for _, pending := range jm.PendingWatchSendDeliveries() {
		if pending.State.Key.ResolvedSendTo != watch.Caller {
			continue
		}
		jm.enqueue(delivery.WatchSendTokenNotification("", pending.State))
	}
}

func (jm *Manager) RetryRestoredPendingWatchSends() error {
	if jm == nil {
		return nil
	}
	deliveries := jm.PendingWatchSendDeliveries()
	for _, pending := range deliveries {
		if pending.State.Key.ResolvedSendTo == watch.Caller {
			if jm.enqueue != nil {
				jm.enqueue(delivery.WatchSendTokenNotification("", pending.State))
			}
			continue
		}
		if pending.State.StableReceiver {
			jm.Kick()
			continue
		}
		if err := jm.dropWatchSend(pending.State, pending.cfg, "retired loose watch receiver"); err != nil {
			return err
		}
	}
	return nil
}

// rematerializeDurablePendings can hold jm.mu across a store load, so a
// non-blocking read must try the lock. The journal directory is immutable;
// retirement can check it independently after the live observation returns.
func (jm *Manager) RetirementObservation(nonBlocking bool) retirement.JobObservation {
	if nonBlocking {
		if !jm.mu.TryLock() {
			return retirement.JobObservation{Dir: jm.dir, Busy: true}
		}
	} else {
		jm.mu.Lock()
	}
	defer jm.mu.Unlock()
	return retirement.JobObservation{
		Dir:          jm.dir,
		Running:      jm.runs.Len() != 0,
		WatchPending: jm.watchRetirementPendingLocked(),
	}
}

// watchRetirementPendingLocked reports whether this manager holds watch work
// retirement must refuse over. Caller holds jm.mu.
func (jm *Manager) watchRetirementPendingLocked() bool {
	watchPending := jm.watches.Len() != 0
	for cfg := range jm.watches.Detached() {
		watchPending = watchPending || len(cfg.pending) != 0
	}
	// Claimed stable deliveries (receipts awaiting commit) and retained
	// settlement retries are process-only owner state; the session pending-work
	// inventory already treats them as outstanding, so evidence must too.
	return watchPending || jm.watchSends.HasReceipts() || jm.watchSends.HasPendingRetries()
}

// checkRetirementReady validates this job manager's primary jobs.jsonl through
// the store's own serialization boundary, rereading from the file rather than a
// cached fold. A manager without an open store has no durable obligation.
func (jm *Manager) CheckRetirementReady() error {
	if jm == nil {
		return nil
	}
	jm.mu.Lock()
	store := jm.store
	jm.mu.Unlock()
	if store == nil {
		return nil
	}
	return store.CheckRetirementReady()
}

// consumeTerminalJobNotification settles the terminal notification after its
// job_status result is durable in the session transcript. At that point the
// caller has learned the job ended, so waking it later to say the same thing is
// an interruption that carries no news.
//
// It is recorded durably as its own state (consumed, not delivered) so the
// told-the-caller invariant stays true without claiming a notification turn
// that never happened — evener-doctor can still tell the two apart.
//
// Only the OWNER's own reads consume. A parent's forwarded copy of a
// child-owned pending is a drive signal, not the parent's news to hear:
// settling it there would silence the child's own undelivered notification.
//
// The mark append and the parent forward report distinct errors: a failed mark
// leaves the record pending and skips wake removal and forwarding; a failed
// forward leaves the local consumption in place.
func (jm *Manager) ConsumeTerminalJobNotification(readerID string, rec *jobstore.JobRecord) (markErr, forwardErr error) {
	if jm == nil || rec == nil || rec.TerminalGen == "" {
		return nil, nil
	}
	// not_armed is a terminal job whose notification was never armed: a kept
	// foreground shell, or one a crash stopped before arming. The caller has
	// learned it ended either way, so it settles just as a pending one does.
	if !rec.Status.IsTerminal() || (rec.NotifyState != jobstore.NotifyPending && rec.NotifyState != jobstore.NotifyNotArmed) {
		return nil, nil
	}
	ownerSessionID := rec.OwnerSessionID
	if ownerSessionID == "" {
		ownerSessionID = jm.sessionID
	}
	if ownerSessionID != readerID {
		return nil, nil
	}
	consumed := jobstore.Event{
		Kind:        jobstore.EventJobNotificationConsumed,
		TS:          jm.now(),
		JobID:       rec.JobID,
		TerminalGen: rec.TerminalGen,
	}
	if err := jm.appendEvent(consumed); err != nil {
		return err, nil
	}
	rec.NotifyState = jobstore.NotifyConsumed
	if jm.consume != nil {
		jm.consume(rec.JobID)
	}
	// Settle the parent's forwarded COPY too, for the same reason a delivery
	// does: the copy is only a drive signal, and a signal nobody clears
	// re-drives forever.
	if err := jm.ForwardSnapshot(consumed); err != nil {
		return nil, err
	}
	return nil, nil
}

// watchesTargeting reports whether any armed watch config sends to id, any
// pending/terminal-flush watch-send frame resolves send_to id, or a
// stable-receiver watch's receiver identity names id, in this job manager.
// Read under jm.mu.
//
// A stable-receiver watch (the observer-sidecar class, #655,
// configureStableWatchOnSource) synthesizes send.To as the
// stableWatchReceiverTarget sentinel, never the delegate ID
// (applyStableReceiverWatchSend), so the plain send.To/ResolvedSendTo checks
// above never match id for that class of watch. watchConfigMatchesReceiver —
// the same receiver-keyed matching liveWatchSummariesForReceiver and the
// #655 job_stop live-watch inventory use — catches it by receiver identity
// instead: id plus receiverSessionID (id's own child session ID, resolved by
// the caller).
//
// This does NOT catch the structurally distinct descendant-receiver watch
// class configureDescendantReceiverWatch installs (job_watch source="job_…"
// against a descendant's concrete job): that class always stamps an empty
// ReceiverDelegateID (session.ID() only, never owningDelegateID), so
// watchConfigMatchesReceiver — which requires both fields — can never match
// it here. That gap is real but verified benign (#695 adversarial review,
// round 2): the watch lives in the OWNER descendant's own job manager, which
// Session.Close's subagent cascade also tears down (Manager.
// closeRuntimeState removes it from the watch registry, and routeWatchNotifications
// separately refuses on jm.closing) synchronously, within the same dispose
// call, before a disposed receiver could ever see a delivery — see
// TestDescendantReceiverWatchSurvivesJobManagerClose.
func (jm *Manager) WatchesTargeting(id, receiverSessionID string) bool {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	for cfg := range jm.watches.Values() {
		if cfg.send != nil && cfg.send.To == id {
			return true
		}
		for key := range cfg.pending {
			if key.ResolvedSendTo == id {
				return true
			}
		}
		if watchConfigMatchesReceiver(cfg, receiverSessionID, id) {
			return true
		}
	}
	for cfg := range jm.watches.Detached() {
		for key := range cfg.pending {
			if key.ResolvedSendTo == id {
				return true
			}
		}
		if watchConfigMatchesReceiver(cfg, receiverSessionID, id) {
			return true
		}
	}
	return false
}

// observeRunningJob reads the activity fields and output length together.
// A run before its durable start is not observable.
func (jm *Manager) ObserveRunningJob(jobID, ownerRef string) (appwire.JobActivityJob, bool) {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	run := jm.runs.Get(jobID)
	if run == nil || !run.DurableStarted {
		return appwire.JobActivityJob{}, false
	}
	row := jobview.ActivityJob(run.Rec, ownerRef)
	if run.Output != nil {
		row.OutputBytes = run.Output.Len()
		row.HasOutput = row.OutputBytes > 0 || row.HasOutput
	}
	return row, true
}

// liveActivityJobs reads the manager's own job list from its journal.
//
// The list is folded incrementally through this manager's jobstore.LiveFold, so
// serving a page costs the events appended since the previous read rather than
// the whole journal: a live session folds its complete history once and extends
// that fold by each later append, at any history length. It never calls
// jobstore.Store's Load, which allocates a private copy of every record per
// call — an O(history) cost on a path every activity request takes.
//
// The fold reads no further than the store's committed length, so an append
// still in flight, and one whose fsync then rolls it back, cannot enter the page
// or the positions that page counted. ctx is the request's: a canceled request
// stops waiting, and the scan itself stops once its last waiter is gone, so
// abandoning a cold read does not still pay for it.
func (jm *Manager) LiveActivityJobs(ctx context.Context, scan jobstore.Scan) (*jobstore.List, uint64, error) {
	if jm == nil || jm.store == nil {
		return nil, 0, nil
	}
	// The live records are sampled FIRST and the committed boundary
	// second. A job enters the map only once its start event committed, so
	// reading the map first puts every job it holds at or before a
	// boundary read afterwards — and the fold below covers it. Sampled the
	// other way, a job committing between the two calls is live but absent
	// from the fold, and the overlay drops the row instead of overlaying
	// one.
	live := jm.Listing().Live()
	committed, err := jm.store.CommittedJournal(ctx)
	if err != nil {
		return nil, 0, err
	}
	// The boundary read takes the context it is called with, not this
	// request's captured one: records calls it with this caller's ctx for
	// this caller's own retries, and run calls it with the shared scan's ctx
	// for prepublication validation, which outlives a caller that leaves
	// while another still waits.
	folded, err := jm.liveActivityFold.Records(ctx, committed.Path, committed, func(readCtx context.Context) (jobstore.CommittedJournalState, error) {
		return jm.store.CommittedJournal(readCtx)
	}, scan)
	if err != nil {
		return nil, 0, err
	}
	// A rebuild may have removed the start record of a job that is still
	// running. Live records for those jobs have no durable row to overlay, so
	// the list would drop them and the page would report a running job as
	// gone. Only a fold descended from a rebuild needs that second chance; an
	// ordinary append removes nothing, and a stray live row there would have
	// no place in the order. The which-are-stranded answer is memoized on the
	// fold per publication, so an unchanged refresh costs the live set rather
	// than the history.
	jobs := jm.liveActivityFold.OverlayLive(folded, live)
	// A rebuild of this fold is the one thing that renumbers the list a page
	// counts positions in: truncating the journal drops rows and shifts the
	// rest toward the front. Carrying the fold's epoch into the snapshot puts
	// that fact in every continuation minted over it, so a resume minted
	// before the truncation fails the same epoch check a historical session
	// uses instead of applying its index to a list that moved. An ordinary
	// append leaves the epoch alone and so leaves paging alone.
	return jobs, folded.Epoch, nil
}
