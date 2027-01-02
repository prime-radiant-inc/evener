package agent

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/bucketref"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/internal/tool"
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

// hubWatchTestHangGuard sits far above every wait in the hub-watch tests:
// each completes in milliseconds once its seam-scaled event fires, so this
// ceiling exists only to fail a wedged producer instead of hanging the
// suite, never to pace the test.
const hubWatchTestHangGuard = 5 * time.Second

// managerWatchSnapshot is the initial worker observation the Manager hub-watch
// fixtures serve on a fresh subscription.
func managerWatchSnapshot(ref, instance, generation string) appwire.SessionWatchUpdate {
	return appwire.SessionWatchUpdate{
		Snapshot: &appwire.ThreadReadResponse{BootGeneration: generation, Thread: appwire.Thread{Evener: appwire.EvenerThread{Ref: ref, InstanceID: instance}}},
		Metadata: appwire.SessionObservationMetadata{Ref: ref, InstanceID: instance, GenerationID: generation},
	}
}

type outageWatchOptions struct {
	projectManager bool
	retryDelay     time.Duration
	outageBudget   time.Duration
	capacity       int
	client         func(*managerRecoverClient) SessionHubClient
}

type outageWatchFixture struct {
	root     *Session
	jm       *jobManager
	base     *managerRecoverClient
	first    chan appwire.SessionWatchUpdate
	snapshot appwire.SessionWatchUpdate
	watchID  string
}

// newOutageWatchFixture starts a Manager watch over a managerRecoverClient
// whose first stream carries the worker snapshot.
func newOutageWatchFixture(t *testing.T, ref, instance, generation string, opts outageWatchOptions) outageWatchFixture {
	t.Helper()
	root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) {
		cfg.Manager = true
		cfg.ProjectManager = opts.projectManager
		cfg.testOnly.hubWatchRetryDelay = opts.retryDelay
		cfg.testOnly.hubWatchStateOutageBudget = opts.outageBudget
	})
	snapshot := managerWatchSnapshot(ref, instance, generation)
	first := make(chan appwire.SessionWatchUpdate, 1)
	first <- snapshot
	base := &managerRecoverClient{
		view:         appwire.ManagerView{Ref: "local:manager", InstanceID: "manager-instance", Manager: true, ProjectManager: opts.projectManager},
		streams:      make(chan chan appwire.SessionWatchUpdate, opts.capacity),
		watches:      make(chan struct{}, opts.capacity),
		offlineReads: make(chan struct{}, 16),
		ended:        make(chan struct{}, opts.capacity),
	}
	base.streams <- first
	if opts.client != nil {
		root.SetHubClient(opts.client(base))
	} else {
		root.SetHubClient(base)
	}
	res, err := root.configureHubWatchRuntime(t.Context(), map[string]any{"operation": "create", "hub": map[string]any{"ref": ref, "events": []string{"communicate"}, "completion": true}})
	if err != nil {
		t.Fatal(err)
	}
	watchID := res.(tool.StateResult).State.(watch.ToolResult).WatchID
	<-base.watches
	jm := root.jobManager
	if jm == nil {
		t.Fatal("missing journal owner")
	}
	return outageWatchFixture{root: root, jm: jm, base: base, first: first, snapshot: snapshot, watchID: watchID}
}

// The peer's current target list is independent of the binding's lifetime.
type projectWatchPeer struct {
	*managerRecoverClient
	membershipMu sync.Mutex
	allowed      map[string]bool
	failNext     bool
	deleted      string
	history      func(appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error)
}

func (p *projectWatchPeer) setAllowed(ref string, allowed bool) {
	p.membershipMu.Lock()
	defer p.membershipMu.Unlock()
	p.allowed[ref] = allowed
}

func (p *projectWatchPeer) Invoke(_ context.Context, req appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
	var response appwire.SessionOperationResponse
	if p.history != nil && (req.Read != nil || req.Turns != nil) {
		return p.history(req)
	}
	if p.failNext && len(req.WatchTargets) != 0 {
		p.failNext = false
		return response, context.DeadlineExceeded
	}
	if len(req.WatchTargets) == 1 && req.WatchTargets[0] == p.deleted {
		return response, appwire.WireError{Code: appwire.CodeUnavailable, Data: appwire.ErrorData{MutationOutcome: appwire.MutationOutcomeTargetDeleted}}
	}
	p.membershipMu.Lock()
	defer p.membershipMu.Unlock()
	for _, ref := range req.WatchTargets {
		if p.allowed[ref] {
			response.WatchTargets = append(response.WatchTargets, ref)
		}
	}
	return response, nil
}

func newProjectWatchSession(t *testing.T, ref string) (*Session, *projectWatchPeer) {
	t.Helper()
	root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) {
		cfg.Manager, cfg.ProjectManager = true, true
		cfg.testOnly.hubWatchRetryDelay = time.Second
	})
	root.jobManager.enqueue = root.enqueueJobNotification
	peer := &projectWatchPeer{allowed: map[string]bool{ref: true}, managerRecoverClient: &managerRecoverClient{
		view:    appwire.ManagerView{Ref: "local:manager", InstanceID: "manager", Manager: true, ProjectManager: true},
		streams: make(chan chan appwire.SessionWatchUpdate, 2),
		watches: make(chan struct{}, 3), ended: make(chan struct{}, 3),
	}}
	root.SetHubClient(peer)
	return root, peer
}

func TestProjectManagerWatchRecoversAfterMembershipReadFails(t *testing.T) {
	for _, phase := range []string{"roster delivery", "individual snapshot", "individual delivery", "unchanged question"} {
		t.Run(phase, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const ref, other = "remote:worker", "local:other"
				root, peer := newProjectWatchSession(t, ref)
				peer.setAllowed(other, true)
				healthy := make(chan appwire.SessionWatchUpdate, 1)
				healthy <- managerWatchSnapshot(other, "other", "3@other")
				peer.streams <- healthy
				otherWatch, err := root.configureHubWatchRuntime(t.Context(), map[string]any{"operation": "create", "hub": map[string]any{"ref": other, "events": []string{"communicate"}}})
				if err != nil {
					t.Fatal(err)
				}
				defer root.cancelHubWatch(otherWatch.(tool.StateResult).State.(watch.ToolResult).WatchID)
				synctest.Wait()
				request := map[string]any{"ref": ref, "events": []string{"question"}}
				first, current := make(chan appwire.SessionWatchUpdate, 1), make(chan appwire.SessionWatchUpdate, 1)
				if phase == "roster delivery" {
					request = map[string]any{"scope": "top_level"}
					row := rosterEntry(ref, "idle")
					first <- rosterUpdate(1, true, row)
					// Identical republications generate no deltas on the live stream.
					current <- rosterUpdate(2, true, row)
				} else {
					firstTurn := "old"
					if phase == "unchanged question" {
						firstTurn = "current"
					}
					for stream, turn := range map[chan appwire.SessionWatchUpdate]string{first: firstTurn, current: "current"} {
						snapshot := managerWatchSnapshot(ref, "worker", "7@worker")
						snapshot.Snapshot.Thread.Evener.AskPending = true
						snapshot.Snapshot.Thread.Evener.ActiveTurnID = turn
						stream <- snapshot
					}
				}
				peer.streams <- first
				peer.streams <- current
				peer.failNext = phase == "individual snapshot"
				res, err := root.configureHubWatchRuntime(t.Context(), map[string]any{"operation": "create", "hub": request})
				if err != nil {
					t.Fatal(err)
				}
				id := res.(tool.StateResult).State.(watch.ToolResult).WatchID
				defer root.cancelHubWatch(id)
				synctest.Wait()
				if phase != "individual snapshot" {
					peer.failNext = true
					got, _, _ := root.filterDeliverableJobNotifications(root.drainJobNotifications())
					if len(got) != 0 {
						t.Errorf("failed membership check delivered %d frames", len(got))
					}
				}
				<-time.After(2 * time.Second)
				synctest.Wait()
				got, _, _ := root.filterDeliverableJobNotifications(root.drainJobNotifications())
				if len(got) != 1 || got[0].Watch.state.Key.WatchID != id || !root.jobManager.hubWatchPresent(id) {
					t.Fatalf("fresh deliveries=%d live=%t", len(got), root.jobManager.hubWatchPresent(id))
				}
				if phase == "roster delivery" {
					frame := got[0].Notification.WatchSendFrame
					if entries := rosterFrameEntries(t, frame); len(entries) != 1 || entries[0].Ref != ref || rosterFrameField(frame, "roster_initial: ") == "" {
						t.Fatalf("recovered roster = %+v", entries)
					}
				} else if got[0].Watch.state.TriggerIdentity != "worker/7@worker/question:current:question" {
					t.Fatalf("fresh question identity = %q", got[0].Watch.state.TriggerIdentity)
				}
				healthy <- appwire.SessionWatchUpdate{Event: "communicate", Metadata: appwire.SessionObservationMetadata{
					Ref: other, InstanceID: "other", GenerationID: "3@other", EntryID: "fresh", CausalKnown: true,
				}}
				synctest.Wait()
				got, _, _ = root.filterDeliverableJobNotifications(root.drainJobNotifications())
				if len(got) != 1 || got[0].Watch.state.Key.WatchTarget != other || len(peer.watches) != 3 || len(peer.ended) != 1 {
					t.Fatalf("other deliveries=%d subscriptions=%d canceled=%d", len(got), len(peer.watches), len(peer.ended))
				}
			})
		})
	}
}

