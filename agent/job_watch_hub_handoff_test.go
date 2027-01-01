package agent

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/appserver"
	"primeradiant.com/evener/internal/testwait"
)

// Mutation caught: hashing raw selector order or duplicates replaces a durable
// registration, drops pending sends, cancels its subscription and forgets dedup.
func TestHubWatchEquivalentSelectorsPreserveDurableState(t *testing.T) {
	t.Parallel()
	for _, initial := range [][]string{{"approval", "question"}, {"question", "approval", "question"}} {
		t.Run(initial[0], func(t *testing.T) {
			t.Parallel()
			root := newMessagingRoot(t, newMessagingAdapter(), nil)
			jm := root.jobManager
			original := append([]string(nil), initial...)
			first, err := jm.configureHubWatch("local:worker", "instance", "boot", "local:manager", initial, true)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(initial, original) {
				t.Fatal("initial selectors mutated")
			}
			subscription, cancel := context.WithCancel(t.Context())
			defer cancel()
			if !root.installHubWatchSubscription(jm, first.WatchID, cancel) {
				t.Fatal("subscription not installed")
			}
			question := appwire.SessionWatchUpdate{Event: "question", Metadata: appwire.SessionObservationMetadata{Ref: "local:worker", InstanceID: "instance", GenerationID: "boot", EntryID: "question:A", TurnID: "A", CausalKnown: true}}
			if err := jm.onHubObservation(first.WatchID, question); err != nil {
				t.Fatal(err)
			}
			jm.suspendHubWatch(first.WatchID)
			before := loadWatchSendRecord(t, jm)
			if len(before.Pending) != 2 {
				t.Fatalf("pending=%d, want question and interruption", len(before.Pending))
			}
			for _, selectors := range [][]string{{"question", "approval"}, {"approval", "question", "approval"}, {"question", "question", "approval", "approval"}} {
				input := append([]string(nil), selectors...)
				next, err := jm.configureHubWatch("local:worker", "instance", "boot", "local:manager", selectors, true)
				if err != nil {
					t.Fatal(err)
				}
				after := loadWatchSendRecord(t, jm)
				// Report all three concrete effects on RED, not only the changed ID.
				samePending := reflect.DeepEqual(before.Pending, after.Pending)
				jm.mu.Lock()
				_, cfg, present := jm.watchConfigByIDLocked(first.WatchID)
				intact := present && cfg.hubTurnBound && cfg.hubTurnID == "A" && cfg.hubSuspended && len(cfg.hubSeen) == 1 && reflect.DeepEqual(cfg.events, []string{"approval", "question"})
				jm.mu.Unlock()
				if next.WatchID != first.WatchID || next.ReplacedExisting || !samePending || !intact || subscription.Err() != nil {
					t.Fatalf("equivalent selectors replaced durable state: same_id=%v replaced=%v same_pending=%v evidence_intact=%v subscription_canceled=%v", next.WatchID == first.WatchID, next.ReplacedExisting, samePending, intact, subscription.Err() != nil)
				}
				if !reflect.DeepEqual(input, selectors) {
					t.Fatal("replacement selectors mutated")
				}
				if err := jm.onHubObservation(first.WatchID, question); err != nil {
					t.Fatal(err)
				}
				if got := loadWatchSendRecord(t, jm); !reflect.DeepEqual(before.Pending, got.Pending) {
					t.Fatal("duplicate observation changed pending identity")
				}
			}
			registered, cleared, dropped, pending := 0, 0, 0, 0
			for _, e := range loadJobStoreEvents(t, jm) {
				switch e.Kind {
				case jobstore.EventWatchRegistered:
					registered++
				case jobstore.EventWatchCleared:
					cleared++
				case jobstore.EventWatchSendDropped:
					dropped++
				case jobstore.EventWatchSendPending:
					pending++
				}
			}
			if registered != 1 || cleared != 0 || dropped != 0 || pending != 2 {
				t.Fatalf("journal registered=%d cleared=%d dropped=%d pending=%d", registered, cleared, dropped, pending)
			}
			// Real changes must still replace and discard the old registration's sends.
			changed, err := jm.configureHubWatch("local:worker", "instance", "boot", "local:manager", []string{"approval"}, true)
			if err != nil || changed.WatchID == first.WatchID || !changed.ReplacedExisting {
				t.Fatalf("changed selectors=%+v err=%v", changed, err)
			}
			if got := loadWatchSendRecord(t, jm); len(got.Pending) != 0 {
				t.Fatalf("changed selectors retained pending=%d", len(got.Pending))
			}
			if !root.installHubWatchSubscription(jm, changed.WatchID, func() {}) {
				t.Fatal("replacement subscription not installed")
			}
			if subscription.Err() == nil {
				t.Fatal("genuine replacement retained old subscription")
			}
			completion, err := jm.configureHubWatch("local:worker", "instance", "boot", "local:manager", []string{"approval"}, false)
			if err != nil || completion.WatchID == changed.WatchID || !completion.ReplacedExisting {
				t.Fatalf("changed completion=%+v err=%v", completion, err)
			}
		})
	}
}

