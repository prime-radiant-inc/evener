package jobmgr

import (
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"slices"
	"strings"
)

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
func (jm *Manager) RecentWatchSummaries() []watch.RecentSummary {
	return watch.RecentSummaries(jm.visibleWatchHistorySnapshots(jm.sessionID))
}

// visibleWatchHistorySnapshots is the history ring's locked collector for the
// session-facing projection: it gathers the entries visible to sessionID, latest
// first, and returns with jm.mu released.
func (jm *Manager) visibleWatchHistorySnapshots(sessionID string) []watch.History {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	return watchHistorySnapshotsLocked(jm.watchHistory, watch.VisibleTo(sessionID))
}

// A watch ID names one registration. Teardown replaces the live registration
// with its history row under jm.mu. Copy it before releasing the lock.
func (jm *Manager) ObserveWatchByID(watchID string) (*watch.Snapshot, *watch.History) {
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
func (jm *Manager) ObserveWatchCount(watchID string) (proven, completed bool) {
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
func (jm *Manager) ClaimReleasedWatchReceivers() map[string]struct{} {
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
func (jm *Manager) watchInspectSnapshots(visible func(watch.Receiver) bool) ([]watch.Snapshot, []watch.History) {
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

func (jm *Manager) WatchListToolResult() watch.ListResult {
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
func (jm *Manager) WatchListToolResultForReceiverShapes(receiverSessionID, receiverDelegateID string) watch.ListResult {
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
func (jm *Manager) findWatchInspectSnapshot(watchID string, visible func(watch.Receiver) bool) (watch.Match, bool) {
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

func (jm *Manager) InspectWatchByID(watchID string) watch.InspectResult {
	if match, ok := jm.findWatchInspectSnapshot(watchID, watch.VisibleTo(jm.sessionID)); ok {
		return match.Inspect()
	}
	return watch.InspectResult{WatchID: watchID, Watching: false}
}

func (jm *Manager) InspectReceiverWatchByID(watchID, receiverSessionID, receiverDelegateID string) (watch.InspectResult, bool) {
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
func (jm *Manager) InspectReceiverWatchByIDShapes(watchID, receiverSessionID, receiverDelegateID string) (watch.InspectResult, bool) {
	if inspect, ok := jm.InspectReceiverWatchByID(watchID, receiverSessionID, receiverDelegateID); ok {
		return inspect, true
	}
	if strings.TrimSpace(receiverDelegateID) == "" {
		return watch.InspectResult{}, false
	}
	return jm.InspectReceiverWatchByID(watchID, receiverSessionID, "")
}

func (jm *Manager) LiveWatchSummaries() []watch.Summary {
	return watch.Summaries(jm.VisibleWatchConfigSnapshots(jm.sessionID))
}

// watchConfigSnapshotsWhere gathers value copies of this manager's live configs
// that satisfy keep. Both the registry walk and the predicate run inside jm.mu;
// everything a projection derives from the copies runs outside it. The walk
// order is preserved, so a projection that sorts stably sees the same input.
func (jm *Manager) watchConfigSnapshotsWhere(keep func(watch.Receiver) bool) []watch.Snapshot {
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
func (jm *Manager) VisibleWatchConfigSnapshots(sessionID string) []watch.Snapshot {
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

// watchRow pairs one live watch snapshot detached under jm.mu with the session
// row its projection belongs on.
type WatchRow struct {
	Row string
	Cfg watch.Snapshot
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
func (jm *Manager) WatchStatusSnapshots() []WatchRow {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	pending := make([]WatchRow, 0, jm.watches.Len())
	for cfg := range jm.watches.Values() {
		if cfg == nil {
			continue
		}
		row := cfg.receiver().Row(jm.sessionID)
		pending = append(pending, WatchRow{Row: row, Cfg: snapshotWatchConfigForProjection(cfg)})
	}
	return pending
}

// The delivery ring includes condition fires that the clock cannot observe.
func watchOneShotHasFired(cfg *watchConfig) bool {
	return cfg != nil && cfg.clock.OneShotSpent(cfg.oneShot, cfg.accounting.HasDeliveryTime())
}

func (jm *Manager) LiveWatchSummariesForReceiver(receiverSessionID, receiverDelegateID string) []watch.Summary {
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
