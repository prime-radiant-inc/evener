package jobmgr

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/clock"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/locktrace"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/appwire"
)

// TestHooks holds production-nil deterministic seams and fault interceptors.
// Passing a zero TestHooks{} clears every seam and restores base collaborators.
type TestHooks struct {
	ShellBeforeWaitTimeoutDecision  func(*atomic.Bool)
	ShellBeforeBlockTimeoutDecision func(*atomic.Bool)
	AfterNotifyPendingAppend        func(jobID string)
	AfterStableAttentionArm         func(jobID string)
	AfterRematerializeDurableLoad   func()
	StopReceiptBeforeWait           func(jobID string)
	StopReceiptsAfterCapture        func()
	AfterHubWatchDetach             func()
	BeforeTerminalWatchSend         func()
	TerminalSendRetryDelay          time.Duration
	WatchReceiptBoundary            func()
	StableWatchArmFailure           func(attentionID string) error

	// Optional collaborator overrides (restored when SetTestHooks(TestHooks{}) runs).
	Clock             clock.Clock
	Now               func() time.Time
	WrapAppendEvent   func(next func(jobstore.Event) error) func(jobstore.Event) error
	WrapAppendEvents  func(next func([]jobstore.Event) error) func([]jobstore.Event) error
	WrapEnqueue       func(next func(delivery.JobNotification)) func(delivery.JobNotification)
	WrapForward       func(next func(jobstore.Event) error) func(jobstore.Event) error
	WrapConsume       func(next func(string)) func(string)
	Wake              func()
	NewJobID          func(string) (string, error)
	CreateOutput      OutputStoreOpener
	NotifySystem      func(receiverSessionID, message string) bool
	EmitWatchActivity func(ctx context.Context, receiver string) bool
	HoldWake          func() func()
}

func (h TestHooks) isEmpty() bool {
	return h.ShellBeforeWaitTimeoutDecision == nil &&
		h.ShellBeforeBlockTimeoutDecision == nil &&
		h.AfterNotifyPendingAppend == nil &&
		h.AfterStableAttentionArm == nil &&
		h.AfterRematerializeDurableLoad == nil &&
		h.StopReceiptBeforeWait == nil &&
		h.StopReceiptsAfterCapture == nil &&
		h.AfterHubWatchDetach == nil &&
		h.BeforeTerminalWatchSend == nil &&
		h.TerminalSendRetryDelay == 0 &&
		h.WatchReceiptBoundary == nil &&
		h.StableWatchArmFailure == nil &&
		h.Clock == nil &&
		h.Now == nil &&
		h.WrapAppendEvent == nil &&
		h.WrapAppendEvents == nil &&
		h.WrapEnqueue == nil &&
		h.WrapForward == nil &&
		h.WrapConsume == nil &&
		h.Wake == nil &&
		h.NewJobID == nil &&
		h.CreateOutput == nil &&
		h.NotifySystem == nil &&
		h.EmitWatchActivity == nil &&
		h.HoldWake == nil
}

// SetTestHooks applies non-nil seams from h to jm; passing zero TestHooks{}
// clears all seams. Intended exclusively for tests.
func (jm *Manager) SetTestHooks(h TestHooks) {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	if h.isEmpty() {
		jm.shellBeforeWaitTimeoutDecision = nil
		jm.shellBeforeBlockTimeoutDecision = nil
		jm.testOnlyAfterNotifyPendingAppend = nil
		jm.testOnlyAfterStableAttentionArm = nil
		jm.testOnlyAfterRematerializeDurableLoad = nil
		jm.stopReceiptBeforeWait = nil
		jm.stopReceiptsAfterCapture = nil
		jm.testOnlyAfterHubWatchDetach = nil
		jm.testOnlyBeforeTerminalWatchSend = nil
		jm.testOnlyTerminalSendRetryDelay = 0
		jm.watchReceiptBoundary = nil
		jm.stableWatchArmFailure = nil
		return
	}
	if h.ShellBeforeWaitTimeoutDecision != nil {
		jm.shellBeforeWaitTimeoutDecision = h.ShellBeforeWaitTimeoutDecision
	}
	if h.ShellBeforeBlockTimeoutDecision != nil {
		jm.shellBeforeBlockTimeoutDecision = h.ShellBeforeBlockTimeoutDecision
	}
	if h.AfterNotifyPendingAppend != nil {
		jm.testOnlyAfterNotifyPendingAppend = h.AfterNotifyPendingAppend
	}
	if h.AfterStableAttentionArm != nil {
		jm.testOnlyAfterStableAttentionArm = h.AfterStableAttentionArm
	}
	if h.AfterRematerializeDurableLoad != nil {
		jm.testOnlyAfterRematerializeDurableLoad = h.AfterRematerializeDurableLoad
	}
	if h.StopReceiptBeforeWait != nil {
		jm.stopReceiptBeforeWait = h.StopReceiptBeforeWait
	}
	if h.StopReceiptsAfterCapture != nil {
		jm.stopReceiptsAfterCapture = h.StopReceiptsAfterCapture
	}
	if h.AfterHubWatchDetach != nil {
		jm.testOnlyAfterHubWatchDetach = h.AfterHubWatchDetach
	}
	if h.BeforeTerminalWatchSend != nil {
		jm.testOnlyBeforeTerminalWatchSend = h.BeforeTerminalWatchSend
	}
	if h.TerminalSendRetryDelay != 0 {
		jm.testOnlyTerminalSendRetryDelay = h.TerminalSendRetryDelay
	}
	if h.WatchReceiptBoundary != nil {
		jm.watchReceiptBoundary = h.WatchReceiptBoundary
	}
	if h.StableWatchArmFailure != nil {
		jm.stableWatchArmFailure = h.StableWatchArmFailure
	}
	if h.Clock != nil {
		jm.clock = h.Clock
	}
	if h.Now != nil {
		jm.now = h.Now
	}
	if h.WrapAppendEvent != nil {
		jm.appendEvent = h.WrapAppendEvent(jm.appendEvent)
	}
	if h.WrapAppendEvents != nil {
		jm.appendEvents = h.WrapAppendEvents(jm.appendEvents)
	}
	if h.WrapEnqueue != nil {
		jm.enqueue = h.WrapEnqueue(jm.enqueue)
	}
	if h.WrapForward != nil {
		jm.forward = h.WrapForward(jm.forward)
	}
	if h.WrapConsume != nil {
		jm.consume = h.WrapConsume(jm.consume)
	}
	if h.Wake != nil {
		jm.wake = h.Wake
	}
	if h.NewJobID != nil {
		jm.newJobID = h.NewJobID
	}
	if h.CreateOutput != nil {
		jm.createOutput = h.CreateOutput
	}
	if h.NotifySystem != nil {
		jm.notifySystem = h.NotifySystem
	}
	if h.EmitWatchActivity != nil {
		jm.emitWatchActivity = h.EmitWatchActivity
	}
	if h.HoldWake != nil {
		jm.holdWake = h.HoldWake
	}
}

