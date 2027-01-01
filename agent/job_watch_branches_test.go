package agent

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/provenance"
)

// ---------------------------------------------------------------------------
// watchEndedUnfiredMessage
// ---------------------------------------------------------------------------

func TestWatchEndedUnfiredMessage(t *testing.T) {
	t.Parallel()
	msg := watchEndedUnfiredMessage("job_123", "completed", "exit 0", 5000)
	if !strings.Contains(msg, "job_123") {
		t.Fatalf("expected target in message: %q", msg)
	}
	if !strings.Contains(msg, "completed") {
		t.Fatalf("expected status in message: %q", msg)
	}
	if !strings.Contains(msg, "exit 0") {
		t.Fatalf("expected reason in message: %q", msg)
	}
	if !strings.Contains(msg, "5000") {
		t.Fatalf("expected output_bytes in message: %q", msg)
	}
	if !strings.Contains(msg, "never matched") {
		t.Fatalf("expected 'never matched' in message: %q", msg)
	}
}

// ---------------------------------------------------------------------------
// watchLostAtRestartMessage
// ---------------------------------------------------------------------------

func TestWatchLostAtRestartMessage(t *testing.T) {
	t.Parallel()
	msg := watchLostAtRestartMessage("job_456", "running")
	if !strings.Contains(msg, "job_456") {
		t.Fatalf("expected target in message: %q", msg)
	}
	if !strings.Contains(msg, "running") {
		t.Fatalf("expected status in message: %q", msg)
	}
	if !strings.Contains(msg, "restarted") {
		t.Fatalf("expected 'restarted' in message: %q", msg)
	}
}

// ---------------------------------------------------------------------------
// watchLostAtRestartSessionMessage
// ---------------------------------------------------------------------------

func TestWatchLostAtRestartSessionMessage(t *testing.T) {
	t.Parallel()
	msg := watchLostAtRestartSessionMessage()
	if !strings.Contains(msg, "session restarted") {
		t.Fatalf("expected 'session restarted' in message: %q", msg)
	}
	if !strings.Contains(msg, "re-arm") {
		t.Fatalf("expected 're-arm' in message: %q", msg)
	}
}

// ---------------------------------------------------------------------------
// watchLostAtRestartDelegateMessage
// ---------------------------------------------------------------------------

func TestWatchLostAtRestartDelegateMessage(t *testing.T) {
	t.Parallel()
	msg := watchLostAtRestartDelegateMessage("dlg_abc")
	if !strings.Contains(msg, "dlg_abc") {
		t.Fatalf("expected source in message: %q", msg)
	}
	if !strings.Contains(msg, "restarted") {
		t.Fatalf("expected 'restarted' in message: %q", msg)
	}
}

// ---------------------------------------------------------------------------
// watchSendStateLess
// ---------------------------------------------------------------------------

func TestWatchSendStateLess(t *testing.T) {
	t.Parallel()
	t1 := time.Now()
	t2 := t1.Add(time.Second)
	a := &jobstore.WatchSendState{CreatedAt: t1, UpdatedAt: t1, UpdateSeq: 1, Key: jobstore.WatchSendKey{VisibleSessionID: "a"}}
	b := &jobstore.WatchSendState{CreatedAt: t2, UpdatedAt: t2, UpdateSeq: 2, Key: jobstore.WatchSendKey{VisibleSessionID: "b"}}
	if !watchSendStateLess(a, b) {
		t.Fatalf("expected a < b")
	}
	if watchSendStateLess(b, a) {
		t.Fatalf("expected b >= a")
	}
}

// s1cov_baseKey is a fully-populated key whose fields tests mutate one at a time
// to walk every tie-break branch of watchSendKeyLess.
func s1cov_baseKey() jobstore.WatchSendKey {
	return jobstore.WatchSendKey{
		VisibleSessionID:        "sess",
		WatchTarget:             "target",
		ResolvedWatchedIdentity: "ident",
		ResolvedSendTo:          "sendto",
		WatchID:                 "watch",
		WatchGeneration:         "gen",
	}
}