func TestProjectManagerWatchRebindWaitsForCurrentMembership(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const ref = "remote:worker"
		peer := &projectWatchPeer{allowed: map[string]bool{ref: true}}
		fx := newOutageWatchFixture(t, ref, "worker-instance", "7@worker", outageWatchOptions{
			projectManager: true, retryDelay: time.Second, outageBudget: 2 * time.Second, capacity: 3,
			client: func(base *managerRecoverClient) SessionHubClient {
				peer.managerRecoverClient = base
				return peer
			},
		})
		synctest.Wait()
		peer.setAllowed(ref, false)
		accepted := true
		terminal := appwire.SessionWatchUpdate{Event: "communicate", Metadata: appwire.SessionObservationMetadata{
			Ref: ref, InstanceID: "worker-instance", GenerationID: "7@worker", EntryID: "terminal:A", TurnID: "A",
			CausalKnown: true, TerminalAccepted: &accepted, EndTurn: true, EndReason: "done",
		}}
		fx.first <- terminal
		synctest.Wait()
		if !fx.jm.hubWatchPresent(fx.watchID) || len(peer.ended) != 1 {
			t.Fatal("an excluded terminal event must retire only the stream")
		}
		second := make(chan appwire.SessionWatchUpdate, 1)
		peer.streams <- second
		fx.root.HubBindingChanged()
		close(fx.first)
		// A healthy binding with an unconfirmed target is not an outage.
		<-time.After(3 * time.Second)
		synctest.Wait()
		if !fx.jm.hubWatchPresent(fx.watchID) || len(peer.watches) != 0 {
			t.Fatalf("unconfirmed target: retained=%t resubscribed=%d", fx.jm.hubWatchPresent(fx.watchID), len(peer.watches))
		}
		peer.setAllowed(ref, true)
		<-time.After(time.Second)
		synctest.Wait()
		if len(peer.watches) != 1 {
			t.Fatal("the new binding did not admit the watch")
		}
		// Membership can change again before the first snapshot arrives.
		peer.setAllowed(ref, false)
		close(second)
		synctest.Wait()
		if !fx.jm.hubWatchPresent(fx.watchID) || len(peer.ended) != 2 {
			t.Fatalf("after denied snapshot: live=%t retired streams=%d", fx.jm.hubWatchPresent(fx.watchID), len(peer.ended))
		}
		third := make(chan appwire.SessionWatchUpdate, 1)
		third <- fx.snapshot
		peer.streams <- third
		peer.setAllowed(ref, true)
		<-time.After(time.Second)
		synctest.Wait()
		if !fx.jm.hubWatchPresent(fx.watchID) || len(peer.watches) != 2 || len(third) != 0 {
			t.Fatal("the watch did not recover from the fresh snapshot")
		}
		third <- terminal
		synctest.Wait()
		// Each subscription retires once. Only the confirmed observation
		// can produce a durable completion.
		completed := countWatchSends(t, fx.jm, fx.watchID, "worker-instance/7@worker/terminal:A:communicate:completed")
		if fx.jm.hubWatchPresent(fx.watchID) || len(peer.ended) != 3 || completed != 1 {
			t.Fatalf("after recovery: canceled subscriptions=%d completions=%d", len(peer.ended), completed)
		}
	})
}

func TestProjectManagerWatchContinuationRebind(t *testing.T) {
	unavailable := func(retry appwire.RetryDisposition, outcome appwire.MutationOutcome) error {
		return appwire.WireError{Code: appwire.CodeUnavailable, Data: appwire.ErrorData{
			EvenerErrorInfo: appwire.ErrorActionUnavailable, RetryDisposition: retry, MutationOutcome: outcome,
		}}
	}
	for _, tc := range []struct {
		name    string
		refusal error
		rebind  bool
	}{
		{"recovered before recheck", unavailable(appwire.RetryDispositionAutomatic, ""), true},
		{"invalid request", appwire.InvalidRequest("invalid history query"), false},
		{"blocked", unavailable(appwire.RetryDispositionBlocked, ""), false},
		{"deleted", unavailable(appwire.RetryDispositionNone, appwire.MutationOutcomeTargetDeleted), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const ref = "remote:worker"
				root, peer := newProjectWatchSession(t, ref)
				snapshot := managerWatchSnapshot(ref, "worker", "7@worker")
				snapshot.Snapshot.Thread.Evener.ActiveTurnID = "A"
				snapshot.Snapshot.Snapshot = &appwire.SnapshotIdentity{Incarnation: "history", Length: 2}
				accepted := true
				terminal := appwire.SessionObservationMetadata{
					Ref: ref, InstanceID: "worker", GenerationID: "7@worker", EntryID: "terminal:B", TurnID: "B",
					CausalKnown: true, TerminalAccepted: &accepted, EndTurn: true, EndReason: "done",
				}
				first := make(chan appwire.SessionWatchUpdate, 2)
				first <- snapshot
				first <- appwire.SessionWatchUpdate{Event: "communicate", Metadata: terminal}
				peer.streams <- first
				reads := 0
				peer.history = func(req appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
					reads++
					if req.Read == nil || req.Read.AnswerContinuation == nil {
						t.Error("expected an answer continuation read")
					}
					if reads == 1 {
						// The hub alone saw the exclusion. Every membership check succeeds.
						return appwire.SessionOperationResponse{}, tc.refusal
					}
					read := *snapshot.Snapshot
					read.AnswerContinuation = &appwire.AnswerContinuationVerdict{AncestorTurnID: "A", CandidateTurnID: "B", Matches: true}
					versioned := appwire.HistoryReadResponse(read)
					return appwire.SessionOperationResponse{Read: &versioned}, nil
				}
				result, err := root.configureHubWatchRuntime(t.Context(), map[string]any{"operation": "create", "hub": map[string]any{"ref": ref, "events": []string{"communicate"}, "completion": true}})
				if err != nil {
					t.Fatal(err)
				}
				id := result.(tool.StateResult).State.(watch.ToolResult).WatchID
				defer root.cancelHubWatch(id)
				synctest.Wait()
				ends := countWatchSends(t, root.jobManager, id, ref+"#ended")
				if !tc.rebind {
					if reads != 1 || ends != 1 || root.jobManager.hubWatchPresent(id) {
						t.Fatalf("permanent failure: reads=%d ends=%d", reads, ends)
					}
					return
				}
				if reads != 1 || ends != 0 || !root.jobManager.hubWatchPresent(id) || len(peer.ended) != 1 {
					t.Fatalf("after refusal: reads=%d ends=%d live=%t retired=%d", reads, ends, root.jobManager.hubWatchPresent(id), len(peer.ended))
				}
				replay := *snapshot.Snapshot
				replay.Thread.Turns = []appwire.Turn{{ID: "B", Items: []appwire.ThreadItem{{Observation: &terminal}}}}
				second := make(chan appwire.SessionWatchUpdate, 1)
				second <- appwire.SessionWatchUpdate{Metadata: snapshot.Metadata, Snapshot: &replay}
				peer.streams <- second
				<-time.After(time.Second)
				synctest.Wait()
				completed := countWatchSends(t, root.jobManager, id, "worker/7@worker/terminal:B:communicate:completed")
				ends = countWatchSends(t, root.jobManager, id, ref+"#ended")
				if reads != 2 || completed != 1 || ends != 0 || root.jobManager.hubWatchPresent(id) || len(peer.watches) != 2 {
					t.Fatalf("after recovery: reads=%d completions=%d subscriptions=%d", reads, completed, len(peer.watches))
				}
			})
		})
	}
}