// TestRosterWatchState is a detached view of a hub roster watch's cursor state.
type TestRosterWatchState struct {
	WatchID       string
	Bound         bool
	NeedsResync   bool
	Revision      uint64
	BaselineNil   bool
	BaselineCount int
	Baseline      map[string]appwire.AttentionEntry
	HasConsumer   bool
	ConsumerDone  <-chan struct{}
}

// TestHubWatchState is a detached view of a hub watch's state.
type TestHubWatchState struct {
	WatchID    string
	Ref        string
	TurnBound  bool
	TurnID     string
	Suspended  bool
	SeenCount  int
	Completion bool
	Events     []string
}

// TestSnapshot is a detached, lock-free view of Manager runtime state for tests.
type TestSnapshot struct {
	RunCount             int
	Runs                 map[string]*job.Run
	WatchCount           int
	DetachedWatchCount   int
	WatchHistoryLen      int
	WatchHistoryIDs      []string
	Watches              map[string]watch.Snapshot
	RosterStates         map[string]TestRosterWatchState
	HubStates            map[string]TestHubWatchState
	WatchesLostAtRestore int
	NoticesInFlight      int
	HasReceipts          bool
	HasPendingRetries    bool
	FinishingChans       []<-chan struct{}
	Closing              bool
	CloseGrace           time.Duration
}

// TestSnapshot captures a detached point-in-time snapshot under jm.mu.
func (jm *Manager) TestSnapshot() TestSnapshot {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	runs := make(map[string]*job.Run, jm.runs.Len())
	for id, r := range jm.runs.All() {
		runs[id] = r
	}
	watches := make(map[string]watch.Snapshot, jm.watches.Len())
	rosters := make(map[string]TestRosterWatchState)
	hubs := make(map[string]TestHubWatchState)
	for cfg := range jm.watches.Values() {
		watches[cfg.watchID] = snapshotWatchConfigForProjection(cfg)
		if cfg.hubRef != "" {
			hubs[cfg.watchID] = TestHubWatchState{
				WatchID:    cfg.watchID,
				Ref:        cfg.hubRef,
				TurnBound:  cfg.hubTurnBound,
				TurnID:     cfg.hubTurnID,
				Suspended:  cfg.hubSuspended,
				SeenCount:  len(cfg.hubSeen),
				Completion: cfg.hubCompletion,
				Events:     append([]string(nil), cfg.events...),
			}
		}
		if cfg.hubRef == HubRosterWatchKey {
			var baseline map[string]appwire.AttentionEntry
			if cfg.rosterBaseline != nil {
				baseline = make(map[string]appwire.AttentionEntry, len(cfg.rosterBaseline))
				for k, v := range cfg.rosterBaseline {
					baseline[k] = v
				}
			}
			rosters[cfg.watchID] = TestRosterWatchState{
				WatchID:       cfg.watchID,
				Bound:         cfg.rosterBound,
				NeedsResync:   cfg.rosterNeedsResync,
				Revision:      cfg.rosterRevision,
				BaselineNil:   cfg.rosterBaseline == nil,
				BaselineCount: len(cfg.rosterBaseline),
				Baseline:      baseline,
				HasConsumer:   cfg.rosterConsumerDone != nil,
				ConsumerDone:  cfg.rosterConsumerDone,
			}
		}
	}
	histIDs := make([]string, len(jm.watchHistory))
	for i, h := range jm.watchHistory {
		histIDs[i] = h.id
	}
	var finishing []<-chan struct{}
	for done := range jm.runs.Finishing() {
		finishing = append(finishing, done)
	}
	return TestSnapshot{
		RunCount:             len(runs),
		Runs:                 runs,
		WatchCount:           jm.watches.Len(),
		DetachedWatchCount:   jm.watches.LenDetached(),
		WatchHistoryLen:      len(jm.watchHistory),
		WatchHistoryIDs:      histIDs,
		Watches:              watches,
		RosterStates:         rosters,
		HubStates:            hubs,
		WatchesLostAtRestore: len(jm.watchesLostAtRestore),
		NoticesInFlight:      jm.noticesInFlight,
		HasReceipts:          jm.watchSends.HasReceipts(),
		HasPendingRetries:    jm.watchSends.HasPendingRetries(),
		FinishingChans:       finishing,
		Closing:              jm.closing,
		CloseGrace:           jm.closeGrace,
	}
}

