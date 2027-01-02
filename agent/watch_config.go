package agent

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/internal/sysmsg"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/appwire"
)

// WatchEventKindNames is the canonical, stable list of model-facing event-kind
// names job_watch accepts. DefJobWatch enumerates them in its description; the
// JobManager gates on them via modelEventKinds. Exported so the provider-side
// capabilityJobControl block (which cannot import agent/events) passes the same
// literal into DefJobWatch (Task 8).
var WatchEventKindNames = []string{"assistant.tool", "communicate", "job.notification"}

func availableEventKindNames() []string { return append([]string(nil), WatchEventKindNames...) }

const (
	watchReadErrorMaxChars     = 256
	defaultWatchSendPendingCap = 32
	// maxLiveTimers caps timers per job manager; with the 60-second floor it
	// bounds a session to eight timer wakes a minute.
	maxLiveTimers = 8
	// maxLiveWatches caps the live watches one job manager holds, the way
	// maxLiveTimers bounds timers: it bounds what that manager stores, projects
	// and ships for its own session, and it is what keeps a single session's
	// registration from arming watches without end.
	//
	// It is deliberately not a bound on a session's projected row. That row is a
	// rollup -- the session's own manager's rows plus the receiver watches it owns
	// on descendants, each of those managers capped here -- so it grows with the
	// number of source sessions holding watches for the receiver. That is the
	// design, not the gap: a receiver watch belongs on its receiver's row (a
	// subtree rollup counts each watch once, for its receiver), and the hub caps
	// the rows it displays and counts what it drops.
	//
	// Registration refuses a key that would grow the set rather than trimming it,
	// so no live watch goes missing without the agent hearing about it.
	maxLiveWatches = 32
	// runawaySelfInfluenceDepth caps how many delivered self-influenced priors a
	// watch send, or a no-send watch's fire, may descend from before the breaker
	// drops it as a runaway.
	runawaySelfInfluenceDepth = 8
	// maxStoppedRunawayFires bounds the fires a no-send watch remembers from
	// chains its runaway guard has stopped.
	maxStoppedRunawayFires = 64
)

// delegateQuietWindow is how long a running delegate may emit no
// parent-observable activity before the quiet-job watchdog fires an owner
// notification, and the cadence on which that notification repeats while the
// delegate stays silent-and-running (one wake per further window, never a
// burst). delegateQuietCheckInterval is how often the watchdog goroutine
// re-evaluates quiet duration. Both are package vars ONLY so tests can scale
// watchdog timing down; they are not config knobs. The production window is the
// 10 minutes the model-facing message names.
var (
	delegateQuietWindow        = 10 * time.Minute
	delegateQuietCheckInterval = 30 * time.Second
)

// quietWatchdogMessage is the owner-notification reason a quiet running delegate
// triggers. quiet is the silence the wake reports: the first wake names the
// window, and each repeat of one silent stretch names the ongoing total.
func quietWatchdogMessage(quiet time.Duration, lastActivity time.Time) string {
	return fmt.Sprintf("quiet for %s; last activity: %s", formatQuietDuration(quiet), lastActivity.Format(time.RFC3339Nano))
}

// formatQuietDuration renders a measured quiet silence, floored to whole
// minutes — it only ever understates, by under a minute. A silence past an
// hour reads as hours:minutes; below a minute the default duration string
// keeps a test-scaled window truthful (e.g. "50ms").
func formatQuietDuration(d time.Duration) string {
	if d < time.Minute {
		return d.String()
	}
	minutes := int(d / time.Minute)
	if minutes < 60 {
		return fmt.Sprintf("%dm", minutes)
	}
	hours := minutes / 60
	if minutes%60 == 0 {
		return fmt.Sprintf("%dh", hours)
	}
	return fmt.Sprintf("%dh%dm", hours, minutes%60)
}

// watchEndedUnfiredMessage is the single end-notice text a watch delivers on its
// own channel when its target went terminal without the watch ever firing. It
// names the target's terminal outcome because that outcome is the whole reason
// the condition can never match now.
func watchEndedUnfiredMessage(target string, status jobstore.Status, reason string, outputBytes int64) string {
	return fmt.Sprintf(
		"watch ended: %s is terminal (status=%s reason=%s output_bytes=%d); condition never matched",
		target, status, reason, outputBytes,
	)
}

// watchLostAtRestartMessage is the end-notice text for a watch that died with
// its runtime while its target kept running — the shape reconcileLostJobs
// leaves alone, a job another session owns and recovers on its own restore.
// It is a DIFFERENT claim from watchEndedUnfiredMessage's, not a variant of it:
// "condition never matched" says something about the target, and this target may
// match the condition minutes from now with nothing left watching for it. All
// this notice can honestly report is that the watch is gone, which only the
// watcher can decide what to do about.
func watchLostAtRestartMessage(target string, status jobstore.Status) string {
	return fmt.Sprintf(
		"watch ended: this session restarted and the watch did not survive it; %s is still %s, so its condition may still occur with nothing watching — re-arm the watch if you still care",
		target, status,
	)
}

var callbackWatchesCancelledAtRestartMessage = sysmsg.Notification("All your callback watches were cancelled because the agent restarted. No further deliveries will occur. If you still want a callback, re-register it with the job_watch tool.")

// watchLostAtRestartSessionMessage is the restart end-notice text for a
// session-target watch (source "self" or "parent"): its target is this
// session's own live event stream, not a job with a terminal outcome to
// report. The session itself keeps running past restart — only the watch's
// condition-tracking runtime is gone — so this is watchLostAtRestartMessage's
// claim (the target may still occur; nothing is watching for it), never
// watchEndedUnfiredMessage's (there is no terminal outcome to name).
func watchLostAtRestartSessionMessage() string {
	return "watch ended: this session restarted and the watch did not survive it; the observed session is still running, so its condition may still occur with nothing watching — re-arm the watch if you still care"
}

func watchLostAtRestartDelegateMessage(source string) string {
	return fmt.Sprintf("watch ended: this session restarted and the watch did not survive it; stable delegate %s may still emit matching events — re-arm the watch if you still care", source)
}

type watchKey struct {
	VisibleSessionID   string
	Target             string
	SendTo             string
	ReceiverSessionID  string
	ReceiverDelegateID string
	// Slot is the watch id for a timer and empty for every other watch, so
	// each timer create is its own key and never replaces or no-ops against
	// another watch on the same target. It is compared exactly everywhere.
	Slot string
}

type watchConfig struct {
	// watchID is a stable per-session handle for this watch, assigned at install
	// and preserved across idempotent re-configure; a replacement gets a fresh id.
	watchID            string
	configHash         string
	sourcePublic       string
	receiverSessionID  string
	receiverDelegateID string
	receiverNotify     func(delivery.JobNotification)
	receiverHoldWake   func() func()
	sourceDelegateID   string
	sourceGeneration   uint64
	stableReceiver     bool
	hubRef             string
	hubInstance        string
	hubGeneration      string
	hubCaller          string
	hubCompletion      bool
	hubTurnBound       bool
	hubTurnID          string
	// hubStatus is the status type this watch most recently learned, from a
	// snapshot or a status notification. The next transition names it as
	// previous_status; empty means the watch has not learned one yet.
	hubStatus          string
	hubSeen            map[string]bool
	hubRefresh         func()
	hubSuspended       bool
	rosterRevision     uint64
	rosterBaseline     map[string]appwire.AttentionEntry
	rosterWithheld     map[string]bool
	rosterBound        bool
	rosterProject      bool
	rosterNeedsResync  bool
	rosterConsumerDone chan struct{}
	target             string
	outputMatch        string
	outputMatcher      *jobstore.OutputMatcher
	progressIntervalMS int
	// slot mirrors watchKey.Slot so config-side key predicates compare it.
	slot string
	// timer marks a watch created with after_seconds or repeat_seconds; its
	// progressIntervalMS is timerSeconds*1000. oneShot ends the watch after
	// its first fire. note rides every fire's block.
	timer   bool
	oneShot bool
	clock   watch.Clock
	// holdsRuntime marks a timer counted in jobManager.timerHolds: from its
	// install until it can no longer fire. Guarded by jm.mu.
	holdsRuntime   bool
	timerSeconds   int
	note           string
	events         []string
	eventKinds     map[events.EventKind]bool
	wildcardEvents bool
	eventFilter    *watch.EventFilter
	// every-Nth throttle: set from `every` + the single events[0] when every > 0.
	triggerKind       events.EventKind
	triggerEvery      int
	eventCount        int
	send              *watch.Send
	generation        string
	pending           map[jobstore.WatchSendKey]*jobstore.WatchSendState
	pendingOrder      []jobstore.WatchSendKey
	settledUpdateSeq  map[jobstore.WatchSendKey]uint64
	settledOrder      []jobstore.WatchSendKey
	rejectingDelivery bool
	// terminalDeliveryPending keeps detached eligibility alive while endHubWatch
	// records its final send outside jm.mu.
	terminalDeliveryPending bool
	nextUpdateSeq           uint64
	progressStop            chan struct{}
	// Guarded by jm.mu; outstanding sends keep this config across replacement.
	accounting watch.Accounting
	// stoppedRunawayFires are the delivery ids of a no-send watch's fires in
	// chains its runaway guard has stopped, newest last
	// (conditionFireNotificationLocked). Guarded by jm.mu.
	stoppedRunawayFires []string
	// createdAt is the install time of this live watch config, stamped from
	// jm.now() in newWatchConfig and surfaced by job_list (spec §4 F2). A
	// replacement config is a new watch, so it gets a fresh timestamp. Configs
	// reconstructed into the detached terminal-flush set on restore are never
	// built via newWatchConfig and so are intentionally left zero (they are not
	// live).
	createdAt time.Time
}
type watchSendDelivery struct {
	cfg                      *watchConfig
	admission                *delegateWatchReceipt
	key                      watchKey
	generation               string
	updateSeq                uint64
	allowAfterTerminalExpiry bool
	send                     *watch.Send
	deliveryID               string
	frame                    string
	// ownMessageHops, when set, is how many of the receiving session's own
	// messages the event descends from, and the frame leads with
	// delivery.OwnMessageNotice.
	ownMessageHops    int
	visibleSessionID  string
	watchTarget       string
	watchedIdentity   string
	trigger           string
	rosterPayload     string
	triggerProvenance *provenance.Causal
	// rosterRevision is the revision of the roster update this delivery renders.
	// It travels in memory with rosterPayload so pending coalescing can format
	// the merged trigger without parsing the rendered frame; the durable
	// WatchSendState keeps the rendered frame only.
	rosterRevision uint64
	// provenance is the delivery's causal chain: the triggering event's
	// provenance extended with this watch's own (watch_id, generation) key and a
	// chain entry naming this delivery. Persisted onto the pending WatchSendState
	// so a downstream event this send causes is recognized as the watch's echo.
	provenance *provenance.Causal
	eventKind  events.EventKind
	eventData  events.EventData
	// hubObservation is what a hub watch observed about the watched session,
	// rendered into the frame in place of an event payload. It is in-memory
	// only: the durable WatchSendState keeps the rendered frame, never this.
	hubObservation *watch.HubObservation
	// endNotice marks the teardown frame a watch sends when it ends without ever
	// having fired, so the durable state says what the trigger prose only implies.
	endNotice bool
	// self-influence classification, stamped at the observation site; fuseDepth
	// drives the runaway fuse, the rest the gradient inform.
	selfInfluence bool
	gradientDepth int
	fuseDepth     int
	truncated     bool
}

