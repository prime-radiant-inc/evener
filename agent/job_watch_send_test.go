package agent

import (
	"testing"

	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/provenance"
)

func TestClearWatchByIDClearsDurableActiveWatchWithoutLiveConfig(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	rec, _ := jm.createShell(createShellOpts{Command: "x"})
	res, err := jm.configureWatch(watch.Request{Target: rec.JobID, OutputMatch: "ready"})
	if err != nil {
		t.Fatalf("configure: %v", err)
	}
	jm.mu.Lock()
	for key, cfg := range jm.watches.All() {
		if cfg.watchID == res.WatchID {
			closeWatchConfig(cfg)
			jm.watches.Remove(key)
		}
	}
	jm.mu.Unlock()

	if _, err := jm.clearWatchByID(res.WatchID); err != nil {
		t.Fatalf("clear by watch_id: %v", err)
	}
	watches, err := jm.store.LoadWatches()
	if err != nil {
		t.Fatalf("load watches: %v", err)
	}
	watch := watches[res.WatchID]
	if watch == nil || watch.Active || watch.EndReason != "cleared" {
		t.Fatalf("watch = %+v, want durable cleared row", watch)
	}
}

func TestWatchSendTokenResolvesAndSettlesByDurableKey(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	_, key, deliveryID := installCallerSendWatchWithCurrentFrame(t, jm, "frame-v2")
	tok := &delivery.WatchSendToken{Key: key, UpdateSeq: 2, DeliveryID: deliveryID}
	send, ok := jm.resolveWatchSendToken(tok)
	if !ok {
		t.Fatal("current token did not resolve")
	}
	if _, ok := jm.resolveWatchSendToken(&delivery.WatchSendToken{Key: key, UpdateSeq: 1, DeliveryID: deliveryID}); ok {
		t.Fatal("stale update token resolved")
	}
	n := delivery.JobNotification{WatchSend: tok}
	if render, err := send.prepare(&n); err != nil || !render || n.WatchSendFrame != "frame-v2" {
		t.Fatalf("prepare: frame=%q render=%t err=%v", n.WatchSendFrame, render, err)
	}
	if err := send.settle(); err != nil {
		t.Fatalf("settle watch send: %v", err)
	}
	if _, ok := jm.resolveWatchSendToken(tok); ok {
		t.Fatal("settled token resolved again")
	}
	for _, event := range loadJobStoreEvents(t, jm) {
		if event.Kind == jobstore.EventWatchSendDelivered && event.WatchSend != nil && event.WatchSend.Key == key && event.WatchSend.DeliveryID == deliveryID {
			if jm.hasPendingWatchSends() {
				t.Fatal("settled caller frame remains pending")
			}
			return
		}
	}
	t.Fatal("durable watch_send_delivered event missing")
}

func TestWatchSendTokenSettlementPreservesReplacement(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	cfg, key, id := installCallerSendWatchWithCurrentFrame(t, jm, "original")
	tok := &delivery.WatchSendToken{Key: key, UpdateSeq: 2, DeliveryID: id}
	send, ok := jm.resolveWatchSendToken(tok)
	if !ok {
		t.Fatal("current token did not resolve")
	}
	fireCommunicate(jm, "replacement")
	n := delivery.JobNotification{WatchSend: tok}
	if render, err := send.prepare(&n); err != nil || !render || n.WatchSendFrame != "original" {
		t.Fatalf("bound frame = %q render=%t err=%v", n.WatchSendFrame, render, err)
	}
	if err := send.settle(); err != nil {
		t.Fatal(err)
	}
	pending := jm.pendingWatchSendDeliveries()
	if len(pending) != 1 || pending[0].state.Key != key || pending[0].state.UpdateSeq <= tok.UpdateSeq || !jm.watchSendDelivered(id) {
		t.Fatalf("expected original delivered and replacement pending, got %+v", pending)
	}
	next := pending[0].state
	if err := jm.dropWatchSend(next, cfg, "test drop"); err != nil {
		t.Fatal(err)
	}
	if _, ok := jm.resolveWatchSendToken(delivery.WatchSendTokenNotification("", next).WatchSend); ok {
		t.Fatal("dropped token still resolved")
	}
}

func TestJobManagerWakeAndHasPendingWatchSends(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	woke := 0
	jm.wake = func() { woke++ }
	if jm.hasPendingWatchSends() {
		t.Fatal("fresh manager has pending watch sends")
	}
	jm.kick()
	if woke != 1 {
		t.Fatalf("wake count = %d, want 1", woke)
	}
	jm.wake = nil
	jm.kick()
	installCallerSendWatchWithPending(t, jm)
	if !jm.hasPendingWatchSends() {
		t.Fatal("pending entry is not visible")
	}
}

