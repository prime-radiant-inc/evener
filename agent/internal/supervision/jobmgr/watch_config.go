package jobmgr

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/backoff"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/hubtool"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	watchpkg "primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/internal/sysmsg"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/shorthash"
	"slices"
	"strings"
	"time"
)

// WatchEventKindNames is the canonical, stable list of model-facing event-kind
// names job_watch accepts. DefJobWatch enumerates them in its description; the
// JobManager gates on them via modelEventKinds. Exported so the provider-side
// capabilityJobControl block (which cannot import agent/events) passes the same
// literal into DefJobWatch (Task 8).
var WatchEventKindNames = []string{"assistant.tool", "communicate", "job.notification"}

func AvailableEventKindNames() []string { return append([]string(nil), WatchEventKindNames...) }

const (
	WatchReadErrorMaxChars     = 256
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
	// RunawaySelfInfluenceDepth is the self-influence depth at which the runaway fuse trips.
	RunawaySelfInfluenceDepth = runawaySelfInfluenceDepth
	// maxStoppedRunawayFires bounds the fires a no-send watch remembers from
	// chains its runaway guard has stopped.
	maxStoppedRunawayFires = 64
)

// DelegateQuietWindow is how long a running delegate may emit no
// parent-observable activity before the quiet-job watchdog fires an owner
// notification, and the cadence on which that notification repeats while the
// delegate stays silent-and-running (one wake per further window, never a
// burst). DelegateQuietCheckInterval is how often the watchdog goroutine
// re-evaluates quiet duration. Both are package vars ONLY so tests can scale
// watchdog timing down; they are not config knobs. The production window is the
// 10 minutes the model-facing message names.
var (
	DelegateQuietWindow        = 10 * time.Minute
	DelegateQuietCheckInterval = 30 * time.Second
)