func TestS1Cov_watchSendKeyLess(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		mut  func(k *jobstore.WatchSendKey)
	}{
		{"visible_session", func(k *jobstore.WatchSendKey) { k.VisibleSessionID = "zzz" }},
		{"watch_target", func(k *jobstore.WatchSendKey) { k.WatchTarget = "zzz" }},
		{"watched_identity", func(k *jobstore.WatchSendKey) { k.ResolvedWatchedIdentity = "zzz" }},
		{"send_to", func(k *jobstore.WatchSendKey) { k.ResolvedSendTo = "zzz" }},
		{"watch_id", func(k *jobstore.WatchSendKey) { k.WatchID = "zzz" }},
		{"generation", func(k *jobstore.WatchSendKey) { k.WatchGeneration = "zzz" }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a := s1cov_baseKey()
			b := s1cov_baseKey()
			tc.mut(&b)
			if !watchSendKeyLess(a, b) {
				t.Fatalf("watchSendKeyLess(a,b) expected true when b's %s is larger", tc.name)
			}
			if watchSendKeyLess(b, a) {
				t.Fatalf("watchSendKeyLess(b,a) expected false when b's %s is larger", tc.name)
			}
		})
	}
	// Fully equal keys tie-break to the final generation compare returning false.
	if watchSendKeyLess(s1cov_baseKey(), s1cov_baseKey()) {
		t.Fatal("equal keys must not be less")
	}
}

func TestS1Cov_watchSendStateLess(t *testing.T) {
	t.Parallel()
	t0 := time.Unix(1000, 0).UTC()
	t1 := t0.Add(time.Second)
	mk := func(created, updated time.Time, seq uint64, k jobstore.WatchSendKey) *jobstore.WatchSendState {
		return &jobstore.WatchSendState{CreatedAt: created, UpdatedAt: updated, UpdateSeq: seq, Key: k}
	}
	key := s1cov_baseKey()

	// CreatedAt differs.
	if !watchSendStateLess(mk(t0, t0, 0, key), mk(t1, t0, 0, key)) {
		t.Fatal("earlier CreatedAt must be less")
	}
	// CreatedAt equal, UpdatedAt differs.
	if !watchSendStateLess(mk(t0, t0, 0, key), mk(t0, t1, 0, key)) {
		t.Fatal("earlier UpdatedAt must be less")
	}
	// CreatedAt/UpdatedAt equal, UpdateSeq differs.
	if !watchSendStateLess(mk(t0, t0, 1, key), mk(t0, t0, 2, key)) {
		t.Fatal("lower UpdateSeq must be less")
	}
	// All equal but key differs → delegates to watchSendKeyLess.
	bigKey := s1cov_baseKey()
	bigKey.WatchGeneration = "zzz"
	if !watchSendStateLess(mk(t0, t0, 0, key), mk(t0, t0, 0, bigKey)) {
		t.Fatal("must delegate to key compare")
	}
	// Fully equal → false.
	if watchSendStateLess(mk(t0, t0, 0, key), mk(t0, t0, 0, key)) {
		t.Fatal("equal states must not be less")
	}
}