// withSelfInfluence stamps the breaker's classification onto a built delivery.
func (d watchSendDelivery) withSelfInfluence(c selfInfluence) watchSendDelivery {
	d.selfInfluence, d.gradientDepth, d.fuseDepth, d.truncated = c.self, c.gradientDepth, c.fuseDepth, c.truncated
	return d
}

type restoredWatchConfigKey struct {
	visibleSessionID   string
	watchID            string
	target             string
	sendTo             string
	receiverSessionID  string
	receiverDelegateID string
	generation         string
	sourceDelegateID   string
	sourceGeneration   uint64
	stableReceiver     bool
}

func (cfg *watchConfig) boundToDelegateRun() bool {
	return cfg != nil && cfg.stableReceiver && cfg.sourceDelegateID != "" && cfg.sourceGeneration != 0
}

func watchConfigSnapshot(cfg *watchConfig) *jobstore.WatchConfigSnapshot {
	if cfg == nil {
		return nil
	}
	target := cfg.target
	if target == watch.Caller {
		target = "self"
	}
	snapshot := &jobstore.WatchConfigSnapshot{
		Target:                   target,
		OutputMatch:              cfg.outputMatch,
		ProgressIntervalMS:       cfg.progressIntervalMS,
		Events:                   append([]string(nil), cfg.events...),
		Every:                    cfg.triggerEvery,
		EventFilter:              watch.EventFilterSnapshot(cfg.eventFilter),
		ReceiverSessionID:        cfg.receiverSessionID,
		ReceiverDelegateID:       cfg.receiverDelegateID,
		Source:                   cfg.sourcePublic,
		SourceDelegateID:         cfg.sourceDelegateID,
		SourceDelegateGeneration: cfg.sourceGeneration,
		StableReceiver:           cfg.stableReceiver,
		Note:                     cfg.note,
		HubRef:                   cfg.hubRef,
		HubInstance:              cfg.hubInstance,
		HubGeneration:            cfg.hubGeneration,
		HubCaller:                cfg.hubCaller,
		HubCompletion:            cfg.hubCompletion,
	}
	// A timer keeps only the seconds it derived and which mode derived them, so
	// the snapshot rebuilds the field the model actually named: inspect and
	// history have to be able to say "fires once in 10 minutes" apart from
	// "fires every 10 minutes".
	if cfg.timer {
		if cfg.oneShot {
			snapshot.AfterSeconds = cfg.timerSeconds
		} else {
			snapshot.RepeatSeconds = cfg.timerSeconds
		}
	}
	if cfg.send != nil {
		snapshot.SendTo = cfg.send.To
	}
	return snapshot
}

func (jm *jobManager) appendWatchRegisteredEvent(cfg *watchConfig) error {
	return jm.appendWatchRegistryEvents([]jobstore.Event{watchRegisteredEvent(jm, cfg)})
}

func watchRegisteredEvent(jm *jobManager, cfg *watchConfig) jobstore.Event {
	target := cfg.target
	if target == watch.Caller {
		target = "self"
	}
	return jobstore.Event{
		Kind:    jobstore.EventWatchRegistered,
		TS:      jm.now(),
		WatchID: cfg.watchID,
		Watch: &jobstore.WatchEvent{
			Generation:       cfg.generation,
			NotifyOnRunEnd:   cfg.boundToDelegateRun(),
			OwnerSessionID:   jm.sessionID,
			VisibleSessionID: jm.sessionID,
			Target:           target,
			SendTo:           watchSendTo(cfg),
			ConfigHash:       cfg.configHash,
			Condition:        watchConditionSummary(cfg),
			Config:           watchConfigSnapshot(cfg),
			Deliveries:       cfg.accounting.Deliveries(),
		},
	}
}

func watchClearedEvent(jm *jobManager, cfg *watchConfig, endReason string, deliveries int) jobstore.Event {
	return jobstore.Event{
		Kind:    jobstore.EventWatchCleared,
		TS:      jm.now(),
		WatchID: cfg.watchID,
		Watch: &jobstore.WatchEvent{
			Generation: cfg.generation,
			EndReason:  endReason,
			Deliveries: deliveries,
		},
	}
}

func (jm *jobManager) appendWatchReplacementBatch(cfg *watchConfig, targets []watchConfigTerminalSnapshot, snapshots []watchSendTerminalSnapshot) error {
	events := watchSendTerminalEvents(snapshots)
	events = append(events, watchRegisteredEvent(jm, cfg))
	for _, target := range targets {
		if target.cfg == nil || target.endReason == "" {
			continue
		}
		events = append(events, watchClearedEvent(jm, target.cfg, target.endReason, target.deliveries))
	}
	return jm.appendWatchRegistryEvents(events)
}

func (jm *jobManager) appendWatchTeardownBatch(snapshots []watchSendTerminalSnapshot, targets []watchConfigTerminalSnapshot) error {
	events := watchSendTerminalEvents(snapshots)
	for _, target := range targets {
		if target.cfg == nil || target.endReason == "" {
			continue
		}
		events = append(events, watchClearedEvent(jm, target.cfg, target.endReason, target.deliveries))
	}
	return jm.appendWatchRegistryEvents(events)
}

func watchSendTerminalEvents(snapshots []watchSendTerminalSnapshot) []jobstore.Event {
	var events []jobstore.Event
	for _, snapshot := range snapshots {
		events = append(events, snapshot.events...)
	}
	return events
}

func (jm *jobManager) appendWatchRegistryEvents(events []jobstore.Event) error {
	if len(events) == 0 {
		return nil
	}
	if err := jm.appendEvents(events); err != nil {
		return err
	}
	jm.noteAcceptedWatchEvents(events)
	return nil
}

// liveWatchSummaries snapshots the session's active watch configs (active
// registry entries only; detached terminal-flush configs are drain-only residue
// and excluded) into model-facing rows for job_list. One row per live config,
// ordered by source for stable output. The visibility walk runs under jm.mu;
// the formatting and ordering it feeds run outside it, so job_list's read no
// longer holds the lock the delivery path needs for work that reads no shared
// state.
// watchHistoryCap bounds the recent-watch ring surfaced by job_list. Old entries
// are trimmed; the ring is a debugging aid, not a durable audit log.
const watchHistoryCap = 16

// watchHistoryEntry is the final state of a watch that has left the active set.
type watchHistoryEntry struct {
	id                 string
	source             string
	target             string
	condition          string
	note               string
	sendTo             string
	receiverSessionID  string
	receiverDelegateID string
	deliveries         int
	endReason          string
	endedAt            time.Time
}

// recordWatchEndedLocked appends a watch's final state to the bounded history ring
// so a watch that fired and then left the active set stays legible in job_list. It
// is pure in-memory bookkeeping; the caller holds jm.mu.
func (jm *jobManager) recordWatchEndedLocked(key watchKey, cfg *watchConfig, reason string) {
	if cfg == nil {
		return
	}
	jm.noteWatchActivity(cfg.receiverSessionID)
	sendTo := key.SendTo
	if cfg.receiverDelegateID != "" {
		sendTo = ""
	}
	target := cfg.target
	if target == watch.Caller {
		target = "self"
	}
	jm.watchHistory = append(jm.watchHistory, watchHistoryEntry{
		id:                 cfg.watchID,
		source:             cfg.sourcePublic,
		target:             target,
		condition:          watchConditionSummary(cfg),
		note:               cfg.note,
		sendTo:             sendTo,
		receiverSessionID:  cfg.receiverSessionID,
		receiverDelegateID: cfg.receiverDelegateID,
		deliveries:         cfg.accounting.Deliveries(),
		endReason:          reason,
		endedAt:            jm.now(),
	})
	if len(jm.watchHistory) > watchHistoryCap {
		jm.watchHistory = jm.watchHistory[len(jm.watchHistory)-watchHistoryCap:]
	}
}