// A watch token that names a child session with no live session behind it
// resolves to no manager.
func TestJobManagerForTokenWithAChildThatHasNoSession(t *testing.T) {
	parent := &Session{jobManager: newOutputWatchManager(t), subagents: newSubagentManager(nil)}
	parent.subagents.track(&subagent{id: "child-empty"})
	_, key, id := installCallerSendWatchWithCurrentFrame(t, parent.jobManager, "parent")
	tok := &delivery.WatchSendToken{ChildSessionID: "child-empty", Key: key, UpdateSeq: 2, DeliveryID: id}
	if got := parent.jobManagerForToken(tok); got != nil {
		t.Fatalf("manager for a child without a session = %p, want none", got)
	}
	got, retry, injected := parent.filterDeliverableJobNotifications([]delivery.JobNotification{{WatchSend: tok}})
	if len(got)+len(retry)+len(injected) != 0 || !parent.jobManager.hasPendingWatchSends() {
		t.Fatal("child token must be ignored without consuming the parent's matching frame")
	}
}

// A token notification carries its own copy of the delivery's provenance.
func TestWatchSendTokenNotificationCopiesProvenance(t *testing.T) {
	state := jobstore.WatchSendState{
		Key:        jobstore.WatchSendKey{ResolvedWatchedIdentity: "job_token"},
		Provenance: provenance.WithWatch(nil, "watch_parent", "generation", "delivery", "S1", "job_token"),
	}
	note := delivery.WatchSendTokenNotification("child", state)
	if note.Provenance == nil || note.Provenance == state.Provenance {
		t.Fatalf("notification provenance = %p, want a distinct copy of %p", note.Provenance, state.Provenance)
	}
}

// jobManagerForToken resolves which jobManager owns a token's pending state:
// nil token -> nil; own-session token (empty child id) -> the session's manager;
// child token with no subagent manager -> nil; child token whose subagent exists
// -> that child's manager; child token with no matching subagent -> nil.
func TestW2Watch_jobManagerForToken(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)

	// No subagent manager: a child-scoped token cannot resolve.
	noSub := &Session{id: "S1", jobManager: jm}
	if got := noSub.jobManagerForToken(nil); got != nil {
		t.Fatalf("nil token -> %v, want nil", got)
	}
	if got := noSub.jobManagerForToken(&delivery.WatchSendToken{}); got != jm {
		t.Fatalf("own-session token -> %v, want the session manager", got)
	}
	if got := noSub.jobManagerForToken(&delivery.WatchSendToken{ChildSessionID: "C1"}); got != nil {
		t.Fatalf("child token with no subagent manager -> %v, want nil", got)
	}

	// With a subagent manager holding one child session.
	sm := newSubagentManager(nil)
	parent := &Session{id: "S1", jobManager: jm, subagents: sm}
	child := newSession(t)
	sm.track(&subagent{id: "C1", sess: child})

	if got := parent.jobManagerForToken(&delivery.WatchSendToken{ChildSessionID: "C1"}); got != child.jobManager {
		t.Fatalf("child token -> %v, want the child's manager", got)
	}
	if got := parent.jobManagerForToken(&delivery.WatchSendToken{ChildSessionID: "MISSING"}); got != nil {
		t.Fatalf("child token with no matching subagent -> %v, want nil", got)
	}
}

// TestCovJobManagerForToken covers jobManagerForToken.
func TestCovJobManagerForToken(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	own, err := sessionJobManager(s)
	if err != nil {
		t.Fatalf("sessionJobManager: %v", err)
	}

	// nil token — returns nil.
	if s.jobManagerForToken(nil) != nil {
		t.Fatal("nil token should return nil")
	}

	// Token with empty ChildSessionID — returns the session's own jm.
	tok := &delivery.WatchSendToken{ChildSessionID: ""}
	if s.jobManagerForToken(tok) != own {
		t.Fatal("empty child session should return session's own jm")
	}

	// Token with non-existent child session — returns nil.
	tok.ChildSessionID = "nonexistent"
	if s.jobManagerForToken(tok) != nil {
		t.Fatal("non-existent child should return nil")
	}

	// nil subagents — returns nil.
	s2 := &Session{}
	tok2 := &delivery.WatchSendToken{ChildSessionID: "child_1"}
	if s2.jobManagerForToken(tok2) != nil {
		t.Fatal("nil subagents should return nil")
	}
}
