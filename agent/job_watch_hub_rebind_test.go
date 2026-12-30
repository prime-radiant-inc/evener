package agent

import (
	"testing"

	"primeradiant.com/evener/appwire"
)

func observeRecovery(t *testing.T, jm *jobManager, watchID string, updates ...appwire.SessionWatchUpdate) {
	t.Helper()
	for _, update := range updates {
		if err := jm.onHubObservation(watchID, update); err != nil {
			t.Fatal(err)
		}
	}
}

// TestManagerWatchRebindDeliversNewQuestionAfterEarlierOne pins that a watch
// survives a reconnect without swallowing the next question.
//
// Live hub notifications carry no identity of their own, so the hub manufactures
// one per event. A plain per-subscription counter produced "question-1" for the
// first question of every subscription, and the watcher dedups on
// instance/generation/entry/event while keeping that memory across a rebind. So
// the first question after a reconnect was dropped as already seen, and the
// snapshot could not recover a request raised after it: the worker waited with
// nobody able to observe it.
//
// The two halves are asserted together, because either alone is satisfiable
// wrongly: a distinct ID must be delivered, and a repeat of the same ID must
// still be suppressed, or the fix would simply remove dedup.
func TestManagerWatchRebindDeliversNewQuestionAfterEarlierOne(t *testing.T) {
	root := newMessagingRoot(t, newMessagingAdapter(), nil)
	jm := root.jobManager
	const ref, instance, generation = "local:worker", "worker-instance", "7@worker"
	watch, err := jm.configureHubWatch(ref, instance, generation, "local:manager", []string{"question"}, false)
	if err != nil {
		t.Fatal(err)
	}
	question := func(entryID string) appwire.SessionWatchUpdate {
		return appwire.SessionWatchUpdate{
			Event: "question",
			Metadata: appwire.SessionObservationMetadata{
				Ref: ref, InstanceID: instance, GenerationID: generation,
				EntryID: entryID, CausalKnown: true,
			},
		}
	}
	deliveries := func(entryID string) int {
		n := 0
		for _, event := range loadJobStoreEvents(t, jm) {
			if event.WatchSend != nil && event.WatchSend.Key.WatchID == watch.WatchID && event.WatchSend.TriggerIdentity == instance+"/"+generation+"/"+entryID+":question" && !event.WatchSend.EndNotice {
				n++
			}
		}
		return n
	}
	totalDeliveries := func() int {
		n := 0
		for _, event := range loadJobStoreEvents(t, jm) {
			if event.WatchSend != nil && event.WatchSend.Key.WatchID == watch.WatchID && !event.WatchSend.EndNotice {
				n++
			}
		}
		return n
	}

	// First subscription: the pre-rebind question arrives.
	observeRecovery(t, jm, watch.WatchID, question("question-wg_aaa-1"))
	if got := deliveries("question-wg_aaa-1"); got != 1 {
		t.Fatalf("deliveries after the first question = %d, want 1", got)
	}

	// A repeat of that exact identity is still deduped: the same event replayed
	// over the same subscription must not wake the Manager twice.
	observeRecovery(t, jm, watch.WatchID, question("question-wg_aaa-1"))
	if got := deliveries("question-wg_aaa-1"); got != 1 {
		t.Fatalf("deliveries after repeating the same identity = %d, want 1", got)
	}

	// After a rebind the new subscription numbers its own events from one, but
	// its IDs carry a different subscription prefix, so the next question is a
	// new identity and must be delivered.
	observeRecovery(t, jm, watch.WatchID, question("question-wg_bbb-1"))
	if got := deliveries("question-wg_bbb-1"); got != 1 {
		t.Fatalf("deliveries after a rebind question = %d, want 1 for its new identity", got)
	}
	if got := deliveries("question-wg_aaa-1"); got != 1 {
		t.Fatalf("deliveries for the earlier identity after rebind = %d, want 1", got)
	}
	if got := deliveries("question-wg_bbb-1"); got != 1 {
		t.Fatalf("deliveries for the rebind identity = %d, want 1", got)
	}
	if got := totalDeliveries(); got != 2 {
		t.Fatalf("total non-end deliveries after rebind = %d, want 2", got)
	}
}