// validateWatchConfig runs the target-independent validation a watch install must
// pass — condition presence, send target, and config build — and returns the built
// config. configureWatch routes install validation through it.
// Event-arg shape (validateWatchEventArgs) and session-target shape are validated by
// the caller.
func (jm *jobManager) validateWatchConfig(a watch.Request, slot string) (*watchConfig, error) {
	if !watch.HasCondition(a) {
		return nil, errors.New("invalid_request: nothing to watch")
	}
	if err := watch.ValidateSend(a); err != nil {
		return nil, err
	}
	cfg, err := newWatchConfig(a, jm.now(), slot)
	if err != nil {
		return nil, err
	}
	return cfg, nil
}

type watchConfigureHooks struct {
	beforeTargetRevalidate func(string)
	afterDetachedTeardown  func(watchKey)
}

func (jm *jobManager) configureWatch(a watch.Request) (watch.Result, error) {
	return jm.configureWatchWithHooks(a, watchConfigureHooks{})
}

func (jm *jobManager) configureWatchWithHooks(a watch.Request, hooks watchConfigureHooks) (watch.Result, error) {
	defer jm.publishWatchActivity()
	release, err := jm.beginRetirementMutation("watch")
	if err != nil {
		return watch.Result{}, err
	}
	defer release()
	if a.Target == "" {
		return watch.Result{}, errors.New("invalid_request: target is required")
	}
	if err := watch.Normalize(&a); err != nil {
		return watch.Result{}, err
	}
	watch.ApplyStableReceiverSend(&a)
	sendTo := ""
	if a.Send != nil && !a.ReceiverSendInternal {
		a.Send.To = strings.TrimSpace(a.Send.To)
		sendTo = a.Send.To
	}
	if a.Send != nil && a.ReceiverSendInternal {
		sendTo = strings.TrimSpace(a.Send.To)
	}
	// The Slot is filled in below, once the request has earned an id. Terminal
	// catch-up never carries a slot (timers are excluded by watchArgsSupportsTerminalCatchup).
	key := watchKey{
		VisibleSessionID:   jm.sessionID,
		Target:             a.Target,
		SendTo:             sendTo,
		ReceiverSessionID:  strings.TrimSpace(a.ReceiverSessionID),
		ReceiverDelegateID: strings.TrimSpace(a.ReceiverDelegateID),
	}
	if result, done, err := jm.validateWatchRequest(a, key); done {
		return result, err
	}
	// A timer's id is minted here, after the target, event, and shape checks
	// that reject most creates. The live-timer cap check below can still
	// reject after the mint; ids are stateless, so nothing is burned. The id
	// goes into the key's Slot and through validateWatchConfig into the
	// config, so the key's Slot, the config's slot, and the config's watchID
	// are all the same id.
	if watch.IsTimer(a) {
		key.Slot = jobstore.NewWatchID()
	}
	cfg, err := jm.validateWatchConfig(a, key.Slot)
	if err != nil {
		return watch.Result{}, err
	}
	admission, err := jm.admitWatchProducer(cfg)
	if err != nil {
		return watch.Result{}, err
	}
	if admission != nil {
		defer admission.Abort()
	}
	return jm.installWatch(a, key, cfg, hooks)
}

// validateWatchRequest runs the checks a request must pass before it is
// entitled to an id. done reports that the request was answered here, as a
// terminal catch-up or a rejection, and result and err are its answer;
// otherwise the request is a valid install.
func (jm *jobManager) validateWatchRequest(a watch.Request, key watchKey) (result watch.Result, done bool, err error) {
	if err := jm.validateWatchTarget(a.Target); err != nil {
		if result, handled, catchupErr := jm.tryTerminalCatchup(a, key); handled {
			return result, true, catchupErr
		}
		return watch.Result{}, true, err
	}
	if err := watch.ValidateEvents(a); err != nil {
		return watch.Result{}, true, err
	}
	if err := watch.ValidateTrigger(a); err != nil {
		return watch.Result{}, true, err
	}
	// Session-target shape checks are specific to configureWatch's session targets
	// (caller, *); a concrete launch target never reaches them, so they stay here
	// rather than in the shared install validator.
	if a.OutputMatch != "" && watch.IsSessionTarget(a.Target) {
		if len(a.Events) == 1 && a.Events[0] == "communicate" {
			return watch.Result{}, true, errors.New("invalid_request: output_match watches concrete job output" + watch.ParentObserverRepair(a.ResultTool, a.NoResultTool))
		}
		return watch.Result{}, true, errors.New(`invalid_request: output_match watches concrete job output; session-source watches use events and, for assistant.tool, event_filter`)
	}
	return watch.Result{}, false, nil
}

// installWatch registers cfg under key, replacing an existing watch or reviving
// a detached one, and runs the level-trigger attach scan. It takes jm.mu itself.
func (jm *jobManager) installWatch(a watch.Request, key watchKey, cfg *watchConfig, hooks watchConfigureHooks) (watch.Result, error) {
	jm.mu.Lock()
	run := jm.runs.Get(key.Target)
	if !watch.IsSessionTarget(key.Target) && !isWatchableConcreteJobLocked(run) {
		jm.mu.Unlock()
		if hooks.beforeTargetRevalidate != nil {
			hooks.beforeTargetRevalidate(key.Target)
		}
		if err := jm.validateWatchTarget(key.Target); err != nil {
			if result, handled, catchupErr := jm.tryTerminalCatchup(a, key); handled {
				return result, catchupErr
			}
			return watch.Result{}, err
		}
		jm.mu.Lock()
		run = jm.runs.Get(key.Target)
		if !isWatchableConcreteJobLocked(run) {
			jm.mu.Unlock()
			return watch.Result{}, watch.TargetNotFoundError(key.Target)
		}
	}
	if cfg.timer && jm.liveTimerCountLocked() >= maxLiveTimers {
		jm.mu.Unlock()
		return watch.Result{}, fmt.Errorf("invalid_request: too many timers (%d live); clear one first", maxLiveTimers)
	}
	existing := jm.watches.Get(key)
	// Only a fresh key grows the set: re-registering or replacing one the
	// manager already holds is refused by neither this guard nor the cap's
	// intent. See maxLiveWatches.
	if existing == nil && jm.watches.Len() >= maxLiveWatches {
		jm.mu.Unlock()
		return watch.Result{}, fmt.Errorf("invalid_request: too many watches (%d live); clear one first", maxLiveWatches)
	}
	if existing != nil {
		return jm.replaceWatch(key, existing, cfg)
	}

	detachedCfgs, detached := jm.detachedWatchSendTerminalSnapshotsLocked(key, jobstore.EventWatchSendDropped, "watch replaced", jm.now())
	if len(detachedCfgs) != 0 {
		markWatchConfigsRejectingLocked(detachedCfgs)
		jm.mu.Unlock()
		applied, err := jm.appendWatchSendTerminalSnapshots(detached)
		if err != nil {
			jm.removeWatchSendTerminalSnapshots(applied)
			jm.rollbackWatchConfigsRejecting(detachedCfgs)
			return watch.Result{}, err
		}
		if hooks.afterDetachedTeardown != nil {
			hooks.afterDetachedTeardown(key)
		}
		jm.mu.Lock()
		if current := jm.watches.Get(key); current != nil {
			jm.mu.Unlock()
			jm.removeWatchSendTerminalSnapshots(applied)
			jm.forgetDetachedWatchSendConfigsIfEmpty(detachedCfgs)
			return watchResultFromConfig(current, false), nil
		}
		jm.mu.Unlock()
		jm.removeWatchSendTerminalSnapshots(applied)
		jm.forgetDetachedWatchSendConfigsIfEmpty(detachedCfgs)
		jm.mu.Lock()
	}
	if err := jm.appendWatchRegisteredEvent(cfg); err != nil {
		jm.mu.Unlock()
		return watch.Result{}, err
	}
	stop := cfg.initProgressStop()
	jm.watches.Put(key, cfg)
	jm.holdRuntimeForTimerLocked(cfg)
	result := watchResultFromConfig(cfg, false)
	run = jm.runs.Get(key.Target)
	scanData, scan, prepErr := jm.prepareAttachScanLocked(cfg, run)
	jm.mu.Unlock()
	jm.startProgressTimer(key, cfg, stop)
	result.Fired = jm.completeAttachScan(cfg, key.Target, scanData, scan, prepErr)
	return result, nil
}