type overflowRecoveryPeer struct {
	initial          appwire.SessionWatchUpdate
	stalled, healthy chan appwire.SessionWatchUpdate
	started          chan context.Context
}

func (*overflowRecoveryPeer) State(context.Context) (appwire.ManagerView, error) {
	return appwire.ManagerView{Ref: "local:manager", InstanceID: "manager-instance", Manager: true}, nil
}
func (*overflowRecoveryPeer) Invoke(context.Context, appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
	return appwire.SessionOperationResponse{}, appwire.InvalidRequest("unused")
}
func (p *overflowRecoveryPeer) Watch(ctx context.Context, r appwire.SessionWatchRequest) (<-chan appwire.SessionWatchUpdate, error) {
	if r.Ref == "local:stalled" {
		p.started <- ctx
		return p.stalled, nil
	}
	// A real Manager stream delivers its authoritative snapshot as the first
	// update. Queue it before announcing the watch, so the test's later updates
	// cannot overtake the baseline a rebind validates.
	p.healthy <- p.initial
	p.started <- ctx
	return p.healthy, nil
}

// Mutation caught: channel closure ends instead of suspends a durable watch,
// binding replacement cannot rearm it, or replay drops pending/dedup identity.
// The stalled consumer is deliberately unread at the public client boundary.
// The second watch uses the real agent consumer, journal and rebind owner.
func TestManagerWatchOverflowRebindPreservesPendingCompletion(t *testing.T) {
	t.Parallel()
	root := newMessagingRoot(t, newMessagingAdapter(), func(c *SessionConfig) { c.Manager = true })
	server := appserver.NewServer(appserver.ServerConfig{})
	type installation struct {
		ctx    context.Context
		client appwire.SessionHubClient
	}
	bound := make(chan installation, 1)
	server.InstallSessionTools(func(ctx context.Context, _ appwire.SessionBinding, c appwire.SessionHubClient) error {
		bound <- installation{ctx, c}
		return nil
	})
	endpoint := httptest.NewServer(http.HandlerFunc(server.ServeWebSocket))
	t.Cleanup(endpoint.Close)
	meta := appwire.SessionObservationMetadata{Ref: "local:worker", InstanceID: "instance", GenerationID: "boot"}
	initial := appwire.SessionWatchUpdate{Metadata: meta, Snapshot: &appwire.ThreadReadResponse{BootGeneration: "boot", Thread: appwire.Thread{Evener: appwire.EvenerThread{Ref: "local:worker", InstanceID: "instance", ActiveTurnID: "A", AskPending: true}}}}
	connect := func() (installation, *overflowRecoveryPeer) {
		t.Helper()
		transport, err := appwire.DialWebSocket(t.Context(), "ws"+endpoint.URL[len("http"):], endpoint.Client())
		if err != nil {
			t.Fatal(err)
		}
		client := appwire.NewClient(transport)
		t.Cleanup(func() { _ = client.Close() })
		peer := &overflowRecoveryPeer{initial: initial, stalled: make(chan appwire.SessionWatchUpdate), healthy: make(chan appwire.SessionWatchUpdate, 4), started: make(chan context.Context, 2)}
		client.SetSessionTools(appwire.SessionBinding{Ref: "local:manager", InstanceID: "manager-instance", HubID: "hub", BindingID: "binding"}, peer)
		client.Start(t.Context())
		if _, err := client.Initialize(t.Context(), appwire.InitializeParams{ProtocolVersion: appwire.ProtocolVersion}); err != nil {
			t.Fatal(err)
		}
		if err := client.BindSessionTools(t.Context()); err != nil {
			t.Fatal(err)
		}
		installed := <-bound
		root.SetHubClient(installed.client)
		return installed, peer
	}
	first, peer := connect()
	if _, err := root.configureHubWatchRuntime(t.Context(), map[string]any{"operation": "create", "hub": map[string]any{"ref": "local:worker", "events": []string{"question"}, "completion": true}}); err != nil {
		t.Fatal(err)
	}
	healthyCtx := <-peer.started
	jm := root.jobManager
	// Durable pending state has no public completion signal.
	testwait.Until(t, "initial pending question", func() bool { return len(loadWatchSendRecord(t, jm).Pending) == 1 })
	before := loadWatchSendRecord(t, jm)
	var id string
	for _, pending := range before.Pending {
		id = pending.Key.WatchID
	}
	stalled, err := first.client.Watch(t.Context(), appwire.SessionWatchRequest{Ref: "local:stalled"})
	if err != nil {
		t.Fatal(err)
	}
	stalledCtx := <-peer.started
	for range cap(stalled) + 1 {
		select {
		case peer.stalled <- appwire.SessionWatchUpdate{Event: "status"}:
		case <-t.Context().Done():
			t.Fatal("stalled producer not admitted")
		}
	}
	awaitSignal(t, first.ctx.Done(), "overflow disconnect")
	awaitSignal(t, healthyCtx.Done(), "healthy producer cancellation")
	awaitSignal(t, stalledCtx.Done(), "stalled producer cancellation")
	_, replacement := connect()
	var reboundCtx context.Context
	select {
	case reboundCtx = <-replacement.started: // Existing consumeHubWatch issued Watch itself.
	case <-t.Context().Done():
		t.Fatal("original watch did not rebind")
	}
	if !jm.hubWatchPresent(id) {
		t.Fatal("rebind replaced original durable registration")
	}
	accepted := true
	terminal := meta
	terminal.EntryID, terminal.TurnID, terminal.CausalKnown = "terminal:A", "A", true
	terminal.TerminalAccepted, terminal.EndTurn, terminal.EndReason = &accepted, true, "done"
	replacement.healthy <- appwire.SessionWatchUpdate{Event: "communicate", Metadata: terminal}
	replacement.healthy <- appwire.SessionWatchUpdate{Event: "communicate", Metadata: terminal}
	// Consumer cancellation follows its completion send, not just the earlier
	// registration removal, so journal assertions cannot outrun that send.
	awaitSignal(t, reboundCtx.Done(), "rebound consumer completion")
	if jm.hubWatchPresent(id) {
		t.Fatal("completed watch remains active")
	}
	after := loadWatchSendRecord(t, jm)
	for key, pending := range before.Pending {
		got := after.Pending[key]
		if got == nil || got.DeliveryID != pending.DeliveryID || got.Key != pending.Key {
			t.Fatal("overflow recovery lost pending question identity")
		}
	}
	questions, completions, registrations := 0, 0, 0
	for _, e := range loadJobStoreEvents(t, jm) {
		if e.Kind == jobstore.EventWatchRegistered && e.WatchID == id {
			registrations++
		}
		if e.Kind != jobstore.EventWatchSendPending || e.WatchSend == nil || e.WatchSend.Key.WatchID != id {
			continue
		}
		switch e.WatchSend.TriggerIdentity {
		case "instance/boot/question:A:question":
			questions++
		case "instance/boot/terminal:A:communicate:completed":
			completions++
		}
		if e.WatchSend.EndNotice {
			t.Fatal("overflow permanently ended healthy durable watch")
		}
	}
	if registrations != 1 || questions != 1 || completions != 1 {
		t.Fatalf("registrations=%d questions=%d completions=%d", registrations, questions, completions)
	}
}