// TestTerminalCatchupWithSendCoversSendPath covers the send branch of
// runTerminalCatchup: a terminal output_match-only
// watch with a Send field carries the match through the durable watch-send rail
// as a one-shot detached delivery rather than just enqueuing a notification.
func TestTerminalCatchupWithSendCoversSendPath(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	jobID := terminalShellWithOutput(t, jm, "line one\nserver ready\nline three\n")

	res, err := jm.configureWatch(watch.Request{
		Target:      jobID,
		OutputMatch: "ready",
		Note:        "observe",
		Send:        &watch.Send{To: watch.Caller},
	})
	if err != nil {
		t.Fatalf("configureWatch terminal catch-up with send: %v", err)
	}
	if res.Watching {
		t.Fatalf("terminal catch-up must not install a live watch: %+v", res)
	}
	if !res.Fired || !res.TerminalCatchup {
		t.Fatalf("result = %+v, want fired+terminal_catchup", res)
	}
	if res.Status != string(jobstore.StatusCompleted) {
		t.Fatalf("status = %q, want %q", res.Status, jobstore.StatusCompleted)
	}
	// The send path records a pending watch-send delivery in the durable store.
	pending := loadWatchSendRecord(t, jm).Pending
	if len(pending) != 1 {
		t.Fatalf("send catch-up must record one pending send, got %d: %+v", len(pending), pending)
	}
	var state *jobstore.WatchSendState
	for _, p := range pending {
		state = p
	}
	if state == nil {
		t.Fatal("nil pending state")
	}
	if state.Key.ResolvedSendTo != watch.Caller {
		t.Fatalf("pending send target = %q, want caller", state.Key.ResolvedSendTo)
	}
	if !strings.Contains(state.Frame, "observe") {
		t.Fatalf("pending frame = %q, want configured note", state.Frame)
	}
	if !strings.Contains(state.TriggerReason, "output_match: server ready") {
		t.Fatalf("trigger reason = %q, want last matching line", state.TriggerReason)
	}
}

// TestClearReceiverWatchByIDTerminalFlushLookup covers the terminalFlush
// lookup branch in clearReceiverWatchByID which
// finds a watch config in the terminalFlush set when it's not in jm.watches.
func TestClearReceiverWatchByIDTerminalFlushLookup(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)

	// Create a watch config that lives only in terminalFlush (not jm.watches).
	cfg, err := newWatchConfig(watch.Request{
		Target:             "job_term",
		Events:             []string{"assistant.tool"},
		ReceiverSessionID:  "recv_session",
		ReceiverDelegateID: "dlg_recv",
		Send:               &watch.Send{To: watch.Caller},
	}, jm.now(), "")
	if err != nil {
		t.Fatalf("newWatchConfig: %v", err)
	}

	jm.mu.Lock()
	jm.watches.MarkDetached(cfg)
	jm.mu.Unlock()

	// Clearing with matching receiver should find it in terminalFlush and
	// return a non-watching result.
	res, err := jm.clearReceiverWatchByID(cfg.watchID, "recv_session", "dlg_recv")
	if err != nil {
		t.Fatalf("clearReceiverWatchByID: %v", err)
	}
	if res.Watching {
		t.Fatalf("result should not be watching: %+v", res)
	}

	// Non-matching receiver should not find it.
	res2, err := jm.clearReceiverWatchByID(cfg.watchID, "other", "other")
	if err != nil {
		t.Fatalf("clearReceiverWatchByID non-match: %v", err)
	}
	if res2.Watching {
		t.Fatalf("non-matching result should not be watching: %+v", res2)
	}
}