// TestHasStableWatchReceipt reports whether deliveryID holds an unreleased receipt.
func (jm *Manager) TestHasStableWatchReceipt(deliveryID string) bool {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	return jm.watchSends.Receipt(deliveryID) != nil
}

// TestWatchSendDelivered reports whether deliveryID has been durably delivered.
func (jm *Manager) TestWatchSendDelivered(deliveryID string) bool {
	return jm.watchSendDelivered(deliveryID)
}

// TestStageRun puts or removes a synthetic run in the live registry.
func (jm *Manager) TestStageRun(run *job.Run) {
	jm.mu.Lock()
	jm.runs.Put(run)
	jm.mu.Unlock()
}

// TestRemoveRun removes a synthetic run from the live registry.
func (jm *Manager) TestRemoveRun(jobID string) {
	jm.mu.Lock()
	jm.runs.Remove(jobID)
	jm.mu.Unlock()
}

// TestSeedWatch installs a minimal synthetic live watch row for projection tests.
func (jm *Manager) TestSeedWatch(watchID, visibleSessionID, sourcePublic, target, receiverSessionID string, createdAt time.Time) {
	jm.TestSeedWatchForDelegate(watchID, visibleSessionID, sourcePublic, target, receiverSessionID, "", createdAt)
}

// TestSeedWatchForDelegate installs a minimal synthetic live watch row with an
// optional receiver delegate ID.
func (jm *Manager) TestSeedWatchForDelegate(watchID, visibleSessionID, sourcePublic, target, receiverSessionID, receiverDelegateID string, createdAt time.Time) {
	var send *watch.Send
	if receiverDelegateID != "" {
		send = &watch.Send{To: watch.StableReceiverTarget}
	}
	jm.mu.Lock()
	jm.watches.Put(
		watchKey{VisibleSessionID: visibleSessionID, Target: target, ReceiverSessionID: receiverSessionID, ReceiverDelegateID: receiverDelegateID},
		&watchConfig{
			watchID:            watchID,
			sourcePublic:       sourcePublic,
			target:             target,
			send:               send,
			receiverSessionID:  receiverSessionID,
			receiverDelegateID: receiverDelegateID,
			createdAt:          createdAt,
		},
	)
	jm.mu.Unlock()
}

// TestWatchHistoryEntry is a value carrier for seeding ended-watch history in tests.
type TestWatchHistoryEntry struct {
	ID                 string
	Source             string
	Target             string
	ReceiverSessionID  string
	ReceiverDelegateID string
	EndReason          string
	EndedAt            time.Time
}

// TestSeedWatchHistory appends synthetic ended-watch history entries under mu.
func (jm *Manager) TestSeedWatchHistory(entries ...TestWatchHistoryEntry) {
	jm.mu.Lock()
	for _, e := range entries {
		jm.watchHistory = append(jm.watchHistory, watchHistoryEntry{
			id:                 e.ID,
			source:             e.Source,
			target:             e.Target,
			receiverSessionID:  e.ReceiverSessionID,
			receiverDelegateID: e.ReceiverDelegateID,
			endReason:          e.EndReason,
			endedAt:            e.EndedAt,
		})
	}
	jm.mu.Unlock()
}

// TestSetParentJobID sets the parent job ID under mu for legacy child-job tests.
func (jm *Manager) TestSetParentJobID(jobID string) {
	jm.mu.Lock()
	jm.parentJobID = jobID
	jm.mu.Unlock()
}

// TestSetWatchesLostAtRestore replaces the restore-lost watch records for tests.
func (jm *Manager) TestSetWatchesLostAtRestore(records []*jobstore.WatchRecord) {
	jm.watchesLostAtRestore = records
}

