package agent

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/backoff"
	"primeradiant.com/evener/agent/internal/bucketref"
	"primeradiant.com/evener/agent/internal/clock"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/jobview"
	"primeradiant.com/evener/agent/internal/locktrace"
	"primeradiant.com/evener/agent/internal/supervision"
	"primeradiant.com/evener/agent/internal/supervision/delegatetree"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/toolcatalog"
	"primeradiant.com/evener/agent/internal/worktree"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/execsupport/fsatomic"
	"primeradiant.com/evener/identifier"
)

var errJobManagerClosing = errors.New("job manager is closing")

type jobManager struct {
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
	createOutput           outputStoreOpener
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
	// job to finalize before abandoning it. Seeded from defaultCloseGrace at
	// construction so tests can shrink the graceful-shutdown window.
	closeGrace   time.Duration
	watchTree    watch.Tree
	beginShell   job.ShellAdmission
	stableParent *job.StableParent
}

// defaultCloseGrace is the graceful-shutdown window closeRuntimeState gives a
// still-running job to finalize before abandoning it. Tests override it to keep
// teardown of jobs that never naturally terminate from costing real seconds.
var defaultCloseGrace = 5 * time.Second

// jobManagerBinding carries a session's effects, clock and initial routing for
// one prepublication attachment to a job manager. It is a value rather than
// stored state: bindOwner copies each field once into the manager.
type jobManagerBinding struct {
	enqueue           func(delivery.JobNotification)
	forward           func(jobstore.Event) error
	parentDelegateID  string
	consume           func(string)
	holdWake          func() func()
	notifySystem      func(receiverSessionID, message string) bool
	watchAttention    func(receiverSessionID, attentionID, content string) bool
	wake              func()
	emit              func(events.EventKind, events.EventData, *provenance.Causal)
	currentProvenance func() *provenance.Causal
	clock             clock.Clock
	watchTree         watch.Tree
	admitMutation     func(category string) (func(), error)
	emitWatchActivity func(ctx context.Context, receiver string) bool
}

func (jm *jobManager) bindOwner(binding jobManagerBinding) {
	jm.enqueue = binding.enqueue
	jm.forward = binding.forward
	jm.parentDelegateID = binding.parentDelegateID
	jm.consume = binding.consume
	jm.holdWake = binding.holdWake
	jm.notifySystem = binding.notifySystem
	jm.watchAttention = binding.watchAttention
	jm.wake = binding.wake
	jm.emit = binding.emit
	jm.currentProvenance = binding.currentProvenance
	jm.clock = binding.clock
	jm.now = binding.clock.Now
	if binding.watchTree != nil {
		jm.watchTree = binding.watchTree
	}
	jm.admitMutation = binding.admitMutation
	jm.emitWatchActivity = binding.emitWatchActivity
}

func (jm *jobManager) bindDelegateParent(tree watch.Tree, delegateID string, begin job.ShellAdmission, forward func(jobstore.Event) error, parent *job.StableParent) {
	jm.mu.Lock()
	jm.parentJobID = ""
	jm.parentDelegateID = delegateID
	jm.forward = forward
	jm.watchTree = tree
	jm.beginShell = begin
	jm.stableParent = parent
	jm.mu.Unlock()
}