// TestCovRememberUnpersistedTerminalPendingWatchSend covers
// rememberUnpersistedTerminalPendingWatchSend.
func TestCovRememberUnpersistedTerminalPendingWatchSend(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)

	// nil cfg — no-op.
	jm.rememberUnpersistedTerminalPendingWatchSend(nil, jobstore.WatchSendState{})
	// Should not panic.

	// cfg with rejectingDelivery — no-op.
	cfg := &watchConfig{rejectingDelivery: true}
	jm.rememberUnpersistedTerminalPendingWatchSend(cfg, jobstore.WatchSendState{})
	if len(cfg.pending) != 0 {
		t.Fatal("rejecting delivery should not add pending")
	}

	// closing manager — no-op.
	jm.closing = true
	cfg2 := &watchConfig{target: "job_x"}
	jm.rememberUnpersistedTerminalPendingWatchSend(cfg2, jobstore.WatchSendState{Key: jobstore.WatchSendKey{WatchTarget: "job_x"}})
	if len(cfg2.pending) != 0 {
		t.Fatal("closing manager should not add pending")
	}
	jm.closing = false

	// Normal path — adds pending entry.
	key := jobstore.WatchSendKey{
		VisibleSessionID:        jm.sessionID,
		WatchTarget:             "job_test",
		ResolvedWatchedIdentity: "job_test",
		ResolvedSendTo:          "caller",
	}
	state := jobstore.WatchSendState{
		Key:        key,
		DeliveryID: "delivery_1",
		UpdateSeq:  1,
		Frame:      "test frame",
	}
	cfg3 := &watchConfig{target: "job_test"}
	jm.rememberUnpersistedTerminalPendingWatchSend(cfg3, state)
	if cfg3.pending[key] == nil {
		t.Fatal("pending entry should be created")
	}
	if cfg3.pending[key].DeliveryID != "delivery_1" {
		t.Fatalf("delivery id = %q, want delivery_1", cfg3.pending[key].DeliveryID)
	}
	if len(cfg3.pendingOrder) != 1 || cfg3.pendingOrder[0] != key {
		t.Fatalf("pendingOrder = %+v, want [%+v]", cfg3.pendingOrder, key)
	}

	// Re-adding same key should not duplicate in pendingOrder.
	jm.rememberUnpersistedTerminalPendingWatchSend(cfg3, state)
	if len(cfg3.pendingOrder) != 1 {
		t.Fatalf("pendingOrder len = %d, want 1", len(cfg3.pendingOrder))
	}
}

// TestCovRecordWatchSendPending covers recordWatchSendPending: the retained runtime-state transition.
func TestCovRecordWatchSendPending(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)

	// Install a live watch so we can record a pending send against it.
	installWatchBelowValidation(t, jm, watch.Request{
		Target: watch.Caller,
		Events: []string{"communicate"},
		Send:   &watch.Send{To: watch.Caller},
	})
	key := watchKey{
		VisibleSessionID: jm.sessionID,
		Target:           watch.Caller,
		SendTo:           watch.Caller,
	}
	cfg := jm.watches.Get(key)
	if cfg == nil {
		t.Fatal("watch config not installed")
	}

	// Build a delivery and record the pending state.
	wsKey := jobstore.WatchSendKey{
		VisibleSessionID:        jm.sessionID,
		WatchTarget:             watch.Caller,
		ResolvedWatchedIdentity: watch.Caller,
		ResolvedSendTo:          watch.Caller,
		WatchGeneration:         cfg.generation,
	}
	state := jobstore.WatchSendState{
		Key:        wsKey,
		DeliveryID: "delivery_test",
		UpdateSeq:  1,
		Frame:      "test frame",
	}
	d := watchSendDelivery{
		cfg:        cfg,
		key:        key,
		generation: cfg.generation,
		send:       cfg.send,
	}
	record := jm.recordWatchSendPending(state, d)
	if record.cfg == nil {
		t.Fatal("record cfg should not be nil")
	}
	// The pending entry should be in cfg.pending.
	if cfg.pending[wsKey] == nil {
		t.Fatal("pending entry should be recorded")
	}
}

// TestCovRemoveRuntimePendingWatchSend covers removeRuntimePendingWatchSend.
func TestCovRemoveRuntimePendingWatchSend(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)

	// No watches — should be a no-op.
	jm.removeRuntimePendingWatchSend(jobstore.WatchSendState{Key: jobstore.WatchSendKey{}})

	// Install a watch with pending, then remove.
	installWatchBelowValidation(t, jm, watch.Request{
		Target: watch.Caller,
		Events: []string{"communicate"},
		Send:   &watch.Send{To: watch.Caller},
	})
	onSessionEventKD(jm, events.EventCommunicate, nil)
	key := watchKey{
		VisibleSessionID: jm.sessionID,
		Target:           watch.Caller,
		SendTo:           watch.Caller,
	}
	cfg := jm.watches.Get(key)
	if cfg == nil || len(cfg.pendingOrder) == 0 {
		t.Fatal("watch with pending not set up")
	}
	pendingKey := cfg.pendingOrder[0]
	pending := cfg.pending[pendingKey]
	jm.removeRuntimePendingWatchSend(*pending)
	if cfg.pending[pendingKey] != nil {
		t.Fatal("pending entry should be removed")
	}
}