// TestDeliverPendingWatchSend invokes deliverPendingWatchSend for a live watch
// ID and pending state; used only by mixed delegate-controller race tests.
func (jm *Manager) TestDeliverPendingWatchSend(watchID string, state jobstore.WatchSendState, ensurePending bool) (bool, error) {
	jm.mu.Lock()
	_, cfg, ok := jm.watchConfigByIDLocked(watchID)
	jm.mu.Unlock()
	if !ok {
		return false, nil
	}
	return jm.deliverPendingWatchSend(cfg, state, ensurePending)
}

// TestDeliverStableWatchSend invokes deliverStableWatchSend for a live watch ID
// and pending state; used only by mixed delegate-controller race tests.
func (jm *Manager) TestDeliverStableWatchSend(watchID string, state jobstore.WatchSendState) (bool, error) {
	jm.mu.Lock()
	_, cfg, ok := jm.watchConfigByIDLocked(watchID)
	jm.mu.Unlock()
	if !ok {
		return false, nil
	}
	return jm.deliverStableWatchSend(cfg, state)
}

// TestReleaseStableWatchReceipt releases a retained stable watch receipt in tests.
func (jm *Manager) TestReleaseStableWatchReceipt(deliveryID string) {
	jm.releaseStableWatchReceipt(deliveryID)
}

// TestWatchSendTranscribed reports whether deliveryID has been transcribed.
func (jm *Manager) TestWatchSendTranscribed(deliveryID string) bool {
	return jm.watchSendTranscribed(deliveryID)
}

// TestClaimWatchSendDelivery claims deliveryID for the calling test executor.
func (jm *Manager) TestClaimWatchSendDelivery(deliveryID string) bool {
	return jm.claimWatchSendDelivery(deliveryID)
}

// TestReleaseWatchSendDeliveryClaim releases a claimed deliveryID in tests.
func (jm *Manager) TestReleaseWatchSendDeliveryClaim(deliveryID string) {
	jm.releaseWatchSendDeliveryClaim(deliveryID)
}

// TestInstallWatchBelowValidation installs a watch config directly without
// request validation, returning its watchID. Used only by mixed tests exercising
// feedback/delivery mechanics that ConfigureWatch now refuses.
func (jm *Manager) TestInstallWatchBelowValidation(a watch.Request) (string, error) {
	cfg, err := newWatchConfig(a, jm.Now(), "")
	if err != nil {
		return "", err
	}
	key := watchKey{
		VisibleSessionID:   jm.sessionID,
		Target:             cfg.target,
		SendTo:             watchSendTo(cfg),
		ReceiverSessionID:  cfg.receiverSessionID,
		ReceiverDelegateID: cfg.receiverDelegateID,
	}
	jm.mu.Lock()
	jm.watches.Put(key, cfg)
	jm.mu.Unlock()
	return cfg.watchID, nil
}

// TestSettleWatchSendDelivered acknowledges deliveryID for watchID in tests.
func (jm *Manager) TestSettleWatchSendDelivered(watchID string, state jobstore.WatchSendState) error {
	jm.mu.Lock()
	_, cfg, ok := jm.watchConfigByIDLocked(watchID)
	jm.mu.Unlock()
	if !ok {
		return nil
	}
	return jm.settleWatchSendDelivered(cfg, state)
}

// TestHoldState parks jm.mu until the returned idempotent release func runs.
// Used only by mixed Session concurrency tests that park retirement or
// SessionStart fan-out on a busy job manager.
func (jm *Manager) TestHoldState() func() {
	jm.mu.Lock()
	var once sync.Once
	return func() { once.Do(jm.mu.Unlock) }
}

// TestSetClosing updates jm.closing under jm.mu for teardown edge tests.
func (jm *Manager) TestSetClosing(closing bool) {
	jm.mu.Lock()
	jm.closing = closing
	jm.mu.Unlock()
}

// TestSetWatchTree replaces jm.watchTree under jm.mu for restart/rebind tests.
func (jm *Manager) TestSetWatchTree(tree watch.Tree) {
	jm.mu.Lock()
	jm.watchTree = tree
	jm.mu.Unlock()
}

// TestWatchTree returns jm.watchTree under jm.mu.
func (jm *Manager) TestWatchTree() watch.Tree {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	return jm.watchTree
}

// TestRestoreWatchSendPending invokes restoreWatchSendPending for restart tests.
func (jm *Manager) TestRestoreWatchSendPending() error {
	return jm.restoreWatchSendPending()
}

// TestRetryStableWatchSettlements invokes retryStableWatchSettlements.
func (jm *Manager) TestRetryStableWatchSettlements() (bool, error) {
	return jm.retryStableWatchSettlements()
}

// TestWatchSendStatus returns ledger flags for deliveryID under jm.mu.
func (jm *Manager) TestWatchSendStatus(deliveryID string) (hasRetry, claimed, unsettled bool) {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	return jm.watchSends.HasRetry(deliveryID), jm.watchSends.Claimed(deliveryID), jm.watchSends.Unsettled(deliveryID)
}