// replaceWatch handles a key that already holds a watch: an identical
// config is a no-op that only settles detached frames, a different one replaces
// it. The caller holds jm.mu and it is released before this returns.
func (jm *jobManager) replaceWatch(key watchKey, existing, cfg *watchConfig) (watch.Result, error) {
	equal, detachedCfgs, dropped, err := jm.persistWatchReplacementLocked(key, cfg)
	if err != nil {
		jm.mu.Unlock()
		return watch.Result{}, err
	}
	if equal {
		result := watchResultFromConfig(existing, false)
		jm.mu.Unlock()
		jm.removeWatchSendTerminalSnapshots(dropped)
		jm.forgetDetachedWatchSendConfigsIfEmpty(detachedCfgs)
		return result, nil
	}
	jm.recordWatchEndedLocked(key, existing, "replaced")
	closeWatchConfig(existing)
	stop := cfg.initProgressStop()
	jm.watches.Put(key, cfg)
	result := watchResultFromConfig(cfg, true)
	run := jm.runs.Get(key.Target)
	scanData, scan, prepErr := jm.prepareAttachScanLocked(cfg, run)
	jm.mu.Unlock()
	jm.removeWatchSendTerminalSnapshots(dropped)
	jm.forgetDetachedWatchSendConfigsIfEmpty(detachedCfgs)
	jm.startProgressTimer(key, cfg, stop)
	result.Fired = jm.completeAttachScan(cfg, key.Target, scanData, scan, prepErr)
	return result, nil
}

// persistWatchReplacementLocked is the shared ordinary/hub replacement
// transaction. The caller holds jm.mu, installs the chosen config only after
// success, and removes returned dropped sends after unlocking. Ordinary timer
// and attach-scan hooks stay with their caller.
func (jm *jobManager) persistWatchReplacementLocked(key watchKey, cfg *watchConfig) (equal bool, detachedCfgs []*watchConfig, dropped []watchSendTerminalSnapshot, err error) {
	existing := jm.watches.Get(key)
	detachedCfgs, detached := jm.detachedWatchSendTerminalSnapshotsLocked(key, jobstore.EventWatchSendDropped, "watch replaced", jm.now())
	equal = existing != nil && existing.configHash == cfg.configHash
	if equal && len(detachedCfgs) == 0 {
		return equal, nil, nil, nil
	}
	var targets []watchConfigTerminalSnapshot
	if existing != nil && !equal {
		targets = append(targets, watchConfigTerminalSnapshot{
			key: key, cfg: existing,
			terminal:   watchSendTerminalSnapshotsLocked(existing, jobstore.EventWatchSendDropped, "watch replaced", jm.now()),
			endReason:  "replaced",
			deliveries: existing.accounting.Deliveries(),
		})
	}
	teardown := watchTeardown{targets: targets, detachedCfgs: detachedCfgs}
	teardown.markRejectingLocked()
	dropped = append(terminalSnapshots(targets), detached...)
	if equal {
		err = jm.appendWatchTeardownBatch(detached, nil)
	} else {
		err = jm.appendWatchReplacementBatch(cfg, targets, dropped)
	}
	if err != nil {
		teardown.rollbackLocked(jm)
	}
	return equal, detachedCfgs, dropped, err
}

// tryTerminalCatchup serves an output_match-only or progress_interval_ms-only
// watch on an already-terminal owned concrete job as a one-shot catch-up.
// Finalizing jobs, missing targets, nested-owned targets, and ineligible
// trigger shapes return handled=false so the caller preserves its target error.
func (jm *jobManager) tryTerminalCatchup(a watch.Request, key watchKey) (watch.Result, bool, error) {
	if !watch.SupportsTerminalCatchup(a) {
		return watch.Result{}, false, nil
	}
	status, reason, terminal, statusErr := jm.terminalWatchTargetStatus(a.Target)
	if statusErr != nil {
		return watch.Result{}, true, statusErr
	}
	if !terminal {
		return watch.Result{}, false, nil
	}
	if sendErr := watch.ValidateSend(a); sendErr != nil {
		return watch.Result{}, true, sendErr
	}
	result, err := jm.runTerminalCatchup(a, key, status, reason)
	return result, true, err
}

func (jm *jobManager) validateWatchTarget(target string) error {
	if watch.IsSessionTarget(target) {
		return nil
	}

	jm.mu.Lock()
	run := jm.runs.Get(target)
	if isWatchableConcreteJobLocked(run) {
		jm.mu.Unlock()
		return nil
	}
	if run != nil && run.Terminal != nil {
		jm.mu.Unlock()
		return watch.TargetTerminalError(target, string(run.Terminal.Status))
	}
	if run != nil && run.Finalize != nil {
		jm.mu.Unlock()
		return watch.TargetTerminalError(target, "finalizing")
	}
	jm.mu.Unlock()

	rec, err := jm.store.LoadJob(target)
	if err != nil {
		return err
	}
	if rec == nil {
		return watch.TargetNotFoundError(target)
	}
	if rec.Status.IsTerminal() {
		return watch.TargetTerminalError(target, string(rec.Status))
	}
	if rec.OwnerSessionID != "" && rec.OwnerSessionID != jm.sessionID {
		return fmt.Errorf("target_not_watchable: job %q is owned by nested session %q; watches must be attached from the owning session", target, rec.OwnerSessionID)
	}

	// Cross-session watch authorization (spec §5.9 target_not_watchable) is
	// settled, in two places, and neither of them is here. Nested-job
	// visibility landed: a forwarded record for a job a descendant owns is in
	// this store, so it reaches the ownership rejection above and is refused.
	// A caller entitled to that job never arrives here at all — the tool routes
	// it first, installing the watch on the OWNER's manager with this session
	// as receiver (session_tools_jobs.go's configureDescendantReceiverWatch),
	// and the authorization is the reachability walk it depends on:
	// resolveDescendantJobOwner (jobs_nested.go) descends only this session's
	// OWN live subtree, so a job owned outside it is never resolved and falls
	// through to the rejection above.
	//
	// So a target that reaches this line is either this manager's own or one
	// already authorized upstream.
	//
	// The guard on the rejection above is TestConfigureWatchRejectsForwardedNestedTarget,
	// and it is the ONLY one: terminalWatchTargetStatus carries its own
	// independent copy of the same ownership check, so
	// TestTerminalCatchupRejectsForwardedNestedTarget stays green if this one is
	// deleted. Two checks, two tests, one each -- do not read either test as
	// cover for the other rule.
	return nil
}

// terminalWatchTargetStatus reports the terminal status of a concrete job
// target, or terminal=false if the target is running, not found, or not
// readable. It mirrors validateWatchTarget's terminal detection but returns the
// raw status for catch-up rather than a formatted error.
//
// A job that is mid-finalize (run.Finalize != nil, run.Terminal still nil) is
// deliberately NOT catch-up-eligible: its output is still settling and its store
// status is still running, so it falls through to terminal=false and the caller
// returns the transient target_terminal "finalizing" error — the model can retry
// once finalize completes. Only a job whose runtime terminal frame is set
// (run.Terminal != nil) or whose store record is terminal (rec.Status.IsTerminal,
// the common post-finalize case after the job is removed from jm.runs) is
// catch-up-eligible, because only then is the retained output final.
//
// A nested-session-owned target is NOT catch-up-eligible regardless of its
// terminal state: validateWatchTarget rejects it with target_not_watchable
// ("watches must be attached from the owning session"), but checks terminality
// before ownership, so a terminal nested-owned job surfaces as target_terminal
// here. Mirroring that ownership rejection keeps catch-up from scanning or firing
// on a job the caller is forbidden to watch.
func (jm *jobManager) terminalWatchTargetStatus(target string) (status jobstore.Status, reason string, terminal bool, err error) {
	if watch.IsSessionTarget(target) {
		return "", "", false, nil
	}
	jm.mu.Lock()
	run := jm.runs.Get(target)
	if run != nil && run.Terminal != nil {
		s := run.Terminal.Status
		jm.mu.Unlock()
		return s, run.Terminal.Reason, true, nil
	}
	if run != nil {
		// Running or finalizing: not catch-up-eligible (see doc comment).
		jm.mu.Unlock()
		return "", "", false, nil
	}
	jm.mu.Unlock()

	rec, err := jm.store.LoadJob(target)
	if err != nil {
		return "", "", false, err
	}
	if rec == nil {
		return "", "", false, nil
	}
	if rec.OwnerSessionID != "" && rec.OwnerSessionID != jm.sessionID {
		// Owned by a nested session: not watchable from here, so not catch-up-
		// eligible. Fall through to the original validateWatchTarget error.
		return "", "", false, nil
	}
	if rec.Status.IsTerminal() {
		return rec.Status, rec.Reason, true, nil
	}
	return "", "", false, nil
}

func isWatchableConcreteJobLocked(run *job.Run) bool {
	return run != nil && run.Terminal == nil && run.Finalize == nil
}