func TestProjectManagerWatchEndsOnConfirmedDeletion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const ref = "remote:worker"
		root, peer := newProjectWatchSession(t, ref)
		stream := make(chan appwire.SessionWatchUpdate, 1)
		snapshot := managerWatchSnapshot(ref, "worker", "1@worker")
		snapshot.Snapshot.Thread.Evener.AskPending = true
		stream <- snapshot
		peer.streams <- stream
		result, err := root.configureHubWatchRuntime(t.Context(), map[string]any{"operation": "create", "hub": map[string]any{"ref": ref, "events": []string{"question"}}})
		if err != nil {
			t.Fatal(err)
		}
		id := result.(tool.StateResult).State.(watch.ToolResult).WatchID
		defer root.cancelHubWatch(id)
		synctest.Wait()
		if root.peekNotifications() != 1 {
			t.Fatal("missing queued question")
		}
		peer.deleted = ref
		close(stream)
		synctest.Wait()
		if root.jobManager.hubWatchPresent(id) {
			t.Fatal("watch still registered after the owner confirmed deletion")
		}
		got, retry, _ := root.filterDeliverableJobNotifications(root.drainJobNotifications())
		if len(got) != 1 || !got[0].Watch.state.EndNotice || len(retry) != 0 {
			t.Fatalf("expected only the watch end: deliveries=%d retries=%d", len(got), len(retry))
		}
	})
}

func TestProjectManagerWatchDropsQueuedActivity(t *testing.T) {
	t.Parallel()
	const ref = "remote:worker"
	root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) { cfg.Manager, cfg.ProjectManager = true, true })
	peer := &projectWatchPeer{allowed: map[string]bool{ref: true}}
	root.SetHubClient(peer)
	jm := root.jobManager
	jm.enqueue = root.enqueueJobNotification
	result, err := jm.configureHubWatch(ref, "instance", "generation", "local:manager", []string{"communicate"}, false)
	if err != nil {
		t.Fatal(err)
	}
	fire := func(entry string) {
		t.Helper()
		if err := jm.onHubObservation(result.WatchID, appwire.SessionWatchUpdate{
			Event: "communicate", Metadata: appwire.SessionObservationMetadata{
				Ref: ref, InstanceID: "instance", GenerationID: "generation", EntryID: entry, CausalKnown: true,
			},
		}); err != nil {
			t.Fatal(err)
		}
	}
	fire("before-regroup")
	queued := root.drainJobNotifications()
	if len(queued) == 0 {
		t.Fatal("observation was not queued")
	}
	peer.setAllowed(ref, false)
	got, retry, _ := root.filterDeliverableJobNotifications(queued)
	if len(got) != 0 || len(retry) != 0 || len(root.drainJobNotifications()) != 0 {
		t.Fatal("revoked activity or a diagnostic would wake the Manager")
	}
	var dropped bool
	for _, event := range loadJobStoreEvents(t, jm) {
		if event.Kind == jobstore.EventWatchSendDropped && event.WatchSend.Key.WatchID == result.WatchID {
			dropped = true
		}
	}
	if !dropped || !jm.hubWatchPresent(result.WatchID) {
		t.Fatal("drop did not retire just the queued frame")
	}
	peer.setAllowed(ref, true)
	fire("after-regroup")
	got, _, _ = root.filterDeliverableJobNotifications(root.drainJobNotifications())
	if len(got) != 1 || got[0].Watch.state.Key.WatchID != result.WatchID {
		t.Fatal("new activity did not reach the same watch")
	}
}

// Only the consumer sees the exclusion. The hub has no change to report on
// the original stream, so only a fresh subscription can recover the question.
func TestProjectManagerWatchDeliversQuestionAfterMembershipExclusion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const ref = "remote:worker"
		root, peer := newProjectWatchSession(t, ref)
		first := make(chan appwire.SessionWatchUpdate, 1)
		first <- managerWatchSnapshot(ref, "worker", "7@worker")
		peer.streams <- first
		snapshot := managerWatchSnapshot(ref, "worker", "7@worker")
		snapshot.Snapshot.Thread.Evener.AskPending = true
		snapshot.Snapshot.Thread.Evener.ActiveTurnID = "current"
		stream := make(chan appwire.SessionWatchUpdate, 1)
		stream <- snapshot
		peer.streams <- stream
		res, err := root.configureHubWatchRuntime(t.Context(), map[string]any{"operation": "create", "hub": map[string]any{"ref": ref, "events": []string{"question"}}})
		if err != nil {
			t.Fatal(err)
		}
		id := res.(tool.StateResult).State.(watch.ToolResult).WatchID
		defer root.cancelHubWatch(id)
		synctest.Wait()

		peer.setAllowed(ref, false)
		first <- snapshot
		<-time.After(3 * time.Second)
		synctest.Wait()
		got, _, _ := root.filterDeliverableJobNotifications(root.drainJobNotifications())
		if len(got) != 0 || len(peer.watches) != 1 {
			t.Fatalf("while excluded: deliveries=%d subscriptions=%d", len(got), len(peer.watches))
		}
		peer.setAllowed(ref, true)
		<-time.After(time.Second)
		synctest.Wait()
		got, _, _ = root.filterDeliverableJobNotifications(root.drainJobNotifications())
		if len(got) != 1 || got[0].Watch.state.Key.WatchID != id || got[0].Watch.state.TriggerIdentity != "worker/7@worker/question:current:question" {
			t.Fatalf("recovered question deliveries=%d", len(got))
		}
		if err := got[0].Watch.settle(); err != nil {
			t.Fatal(err)
		}
		// A replay after delivery stays deduplicated.
		stream <- snapshot
		synctest.Wait()
		got, _, _ = root.filterDeliverableJobNotifications(root.drainJobNotifications())
		if len(got) != 0 {
			t.Fatalf("delivered question replayed %d times", len(got))
		}
	})
}