// TestIsCurrentPendingWatchSend reports whether state is still the current
// pending watch send for watchID.
func (jm *Manager) TestIsCurrentPendingWatchSend(watchID string, state jobstore.WatchSendState) bool {
	jm.mu.Lock()
	_, cfg, ok := jm.watchConfigByIDLocked(watchID)
	jm.mu.Unlock()
	if !ok {
		return false
	}
	return jm.isCurrentPendingWatchSend(cfg, state)
}

// TestHasWatchAttention reports whether a stable watch attention sink is bound.
func (jm *Manager) TestHasWatchAttention() bool {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	return jm.watchAttention != nil
}

// TestNoteWatchActivity invokes noteWatchActivity for a session ID.
func (jm *Manager) TestNoteWatchActivity(sessionID string) {
	jm.noteWatchActivity(sessionID)
}

// TestAppendJobEvents invokes appendJobEvents directly for mixed job tool tests.
func (jm *Manager) TestAppendJobEvents(events []jobstore.Event) error {
	return jm.appendJobEvents(events)
}

// TestMutateRun runs fn on the live run for jobID under jm.mu, returning false
// if jobID is not in the live registry.
func (jm *Manager) TestMutateRun(jobID string, fn func(*job.Run)) bool {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	r := jm.runs.Get(jobID)
	if r == nil {
		return false
	}
	fn(r)
	return true
}

// TestWiringPresence reports which owner/collaborator callbacks are wired.
func (jm *Manager) TestWiringPresence(tree watch.Tree) map[string]bool {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	return map[string]bool{
		"forward":            jm.forward != nil,
		"enqueue":            jm.enqueue != nil,
		"consume":            jm.consume != nil,
		"holdWake":           jm.holdWake != nil,
		"notifySystem":       jm.notifySystem != nil,
		"wake":               jm.wake != nil,
		"emit":               jm.emit != nil,
		"currentProvenance":  jm.currentProvenance != nil,
		"clock":              jm.clock != nil,
		"now":                jm.now != nil,
		"delegateController": jm.watchTree == tree,
	}
}

// TestRemoveWatch deletes the live watch matching watchID under jm.mu.
func (jm *Manager) TestRemoveWatch(watchID string) {
	jm.mu.Lock()
	if key, cfg, ok := jm.watchConfigByIDLocked(watchID); ok {
		closeWatchConfig(cfg)
		jm.watches.Remove(key)
	}
	jm.mu.Unlock()
}

// TestCurrentJobParent exposes currentJobParent for delegate shell tests.
func (jm *Manager) TestCurrentJobParent() (jobID, delegateID string, begin job.ShellAdmission) {
	return jm.currentJobParent()
}

// TestLiveActivityFoldRecords invokes jm.liveActivityFold.Records directly.
func (jm *Manager) TestLiveActivityFoldRecords(ctx context.Context, path string, committed jobstore.CommittedJournalState, resample func(context.Context) (jobstore.CommittedJournalState, error), scan jobstore.Scan) (jobstore.LiveFoldResult, error) {
	return jm.liveActivityFold.Records(ctx, path, committed, resample, scan)
}

// TestMarkDetachedPendingWatch reserves the runtime with a synthetic detached
// watch pending terminal flush under jm.mu.
func (jm *Manager) TestMarkDetachedPendingWatch() {
	jm.mu.Lock()
	jm.rememberDetachedPendingLocked(&watchConfig{})
	jm.mu.Unlock()
}

// TestLockMutexes returns the locktrace mutex handles for lock-order invariant
// tests. Never lock or unlock these directly.
func (jm *Manager) TestLockMutexes() (mu, watchNotifyMu *locktrace.Mutex) {
	return &jm.mu, &jm.watchNotifyMu
}

// TestEnqueue delivers n through jm's bound enqueue sink if present.
func (jm *Manager) TestEnqueue(n delivery.JobNotification) {
	if jm.enqueue != nil {
		jm.enqueue(n)
	}
}

// TestSetBeginShell replaces jm.beginShell under jm.mu for lease-loss tests.
func (jm *Manager) TestSetBeginShell(fn job.ShellAdmission) {
	jm.mu.Lock()
	jm.beginShell = fn
	jm.mu.Unlock()
}

// TestNewWithStore returns a bare Manager holding only store for narrow unit tests.
func TestNewWithStore(store *jobstore.Store) *Manager {
	return &Manager{store: store}
}

// TestMarkWatchSendDelivered marks deliveryID delivered in the watch ledger.
func (jm *Manager) TestMarkWatchSendDelivered(deliveryID string) {
	jm.mu.Lock()
	jm.watchSends.MarkDelivered(deliveryID)
	jm.mu.Unlock()
}

// TestClassifySelfInfluence reports self-influence classification for watchID.
func (jm *Manager) TestClassifySelfInfluence(watchID string, p *provenance.Causal) (self bool, gradientDepth, fuseDepth int) {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	_, cfg, ok := jm.watchConfigByIDLocked(watchID)
	if !ok {
		return false, 0, 0
	}
	c := jm.classifySelfInfluenceLocked(cfg, p)
	return c.self, c.gradientDepth, c.fuseDepth
}