func newWatchConfig(a watch.Request, createdAt time.Time, slot string) (*watchConfig, error) {
	watch.ApplyStableReceiverSend(&a)
	sourceDelegateID := watch.StableSourceID(a)
	eventKinds, wildcardEvents := watch.ResolveEventKinds(a.Events)
	watchID := slot
	if watchID == "" {
		watchID = jobstore.NewWatchID()
	}
	cfg := &watchConfig{
		watchID:            watchID,
		configHash:         watch.ConfigHash(a),
		sourcePublic:       watch.PublicSource(a.Source, a.Target),
		receiverSessionID:  strings.TrimSpace(a.ReceiverSessionID),
		receiverDelegateID: strings.TrimSpace(a.ReceiverDelegateID),
		receiverNotify:     a.ReceiverNotify,
		receiverHoldWake:   a.ReceiverHoldWake,
		target:             a.Target,
		outputMatch:        a.OutputMatch,
		progressIntervalMS: a.ProgressIntervalMS,
		slot:               slot,
		timer:              watch.IsTimer(a),
		oneShot:            a.AfterSeconds > 0,
		timerSeconds:       max(a.AfterSeconds, a.RepeatSeconds),
		note:               a.Note,
		events:             watch.CanonicalEvents(a.Events),
		eventKinds:         eventKinds,
		wildcardEvents:     wildcardEvents,
		eventFilter:        watch.CloneEventFilter(a.EventFilter),
		send:               watch.CloneSend(a.Send),
		generation:         jobstore.NewWatchGeneration(),
		createdAt:          createdAt,
		sourceDelegateID:   sourceDelegateID,
		sourceGeneration:   a.SourceGeneration,
		stableReceiver:     a.StableReceiver,
	}
	if cfg.timer {
		cfg.progressIntervalMS = cfg.timerSeconds * 1000
	}
	// every is valid only with exactly one event kind (enforced by validation).
	if a.Every > 0 && len(a.Events) == 1 {
		cfg.triggerKind = watch.ModelEventKinds[a.Events[0]]
		cfg.triggerEvery = a.Every
	}
	if a.OutputMatch != "" {
		re, err := jobstore.CompileOutputMatch(a.OutputMatch)
		if err != nil {
			return nil, fmt.Errorf("invalid_request: output_match: %w", err)
		}
		cfg.outputMatcher = jobstore.NewOutputMatcher(re)
	}
	return cfg, nil
}

func (jm *jobManager) clearWatchByID(watchID string) (watch.Result, error) {
	return jm.clearWatchByIDMatching(watchID, func(cfg *watchConfig) bool {
		return watchConfigVisibleToSession(cfg, jm.sessionID)
	}, true)
}

func (jm *jobManager) clearWatchByIDMatching(watchID string, allow func(*watchConfig) bool, allowDurable bool) (watch.Result, error) {
	return jm.clearWatchByIDMatchingWithReason(watchID, allow, allowDurable, "cleared")
}

// clearWatchByIDMatchingWithReason is the teardown clearWatchByIDMatching runs,
// with the end reason recorded in the durable clear event and the history ring
// as a parameter: a one-shot timer retires through the same sequence but is
// recorded as "fired" rather than "cleared".
func (jm *jobManager) clearWatchByIDMatchingWithReason(watchID string, allow func(*watchConfig) bool, allowDurable bool, endReason string) (watch.Result, error) {
	defer jm.publishWatchActivity()
	jm.mu.Lock()
	var admission *delegateWatchReceipt
	if candidate, found := jm.watchConfigByIDWithFlushLocked(watchID); found && candidate.boundToDelegateRun() && allow(candidate) {
		jm.mu.Unlock()
		var err error
		admission, err = jm.admitWatchClear(candidate)
		if admission == nil {
			return watch.Result{WatchID: watchID, Watching: false}, err
		}
		defer admission.Abort()
		jm.mu.Lock()
	}
	key, cfg, ok := jm.watchConfigByIDLocked(watchID)
	if ok && !allow(cfg) {
		jm.mu.Unlock()
		return watch.Result{WatchID: watchID, Watching: false}, nil
	}
	detachedCfgs, detached, hiddenDetached := jm.detachedWatchSendTerminalSnapshotsByWatchIDLocked(watchID, jobstore.EventWatchSendDropped, "watch cleared", jm.now(), allow)
	markWatchConfigsRejectingLocked(detachedCfgs)
	if !ok {
		jm.mu.Unlock()
		if hiddenDetached || !allowDurable {
			if len(detachedCfgs) == 0 {
				return watch.Result{WatchID: watchID, Watching: false}, nil
			}
		}
		var clearEvent *jobstore.Event
		var record *jobstore.WatchRecord
		if allowDurable {
			var err error
			clearEvent, record, err = jm.durableWatchClearEvent(watchID, endReason)
			if err != nil {
				jm.rollbackWatchConfigsRejecting(detachedCfgs)
				return watch.Result{}, err
			}
			var candidate *watchConfig
			if record != nil && admission == nil {
				candidate = detachedWatchConfig(record)
			}
			if candidate.boundToDelegateRun() {
				admission, err = jm.admitWatchClear(candidate)
				if admission == nil {
					jm.rollbackWatchConfigsRejecting(detachedCfgs)
					return watch.Result{WatchID: watchID, Watching: false}, err
				}
				defer admission.Abort()
			}
		}
		if len(detachedCfgs) == 0 && clearEvent == nil {
			return watch.Result{WatchID: watchID, Watching: false}, nil
		}
		dropped := detached
		events := watchSendTerminalEvents(dropped)
		if clearEvent != nil {
			events = append(events, *clearEvent)
		}
		if err := jm.appendWatchRegistryEvents(events); err != nil {
			jm.rollbackWatchConfigsRejecting(detachedCfgs)
			return watch.Result{}, err
		}
		if clearEvent != nil {
			jm.noteWatchActivity(record.ReceiverSessionID)
		}
		jm.removeWatchSendTerminalSnapshots(dropped)
		jm.forgetDetachedWatchSendConfigsIfEmpty(detachedCfgs)
		return watch.Result{WatchID: watchID, Watching: false}, nil
	}
	targets := []watchConfigTerminalSnapshot{{
		key:        key,
		cfg:        cfg,
		terminal:   watchSendTerminalSnapshotsLocked(cfg, jobstore.EventWatchSendDropped, "watch cleared", jm.now()),
		endReason:  endReason,
		deliveries: cfg.accounting.Deliveries(),
	}}
	teardown := watchTeardown{targets: targets, detachedCfgs: detachedCfgs}
	teardown.markRejectingLocked()
	jm.mu.Unlock()

	dropped := append(terminalSnapshots(targets), detached...)
	if err := jm.appendWatchTeardownBatch(dropped, targets); err != nil {
		teardown.rollback(jm)
		return watch.Result{}, err
	}
	jm.detachWatchConfigSnapshots(targets)
	jm.removeWatchSendTerminalSnapshots(dropped)
	jm.forgetDetachedWatchSendConfigsIfEmpty(detachedCfgs)

	return watch.Result{
		WatchID:  watchID,
		Source:   cfg.sourcePublic,
		Target:   key.Target,
		Watching: false,
	}, nil
}

// watchConfigByIDWithFlushLocked resolves a watch config by ID, including
// detached terminal-flush configs. Callers must hold jm.mu.
func (jm *jobManager) watchConfigByIDWithFlushLocked(watchID string) (*watchConfig, bool) {
	if _, cfg, ok := jm.watchConfigByIDLocked(watchID); ok {
		return cfg, true
	}
	for cfg := range jm.watches.Detached() {
		if cfg != nil && cfg.watchID == watchID {
			return cfg, true
		}
	}
	return nil, false
}

// watchReceiverIdentity looks a watch up by ID ignoring session visibility —
// unlike hasWatchID, which returns the visibility verdict. Returns the watch's
// receiver identity so a session holding a receiver-keyed watch it cannot see
// can decide, from tree topology, whether it may route that watch's clear to
// the receiver.
func (jm *jobManager) watchReceiverIdentity(watchID string) (receiverSessionID, receiverDelegateID string, found bool) {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	cfg, found := jm.watchConfigByIDWithFlushLocked(watchID)
	if !found || cfg == nil {
		return "", "", false
	}
	return cfg.receiverSessionID, cfg.receiverDelegateID, true
}

func (jm *jobManager) hasWatchID(watchID string) (bool, error) {
	jm.mu.Lock()
	if _, cfg, ok := jm.watchConfigByIDLocked(watchID); ok {
		jm.mu.Unlock()
		return watchConfigVisibleToSession(cfg, jm.sessionID), nil
	}
	for cfg := range jm.watches.Detached() {
		if cfg != nil && cfg.watchID == watchID {
			jm.mu.Unlock()
			return watchConfigVisibleToSession(cfg, jm.sessionID), nil
		}
	}
	jm.mu.Unlock()

	watches, err := jm.store.LoadWatches()
	if err != nil {
		return false, err
	}
	w := watches[watchID]
	return w != nil && w.Active, nil
}

func (jm *jobManager) clearReceiverWatchByID(watchID, receiverSessionID, receiverDelegateID string) (watch.Result, error) {
	receiverSessionID = strings.TrimSpace(receiverSessionID)
	receiverDelegateID = strings.TrimSpace(receiverDelegateID)
	if receiverSessionID == "" {
		return watch.Result{}, errors.New("source_not_watchable: parent watch observer session is unknown")
	}

	jm.mu.Lock()
	_, cfg, ok := jm.watchConfigByIDLocked(watchID)
	if !ok {
		for terminalCfg := range jm.watches.Detached() {
			if terminalCfg != nil && terminalCfg.watchID == watchID {
				cfg = terminalCfg
				ok = true
				break
			}
		}
	}
	if !ok {
		jm.mu.Unlock()
		return watch.Result{WatchID: watchID, Watching: false}, nil
	}
	if cfg.receiverSessionID != receiverSessionID || cfg.receiverDelegateID != receiverDelegateID {
		jm.mu.Unlock()
		return watch.Result{WatchID: watchID, Watching: false}, nil
	}
	jm.mu.Unlock()
	return jm.clearWatchByIDMatching(watchID, func(cfg *watchConfig) bool {
		return watchConfigMatchesReceiver(cfg, receiverSessionID, receiverDelegateID)
	}, false)
}