// TestCovChildResumable covers childResumable
// and directDelegateForChildSession (lines 4411-4421).
func TestCovChildResumable(t *testing.T) {
	t.Parallel()
	// nil session / no controller — returns false.
	s := &Session{}
	if s.childResumable("child_1") {
		t.Fatal("nil controller should return false")
	}
	// Empty child session ID.
	if s.childResumable("") {
		t.Fatal("empty child ID should return false")
	}

	// A settled direct delegate whose durable descriptor is resumable is found
	// by child session ID, not by delegate ID.
	s = newSession(t)
	now := s.clock.Now()
	seedStableToolDelegate(t, s, "dlg_resumable", "", now.Add(-time.Second), now)
	if !s.childResumable("child-dlg_resumable") {
		t.Fatal("resumable direct child should return true")
	}
	if s.childResumable("dlg_resumable") {
		t.Fatal("delegate ID should not be accepted as a child session ID")
	}
}

// TestCovPruneWatchedTargetWatchesLocked covers pruneWatchedTargetWatchesLocked.
func TestCovPruneWatchedTargetWatchesLocked(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)

	// No watches — returns nil.
	now := jm.now()
	snapshots := jm.pruneWatchedTargetWatchesLocked("job_nonexistent", "pruned", now)
	if snapshots != nil {
		t.Fatalf("no watches should return nil, got %+v", snapshots)
	}

	// Install a watch targeting a concrete job.
	installWatchBelowValidation(t, jm, watch.Request{
		Target: "job_target1",
		Events: []string{"communicate"},
	})
	// Install a different watch on a different target.
	installWatchBelowValidation(t, jm, watch.Request{
		Target: "job_target2",
		Events: []string{"communicate"},
	})

	snapshots = jm.pruneWatchedTargetWatchesLocked("job_target1", "test_prune", now)
	if len(snapshots) != 1 {
		t.Fatalf("want 1 pruned snapshot, got %d", len(snapshots))
	}
	if snapshots[0].key.Target != "job_target1" {
		t.Fatalf("pruned target = %q, want job_target1", snapshots[0].key.Target)
	}
	if snapshots[0].endReason != "" {
		t.Fatalf("endReason should be empty, got %q", snapshots[0].endReason)
	}
	// Verify the pruned config is now rejecting delivery.
	if !snapshots[0].cfg.rejectingDelivery {
		t.Fatal("pruned config should be rejecting delivery")
	}

	// job_target2 should still be in watches.
	found := false
	for _, row := range jm.watchStatusSnapshots() {
		if row.cfg.Target == "job_target2" {
			found = true
		}
	}
	if !found {
		t.Fatal("job_target2 watch should still be in watches")
	}
}

// TestCovInspectWatchByID covers inspectWatchByID.
func TestCovInspectWatchByID(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)

	// Not found.
	result := jm.inspectWatchByID("watch_nonexistent")
	if result.Watching || result.Source != "" {
		t.Fatalf("not found should be zero result, got %+v", result)
	}
	if result.WatchID != "watch_nonexistent" {
		t.Fatalf("watch_id = %q, want watch_nonexistent", result.WatchID)
	}

	// Install a watch.
	installWatchBelowValidation(t, jm, watch.Request{
		Target: "job_inspect",
		Events: []string{"communicate"},
	})
	// Find its watchID.
	var watchID string
	for _, row := range jm.watchStatusSnapshots() {
		if row.cfg.Target == "job_inspect" {
			watchID = row.cfg.ID
			break
		}
	}
	if watchID == "" {
		t.Fatal("could not find installed watch ID")
	}

	result = jm.inspectWatchByID(watchID)
	if !result.Watching {
		t.Fatal("installed watch should be watching")
	}
	if result.Source == "" {
		t.Fatal("source should be non-empty for a live watch")
	}

	// Clear the watch so the live entry cannot mask the history lookup.
	if _, err := jm.clearWatchByID(watchID); err != nil {
		t.Fatalf("clearWatchByID: %v", err)
	}

	result = jm.inspectWatchByID(watchID)
	if result.WatchID != watchID || result.Watching || result.Source != "job_inspect" || result.EndReason != "cleared" {
		t.Fatalf("historical watch = %+v, want cleared job_inspect watch", result)
	}
}