// TestClearWatchByIDKeepSettlement clears watchID while optionally preserving
// settlement retry state.
func (jm *Manager) TestClearWatchByIDKeepSettlement(watchID string, keepSettlement bool) (watch.Result, error) {
	return jm.clearWatchByIDMatching(watchID, func(*watchConfig) bool { return true }, keepSettlement)
}

// TestWithReminderRun invokes fn with reminderRunLocked and StartedAt under jm.mu.
func (jm *Manager) TestWithReminderRun(jobID string, fn func(r job.ReminderRun, startedAt time.Time)) bool {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	run := jm.runs.Get(jobID)
	if run == nil {
		return false
	}
	fn(jm.reminderRunLocked(run), run.Rec.StartedAt)
	return true
}

// TestSeedProgressWatch installs a minimal progress-interval watch with optional
// fired tick state under jm.mu.
func (jm *Manager) TestSeedProgressWatch(target string, progressIntervalMS int, tickFired bool, lastTickOutputBytes int64) {
	jm.mu.Lock()
	cfg := &watchConfig{target: target, progressIntervalMS: progressIntervalMS}
	if tickFired {
		cfg.clock.RecordTick(watch.TickDecision{Fire: true}, time.Time{}, lastTickOutputBytes)
	}
	jm.watches.Put(watchKey{VisibleSessionID: jm.sessionID, Target: target}, cfg)
	jm.mu.Unlock()
}

// TestReconcileLongRunningTimer invokes reconcileLongRunningTimerLocked under jm.mu.
func (jm *Manager) TestReconcileLongRunningTimer(now time.Time) {
	jm.mu.Lock()
	jm.reconcileLongRunningTimerLocked(now)
	jm.mu.Unlock()
}

// TestFinalizeWithRun invokes finalizeWithRun for mixed waiting-on-work tests.
func (jm *Manager) TestFinalizeWithRun(jobID string, fn func(*job.Run) (jobstore.Status, string, *int, error)) error {
	return jm.finalizeWithRun(jobID, fn)
}

// TestSeedWatchRetryResidue records and claims a synthetic retry residue and
// returns a function that forgets it via forgetStableWatchSettlementRetry.
func (jm *Manager) TestSeedWatchRetryResidue(deliveryID string) (forget func(), ok bool) {
	residue := watch.Settlement[*watchConfig]{Config: &watchConfig{}, State: jobstore.WatchSendState{DeliveryID: deliveryID}}
	jm.mu.Lock()
	jm.watchSends.RememberRetry(residue)
	_, owned := jm.watchSends.ClaimRetries()
	jm.mu.Unlock()
	return func() { jm.forgetStableWatchSettlementRetry(residue.State) }, owned
}

// TestFinishWatchRetry clears the in-flight retry claim in the watch ledger.
func (jm *Manager) TestFinishWatchRetry() {
	jm.mu.Lock()
	jm.watchSends.FinishRetry()
	jm.mu.Unlock()
}

// TestSeedPendingWatchKey installs a minimal live watch carrying one pending key.
func (jm *Manager) TestSeedPendingWatchKey(watchID, target string) {
	wk := watchKey{VisibleSessionID: jm.sessionID, Target: target}
	jm.mu.Lock()
	jm.watches.Put(wk, &watchConfig{watchID: watchID, target: target, pendingOrder: []jobstore.WatchSendKey{{VisibleSessionID: jm.sessionID}}})
	jm.mu.Unlock()
}

// TestRemoveWatchByTarget removes a synthetic watch keyed by target.
func (jm *Manager) TestRemoveWatchByTarget(target string) {
	wk := watchKey{VisibleSessionID: jm.sessionID, Target: target}
	jm.mu.Lock()
	jm.watches.Remove(wk)
	jm.mu.Unlock()
}

// TestFireProgressTick invokes FireProgressTick for the live watch matching
// watchID, returning (false, false) if absent.
func (jm *Manager) TestFireProgressTick(watchID string) (keep, ok bool) {
	jm.mu.Lock()
	key, cfg, found := jm.watchConfigByIDLocked(watchID)
	jm.mu.Unlock()
	if !found {
		return false, false
	}
	return jm.fireProgressTick(key, cfg), true
}

// TestSeedDetachedWatchPending marks a synthetic detached watch carrying state.
func (jm *Manager) TestSeedDetachedWatchPending(watchID string, state jobstore.WatchSendState) {
	cfg := &watchConfig{
		watchID:      watchID,
		target:       state.Key.WatchTarget,
		send:         &watch.Send{To: state.Key.ResolvedSendTo},
		generation:   state.Key.WatchGeneration,
		pending:      map[jobstore.WatchSendKey]*jobstore.WatchSendState{state.Key: &state},
		pendingOrder: []jobstore.WatchSendKey{state.Key},
	}
	jm.mu.Lock()
	jm.watches.MarkDetached(cfg)
	jm.mu.Unlock()
}