func (jm *jobManager) durableWatchClearEvent(watchID, endReason string) (*jobstore.Event, *jobstore.WatchRecord, error) {
	watches, err := jm.store.LoadWatches()
	if err != nil {
		return nil, nil, err
	}
	w := watches[watchID]
	if w == nil || !w.Active || w.Generation == "" {
		return nil, nil, nil
	}
	return &jobstore.Event{
		Kind:    jobstore.EventWatchCleared,
		TS:      jm.now(),
		WatchID: watchID,
		Watch: &jobstore.WatchEvent{
			Generation: w.Generation,
			EndReason:  endReason,
		},
	}, w, nil
}

// countWatchDeliveryLocked increments the model-facing delivery count for cfg
// and appends this delivery's instant to its bounded timeline ring, stamped
// from the job manager's clock. Counting and stamping happen together here so
// the count and the ring can never diverge. The caller must hold jm.mu.
func (jm *jobManager) countWatchDeliveryLocked(cfg *watchConfig) {
	if cfg == nil {
		return
	}
	cfg.accounting.CountDelivery()
	jm.noteWatchActivity(cfg.receiverSessionID)
	cfg.accounting.StampDelivery(jm.now())
}

// liveTimerCountLocked counts installed timer watches. Caller holds jm.mu.
func (jm *jobManager) liveTimerCountLocked() int {
	n := 0
	for cfg := range jm.watches.Values() {
		if cfg.timer {
			n++
		}
	}
	return n
}

// hasArmedWatch reports whether any watch on this manager could still deliver
// a wake. The count is receiver-agnostic on purpose: the caller asks "could
// anything here deliver a wake to a session it holds," so overcounting is safe
// and undercounting is the only error.
func (jm *jobManager) hasArmedWatch() bool {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	return jm.hasArmedWatchLocked()
}

// hasArmedWatchLocked reports whether any registered watch is still armed. A
// spent one-shot no longer fires, so only the not-yet-fired ones count. Caller
// holds jm.mu.
func (jm *jobManager) hasArmedWatchLocked() bool {
	for cfg := range jm.watches.Values() {
		if !watchOneShotHasFired(cfg) {
			return true
		}
	}
	return false
}

func (jm *jobManager) watchConfigByIDLocked(watchID string) (watchKey, *watchConfig, bool) {
	for key, cfg := range jm.watches.All() {
		if cfg != nil && cfg.watchID == watchID {
			return key, cfg, true
		}
	}
	return watchKey{}, nil, false
}

func (jm *jobManager) pruneWatchedTargetWatchesLocked(jobID, reason string, now time.Time) []watchConfigTerminalSnapshot {
	var targets []watchConfigTerminalSnapshot
	for key, cfg := range jm.watches.All() {
		if key.Target != jobID {
			continue
		}
		targets = append(targets, watchConfigTerminalSnapshot{
			key:        key,
			cfg:        cfg,
			terminal:   watchSendTerminalSnapshotsLocked(cfg, jobstore.EventWatchSendDropped, reason, now),
			deliveries: cfg.accounting.Deliveries(),
		})
	}
	markWatchConfigSnapshotsRejectingLocked(targets)
	return targets
}

func (cfg *watchConfig) initProgressStop() chan struct{} {
	if cfg.progressIntervalMS > 0 {
		cfg.progressStop = make(chan struct{})
	}
	return cfg.progressStop
}

func closeWatchConfig(cfg *watchConfig) {
	if cfg == nil || cfg.progressStop == nil {
		return
	}
	close(cfg.progressStop)
	cfg.progressStop = nil
}

func watchResultFromConfig(cfg *watchConfig, replacedExisting bool) watch.Result {
	var send *watch.Send
	if !cfg.stableReceiver {
		send = watch.CloneSend(cfg.send)
	}
	progressIntervalMS := cfg.progressIntervalMS
	if cfg.timer {
		progressIntervalMS = 0
	}
	return watch.Result{
		WatchID:            cfg.watchID,
		Source:             cfg.sourcePublic,
		Target:             cfg.target,
		Watching:           true,
		OutputMatch:        cfg.outputMatch,
		Events:             append([]string(nil), cfg.events...),
		Every:              cfg.triggerEvery,
		EventFilter:        watch.CloneEventFilter(cfg.eventFilter),
		ProgressIntervalMS: progressIntervalMS,
		TimerSeconds:       cfg.timerSeconds,
		OneShot:            cfg.oneShot,
		Note:               cfg.note,
		Send:               send,
		ReplacedExisting:   replacedExisting,
	}
}

func watchSendTo(cfg *watchConfig) string {
	if cfg == nil || cfg.send == nil {
		return ""
	}
	return cfg.send.To
}

// recentWatchSummaries projects the watch history ring for job_list, latest
// first. The ring walk runs under jm.mu; the formatting it feeds runs outside
// it, so job_list's read does not hold the lock the delivery path needs for
// work that reads no shared state.
func (jm *jobManager) recentWatchSummaries() []watch.RecentSummary {
	return watch.RecentSummaries(jm.visibleWatchHistorySnapshots(jm.sessionID))
}

// visibleWatchHistorySnapshots is the history ring's locked collector for the
// session-facing projection: it gathers the entries visible to sessionID, latest
// first, and returns with jm.mu released.
func (jm *jobManager) visibleWatchHistorySnapshots(sessionID string) []watch.History {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	return watchHistorySnapshotsLocked(jm.watchHistory, watch.VisibleTo(sessionID))
}

// A watch ID names one registration. Teardown replaces the live registration
// with its history row under jm.mu. Copy it before releasing the lock.
func (jm *jobManager) observeWatchByID(watchID string) (*watch.Snapshot, *watch.History) {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	if _, cfg, ok := jm.watchConfigByIDLocked(watchID); ok {
		snapshot := snapshotWatchConfigForProjection(cfg)
		return &snapshot, nil
	}
	for i := range slices.Backward(jm.watchHistory) {
		if jm.watchHistory[i].id == watchID {
			history := jm.watchHistory[i].snapshot()
			return nil, &history
		}
	}
	return nil, nil
}

// observeWatchCount proves whether the manager holds watchID live or in its
// history ring, and whether a proved live one-shot has already fired. History
// still proves a timer that ended in memory and can owe its end record. It
// reads only the registry and history under jm.mu for the activity count path.
func (jm *jobManager) observeWatchCount(watchID string) (proven, completed bool) {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	if _, cfg, ok := jm.watchConfigByIDLocked(watchID); ok {
		return true, watchOneShotHasFired(cfg)
	}
	for i := range jm.watchHistory {
		if jm.watchHistory[i].id == watchID {
			return true, true
		}
	}
	return false, false
}

// claimReleasedWatchReceivers notes every receiver this manager's watches
// belong to, releases jm.mu, and claims the manager's pending activity
// receivers.
func (jm *jobManager) claimReleasedWatchReceivers() map[string]struct{} {
	jm.mu.Lock()
	for cfg := range jm.watches.Values() {
		if cfg != nil {
			jm.noteWatchActivity(cfg.receiverSessionID)
		}
	}
	jm.mu.Unlock()
	return jm.takeWatchActivity()
}

func (h *watchHistoryEntry) receiver() watch.Receiver {
	return watch.Receiver{SessionID: h.receiverSessionID, DelegateID: h.receiverDelegateID}
}

func (h *watchHistoryEntry) snapshot() watch.History {
	return watch.History{
		ID: h.id, Source: h.source, Target: h.target, Condition: h.condition, Note: h.note,
		Deliveries: h.deliveries, EndReason: h.endReason, EndedAt: h.endedAt,
	}
}

// The caller holds jm.mu. History contains only values, newest last.
func watchHistorySnapshotsLocked(history []watchHistoryEntry, visible func(watch.Receiver) bool) []watch.History {
	out := make([]watch.History, 0, len(history))
	for i := range slices.Backward(history) {
		h := &history[i]
		if visible(h.receiver()) {
			out = append(out, h.snapshot())
		}
	}
	return out
}

// watchInspectSnapshots gathers, under jm.mu, value copies of every config the
// visibility predicate accepts -- the live registry entries, then the detached
// entries whose id an active watch does not already carry -- plus the visible
// history-ring entries, latest first. Both the registry and ring walks and
// their predicates run inside the lock; the formatting and ordering that
// consume the copies run outside it. The walk order is preserved, so the list
// projections append the same rows in the same order as before.
func (jm *jobManager) watchInspectSnapshots(visible func(watch.Receiver) bool) ([]watch.Snapshot, []watch.History) {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	pending := make([]watch.Snapshot, 0, jm.watches.Len())
	activeWatchIDs := make(map[string]bool, jm.watches.Len())
	for cfg := range jm.watches.Values() {
		if cfg == nil || !visible(cfg.receiver()) {
			continue
		}
		pending = append(pending, snapshotWatchConfigForProjection(cfg))
		if cfg.watchID != "" {
			activeWatchIDs[cfg.watchID] = true
		}
	}
	for cfg := range jm.watches.Detached() {
		if cfg == nil || cfg.watchID == "" || activeWatchIDs[cfg.watchID] {
			continue
		}
		if !visible(cfg.receiver()) {
			continue
		}
		snapshot := snapshotWatchConfigForProjection(cfg)
		snapshot.Detached = true
		pending = append(pending, snapshot)
	}
	history := watchHistorySnapshotsLocked(jm.watchHistory, visible)
	return pending, history
}