func TestHubWatchConfigurationReplacement(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		before, after []string
		completion    bool
		replaced      bool
	}{
		{"identical", []string{"question"}, []string{"question"}, false, false},
		{"selectors", []string{"question"}, []string{"communicate"}, false, true},
		{"completion", []string{"question"}, []string{"question"}, true, true},
		{"remove_selector", []string{"question", "status"}, []string{"question"}, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := newMessagingRoot(t, newMessagingAdapter(), func(c *SessionConfig) { c.Manager = true })
			jm := root.jobManager
			first, err := jm.configureHubWatch("local:worker", "instance", "boot", "local:manager", tc.before, false)
			if err != nil {
				t.Fatal(err)
			}
			second, err := jm.configureHubWatch("local:worker", "instance", "boot", "local:manager", tc.after, tc.completion)
			if err != nil {
				t.Fatal(err)
			}
			if second.ReplacedExisting != tc.replaced || (second.WatchID != first.WatchID) != tc.replaced {
				t.Fatalf("replacement=%+v first=%+v", second, first)
			}
			jm.mu.Lock()
			_, cfg, ok := jm.watchConfigByIDLocked(second.WatchID)
			correct := ok && reflect.DeepEqual(cfg.events, tc.after) && cfg.hubCompletion == tc.completion && jm.watches.Len() == 1
			jm.mu.Unlock()
			if !correct {
				t.Fatal("requested configuration not installed exactly once")
			}
			registered, cleared := 0, 0
			for _, e := range loadJobStoreEvents(t, jm) {
				if e.Kind == jobstore.EventWatchRegistered {
					registered++
				}
				if e.Kind == jobstore.EventWatchCleared {
					cleared++
				}
			}
			want := 1
			if tc.replaced {
				want = 2
			}
			if registered != want || cleared != want-1 {
				t.Fatalf("journal registered=%d cleared=%d", registered, cleared)
			}
		})
	}
}