// TestRecordWatchSendPending records a pending watch send for a live watchID.
func (jm *Manager) TestRecordWatchSendPending(watchID string, state jobstore.WatchSendState) {
	jm.mu.Lock()
	_, cfg, ok := jm.watchConfigByIDLocked(watchID)
	jm.mu.Unlock()
	if !ok {
		return
	}
	jm.storeWatchSendPendingRecord(watchSendPendingRecord{cfg: cfg, State: state}, false)
}

// TestRememberUnpersistedTerminalPendingWatchSend records an unpersisted
// terminal pending watch send for a live watchID.
func (jm *Manager) TestRememberUnpersistedTerminalPendingWatchSend(watchID string, state jobstore.WatchSendState) {
	jm.mu.Lock()
	_, cfg, ok := jm.watchConfigByIDLocked(watchID)
	jm.mu.Unlock()
	if !ok {
		return
	}
	jm.rememberUnpersistedTerminalPendingWatchSend(cfg, state)
}

// TestStampPendingWatchFrame sets Frame on the sole live pending watch send.
func (jm *Manager) TestStampPendingWatchFrame(frame string) (jobstore.WatchSendState, uint64, bool) {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	for cfg := range jm.watches.Values() {
		if len(cfg.pendingOrder) == 1 {
			key := cfg.pendingOrder[0]
			if st := cfg.pending[key]; st != nil {
				st.Frame = frame
				return *st, cfg.nextUpdateSeq, true
			}
		}
	}
	return jobstore.WatchSendState{}, 0, false
}

// TestWatchNextUpdateSeq returns nextUpdateSeq for a live watchID.
func (jm *Manager) TestWatchNextUpdateSeq(watchID string) uint64 {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	if _, cfg, ok := jm.watchConfigByIDLocked(watchID); ok {
		return cfg.nextUpdateSeq
	}
	return 0
}

// TestRecordWatchSend snapshots and records one watch send for watchID.
func (jm *Manager) TestRecordWatchSend(watchID, target, reason string, ev events.SessionEvent) (jobstore.WatchSendState, bool, error) {
	jm.mu.Lock()
	_, cfg, found := jm.watchConfigByIDLocked(watchID)
	if !found {
		jm.mu.Unlock()
		return jobstore.WatchSendState{}, false, nil
	}
	d := jm.watchSendSnapshot(cfg, target, reason, ev)
	c := jm.classifySelfInfluenceLocked(cfg, ev.Provenance)
	jm.mu.Unlock()
	state, _, ok, err := jm.recordWatchSend(d.withSelfInfluence(c))
	return state, ok, err
}

// TestFuseDepth returns fuseDepthLocked for watchID and base provenance.
func (jm *Manager) TestFuseDepth(watchID string, base *provenance.Causal) int {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	_, cfg, ok := jm.watchConfigByIDLocked(watchID)
	if !ok {
		return 0
	}
	return jm.fuseDepthLocked(cfg, base)
}

// TestNoteUnsettledWatchSend invokes noteUnsettledWatchSend for watchID.
func (jm *Manager) TestNoteUnsettledWatchSend(watchID string, state jobstore.WatchSendState, terminal bool) {
	jm.mu.Lock()
	_, cfg, ok := jm.watchConfigByIDLocked(watchID)
	jm.mu.Unlock()
	if !ok {
		return
	}
	jm.noteUnsettledWatchSend(cfg, state, terminal)
}

// TestCompleteWatchSendSettle invokes completeWatchSendSettle for watchID.
func (jm *Manager) TestCompleteWatchSendSettle(watchID string, state jobstore.WatchSendState) {
	jm.mu.Lock()
	_, cfg, ok := jm.watchConfigByIDLocked(watchID)
	jm.mu.Unlock()
	if !ok {
		return
	}
	jm.completeWatchSendSettle(cfg, state)
}

// TestStableWatchReceipt returns the live watch.Receipt for deliveryID.
func (jm *Manager) TestStableWatchReceipt(deliveryID string) watch.Receipt {
	return jm.stableWatchReceipt(deliveryID)
}

// TestWatchPersistTryLock attempts to acquire jm.watchPersistMu and returns an
// unlock closure if acquired.
func (jm *Manager) TestWatchPersistTryLock() (unlock func(), ok bool) {
	if !jm.watchPersistMu.TryLock() {
		return nil, false
	}
	return jm.watchPersistMu.Unlock, true
}

// TestSeedWatchHourlyDeliveries pushes count recent deliveries onto watchID's
// accounting window to exercise hourly backstop notice framing.
func (jm *Manager) TestSeedWatchHourlyDeliveries(watchID string, count int, at time.Time) {
	jm.mu.Lock()
	if _, cfg, ok := jm.watchConfigByIDLocked(watchID); ok {
		for i := range count {
			t := at.Add(-time.Duration(i+1) * time.Second)
			cfg.accounting.Notify(t, t)
		}
	}
	jm.mu.Unlock()
}