func (jm *jobManager) watchListToolResult() watch.ListResult {
	return watch.List(jm.watchInspectSnapshots(watch.VisibleTo(jm.sessionID)))
}

// watchListToolResultForReceiverShapes returns the receiver-keyed list rows for
// both receiver-key shapes: the delegate-keyed
// (receiverSessionID, receiverDelegateID) pair, and — when a delegate id is
// present — the session-keyed (receiverSessionID, "") pair that
// configureDescendantReceiverWatch installs. A config's receiverDelegateID is
// either empty or the delegate, never both, so the two row sets are disjoint.
// It matches both shapes in ONE snapshot pass: the history ring is walked
// latest-first, and formatting each shape separately before concatenating would
// interleave an older entry ahead of a newer one.
func (jm *jobManager) watchListToolResultForReceiverShapes(receiverSessionID, receiverDelegateID string) watch.ListResult {
	receiver := watch.NewReceiver(receiverSessionID, receiverDelegateID)
	if receiver.SessionID == "" {
		return watch.ListResult{}
	}
	return watch.List(jm.watchInspectSnapshots(receiver.Includes))
}

// findWatchInspectSnapshot locates the first watch matching watchID and the
// supplied predicates, copies it under jm.mu, and reports which kind it was so
// the caller can format it after the lock is released. Precedence is the inspect
// path's long-standing order -- live watches, then the detached set, then the
// history ring (latest first).
func (jm *jobManager) findWatchInspectSnapshot(watchID string, visible func(watch.Receiver) bool) (watch.Match, bool) {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	for cfg := range jm.watches.Values() {
		if cfg != nil && cfg.watchID == watchID && visible(cfg.receiver()) {
			return watch.Match{Snapshot: snapshotWatchConfigForProjection(cfg)}, true
		}
	}
	for cfg := range jm.watches.Detached() {
		if cfg != nil && cfg.watchID == watchID && visible(cfg.receiver()) {
			snapshot := snapshotWatchConfigForProjection(cfg)
			snapshot.Detached = true
			return watch.Match{Snapshot: snapshot}, true
		}
	}
	for i := range slices.Backward(jm.watchHistory) {
		h := &jm.watchHistory[i]
		if h.id == watchID && visible(h.receiver()) {
			snapshot := h.snapshot()
			return watch.Match{History: &snapshot}, true
		}
	}
	return watch.Match{}, false
}

func (jm *jobManager) inspectWatchByID(watchID string) watch.InspectResult {
	if match, ok := jm.findWatchInspectSnapshot(watchID, watch.VisibleTo(jm.sessionID)); ok {
		return match.Inspect()
	}
	return watch.InspectResult{WatchID: watchID, Watching: false}
}

func (jm *jobManager) inspectReceiverWatchByID(watchID, receiverSessionID, receiverDelegateID string) (watch.InspectResult, bool) {
	receiver := watch.NewReceiver(receiverSessionID, receiverDelegateID)
	if receiver.SessionID == "" {
		return watch.InspectResult{}, false
	}
	if match, ok := jm.findWatchInspectSnapshot(watchID, receiver.Matches); ok {
		return match.Inspect(), true
	}
	return watch.InspectResult{}, false
}

// inspectReceiverWatchByIDShapes is inspectReceiverWatchByID over both
// receiver-key shapes, for the same reason
// watchListToolResultForReceiverShapes queries both.
func (jm *jobManager) inspectReceiverWatchByIDShapes(watchID, receiverSessionID, receiverDelegateID string) (watch.InspectResult, bool) {
	if inspect, ok := jm.inspectReceiverWatchByID(watchID, receiverSessionID, receiverDelegateID); ok {
		return inspect, true
	}
	if strings.TrimSpace(receiverDelegateID) == "" {
		return watch.InspectResult{}, false
	}
	return jm.inspectReceiverWatchByID(watchID, receiverSessionID, "")
}

func (jm *jobManager) liveWatchSummaries() []watch.Summary {
	return watch.Summaries(jm.visibleWatchConfigSnapshots(jm.sessionID))
}

// formatWatchStatuses projects the supplied configs into structured status rows,
// ordered by (source, id).
//
// The rows are ordered before returning. The walk above reads a registry
// snapshot, so without this the order varies between two snapshots of unchanged
// state -- unstable wire output, and row churn for a consumer that rebuilds its
// rows from it. The order lives here, next to the projection, rather than at
// each call site: four callers sorted the result afterward, and the fifth
// published an unordered projection that no test could distinguish from a
// changed one.
//
// It reads only config fields, so it takes no lock: the per-instant RFC3339Nano
// formatting and the sort run entirely outside the walk's lock.
func formatWatchStatuses(cfgs []watch.Snapshot) []WatchStatusInfo {
	statuses := make([]WatchStatusInfo, len(cfgs))
	for i := range cfgs {
		statuses[i] = watchStatusInfo(&cfgs[i])
	}
	sortWatchStatuses(statuses)
	return statuses
}

// watchConfigSnapshotsWhere gathers value copies of this manager's live configs
// that satisfy keep. Both the registry walk and the predicate run inside jm.mu;
// everything a projection derives from the copies runs outside it. The walk
// order is preserved, so a projection that sorts stably sees the same input.
func (jm *jobManager) watchConfigSnapshotsWhere(keep func(watch.Receiver) bool) []watch.Snapshot {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	cfgs := make([]watch.Snapshot, 0, jm.watches.Len())
	for cfg := range jm.watches.Values() {
		if cfg == nil || !keep(cfg.receiver()) {
			continue
		}
		cfgs = append(cfgs, snapshotWatchConfigForProjection(cfg))
	}
	return cfgs
}

// visibleWatchConfigSnapshots gathers value copies of this manager's live
// configs that are visible to sessionID. A config with no receiver key belongs
// to the manager that owns it, so it is visible only when that manager is
// sessionID's own; otherwise a descendant's keyless watch would leak onto an
// ancestor's projection. liveWatchSummaries always passes the manager's own
// session, for which the keyless predicate is a no-op, so one collector keeps
// the two projections' visibility sets identical.
func (jm *jobManager) visibleWatchConfigSnapshots(sessionID string) []watch.Snapshot {
	return jm.watchConfigSnapshotsWhere(func(receiver watch.Receiver) bool {
		return receiver.Row(jm.sessionID) == sessionID
	})
}

// An at-cap delivery shifts the ring in place under jm.mu. Detach it before
// releasing the lock. Trigger fields are immutable after installation.
func snapshotWatchConfigForProjection(cfg *watchConfig) watch.Snapshot {
	return watchProjection(cfg, cfg.accounting.Projection())
}

func watchProjection(cfg *watchConfig, accounting watch.Accounting) watch.Snapshot {
	return watch.Snapshot{
		Condition: watchCondition(cfg), ID: cfg.watchID, Source: cfg.sourcePublic, Target: cfg.target,
		SendTo: watchSendTo(cfg), CreatedAt: cfg.createdAt, Clock: cfg.clock, Accounting: accounting,
	}
}

func sortWatchStatuses(statuses []WatchStatusInfo) {
	slices.SortStableFunc(statuses, func(a, b WatchStatusInfo) int {
		return watch.Compare(a.Source, a.ID, b.Source, b.ID)
	})
}

// LiveWatchRowsForSessions resolves the supplied thread IDs to the live watch
// rows that belong on each of their rows, in one pass over this session's live
// tree.
//
// The thread LIST path is why it exists: that path knows every row ID before it
// samples any of them, and resolving them one at a time would search the
// descendant tree once per row and ask every manager for its rows once per row
// -- a lock and a fresh slice per manager per row -- so a page of N sessions
// against N managers would pay up to N x N of both. A page takes one lock per
// manager: each manager appends its watches once, keyed by the row each one
// belongs on, and every requested ID reads its rows back out of that.
//
// An entry exists only for an ID this session can answer for: the root, or a
// live descendant. A present entry with an empty non-nil slice is a real answer
// -- that row has no watches now, so a watch cleared since the last refresh
// leaves the row; an absent ID (empty or unknown) means "no fresh sample, leave
// the cached projection alone". No IDs means no answers: nil.
func (s *Session) LiveWatchRowsForSessions(sessionIDs []string) map[string][]WatchStatusInfo {
	if s == nil || len(sessionIDs) == 0 {
		return nil
	}
	answerable := make(map[string]*Session, len(sessionIDs))
	answerable[s.ID()] = s
	for _, descendant := range s.liveDescendantSessions() {
		if descendant == nil {
			continue
		}
		answerable[descendant.ID()] = descendant
	}
	// The managers a row's watches can live in: every answerable session's own
	// manager, plus the sessions a delegate controller lets hold a receiver watch
	// for one of them -- a delegate session is not a subagent descendant, so its
	// manager would otherwise be missed. One controller serves its whole tree, so
	// its source list is asked for once, not once per row.
	rows := make(map[string][]WatchStatusInfo, len(answerable))
	seenManagers := make(map[*jobManager]struct{}, len(answerable))
	seenControllers := make(map[*delegateTreeController]struct{}, 1)
	appendManager := func(session *Session) {
		if session == nil || session.jobManager == nil {
			return
		}
		if _, ok := seenManagers[session.jobManager]; ok {
			return
		}
		seenManagers[session.jobManager] = struct{}{}
		pending := session.jobManager.watchStatusSnapshots()
		for i := range pending {
			rows[pending[i].row] = append(rows[pending[i].row], watchStatusInfo(&pending[i].cfg))
		}
	}
	for _, session := range answerable {
		appendManager(session)
		controller := session.delegateController
		if controller == nil {
			continue
		}
		if _, ok := seenControllers[controller]; ok {
			continue
		}
		seenControllers[controller] = struct{}{}
		for _, source := range session.stableWatchSourceSessions() {
			appendManager(source)
		}
	}
	out := make(map[string][]WatchStatusInfo, len(sessionIDs))
	for _, sessionID := range sessionIDs {
		if _, ok := answerable[sessionID]; !ok {
			continue
		}
		sessionRows := rows[sessionID]
		if sessionRows == nil {
			sessionRows = []WatchStatusInfo{}
		}
		sortWatchStatuses(sessionRows)
		out[sessionID] = sessionRows
	}
	return out
}