func TestManagerWatchRecoverySnapshotDeliversReplacementQuestionInSameTurn(t *testing.T) {
	root := newMessagingRoot(t, newMessagingAdapter(), nil)
	jm := root.jobManager
	const ref, instance, generation, turn = "local:worker", "worker-instance", "7@worker", "turn-1"
	watch, err := jm.configureHubWatch(ref, instance, generation, "local:manager", []string{"question"}, false)
	if err != nil {
		t.Fatal(err)
	}
	snapshot := func(question string, count int) appwire.SessionWatchUpdate {
		return appwire.SessionWatchUpdate{
			Metadata: appwire.SessionObservationMetadata{Ref: ref, InstanceID: instance, GenerationID: generation},
			Snapshot: &appwire.ThreadReadResponse{
				BootGeneration: generation,
				Thread: appwire.Thread{Evener: appwire.EvenerThread{
					Ref: ref, InstanceID: instance, ActiveTurnID: turn, AskPending: true,
					PendingQuestion: &appwire.PendingQuestion{Question: question, Count: count},
				}},
			},
		}
	}
	observeRecovery(t, jm, watch.WatchID, snapshot("Q1", 1), snapshot("Q2", 1), snapshot("Q2", 1))
	deliveries := 0
	for _, event := range loadJobStoreEvents(t, jm) {
		if event.WatchSend != nil && event.WatchSend.Key.WatchID == watch.WatchID && !event.WatchSend.EndNotice {
			deliveries++
		}
	}
	if deliveries != 2 {
		t.Fatalf("question deliveries after replacement recovery snapshot = %d, want 2", deliveries)
	}
}

// A resync re-reads authoritative state while the notification drain continues
// (job-control.md). On a target whose observations keep flowing across the
// resync it is not an observation loss, so it must not deliver an
// interruption notice.
func TestManagerWatchResyncOnFlowingObservationDeliversNoInterruptionNotice(t *testing.T) {
	root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) { cfg.Manager = true })
	jm := root.jobManager
	watch, err := jm.configureHubWatch("local:worker", "worker-instance", "1", "local:manager", []string{"communicate"}, true)
	if err != nil {
		t.Fatal(err)
	}
	meta := appwire.SessionObservationMetadata{Ref: "local:worker", InstanceID: "worker-instance", GenerationID: "1"}
	// A live recorded observation flows first, so the resync cycles below
	// arrive on a stream whose drain is demonstrably continuing.
	flowing := appwire.SessionWatchUpdate{Metadata: meta, Snapshot: &appwire.ThreadReadResponse{
		BootGeneration: "1",
		Thread: appwire.Thread{Evener: appwire.EvenerThread{Ref: meta.Ref, InstanceID: meta.InstanceID, ActiveTurnID: "A"}, Turns: []appwire.Turn{{
			ID: "A",
			Items: []appwire.ThreadItem{{ID: "flow-1", TranscriptKey: "flow-1", Observation: &appwire.SessionObservationMetadata{
				Ref: meta.Ref, InstanceID: meta.InstanceID, GenerationID: meta.GenerationID,
				EntryID: "flow-1", TurnID: "A", CausalKnown: true,
			}}},
		}}},
	}}
	observeRecovery(t, jm, watch.WatchID, flowing)
	resync := appwire.SessionWatchUpdate{Metadata: meta, Notification: appwire.NotificationMessage(appwire.NotifyEvenerThreadResync, appwire.ThreadResyncParams{Ref: meta.Ref}).Notification}
	// Two independent resync cycles, each followed by the authoritative
	// re-read the hub's runtime performs after a resync.
	for range 2 {
		observeRecovery(t, jm, watch.WatchID, resync, flowing)
	}
	notices := 0
	deliveredFlow := 0
	wantInterruption := meta.Ref + "#interruption"
	wantFlow := "worker-instance/1/flow-1:communicate"
	for _, event := range loadJobStoreEvents(t, jm) {
		if event.WatchSend == nil || event.WatchSend.Key.WatchID != watch.WatchID {
			continue
		}
		switch event.WatchSend.TriggerIdentity {
		case wantInterruption:
			notices++
		case wantFlow:
			deliveredFlow++
		}
	}
	if notices != 0 {
		t.Fatalf("resync cycles on a flowing observation delivered %d stale interruption notices, want 0", notices)
	}
	if deliveredFlow == 0 {
		t.Fatal("flowing observation was never delivered")
	}
}