func TestHubWatchReplacementAtCapacity(t *testing.T) {
	t.Parallel()
	root := newMessagingRoot(t, newMessagingAdapter(), func(c *SessionConfig) { c.Manager = true })
	jm := root.jobManager
	for i := range maxLiveWatches {
		if _, err := jm.configureHubWatch(fmt.Sprintf("local:worker-%d", i), "instance", "boot", "local:manager", []string{"question"}, false); err != nil {
			t.Fatal(err)
		}
	}
	for _, completion := range []bool{false, true} {
		if _, err := jm.configureHubWatch("local:worker-0", "instance", "boot", "local:manager", []string{"question"}, completion); err != nil {
			t.Fatalf("same-key admission at capacity: %v", err)
		}
	}
	if _, err := jm.configureHubWatch("local:overflow", "instance", "boot", "local:manager", nil, true); err == nil {
		t.Fatal("fresh watch exceeded unchanged bound")
	}
}

// Drive the runtime's real subscription lifetime owner with cancellable contexts.
// No fake hub/client: the E2E covers wire setup, this covers delayed installation
// and cleanup interleavings without relying on goroutine scheduling.
func TestHubWatchReplacementSubscriptionLifetime(t *testing.T) {
	t.Parallel()
	for _, lateOldInstall := range []bool{false, true} {
		t.Run(strconv.FormatBool(lateOldInstall), func(t *testing.T) {
			root := newMessagingRoot(t, newMessagingAdapter(), func(c *SessionConfig) { c.Manager = true })
			jm := root.jobManager
			old, err := jm.configureHubWatch("local:worker", "instance", "boot", "local:manager", []string{"question"}, false)
			if err != nil {
				t.Fatal(err)
			}
			oldCtx, oldCancel := context.WithCancel(t.Context())
			defer oldCancel()
			if !lateOldInstall && !root.installHubWatchSubscription(jm, old.WatchID, oldCancel) {
				t.Fatal("initial subscription rejected")
			}
			replacement, err := jm.configureHubWatch("local:worker", "instance", "boot", "local:manager", nil, true)
			if err != nil {
				t.Fatal(err)
			}
			nextCtx, nextCancel := context.WithCancel(t.Context())
			defer nextCancel()
			if !root.installHubWatchSubscription(jm, replacement.WatchID, nextCancel) {
				t.Fatal("replacement subscription rejected")
			}
			if lateOldInstall && root.installHubWatchSubscription(jm, old.WatchID, oldCancel) {
				t.Fatal("retired registration resurrected")
			}
			if oldCtx.Err() == nil || nextCtx.Err() != nil {
				t.Fatalf("old=%v replacement=%v", oldCtx.Err(), nextCtx.Err())
			}
			duplicate, stopDuplicate := context.WithCancel(t.Context())
			defer stopDuplicate()
			if root.installHubWatchSubscription(jm, replacement.WatchID, stopDuplicate) || duplicate.Err() == nil {
				t.Fatal("duplicate subscription not cancelled")
			}
			root.cancelHubWatch(old.WatchID) // delayed old consumer cleanup
			root.mu.Lock()
			one := root.hub.WatchCancelCount() == 1 && root.hub.HasWatchCancel(replacement.WatchID)
			root.mu.Unlock()
			if !one || nextCtx.Err() != nil {
				t.Fatal("old cleanup removed replacement")
			}
			root.cancelHubWatch(replacement.WatchID)
			if nextCtx.Err() == nil {
				t.Fatal("replacement cancellation did not release subscription")
			}
		})
	}
}