// TestCovLiveWatchSummaries covers liveWatchSummaries.
func TestCovLiveWatchSummaries(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)

	// No watches — empty result.
	entries := jm.liveWatchSummaries()
	if len(entries) != 0 {
		t.Fatalf("no watches should yield empty, got %d", len(entries))
	}

	createdA := time.Date(2026, 8, 24, 10, 0, 0, 0, time.UTC)
	createdB := createdA.Add(time.Second)
	jm.mu.Lock()
	jm.watches.Put(watchKey{VisibleSessionID: jm.sessionID, Target: "job_b"}, &watchConfig{
		watchID: "watch_b", target: "job_b", sourcePublic: "job_b", progressIntervalMS: 5000,
		accounting: watchAccounting(2), createdAt: createdB,
	})
	jm.watches.Put(watchKey{VisibleSessionID: jm.sessionID, Target: "job_a"}, &watchConfig{
		watchID: "watch_a", target: "job_a", sourcePublic: "job_a", outputMatch: "READY",
		accounting: watchAccounting(1), createdAt: createdA,
	})
	jm.mu.Unlock()
	entries = jm.liveWatchSummaries()
	want := []watch.Summary{
		{ID: "watch_a", Source: "job_a", Condition: "output_match: READY", Deliveries: 1, CreatedAt: createdA.Format(time.RFC3339Nano)},
		{ID: "watch_b", Source: "job_b", Condition: "progress_interval_ms: 5000", Deliveries: 2, CreatedAt: createdB.Format(time.RFC3339Nano)},
	}
	if !reflect.DeepEqual(entries, want) {
		t.Fatalf("live summaries = %+v, want %+v", entries, want)
	}

	// A receiver-scoped watch (not visible to this session) should be excluded.
	recvKey := watchKey{
		VisibleSessionID:  jm.sessionID,
		Target:            "job_c",
		ReceiverSessionID: "other_session",
	}
	recvCfg := &watchConfig{
		watchID:           "watch_recv",
		target:            "job_c",
		sourcePublic:      "job_c",
		receiverSessionID: "other_session",
	}
	jm.mu.Lock()
	jm.watches.Put(recvKey, recvCfg)
	jm.mu.Unlock()

	entries = jm.liveWatchSummaries()
	if !reflect.DeepEqual(entries, want) {
		t.Fatalf("hidden receiver changed visible summaries: got %+v, want %+v", entries, want)
	}
}