// With every: N, a queued Nth observation dropped before delivery by a
// membership exclusion or failed membership read is still owed once when the
// same generation's observation reappears. Its replay must not advance the
// throttle count as a new occurrence, and cadence for later observations stays
// unchanged. A live question uses the server-stamped pendingQuestionId, so it
// matches the snapshot that replays it after reentry, across an active-turn
// change, and without conflating a distinct same-turn question.
func TestProjectManagerWatchEveryPreservesCadenceAcrossMembershipLoss(t *testing.T) {
	for _, mode := range []string{"membership excluded", "membership read failed", "later observation interleaves", "live question and snapshot reentry"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const ref = "remote:worker"
				liveMode := mode == "live question and snapshot reentry"
				root, peer := newProjectWatchSession(t, ref)
				questions := map[string]struct {
					turn, call string
					revision   uint64
				}{
					"q1": {turn: "q1", call: "call-q1", revision: 1},
					"q2": {turn: "q2", call: "call-q2", revision: 2},
					"q3": {turn: "q3", call: "call-q3", revision: 3},
					"q4": {turn: "q2", call: "call-q4", revision: 4},
				}
				questionEvener := func(turn string) appwire.EvenerThread {
					question := questions[turn]
					return appwire.EvenerThread{
						Ref: ref, InstanceID: "worker", AskPending: true,
						PendingQuestion: &appwire.PendingQuestion{
							Question: "Question " + turn, Count: 1,
							TurnID: question.turn, CallID: question.call,
						},
						PendingAsk: &appwire.PendingAskState{Version: 1, Revision: question.revision},
					}
				}
				questionSnapshot := func(turn string) appwire.SessionWatchUpdate {
					snapshot := managerWatchSnapshot(ref, "worker", "7@worker")
					if liveMode {
						snapshot.Snapshot.Thread.Status = appwire.ThreadStatus{Type: appwire.ThreadStatusAwaiting}
						snapshot.Snapshot.Thread.Evener = questionEvener(turn)
					} else {
						snapshot.Snapshot.Thread.Evener.AskPending = true
						snapshot.Snapshot.Thread.Evener.ActiveTurnID = turn
					}
					return snapshot
				}
				liveQuestion := func(turn string) appwire.SessionWatchUpdate {
					evener := questionEvener(turn)
					askPending := true
					entryID := appwire.QuestionObservationEntryID(evener)
					notification := appwire.NotificationMessage(appwire.NotifyThreadStatusChanged, appwire.ThreadStatusChangedParams{
						ThreadID: "worker", Ref: ref, Status: appwire.ThreadStatus{Type: appwire.ThreadStatusAwaiting},
						AskPending: &askPending, EndedTurnID: questions[turn].turn, PendingQuestionID: entryID,
					}).Notification
					return appwire.SessionWatchUpdate{
						Event:        "question",
						Notification: notification,
						Metadata: appwire.SessionObservationMetadata{
							Ref: ref, InstanceID: "worker", GenerationID: "7@worker",
							EntryID: entryID, CausalKnown: true,
						},
					}
				}
				expectedIdentity := func(turn string) string {
					if liveMode {
						return "worker/7@worker/" + appwire.QuestionObservationEntryID(questionEvener(turn)) + ":question"
					}
					return "worker/7@worker/question:" + turn + ":question"
				}
				first := make(chan appwire.SessionWatchUpdate, 16)
				first <- managerWatchSnapshot(ref, "worker", "7@worker")
				peer.streams <- first
				active := first
				second := make(chan appwire.SessionWatchUpdate, 4)
				second <- questionSnapshot("q2")
				peer.streams <- second
				res, err := root.configureHubWatchRuntime(t.Context(), map[string]any{
					"operation": "create",
					"hub":       map[string]any{"ref": ref, "events": []string{"question"}},
					"every":     float64(2),
				})
				if err != nil {
					t.Fatal(err)
				}
				id := res.(tool.StateResult).State.(watch.ToolResult).WatchID
				defer root.cancelHubWatch(id)
				synctest.Wait()

				deliver := func() []deliverableJobNotification {
					t.Helper()
					got, _, _ := root.filterDeliverableJobNotifications(root.drainJobNotifications())
					for _, d := range got {
						if err := d.Watch.settle(); err != nil {
							t.Fatal(err)
						}
					}
					return got
				}
				observeSnapshot := func(turn string) {
					t.Helper()
					active <- questionSnapshot(turn)
					synctest.Wait()
				}
				observe := func(turn string) {
					t.Helper()
					if liveMode {
						active <- liveQuestion(turn)
						synctest.Wait()
						return
					}
					observeSnapshot(turn)
				}
				// q1 was the first selected observation: silent.
				observe("q1")
				if got := deliver(); len(got) != 0 {
					t.Fatalf("first observation delivered %d frames, want silent", len(got))
				}
				// q2 is the second: queued, then dropped before delivery.
				observe("q2")
				if mode == "later observation interleaves" {
					// q3 counts silently while q2 is still queued: dropping q2
					// must not disturb q3's place in the cadence.
					observe("q3")
				}
				if mode == "membership read failed" {
					peer.failNext = true
				} else {
					peer.setAllowed(ref, false)
				}
				if got := deliver(); len(got) != 0 {
					t.Fatalf("second observation delivered %d frames before recovery", len(got))
				}
				// Membership returns before the original stream notices the change.
				peer.setAllowed(ref, true)
				<-time.After(2 * time.Second)
				synctest.Wait()
				active = second
				// The same q2 observation delivers once after membership returns.
				got := deliver()
				gotIdentity := ""
				if len(got) == 1 {
					gotIdentity = got[0].Watch.state.TriggerIdentity
				}
				if len(got) != 1 || got[0].Watch.state.Key.WatchID != id || gotIdentity != expectedIdentity("q2") {
					t.Fatalf("recovered q2 deliveries=%d identity=%q want %q", len(got), gotIdentity, expectedIdentity("q2"))
				}
				// A replay of q2 after real settlement stays deduplicated, and
				// the deliberately suppressed q1 never replays from a snapshot.
				observeSnapshot("q2")
				observeSnapshot("q1")
				if liveMode {
					// The same pending ask under a later active turn is not a new
					// question, so it must not advance the throttle count.
					activeReplay := questionSnapshot("q2")
					activeReplay.Snapshot.Thread.Evener.ActiveTurnID = "later-turn"
					active <- activeReplay
					synctest.Wait()
				}
				if got := deliver(); len(got) != 0 {
					t.Fatalf("already seen replay delivered %d frames", len(got))
				}
				// Cadence continues unchanged: q3 silent, q4 delivers.
				if mode != "later observation interleaves" {
					observe("q3")
					if got := deliver(); len(got) != 0 {
						t.Fatalf("q3 delivered %d frames, want silent", len(got))
					}
				}
				observe("q4")
				got = deliver()
				gotIdentity = ""
				if len(got) == 1 {
					gotIdentity = got[0].Watch.state.TriggerIdentity
				}
				if len(got) != 1 || gotIdentity != expectedIdentity("q4") || expectedIdentity("q4") == expectedIdentity("q2") {
					t.Fatalf("q4 deliveries=%d identity=%q want %q", len(got), gotIdentity, expectedIdentity("q4"))
				}
				observeSnapshot("q4")
				if got := deliver(); len(got) != 0 {
					t.Fatalf("delivered q4 replayed %d frames", len(got))
				}
			})
		})
	}
}

// A binding outage must not end a watch whose connection comes back
// (job-control.md: a restored connection retains the watch). The watch stays
// armed through the outage here, and the completion observed on the restored
// connection still delivers.
func TestManagerWatchSurvivesBindingOutageUntilConnectionRestores(t *testing.T) {
	const ref, instance, generation = "local:worker", "worker-instance", "7@worker"
	fx := newOutageWatchFixture(t, ref, instance, generation, outageWatchOptions{
		retryDelay:   time.Millisecond,
		outageBudget: 5 * time.Second,
		capacity:     2,
	})
	root, base, jm, watchID := fx.root, fx.base, fx.jm, fx.watchID

	// Outage: the stream dies and every state read fails. The watch must keep
	// retrying through more failures than the old five-read limit, staying
	// armed for the whole outage window.
	base.mu.Lock()
	base.offline = true
	base.mu.Unlock()
	close(fx.first)
	for range 7 {
		select {
		case <-base.offlineReads:
		case <-time.After(hubWatchTestHangGuard):
			if !jm.hubWatchPresent(watchID) {
				t.Fatal("binding outage ended the watch before the connection restored; a restored connection must retain the watch")
			}
			t.Fatal("state reads stopped failing while the binding was still offline")
		}
	}
	if !jm.hubWatchPresent(watchID) {
		t.Fatal("binding outage ended the watch before the connection restored; a restored connection must retain the watch")
	}

	// Restore: the binding is reinstalled and answers again. The signal lands
	// before any state read can succeed against the restored binding, so no
	// retry can resolve against the old binding identity and end the watch as
	// an unexpected subscription end; the watch must re-anchor and still
	// complete on the terminal observation.
	second := make(chan appwire.SessionWatchUpdate, 4)
	second <- fx.snapshot
	base.streams <- second
	root.HubBindingChanged()
	base.mu.Lock()
	base.offline = false
	base.mu.Unlock()
	awaitWithin(t, hubWatchTestHangGuard, "rebind after connection restore", func() { <-base.watches })
	accepted := true
	terminal := appwire.SessionObservationMetadata{Ref: ref, InstanceID: instance, GenerationID: generation, EntryID: "terminal:A", TurnID: "A", CausalKnown: true, TerminalAccepted: &accepted, EndTurn: true, EndReason: "done"}
	second <- appwire.SessionWatchUpdate{Event: "communicate", Metadata: terminal}

	awaitWithin(t, hubWatchTestHangGuard, "watch completion after outage recovery", func() { <-base.ended })
	if got := countWatchSends(t, jm, watchID, instance+"/"+generation+"/terminal:A:communicate:completed"); got != 1 {
		t.Fatalf("completion deliveries after outage recovery=%d, want 1", got)
	}
	if got := countWatchSends(t, jm, watchID, ref+"#interruption"); got != 0 {
		t.Fatalf("interruption notices across the in-budget outage=%d, want 0", got)
	}
}

// The outage budget's other half: a binding outage that outlasts the budget
// ends the watch durably with re-registration guidance, never an inferred
// verdict. The durable end notice is the one notice the loss delivers
// (job-control.md): the interruption frame stays silent, because recovery
// never succeeded.
func TestManagerWatchOutagePastBudgetEndsDurably(t *testing.T) {
	const ref, instance, generation = "local:worker", "worker-instance", "7@worker"
	fx := newOutageWatchFixture(t, ref, instance, generation, outageWatchOptions{
		retryDelay:   time.Millisecond,
		outageBudget: 50 * time.Millisecond,
		capacity:     1,
	})
	base, jm, watchID := fx.base, fx.jm, fx.watchID

	// The binding goes offline for the rest of the test; the outage outlasts
	// the 50ms budget, so connection recovery is exhausted.
	base.mu.Lock()
	base.offline = true
	base.mu.Unlock()
	close(fx.first)
	awaitWithin(t, hubWatchTestHangGuard, "durable end after the outage outlasted the budget", func() { <-base.ended })
	if jm.hubWatchPresent(watchID) {
		t.Fatal("outage past the budget left the watch armed")
	}
	if got := countWatchSends(t, jm, watchID, ref+"#interruption"); got != 0 {
		t.Fatalf("interruption notices for the exhausted episode=%d, want 0", got)
	}
	if got := countWatchSends(t, jm, watchID, ref+"#ended"); got != 1 {
		t.Fatalf("durable end notices=%d, want 1", got)
	}
}