func TestHubWatchReplacementDropsPendingBeforeRegistration(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	old, err := jm.configureHubWatch("local:worker", "instance", "boot", "local:manager", []string{"question"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := jm.onHubObservation(old.WatchID, appwire.SessionWatchUpdate{Event: "question", Metadata: appwire.SessionObservationMetadata{Ref: "local:worker", InstanceID: "instance", GenerationID: "boot", EntryID: "question", CausalKnown: true}}); err != nil {
		t.Fatal(err)
	}
	next, err := jm.configureHubWatch("local:worker", "instance", "boot", "local:manager", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	var pending, dropped, cleared, registered int64
	for _, e := range loadJobStoreEvents(t, jm) {
		switch e.Kind {
		case jobstore.EventWatchSendPending:
			pending = e.Seq
		case jobstore.EventWatchSendDropped:
			dropped = e.Seq
		case jobstore.EventWatchCleared:
			cleared = e.Seq
		case jobstore.EventWatchRegistered:
			if e.WatchID == next.WatchID {
				registered = e.Seq
			}
		}
	}
	if pending == 0 || dropped <= pending || registered <= dropped || cleared <= registered {
		t.Fatalf("replacement journal order pending=%d dropped=%d cleared=%d registered=%d", pending, dropped, cleared, registered)
	}
}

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
	jm := newHubWatchManager(t)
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
	jm := newHubWatchManager(t)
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
	jm := newHubWatchManager(t)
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
	jm := newHubWatchManager(t)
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
	if jm.hubWatchPresent(watch.WatchID) {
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

type managerSetupCancelClient struct {
	view       appwire.ManagerView
	watchCtx   chan context.Context
	updates    chan appwire.SessionWatchUpdate
	watchCalls int
	blockSetup bool
}

func (jm *jobManager) configureHubWatch(ref, instance, generation, caller string, selectors []string, completion bool) (watch.Result, error) {
	return jm.configureHubWatchContext(context.Background(), ref, instance, generation, caller, selectors, completion, "", 0)
}

func (c *managerSetupCancelClient) State(context.Context) (appwire.ManagerView, error) {
	return c.view, nil
}
func (*managerSetupCancelClient) Invoke(context.Context, appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
	return appwire.SessionOperationResponse{}, nil
}
func (c *managerSetupCancelClient) Watch(ctx context.Context, _ appwire.SessionWatchRequest) (<-chan appwire.SessionWatchUpdate, error) {
	c.watchCalls++
	c.watchCtx <- ctx
	if c.blockSetup {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return c.updates, nil
}

func TestManagerWatchSetupCancellationStopsBlockedWatchWithoutRegistration(t *testing.T) {
	t.Parallel()
	root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) { cfg.Manager = true })
	client := &managerSetupCancelClient{
		view:       appwire.ManagerView{Ref: "local:manager", InstanceID: "manager-instance", Manager: true},
		watchCtx:   make(chan context.Context, 1),
		updates:    make(chan appwire.SessionWatchUpdate),
		blockSetup: true,
	}
	root.SetHubClient(client)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := root.configureHubWatchRuntime(ctx, map[string]any{"operation": "create", "hub": map[string]any{"ref": "local:worker", "events": []string{"status"}}})
		result <- err
	}()
	var watchCtx context.Context
	awaitWithin(t, 10*time.Second, "client.Watch setup beginning", func() { watchCtx = <-client.watchCtx })
	cancel()
	awaitWithin(t, 10*time.Second, "blocked Watch context cancellation", func() { <-watchCtx.Done() })
	awaitWithin(t, 10*time.Second, "cancelled watch setup returning", func() {
		err := <-result
		if !errors.Is(err, context.Canceled) {
			t.Errorf("setup error = %v, want context.Canceled", err)
		}
	})
	if client.watchCalls != 1 {
		t.Fatalf("Watch calls = %d, want 1", client.watchCalls)
	}
	if jm := root.jobManager; jm != nil {
		jm.mu.Lock()
		defer jm.mu.Unlock()
		for cfg := range jm.watches.Values() {
			if cfg.hubRef == "local:worker" {
				t.Fatal("cancelled setup left a durable watch registration")
			}
		}
	}
}

func TestManagerWatchSetupCancellationAfterSnapshotPreventsRegistration(t *testing.T) {
	t.Parallel()
	root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) { cfg.Manager = true })
	jm := root.jobManager
	if jm == nil {
		t.Fatal("session has no job manager")
	}
	jm.mu.Lock()
	managerLocked := true
	defer func() {
		if managerLocked {
			jm.mu.Unlock()
		}
	}()

	updates := make(chan appwire.SessionWatchUpdate)
	received := make(chan struct{})
	update := appwire.SessionWatchUpdate{Snapshot: &appwire.ThreadReadResponse{BootGeneration: "7@worker", Thread: appwire.Thread{Evener: appwire.EvenerThread{Ref: "local:worker", InstanceID: "worker-instance"}}}, Metadata: appwire.SessionObservationMetadata{Ref: "local:worker", InstanceID: "worker-instance", GenerationID: "7@worker"}}
	client := &managerSetupCancelClient{view: appwire.ManagerView{Ref: "local:manager", InstanceID: "manager-instance", Manager: true}, watchCtx: make(chan context.Context, 1), updates: updates}
	root.SetHubClient(client)
	go func() {
		updates <- update
		close(received)
	}()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := root.configureHubWatchRuntime(ctx, map[string]any{"operation": "create", "hub": map[string]any{"ref": "local:worker", "events": []string{"status"}}})
		result <- err
	}()
	awaitWithin(t, 10*time.Second, "client.Watch setup beginning", func() { <-client.watchCtx })
	awaitWithin(t, 10*time.Second, "initial snapshot consumed before registration", func() { <-received })
	cancel()
	jm.mu.Unlock()
	managerLocked = false

	awaitWithin(t, 10*time.Second, "cancelled setup returning", func() {
		err := <-result
		if !errors.Is(err, context.Canceled) {
			t.Errorf("setup error = %v, want context.Canceled", err)
		}
	})
	jm.mu.Lock()
	managerLocked = true
	for cfg := range jm.watches.Values() {
		if cfg.hubRef == "local:worker" {
			t.Fatal("cancelled setup left a durable watch registration")
		}
	}
	jm.mu.Unlock()
	managerLocked = false
	root.mu.Lock()
	defer root.mu.Unlock()
	if root.hub.WatchCancelCount() != 0 {
		t.Fatalf("cancelled setup retained %d transport subscriptions", root.hub.WatchCancelCount())
	}
}