// TestPublishWatchActivityContext invokes publishWatchActivityContext directly.
func (jm *Manager) TestPublishWatchActivityContext(ctx context.Context) {
	jm.publishWatchActivityContext(ctx)
}

// TestDropWatchSend invokes dropWatchSend for the watch identified by state.Key.
func (jm *Manager) TestDropWatchSend(state jobstore.WatchSendState, reason string) error {
	jm.mu.Lock()
	cfg := jm.watchConfigForKeyLocked(state.Key)
	jm.mu.Unlock()
	if cfg == nil {
		return nil
	}
	return jm.dropWatchSend(state, cfg, reason)
}

// TestCheckWatchInvariants validates live and detached watch configs under jm.mu.
func (jm *Manager) TestCheckWatchInvariants() error {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	check := func(cfg *watchConfig, where string) error {
		if cfg == nil {
			return fmt.Errorf("watchdel: nil watch config in %s", where)
		}
		if cfg.watchID == "" {
			return fmt.Errorf("watchdel: live watch config with empty watch id in %s", where)
		}
		order := make(map[jobstore.WatchSendKey]bool, len(cfg.pendingOrder))
		for _, k := range cfg.pendingOrder {
			order[k] = true
		}
		for k, st := range cfg.pending {
			if st == nil {
				return fmt.Errorf("watchdel: nil pending watch-send state for key %+v in %s", k, where)
			}
			if !order[k] {
				return fmt.Errorf("watchdel: pending key %+v absent from pendingOrder in %s", k, where)
			}
		}
		return nil
	}
	for cfg := range jm.watches.Values() {
		if err := check(cfg, "watches"); err != nil {
			return err
		}
	}
	for cfg := range jm.watches.Detached() {
		if err := check(cfg, "terminalFlush"); err != nil {
			return err
		}
	}
	return nil
}

// TestAllPendingWatchSends returns a detached map of all live and detached
// pending watch sends under jm.mu.
func (jm *Manager) TestAllPendingWatchSends() map[jobstore.WatchSendKey]jobstore.WatchSendState {
	out := map[jobstore.WatchSendKey]jobstore.WatchSendState{}
	collect := func(cfg *watchConfig) {
		if cfg == nil {
			return
		}
		for key, state := range cfg.pending {
			if state != nil {
				out[key] = *state
			}
		}
	}
	jm.mu.Lock()
	for cfg := range jm.watches.Values() {
		collect(cfg)
	}
	for cfg := range jm.watches.Detached() {
		collect(cfg)
	}
	jm.mu.Unlock()
	return out
}

// TestCloseAllWatches closes all live watch configs under jm.mu.
func (jm *Manager) TestCloseAllWatches() {
	jm.mu.Lock()
	for cfg := range jm.watches.Values() {
		closeWatchConfig(cfg)
	}
	jm.mu.Unlock()
}

// TestClearWatchByIDMode invokes clearWatchByIDMatching with allow mode:
// 0=always, 1=visibleToSession, else=never.
func (jm *Manager) TestClearWatchByIDMode(watchID string, mode int, keepSettlement bool) (watch.Result, error) {
	var allow func(*watchConfig) bool
	switch mode {
	case 0:
		allow = func(*watchConfig) bool { return true }
	case 1:
		allow = func(c *watchConfig) bool { return watchConfigVisibleToSession(c, jm.sessionID) }
	default:
		allow = func(*watchConfig) bool { return false }
	}
	return jm.clearWatchByIDMatching(watchID, allow, keepSettlement)
}

// TestFuzzRecordPending exercises storeWatchSendPendingRecord on the first live
// send watch for fuzz testing.
func (jm *Manager) TestFuzzRecordPending(watchedJobID string, detach bool, keys []string, seqs []uint64, settled []bool, settledSeqs []uint64) {
	jm.mu.Lock()
	var cfg *watchConfig
	for c := range jm.watches.Values() {
		if c != nil && c.send != nil {
			cfg = c
			break
		}
	}
	jm.mu.Unlock()
	if cfg == nil {
		return
	}
	root := events.SessionEvent{Kind: events.EventCommunicate, SessionID: jm.sessionID}
	d := jm.watchSendSnapshot(cfg, watchedJobID, "fuzz-trigger", root)
	if detach {
		jm.mu.Lock()
		jm.watches.MarkDetached(cfg)
		jm.mu.Unlock()
		d.allowAfterTerminalExpiry = true
	}
	for i := range keys {
		st := d.pendingState(cfg.send.To)
		st.Key.ResolvedWatchedIdentity = keys[i]
		st.UpdateSeq = seqs[i]
		if settled[i] {
			jm.mu.Lock()
			if cfg.settledUpdateSeq == nil {
				cfg.settledUpdateSeq = make(map[jobstore.WatchSendKey]uint64)
			}
			cfg.settledUpdateSeq[st.Key] = settledSeqs[i]
			jm.mu.Unlock()
		}
		_ = jm.storeWatchSendPendingRecord(watchSendPendingRecord{cfg: cfg, State: st}, d.allowAfterTerminalExpiry)
	}
}