// watchRow pairs one live watch snapshot detached under jm.mu with the session
// row its projection belongs on.
type watchRow struct {
	row string
	cfg watch.Snapshot
}

// watchStatusSnapshots collects this manager's live watches as detached
// snapshots keyed by the session whose row each one belongs on: its receiver's
// row when it has one, and this manager's own session's row when it does not. A
// keyless watch belongs to the session that owns the manager, which is what
// keeps a child's watch off its ancestors' rows.
//
// The registry walk and its row keying run under jm.mu; the returned copies are
// projected and appended to their rows after the lock is released, in the walk
// order preserved here, so the hub's thread-list read does not hold the lock the
// delivery path needs for work that reads no shared state.
func (jm *jobManager) watchStatusSnapshots() []watchRow {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	pending := make([]watchRow, 0, jm.watches.Len())
	for cfg := range jm.watches.Values() {
		if cfg == nil {
			continue
		}
		row := cfg.receiver().Row(jm.sessionID)
		pending = append(pending, watchRow{row: row, cfg: snapshotWatchConfigForProjection(cfg)})
	}
	return pending
}

func watchStatusInfo(s *watch.Snapshot) WatchStatusInfo {
	var cadences []WatchCadenceInfo
	for cadence := range s.Cadences {
		cadences = append(cadences, WatchCadenceInfo(cadence))
	}
	return WatchStatusInfo{
		ID:             s.ID,
		Source:         watch.PublicSource(s.Source, s.Target),
		Target:         s.Target,
		SendTo:         s.SendTo,
		Note:           s.Note,
		Cadence:        cadences,
		OutputMatch:    s.OutputMatch,
		Events:         append([]string(nil), s.Events...),
		WildcardEvents: s.WildcardEvents,
		Deliveries:     s.Accounting.Deliveries(),
		DeliveryTimes:  s.Accounting.DeliveryTimes(),
		CreatedAt:      s.CreatedAt.Format(time.RFC3339Nano),
		Active:         s.Active(),
	}
}

// The delivery ring includes condition fires that the clock cannot observe.
func watchOneShotHasFired(cfg *watchConfig) bool {
	return cfg != nil && cfg.clock.OneShotSpent(cfg.oneShot, cfg.accounting.HasDeliveryTime())
}

func (jm *jobManager) liveWatchSummariesForReceiver(receiverSessionID, receiverDelegateID string) []watch.Summary {
	receiver := watch.NewReceiver(receiverSessionID, receiverDelegateID)
	if receiver.SessionID == "" {
		return nil
	}
	entries := watch.Summaries(jm.watchConfigSnapshotsWhere(receiver.Matches))
	if len(entries) == 0 {
		return nil
	}
	return entries
}

func (cfg *watchConfig) receiver() watch.Receiver {
	return watch.Receiver{SessionID: cfg.receiverSessionID, DelegateID: cfg.receiverDelegateID}
}

func watchConfigMatchesReceiver(cfg *watchConfig, receiverSessionID, receiverDelegateID string) bool {
	return cfg != nil && cfg.receiver().Matches(watch.Receiver{SessionID: receiverSessionID, DelegateID: receiverDelegateID})
}

func watchConfigVisibleToSession(cfg *watchConfig, sessionID string) bool {
	return cfg != nil && watch.VisibleTo(sessionID)(cfg.receiver())
}

func watchConditionSummary(cfg *watchConfig) string {
	condition := watchCondition(cfg)
	return watch.ConditionSummary(&condition)
}

func watchCondition(cfg *watchConfig) watch.Condition {
	return watch.Condition{
		OutputMatch: cfg.outputMatch, Timer: cfg.timer, OneShot: cfg.oneShot, TimerSeconds: cfg.timerSeconds,
		ProgressIntervalMS: cfg.progressIntervalMS, Note: cfg.note, WildcardEvents: cfg.wildcardEvents,
		Events: cfg.events, TriggerEvery: cfg.triggerEvery, EventFilter: cfg.eventFilter,
	}
}

// watchSendDiagnosticNotification builds a send-rail diagnostic (a drop, a
// failed persist, an eviction) that names the watch whose delivery failed.
// The watch id rides the display-only OriginWatchID field — never WatchID,
// which would subject the diagnostic to the orphan-tick drop once its watch
// detaches (see OriginWatchID's doc comment in jobs.go).
func watchSendDiagnosticNotification(watchID, jobID, reason string) delivery.JobNotification {
	n := delivery.WatchNotification(jobID, reason)
	n.OriginWatchID = watchID
	return n
}

func (jm *jobManager) watchNotificationFromWatch(cfg *watchConfig, jobID, reason string, root *provenance.Causal) delivery.JobNotification {
	return jm.watchNotificationWithDelivery(cfg, jobID, reason, root, "")
}

// watchNotificationWithDelivery is watchNotificationFromWatch with a delivery id
// on the notification's own lineage entry. A no-send condition fire carries
// one, so the runaway guard can count how many of this watch's fires an
// event descends from (conditionFireNotificationLocked).
func (jm *jobManager) watchNotificationWithDelivery(cfg *watchConfig, jobID, reason string, root *provenance.Causal, deliveryID string) delivery.JobNotification {
	n := delivery.WatchNotification(jobID, reason)
	if cfg == nil {
		return n
	}
	// Keep the note raw until delivery renders the block, so notes and
	// excerpts escape ampersands exactly once.
	n.Note = cfg.note
	// The originating watch rides a display-only field, never WatchID: the
	// session drops a non-terminal WatchID-bearing entry whose timer key no
	// longer resolves, and a condition watch's key slot is not its id — so a
	// stamped fire or teardown would vanish as an orphaned tick.
	n.OriginWatchID = cfg.watchID
	visibleSessionID := cfg.receiverSessionID
	if visibleSessionID == "" {
		visibleSessionID = jm.sessionID
	}
	n.Provenance = provenance.WithWatch(root, cfg.watchID, cfg.generation, deliveryID, visibleSessionID, jobID)
	if cfg.receiverSessionID != "" {
		n.ReceiverSessionID = cfg.receiverSessionID
		n.ReceiverNotify = cfg.receiverNotify
		n.ReceiverHoldWake = cfg.receiverHoldWake
	}
	return n
}

func (jm *jobManager) enqueueWatchNotifications(notifications []delivery.JobNotification) {
	_ = jm.enqueueNotifications(jm.routeWatchNotifications(notifications))
}

// routeWatchNotifications delivers every watch notification addressed to
// another session and RETURNS the ones bound for this session's own rail,
// rather than queueing them. A caller that has more to say about the same
// event (armFinalizedJob, which also has the job's terminal status) can then
// queue the whole group with one wake; enqueueWatchNotifications is the
// nothing-else-to-add case.
func (jm *jobManager) routeWatchNotifications(notifications []delivery.JobNotification) []delivery.JobNotification {
	if len(notifications) == 0 {
		return nil
	}
	jm.watchNotifyMu.Lock()
	defer jm.watchNotifyMu.Unlock()
	jm.mu.Lock()
	closing := jm.closing
	jm.mu.Unlock()
	if closing {
		return nil
	}
	var own []delivery.JobNotification
	type receiverGroup struct {
		sessionID string
		notify    func(delivery.JobNotification)
		hold      func() func()
		notices   []delivery.JobNotification
	}
	var receiverGroups []receiverGroup
	groupBySession := make(map[string]int)
	for _, n := range notifications {
		if n.ReceiverNotify != nil {
			if n.ReceiverHoldWake == nil {
				enqueue := n.ReceiverNotify
				n.ReceiverNotify = nil
				n.ReceiverHoldWake = nil
				enqueue(n)
				continue
			}
			group, ok := groupBySession[n.ReceiverSessionID]
			if !ok {
				group = len(receiverGroups)
				groupBySession[n.ReceiverSessionID] = group
				receiverGroups = append(receiverGroups, receiverGroup{
					sessionID: n.ReceiverSessionID,
					notify:    n.ReceiverNotify,
					hold:      n.ReceiverHoldWake,
				})
			}
			n.ReceiverNotify = nil
			n.ReceiverHoldWake = nil
			receiverGroups[group].notices = append(receiverGroups[group].notices, n)
			continue
		}
		if n.ReceiverSessionID != "" && n.ReceiverSessionID != jm.sessionID {
			continue
		}
		own = append(own, n)
	}
	for _, group := range receiverGroups {
		release := group.hold()
		func() {
			defer release()
			for _, n := range group.notices {
				group.notify(n)
			}
		}()
	}
	return own
}