func TestManagerWatchSetupCancellationAfterRegistrationDurablyEndsWatch(t *testing.T) {
	t.Parallel()
	root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) { cfg.Manager = true })
	jm := root.jobManager
	if jm == nil {
		t.Fatal("session has no job manager")
	}
	updates := make(chan appwire.SessionWatchUpdate, 1)
	updates <- appwire.SessionWatchUpdate{Snapshot: &appwire.ThreadReadResponse{BootGeneration: "7@worker", Thread: appwire.Thread{Evener: appwire.EvenerThread{Ref: "local:worker", InstanceID: "worker-instance"}}}, Metadata: appwire.SessionObservationMetadata{Ref: "local:worker", InstanceID: "worker-instance", GenerationID: "7@worker"}}
	client := &managerSetupCancelClient{view: appwire.ManagerView{Ref: "local:manager", InstanceID: "manager-instance", Manager: true}, watchCtx: make(chan context.Context, 1), updates: updates}
	root.SetHubClient(client)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	watchCtxDone := make(chan struct{})
	appendEvents := jm.appendEvents
	var canceled bool
	jm.appendEvents = func(events []jobstore.Event) error {
		if err := appendEvents(events); err != nil {
			return err
		}
		if !canceled {
			canceled = true
			cancel()
			// Hold configureHubWatchContext inside the journal append boundary until
			// AfterFunc has canceled its watch context.
			<-watchCtxDone
		}
		return nil
	}
	defer func() { jm.appendEvents = appendEvents }()
	result := make(chan error, 1)
	go func() {
		_, err := root.configureHubWatchRuntime(ctx, map[string]any{"operation": "create", "hub": map[string]any{"ref": "local:worker", "events": []string{"status"}}})
		result <- err
	}()
	var watchCtx context.Context
	awaitWithin(t, 10*time.Second, "client.Watch setup beginning", func() { watchCtx = <-client.watchCtx })
	go func() { <-watchCtx.Done(); close(watchCtxDone) }()
	awaitWithin(t, 10*time.Second, "canceled setup returning", func() {
		err := <-result
		if !errors.Is(err, context.Canceled) {
			t.Errorf("setup error = %v, want context.Canceled", err)
		}
	})
	jm.mu.Lock()
	for cfg := range jm.watches.Values() {
		if cfg.hubRef == "local:worker" {
			jm.mu.Unlock()
			t.Fatal("canceled setup left an active Manager hub watch")
		}
	}
	jm.mu.Unlock()
	var cleared bool
	for _, event := range loadJobStoreEvents(t, jm) {
		if event.Kind == jobstore.EventWatchCleared {
			cleared = true
		}
	}
	if !cleared {
		t.Fatal("canceled setup did not durably append WatchCleared")
	}
	root.mu.Lock()
	defer root.mu.Unlock()
	if root.hub.WatchCancelCount() != 0 {
		t.Fatalf("canceled setup installed %d transport subscriptions", root.hub.WatchCancelCount())
	}
}