// failingRebindClient answers State through the base fixture but fails every
// Watch re-subscribe after the first with a retryable unavailability: the
// hub-degraded shape where the Manager binding answers while the observation
// cannot.
type failingRebindClient struct {
	*managerRecoverClient
	attempts atomic.Int32
}

func (c *failingRebindClient) Watch(ctx context.Context, request appwire.SessionWatchRequest) (<-chan appwire.SessionWatchUpdate, error) {
	if c.attempts.Add(1) > 1 {
		return nil, appwire.Unavailable("watch subscription unavailable")
	}
	return c.managerRecoverClient.Watch(ctx, request)
}

// The outage budget bounds the whole recovery episode, not only failed state
// reads: a binding that answers State while its Watch re-subscribes keep
// failing with retryable errors must still end durably with the one
// re-register notice once the failures outlast the budget (job-control.md).
func TestManagerWatchRetryableRebindFailuresExhaustTheOutageBudget(t *testing.T) {
	const ref, instance, generation = "local:worker", "worker-instance", "7@worker"
	fx := newOutageWatchFixture(t, ref, instance, generation, outageWatchOptions{
		retryDelay:   time.Millisecond,
		outageBudget: 50 * time.Millisecond,
		capacity:     1,
		client: func(base *managerRecoverClient) SessionHubClient {
			return &failingRebindClient{managerRecoverClient: base}
		},
	})
	root, base, jm, watchID := fx.root, fx.base, fx.jm, fx.watchID

	// The stream dies with the binding briefly offline so the recovery loop is
	// observably running, then the binding answers State again while every
	// rebind attempt fails with the retryable unavailability.
	base.mu.Lock()
	base.offline = true
	base.mu.Unlock()
	close(fx.first)
	select {
	case <-base.offlineReads:
	case <-time.After(hubWatchTestHangGuard):
		t.Fatal("stream end did not reach the recovery loop")
	}
	root.HubBindingChanged()
	base.mu.Lock()
	base.offline = false
	base.mu.Unlock()

	// State reads now answer, so only the failing rebind attempts accrue
	// against the budget; past it the episode must end durably, with the
	// re-register notice as its one notice.
	awaitWithin(t, hubWatchTestHangGuard, "durable end after retryable rebind failures outlasted the budget", func() { <-base.ended })
	if jm.hubWatchPresent(watchID) {
		t.Fatal("retryable rebind failures past the budget left the watch armed")
	}
	if got := countWatchSends(t, jm, watchID, ref+"#interruption"); got != 0 {
		t.Fatalf("interruption notices across the exhausted episode=%d, want 0", got)
	}
	if got := countWatchSends(t, jm, watchID, ref+"#ended"); got != 1 {
		t.Fatalf("durable end notices=%d, want 1", got)
	}
}

// The outage budget's end decision must follow a fresh read, not a sleep: a
// binding that answers again inside the budget retains the watch even when its
// answer lands in the final backoff window, after the last scheduled read and
// before the deadline.
func TestManagerWatchBindingAnsweredInsideBudgetRetainsWatch(t *testing.T) {
	const ref, instance, generation = "local:worker", "worker-instance", "7@worker"
	fx := newOutageWatchFixture(t, ref, instance, generation, outageWatchOptions{
		retryDelay:   100 * time.Millisecond,
		outageBudget: 2500 * time.Millisecond,
		capacity:     2,
	})
	root, base, jm, watchID := fx.root, fx.base, fx.jm, fx.watchID

	// Outage. With the 100ms base the failed reads land at roughly 0, 100,
	// 300, 700 and 1500ms, and the next backoff would sleep well past the
	// 2.5s deadline.
	base.mu.Lock()
	base.offline = true
	base.mu.Unlock()
	close(fx.first)
	for range 5 {
		select {
		case <-base.offlineReads:
		case <-time.After(hubWatchTestHangGuard):
			t.Fatal("state reads stopped failing while the binding was still offline")
		}
	}
	// A rebind signal arrives now, while the binding is still down, so the
	// loop consumes it here and every later wakeup is the backoff timer's.
	second := make(chan appwire.SessionWatchUpdate, 4)
	second <- fx.snapshot
	base.streams <- second
	root.HubBindingChanged()
	// The binding answers again at roughly 1.7s: inside the budget, in the
	// window after the last scheduled read (about 1.5s) that the deadline-
	// capped backoff must still re-read, with margin for a loaded runner.
	time.Sleep(200 * time.Millisecond)
	base.mu.Lock()
	base.offline = false
	base.mu.Unlock()
	awaitWithin(t, hubWatchTestHangGuard, "rebind after the binding answered inside the budget", func() { <-base.watches })
	accepted := true
	terminal := appwire.SessionObservationMetadata{Ref: ref, InstanceID: instance, GenerationID: generation, EntryID: "terminal:A", TurnID: "A", CausalKnown: true, TerminalAccepted: &accepted, EndTurn: true, EndReason: "done"}
	second <- appwire.SessionWatchUpdate{Event: "communicate", Metadata: terminal}
	awaitWithin(t, hubWatchTestHangGuard, "watch completion after in-budget recovery", func() { <-base.ended })
	if got := countWatchSends(t, jm, watchID, instance+"/"+generation+"/terminal:A:communicate:completed"); got != 1 {
		t.Fatalf("completion deliveries after in-budget recovery=%d, want 1", got)
	}
}

// flakyStateClient fails its first state read after the watch suspends, then
// answers normally. No rebind ever happens: only the watch's own retry moves it.
type flakyStateClient struct {
	*managerRecoverClient
	mu       sync.Mutex
	failures int
	failed   chan struct{}
}

func (c *flakyStateClient) State(ctx context.Context) (appwire.ManagerView, error) {
	c.mu.Lock()
	if c.failures > 0 {
		c.failures--
		c.mu.Unlock()
		select {
		case c.failed <- struct{}{}:
		default:
		}
		return appwire.ManagerView{}, appwire.Unavailable("temporarily overloaded")
	}
	c.mu.Unlock()
	return c.managerRecoverClient.State(ctx)
}

func (c *flakyStateClient) failNext(n int) {
	c.mu.Lock()
	c.failures = n
	c.mu.Unlock()
}

// TestManagerWatchResolvesTransientFailureWithoutRebind pins that one failed
// state read does not park a watch forever.
//
// The recovery loop waited only on a binding signal captured before the read.
// That signal fires on a rebind, not when a transient error clears, so a single
// two-second state timeout against an otherwise healthy connection left the
// watch suspended with nobody to notice. The loop's own "ended unexpectedly" arm
// is the right answer once the connection is proven healthy again; the defect
// was never resolving the question.
func TestManagerWatchResolvesTransientFailureWithoutRebind(t *testing.T) {
	const ref, instance, generation = "local:worker", "worker-instance", "7@worker"
	ctx := t.Context()
	root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) {
		cfg.Manager = true
		cfg.testOnly.hubWatchRetryDelay = time.Millisecond
	})
	first := make(chan appwire.SessionWatchUpdate, 1)
	first <- managerWatchSnapshot(ref, instance, generation)
	base := &managerRecoverClient{
		view:         appwire.ManagerView{Ref: "local:manager", InstanceID: "manager-instance", Manager: true},
		streams:      make(chan chan appwire.SessionWatchUpdate, 2),
		watches:      make(chan struct{}, 2),
		offlineReads: make(chan struct{}, 1),
		ended:        make(chan struct{}, 2),
	}
	base.streams <- first
	client := &flakyStateClient{managerRecoverClient: base, failed: make(chan struct{}, 1)}
	root.SetHubClient(client)
	result, err := root.configureHubWatchRuntime(ctx, map[string]any{"operation": "create", "hub": map[string]any{"ref": ref, "events": []string{"status"}}})
	if err != nil {
		t.Fatal(err)
	}
	<-base.watches

	// Drop the stream on a healthy connection, and make the first read of the
	// recovery loop fail. The connection stays up for everything after it.
	base.mu.Lock()
	base.offline = true
	base.mu.Unlock()
	close(first)
	select {
	case <-base.offlineReads:
	case <-ctx.Done():
		t.Fatal("watch did not suspend")
	}
	// Queue the injected failure before the connection heals: a retry landing
	// between the two steps must still observe a failing read, and only the
	// read after that can prove the connection healthy again.
	client.failNext(1)
	base.mu.Lock()
	base.offline = false
	base.mu.Unlock()

	awaitWithin(t, hubWatchTestHangGuard, "transient failure observed by the retry", func() { <-client.failed })
	// The retry proves the connection healthy again, so the watch must resolve
	// into a durable end notice rather than staying suspended.
	awaitWithin(t, hubWatchTestHangGuard, "durable end after the transient failure", func() { <-base.ended })
	jm := root.jobManager
	noticed := false
	for _, event := range loadJobStoreEvents(t, jm) {
		if event.WatchSend != nil && event.WatchSend.TriggerIdentity == ref+"#ended" && event.WatchSend.EndNotice {
			noticed = true
		}
	}
	if !noticed {
		t.Fatalf("watch ended without a durable re-register notice: %+v", result)
	}
}