// TestCovSettleWatchSendLocked covers settleWatchSendLocked: settling a key, settling with higher seq,
// and the settled-order cap eviction.
func TestCovSettleWatchSendLocked(t *testing.T) {
	t.Parallel()
	cfg := &watchConfig{}

	// Settle key with seq 1.
	key1 := jobstore.WatchSendKey{WatchTarget: "job_1"}
	settleWatchSendLocked(cfg, key1, 1)
	if cfg.settledUpdateSeq[key1] != 1 {
		t.Fatalf("settled seq = %d, want 1", cfg.settledUpdateSeq[key1])
	}
	if len(cfg.settledOrder) != 1 {
		t.Fatalf("settledOrder len = %d, want 1", len(cfg.settledOrder))
	}

	// Settle same key with lower seq — should not update.
	settleWatchSendLocked(cfg, key1, 0)
	if cfg.settledUpdateSeq[key1] != 1 {
		t.Fatalf("settled seq should remain 1, got %d", cfg.settledUpdateSeq[key1])
	}

	// Settle same key with higher seq — should update.
	settleWatchSendLocked(cfg, key1, 5)
	if cfg.settledUpdateSeq[key1] != 5 {
		t.Fatalf("settled seq = %d, want 5", cfg.settledUpdateSeq[key1])
	}

	// Settle a new key.
	key2 := jobstore.WatchSendKey{WatchTarget: "job_2"}
	settleWatchSendLocked(cfg, key2, 1)
	if len(cfg.settledOrder) != 2 {
		t.Fatalf("settledOrder len = %d, want 2", len(cfg.settledOrder))
	}

	// Fill beyond the cap with distinct keys to test actual eviction.
	for i := range defaultWatchSendPendingCap + 5 {
		k := jobstore.WatchSendKey{WatchTarget: fmt.Sprintf("job_overflow_%d", i)}
		settleWatchSendLocked(cfg, k, uint64(i))
	}
	if len(cfg.settledOrder) != defaultWatchSendPendingCap || len(cfg.settledUpdateSeq) != defaultWatchSendPendingCap {
		t.Fatalf("settled state sizes = (%d, %d), want (%d, %d)", len(cfg.settledOrder), len(cfg.settledUpdateSeq), defaultWatchSendPendingCap, defaultWatchSendPendingCap)
	}
	if _, ok := cfg.settledUpdateSeq[key1]; ok {
		t.Fatal("oldest settled key was not evicted")
	}
	if _, ok := cfg.settledUpdateSeq[key2]; ok {
		t.Fatal("second-oldest settled key was not evicted")
	}
	wantFirst := jobstore.WatchSendKey{WatchTarget: "job_overflow_5"}
	wantLast := jobstore.WatchSendKey{WatchTarget: fmt.Sprintf("job_overflow_%d", defaultWatchSendPendingCap+4)}
	if cfg.settledOrder[0] != wantFirst || cfg.settledOrder[len(cfg.settledOrder)-1] != wantLast {
		t.Fatalf("retained settled range = (%+v, %+v), want (%+v, %+v)", cfg.settledOrder[0], cfg.settledOrder[len(cfg.settledOrder)-1], wantFirst, wantLast)
	}
}

// TestCovResolveWatchSendTarget covers resolveWatchSendTarget.
func TestCovResolveWatchSendTarget(t *testing.T) {
	t.Parallel()
	// Non-watched alias — returned as-is.
	got, err := resolveWatchSendTarget("caller", "job_1")
	if err != nil || got != "caller" {
		t.Fatalf("resolveWatchSendTarget(caller) = (%q, %v), want (caller, nil)", got, err)
	}

	// Watched alias with concrete job — resolves to watched job.
	got, err = resolveWatchSendTarget(watch.Watched, "job_42")
	if err != nil || got != "job_42" {
		t.Fatalf("resolveWatchSendTarget(watched, job_42) = (%q, %v), want (job_42, nil)", got, err)
	}

	// Watched alias with empty jobID — error.
	got, err = resolveWatchSendTarget(watch.Watched, "")
	if err == nil || !strings.Contains(err.Error(), "watched_unresolved") {
		t.Fatalf("resolveWatchSendTarget(watched, empty) = (%q, %v), want error", got, err)
	}

	// Watched alias with session target (caller) — error.
	got, err = resolveWatchSendTarget(watch.Watched, watch.Caller)
	if err == nil || !strings.Contains(err.Error(), "watched_unresolved") {
		t.Fatalf("resolveWatchSendTarget(watched, caller) = (%q, %v), want error", got, err)
	}
}

// TestCovHasPendingWatchSends covers hasPendingWatchSends.
func TestCovHasPendingWatchSends(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)

	// No watches, no terminal flush — false.
	if jm.hasPendingWatchSends() {
		t.Fatal("empty jm should have no pending watch sends")
	}

	// Install a watch with no pending — still false.
	installWatchBelowValidation(t, jm, watch.Request{
		Target: watch.Caller,
		Events: []string{"communicate"},
		Send:   &watch.Send{To: watch.Caller},
	})
	if jm.hasPendingWatchSends() {
		t.Fatal("watch with no pending should return false")
	}

	// Fire the watch to create pending state.
	onSessionEventKD(jm, events.EventCommunicate, nil)
	if !jm.hasPendingWatchSends() {
		t.Fatal("watch with pending should return true")
	}
}