// A resync re-reads authoritative state; it must neither end nor suspend a
// completion-only watch nor deliver an interruption notice, and the watch
// must still complete on the recorded verdict the re-read replays.
func TestManagerWatchResyncKeepsCompletionWatchArmedWithoutNotice(t *testing.T) {
	root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) { cfg.Manager = true })
	jm := root.jobManager
	watch, err := jm.configureHubWatch("local:worker", "worker-instance", "1", "local:manager", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	meta := appwire.SessionObservationMetadata{Ref: "local:worker", InstanceID: "worker-instance", GenerationID: "1"}
	resync := appwire.SessionWatchUpdate{Metadata: meta, Notification: appwire.NotificationMessage(appwire.NotifyEvenerThreadResync, appwire.ThreadResyncParams{Ref: meta.Ref}).Notification}
	observeRecovery(t, jm, watch.WatchID, resync, resync)
	jm.mu.Lock()
	_, cfg, ok := jm.watchConfigByIDLocked(watch.WatchID)
	suspended := ok && cfg.hubSuspended
	jm.mu.Unlock()
	if !ok {
		t.Fatal("resync ended durable completion watch")
	}
	if suspended {
		t.Fatal("resync suspended a watch whose observation never stopped")
	}
	if notices := countWatchSends(t, jm, watch.WatchID, meta.Ref+"#interruption"); notices != 0 {
		t.Fatalf("resync delivered %d interruption notices, want 0", notices)
	}
	accepted := true
	terminal := meta
	terminal.EntryID, terminal.TurnID, terminal.CausalKnown = "terminal:A", "A", true
	terminal.TerminalAccepted, terminal.EndTurn, terminal.EndReason = &accepted, true, "done"
	reRead := appwire.SessionWatchUpdate{Metadata: meta, Snapshot: &appwire.ThreadReadResponse{
		BootGeneration: "1",
		Thread: appwire.Thread{Evener: appwire.EvenerThread{Ref: meta.Ref, InstanceID: meta.InstanceID, ActiveTurnID: "A"}, Turns: []appwire.Turn{{
			ID:    "A",
			Items: []appwire.ThreadItem{{ID: "terminal:A", TranscriptKey: "terminal:A", Observation: &terminal}},
		}}},
	}}
	observeRecovery(t, jm, watch.WatchID, reRead)
	if managerHubWatchPresent(jm, watch.WatchID) {
		t.Fatal("recorded terminal verdict after resync did not complete the watch")
	}
	if got := countWatchSends(t, jm, watch.WatchID, "worker-instance/1/terminal:A:communicate:completed"); got != 1 {
		t.Fatalf("completion deliveries=%d want=1", got)
	}
}

// countWatchSends counts journaled watch-send events for watchID whose trigger
// identity equals want.
func countWatchSends(t *testing.T, jm *jobManager, watchID, want string) int {
	t.Helper()
	count := 0
	for _, event := range loadJobStoreEvents(t, jm) {
		if event.WatchSend != nil && event.WatchSend.Key.WatchID == watchID && event.WatchSend.TriggerIdentity == want {
			count++
		}
	}
	return count
}