// A completed watch has no live subscription left to replay its terminal
// observation, so an uncertain project-membership read must retain its pending
// send for retry instead of dropping it. A confirmed exclusion still drops it.
func TestProjectManagerTerminalCompletionMembershipLookup(t *testing.T) {
	t.Parallel()
	const ref, instance, generation = "remote:worker", "worker-instance", "7@worker"
	const identity = "worker-instance/7@worker/terminal:A:communicate:completed"
	for _, tc := range []struct {
		name    string
		exclude bool
		deleted bool
	}{
		{name: "failed read retains pending until recovery"},
		{name: "confirmed exclusion drops pending", exclude: true},
		{name: "confirmed deletion drops pending", deleted: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, peer := newProjectWatchSession(t, ref)
			result, err := root.jobManager.configureHubWatch(ref, instance, generation, "local:manager", []string{"communicate"}, true)
			if err != nil {
				t.Fatal(err)
			}
			accepted := true
			if err := root.jobManager.onHubObservation(result.WatchID, appwire.SessionWatchUpdate{
				Event: "communicate",
				Metadata: appwire.SessionObservationMetadata{
					Ref: ref, InstanceID: instance, GenerationID: generation,
					EntryID: "terminal:A", TurnID: "A", CausalKnown: true,
					TerminalAccepted: &accepted, EndTurn: true, EndReason: "done",
				},
			}); err != nil {
				t.Fatal(err)
			}
			if root.jobManager.hubWatchPresent(result.WatchID) {
				t.Fatal("accepted terminal observation did not end the watch")
			}
			countKind := func(kind jobstore.EventKind) int {
				t.Helper()
				count := 0
				for _, event := range loadJobStoreEvents(t, root.jobManager) {
					if event.Kind == kind && event.WatchSend != nil && event.WatchSend.Key.WatchID == result.WatchID {
						count++
					}
				}
				return count
			}
			requirePending := func(want int) {
				t.Helper()
				pending := root.jobManager.pendingWatchSendDeliveries()
				if len(pending) != want {
					t.Fatalf("pending sends = %d, want %d", len(pending), want)
				}
				if want == 1 && pending[0].state.TriggerIdentity != identity {
					t.Fatalf("pending send identity = %q, want %q", pending[0].state.TriggerIdentity, identity)
				}
			}
			requirePending(1)
			if tc.deleted {
				peer.deleted = ref
			} else if tc.exclude {
				peer.setAllowed(ref, false)
			} else {
				peer.failNext = true
			}
			got, retry, injected := root.filterDeliverableJobNotifications(root.drainJobNotifications())
			if len(got) != 0 || len(injected) != 0 {
				t.Fatalf("ineligible completion delivered got=%d injected=%d", len(got), len(injected))
			}
			if tc.exclude || tc.deleted {
				if len(retry) != 0 {
					t.Fatalf("excluded completion returned %d retries", len(retry))
				}
				requirePending(0)
				if dropped := countKind(jobstore.EventWatchSendDropped); dropped != 1 {
					t.Fatalf("excluded completion drops = %d, want 1", dropped)
				}
				peer.setAllowed(ref, true)
				peer.deleted = ""
				got, retry, injected = root.filterDeliverableJobNotifications(root.drainJobNotifications())
				if len(got) != 0 || len(retry) != 0 || len(injected) != 0 {
					t.Fatalf("dropped completion recovered: got=%d retry=%d injected=%d", len(got), len(retry), len(injected))
				}
				if delivered := countKind(jobstore.EventWatchSendDelivered); delivered != 0 {
					t.Fatalf("dropped completion delivered %d times", delivered)
				}
				if root.peekNotifications() != 0 {
					t.Fatal("confirmed exclusion queued a diagnostic notification")
				}
				return
			}
			requirePending(1)
			if dropped := countKind(jobstore.EventWatchSendDropped); dropped != 0 {
				t.Fatalf("uncertain completion drops = %d, want 0", dropped)
			}
			if root.peekNotifications() != 0 {
				t.Fatal("uncertain completion queued a diagnostic notification")
			}
			if len(retry) != 1 || retry[0].WatchSend == nil || retry[0].WatchSend.Key.WatchID != result.WatchID {
				t.Fatalf("uncertain completion retries = %#v, want its token once", retry)
			}
			// Another uncertain read keeps the same completion pending and
			// returns one retry token, not duplicate deliveries or notices.
			root.requeueJobNotifications(retry)
			peer.failNext = true
			got, retry, injected = root.filterDeliverableJobNotifications(root.drainJobNotifications())
			if len(got) != 0 || len(injected) != 0 || len(retry) != 1 {
				t.Fatalf("repeated uncertain read: got=%d retry=%d injected=%d", len(got), len(retry), len(injected))
			}
			requirePending(1)
			// Once membership is confirmed, the held token renders and settles once.
			root.requeueJobNotifications(retry)
			peer.setAllowed(ref, true)
			got, retry, injected = root.filterDeliverableJobNotifications(root.drainJobNotifications())
			if len(got) != 1 || len(retry) != 0 || len(injected) != 0 {
				t.Fatalf("recovered completion: got=%d retry=%d injected=%d", len(got), len(retry), len(injected))
			}
			if got[0].Watch.state.TriggerIdentity != identity || got[0].Notification.WatchSendFrame == "" {
				t.Fatalf("recovered completion = %+v", got[0].Watch.state)
			}
			if err := got[0].Watch.settle(); err != nil {
				t.Fatalf("settle recovered completion: %v", err)
			}
			requirePending(0)
			if delivered := countKind(jobstore.EventWatchSendDelivered); delivered != 1 {
				t.Fatalf("completion delivered records = %d, want 1", delivered)
			}
			if dropped := countKind(jobstore.EventWatchSendDropped); dropped != 0 {
				t.Fatalf("completion drops = %d, want 0", dropped)
			}
			if root.peekNotifications() != 0 {
				t.Fatal("recovered completion queued an extra notification")
			}
			if got, retry, injected = root.filterDeliverableJobNotifications(root.drainJobNotifications()); len(got)+len(retry)+len(injected) != 0 {
				t.Fatalf("settled completion replayed: got=%d retry=%d injected=%d", len(got), len(retry), len(injected))
			}
		})
	}
}