func TestManagerWatchEstablishedSubscriptionOutlivesToolContext(t *testing.T) {
	t.Parallel()
	root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) { cfg.Manager = true })
	updates := make(chan appwire.SessionWatchUpdate, 2)
	updates <- appwire.SessionWatchUpdate{Snapshot: &appwire.ThreadReadResponse{BootGeneration: "7@worker", Thread: appwire.Thread{Evener: appwire.EvenerThread{Ref: "local:worker", InstanceID: "worker-instance"}}}, Metadata: appwire.SessionObservationMetadata{Ref: "local:worker", InstanceID: "worker-instance", GenerationID: "7@worker"}}
	client := &managerSetupCancelClient{view: appwire.ManagerView{Ref: "local:manager", InstanceID: "manager-instance", Manager: true}, watchCtx: make(chan context.Context, 1), updates: updates}
	root.SetHubClient(client)
	tokens := make(chan delivery.JobNotification, 1)
	root.jobManager.enqueue = func(n delivery.JobNotification) { tokens <- n }
	ctx, cancel := context.WithCancel(context.Background())
	_, err := root.configureHubWatchRuntime(ctx, map[string]any{"operation": "create", "hub": map[string]any{"ref": "local:worker", "events": []string{"status"}}})
	if err != nil {
		t.Fatal(err)
	}
	awaitWithin(t, 10*time.Second, "client.Watch subscription start", func() { <-client.watchCtx })
	cancel()
	updates <- appwire.SessionWatchUpdate{Event: "status", Metadata: appwire.SessionObservationMetadata{Ref: "local:worker", InstanceID: "worker-instance", GenerationID: "7@worker", EntryID: "after-tool-return", CausalKnown: true}}
	var token delivery.JobNotification
	awaitWithin(t, 10*time.Second, "observation after originating tool cancellation", func() { token = <-tokens })
	if token.WatchSend == nil {
		t.Fatalf("post-cancellation observation token has no watch send: %#v", token)
	}
	jm := root.jobManager
	jm.mu.Lock()
	defer jm.mu.Unlock()
	for cfg := range jm.watches.Values() {
		if cfg.hubRef == "local:worker" {
			return
		}
	}
	t.Fatal("established watch did not survive originating tool context")
}