// QuietWatchdogMessage is the owner-notification reason a quiet running delegate
// triggers. quiet is the silence the wake reports: the first wake names the
// window, and each repeat of one silent stretch names the ongoing total.
func QuietWatchdogMessage(quiet time.Duration, lastActivity time.Time) string {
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

// WatchEndedUnfiredMessage is the single end-notice text a watch delivers on its
// own channel when its target went terminal without the watch ever firing. It
// names the target's terminal outcome because that outcome is the whole reason
// the condition can never match now.
func WatchEndedUnfiredMessage(target string, status jobstore.Status, reason string, outputBytes int64) string {
	return fmt.Sprintf(
		"watch ended: %s is terminal (status=%s reason=%s output_bytes=%d); condition never matched",
		target, status, reason, outputBytes,
	)
}

// watchLostAtRestartMessage is the end-notice text for a watch that died with
// its runtime while its target kept running — the shape reconcileLostJobs
// leaves alone, a job another session owns and recovers on its own restore.
// It is a DIFFERENT claim from WatchEndedUnfiredMessage's, not a variant of it:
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

// CallbackWatchesCancelledAtRestartMessage is the notice delivered when a restart ends callback watches.
var CallbackWatchesCancelledAtRestartMessage = callbackWatchesCancelledAtRestartMessage

var callbackWatchesCancelledAtRestartMessage = sysmsg.Notification("All your callback watches were cancelled because the agent restarted. No further deliveries will occur. If you still want a callback, re-register it with the job_watch tool.")

// watchLostAtRestartSessionMessage is the restart end-notice text for a
// session-target watch (source "self" or "parent"): its target is this
// session's own live event stream, not a job with a terminal outcome to
// report. The session itself keeps running past restart — only the watch's
// condition-tracking runtime is gone — so this is watchLostAtRestartMessage's
// claim (the target may still occur; nothing is watching for it), never
// WatchEndedUnfiredMessage's (there is no terminal outcome to name).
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
	hubSuspended       bool
	rosterRevision     uint64
	rosterBaseline     map[string]appwire.AttentionEntry
	rosterBound        bool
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
	// holdsRuntime marks a timer counted in Manager.timerHolds: from its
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

func (jm *Manager) appendWatchRegisteredEvent(cfg *watchConfig) error {
	return jm.appendWatchRegistryEvents([]jobstore.Event{watchRegisteredEvent(jm, cfg)})
}

func watchRegisteredEvent(jm *Manager, cfg *watchConfig) jobstore.Event {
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

func watchClearedEvent(jm *Manager, cfg *watchConfig, endReason string, deliveries int) jobstore.Event {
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

func (jm *Manager) appendWatchReplacementBatch(cfg *watchConfig, targets []watchConfigTerminalSnapshot, snapshots []watchSendTerminalSnapshot) error {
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

func (jm *Manager) appendWatchTeardownBatch(snapshots []watchSendTerminalSnapshot, targets []watchConfigTerminalSnapshot) error {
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

func (jm *Manager) appendWatchRegistryEvents(events []jobstore.Event) error {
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
// WatchHistoryCap bounds the recent-watch ring surfaced by job_list. Old entries
// are trimmed; the ring is a debugging aid, not a durable audit log.
const WatchHistoryCap = 16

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
func (jm *Manager) recordWatchEndedLocked(key watchKey, cfg *watchConfig, reason string) {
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
	if len(jm.watchHistory) > WatchHistoryCap {
		jm.watchHistory = jm.watchHistory[len(jm.watchHistory)-WatchHistoryCap:]
	}
}

// validateWatchConfig runs the target-independent validation a watch install must
// pass — condition presence, send target, and config build — and returns the built
// config. configureWatch routes install validation through it.
// Event-arg shape (validateWatchEventArgs) and session-target shape are validated by
// the caller.
func (jm *Manager) validateWatchConfig(a watch.Request, slot string) (*watchConfig, error) {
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

func (jm *Manager) ConfigureWatch(a watch.Request) (watch.Result, error) {
	return jm.configureWatchWithHooks(a, watchConfigureHooks{})
}

func (jm *Manager) configureWatchWithHooks(a watch.Request, hooks watchConfigureHooks) (watch.Result, error) {
	defer jm.PublishWatchActivity()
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
	return jm.installWatch(a, key, cfg, hooks)
}

// validateWatchRequest runs the checks a request must pass before it is
// entitled to an id. done reports that the request was answered here, as a
// terminal catch-up or a rejection, and result and err are its answer;
// otherwise the request is a valid install.
func (jm *Manager) validateWatchRequest(a watch.Request, key watchKey) (result watch.Result, done bool, err error) {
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
func (jm *Manager) installWatch(a watch.Request, key watchKey, cfg *watchConfig, hooks watchConfigureHooks) (watch.Result, error) {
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
func (jm *Manager) replaceWatch(key watchKey, existing, cfg *watchConfig) (watch.Result, error) {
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
func (jm *Manager) persistWatchReplacementLocked(key watchKey, cfg *watchConfig) (equal bool, detachedCfgs []*watchConfig, dropped []watchSendTerminalSnapshot, err error) {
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
func (jm *Manager) tryTerminalCatchup(a watch.Request, key watchKey) (watch.Result, bool, error) {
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

func (jm *Manager) validateWatchTarget(target string) error {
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
func (jm *Manager) terminalWatchTargetStatus(target string) (status jobstore.Status, reason string, terminal bool, err error) {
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

func (jm *Manager) ClearWatchByID(watchID string) (watch.Result, error) {
	return jm.clearWatchByIDMatching(watchID, func(cfg *watchConfig) bool {
		return watchConfigVisibleToSession(cfg, jm.sessionID)
	}, true)
}

func (jm *Manager) clearWatchByIDMatching(watchID string, allow func(*watchConfig) bool, allowDurable bool) (watch.Result, error) {
	return jm.clearWatchByIDMatchingWithReason(watchID, allow, allowDurable, "cleared")
}

// clearWatchByIDMatchingWithReason is the teardown clearWatchByIDMatching runs,
// with the end reason recorded in the durable clear event and the history ring
// as a parameter: a one-shot timer retires through the same sequence but is
// recorded as "fired" rather than "cleared".
func (jm *Manager) clearWatchByIDMatchingWithReason(watchID string, allow func(*watchConfig) bool, allowDurable bool, endReason string) (watch.Result, error) {
	defer jm.PublishWatchActivity()
	jm.mu.Lock()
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
		var clearReceiver string
		if allowDurable {
			var err error
			clearEvent, clearReceiver, err = jm.durableWatchClearEvent(watchID, endReason)
			if err != nil {
				jm.rollbackWatchConfigsRejecting(detachedCfgs)
				return watch.Result{}, err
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
			jm.noteWatchActivity(clearReceiver)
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
func (jm *Manager) watchConfigByIDWithFlushLocked(watchID string) (*watchConfig, bool) {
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
func (jm *Manager) WatchReceiverIdentity(watchID string) (receiverSessionID, receiverDelegateID string, found bool) {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	cfg, found := jm.watchConfigByIDWithFlushLocked(watchID)
	if !found || cfg == nil {
		return "", "", false
	}
	return cfg.receiverSessionID, cfg.receiverDelegateID, true
}

func (jm *Manager) HasWatchID(watchID string) (bool, error) {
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

func (jm *Manager) ClearReceiverWatchByID(watchID, receiverSessionID, receiverDelegateID string) (watch.Result, error) {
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

func (jm *Manager) durableWatchClearEvent(watchID, endReason string) (*jobstore.Event, string, error) {
	watches, err := jm.store.LoadWatches()
	if err != nil {
		return nil, "", err
	}
	w := watches[watchID]
	if w == nil || !w.Active || w.Generation == "" {
		return nil, "", nil
	}
	return &jobstore.Event{
		Kind:    jobstore.EventWatchCleared,
		TS:      jm.now(),
		WatchID: watchID,
		Watch: &jobstore.WatchEvent{
			Generation: w.Generation,
			EndReason:  endReason,
		},
	}, w.ReceiverSessionID, nil
}

// countWatchDeliveryLocked increments the model-facing delivery count for cfg
// and appends this delivery's instant to its bounded timeline ring, stamped
// from the job manager's clock. Counting and stamping happen together here so
// the count and the ring can never diverge. The caller must hold jm.mu.
func (jm *Manager) countWatchDeliveryLocked(cfg *watchConfig) {
	if cfg == nil {
		return
	}
	cfg.accounting.CountDelivery()
	jm.noteWatchActivity(cfg.receiverSessionID)
	cfg.accounting.StampDelivery(jm.now())
}

// liveTimerCountLocked counts installed timer watches. Caller holds jm.mu.
func (jm *Manager) liveTimerCountLocked() int {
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
func (jm *Manager) HasArmedWatch() bool {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	return jm.hasArmedWatchLocked()
}

// hasArmedWatchLocked reports whether any registered watch is still armed. A
// spent one-shot no longer fires, so only the not-yet-fired ones count. Caller
// holds jm.mu.
func (jm *Manager) hasArmedWatchLocked() bool {
	for cfg := range jm.watches.Values() {
		if !watchOneShotHasFired(cfg) {
			return true
		}
	}
	return false
}

func (jm *Manager) watchConfigByIDLocked(watchID string) (watchKey, *watchConfig, bool) {
	for key, cfg := range jm.watches.All() {
		if cfg != nil && cfg.watchID == watchID {
			return key, cfg, true
		}
	}
	return watchKey{}, nil, false
}

func (jm *Manager) pruneWatchedTargetWatchesLocked(jobID, reason string, now time.Time) []watchConfigTerminalSnapshot {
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

type expiredJobWatch struct {
	key       watchKey
	cfg       *watchConfig
	endReason string
}

func (jm *Manager) expireJobWatchesLocked(jobID string) ([]jobstore.Event, []expiredJobWatch, *provenance.Causal) {
	var registryEvents []jobstore.Event
	var expired []expiredJobWatch

	// The terminal job's record is still in jm.runs here (the caller removes it
	// after this returns), so its provenance is readable under the held lock
	// without the store fallback jobProvenanceForWatch would otherwise need.
	root := events.SessionEvent{SessionID: jm.sessionID}
	if run := jm.runs.Get(jobID); run != nil {
		root.Provenance = provenance.Clone(run.Rec.Provenance)
	}

	for key, cfg := range jm.watches.All() {
		if key.Target != jobID {
			continue
		}
		registryEvents = append(registryEvents, watchClearedEvent(jm, cfg, "auto_removed_terminal", cfg.accounting.Deliveries()))
		expired = append(expired, expiredJobWatch{key: key, cfg: cfg, endReason: "auto_removed_terminal"})
	}

	return registryEvents, expired, root.Provenance
}

func (jm *Manager) completeExpiredJobWatchesLocked(jobID string, expired []expiredJobWatch, rootProvenance *provenance.Causal) ([]delivery.JobNotification, []watchSendDelivery) {
	if len(expired) == 0 {
		return nil, nil
	}
	var notifications []delivery.JobNotification
	var deliveries []watchSendDelivery
	root := events.SessionEvent{SessionID: jm.sessionID, Provenance: provenance.Clone(rootProvenance)}
	endStatus, endReason, endOutputBytes := jm.terminalJobFactsLocked(jobID)
	for _, e := range expired {
		if jm.watches.Get(e.key) != e.cfg {
			continue
		}
		cfg := e.cfg
		spoke := watchEverDelivered(cfg)
		// There is no terminal flush for an output_match watch: the byte-window
		// scanner matches every byte as it arrives instead of waiting for a line
		// terminator, so nothing is ever left buffered when the job ends.
		if len(cfg.pending) != 0 {
			jm.rememberDetachedPendingLocked(cfg)
		}
		if !spoke {
			// The watch is ending without ever having put anything on its own
			// channel. Its watcher is waiting on a condition that can no longer
			// match, and for a cross-session send_to there is no owner-side
			// job-stopped notification to fall back on, so this one frame is the
			// only thing that ever tells it to stop waiting.
			//
			// It is teardown, not a condition fire, which settles both accounting
			// questions: it is not counted into cfg.accounting.Deliveries() (that count is what
			// reports "this watch never matched" to job_list), and it carries no
			// self-influence depth (a runaway fuse drop would silently reopen the
			// hole this frame exists to close, and one frame from a config that is
			// deleted on the next line cannot cascade).
			trigger := WatchEndedUnfiredMessage(jobID, endStatus, endReason, endOutputBytes)
			if cfg.send != nil {
				delivery := jm.watchSendSnapshot(cfg, jobID, trigger, root)
				delivery.allowAfterTerminalExpiry = true
				delivery.endNotice = true
				deliveries = append(deliveries, delivery)
				jm.rememberDetachedPendingLocked(cfg)
			} else {
				notifications = append(notifications, jm.watchNotificationFromWatch(cfg, jobID, trigger, root.Provenance))
			}
		}
		jm.recordWatchEndedLocked(e.key, e.cfg, e.endReason)
		closeWatchConfig(e.cfg)
		jm.watches.Remove(e.key)
	}
	return notifications, deliveries
}

// watchEverDelivered reports whether cfg has ever put a frame on its own
// channel. deliveries counts settled model-facing deliveries (no-send
// notifications immediately, sends when they settle); nextUpdateSeq rises once
// per send frame built, so a send that fired and is still in flight counts as
// spoken even though nothing has settled yet.
func watchEverDelivered(cfg *watchConfig) bool {
	return cfg != nil && (cfg.accounting.Deliveries() > 0 || cfg.nextUpdateSeq > 0)
}

// publishRestoredWatchActivity invalidates the receivers of the watches this
// restore ended (watchesLostAtRestore). The caller runs it once the restored
// runtime is installed, so a read made on the invalidation shows those watches
// ended. It notes every lost watch's receiver before publishing one batch;
// the flush still runs when no watch was lost, so any receiver already noted
// publishes now. The lost records stay intact for noticeUnrestoredWatchEnds
// later in the restore sequence.
func (jm *Manager) PublishRestoredWatchActivity() {
	if jm == nil {
		return
	}
	for _, watch := range jm.watchesLostAtRestore {
		jm.noteWatchActivity(watch.ReceiverSessionID)
	}
	jm.PublishWatchActivity()
}

// noticeUnrestoredWatchEnds is the restart-side half of the watch teardown
// contract completeExpiredJobWatchesLocked keeps on the live path. A no-send
// callback watch is process-local, so restore cancels it and tells its receiver
// through the durable steering queue. Send watches retain their separate
// restart end-notice path below.
//
// Callback cancellation is coalesced once per receiver session. A single notice
// is enough to tell an agent that every callback closure from the lost runtime is
// invalid, and avoids one startup reminder per watch.
//
// Send notices still require a recorded target and durable watch-send evidence:
// any watch-send frame ever persisted for that generation, settled or pending,
// means the watch already spoke.
//
// The target's state picks WHICH notice, and the two are different claims. A
// terminal target gets WatchEndedUnfiredMessage — the condition can never match
// again, and the terminal outcome is why. A target still running gets
// watchLostAtRestartMessage: reconcileLostJobs leaves foreign-owned records
// alone, so their owner recovers them and the condition may still occur, with
// nothing watching for it. Borrowing the terminal frame there would be a lie
// about a job that is still going.
//
// It must run AFTER reconcileLostJobs so a target lost with the runtime is
// already terminal, and it is idempotent — the notice it appends is itself a
// watch-send frame, so a repeat pass reads that watch as having spoken.
func (jm *Manager) NoticeUnrestoredWatchEnds() error {
	if len(jm.watchesLostAtRestore) == 0 {
		return nil
	}
	// A receiver that can't be routed to — its Session not yet reconstructed,
	// or gone for good — must not hold every OTHER lost watch's end notice
	// hostage. Log the aggregate and keep going; restore itself never fails on
	// a notification-delivery miss.
	if err := jm.NotifyRestartCancelledCallbackWatches(); err != nil && jm.emit != nil {
		jm.emit(events.EventWarning, events.WarningData{Message: fmt.Sprintf("restart callback cancellation: %v", err)}, nil)
	}
	targets := make(map[string]bool, len(jm.watchesLostAtRestore))
	for _, watch := range jm.watchesLostAtRestore {
		targets[watch.Target] = true
	}
	recs, err := jm.store.LoadJobsWhere(func(rec *jobstore.JobRecord) bool { return targets[rec.JobID] })
	if err != nil {
		return err
	}
	sends, err := jm.store.LoadEventsWhere(func(event *jobstore.Event) bool { return event.WatchSend != nil })
	if err != nil {
		return err
	}
	spoke := WatchGenerationsThatSpoke(sends)
	ended := make(map[WatchFrameOrigin]bool)
	for _, event := range sends {
		if event.WatchSend.EndNotice {
			ended[WatchFrameOrigin{WatchID: event.WatchSend.Key.WatchID, Generation: event.WatchSend.Key.WatchGeneration}] = true
		}
	}
	for _, watch := range jm.watchesLostAtRestore {
		origin := WatchFrameOrigin{WatchID: watch.WatchID, Generation: watch.Generation}
		if watch.SendTo == "" || ended[origin] || (!HubWatchLostAtRestart(watch) && spoke[origin]) {
			continue
		}
		var trigger string
		if HubWatchLostAtRestart(watch) {
			trigger = "watch ended: Manager runtime restarted; observation of " + watch.HubRef + " stopped, re-register if still needed"
		} else if watch.SourceDelegateID != "" {
			trigger = watchLostAtRestartDelegateMessage(watch.SourceDelegateID)
		} else if watchpkg.IsSessionTarget(watch.Target) {
			// A session-target watch (source "self" or "parent") has no job
			// record: its target is this session's own live event stream, not a
			// job with a terminal outcome. recs[watch.Target] would never match
			// (watch.Target is the "caller" alias), silently dropping the notice.
			// The session itself keeps running past restart, so this is
			// watchLostAtRestartMessage's claim, not WatchEndedUnfiredMessage's.
			trigger = watchLostAtRestartSessionMessage()
		} else {
			rec := recs[watch.Target]
			if rec == nil {
				continue
			}
			trigger = watchLostAtRestartMessage(watch.Target, rec.Status)
			if rec.Status.IsTerminal() {
				trigger = WatchEndedUnfiredMessage(watch.Target, rec.Status, rec.Reason, rec.OutputBytes)
			}
		}
		// A detached config, like the one restoreWatchSendPending rebuilds for
		// a pending frame: enough identity for the send rail to route and settle
		// this one frame, and never registered in the active set.
		cfg := &watchConfig{
			watchID:            watch.WatchID,
			sourcePublic:       watchpkg.PublicSource(watch.Source, watch.Target),
			receiverSessionID:  watch.ReceiverSessionID,
			receiverDelegateID: watch.ReceiverDelegateID,
			target:             watch.Target,
			send:               &watchpkg.Send{To: watch.SendTo},
			generation:         watch.Generation,
			pending:            make(map[jobstore.WatchSendKey]*jobstore.WatchSendState),
			sourceDelegateID:   watch.SourceDelegateID,
			sourceGeneration:   watch.SourceDelegateGeneration,
			stableReceiver:     watch.StableReceiver,
		}
		root := events.SessionEvent{SessionID: jm.sessionID, Provenance: jobProvenanceForWatch(jm, watch.Target)}
		jm.mu.Lock()
		delivery := jm.watchSendSnapshot(cfg, watch.Target, trigger, root)
		delivery.allowAfterTerminalExpiry = true
		delivery.endNotice = true
		jm.rememberDetachedPendingLocked(cfg)
		jm.mu.Unlock()
		// Teardown, not a condition fire: no delivery count and no self-influence
		// depth, for the reasons the live notice records.
		jm.recordWatchSendsAndKick([]watchSendDelivery{delivery})
	}
	return nil
}

func (jm *Manager) NotifyRestartCancelledCallbackWatches() error {
	receivers := make(map[string][]*jobstore.WatchRecord)
	for _, watch := range jm.watchesLostAtRestore {
		if watch == nil || watch.SendTo != "" {
			continue
		}
		receiver := strings.TrimSpace(watch.ReceiverSessionID)
		if receiver == "" {
			receiver = jm.sessionID
		}
		receivers[receiver] = append(receivers[receiver], watch)
	}
	if len(receivers) == 0 {
		return nil
	}

	ids := slices.Sorted(maps.Keys(receivers))
	// One receiver's route being unavailable must not stop the rest from being
	// told: collect every failure and keep notifying the remaining receivers,
	// so a single unroutable session can never suppress a legitimate notice to
	// another.
	var errs []error
	for _, receiver := range ids {
		attentionID := restartCancelledCallbackWatchAttentionID(receiver, receivers[receiver])
		// A STABLE delegate receiver takes the notice as durable typed watch
		// attention. Its steering queue cannot carry it: only a leased
		// generation presents a watch notice, and the notice names a watch, so
		// presenting it unleased would both misreport it and leave the row
		// pending. The attention row is a watch row, so an unleased projection
		// withholds it and the arm wakes the generation that may present it.
		// Every other receiver keeps the steering fallback: its wake carries
		// ordinary steering just fine and it holds no leased generation to arm.
		if jm.watchAttention != nil && jm.watchAttention(receiver, attentionID, callbackWatchesCancelledAtRestartMessage) {
			continue
		}
		if jm.notifySystem != nil {
			if !jm.notifySystem(receiver, callbackWatchesCancelledAtRestartMessage) {
				errs = append(errs, fmt.Errorf("route callback cancellation notification to session %q: session unavailable", receiver))
			}
			continue
		}
		// Job-manager-only tests and legacy restore fixtures have no Session
		// tree to route through. Keep their local notification behavior on the
		// standard queue; production managers always install notifySystem.
		if receiver != jm.sessionID || jm.enqueue == nil {
			errs = append(errs, fmt.Errorf("route callback cancellation notification to session %q: no system-notification route", receiver))
			continue
		}
		jm.enqueue(delivery.JobNotification{Kind: delivery.JobNotificationKindWatch, Status: delivery.JobNotificationEventWatch, Reason: callbackWatchesCancelledAtRestartMessage})
	}
	return errors.Join(errs...)
}

// restartCancelledCallbackWatchAttentionID is the durable attention identity of
// the restart-cancelled callback notice one receiver takes. The notice is
// per-receiver, not per-watch -- cancellation is coalesced once per receiver --
// so the receiver and the CANCELLED GENERATIONS together name it.
//
// The generations are what tell two batches apart. A receiver that already took
// the notice has a resolved row under the old identity, and the append would
// deduplicate a new batch against it: no row, no wake, and the delegate never
// hears that the watches it registered since then are gone. Keying on the batch
// makes a later restart's cancellations a new item while a retry of the SAME
// batch still derives the identity its row already holds.
//
// The identity is sorted and hashed so it is stable however the batch was
// ordered, and it stays one row however many watches one restart cancels.
// RestartCancelledCallbackWatchAttentionID computes the durable attention ID
// for a restart-cancelled callback watch batch.
func RestartCancelledCallbackWatchAttentionID(receiverSessionID string, cancelled []*jobstore.WatchRecord) string {
	return restartCancelledCallbackWatchAttentionID(receiverSessionID, cancelled)
}

func restartCancelledCallbackWatchAttentionID(receiverSessionID string, cancelled []*jobstore.WatchRecord) string {
	origins := make([]string, 0, len(cancelled))
	for _, watch := range cancelled {
		if watch == nil {
			continue
		}
		origins = append(origins, watch.WatchID+"@"+watch.Generation)
	}
	slices.Sort(origins)
	return watch.SendAttentionPrefix + "restart_cancelled_callback_watches:" + receiverSessionID + ":" + shorthash.Sum([]byte(strings.Join(origins, "\n")))
}

// WatchFrameOrigin identifies the watch config a durable watch-send frame came
// from. The generation is part of it because a replaced watch reuses neither id
// nor generation, and a frame from a predecessor says nothing about its successor.
type WatchFrameOrigin struct {
	WatchID    string
	Generation string
}

// WatchGenerationsThatSpoke folds the durable evidence that a watch put a frame
// on its own channel: every persisted watch-send frame, pending or settled. It
// is the restore-side reading of watchEverDelivered, which asks the same
// question of a live config's counters.
func WatchGenerationsThatSpoke(stored []jobstore.Event) map[WatchFrameOrigin]bool {
	spoke := make(map[WatchFrameOrigin]bool)
	for _, event := range stored {
		if event.WatchSend == nil {
			continue
		}
		spoke[WatchFrameOrigin{WatchID: event.WatchSend.Key.WatchID, Generation: event.WatchSend.Key.WatchGeneration}] = true
	}
	return spoke
}

// terminalJobFactsLocked reads the watched job's terminal outcome for the
// end-notice text. The caller holds jm.mu and runs inside the finalize path,
// before the run record is deleted, so the terminal is still reachable.
func (jm *Manager) terminalJobFactsLocked(jobID string) (status jobstore.Status, reason string, outputBytes int64) {
	run := jm.runs.Get(jobID)
	if run == nil || run.Terminal == nil {
		return "", "", 0
	}
	return run.Terminal.Status, run.Terminal.Reason, run.Terminal.OutputBytes
}

func (jm *Manager) startProgressTimer(key watchKey, cfg *watchConfig, stop <-chan struct{}) {
	if cfg == nil || cfg.progressIntervalMS <= 0 || stop == nil {
		return
	}
	interval := time.Duration(cfg.progressIntervalMS) * time.Millisecond
	ticker := jm.clock.NewTicker(interval)

	go func() {
		defer ticker.Stop()

		for {
			select {
			case <-ticker.C():
				if !jm.fireProgressTick(key, cfg) {
					return
				}
			case <-stop:
				return
			}
		}
	}()
}

// runOutputBytesLocked reports a running job's lifetime output length — the same
// offset space the output matcher scans in — or 0 for a nil run. It is the
// cursor a progress tick compares against, not a new one: jobstore.OutputStore
// already owns the count, and job.Listing.Live reports the same value as a
// running job's OutputBytes. The store's mutex is independent of jm.mu and takes no
// callback into the manager, so reading it under jm.mu cannot invert a lock
// order. The caller must hold jm.mu.
func runOutputBytesLocked(run *job.Run) int64 {
	if run == nil || run.Output == nil {
		return 0
	}
	return run.Output.Len()
}

func (jm *Manager) fireProgressTick(key watchKey, cfg *watchConfig) bool {
	defer jm.PublishWatchActivity()
	release, err := jm.beginRetirementMutation("watch")
	if err != nil {
		// Refusal must not consume the firing or end its registration. If a
		// tentative claim aborts, the existing ticker retries normally.
		return true
	}
	defer release()
	var notifications []delivery.JobNotification
	var deliveries []watchSendDelivery

	root := events.SessionEvent{SessionID: jm.sessionID, Provenance: jobProvenanceForWatch(jm, cfg.target)}
	jm.mu.Lock()
	run := jm.runs.Get(cfg.target)
	snap := watch.Tick{
		Closing:             jm.closing,
		StillRegistered:     jm.watches.Get(key) == cfg,
		SessionTarget:       watch.IsSessionTarget(cfg.target),
		TargetRunning:       run != nil,
		HasSend:             cfg.send != nil,
		OneShot:             cfg.oneShot,
		Timer:               cfg.timer,
		TargetOutputBytes:   runOutputBytesLocked(run),
		Target:              cfg.target,
		TargetTransitioning: run.IsTransitioningLocked(),
	}
	dec := cfg.clock.DecideTick(snap)
	if dec.Fire || dec.Coalesce {
		cfg.clock.RecordTick(dec, jm.now(), snap.TargetOutputBytes)
	}
	if !dec.Fire && !dec.EndOneShot {
		jm.mu.Unlock()
		return dec.KeepAlive
	}
	if dec.SendDelivery {
		deliveries = append(deliveries, jm.watchSendSnapshot(cfg, cfg.target, "progress_tick", root).withSelfInfluence(jm.classifySelfInfluenceLocked(cfg, root.Provenance)))
	}
	if dec.Notify {
		reason := "progress_tick"
		if cfg.timer {
			reason = "repeat"
			if cfg.oneShot {
				reason = "after"
			}
		}
		n := jm.watchNotificationFromWatch(cfg, dec.NotifyJobID, reason, root.Provenance)
		// The identity of this fire, taken before countWatchDeliveryLocked below
		// counts it, and 1-based because deferredWatchAttentionID reads a
		// non-positive ordinal as "no ordinal". Every progress tick is its own
		// delivery, timer or not: two ticks of one watch differ here and nowhere
		// else, so without this a second tick re-derives the first tick's
		// durable attention identity -- same watch, same job, same reason -- and
		// the reuse is either a silent no-op or a conflicting-content error. A
		// coalesced batch keeps the first fire's value because the queue entry
		// is the survivor (appendOrFoldJobNotificationLocked).
		n.OriginWatchID, n.DeliveryOrdinal = cfg.watchID, cfg.accounting.Deliveries()+1
		if cfg.timer {
			n.WatchID, n.Fires, n.IntervalSeconds, n.Terminal = cfg.watchID, 1, cfg.timerSeconds, cfg.oneShot
		}
		notifications = append(notifications, n)
		// A periodic tick is a clock, not a condition fire.
		jm.countWatchDeliveryLocked(cfg)
	}
	emitting := len(notifications) > 0
	if emitting {
		jm.noticesInFlight++
		jm.timerHolds.Add(1)
	}
	jm.mu.Unlock()

	// A one-shot ends on the tick that fires it, or on a later tick retrying an
	// end that did not persist. An end that lands stops the ticker with the
	// watch; one that fails keeps it armed for the next retry.
	if dec.EndOneShot {
		dec.KeepAlive = !jm.endFiredOneShot(cfg)
		if dec.KeepAlive {
			jm.markOneShotFiredPendingEnd(cfg)
		}
	}
	jm.enqueueWatchNotifications(notifications)
	jm.recordWatchSendsAndKick(deliveries)
	if emitting {
		jm.timerHolds.Add(-1)
		jm.noteNoticeEmission(-1)
	}
	return dec.KeepAlive
}

// endFiredOneShot retires a one-shot timer after its only fire through the
// same snapshot, persist, detach sequence clearWatch uses, recorded with end
// reason "fired" so history distinguishes it from a clear. Called with jm.mu
// released; the fire's notification is enqueued by the caller afterwards. It
// reports whether the end persisted; a failure is warned about and left for the
// caller to retry.
func (jm *Manager) endFiredOneShot(cfg *watchConfig) bool {
	if _, err := jm.clearWatchByIDMatchingWithReason(cfg.watchID, func(c *watchConfig) bool { return c == cfg }, true, "fired"); err != nil {
		if jm.emit != nil {
			jm.emit(events.EventWarning, events.WarningData{
				Message: fmt.Sprintf("job_watch: one-shot %s fired but its teardown did not persist: %v", cfg.watchID, err),
			}, nil)
		}
		return false
	}
	return true
}

// markOneShotFiredPendingEnd records that a one-shot has spent its single fire
// and still owes a durable end, so the next tick retries the teardown without
// delivering again. It can never fire again, so it stops holding the runtime.
func (jm *Manager) markOneShotFiredPendingEnd(cfg *watchConfig) {
	if cfg == nil {
		return
	}
	jm.mu.Lock()
	defer jm.mu.Unlock()
	cfg.clock.MarkEndPending()
	jm.endTimerHoldLocked(cfg)
}

// holdRuntimeForTimerLocked counts a newly installed timer as work of this
// runtime. Timers watch only their own session, so every timer here is the
// session's own; no other watch holds a runtime. The caller holds jm.mu.
func (jm *Manager) holdRuntimeForTimerLocked(cfg *watchConfig) {
	if !cfg.timer || cfg.holdsRuntime {
		return
	}
	cfg.holdsRuntime = true
	jm.timerHolds.Add(1)
}

// endTimerHoldLocked ends cfg's hold, once. The caller holds jm.mu.
func (jm *Manager) endTimerHoldLocked(cfg *watchConfig) {
	if !cfg.holdsRuntime {
		return
	}
	cfg.holdsRuntime = false
	jm.timerHolds.Add(-1)
}

// holdsRuntimeForTimer reports whether this manager holds its runtime for an
// armed timer or a notice from one still in flight.
func (jm *Manager) HoldsRuntimeForTimer() bool {
	return jm.timerHolds.Load() > 0
}

// endOwnTimerWatches detaches every timer this session armed for itself and
// queues its end record as owed. It reports whether any timer ended in memory.
func (jm *Manager) EndOwnTimerWatches() bool {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	ended := false
	for key, cfg := range jm.watches.All() {
		if !cfg.timer {
			continue
		}
		target := watchConfigTerminalSnapshot{key: key, cfg: cfg, endReason: "cleared", deliveries: cfg.accounting.Deliveries()}
		jm.detachWatchConfigSnapshotLocked(target)
		jm.owedTimerEnds = append(jm.owedTimerEnds, target)
		ended = true
	}
	return ended
}

// recordOwedTimerEnds writes the end records of timers that already ended in
// memory. Records the journal refuses stay owed and are retried at a capped
// backoff until the manager closes. An owed record is not work and does not
// hold the delegate's runtime: a restore ends every registration the journal
// still calls active. While the disk refuses, it can hold the daemon from
// retiring.
func (jm *Manager) RecordOwedTimerEnds() error {
	jm.mu.Lock()
	owed := jm.owedTimerEnds
	jm.owedTimerEnds = nil
	jm.mu.Unlock()
	if len(owed) == 0 {
		return nil
	}
	err := jm.appendTimerEnds(owed)
	jm.mu.Lock()
	defer jm.mu.Unlock()
	if err == nil {
		if len(jm.owedTimerEnds) == 0 {
			jm.owedTimerEndRetry.Reset()
		}
		return nil
	}
	jm.owedTimerEnds = append(owed, jm.owedTimerEnds...)
	if jm.closing {
		return err
	}
	delay, generation := jm.owedTimerEndRetry.Arm()
	jm.owedTimerEndRetry.Settle(true, delay, backoff.MaxDelay)
	jm.clock.AfterFunc(delay, func() {
		jm.mu.Lock()
		current := !jm.closing && jm.owedTimerEndRetry.Fire(generation)
		jm.mu.Unlock()
		if current {
			_ = jm.RecordOwedTimerEnds()
		}
	})
	return err
}

// appendTimerEnds appends an end record for each timer the journal still calls
// active, so a timer whose end another path recorded gets no second one. It takes no
// retirement lease: a lease restarts the idle interval, so retries against a
// refusing disk would keep the process for ever, and a release that overtakes
// the append only leaves the end to the restore.
func (jm *Manager) appendTimerEnds(ended []watchConfigTerminalSnapshot) error {
	watches, err := jm.store.LoadWatches()
	if err != nil {
		return err
	}
	unrecorded := slices.DeleteFunc(slices.Clone(ended), func(target watchConfigTerminalSnapshot) bool {
		record := watches[target.cfg.watchID]
		return record == nil || !record.Active
	})
	return jm.appendWatchTeardownBatch(nil, unrecorded)
}

const HubRosterWatchKey = "hub:roster"
const hubRosterWatchKey = HubRosterWatchKey

type HubAnswerLookup func(ref, instance, generation, ancestor, candidate string) (bool, error)
type hubAnswerLookup = HubAnswerLookup

// A roster occupies one ordinary live-watch slot and journal identity. Its
// source is top_level, while the reserved target keys its registration.
// note rides its frames like any watch's payload.
func (jm *Manager) ConfigureHubRosterWatch(ctx context.Context, caller, note string) (watch.Result, error) {
	a := watch.Request{Target: hubRosterWatchKey, Source: hubRosterWatchKey, Send: &watch.Send{To: watch.Caller}, ReceiverSendInternal: true, Note: note}
	cfg, err := newWatchConfig(a, jm.now(), "")
	if err != nil {
		return watch.Result{}, err
	}
	cfg.sourcePublic = "top_level"
	cfg.hubRef, cfg.hubCaller = hubRosterWatchKey, caller
	cfg.configHash += ":top_level:" + caller
	key := watchKey{VisibleSessionID: jm.sessionID, Target: hubRosterWatchKey, SendTo: watch.Caller}
	jm.mu.Lock()
	if err := ctx.Err(); err != nil {
		jm.mu.Unlock()
		return watch.Result{}, err
	}
	existing := jm.watches.Get(key)
	if existing == nil && jm.watches.Len() >= maxLiveWatches {
		jm.mu.Unlock()
		return watch.Result{}, errors.New("invalid_request: too many live watches")
	}
	equal, detached, dropped, err := jm.persistWatchReplacementLocked(key, cfg)
	if err != nil {
		jm.mu.Unlock()
		return watch.Result{}, err
	}
	if equal {
		cfg = existing
	} else {
		if existing != nil {
			jm.recordWatchEndedLocked(key, existing, "replaced")
			closeWatchConfig(existing)
		}
		jm.watches.Put(key, cfg)
	}
	result := watchResultFromConfig(cfg, existing != nil && !equal)
	jm.mu.Unlock()
	jm.removeWatchSendTerminalSnapshots(dropped)
	jm.forgetDetachedWatchSendConfigsIfEmpty(detached)
	return result, nil
}

// A transport rebind restarts hub revisions, but keeps the old baseline until
// its replacement snapshot arrives so unchanged entries do not wake the Manager.
func (jm *Manager) ResetHubRosterRevision(id string) {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	if _, cfg, ok := jm.watchConfigByIDLocked(id); ok && cfg.hubRef == hubRosterWatchKey {
		cfg.rosterBound = false
	}
}

func (jm *Manager) OnHubRoster(id string, update appwire.SessionWatchUpdate) error {
	if update.Roster == nil {
		return nil
	}
	r := update.Roster
	jm.mu.Lock()
	_, cfg, ok := jm.watchConfigByIDLocked(id)
	if !ok || cfg.hubRef != hubRosterWatchKey || cfg.rejectingDelivery || (cfg.rosterBound && r.Revision <= cfg.rosterRevision) {
		jm.mu.Unlock()
		return nil
	}
	cfg.rosterRevision, cfg.rosterBound = r.Revision, true
	var changed []appwire.RosterEvent
	deliverInitial := r.Initial && (cfg.rosterBaseline == nil || cfg.rosterNeedsResync)
	switch {
	case r.Resync:
		alreadyResync := cfg.rosterNeedsResync
		cfg.rosterBaseline = nil
		cfg.rosterNeedsResync = true
		if alreadyResync {
			jm.mu.Unlock()
			return nil
		}
	case r.Initial:
		cfg.rosterNeedsResync = false
		next := make(map[string]appwire.AttentionEntry, len(r.Events))
		for _, event := range r.Events {
			if event.Ref == "" {
				continue
			}
			next[event.Ref] = appwire.CloneAttentionEntry(event.AttentionEntry)
			old, known := cfg.rosterBaseline[event.Ref]
			// Fresh observation time alone is not a new roster fact on rebind.
			old.PublishedAt = event.PublishedAt
			if !known || !appwire.EqualAttentionEntry(old, event.AttentionEntry) {
				if !deliverInitial && (!known || old.ID != event.ID || old.RosterInstanceID != event.RosterInstanceID) {
					event.Kind = "new"
				}
				changed = append(changed, event)
			}
		}
		for ref, old := range cfg.rosterBaseline {
			if _, present := next[ref]; !present {
				changed = append(changed, appwire.RosterEvent{AttentionEntry: old, Kind: "disappeared"})
			}
		}
		cfg.rosterBaseline = next
	default:
		if cfg.rosterBaseline == nil {
			if !cfg.rosterNeedsResync {
				cfg.rosterBaseline = make(map[string]appwire.AttentionEntry)
			}
		}
		for _, event := range r.Events {
			if event.Ref == "" {
				continue
			}
			if !cfg.rosterNeedsResync {
				if event.Kind == "disappeared" {
					delete(cfg.rosterBaseline, event.Ref)
				} else {
					cfg.rosterBaseline[event.Ref] = appwire.CloneAttentionEntry(event.AttentionEntry)
				}
			}
			changed = append(changed, event)
		}
	}
	if !r.Resync && !deliverInitial && len(changed) == 0 {
		jm.mu.Unlock()
		return nil
	}
	snapshot := *r
	snapshot.Initial, snapshot.Events = deliverInitial, changed
	trigger, payload, err := watch.RosterSegment(snapshot)
	if err != nil {
		jm.mu.Unlock()
		return err
	}
	delivery := jm.watchSendSnapshot(cfg, hubRosterWatchKey, trigger, events.SessionEvent{SessionID: jm.sessionID})
	delivery.rosterPayload = payload
	delivery.rosterRevision = snapshot.Revision
	jm.mu.Unlock()
	if err := jm.recordWatchSendsAndKickErr([]watchSendDelivery{delivery}); err != nil {
		jm.mu.Lock()
		// The baseline advanced before persistence. A fresh snapshot must now
		// replace it authoritatively, even if the hub restarts its revisions.
		if _, current, ok := jm.watchConfigByIDLocked(id); ok && current.hubRef == hubRosterWatchKey {
			current.rosterBaseline = nil
			current.rosterNeedsResync = true
			current.rosterRevision, current.rosterBound = 0, false
		}
		jm.mu.Unlock()
		return err
	}
	return nil
}

// Hub watches use the same journal, pending-send rail and watch ID as ordinary
// watches. Their source is a canonical ref, not a local job or event stream.
// caller names the Manager whose binding admitted the watch; the durable
// identity keys on the target triple plus that caller, so two Managers
// watching the same target keep distinct watches. note is the ordinary
// payload and rides every delivery; every > 0 throttles observation fires of
// the single selected kind, the ordinary every-Nth semantics applied to hub
// observations.
func (jm *Manager) ConfigureHubWatchContext(ctx context.Context, ref, instance, generation, caller string, selectors []string, completion bool, note string, every int) (watch.Result, error) {
	if ref == "" || instance == "" || generation == "" || caller == "" {
		return watch.Result{}, errors.New("source_not_watchable: authoritative hub target generation and Manager caller are required")
	}
	if err := hubtool.ValidateWatchSelectors(selectors, completion, every); err != nil {
		return watch.Result{}, err
	}
	a := watch.Request{Target: ref, Source: ref, Send: &watch.Send{To: watch.Caller}, ReceiverSendInternal: true, Note: note}
	cfg, err := newWatchConfig(a, jm.now(), "")
	if err != nil {
		return watch.Result{}, err
	}
	cfg.events = watch.CanonicalEvents(selectors)
	// The every-Nth count for hub observations shares the ordinary path's
	// counter: the ordinary evaluator never advances it for a hub config,
	// because its target (a session ref) is never an active watch target and
	// its triggerKind stays unset.
	cfg.triggerEvery = every
	cfg.hubRef, cfg.hubInstance, cfg.hubGeneration, cfg.hubCaller, cfg.hubCompletion = ref, instance, generation, caller, completion
	cfg.configHash = fmt.Sprintf("%s:%s:%s:%s:%s:%v:%v:%d", cfg.configHash, ref, instance, generation, caller, cfg.events, completion, every)
	key := watchKey{VisibleSessionID: jm.sessionID, Target: ref, SendTo: watch.Caller}
	jm.mu.Lock()
	if err := ctx.Err(); err != nil {
		jm.mu.Unlock()
		return watch.Result{}, err
	}
	existing := jm.watches.Get(key)
	if existing == nil && jm.watches.Len() >= maxLiveWatches {
		jm.mu.Unlock()
		return watch.Result{}, errors.New("invalid_request: too many live watches")
	}
	equal, detachedCfgs, dropped, err := jm.persistWatchReplacementLocked(key, cfg)
	if err != nil {
		jm.mu.Unlock()
		return watch.Result{}, err
	}
	if equal {
		cfg = existing
	} else {
		if existing != nil {
			jm.recordWatchEndedLocked(key, existing, "replaced")
			closeWatchConfig(existing)
		}
		jm.watches.Put(key, cfg)
	}
	result := watchResultFromConfig(cfg, existing != nil && !equal)
	jm.mu.Unlock()
	jm.removeWatchSendTerminalSnapshots(dropped)
	jm.forgetDetachedWatchSendConfigsIfEmpty(detachedCfgs)
	return result, nil
}

// onHubObservationLookup accepts evidence from the bound serving generation.
// Turn identity, not the serving boot, selects recorded completion evidence.
// The terminal send is persisted with the watch's clear, then its wake token is
// queued, and only then does the live ended row appear. recorded means the
// evidence came from an already validated snapshot: its execution provenance
// need not name the current serving boot, so missing provenance is not filled
// with the subscription's identity.
func (jm *Manager) OnHubObservationLookup(watchID string, update appwire.SessionWatchUpdate, recorded bool, lookup hubAnswerLookup) error {
	return jm.OnHubObservationPayload(watchID, update, recorded, lookup, nil)
}

// onHubObservationPayload is the observation rail's single delivery path.
// observation carries the frame payload a snapshot replay has already decoded
// for the update it synthesizes; a live notification decodes its own.
func (jm *Manager) OnHubObservationPayload(watchID string, update appwire.SessionWatchUpdate, recorded bool, lookup hubAnswerLookup, observation *watch.HubObservation) error {
	if observation == nil {
		observation = hubObservationFrameFor(update)
	}
	jm.mu.Lock()
	_, cfg, ok := jm.watchConfigByIDLocked(watchID)
	if !ok || cfg.hubRef == "" {
		jm.mu.Unlock()
		return nil
	}
	if update.Notification != nil && update.Notification.Method == appwire.NotifyEvenerThreadResync {
		jm.mu.Unlock()
		// A resync re-reads authoritative state while the notification drain
		// continues: the hub runtime refreshes right after forwarding the
		// notification, and the snapshot from that re-read resumes the watch
		// and replays recorded evidence (deduplicated by hubSeen). It is not
		// an observation loss, so it owes no interruption notice.
		return nil
	}
	if update.Snapshot != nil {
		read := update.Snapshot
		if read.Thread.Evener.Ref != cfg.hubRef || read.Thread.Evener.InstanceID != cfg.hubInstance || read.BootGeneration != cfg.hubGeneration {
			jm.mu.Unlock()
			return nil
		}
		if !cfg.hubTurnBound {
			cfg.hubTurnID = read.Thread.Evener.ActiveTurnID
			if cfg.hubTurnID == "" && read.Thread.Evener.AwaitingAnswer {
				// A fresh watch bound after quiet background wakes must anchor
				// on the paused send_and_await_answer execution so the eventual
				// reply (which links back to that paused turn) settles completion.
				cfg.hubTurnID = read.Thread.Evener.AwaitingAnswerTurnID
				if cfg.hubTurnID == "" {
					// Daemons built before 2026-12-05 set AwaitingAnswer without
					// AwaitingAnswerTurnID; scan the snapshot page for them.
					cfg.hubTurnID = latestAcceptedAwaitAnswerTurnID(read.Thread.Turns)
				}
			}
			if cfg.hubTurnID == "" {
				// The indexed read classifies execution spans independently of the
				// item window, which may end with non-execution history turns.
				cfg.hubTurnID = read.LatestExecutionTurnID
			}
			cfg.hubTurnBound = cfg.hubTurnID != ""
		}
		// Seed the tracked status from the authoritative snapshot and refresh
		// it on every resync, so the first live transition carries the status
		// it replaced.
		if status := read.Thread.Status.Type; status != "" {
			cfg.hubStatus = status
		}
		cfg.hubSuspended = false
		jm.mu.Unlock()
		if update.Snapshot.Thread.Evener.AskPending {
			question := update.Metadata
			pending := update.Snapshot.Thread.Evener.PendingQuestion
			// A settled ask has no active turn: its own turn, when the daemon
			// reported one, is the ended turn the live status notification
			// names, and it identifies the entry too.
			turnID := update.Snapshot.Thread.Evener.ActiveTurnID
			if turnID == "" && pending != nil {
				turnID = pending.TurnID
			}
			question.EntryID = "question:" + turnID
			payload := watch.HubObservation{
				Event: "question",
				Status: &appwire.ThreadStatusChangedParams{
					Status:       read.Thread.Status,
					ActiveTurnID: read.Thread.Evener.ActiveTurnID,
				},
				Question: pending,
			}
			if pending != nil {
				identity := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%d", pending.Question, pending.Count)))
				question.EntryID += ":" + hex.EncodeToString(identity[:])
				if payload.Status.ActiveTurnID == "" {
					payload.Status.EndedTurnID = pending.TurnID
				}
			}
			question.CausalKnown = true
			if err := jm.OnHubObservationPayload(watchID, appwire.SessionWatchUpdate{Metadata: question, Event: "question"}, false, nil, &payload); err != nil {
				return err
			}
		}
		for _, escalation := range update.Snapshot.Thread.Evener.PendingEscalations {
			approval := update.Metadata
			approval.EntryID = "approval:" + escalation.EscalationID
			approval.CausalKnown = true
			pending := escalation
			payload := watch.HubObservation{Event: "approval", Approval: &pending}
			if err := jm.OnHubObservationPayload(watchID, appwire.SessionWatchUpdate{Metadata: approval, Event: "approval"}, false, nil, &payload); err != nil {
				return err
			}
		}
		for _, turn := range update.Snapshot.Thread.Turns {
			for _, item := range turn.Items {
				if item.Observation == nil {
					continue
				}
				meta := *item.Observation
				if meta.EntryID == "" {
					meta.EntryID = item.TranscriptKey
					if meta.EntryID == "" {
						meta.EntryID = item.ID
					}
				}
				if meta.TurnID == "" {
					meta.TurnID = turn.ID
				}
				u := appwire.SessionWatchUpdate{Metadata: meta, Event: "communicate"}
				if err := jm.OnHubObservationPayload(watchID, u, true, lookup, nil); err != nil {
					return err
				}
			}
		}
		return nil
	}
	m := update.Metadata
	if len(m.AnswerToTurnIDs) != 0 {
		jm.mu.Unlock()
		return nil // Answer input is history evidence, not a communicate event.
	}
	if !recorded && (m.Ref != cfg.hubRef || m.InstanceID != cfg.hubInstance || m.GenerationID != cfg.hubGeneration) {
		jm.mu.Unlock()
		return nil
	}
	switch update.Event {
	case "", "status", "question", "approval", "communicate":
	default:
		jm.mu.Unlock()
		return fmt.Errorf("unsupported hub observation %q; re-register", update.Event)
	}
	// Delivery identity belongs to this subscription, not the historical boot.
	identityMetadata := m
	identityMetadata.InstanceID, identityMetadata.GenerationID = cfg.hubInstance, cfg.hubGeneration
	entryIdentity := hubObservationIdentity(identityMetadata)
	if entryIdentity == "" {
		jm.mu.Unlock()
		return nil
	}
	if !cfg.hubTurnBound && m.TurnID != "" {
		cfg.hubTurnID, cfg.hubTurnBound = m.TurnID, true
	}
	matchingTurn := !cfg.hubTurnBound || m.TurnID == cfg.hubTurnID
	// The projection supplies acceptance on the displayed reply, whether it
	// came from a communicate call or from accepted tool-free root prose.
	// Historical waits are never completion evidence, even when accepted.
	terminal := cfg.hubCompletion && m.CausalKnown && m.TerminalAccepted != nil && *m.TerminalAccepted && m.EndTurn && (m.EndReason == "done" || m.EndReason == "")
	if terminal && !matchingTurn && m.TurnID != "" && lookup != nil {
		bound := cfg.hubTurnID
		ref, instance, generation := cfg.hubRef, cfg.hubInstance, cfg.hubGeneration
		jm.mu.Unlock()
		matches, err := lookup(ref, instance, generation, bound, m.TurnID)
		jm.mu.Lock()
		_, current, present := jm.watchConfigByIDLocked(watchID)
		if !present || current != cfg || cfg.rejectingDelivery || cfg.hubTurnID != bound || cfg.hubRef != ref || cfg.hubInstance != instance || cfg.hubGeneration != generation {
			jm.mu.Unlock()
			return nil
		}
		if err != nil {
			jm.mu.Unlock()
			return err
		}
		matchingTurn = matches
	}
	complete := terminal && matchingTurn
	identity := entryIdentity + ":" + update.Event
	if complete {
		// One recorded entry can first arrive without an acceptance verdict.
		// Its later terminal verdict must not inherit the earlier event's dedup.
		identity += ":completed"
	}
	if cfg.hubSeen == nil {
		cfg.hubSeen = map[string]bool{}
	}
	if cfg.hubSeen[identity] {
		jm.mu.Unlock()
		return nil
	}
	event := update.Event
	if event == "" && len(cfg.events) == 1 {
		event = cfg.events[0]
	}
	selected := slices.Contains(cfg.events, event)
	if !m.CausalKnown {
		complete = false
		event = "replay gap: unknown causality"
		selected = true
	}
	if !selected && !complete {
		jm.mu.Unlock()
		return nil
	}
	// The tracked status advances before the every-Nth throttle: a suppressed
	// status still moves it, so the next delivered frame names the transition
	// the session actually made. On shutdown the daemon emits
	// thread/status/changed(closed) immediately before thread/closed; the pair
	// is one transition, and the close frame owns it, so the baseline holds
	// through the status half and advances when the close arrives.
	if observation != nil && observation.Event == "status" {
		observation.PreviousStatus = cfg.hubStatus
		if next := observation.StatusType(); next != "" && (next != appwire.ThreadStatusClosed || observation.Closed) {
			cfg.hubStatus = next
		}
	}
	// every throttles matching observations the way the ordinary path's
	// every-Nth trigger does: each Nth selected observation delivers, the rest
	// count silently and are not condition fires, as on the ordinary path. A
	// suppressed observation commits its dedup marker so a replay of the same
	// entry is not a new occurrence. Completion is the watch's terminal condition and
	// replay-gap evidence is recovery information, so neither is throttled.
	// The counter is the ordinary path's own cfg.eventCount, which the
	// ordinary evaluator never advances for a hub config (see
	// configureHubWatchContext).
	if m.CausalKnown && !complete && cfg.triggerEvery > 0 {
		cfg.eventCount++
		if cfg.eventCount%cfg.triggerEvery != 0 {
			cfg.hubSeen[identity] = true
			jm.mu.Unlock()
			return nil
		}
	}
	if m.CausalKnown && !complete {
		cfg.accounting.Match()
	}
	// The completion's dedup marker commits only after its terminal send
	// persists (in the end retry below): a failed end leaves the watch
	// registered — and reusable by an identical re-registration — where a
	// committed marker would suppress the replay that re-delivers the
	// completion once journal writes return.
	if !complete {
		cfg.hubSeen[identity] = true
	}
	trigger := event
	if complete {
		trigger = "completed: accepted terminal done"
	}
	root := events.SessionEvent{SessionID: jm.sessionID, Kind: events.EventCommunicate, Provenance: m.Causal}
	delivery := jm.watchSendSnapshot(cfg, identity, trigger, root).withSelfInfluence(jm.classifySelfInfluenceLocked(cfg, m.Causal))
	delivery.hubObservation = observation
	if m.CausalKnown && !complete {
		delivery = jm.conditionFireSendLocked(delivery)
	}
	jm.mu.Unlock()
	if complete {
		if err := jm.EndHubWatchUntilPersisted(watchID, "completed", &delivery); err != nil {
			return err
		}
		jm.mu.Lock()
		if _, current, ok := jm.watchConfigByIDLocked(watchID); ok && current == cfg {
			if cfg.hubSeen == nil {
				cfg.hubSeen = map[string]bool{}
			}
			cfg.hubSeen[identity] = true
		}
		jm.mu.Unlock()
		return nil
	}
	jm.recordWatchSendsAndKick([]watchSendDelivery{delivery})
	return nil
}

// suspendHubWatch reports a single observation-loss episode without ending the
// durable watch or discarding a pending delivery.
func (jm *Manager) SuspendHubWatch(watchID string) {
	jm.mu.Lock()
	_, cfg, ok := jm.watchConfigByIDLocked(watchID)
	if !ok || cfg.hubRef == "" || cfg.hubSuspended {
		jm.mu.Unlock()
		return
	}
	cfg.hubSuspended = true
	delivery := jm.watchSendSnapshot(cfg, cfg.hubRef+"#interruption", "observation interrupted: waiting for recovery", events.SessionEvent{SessionID: jm.sessionID})
	jm.mu.Unlock()
	jm.recordWatchSendsAndKick([]watchSendDelivery{delivery})
}

// suspendHubWatchQuiet marks the episode that suspendHubWatch notices,
// without delivering the interruption frame: the stream-end arm defers the
// loss notice until the rebind outcome is known, so a rebind that succeeds
// inside the outage budget owes no frame, while every recovery that fails
// still ends the watch durably with re-registration guidance (job-control.md).
func (jm *Manager) SuspendHubWatchQuiet(watchID string) {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	if _, cfg, ok := jm.watchConfigByIDLocked(watchID); ok && cfg.hubRef != "" {
		cfg.hubSuspended = true
	}
}

func (jm *Manager) ResumeHubWatch(watchID string) {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	if _, cfg, ok := jm.watchConfigByIDLocked(watchID); ok {
		cfg.hubSuspended = false
	}
}

func (jm *Manager) EndHubWatch(watchID, reason string, completion *watchSendDelivery) error {
	jm.mu.Lock()
	key, cfg, ok := jm.watchConfigByIDLocked(watchID)
	if !ok || cfg.hubRef == "" {
		jm.mu.Unlock()
		return nil
	}
	cfg.rejectingDelivery = true
	// The terminal delivery's eligibility must survive settlement of the
	// last prior pending send inside the unlock-to-record window below:
	// terminalDeliveryPending keeps forgetTerminalFlushIfEmptyLocked from
	// dropping the flush entry the terminal send needs to still count as
	// current. Cleared again on every completion and rollback path.
	cfg.terminalDeliveryPending = true
	jm.rememberDetachedPendingLocked(cfg)
	var ended watchSendDelivery
	if completion != nil {
		ended = *completion
	} else {
		ended = jm.watchSendSnapshot(cfg, cfg.hubRef+"#ended", "watch ended: "+strings.TrimSpace(reason)+"; re-register if observation is still needed", events.SessionEvent{SessionID: jm.sessionID})
		ended.endNotice = true
	}
	ended.allowAfterTerminalExpiry = true
	deliveries := cfg.accounting.Deliveries()
	jm.mu.Unlock()
	if jm.testOnlyBeforeTerminalWatchSend != nil {
		jm.testOnlyBeforeTerminalWatchSend()
	}
	ended = jm.snapshotWatchSendFrame(ended)
	state, _, recorded, err := jm.recordWatchSend(ended, []jobstore.Event{watchClearedEvent(jm, cfg, reason, deliveries)})
	committed := state.DeliveryID != ""
	if !committed {
		jm.mu.Lock()
		cfg.rejectingDelivery = false
		cfg.terminalDeliveryPending = false
		jm.watches.UnmarkDetached(cfg)
		jm.mu.Unlock()
		if err == nil {
			err = errors.New("terminal watch send was not persisted")
		}
		return err
	}
	// Queue the terminal wake BEFORE the ended state is published. A consumer
	// that observes the watch ended and then runs the one notification turn its
	// wake asked for must find the completion frame already pending to drain;
	// if the ended row came first, that turn could drain only the preceding
	// communicate token, leaving the completion receipt to a later turn that a
	// directly-driven Manager never runs. The token resolves against the live
	// watch until the config moves below, and against the terminal flush entry
	// after, so it is never orphaned by the detach.
	if recorded {
		if state.Key.ResolvedSendTo == watch.Caller {
			if !jm.EnqueueNotifications([]delivery.JobNotification{delivery.WatchSendTokenNotification("", state)}) {
				jm.Kick()
			}
		} else {
			jm.Kick()
		}
	}
	jm.mu.Lock()
	if jm.watches.Get(key) != cfg {
		cfg.terminalDeliveryPending = false
		jm.forgetTerminalFlushIfEmptyLocked(cfg)
		jm.mu.Unlock()
		return nil
	}
	jm.watches.Remove(key)
	jm.recordWatchEndedLocked(key, cfg, reason)
	cfg.rejectingDelivery = false
	jm.rememberDetachedPendingLocked(cfg)
	jm.mu.Unlock()
	if jm.testOnlyAfterHubWatchDetach != nil {
		jm.testOnlyAfterHubWatchDetach()
	}
	jm.mu.Lock()
	cfg.terminalDeliveryPending = false
	jm.forgetTerminalFlushIfEmptyLocked(cfg)
	jm.mu.Unlock()
	jm.PublishWatchActivity()
	return err
}

// endHubWatchUntilPersisted keeps ownership of an end the way the completion
// path does: a failed journal write is not an observation failure, and the
// pending-send retention is disabled for terminal sends while the config
// rejects deliveries, so no other path can finish this end. The caller —
// completion or a consumer that is already exiting — retries the same end
// until it persists, the manager closes, or the watch is ended or replaced by
// another path. Abandoning the end after a bounded window would strand the
// registered watch with no consumer and no re-registration notice.
func (jm *Manager) EndHubWatchUntilPersisted(watchID, reason string, completion *watchSendDelivery) error {
	for {
		err := jm.EndHubWatch(watchID, reason, completion)
		if err == nil {
			return nil
		}
		if jm.IsClosing() || !jm.HubWatchPresent(watchID) {
			return err
		}
		delay := watch.HubWatchRetryDelay
		if jm.testOnlyTerminalSendRetryDelay > 0 {
			delay = jm.testOnlyTerminalSendRetryDelay
		}
		time.Sleep(delay)
	}
}

// The roster's durable ID is reused across registrations. One setup owns the
// entire join/open/install transaction, including cleanup, so neither an old
// failure nor an uninstalled initial snapshot can affect a later registration.
func (jm *Manager) LockHubRosterReplacement(ctx context.Context) (func(), error) {
	jm.mu.Lock()
	if jm.hubRosterReplacement == nil {
		jm.hubRosterReplacement = make(chan struct{}, 1)
	}
	gate := jm.hubRosterReplacement
	jm.mu.Unlock()
	select {
	case gate <- struct{}{}:
		if err := ctx.Err(); err != nil {
			<-gate
			return nil, err
		}
		return func() { <-gate }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// rosterConsumer returns the roster watch's ID and the done signal of the
// transport consuming it, when a roster watch is registered.
func (jm *Manager) RosterConsumer() (string, <-chan struct{}) {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	cfg := jm.watches.Get(watchKey{VisibleSessionID: jm.sessionID, Target: hubRosterWatchKey, SendTo: watch.Caller})
	if cfg == nil {
		return "", nil
	}
	return cfg.watchID, cfg.rosterConsumerDone
}

// ownsRosterConsumer reports whether id still names the roster watch whose
// transport completion signal is done.
func (jm *Manager) OwnsRosterConsumer(id string, done <-chan struct{}) bool {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	_, cfg, ok := jm.watchConfigByIDLocked(id)
	return ok && cfg.rosterConsumerDone == done
}

// recordRosterConsumerDone records the transport completion signal on the
// roster watch registration id, when it is still present.
func (jm *Manager) RecordRosterConsumerDone(id string, done chan struct{}) {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	if _, cfg, ok := jm.watchConfigByIDLocked(id); ok {
		cfg.rosterConsumerDone = done
	}
}

func (jm *Manager) HubWatchPresent(id string) bool {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	_, cfg, ok := jm.watchConfigByIDLocked(id)
	return ok && cfg.hubRef != ""
}

func (jm *Manager) IsClosing() bool {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	return jm.closing
}

// latestAcceptedAwaitAnswerTurnID finds the newest recorded execution whose
// accepted communicate observation paused with EndReason "await_answer".
func latestAcceptedAwaitAnswerTurnID(turns []appwire.Turn) string {
	for _, turn := range slices.Backward(turns) {
		for _, item := range slices.Backward(turn.Items) {
			obs := item.Observation
			if obs == nil || obs.TerminalAccepted == nil || !*obs.TerminalAccepted || !obs.EndTurn || obs.EndReason != "await_answer" {
				continue
			}
			if obs.TurnID != "" {
				return obs.TurnID
			}
			if turn.ID != "" {
				return turn.ID
			}
		}
	}
	return ""
}

// HubObservationIdentity returns the deduplication key for m.
func HubObservationIdentity(m appwire.SessionObservationMetadata) string {
	return hubObservationIdentity(m)
}

func hubObservationIdentity(m appwire.SessionObservationMetadata) string {
	if m.EntryID == "" {
		return ""
	}
	return m.InstanceID + "/" + m.GenerationID + "/" + m.EntryID
}

// hubObservationFrameFor decodes what this observation reported about the
// watched session. It runs before the watch lock is taken: notification params
// are untrusted input, and the tracked previous status is filled in later under
// the lock. A nil or malformed notification, which an older hub or a test
// without one produces, yields a frame naming only the event kind it can prove;
// a communicate or unknown observation yields nil, since it renders its own
// event payload.
func hubObservationFrameFor(update appwire.SessionWatchUpdate) *watch.HubObservation {
	notification := update.Notification
	statusParams := func() *appwire.ThreadStatusChangedParams {
		if notification == nil || notification.Method != appwire.NotifyThreadStatusChanged {
			return nil
		}
		var params appwire.ThreadStatusChangedParams
		if json.Unmarshal(notification.Params, &params) != nil {
			return nil
		}
		return &params
	}
	switch update.Event {
	case "status":
		if notification == nil {
			return &watch.HubObservation{Event: "status"}
		}
		if notification.Method == appwire.NotifyThreadClosed {
			return &watch.HubObservation{Event: "status", Closed: true, Method: appwire.NotifyThreadClosed}
		}
		return &watch.HubObservation{Event: "status", Status: statusParams()}
	case "question":
		return &watch.HubObservation{Event: "question", Status: statusParams()}
	case "approval":
		if notification != nil && notification.Method == appwire.NotifyEvenerSandboxEscalationRequested {
			var request appwire.SandboxEscalationRequested
			if json.Unmarshal(notification.Params, &request) == nil {
				return &watch.HubObservation{Event: "approval", Approval: &request}
			}
		}
		return &watch.HubObservation{Event: "approval"}
	}
	return nil
}

// restore uses the existing restart end-notice rail, including generations
// that spoke before the runtime died; no continuing hub watch is restored.
func HubWatchLostAtRestart(w *jobstore.WatchRecord) bool { return w != nil && w.HubRef != "" }