func TestHubWatchTerminalDeliverySurvivesPriorLastNoticeSettlement(t *testing.T) {
	t.Parallel()
	for _, terminal := range []string{"completion", "end"} {
		t.Run(terminal, func(t *testing.T) {
			jm := newHubWatchManager(t)
			watch, err := jm.configureHubWatch("local:worker", "worker-instance", "7@worker", "local:manager", []string{"status"}, true)
			if err != nil {
				t.Fatal(err)
			}
			if err := jm.onHubObservation(watch.WatchID, appwire.SessionWatchUpdate{Event: "status", Metadata: appwire.SessionObservationMetadata{Ref: "local:worker", InstanceID: "worker-instance", GenerationID: "7@worker", EntryID: "prior", CausalKnown: true}}); err != nil {
				t.Fatal(err)
			}
			pendingBefore := jm.pendingWatchSendDeliveries()
			if len(pendingBefore) == 0 {
				t.Fatal("prior watch config disappeared before terminal transition")
			}
			if len(pendingBefore) != 1 {
				t.Fatalf("prior pending notice count = %d, want 1", len(pendingBefore))
			}
			cfg := pendingBefore[0].cfg
			prior := pendingBefore[0].state

			detached := make(chan struct{})
			release := make(chan struct{})
			var releaseOnce sync.Once
			releaseBoundary := func() { releaseOnce.Do(func() { close(release) }) }
			defer releaseBoundary()
			jm.testOnlyAfterHubWatchDetach = func() {
				close(detached)
				<-release
			}
			tokens := make(chan delivery.JobNotification, 1)
			jm.enqueue = func(n delivery.JobNotification) { tokens <- n }
			finished := make(chan error, 1)
			if terminal == "completion" {
				accepted := true
				go func() {
					finished <- jm.onHubObservation(watch.WatchID, appwire.SessionWatchUpdate{Event: "status", Metadata: appwire.SessionObservationMetadata{Ref: "local:worker", InstanceID: "worker-instance", GenerationID: "7@worker", EntryID: "accepted-terminal", CausalKnown: true, EndTurn: true, EndReason: "done", TerminalAccepted: &accepted}})
				}()
			} else {
				go func() { finished <- jm.endHubWatch(watch.WatchID, "target replaced; re-register", nil) }()
			}
			awaitWithin(t, 10*time.Second, "endHubWatch detachment boundary", func() { <-detached })
			finalPending := 0
			for _, event := range loadJobStoreEvents(t, jm) {
				if event.Kind == jobstore.EventWatchSendPending && event.WatchSend != nil && event.WatchSend.Key.WatchID == watch.WatchID && event.WatchSend.DeliveryID != prior.DeliveryID {
					finalPending++
				}
			}
			if finalPending != 1 {
				t.Fatalf("durable terminal pending sends at detachment=%d, want 1", finalPending)
			}
			var finalState *jobstore.WatchSendState
			for _, event := range loadJobStoreEvents(t, jm) {
				if event.Kind == jobstore.EventWatchSendPending && event.WatchSend != nil && event.WatchSend.Key.WatchID == watch.WatchID && event.WatchSend.DeliveryID != prior.DeliveryID {
					state := *event.WatchSend
					finalState = &state
				}
			}
			if terminal == "end" {
				if finalState == nil || !finalState.EndNotice || finalState.TriggerIdentity != "local:worker#ended" {
					t.Fatalf("terminal end state = %#v", finalState)
				}
			} else if finalState == nil || finalState.EndNotice || finalState.TriggerIdentity != "worker-instance/7@worker/accepted-terminal:status:completed" {
				t.Fatalf("terminal completion state = %#v", finalState)
			}
			frameFields := map[string]string{}
			for line := range strings.SplitSeq(finalState.Frame, "\n") {
				if key, value, ok := strings.Cut(line, ": "); ok {
					frameFields[key] = value
				}
			}
			if frameFields["watch_id"] != watch.WatchID || frameFields["delivery_id"] != finalState.DeliveryID || frameFields["job_id"] != finalState.TriggerIdentity || frameFields["trigger"] != finalState.TriggerReason {
				t.Fatalf("terminal frame identity fields = %#v, state = %#v", frameFields, finalState)
			}
			if err := jm.closeStoreOnly(); err != nil {
				t.Fatal(err)
			}
			restored, err := newJobManagerWithStoreOpen(filepath.Dir(filepath.Dir(jm.dir)), jm.sessionID, func(delivery.JobNotification) {}, jobstore.OpenNoSync, jobstore.CreateOutputNoSync)
			if err != nil {
				t.Fatalf("reopen job manager at detachment boundary: %v", err)
			}
			jm.store = restored.store
			jm.appendEvent = restored.store.Append
			jm.appendEvents = restored.store.AppendBatch
			watches, err := restored.store.LoadWatches()
			if err != nil {
				t.Fatal(err)
			}
			if watches[watch.WatchID] == nil || watches[watch.WatchID].Active {
				t.Fatalf("reopened WatchCleared fold = %#v, want inactive record", watches[watch.WatchID])
			}
			for _, priorDelivery := range restored.pendingWatchSendDeliveries() {
				if priorDelivery.state.DeliveryID == prior.DeliveryID {
					if err := restored.settleWatchSendDelivered(priorDelivery.cfg, priorDelivery.state); err != nil {
						t.Fatalf("settle prior notice after reopen: %v", err)
					}
				}
			}
			pending := restored.pendingWatchSendDeliveries()
			if len(pending) != 1 || pending[0].state.Key.WatchID != watch.WatchID || pending[0].state.DeliveryID != finalState.DeliveryID {
				t.Fatalf("reopened terminal pending sends = %#v, want one final send", pending)
			}
			restoredToken := delivery.WatchSendToken{Key: finalState.Key, UpdateSeq: finalState.UpdateSeq, DeliveryID: finalState.DeliveryID}
			send, ok := restored.resolveWatchSendToken(&restoredToken)
			if !ok {
				t.Fatal("reopened terminal token did not resolve")
			}
			n := delivery.JobNotification{WatchSend: &restoredToken}
			if render, err := send.prepare(&n); err != nil || !render || n.WatchSendFrame != finalState.Frame {
				t.Fatalf("restored terminal frame = %q, want %q (render=%t err=%v)", n.WatchSendFrame, finalState.Frame, render, err)
			}
			if err := send.settle(); err != nil {
				t.Fatalf("drain restored terminal send: %v", err)
			}
			if pending := restored.pendingWatchSendDeliveries(); len(pending) != 0 {
				t.Fatalf("pending sends after restored delivery = %d, want 0", len(pending))
			}
			if _, ok := restored.resolveWatchSendToken(&restoredToken); ok {
				t.Fatal("restored terminal token resolved again after delivery")
			}
			delivered := 0
			for _, event := range loadJobStoreEvents(t, restored) {
				if event.Kind == jobstore.EventWatchSendDelivered && event.WatchSend != nil && event.WatchSend.DeliveryID == finalState.DeliveryID {
					delivered++
				}
			}
			if delivered != 1 {
				t.Fatalf("restored terminal delivery records = %d, want 1", delivered)
			}
			if err := jm.settleWatchSendDelivered(cfg, prior); err != nil {
				releaseBoundary()
				t.Fatal(err)
			}
			releaseBoundary()
			awaitWithin(t, 10*time.Second, "endHubWatch final send recording", func() {
				if err := <-finished; err != nil {
					t.Errorf("endHubWatch: %v", err)
				}
			})
			jm.testOnlyAfterHubWatchDetach = nil

			var token delivery.JobNotification
			awaitWithin(t, 10*time.Second, "final caller wake token", func() { token = <-tokens })
			if token.WatchSend == nil {
				t.Fatalf("queued caller token has no watch send: %#v", token)
			}
			finals := 0
			for _, event := range loadJobStoreEvents(t, jm) {
				state := event.WatchSend
				if event.Kind != jobstore.EventWatchSendPending || state == nil {
					continue
				}
				if state.DeliveryID != token.WatchSend.DeliveryID || state.Key != token.WatchSend.Key || state.UpdateSeq != token.WatchSend.UpdateSeq || state.DeliveryID == prior.DeliveryID {
					continue
				}
				if state.EndNotice != (terminal == "end") {
					continue
				}
				if terminal == "completion" && state.TriggerIdentity != "worker-instance/7@worker/accepted-terminal:status:completed" {
					continue
				}
				finals++
			}
			if finals != 1 {
				t.Fatalf("durable %s notices=%d, want 1", terminal, finals)
			}
		})
	}
}

// A consumer that observes a completed watch ended must find its completion
// wake already queued. That ended row is the gate a directly driven Manager
// waits on before running the one notification turn that drains the completion
// receipt; publishing ended first let that turn drain only the preceding
// communicate token, so the receipt waited for a later turn only a serving loop
// would run.
func TestHubWatchCompletionWakeQueuedBeforeEndedPublished(t *testing.T) {
	t.Parallel()
	root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) { cfg.Manager = true })
	jm := root.jobManager
	tokens := make(chan delivery.JobNotification, 4)
	jm.enqueue = func(n delivery.JobNotification) { tokens <- n }
	watch, err := jm.configureHubWatch("local:worker", "worker-instance", "7@worker", "local:manager", []string{"communicate"}, true)
	if err != nil {
		t.Fatal(err)
	}
	observation := func(entry string) appwire.SessionWatchUpdate {
		return appwire.SessionWatchUpdate{Event: "communicate", Metadata: appwire.SessionObservationMetadata{Ref: "local:worker", InstanceID: "worker-instance", GenerationID: "7@worker", EntryID: entry, TurnID: "turn-A", CausalKnown: true}}
	}
	if err := jm.onHubObservation(watch.WatchID, observation("prior")); err != nil {
		t.Fatal(err)
	}
	select {
	case prior := <-tokens:
		if prior.WatchSend == nil || prior.WatchSend.Key.WatchID != watch.WatchID {
			t.Fatalf("prior communicate wake = %#v", prior)
		}
	default:
		t.Fatal("prior communicate queued no wake")
	}

	atEnded := make(chan struct{})
	release := make(chan struct{})
	var atEndedOnce sync.Once
	var releaseOnce sync.Once
	releaseBoundary := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseBoundary()
	jm.testOnlyAfterHubWatchDetach = func() {
		atEndedOnce.Do(func() { close(atEnded) })
		<-release
	}
	defer func() { jm.testOnlyAfterHubWatchDetach = nil }()
	finished := make(chan error, 1)
	accepted := true
	terminal := observation("terminal")
	terminal.Metadata.EndTurn = true
	terminal.Metadata.EndReason = "done"
	terminal.Metadata.TerminalAccepted = &accepted
	go func() { finished <- jm.onHubObservation(watch.WatchID, terminal) }()
	awaitWithin(t, 10*time.Second, "completion ending its watch", func() { <-atEnded })

	page, err := root.ListActivityWatches(t.Context(), appwire.SessionActivityListParams{Ref: bucketref.RefFor("", root.ID())})
	if err != nil {
		t.Fatal(err)
	}
	ended := false
	for _, row := range page.Watches {
		if row.Watch.ID == watch.WatchID {
			ended = row.State == appwire.SessionWatchStateEnded && !row.Watch.Active && row.Watch.EndReason == "completed"
		}
	}
	if !ended {
		t.Fatalf("watch was not published ended at the detach boundary: %+v", page.Watches)
	}
	var completion delivery.JobNotification
	select {
	case completion = <-tokens:
	default:
		t.Fatal("completed watch was published ended before its completion wake was queued")
	}
	if completion.WatchSend == nil || completion.WatchSend.Key.WatchID != watch.WatchID {
		t.Fatalf("completion wake = %#v", completion)
	}
	releaseBoundary()
	awaitWithin(t, hubWatchTestHangGuard, "completion watch end", func() {
		if err := <-finished; err != nil {
			t.Errorf("onHubObservation: %v", err)
		}
	})

	send, ok := jm.resolveWatchSendToken(completion.WatchSend)
	if !ok {
		t.Fatal("queued completion token did not resolve after the watch ended")
	}
	if err := send.settle(); err != nil {
		t.Fatalf("settle completion wake: %v", err)
	}
	identity := hubObservationIdentity(terminal.Metadata) + ":communicate:completed"
	receipts := 0
	for _, event := range loadJobStoreEvents(t, jm) {
		if event.Kind == jobstore.EventWatchSendDelivered && event.WatchSend != nil && event.WatchSend.DeliveryID == completion.WatchSend.DeliveryID {
			if event.WatchSend.TriggerIdentity != identity {
				t.Fatalf("completion token identity = %q, want %q", event.WatchSend.TriggerIdentity, identity)
			}
			receipts++
		}
	}
	if receipts != 1 {
		t.Fatalf("completion receipts = %d, want 1", receipts)
	}
}