func (jm *jobManager) currentJobParent() (jobID, delegateID string, begin job.ShellAdmission) {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	return jm.parentJobID, jm.parentDelegateID, jm.beginShell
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
func (jm *jobManager) hasSupervisedRunningJobs() bool {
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
	var out []backgroundShellInfo
	for id, run := range jm.runs.All() {
		if job.OwnedShell(run.Rec, jm.sessionID) && run.Rec.Background && run.Terminal == nil {
			out = append(out, backgroundShellInfo{ID: id, Command: run.Rec.Command})
		}
	}
	slices.SortFunc(out, func(a, b backgroundShellInfo) int { return cmp.Compare(a.ID, b.ID) })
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
func (jm *jobManager) stampLastActivityLocked(jobID string) {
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

// liveWorkHandle pairs a live job's launch-time working directory with a
// human-readable handle identifying it, for the manage_worktree remove/sweep
// live-work guard (spec §5 remove step 4, §7 liveWorkUnder).
type liveWorkHandle struct {
	dir    string
	handle string
}

// liveShellHandles returns the launch-time working directory of every
// background SHELL job still in jm.runs, paired with a handle describing it.
// The tree-wide disposal walk (liveShellsUnderTree) uses it: delegate job
// records are excluded because a retained delegate child is enumerated (and
// honestly labeled) through the subagent-tree scan instead. A shell job with no
// recorded working dir is omitted (the guard is best-effort, not a source of
// false refusals).
func (jm *jobManager) liveShellHandles() []liveWorkHandle {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	var out []liveWorkHandle
	for _, run := range jm.runs.All() {
		if run.Rec.Type == jobstore.JobShell && run.Rec.WorkingDir != "" {
			out = append(out, liveWorkHandle{dir: run.Rec.WorkingDir, handle: run.Rec.JobID + " (shell, running)"})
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

// jobsDir is the session work dir the job stores, delegate journal, and
// worktrees live under; it exists so the agent package's many call sites keep
// one short name for schema.SessionWorkDir.
func jobsDir(stateDir, sessionID string) string {
	return schema.SessionWorkDir(stateDir, sessionID)
}

type jobStoreOpener func(string) (*jobstore.Store, error)
type outputStoreOpener func(string, int64) (*jobstore.OutputStore, error)

func (jm *jobManager) nameLocks(tracer *locktrace.Tracer) {
	jm.mu.Name("jobManager.mu", tracer)
	jm.watchNotifyMu.Name("jobManager.watchNotifyMu", tracer)
}

func newJobManager(stateDir, sessionID string, enqueue func(delivery.JobNotification)) (*jobManager, error) {
	return newJobManagerWithStoreOpen(stateDir, sessionID, enqueue, jobstore.Open, jobstore.CreateOutput)
}

func newJobManagerNoSync(stateDir, sessionID string, enqueue func(delivery.JobNotification)) (*jobManager, error) {
	return newJobManagerWithStoreOpen(stateDir, sessionID, enqueue, jobstore.OpenNoSync, jobstore.CreateOutputNoSync)
}

func newJobManagerWithStoreOpen(stateDir, sessionID string, enqueue func(delivery.JobNotification), openStore jobStoreOpener, createOutput outputStoreOpener) (*jobManager, error) {
	return newJobManagerWithRestore(stateDir, sessionID, enqueue, openStore, createOutput,
		(*jobManager).restoreWatchSendPending, (*jobManager).clearUnrestoredActiveWatches)
}

func newJobManagerWithRestore(stateDir, sessionID string, enqueue func(delivery.JobNotification), openStore jobStoreOpener, createOutput outputStoreOpener, restorePending, clearWatches func(*jobManager) error) (*jobManager, error) {
	dir := schema.SessionWorkDir(stateDir, sessionID)
	if err := fsatomic.MkdirAll(filepath.Join(dir, "jobs"), 0o755); err != nil {
		return nil, err
	}
	store, err := openStore(filepath.Join(dir, "jobs.jsonl"))
	if err != nil {
		return nil, err
	}
	jm := &jobManager{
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
		closeGrace:    defaultCloseGrace,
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
	if len(jm.watchHistory) > watchHistoryCap {
		jm.watchHistory = jm.watchHistory[len(jm.watchHistory)-watchHistoryCap:]
	}
	return nil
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
	targets := make([]watchConfigTerminalSnapshot, 0, jm.watches.Len())
	for key, cfg := range jm.watches.All() {
		// Run closure or receiver stop owns the durable disposition, even
		// when the source writer shuts down before the handoff completes.
		if cfg.boundToDelegateRun() {
			closeWatchConfig(cfg)
			continue
		}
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
		if cfg.boundToDelegateRun() {
			continue
		}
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
	watchCleanupErr := errors.Join(err, jm.recordOwedTimerEnds())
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
	return jm.runs.Len() != 0 || jm.watches.LenDetached() != 0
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
			delivery.WatchNotification("", "watch send prune cleanup failed: "+delivery.LimitWatchText(err.Error(), watchReadErrorMaxChars)),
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

func (jm *jobManager) beginRetirementMutation(category string) (func(), error) {
	if jm.admitMutation != nil {
		return jm.admitMutation(category)
	}
	return func() {}, nil
}

func (jm *jobManager) listing() *job.Listing {
	return job.NewListing(jm.store, jm.sessionID, &jm.runs, &jm.mu)
}

func (jm *jobManager) emitJobStarted(e jobstore.Event, run *job.Run) {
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
		if run.Rec != nil {
			if run.Rec.Type != "" {
				jobType = string(run.Rec.Type)
			}
			background = run.Rec.Background
			command = run.Rec.Command
			parentDelegateID = envvars.FirstNonEmpty(run.Rec.ParentDelegateID, parentDelegateID)
			task = envvars.FirstNonEmpty(run.Rec.Task, task)
			intent = run.Rec.Intent
			originTurnID = envvars.FirstNonEmpty(run.Rec.OriginTurnID, originTurnID)
			originToolCallID = envvars.FirstNonEmpty(run.Rec.OriginToolCallID, originToolCallID)
			originItemID = envvars.FirstNonEmpty(run.Rec.OriginItemID, originItemID)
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
		TranscriptRef:    jobstore.ShellTranscriptRef(e.JobID),
		OriginTurnID:     originTurnID,
		OriginToolCallID: originToolCallID,
		OriginItemID:     originItemID,
	}, provenance.Clone(e.Provenance))
}

func (jm *jobManager) emitJobFinished(e jobstore.Event, run *job.Run) {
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
	if run != nil && run.Rec != nil {
		if run.Rec.Type != "" {
			jobType = string(run.Rec.Type)
		}
		background = run.Rec.Background
		command = run.Rec.Command
		description = run.Rec.Description
		intent = run.Rec.Intent
		parentDelegateID = envvars.FirstNonEmpty(run.Rec.ParentDelegateID, parentDelegateID)
		task = envvars.FirstNonEmpty(run.Rec.Task, task)
		originTurnID = envvars.FirstNonEmpty(run.Rec.OriginTurnID, originTurnID)
		originToolCallID = envvars.FirstNonEmpty(run.Rec.OriginToolCallID, originToolCallID)
		originItemID = envvars.FirstNonEmpty(run.Rec.OriginItemID, originItemID)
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
		TranscriptRef:    jobstore.ShellTranscriptRef(e.JobID),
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
			b, total, truncated, err := run.Output.Head(maxBytes)
			return job.StringOutputResult(b, total, truncated, err)
		}
		return job.TailOutput(run.Output, maxBytes)
	}
	if rec == nil {
		return "", 0, false, jobview.NotFound(jobID)
	}
	snapshot, err := jobview.ReadClosedOutput(jm.outputPathForJob(rec, jobID), rec, maxBytes, fromHead)
	return string(snapshot.Content), snapshot.TotalBytes, snapshot.Truncated, err
}

func (jm *jobManager) readOutputHeadTail(jobID string, inlineMaxBytes, headBytes, tailBytes int) (jobview.OutputExcerpt, error) {
	run, rec, err := jm.recordForRead(jobID)
	if err != nil {
		return jobview.OutputExcerpt{}, err
	}
	if run != nil {
		return jobview.ReadLiveExcerpt(run.Output, inlineMaxBytes, headBytes, tailBytes)
	}
	if rec == nil {
		return jobview.OutputExcerpt{}, jobview.NotFound(jobID)
	}
	return jobview.ReadClosedExcerpt(jm.outputPathForJob(rec, jobID), rec, inlineMaxBytes, headBytes, tailBytes)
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
		page, err := run.Output.ReadPage(beforeBytes, maxBytes)
		return page, rec, true, err
	}
	if rec == nil {
		return jobstore.OutputWindowSnapshot{}, nil, false, nil
	}
	page, err := jobview.ReadOutputPage(jm.outputPathForJob(rec, jobID), rec, beforeBytes, maxBytes)
	return page, rec, true, err
}

// recordForRead resolves jobID's record with the live-first order both
// readOutputPage and Session.JobGet depend on: the running record when the
// job is live, else the store's folded record. run is non-nil only when a live
// job owns jobID (readOutputPage reads the live output buffer through it);
// rec is a SNAPSHOT of the live record when the job is running, else the
// store's already-folded record, and nil when neither holds the job.
//
// The live record is cloned under jm.mu: the job path mutates it in place
// there (finalizeJob, stampLastActivityLocked), and a caller
// reads the returned record after the lock is released - the same reason every
// other live-record reader in this file clones under the lock.
func (jm *jobManager) recordForRead(jobID string) (run *job.Run, rec *jobstore.JobRecord, err error) {
	if jm == nil {
		return nil, nil, nil
	}
	jm.mu.Lock()
	run = jm.runs.Get(jobID)
	var snapshot *jobstore.JobRecord
	if run != nil {
		snapshot = run.Rec.Clone()
	}
	jm.mu.Unlock()
	if run != nil {
		return run, snapshot, nil
	}
	rec, err = jm.store.LoadJob(jobID)
	return nil, rec, err
}

// findJobRecord resolves one job's current record: the live snapshot while the
// job is still running, else the store's folded record.
func (jm *jobManager) findJobRecord(jobID string) (*jobstore.JobRecord, error) {
	rec, err := jm.store.LoadJob(jobID)
	if err != nil {
		return nil, err
	}
	// Read after the store: a live job's start is already durable, so a job the
	// store knows cannot be missed for having started in between.
	if live := jm.listing().Live()[jobID]; live != nil {
		return live, nil
	}
	if rec == nil {
		return nil, jobview.NotFound(jobID)
	}
	return rec, nil
}

// flushLiveJobOutput flushes the output store of one job this manager is still
// running, if it has one.
func (jm *jobManager) flushLiveJobOutput(jobID string) error {
	jm.mu.Lock()
	run := jm.runs.Get(jobID)
	jm.mu.Unlock()
	if run == nil || run.Output == nil {
		return nil
	}
	return run.Output.Flush()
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
	live := make(map[string]bool, jm.runs.Len())
	for jobID := range jm.runs.All() {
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
	ends, err := job.EndsRecordedByOwners(jm.dir, copies, jm.now())
	if err != nil && jm.emit != nil {
		jm.emit(events.EventWarning, delivery.WarningDataFromError("the state of a delegate's commands may be out of date, because its record of them could not be read", err), nil)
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
		job.ReapBackgroundProcessGroup(rec)
		// A retired delegate's output belongs to the runtime that wrote it and is
		// never read, so its unreadable artifacts cannot stop the restore.
		if string(rec.Type) != jobstore.DelegateResourceType {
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
			notification := delivery.FromRecord(rec)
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
	return watch.ClearEventsForRecords(watches, ts, "auto_removed_terminal", func(w *jobstore.WatchRecord) bool {
		return w.Target == jobID
	})
}

func (jm *jobManager) clearUnrestoredActiveWatches() error {
	watches, err := jm.store.LoadWatches()
	if err != nil {
		return err
	}
	// Only the delegate controller can prove a bound run ended. Reloading its
	// source manager alone says nothing about the run.
	cleared := watch.ClearEventsForRecords(watches, jm.now(), "runtime_lost", func(w *jobstore.WatchRecord) bool {
		return !w.StableReceiver || w.SourceDelegateID == "" || w.SourceDelegateGeneration == 0
	})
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
	ids := make([]string, 0, jm.runs.Len())
	for id, run := range jm.runs.All() {
		if run.DurableStarted {
			ids = append(ids, id)
		}
	}
	return ids
}

// jobDone returns the completion channel of jobID's running job. The channel
// is captured from the registry so a later finish or abandonment cannot
// replace the handle before the caller waits on it.
func (jm *jobManager) jobDone(jobID string) (<-chan struct{}, bool) {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	run := jm.runs.Get(jobID)
	if run == nil {
		return nil, false
	}
	return run.Done(), true
}

// waitForJobDone waits up to timeout for jobID's captured completion channel.
// A job with no running run has already completed.
func (jm *jobManager) waitForJobDone(ctx context.Context, jobID string, timeout time.Duration) bool {
	done, ok := jm.jobDone(jobID)
	if !ok {
		return true
	}
	timer := jm.clock.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C():
		return false
	case <-ctx.Done():
		return false
	}
}

// jobStopReceipt is the exact process-local completion boundary for the run
// observed by stopWithReceipt. It is captured while jm.mu still protects that
// run, before its signal callback can begin asynchronous termination.
type jobStopReceipt struct {
	manager *jobManager
	jobID   string
	run     *job.Run
}

func (r jobStopReceipt) wait() error {
	if r.manager != nil && r.manager.stopReceiptBeforeWait != nil {
		r.manager.stopReceiptBeforeWait(r.jobID)
	}
	if r.run == nil || r.run.Done() == nil {
		return fmt.Errorf("owned job %s has no completion receipt", r.jobID)
	}
	<-r.run.Done()
	if job.RunCompletion(r.run.Completion.Load()) != job.RunCompletionDurable {
		return fmt.Errorf("owned job %s ended without durable completion", r.jobID)
	}
	return nil
}

func (jm *jobManager) stop(jobID string) (*jobstore.JobRecord, error) {
	rec, _, err := jm.stopWithReceipt(jobID)
	return rec, err
}

func (jm *jobManager) stopRunningJobLocked(jobID string, run *job.Run) (*jobstore.JobRecord, *jobStopReceipt, func(), error) {
	rec := run.Rec.Clone()
	receipt := &jobStopReceipt{manager: jm, jobID: jobID, run: run}
	if run.Finalize != nil || run.Terminal != nil || run.Rec.Status.IsTerminal() {
		return rec, receipt, nil, nil
	}
	run.StopStatus = jobstore.StatusCancelled
	run.StopReason = "stopped_by_parent"
	rec.Status = run.StopStatus
	rec.Reason = run.StopReason
	return rec, receipt, run.Signal, nil
}

// stopRunningWithReceipts captures every durably-started run and accepts its
// stop while one jm.mu critical section excludes finalization and abandonment.
// Signal callbacks and the after-capture hook run only after the lock is
// released, signals first and the hook even when stopping a run reported an
// error.
func (jm *jobManager) stopRunningWithReceipts() ([]*jobstore.JobRecord, []jobStopReceipt, error) {
	if jm == nil || jm.store == nil {
		return nil, nil, nil
	}
	jm.mu.Lock()
	var stopped []*jobstore.JobRecord
	var receipts []jobStopReceipt
	var signals []func()
	var stopErr error
	for jobID, run := range jm.runs.All() {
		if !run.DurableStarted {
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
	if jm.stopReceiptsAfterCapture != nil {
		jm.stopReceiptsAfterCapture()
	}
	return stopped, receipts, stopErr
}

// stopWithReceipt preserves stop's nonblocking contract while giving the
// delegate fatal-finalization path an exact run receipt to join. Callers must
// wait only after all subtree jobs have been signalled and no manager or
// session lock is held.
func (jm *jobManager) stopWithReceipt(jobID string) (*jobstore.JobRecord, *jobStopReceipt, error) {
	jm.mu.Lock()
	run := jm.runs.Get(jobID)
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
		return nil, nil, jobview.NotFound(jobID)
	}
	return rec, nil, nil
}

// leaveRunningLocked removes a run whose caller still has to close its output,
// tell its owner and signal done, and records that work for closeRuntimeState.
// The run leaves first because the owner's activity report counts the
// registry's runs and whoever wakes on done expects the run to be out of it.
// Callers hold jm.mu and invoke the returned accounting callback only after
// unlocking.
func (jm *jobManager) leaveRunningLocked(run *job.Run) func() {
	jm.runs.Finish(run)
	if jm.stableParent != nil {
		return jm.stableParent.Finished
	}
	return nil
}

func (jm *jobManager) finalize(jobID string, status jobstore.Status, reason string, exitCode *int) error {
	return jm.finalizeWithRun(jobID, func(run *job.Run) (jobstore.Status, string, *int, error) {
		return status, reason, exitCode, nil
	})
}

// finalizeKeptSync finalizes a within-bound shell job that is being kept
// (complete-or-handle, spec §0.6). It fires watches but does NOT append
// EventJobNotificationPending or enqueue an owner notification — the model
// already received the complete result inline (spec §6.4d).
func (jm *jobManager) finalizeKeptSync(run *job.Run, status jobstore.Status, reason string, exitCode *int) error {
	defer jm.publishWatchActivity()
	jm.mu.Lock()
	terminal := run.Terminal
	jm.mu.Unlock()
	terminal, err := jm.finishJob(run, terminal, func(*job.Run) (jobstore.Status, string, *int, error) {
		return status, reason, exitCode, nil
	})
	if err != nil {
		return err
	}

	jm.mu.Lock()
	if jm.runs.Get(run.Rec.JobID) != run || run.Terminal != terminal {
		jm.mu.Unlock()
		return nil
	}
	watchRegistryEvents, expiredWatches, watchRootProvenance := jm.expireJobWatchesLocked(run.Rec.JobID)
	if err := jm.appendRegistry(watchRegistryEvents); err != nil {
		jm.mu.Unlock()
		return err
	}
	watchNotifications, watchDeliveries := jm.completeExpiredJobWatchesLocked(run.Rec.JobID, expiredWatches, watchRootProvenance)
	jm.mu.Unlock()
	jm.enqueueWatchNotifications(watchNotifications)
	jm.recordWatchSendsAndKick(watchDeliveries)
	// No EventJobNotificationPending, no jm.enqueue call: kept within-bound
	// jobs completed before the tool returned (spec §6.4d).

	jm.mu.Lock()
	var finished func()
	if jm.runs.Get(run.Rec.JobID) == run && run.Terminal == terminal {
		finished = jm.leaveRunningLocked(run)
	}
	jm.mu.Unlock()
	if finished != nil {
		finished()
	}
	_ = run.Output.Close()
	if run.DelegateShell != nil {
		run.DelegateShell.Finish()
	}
	run.CloseDoneDurable()
	return nil
}

func (jm *jobManager) finalizeWithRun(jobID string, prepare job.PrepareFinish) error {
	return jm.runs.Finalize(&jm.mu, jobID, func(run *job.Run, terminal *job.TerminalJob) error {
		terminal, err := jm.finishJob(run, terminal, prepare)
		if err != nil {
			return err
		}
		return jm.armFinalizedJob(run, terminal)
	})
}

// Both kept and notified jobs forward and emit the durable finish before
// settling watches. Only notified jobs then arm an owner notification.
func (jm *jobManager) finishJob(run *job.Run, terminal *job.TerminalJob, prepare job.PrepareFinish) (*job.TerminalJob, error) {
	terminal, err := jm.runs.FinishOrReplay(&jm.mu, run, terminal, prepare, jm.now, jm.appendEvent)
	if err != nil {
		return nil, err
	}
	if err := jm.forwardFinishedJob(run, terminal); err != nil {
		return nil, err
	}
	jm.emitFinishedJob(run, terminal)
	return terminal, nil
}

func (jm *jobManager) forwardFinishedJob(run *job.Run, terminal *job.TerminalJob) error {
	if terminal == nil || terminal.FinishedForwarded {
		return nil
	}
	if jm.forwardDisabled(run) {
		return nil
	}
	if err := jm.forwardSnapshot(terminal.Finished); err != nil {
		return err
	}
	jm.mu.Lock()
	if jm.runs.Get(run.Rec.JobID) == run && run.Terminal == terminal {
		terminal.FinishedForwarded = true
	}
	jm.mu.Unlock()
	return nil
}

func (jm *jobManager) emitFinishedJob(run *job.Run, terminal *job.TerminalJob) {
	if terminal == nil || terminal.FinishedEmitted {
		return
	}
	jm.emitJobFinished(terminal.Finished, run)
	jm.mu.Lock()
	if jm.runs.Get(run.Rec.JobID) == run && run.Terminal == terminal {
		terminal.FinishedEmitted = true
	}
	jm.mu.Unlock()
}

func (jm *jobManager) hasLiveRuns() bool {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	return jm.runs.Len() > 0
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
func (jm *jobManager) enqueueNotifications(notifs []delivery.JobNotification) bool {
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

func (jm *jobManager) armFinalizedJob(run *job.Run, terminal *job.TerminalJob) error {
	defer jm.publishWatchActivity()
	jm.noteNoticeEmission(1)
	defer jm.noteNoticeEmission(-1)
	jm.mu.Lock()
	if jm.runs.Get(run.Rec.JobID) != run || run.Terminal != terminal {
		jm.mu.Unlock()
		return nil
	}
	pendingAppended := terminal.NotificationPendingAppended
	var watchNotifications []delivery.JobNotification
	var watchDeliveries []watchSendDelivery
	var watchRegistryEvents []jobstore.Event
	var expiredWatches []expiredJobWatch
	var watchRootProvenance *provenance.Causal
	if !pendingAppended {
		watchRegistryEvents, expiredWatches, watchRootProvenance = jm.expireJobWatchesLocked(run.Rec.JobID)
	}

	// A completion is ONE event with two things to say: the watches it settled
	// and the job's own terminal status. They are collected here and queued
	// together at the end, so an idle owner is woken once and reads both in the
	// same notification turn instead of being interrupted twice about the same
	// completion. Only the wake is coalesced — every durable record below is
	// written exactly where and when it was before.
	var ownNotices []delivery.JobNotification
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
		watchNotifications, watchDeliveries = jm.completeExpiredJobWatchesLocked(run.Rec.JobID, expiredWatches, watchRootProvenance)
		jm.mu.Unlock()
		ownNotices = jm.routeWatchNotifications(watchNotifications)
		var tokens []delivery.JobNotification
		tokens, watchSendRecorded, _ = jm.recordWatchSends(watchDeliveries)
		ownNotices = append(ownNotices, tokens...)
	} else {
		jm.mu.Unlock()
	}

	if !pendingAppended {
		pending := jobstore.Event{
			Kind:        jobstore.EventJobNotificationPending,
			TS:          terminal.Finished.TS,
			JobID:       run.Rec.JobID,
			TerminalGen: terminal.Generation,
			Provenance:  provenance.Clone(run.Rec.Provenance),
		}
		if err := jm.appendEvent(pending); err != nil {
			flushNotices()
			return err
		}
		jm.mu.Lock()
		if jm.runs.Get(run.Rec.JobID) == run && run.Terminal == terminal {
			terminal.NotificationPending = pending
			terminal.NotificationPendingAppended = true
		}
		jm.mu.Unlock()
	}

	if hook := jm.testOnlyAfterNotifyPendingAppend; hook != nil && terminal.NotificationPendingAppended {
		hook(run.Rec.JobID)
	}

	if err := jm.forwardPendingJobNotification(run, terminal); err != nil {
		flushNotices()
		return err
	}
	stable, err := jm.persistStableShellAttention(run.Rec.JobID)
	if err != nil {
		flushNotices()
		return err
	}

	jm.mu.Lock()
	if jm.runs.Get(run.Rec.JobID) != run {
		jm.mu.Unlock()
		flushNotices()
		return nil
	}
	finished := jm.leaveRunningLocked(run)
	jm.mu.Unlock()
	if finished != nil {
		finished()
	}

	_ = run.Output.Close()

	if !stable {
		// Enqueue the terminal owner notification BEFORE closing done: anything that
		// wakes on done (blocked reads, boundary checks) must find the notification
		// already queued, or a notification turn driven right after the wake drains
		// an empty queue and the delivery slips a boundary. The watch settlements
		// collected above ride the same enqueue, in the documented order — watch
		// notices first, then the terminal.
		ownNotices = append(ownNotices, delivery.FromRecord(run.Rec))
	}
	flushNotices()
	if run.DelegateShell != nil {
		run.DelegateShell.Finish()
	}
	run.CloseDoneDurable()
	return nil
}

// persistStableShellAttention reports whether the sampled parent owns the
// notification. Later changes to event forwarding cannot reroute that wake.
func (jm *jobManager) persistStableShellAttention(jobID string) (bool, error) {
	jm.mu.Lock()
	parent := jm.stableParent
	parentDelegateID := jm.parentDelegateID
	jm.mu.Unlock()
	record, err := parent.ArmCompletion(jm.store, parentDelegateID, jobID)
	if err != nil {
		return true, err
	}
	if record == nil {
		return false, nil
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
			return true, err
		}
		if err := jm.forwardSnapshot(delivered); err != nil {
			parent.WarnForwardFailure(err)
		}
	}
	return true, nil
}

func (jm *jobManager) forwardPendingJobNotification(run *job.Run, terminal *job.TerminalJob) error {
	if terminal == nil || terminal.NotificationPendingForwarded || !terminal.NotificationPendingAppended {
		return nil
	}
	if jm.forwardDisabled(run) {
		return nil
	}
	if err := jm.forwardSnapshot(terminal.NotificationPending); err != nil {
		return err
	}
	jm.mu.Lock()
	if jm.runs.Get(run.Rec.JobID) == run && run.Terminal == terminal {
		terminal.NotificationPendingForwarded = true
	}
	jm.mu.Unlock()
	return nil
}

func (jm *jobManager) forwardDisabled(run *job.Run) bool {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	return run != nil && run.ForwardDisabled
}

func (jm *jobManager) armPendingTerminalNotifications() error {
	recs, err := jm.store.LoadJobsWhere(func(rec *jobstore.JobRecord) bool {
		// Restore re-arm filters to OWNED records (spec §3 settle). A forwarded
		// copy of a direct child's own job (OwnerSessionID is the child, not this
		// session) is a DRIVE SIGNAL, not the parent's render: re-arming it onto
		// the parent's rail would wake-storm the parent about jobs it does not own
		// at every restart. The child's own ledger re-arms in the child's own
		// restore and renders in the child's own turn; the parent drives it.
		rearm, _ := job.RearmTerminalNotification(rec, jm.sessionID)
		return rearm
	})
	if err != nil {
		return err
	}
	for _, rec := range slices.SortedFunc(maps.Values(recs), jobview.CompareNewestFirst) {
		pending := jobstore.Event{
			Kind:        jobstore.EventJobNotificationPending,
			TS:          jm.now(),
			JobID:       rec.JobID,
			TerminalGen: rec.TerminalGen,
			Provenance:  provenance.Clone(rec.Provenance),
		}
		if _, appendEvent := job.RearmTerminalNotification(rec, jm.sessionID); appendEvent {
			if err := jm.appendEvent(pending); err != nil {
				return err
			}
		}
		stable, err := jm.persistStableShellAttention(rec.JobID)
		if err != nil {
			return err
		}
		if stable {
			continue
		}
		if jm.enqueue != nil {
			jm.enqueue(delivery.FromRecord(rec))
		}
	}
	return nil
}

// terminalNotificationExcerpt resolves the bounded result excerpt for a
// finished job notification (shell full-or-head+tail, delegate head), re-read
// from the job's output at render time. Watch frames, no-job watch events,
// empty outputs, and failed reads return the zero value.
func (s *Session) terminalNotificationExcerpt(n delivery.JobNotification) delivery.NotificationExcerpt {
	// Watch frames and watch events (with or without a job id) are not terminal
	// job_finished notifications and carry no result excerpt.
	if n.WatchSend != nil || n.JobID == "" || n.Status == delivery.JobNotificationEventWatch {
		return delivery.NotificationExcerpt{}
	}
	jm, rec, err := s.nestedOrLocalJobManager(n.JobID)
	if err != nil || jm == nil {
		return delivery.NotificationExcerpt{}
	}
	// Only an actually-terminal job has a result to excerpt.
	if rec == nil || !rec.Status.IsTerminal() {
		return delivery.NotificationExcerpt{}
	}
	if rec.Type == jobstore.JobShell {
		parts, err := jm.readOutputHeadTail(n.JobID, delivery.TerminalShellInlineMaxBytes, delivery.TerminalShellHeadBytes, delivery.TerminalShellTailBytes)
		if err != nil {
			return delivery.NotificationExcerpt{}
		}
		return delivery.FormatShellNotificationExcerpt(parts, delivery.NotificationTranscriptRef(n), s.transcriptReader())
	}
	excerpt, _, truncated, err := jm.readOutputFromHead(n.JobID, delivery.TerminalExcerptBytes)
	if err != nil || excerpt == "" {
		return delivery.NotificationExcerpt{}
	}
	return delivery.FormatTruncatedHeadExcerpt(excerpt, truncated)
}

// reminderRunLocked borrows live state only while the caller holds jm.mu.
func (jm *jobManager) reminderRunLocked(run *job.Run) job.ReminderRun {
	if run == nil {
		return job.ReminderRun{}
	}
	return job.ReminderRun{
		Record:        run.Rec,
		State:         &run.Reminders,
		SessionID:     jm.sessionID,
		Hold:          jm.goalHold,
		Terminal:      run.Terminal != nil,
		Transitioning: run.IsTransitioningLocked(),
	}
}

// syncGoalHold mirrors the owning session's parked goal hold into the
// reminder timer using a monotonic epoch so concurrent park/unpark transitions
// outside s.mu cannot reorder.
func (jm *jobManager) syncGoalHold(active bool, epoch uint64) {
	if jm == nil || epoch == 0 {
		return
	}
	jm.mu.Lock()
	defer jm.mu.Unlock()
	if now, changed := jm.goalHold.Sync(active, epoch, jm.now); changed {
		jm.reconcileLongRunningTimerLocked(now)
	}
}

// armLongRunningReminder reconciles the owner's silence-reminder timer when a
// shell job becomes a background job (explicit background start or promotion),
// so a job still inside its foreground window holds no timer.
func (jm *jobManager) armLongRunningReminder() {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	jm.reconcileLongRunningTimerLocked(jm.now())
}

// reconcileLongRunningTimerLocked schedules jm.longRunningTimer for the
// earliest upcoming silence or goal-hold deadline across live shell jobs,
// pulling an existing timer forward if needed and clearing it once no job
// remains eligible. Callers must hold jm.mu.
func (jm *jobManager) reconcileLongRunningTimerLocked(now time.Time) {
	if jm.closing {
		jm.stopLongRunningReminderLocked()
		return
	}
	var earliest time.Time
	for _, run := range jm.runs.All() {
		earliest = jm.reminderRunLocked(run).Earliest(earliest)
	}
	if earliest.IsZero() {
		jm.stopLongRunningReminderLocked()
		return
	}
	if jm.longRunningTimer != nil && !earliest.Before(jm.longRunningTimerAt) {
		return
	}
	if jm.longRunningTimer != nil {
		if !jm.longRunningTimer.Stop() {
			// The current timer's callback has already started and is waiting
			// on jm.mu; let it acquire the lock and reconcile from live state.
			return
		}
		jm.longRunningTimer = nil
		jm.longRunningTimerAt = time.Time{}
	}
	delay := max(earliest.Sub(now), 0)
	jm.longRunningTimerAt = earliest
	jm.longRunningTimer = jm.reminderClock.AfterFunc(delay, jm.fireLongRunningReminder)
}

// stopLongRunningReminderLocked ends the silence-reminder timer. The caller
// holds jm.mu.
func (jm *jobManager) stopLongRunningReminderLocked() {
	if jm.longRunningTimer != nil {
		jm.longRunningTimer.Stop()
		jm.longRunningTimer = nil
	}
	jm.longRunningTimerAt = time.Time{}
}

// fireLongRunningReminder sends the owner ONE notification listing every shell
// job whose silence deadline has arrived, on the same rail a job completion
// uses, so an idle session is woken and an active turn receives it with its
// next model request. Active jobs that keep producing output are skipped and
// push the timer forward lazily with zero wake-ups.
func (jm *jobManager) fireLongRunningReminder() {
	jm.mu.Lock()
	if jm.closing {
		jm.mu.Unlock()
		return
	}
	now := jm.now()
	var due []*jobstore.JobRecord
	var finalJobIDs []string
	var goalHoldJobIDs map[string]bool
	var stillSilent map[string]delivery.SilentReminderSnapshot
	for _, run := range jm.runs.All() {
		decision := jm.reminderRunLocked(run).Fire(now)
		if decision.StillSilent {
			if stillSilent == nil {
				stillSilent = make(map[string]delivery.SilentReminderSnapshot)
			}
			stillSilent[run.Rec.JobID] = delivery.SilentReminderSnapshot{
				Rec:      run.Rec.Clone(),
				Final:    decision.Final,
				GoalHold: decision.GoalHold,
			}
		}
		if !decision.Fired {
			continue
		}
		due = append(due, run.Rec.Clone())
		if decision.GoalHold {
			if goalHoldJobIDs == nil {
				goalHoldJobIDs = make(map[string]bool)
			}
			goalHoldJobIDs[run.Rec.JobID] = true
		}
		if decision.Final {
			finalJobIDs = append(finalJobIDs, run.Rec.JobID)
		}
	}
	jm.stopLongRunningReminderLocked()
	jm.reconcileLongRunningTimerLocked(now)
	jm.mu.Unlock()

	if len(due) == 0 {
		return
	}
	slices.Sort(finalJobIDs)
	n := delivery.LongRunningJobsNotification(due, finalJobIDs, goalHoldJobIDs, now, jobstore.NewWatchSendDeliveryID())
	n.LongRunningReminder.StillSilent = stillSilent
	jm.enqueueNotifications([]delivery.JobNotification{n})
}

// refreshLongRunningReminder re-validates a queued long_running_jobs reminder
// against live shell state at delivery time (with pendingJobNotifsMu released),
// dropping jobs that exited or (for silence-only reminders) emitted new output
// since the reminder fired.
func (jm *jobManager) refreshLongRunningReminder(n delivery.JobNotification) (delivery.JobNotification, bool) {
	if jm == nil || n.LongRunningReminder == nil {
		return n, true
	}
	jm.mu.Lock()
	now := jm.now()
	var jobs []*jobstore.JobRecord
	var finalJobIDs []string
	var goalHoldJobIDs map[string]bool
	for id, snap := range n.LongRunningReminder.Listed {
		run := jm.runs.Get(id)
		keep, final := jm.reminderRunLocked(run).Revalidate(snap)
		if !keep {
			continue
		}
		if snap.GoalHold {
			if goalHoldJobIDs == nil {
				goalHoldJobIDs = make(map[string]bool)
			}
			goalHoldJobIDs[id] = true
		}
		jobs = append(jobs, run.Rec.Clone())
		if final {
			finalJobIDs = append(finalJobIDs, id)
		}
	}
	jm.mu.Unlock()
	if len(jobs) == 0 {
		return delivery.JobNotification{}, false
	}
	if len(jobs) == len(n.LongRunningReminder.Listed) && len(finalJobIDs) == len(n.FinalSilenceReminderJobs) {
		return n, true
	}
	slices.Sort(finalJobIDs)
	out := delivery.LongRunningJobsNotification(jobs, finalJobIDs, goalHoldJobIDs, now, "")
	out.Provenance = n.Provenance
	return out, true
}

// JobOutputPage is a wire payload, so its definition lives in appwire beside
// the evener/jobs/output shape (and under that package's camelCase tag
// carve-out). The alias keeps this package's producer named in domain terms.
type JobOutputPage = appwire.JobOutputPage

// JobActivityJob is the activity-tree job node, aliased here for the same
// reason JobOutputPage is: the wire shape lives in appwire, and evener/jobs/get
// returns exactly it.
type JobActivityJob = appwire.JobActivityJob

// OwnerDeletionFence reports whether the session whose journal and output log a
// retained read would resolve by identifier is already fenced for deletion.
//
// It exists because deletion is recorded in two places at two different times.
// A hub's deletion store knows about a generation the moment it begins, before
// any file on disk changes, and the tombstone a removed session leaves beside
// its metadata outlives the session itself. A reader that consulted only one of
// them would either open a session that is going away or miss one that is gone.
type OwnerDeletionFence func(sessionID string) bool

// JobOutputPage reads lossless output from the live owner or its durable log.
// found=false means the job does not exist; unreadable output is an error.
// The response carries the job's owner-authoritative projection in Job, the
// same shape evener/jobs/get returns, so a reader of the tail also holds
// the status/settlement facts in one call. The record the page read already
// resolved is the projection's source; a forwarded copy's launch facts
// belong to another job's launch and never ride the projection.
func (s *Session) JobOutputPage(jobID string, beforeBytes *int64, maxBytes int64) (JobOutputPage, bool, error) {
	if s == nil || s.jobManager == nil {
		return JobOutputPage{}, false, nil
	}
	page, rec, found, err := s.jobManager.readOutputPage(jobID, beforeBytes, jobview.ClampPageBytes(maxBytes))
	wirePage, found, err := jobview.OutputPageResult(page, found, err)
	if err == nil && found {
		// The same projection rule jobs/get applies: a record whose owner claim the
		// job ID contradicts states another job's launch, so its facts never ride
		// the wire. A live record also carries no terminal byte count yet (the
		// manager sets OutputBytes at settlement), but the page this rider rides
		// just measured the log, so the projection states that count — a card
		// showing "N bytes" agrees with its own page.
		job := jobview.ActivityJob(jobRecordForProjection(rec), appwire.Ref{SourceID: "local", ThreadID: rec.OwnerSessionID}.String())
		if !rec.Status.IsTerminal() {
			job.OutputBytes = wirePage.TotalBytes
		}
		wirePage.Job = &job
	}
	return wirePage, found, err
}

// ErrJobScopeUnresolved reports a saved-job read that could not establish the
// job's ABSENCE. The requested session's journal ends in an unterminated append
// and nothing in its intact prefix mentions the job, so the torn line could be
// that job's own record. Absence is a claim about the whole journal, and a scan
// that stopped short of one cannot make it.
//
// It is retryable rather than permanent: the append may complete, and the next
// read then answers normally. Callers must not turn it into "job not found",
// which asserts the job does not exist.
var ErrJobScopeUnresolved = jobview.ErrJobScopeUnresolved

// ErrJobStatusUnresolved reports a saved-job read whose selected record states a
// NONTERMINAL status that this journal cannot vouch for, because its scan stopped
// at durable corruption. The decoded prefix proves the job exists and where it
// ran; it does not prove the job is still running, since the finish may be the
// very line that failed to decode.
//
// Returning the prefix's running row with a nil error would assert an end state
// the scan never saw. Reporting unavailable says what is true: the history
// exists and its outcome is unreadable. It is not not-found — the job was found.
var ErrJobStatusUnresolved = jobview.ErrJobStatusUnresolved

// jobRecordForProjection returns the record to project onto the wire, with the
// launch facts withheld from one whose owner claim contradicts the validated
// identifier.
//
// Such a record was folded from a start that described some other session's
// launch. Its STATUS is still this job's best surviving evidence — the prefix it
// came from is what proved the scope the row is served under — but the facts
// that start declared about WHAT WAS LAUNCHED are another job's, and a pane that
// showed them would label this job's recovered output with the wrong command.
//
// The fields withheld are exactly the ones the retained read refuses to COPY
// from a contradictory start, so there is one rule about what a contradiction may
// say: that guard keeps it out of another record, this keeps it off the wire. Both
// consult jobview.OwnerClaimContradicts rather than a second predicate.
//
// StartedAt and OutputPath are deliberately KEPT. They are facts about this job's
// run and its bytes, not about which command produced them: output routing
// ignores a contradictory path anyway, and blanking StartedAt would tell the pane
// the job has no start time when its own event carries one.
//
// OutputBytes is NOT kept. A terminal count describes one specific log, and this
// record's path is the one the page reader discards as contradictory: its path
// reaches another job's bytes, and the read serves the default log under the
// validated owner instead. Projecting the discarded count would describe a file
// this read never opens.
func jobRecordForProjection(rec *jobstore.JobRecord) *jobstore.JobRecord {
	if rec == nil || !jobview.OwnerClaimContradicts(rec) {
		return rec
	}
	withheld := rec.Clone()
	withheld.Type = ""
	withheld.Command = ""
	withheld.Task = ""
	withheld.Description = ""
	withheld.OutputBytes = 0
	return withheld
}

// jobReadError translates the reader's structural sentinels into the wire
// errors a caller can act on. A scope that a torn append left unresolved is
// UNAVAILABLE, not not-found: the scan could not establish absence, and the
// next read may answer normally once the append completes.
func jobReadError(jobID string, err error) error {
	if errors.Is(err, ErrJobScopeUnresolved) || errors.Is(err, ErrJobStatusUnresolved) {
		return appwire.Unavailable(fmt.Sprintf("job %q: %v", jobID, err))
	}
	return err
}

// LoadSessionJobOutputPage reads a coherent page from a local saved job.
// It is read-only and uses the same selectors and errors as the live producer.
//
// The record is resolved owner-authoritatively (see jobview.LoadSessionJobRecord), and
// the log is read from where the session that RAN the job wrote it rather than
// from the session that was asked. A log owned by a fenced session (see
// OwnerDeletionFence; a nil fence checks only durable tombstones) is not
// opened: the bytes belong to a session that is going away, and serving them
// through the asking session's ref would outlive that deletion. found=false is
// the answer because the fenced owner's state is not this read's to state.
func LoadSessionJobOutputPage(stateDir, sessionID, jobID string, beforeBytes *int64, maxBytes int64, fence OwnerDeletionFence) (JobOutputPage, bool, error) {
	read, err := jobview.LoadSessionJobRecord(stateDir, sessionID, jobID, fence)
	if err != nil {
		return JobOutputPage{}, false, jobReadError(jobID, err)
	}
	if !read.Found() {
		return JobOutputPage{}, false, nil
	}
	logOwner := jobview.RetainedJobOwnerSession(jobID, read)
	if logOwner != "" && logOwner != sessionID && jobview.OwnerSessionFenced(stateDir, logOwner, fence) {
		return JobOutputPage{}, false, nil
	}
	outPath, recordForOutputCheck := jobview.JobOutputTarget(stateDir, jobID, logOwner, read.Record())
	page, err := jobview.ReadOutputPage(outPath, recordForOutputCheck, beforeBytes, jobview.ClampPageBytes(maxBytes))
	wirePage, found, err := jobview.OutputPageResult(page, true, err)
	// The rider is the get read's projection under the same two rules it applies:
	// launch facts are withheld from a contradictory record, and the validated
	// identifier — not the record's own claim — names the owner. A status the
	// durable history left unestablished omits the rider entirely: the bytes
	// that landed stay readable, and a fragment of a record is not a basis for
	// asserting the job is running.
	if err == nil && found && !read.StatusUnreadable() {
		job := jobview.ActivityJob(jobRecordForProjection(read.Record()), appwire.Ref{SourceID: "local", ThreadID: sessionID}.String())
		job.OwnerSessionID = logOwner
		wirePage.Job = &job
	}
	return wirePage, found, err
}

// JobGet resolves one job's record — the running record when the job is live,
// else the store's folded record — and projects it into the activity-tree job
// shape, including the untruncated command. found=false means no job with that
// id exists.
func (s *Session) JobGet(jobID string) (JobActivityJob, bool, error) {
	if s == nil || s.jobManager == nil {
		return JobActivityJob{}, false, nil
	}
	_, rec, err := s.jobManager.recordForRead(jobID)
	if err != nil {
		return JobActivityJob{}, false, err
	}
	if rec == nil {
		return JobActivityJob{}, false, nil
	}
	ownerRef := appwire.Ref{SourceID: "local", ThreadID: rec.OwnerSessionID}.String()
	return jobview.ActivityJob(rec, ownerRef), true, nil
}

// LoadSessionJobGet reads one local session's durable job history and projects
// one job's record, for the hub's past-session fallback. It is read-only.
// found=false means no job with that id exists.
//
// The record is resolved owner-authoritatively (see jobview.LoadSessionJobRecord): when
// the job ID names an owner other than sessionID, the owner's record wins, and
// sessionID's copy is used only when the owner's journal holds none. A fenced
// owner (see OwnerDeletionFence; a nil fence checks only durable tombstones)
// is not consulted, so the asking session's own copy answers — the same
// fallback a dead descendant's ancestor relies on.
//
// OwnerRef echoes the ref the caller ASKED about, and OwnerSessionID names the
// session that actually owns the job. The two are deliberately different
// questions: a client opens a job under the pane's ref and rejects a response
// whose ref does not match what it requested, so answering with the owner's ref
// there would discard the command and terminal status this read exists to
// recover. The owner's identity is not lost — it rides OwnerSessionID, the field
// that means it.
func LoadSessionJobGet(stateDir, sessionID, jobID string, fence OwnerDeletionFence) (JobActivityJob, bool, error) {
	read, err := jobview.LoadSessionJobRecord(stateDir, sessionID, jobID, fence)
	if err != nil {
		return JobActivityJob{}, false, jobReadError(jobID, err)
	}
	if !read.Found() {
		return JobActivityJob{}, false, nil
	}
	// A decode reached this job but durable corruption left its status
	// unestablished: the row proves the job exists, not that it is still running.
	// Report that as unavailable rather than as a running job. Output paging is
	// deliberately NOT gated on this — the bytes that landed are still readable,
	// and reading them is how a person establishes what happened.
	if read.StatusUnreadable() {
		return JobActivityJob{}, false, jobReadError(jobID, ErrJobStatusUnresolved)
	}
	ownerRef := appwire.Ref{SourceID: "local", ThreadID: sessionID}.String()
	job := jobview.ActivityJob(jobRecordForProjection(read.Record()), ownerRef)
	// The fold states no owner for a finish-only journal and a contradictory one
	// for a fallback start; the validated identifier states the truth.
	job.OwnerSessionID = jobview.RetainedJobOwnerSession(jobID, read)
	return job, true, nil
}

var delegateWorktreeControlPolicy func(*execenv.LocalExecutionEnvironment, string) error

type delegateArgs = delegatetree.Args

// delegateWorktreeReport is the isolation lane's state as the delegate tool
// results (create, send, stop) carry it on the wire.
type delegateWorktreeReport = delegatetree.WorktreeReport

type delegateSandboxReport = delegatetree.SandboxReport

type delegateResult struct {
	DelegateID               string
	ChildSessionID           string
	Type                     string
	Status                   jobstore.Status
	Name                     string
	Reason                   string
	ExhaustionBudget         string
	ExhaustionLimit          int
	Resumable                *bool
	RunningInBackground      bool
	TimedOut                 bool
	TranscriptRef            string
	Output                   string
	Truncated                bool
	StructuredResult         any
	StructuredResultValid    bool
	StructuredResultValidSet bool
	StructuredResultReason   string
	Worktree                 *delegateWorktreeReport
	Sandbox                  *delegateSandboxReport
	AgentType                string
	Tools                    []string
	Model                    string
	Warnings                 []string
	Err                      error
	// ArtifactsDir is the delegation's durable per-delegate artifacts directory
	// (<stateDir>/sessions/<childSessionID>/artifacts), set on creation and
	// named in the delegate tool's creation result so the controller can hand
	// the path to the delegate and to later seats.
	ArtifactsDir string
}

type sendMessageResult struct {
	Target                   string
	DelegateID               string
	Type                     string
	Status                   jobstore.Status
	Reason                   string
	ExhaustionBudget         string
	ExhaustionLimit          int
	Resumable                *bool
	RunningInBackground      bool
	TimedOut                 bool
	Action                   string
	TranscriptRef            string
	Output                   string
	Truncated                bool
	StructuredResult         any
	StructuredResultValid    bool
	StructuredResultValidSet bool
	StructuredResultSource   delegatestore.StructuredResultSource
	StructuredResultReason   string
	Worktree                 *delegateWorktreeReport
	Warnings                 []string
	Task                     string
	Description              string
	AgentType                string
	Tools                    []string
	RequestedModel           string
	ResolvedProfileID        string
	ResolvedModel            string
	ReasoningEffort          string
	RunStartedAt             string
	RunEndedAt               string
	LatestActivityAt         string
	CumulativeUsage          *schema.CumulativeUsage
	Name                     string
	// Earlier holds results of the same delegate the caller had not yet
	// received, oldest first, that an inline reply carries ahead of its own.
	Earlier []delegatestore.TerminalPacket
	Err     error
}

func (s *Session) resolveDelegateRestoreProfileRef(base *provider.Profile, profileID, model string) (*provider.Profile, error) {
	ref := profileID + "/" + model
	if s.resolveProfile != nil {
		resolved, err := s.resolveProfile(ref)
		if err != nil {
			return nil, err
		}
		if resolved == nil {
			return nil, fmt.Errorf("profile %q unavailable", ref)
		}
		if resolved.ID() != base.ID() {
			resolved = resolved.WithCommunicateOverridesFrom(base)
		}
		return resolved, nil
	}
	if profileID != base.ID() {
		return nil, fmt.Errorf("profile %q unavailable", ref)
	}
	return base.WithModel(model), nil
}

type probedSandboxHostFactsKey struct{}

// WithProbedSandboxHostFacts attaches full host facts already probed by the
// launcher to ctx so session initialization reuses them instead of probing the
// host again for CodeMode or delegate tool schemas. Callers must supply full
// probed HostFacts, never a partial policy projection.
// SessionConfig.testOnly.sandboxProber still takes precedence in tests.
func WithProbedSandboxHostFacts(ctx context.Context, facts sandbox.HostFacts) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, probedSandboxHostFactsKey{}, facts)
}

func probedSandboxHostFacts(ctx context.Context) (sandbox.HostFacts, bool) {
	if ctx == nil {
		return sandbox.HostFacts{}, false
	}
	facts, ok := ctx.Value(probedSandboxHostFactsKey{}).(sandbox.HostFacts)
	return facts, ok
}

// sandboxHostFactsCache memoizes the host-capability probe that backs
// re-resolving a resumed delegate's sandbox policy. RealProber.Probe forks ~3
// subprocesses (bwrap userns probe, bwrap --help, uname -r); a jobs listing /
// watch re-assesses every delegate record, so an un-memoized probe forks ~3N
// subprocesses per listing (worse when a wedged bwrap eats each 3s timeout).
// Host facts are constant for the process, so the probe runs once per session
// and is shared.
type sandboxHostFactsCache struct {
	once  sync.Once
	value sandbox.HostFacts
}

func (c *sandboxHostFactsCache) seed(facts sandbox.HostFacts, cfg SessionConfig) {
	c.once.Do(func() {
		c.value = facts
		c.value.SessionStateDir = cfg.StateDir
		c.value.AddSessionCredentialDirs(cfg.MCPOAuthStoreRoot, cfg.RendezvousDir)
	})
}

func (c *sandboxHostFactsCache) forEnv(env execenv.ExecutionEnvironment, cfg SessionConfig) sandbox.HostFacts {
	c.once.Do(func() {
		if cfg.testOnly.sandboxProber != nil {
			c.value = cfg.testOnly.sandboxProber.Probe()
		} else if facts, ok := probedSandboxHostFacts(cfg.LifetimeContext); ok {
			c.value = facts
		} else {
			// go is resolved on the PATH the environment gives spawned commands,
			// the PATH its LoginPATH holds, so the resolver and the session agree
			// on which go that is and no login shell is started to learn it.
			var prober sandbox.Prober = sandbox.RealProber{}
			if local, ok := env.(*execenv.LocalExecutionEnvironment); ok {
				prober = sandbox.RealProber{CommandPATH: local.LoginPATH}
			}
			c.value = prober.Probe()
		}
		c.value.SessionStateDir = cfg.StateDir
		c.value.AddSessionCredentialDirs(cfg.MCPOAuthStoreRoot, cfg.RendezvousDir)
	})
	return c.value
}

func validGrantRange(own int) string {
	if own <= 1 {
		return "0"
	}
	return fmt.Sprintf("0..%d", own-1)
}

func validateDelegateGrant(requested, own int) (bool, string) {
	return requested < own, validGrantRange(own)
}

// defaultDelegateGrant is the allowance a delegate receives when its creator
// names none: one level below the creator's own, so delegates delegate in
// turn by default and the chain still shortens to a leaf.
func defaultDelegateGrant(own int) int {
	return max(0, own-1)
}

// canGrantDelegation reports whether a session with this allowance can start
// a child that itself delegates. Only a positive allowance carries the
// delegation tools, and the grant rule's largest legal grant is
// defaultDelegateGrant, so that grant decides whether any legal grant is
// positive. Advertised capabilities derive from it, so a roster cannot claim
// what a spawn withholds.
func canGrantDelegation(own int) bool {
	return defaultDelegateGrant(own) > 0
}

func delegateStartFailed(err error) delegateResult {
	return delegateResult{
		Type:   jobstore.DelegateResourceType,
		Status: jobstore.StatusFailed,
		Reason: "start_failed",
		Err:    err,
	}
}

func sendMessageFailed(target string, err error) sendMessageResult {
	return sendMessageResult{
		Target: target,
		Err:    err,
	}
}

// descriptorWorktreeReport describes a delegate's lane. A running delegate can
// still write to it, so only a finished run's lane is reported unchanged.
func (s *Session) descriptorWorktreeReport(desc delegatestore.Descriptor, running bool) *delegateWorktreeReport {
	report := s.delegateWorktreeReport(desc.Isolation, desc.WorkingDir)
	if report != nil {
		report.Unchanged = report.Unchanged && !running
		report.DisposalHint = s.delegateDisposalHint(desc, filepath.Base(report.Path), report.Dirty, report.Unchanged)
	}
	return report
}

func (s *Session) delegateWorktreeReport(isolation, workingDir string) *delegateWorktreeReport {
	if s == nil || strings.TrimSpace(isolation) != "worktree" {
		return nil
	}
	lanePath := strings.TrimSpace(workingDir)
	if lanePath == "" {
		return nil
	}
	local, ok := s.currentEnv().(*execenv.LocalExecutionEnvironment)
	if !ok {
		return nil
	}
	controlEnv, mainRoot, done, ok := worktree.LaneControlEnv(local, s.currentStateDir(), lanePath)
	if !ok {
		return nil
	}
	defer done()
	if controlEnv.SandboxReRootError() != nil {
		return nil
	}
	if err := s.useDelegateWorktreeControlPolicy(controlEnv, mainRoot); err != nil {
		return nil
	}
	run := s.newWorktreeGitRunner(context.Background(), controlEnv)
	_, sidecar, err := worktree.LaneRecord(s.currentStateDir(), filepath.Base(lanePath), lanePath)
	if err != nil {
		return nil
	}
	headOut, err := run("-C", lanePath, "rev-parse", "HEAD")
	if err != nil {
		return nil
	}
	headSHA := strings.TrimSpace(headOut)
	if headSHA == "" {
		return nil
	}
	clean, _, err := worktree.CleanTree(run, lanePath)
	if err != nil {
		return nil
	}
	ahead, branchCounted, ok := worktree.AheadCount(run, lanePath, sidecar.BaseSHA, sidecar.BranchOrName())
	if !ok {
		return nil
	}
	return &delegateWorktreeReport{
		Path: lanePath, Branch: sidecar.Branch, HeadSHA: headSHA, Ahead: ahead, Dirty: !clean, Unchanged: clean && branchCounted && ahead == 0,
	}
}

// saveIgnoredFilesClause is the parent's half of a delegate naming ignored
// files to keep: disposal deletes them with the folder.
const saveIgnoredFilesClause = " First copy out any ignored file the delegate asked you to keep."

func (s *Session) delegateDisposalHint(desc delegatestore.Descriptor, delegateID string, dirty, unchanged bool) string {
	if s == nil || !worktree.IsDelegateID(delegateID) {
		return ""
	}
	if desc.ParentDelegateID != "" {
		controller := s.delegateController
		if controller == nil || !controller.delegateOwnerCanInstructTool(s, desc, "manage_worktree") {
			return ""
		}
	} else if delegateCreatorSessionID(desc.VisibleSessionID, desc.OwnerSessionID) != s.id || !s.canInstructTool("manage_worktree") {
		return ""
	}
	if dirty {
		return fmt.Sprintf("Inspect or resume this delegate before disposal; manage_worktree op=dispose id=%s refuses dirty worktrees, and force_dirty discards uncommitted changes.", delegateID) + saveIgnoredFilesClause
	}
	if unchanged {
		return fmt.Sprintf("This delegate's worktree is unchanged. Once it needs no follow-up, dispose it: manage_worktree op=dispose id=%s. Disposal permanently ends the delegate.", delegateID) + saveIgnoredFilesClause
	}
	return fmt.Sprintf("Once this delegate needs no follow-up, dispose its worktree: manage_worktree op=dispose id=%s. Add keep_branch=true to keep unmerged commits on its branch. Disposal permanently ends the delegate.", delegateID) + saveIgnoredFilesClause
}

func (s *Session) useDelegateWorktreeControlPolicy(env *execenv.LocalExecutionEnvironment, mainRoot string) error {
	if delegateWorktreeControlPolicy != nil {
		return delegateWorktreeControlPolicy(env, mainRoot)
	}
	return env.UseControlPolicy(mainRoot)
}

// ReapSessionBackgroundJobs ends the process groups of the background shell jobs
// that a daemon left running when it died without teardown (SIGKILL, crash, OOM:
// #4843). A background job outlives a turn but not its Evener session; the
// daemon's own teardown covers a clean exit, and this covers the exits that skip
// it.
//
// It covers sessionID's own journal and the journals of the delegate sessions
// under it: a job's start event is forwarded only to the immediate parent, so a
// nested delegate's record sits in its parent's journal rather than the root's,
// and a delegate's own journal holds it too. skip names a session whose jobs are
// not this call's to reap — a daemon has taken that session back — and nil reaps
// every session named.
//
// Only a running background record with a recorded group is a candidate, and a
// group is signaled only while its leader's start time still matches the record,
// so a recycled pid/pgid is never signaled. A detached command leaves no job
// record at all (it runs outside Evener's process set), so it is never reaped
// here. A journal with nothing decodable reaps nothing.
//
// Best-effort by design: recovery must not fail on cleanup. Safe to run more
// than once — a second pass finds the group's identity gone.
func ReapSessionBackgroundJobs(stateDir, sessionID string, skip func(sessionID string) bool) int {
	reaped := 0
	for _, id := range sessionSubtreeJournals(stateDir, sessionID) {
		if skip != nil && skip(id) {
			continue
		}
		reaped += reapBackgroundJournal(stateDir, id)
	}
	return reaped
}

// sessionSubtreeJournals names sessionID and the delegate sessions owned under
// it. The journal is the only parentage record that survives a crash, and a
// missing one simply means the session has no delegates.
func sessionSubtreeJournals(stateDir, sessionID string) []string {
	ids := []string{sessionID}
	descendants, err := SessionOwnedDelegateIDs(context.Background(), stateDir, sessionID)
	if err != nil {
		return ids
	}
	return append(ids, descendants...)
}

// reapBackgroundJournal reaps one session's surviving groups.
func reapBackgroundJournal(stateDir, sessionID string) int {
	// ReadEvents returns the events it decoded alongside a corruption error: a
	// damaged journal still states true things in its valid prefix, and a running
	// background record there names a group to reap. Only a journal with nothing
	// decodable names none.
	events, _ := jobstore.ReadEvents(filepath.Join(jobsDir(stateDir, sessionID), "jobs.jsonl"))
	reaped := 0
	for _, rec := range jobstore.Fold(events) {
		if job.ReapBackgroundProcessGroup(rec) {
			reaped++
		}
	}
	return reaped
}

const (
	defaultJobListLimit         = jobview.DefaultListLimit
	minJobBlockTimeoutMS        = jobview.MinBlockTimeoutMS
	maxJobBlockTimeoutMS        = jobview.MaxBlockTimeoutMS
	jobToolResultDefaultMaxChar = delegatetree.ToolResultDefaultMaxChars
	jobToolResultMinJSONChars   = delegatetree.ToolResultMinJSONChars
	jobPhaseAwaitingModel       = "awaiting_model"
	jobPhaseModelStreaming      = "model_streaming"
	jobPhaseModelRetrying       = "model_retrying"
	jobPhaseToolRunning         = "tool_running"
)

// TurnSlotOccupancy is the live occupancy snapshot surfaced in job_list and
// DetailedStatus while any delegate-turn slot is held.
type TurnSlotOccupancy = delegatetree.TurnSlotOccupancy

type (
	turnSlotOccupancy    = delegatetree.TurnSlotOccupancy
	jobListEntry         = delegatetree.JobListEntry
	jobStopResult        = delegatetree.JobStopResult
	delegateStatusResult = delegatetree.DelegateStatusResult
	delegateSendResult   = delegatetree.DelegateSendResult
)

var (
	clampJobBlockTimeout   = jobview.ClampBlockTimeout
	jobStatusArrayArg      = jobview.StatusArrayArg
	jobTypeArrayArg        = jobview.TypeArrayArg
	formatDelegateSend     = delegatetree.FormatDelegateSend
	validateDelegateLabel  = delegatetree.ValidateLabel
	decodeDelegateArgs     = delegatetree.DecodeArgs
	normalizeDelegateArgs  = delegatetree.NormalizeArgs
	errHubWatchUnavailable = watch.ErrHubUnavailable
)

func sessionJobManager(s *Session) (*jobManager, error) {
	if s == nil || s.jobManager == nil {
		return nil, errors.New("job manager is not available")
	}
	return s.jobManager, nil
}

func sessionRunningJobIDs(s *Session) []string {
	jm, err := sessionJobManager(s)
	if err != nil {
		return nil
	}
	recs := jm.listing().List(jobview.Filter{Status: jobstore.StatusRunning})
	if len(recs) == 0 {
		return nil
	}
	ids := make([]string, 0, len(recs))
	for _, rec := range recs {
		ids = append(ids, rec.JobID)
	}
	return ids
}

func sessionRunningWorkIDs(s *Session) []string {
	ids := sessionRunningJobIDs(s)
	ids = append(ids, s.runningDetachedProcessIDs()...)
	for _, row := range delegateRowsForSession(s, false) {
		if row.snapshot.lifecycle == delegateLifecycleRunning {
			ids = append(ids, "delegate "+row.snapshot.id)
		}
	}
	return ids
}

func (s *Session) recordDetachedProcess(process execenv.DetachedProcess) {
	if s == nil || process.PID <= 0 || process.Done == nil {
		return
	}
	s.mu.Lock()
	s.detachedProcesses = append(s.detachedProcesses, sessionDetachedProcess{pid: process.PID, done: process.Done})
	s.mu.Unlock()
}

func (s *Session) runningDetachedProcessIDs() []string {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	alive := s.detachedProcesses[:0]
	ids := make([]string, 0, len(s.detachedProcesses))
	for _, process := range s.detachedProcesses {
		select {
		case <-process.done:
			continue
		default:
			alive = append(alive, process)
			ids = append(ids, fmt.Sprintf("detached process (pid %d)", process.pid))
		}
	}
	s.detachedProcesses = alive
	return ids
}

func (jm *jobManager) consumeTerminalJobNotification(readerID string, rec *jobstore.JobRecord) (markErr, forwardErr error) {
	if jm == nil || rec == nil || rec.TerminalGen == "" {
		return nil, nil
	}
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
	if err := jm.forwardSnapshot(consumed); err != nil {
		return nil, err
	}
	return nil, nil
}

func turnSlotOccupancyOf(s *Session) *turnSlotOccupancy {
	if s == nil {
		return nil
	}
	var total, jobs, limit int64
	if s.delegateController != nil {
		total, limit = s.delegateController.admittedTurns()
		jobs = total
	} else {
		limit = int64(s.cfg.MaxConcurrentDelegateTurns)
		if limit <= 0 {
			limit = defaultMaxConcurrentDelegateTurns
		}
	}
	var drives int64
	if s.delegateController != nil {
		drives = s.delegateController.admittedDrives()
	}
	if s.driveCounter != nil {
		legacyDrives, _ := s.driveCounter.Occupancy()
		drives += legacyDrives
	}
	if total == 0 && drives == 0 {
		return nil
	}
	return &turnSlotOccupancy{InUse: total, Cap: limit, Jobs: jobs, Drives: drives}
}

type delegateVisibleRow struct {
	snapshot delegateSnapshot
	depth    int
}

func delegateTreeRowFromSnapshot(snapshot delegateSnapshot, depth int) delegatetree.DelegateRow {
	return delegatetree.DelegateRow{
		ID:                 snapshot.id,
		ParentID:           snapshot.parentID,
		Depth:              depth,
		Descriptor:         snapshot.descriptor,
		Lifecycle:          snapshot.lifecycle,
		Phase:              snapshot.phase,
		CurrentRunOpen:     snapshot.currentRunOpen,
		RunStartedAt:       snapshot.runStartedAt,
		LatestActivityAt:   snapshot.latestActivityAt,
		Resumable:          snapshot.resumable,
		NeedsAttention:     snapshot.needsAttention,
		NotResumableReason: snapshot.notResumableReason,
		TranscriptRef:      snapshot.transcriptRef,
		ActivityReports:    snapshot.activityReports,
		LastOutcome:        snapshot.lastOutcome,
		LatestPacket:       snapshot.latestPacket,
	}
}

func delegateRowsForSession(s *Session, includeDescendants bool) []delegateVisibleRow {
	if s == nil || s.delegateController == nil {
		return nil
	}
	snapshots := s.delegateController.Snapshot().rows
	byID := make(map[string]delegateSnapshot, len(snapshots))
	for _, snapshot := range snapshots {
		byID[snapshot.id] = snapshot
	}
	depths := make(map[string]int)
	for _, snapshot := range snapshots {
		if !delegateRowVisibleTo(s, snapshot.parentID, snapshot.descriptor.OwnerSessionID, snapshot.descriptor.VisibleSessionID) {
			continue
		}
		depths[snapshot.id] = 0
	}
	if includeDescendants {
		for changed := true; changed; {
			changed = false
			for _, snapshot := range snapshots {
				if _, known := depths[snapshot.id]; known {
					continue
				}
				parentDepth, parentVisible := depths[snapshot.parentID]
				if !parentVisible {
					continue
				}
				depths[snapshot.id] = parentDepth + 1
				changed = true
			}
		}
	}
	rows := make([]delegateVisibleRow, 0, len(depths))
	for id, depth := range depths {
		rows = append(rows, delegateVisibleRow{snapshot: byID[id], depth: depth})
	}
	slices.SortFunc(rows, func(a, b delegateVisibleRow) int { return cmp.Compare(a.snapshot.id, b.snapshot.id) })
	return rows
}

func projectJobRecordForViewer(viewer, assessor *Session, rec *jobstore.JobRecord) jobListEntry {
	now := time.Now()
	if viewer != nil && viewer.clock != nil {
		now = viewer.clock.Now()
	}
	if assessor != nil && assessor.jobManager != nil {
		now = assessor.jobManager.now()
	}
	return delegatetree.ProjectJobRecordAt(rec, now)
}

func jobListOutputMaxChars(reg *tool.Registry) int {
	return delegatetree.JobListOutputMaxChars(reg)
}

func jobToolResultMaxChars(reg *tool.Registry, name string) int {
	return delegatetree.JobToolResultMaxChars(reg, name)
}

func enforceJobToolJSONLimits(reg *tool.Registry) {
	delegatetree.EnforceJobToolJSONLimits(reg)
}

func projectDelegateStatus(now time.Time, snapshot delegateSnapshot, nameMap ...map[string]string) delegateStatusResult {
	return delegatetree.ProjectDelegateStatus(now, delegateTreeRowFromSnapshot(snapshot, 0), nameMap...)
}

func marshalDelegateSendResult(res sendMessageResult, maxChars int, nameMap ...map[string]string) (any, error) {
	_ = maxChars
	out := delegateSendResultFrom(res, nameMap...)
	return tool.StateResult{
		Output:  formatDelegateSend(out),
		State:   out,
		IsError: res.Status == jobstore.StatusFailed,
	}, nil
}

func delegateSendResultFrom(res sendMessageResult, nameMap ...map[string]string) delegateSendResult {
	tools := append([]string(nil), res.Tools...)
	if len(nameMap) > 0 && nameMap[0] != nil {
		tools = toolcatalog.ProviderVisibleNames(tools, nameMap[0])
	}
	out := delegateSendResult{
		DelegateID:          res.DelegateID,
		Type:                res.Type,
		Status:              string(res.Status),
		Reason:              jobview.OptionalString(res.Reason),
		ExhaustionBudget:    res.ExhaustionBudget,
		ExhaustionLimit:     res.ExhaustionLimit,
		Resumable:           res.Resumable,
		RunningInBackground: res.RunningInBackground,
		TimedOut:            res.TimedOut,
		Action:              res.Action,
		TranscriptRef:       res.TranscriptRef,
		Warnings:            append([]string(nil), res.Warnings...),
		Task:                res.Task,
		Description:         res.Description,
		AgentType:           res.AgentType,
		Tools:               tools,
		RequestedModel:      res.RequestedModel,
		ResolvedProfileID:   res.ResolvedProfileID,
		ResolvedModel:       res.ResolvedModel,
		Name:                res.Name,
		ReasoningEffort:     res.ReasoningEffort,
		RunStartedAt:        res.RunStartedAt,
		RunEndedAt:          res.RunEndedAt,
		LatestActivityAt:    res.LatestActivityAt,
		CumulativeUsage:     res.CumulativeUsage,
		Worktree:            res.Worktree,
	}
	if !res.RunningInBackground || res.TimedOut {
		out.Output = &res.Output
		out.Truncated = &res.Truncated
	}
	if res.StructuredResult != nil || res.StructuredResultValidSet {
		valid := res.StructuredResultValid
		out.StructuredResult = res.StructuredResult
		out.StructuredResultValid = &valid
		out.StructuredResultReason = res.StructuredResultReason
	}
	for _, packet := range res.Earlier {
		earlier := sendMessageResult{DelegateID: res.DelegateID, Type: res.Type, TranscriptRef: res.TranscriptRef}
		if packet.Kind == delegatestore.PacketUpdate {
			earlier.Action = "update"
			message, err := delegateUpdateMessage(packet)
			if err != nil {
				message = err.Error()
			}
			earlier.Output = message
		} else {
			completeDelegateSendResult(&earlier, packet, nameMap...)
		}
		out.EarlierResults = append(out.EarlierResults, delegateSendResultFrom(earlier, nameMap...))
	}
	return out
}

// jobStatusPollState is the state a running target's job_status result reports
// apart from its ever-advancing clocks, or "" when the target is not running
// (a finished target is always worth reading).
func jobStatusPollState(state any) string {
	switch st := state.(type) {
	case jobview.JobStatus:
		return supervision.JobStatusPollState(st.Status, st.Phase, st.RunningForMS)
	case delegateStatusResult:
		return supervision.DelegateStatusPollState(st.Status, st.Phase, st.NeedsAttention, st.ActivityReports, st.RunningForMS)
	}
	return ""
}

// StopJobForManager delegates to the ordinary human job_stop owner. The
// preflight prevents a refused terminal or unknown target from stopping its
// children before the owner can report the refusal.
func (s *Session) StopJobForManager(ctx context.Context, params appwire.SessionJobStopParams) (appwire.SessionJobStopResponse, error) {
	if !strings.HasPrefix(params.JobID, "job_") || params.MaxWaitMS < 0 {
		return appwire.SessionJobStopResponse{}, appwire.InvalidParams("job stop requires a job_ target and non-negative maxWaitMs")
	}
	_, record, err := s.nestedOrLocalJobManager(params.JobID)
	if err != nil {
		return appwire.SessionJobStopResponse{}, err
	}
	if record == nil || record.Status.IsTerminal() {
		return appwire.SessionJobStopResponse{}, appwire.InvalidParams("job is already terminal")
	}
	args := map[string]any{"job_id": params.JobID, "include_children": params.IncludeChildren, "max_wait_ms": params.MaxWaitMS}
	result, err := jobStopTool(ctx, s, args, 0)
	if err != nil {
		return appwire.SessionJobStopResponse{}, err
	}
	state := result.(tool.StateResult).State.(jobStopResult)
	return appwire.SessionJobStopResponse{JobID: state.JobID, Status: state.Status, Outcome: state.Outcome}, nil
}

// StopOwnedDelegateForManager uses the human job_stop dlg_ route, not the
// distinct single-run DelegateStopParams RPC.
func (s *Session) StopOwnedDelegateForManager(ctx context.Context, params appwire.SessionOwnedDelegateStopParams) (appwire.SessionJobStopResponse, error) {
	if !strings.HasPrefix(params.DelegateID, "dlg_") || params.MaxWaitMS < 0 {
		return appwire.SessionJobStopResponse{}, appwire.InvalidParams("owned delegate stop requires a dlg_ target and non-negative maxWaitMs")
	}
	if controller := s.delegateController; controller != nil {
		controller.mu.Lock()
		members := controller.subtreeMembersLocked(params.DelegateID)
		settled := !controller.runtimeReclamationIntersectsProcessWorkLocked(members)
		for id := range members {
			aggregate := controller.durable[id]
			if aggregate == nil || aggregate.CurrentRunOpen || aggregate.PendingStopSeq != 0 {
				settled = false
				break
			}
		}
		var status string
		if settled {
			// A closed generation can still own shell receipts after exhaustion.
			// Only a work-free subtree may bypass the shared human stop owner.
			status = string(controller.captureDelegateSnapshotLocked(params.DelegateID).lifecycle)
		}
		controller.mu.Unlock()
		if settled {
			return appwire.SessionJobStopResponse{JobID: params.DelegateID, Status: status, Outcome: "already_stopped"}, nil
		}
	}
	result, err := jobStopTool(ctx, s, map[string]any{"job_id": params.DelegateID, "max_wait_ms": params.MaxWaitMS}, 0)
	if err != nil {
		return appwire.SessionJobStopResponse{}, err
	}
	state := result.(tool.StateResult).State.(jobStopResult)
	return appwire.SessionJobStopResponse{JobID: state.JobID, Status: state.Status, Outcome: state.Outcome}, nil
}

// flushLiveJobOutput publishes the output metadata of a job this process is
// still running. Path readers clamp to the published window, so the publish is
// what makes bytes appended since the last barrier visible to them. The job ID
// encodes its owner, and watchHolderSessions names every live session in this
// process (the root, delegates, and their descendants), so one lookup covers a
// reader in this session, a delegate, or an ancestor. A saved or out-of-process
// job has no live holder and keeps the sidecar it has.
func (s *Session) flushLiveJobOutput(jobID string) error {
	holder := s.jobOwnerSession(jobID)
	if holder == nil || holder.jobManager == nil {
		return nil
	}
	return holder.jobManager.flushLiveJobOutput(jobID)
}

// jobOwnerSession finds the live session a job ID's encoded owner names, when
// that session is in this process's session tree. It covers reads in either
// direction: a delegate reading its root's job, or a session reading another
// live delegate's job. An unencoded ID or an owner outside the live tree names
// no running store.
func (s *Session) jobOwnerSession(jobID string) *Session {
	encoded := jobview.EncodedJobOwner(jobID)
	if encoded == "" {
		return nil
	}
	for _, holder := range s.watchHolderSessions() {
		if holder.id == encoded {
			return holder
		}
	}
	return nil
}
