package agent

import (
	"slices"
	"strings"
	"time"

	"primeradiant.com/evener/agent/internal/supervision/watch"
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

// observeWatchByID copies the live watch carrying watchID, if any, and every
// matching history entry in ring order, while holding jm.mu. The copies are
// detached for projection after the lock is released.
func (jm *jobManager) observeWatchByID(watchID string) (*watch.Snapshot, []watch.History) {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	var live *watch.Snapshot
	for _, cfg := range jm.watches {
		if cfg == nil || cfg.watchID != watchID {
			continue
		}
		snapshot := snapshotWatchConfigForProjection(cfg)
		live = &snapshot
		break
	}
	var history []watch.History
	for i := range jm.watchHistory {
		if jm.watchHistory[i].id == watchID {
			history = append(history, jm.watchHistory[i].snapshot())
		}
	}
	return live, history
}

// observeWatchCount proves whether the manager holds watchID live or in its
// history ring, and whether a proved live one-shot has already fired. History
// still proves a timer that ended in memory and can owe its end record. It
// reads only the registry and history under jm.mu for the activity count path.
func (jm *jobManager) observeWatchCount(watchID string) (proven, completed bool) {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	for _, cfg := range jm.watches {
		if cfg == nil || cfg.watchID != watchID {
			continue
		}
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
	for _, cfg := range jm.watches {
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
// visibility predicate accepts -- the live jm.watches entries, then the
// terminalFlush (detached) entries whose id an active watch does not already
// carry -- plus the visible history-ring entries, latest first. Both the map and
// ring walks and their predicates run inside the lock; the formatting and
// ordering that consume the copies run outside it. The walk order is preserved,
// so the list projections append the same rows in the same order as before.
func (jm *jobManager) watchInspectSnapshots(visible func(watch.Receiver) bool) ([]watch.Snapshot, []watch.History) {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	pending := make([]watch.Snapshot, 0, len(jm.watches))
	activeWatchIDs := make(map[string]bool, len(jm.watches))
	for _, cfg := range jm.watches {
		if cfg == nil || !visible(cfg.receiver()) {
			continue
		}
		pending = append(pending, snapshotWatchConfigForProjection(cfg))
		if cfg.watchID != "" {
			activeWatchIDs[cfg.watchID] = true
		}
	}
	for cfg := range jm.terminalFlush {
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
// path's long-standing order -- live watches, then the detached terminalFlush
// set, then the history ring (latest first).
func (jm *jobManager) findWatchInspectSnapshot(watchID string, visible func(watch.Receiver) bool) (watch.Match, bool) {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	for _, cfg := range jm.watches {
		if cfg != nil && cfg.watchID == watchID && visible(cfg.receiver()) {
			return watch.Match{Snapshot: snapshotWatchConfigForProjection(cfg)}, true
		}
	}
	for cfg := range jm.terminalFlush {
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

// liveWatchStatusesForSession snapshots the configs THIS manager holds that are
// visible to sessionID as structured status rows. It walks the same jm.watches
// map under the same lock and reuses the same visibility predicate as
// liveWatchSummaries, so the two projections always agree on which watches are
// visible; only liveWatchSummaries feeds job_list's model-facing output, and
// this one leaves it untouched. A config with no receiver key belongs to the
// manager that owns it, so it is visible only when that manager is sessionID's
// own; otherwise a descendant's keyless watch would leak onto an ancestor's
// projection.
//
// The map walk and its visibility predicates run under jm.mu; the formatting and
// ordering they feed run outside it, so the hub's status-polling read no longer
// holds the lock the delivery path needs for work that reads no shared state.
func (jm *jobManager) liveWatchStatusesForSession(sessionID string) []WatchStatusInfo {
	return formatWatchStatuses(jm.visibleWatchConfigSnapshots(sessionID))
}

// formatWatchStatuses projects the supplied configs into structured status rows,
// ordered by (source, id).
//
// The rows are ordered before returning. The walk above reads a map, so without
// this the order varies between two snapshots of unchanged state -- unstable
// wire output, and row churn for a consumer that rebuilds its rows from it. The
// order lives here, next to the projection, rather than at each call site: four
// callers sorted the result afterward, and the fifth published an unordered
// projection that no test could distinguish from a changed one.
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
// that satisfy keep. Both the map walk and the predicate run inside jm.mu;
// everything a projection derives from the copies runs outside it. The walk
// order is preserved, so a projection that sorts stably sees the same input.
func (jm *jobManager) watchConfigSnapshotsWhere(keep func(watch.Receiver) bool) []watch.Snapshot {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	cfgs := make([]watch.Snapshot, 0, len(jm.watches))
	for _, cfg := range jm.watches {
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
		session.jobManager.appendWatchStatusesByRow(rows)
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

// appendWatchStatusesByRow appends this manager's live watches to rows, keyed by
// the session whose row each one belongs on: its receiver's row when it has one,
// and this manager's own session's row when it does not. A keyless watch belongs
// to the session that owns the manager, which is what keeps a child's watch off
// its ancestors' rows.
//
// The map walk and its row keying run under jm.mu; the projection that formats
// each row runs outside it, so the hub's thread-list read does not hold the lock
// the delivery path needs for work that reads no shared state. The walk order is
// preserved, so each row is appended in the same order as before.
func (jm *jobManager) appendWatchStatusesByRow(rows map[string][]WatchStatusInfo) {
	type watchRow struct {
		row string
		cfg watch.Snapshot
	}
	jm.mu.Lock()
	pending := make([]watchRow, 0, len(jm.watches))
	for _, cfg := range jm.watches {
		if cfg == nil {
			continue
		}
		row := cfg.receiver().Row(jm.sessionID)
		pending = append(pending, watchRow{row: row, cfg: snapshotWatchConfigForProjection(cfg)})
	}
	jm.mu.Unlock()
	for i := range pending {
		rows[pending[i].row] = append(rows[pending[i].row], watchStatusInfo(&pending[i].cfg))
	}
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