func TestHubWatchTerminalDeliverySurvivesSettlementBeforeTerminalPersistence(t *testing.T) {
	t.Parallel()
	jm := newHubWatchManager(t)
	watch, err := jm.configureHubWatch("local:worker", "worker-instance", "7@worker", "local:manager", []string{"status"}, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := jm.onHubObservation(watch.WatchID, appwire.SessionWatchUpdate{Event: "status", Metadata: appwire.SessionObservationMetadata{Ref: "local:worker", InstanceID: "worker-instance", GenerationID: "7@worker", EntryID: "prior", CausalKnown: true}}); err != nil {
		t.Fatal(err)
	}
	pending := jm.pendingWatchSendDeliveries()
	if len(pending) == 0 {
		t.Fatal("prior watch config disappeared before terminal transition")
	}
	cfg := pending[0].cfg
	prior := pending[0].state

	// The last prior notice settles inside endHubWatch's window between
	// releasing the config lock and persisting the terminal send. The
	// terminal delivery must still record and end the watch instead of
	// being refused as no longer current and leaking an active watch with
	// no subscription and no end notice.
	jm.testOnlyBeforeTerminalWatchSend = func() {
		if err := jm.settleWatchSendDelivered(cfg, prior); err != nil {
			t.Errorf("settle prior notice in the terminal window: %v", err)
		}
	}
	defer func() { jm.testOnlyBeforeTerminalWatchSend = nil }()

	if err := jm.endHubWatch(watch.WatchID, "target replaced; re-register", nil); err != nil {
		t.Fatalf("endHubWatch with in-window prior settlement: %v", err)
	}
	if managerWatchActive(jm, watch.WatchID) {
		t.Fatal("watch stayed active after its terminal delivery")
	}
	ended := 0
	for _, event := range loadJobStoreEvents(t, jm) {
		if event.Kind == jobstore.EventWatchSendPending && event.WatchSend != nil && event.WatchSend.Key.WatchID == watch.WatchID && event.WatchSend.EndNotice {
			ended++
		}
	}
	if ended != 1 {
		t.Fatalf("durable terminal end notices = %d, want 1", ended)
	}
}

func TestHubWatchTerminalDeliveryAppendBatchFailureLeavesWatchActive(t *testing.T) {
	t.Parallel()
	jm := newHubWatchManager(t)
	watch, err := jm.configureHubWatch("local:worker", "worker-instance", "7@worker", "local:manager", []string{"status"}, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := jm.onHubObservation(watch.WatchID, appwire.SessionWatchUpdate{Event: "status", Metadata: appwire.SessionObservationMetadata{Ref: "local:worker", InstanceID: "worker-instance", GenerationID: "7@worker", EntryID: "prior", CausalKnown: true}}); err != nil {
		t.Fatal(err)
	}
	appendErr := errors.New("append batch failure")
	tokens := make(chan delivery.JobNotification, 1)
	jm.enqueue = func(n delivery.JobNotification) { tokens <- n }
	jm.appendEvents = func([]jobstore.Event) error { return appendErr }
	if err := jm.endHubWatch(watch.WatchID, "target replaced", nil); !errors.Is(err, appendErr) {
		t.Fatalf("endHubWatch error = %v, want injected append failure", err)
	}
	for _, event := range loadJobStoreEvents(t, jm) {
		if event.Kind == jobstore.EventWatchCleared && event.WatchID == watch.WatchID {
			t.Fatal("WatchCleared became durable after AppendBatch failure")
		}
		if event.Kind == jobstore.EventWatchSendPending && event.WatchSend != nil && event.WatchSend.Key.WatchID == watch.WatchID && event.WatchSend.EndNotice {
			t.Fatal("terminal delivery became durable after AppendBatch failure")
		}
	}
	if !managerWatchActive(jm, watch.WatchID) {
		t.Fatal("watch config was detached after AppendBatch failure")
	}
	select {
	case token := <-tokens:
		if token.WatchSend != nil && token.WatchSend.Key.ResolvedWatchedIdentity == "local:worker#ended" {
			t.Fatalf("terminal notification queued after AppendBatch failure: %#v", token)
		}
	default:
	}
}

func TestHubWatchTerminalDeliveryRunawayDropStillDetaches(t *testing.T) {
	t.Parallel()
	jm := newHubWatchManager(t)
	watch, err := jm.configureHubWatch("local:worker", "worker-instance", "7@worker", "local:manager", []string{"status"}, true)
	if err != nil {
		t.Fatal(err)
	}
	jm.mu.Lock()
	_, cfg, ok := jm.watchConfigByIDLocked(watch.WatchID)
	if !ok {
		jm.mu.Unlock()
		t.Fatal("watch config disappeared")
	}
	terminalSend := jm.watchSendSnapshot(cfg, "worker-instance/7@worker/terminal", "completed", events.SessionEvent{SessionID: jm.sessionID})
	terminalSend.fuseDepth = runawaySelfInfluenceDepth
	jm.mu.Unlock()
	var diagnostics []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { diagnostics = append(diagnostics, n) }
	if err := jm.endHubWatch(watch.WatchID, "completed", &terminalSend); err != nil {
		t.Fatalf("endHubWatch: %v", err)
	}
	if managerWatchActive(jm, watch.WatchID) {
		t.Fatal("in-memory watch remained active after durable terminal drop")
	}
	watches, err := jm.store.LoadWatches()
	if err != nil {
		t.Fatal(err)
	}
	if watches[watch.WatchID] == nil || watches[watch.WatchID].Active {
		t.Fatalf("folded watch = %#v, want cleared", watches[watch.WatchID])
	}
	sends, err := jm.store.LoadWatchSends()
	if err != nil {
		t.Fatal(err)
	}
	if len(sends.Pending) != 0 {
		t.Fatalf("pending terminal sends after runaway drop = %d, want 0", len(sends.Pending))
	}
	foundDrop := false
	for _, event := range loadJobStoreEvents(t, jm) {
		if event.Kind == jobstore.EventWatchSendDropped && event.WatchSend != nil && event.WatchSend.Key.WatchID == watch.WatchID && event.WatchSend.DiagnosticReason == "runaway" {
			foundDrop = true
		}
	}
	foundDiagnostic := false
	for _, diagnostic := range diagnostics {
		if diagnostic.OriginWatchID == watch.WatchID && diagnostic.WatchSend == nil {
			foundDiagnostic = true
		}
	}
	if !foundDrop || !foundDiagnostic {
		t.Fatalf("runaway drop recorded=%v, watch diagnostic=%v", foundDrop, foundDiagnostic)
	}
}