// TestZeroManagerWatchReads covers watch reads on a zero job manager: with no
// watches installed they report empty state instead of requiring construction.
func TestZeroManagerWatchReads(t *testing.T) {
	t.Parallel()
	jm := &jobManager{}
	if jm.hasArmedWatch() {
		t.Fatal("zero manager reports an armed watch")
	}
	if jm.hasLiveUnfiredWatchOnTarget("job_1") {
		t.Fatal("zero manager reports a live unfired watch on a target")
	}
	if jm.hasPendingWatchSends() {
		t.Fatal("zero manager reports pending watch sends")
	}
	if jm.watchesTargeting("dlg_1", "") {
		t.Fatal("zero manager reports a watch targeting a delegate")
	}
	if got := jm.watchStatusSnapshots(); len(got) != 0 {
		t.Fatalf("zero manager watch snapshots = %v, want empty", got)
	}
	jm.mu.Lock()
	defer jm.mu.Unlock()
	if key, cfg, ok := jm.watchConfigByIDLocked("watch_1"); ok || cfg != nil || key != (watchKey{}) {
		t.Fatalf("zero manager watchConfigByIDLocked = (%v, %v, %t), want absent", key, cfg, ok)
	}
	if got := jm.watchConfigForKeyLocked(jobstore.WatchSendKey{}); got != nil {
		t.Fatalf("zero manager watchConfigForKeyLocked = %v, want nil", got)
	}
}

// TestCovWatchSendTokenNotification covers delivery.WatchSendTokenNotification.
func TestCovWatchSendTokenNotification(t *testing.T) {
	t.Parallel()
	state := jobstore.WatchSendState{
		Key: jobstore.WatchSendKey{
			ResolvedWatchedIdentity: "job_watched",
		},
		UpdateSeq:     3,
		DeliveryID:    "delivery_42",
		TriggerReason: "output_match: ready",
		Provenance:    &provenance.Causal{ChainTruncated: true},
	}
	notif := delivery.WatchSendTokenNotification("child_session_1", state)
	if notif.Kind != delivery.JobNotificationKindWatch {
		t.Fatalf("kind = %v, want watch", notif.Kind)
	}
	if notif.JobID != "job_watched" {
		t.Fatalf("jobID = %q, want job_watched", notif.JobID)
	}
	if notif.Status != delivery.JobNotificationEventWatch {
		t.Fatalf("status = %q, want %q", notif.Status, delivery.JobNotificationEventWatch)
	}
	if notif.Reason != "output_match: ready" {
		t.Fatalf("reason = %q", notif.Reason)
	}
	if notif.WatchSend == nil {
		t.Fatal("WatchSend token should be set")
	}
	if notif.WatchSend.ChildSessionID != "child_session_1" {
		t.Fatalf("childSessionID = %q, want child_session_1", notif.WatchSend.ChildSessionID)
	}
	if notif.WatchSend.UpdateSeq != 3 {
		t.Fatalf("updateSeq = %d, want 3", notif.WatchSend.UpdateSeq)
	}
	if notif.WatchSend.DeliveryID != "delivery_42" {
		t.Fatalf("deliveryID = %q, want delivery_42", notif.WatchSend.DeliveryID)
	}
}

// TestCovResolveWatchSendToken covers resolveWatchSendToken.
func TestCovResolveWatchSendToken(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	if _, ok := jm.resolveWatchSendToken(nil); ok {
		t.Fatal("nil token should return ok=false")
	}

	// Token for non-existent config — returns ok=false.
	tok := &delivery.WatchSendToken{
		ChildSessionID: "",
		Key:            jobstore.WatchSendKey{WatchTarget: "job_none"},
		UpdateSeq:      1,
	}
	if _, ok := jm.resolveWatchSendToken(tok); ok {
		t.Fatal("non-existent config should return ok=false")
	}
}
