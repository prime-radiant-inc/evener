package agent

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"primeradiant.com/evener/agent/internal/supervision/jobmgr"
	"reflect"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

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
			first, err := configureHubWatch(jm, "local:worker", "instance", "boot", "local:manager", initial, true)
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
			if err := onHubObservation(jm, first.WatchID, question); err != nil {
				t.Fatal(err)
			}
			jm.SuspendHubWatch(first.WatchID)
			before := loadWatchSendRecord(t, jm)
			if len(before.Pending) != 2 {
				t.Fatalf("pending=%d, want question and interruption", len(before.Pending))
			}
			for _, selectors := range [][]string{{"question", "approval"}, {"approval", "question", "approval"}, {"question", "question", "approval", "approval"}} {
				input := append([]string(nil), selectors...)
				next, err := configureHubWatch(jm, "local:worker", "instance", "boot", "local:manager", selectors, true)
				if err != nil {
					t.Fatal(err)
				}
				after := loadWatchSendRecord(t, jm)
				// Report all three concrete effects on RED, not only the changed ID.
				samePending := reflect.DeepEqual(before.Pending, after.Pending)
				hs, present := jm.TestSnapshot().HubStates[first.WatchID]
				intact := present && hs.TurnBound && hs.TurnID == "A" && hs.Suspended && hs.SeenCount == 1 && reflect.DeepEqual(hs.Events, []string{"approval", "question"})
				if next.WatchID != first.WatchID || next.ReplacedExisting || !samePending || !intact || subscription.Err() != nil {
					t.Fatalf("equivalent selectors replaced durable state: same_id=%v replaced=%v same_pending=%v evidence_intact=%v subscription_canceled=%v", next.WatchID == first.WatchID, next.ReplacedExisting, samePending, intact, subscription.Err() != nil)
				}
				if !reflect.DeepEqual(input, selectors) {
					t.Fatal("replacement selectors mutated")
				}
				if err := onHubObservation(jm, first.WatchID, question); err != nil {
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
			changed, err := configureHubWatch(jm, "local:worker", "instance", "boot", "local:manager", []string{"approval"}, true)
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
			completion, err := configureHubWatch(jm, "local:worker", "instance", "boot", "local:manager", []string{"approval"}, false)
			if err != nil || completion.WatchID == changed.WatchID || !completion.ReplacedExisting {
				t.Fatalf("changed completion=%+v err=%v", completion, err)
			}
		})
	}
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
	if !jm.HubWatchPresent(id) {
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
	if jm.HubWatchPresent(id) {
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
			first, err := configureHubWatch(jm, "local:worker", "instance", "boot", "local:manager", tc.before, false)
			if err != nil {
				t.Fatal(err)
			}
			second, err := configureHubWatch(jm, "local:worker", "instance", "boot", "local:manager", tc.after, tc.completion)
			if err != nil {
				t.Fatal(err)
			}
			if second.ReplacedExisting != tc.replaced || (second.WatchID != first.WatchID) != tc.replaced {
				t.Fatalf("replacement=%+v first=%+v", second, first)
			}
			snap := jm.TestSnapshot()
			hs, ok := snap.HubStates[second.WatchID]
			correct := ok && reflect.DeepEqual(hs.Events, tc.after) && hs.Completion == tc.completion && snap.WatchCount == 1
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
	const maxLiveWatches = 32
	for i := range maxLiveWatches {
		if _, err := configureHubWatch(jm, fmt.Sprintf("local:worker-%d", i), "instance", "boot", "local:manager", []string{"question"}, false); err != nil {
			t.Fatal(err)
		}
	}
	for _, completion := range []bool{false, true} {
		if _, err := configureHubWatch(jm, "local:worker-0", "instance", "boot", "local:manager", []string{"question"}, completion); err != nil {
			t.Fatalf("same-key admission at capacity: %v", err)
		}
	}
	if _, err := configureHubWatch(jm, "local:overflow", "instance", "boot", "local:manager", nil, true); err == nil {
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
			old, err := configureHubWatch(jm, "local:worker", "instance", "boot", "local:manager", []string{"question"}, false)
			if err != nil {
				t.Fatal(err)
			}
			oldCtx, oldCancel := context.WithCancel(t.Context())
			defer oldCancel()
			if !lateOldInstall && !root.installHubWatchSubscription(jm, old.WatchID, oldCancel) {
				t.Fatal("initial subscription rejected")
			}
			replacement, err := configureHubWatch(jm, "local:worker", "instance", "boot", "local:manager", nil, true)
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
		for _, hs := range jm.TestSnapshot().HubStates {
			if hs.Ref == "local:worker" {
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
	releaseJM := jm.TestHoldState()
	defer releaseJM()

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
	releaseJM()

	awaitWithin(t, 10*time.Second, "cancelled setup returning", func() {
		err := <-result
		if !errors.Is(err, context.Canceled) {
			t.Errorf("setup error = %v, want context.Canceled", err)
		}
	})
	for _, hs := range jm.TestSnapshot().HubStates {
		if hs.Ref == "local:worker" {
			t.Fatal("cancelled setup left a durable watch registration")
		}
	}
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
	var canceled bool
	jm.SetTestHooks(jobmgr.TestHooks{WrapAppendEvents: func(appendEvents func([]jobstore.Event) error) func([]jobstore.Event) error {
		return func(events []jobstore.Event) error {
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
	}})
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
	for _, hs := range jm.TestSnapshot().HubStates {
		if hs.Ref == "local:worker" {
			t.Fatal("canceled setup left an active Manager hub watch")
		}
	}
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
	root.jobManager.SetTestHooks(jobmgr.TestHooks{WrapEnqueue: func(func(delivery.JobNotification)) func(delivery.JobNotification) {
		return func(n delivery.JobNotification) { tokens <- n }
	}})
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
	for _, hs := range jm.TestSnapshot().HubStates {
		if hs.Ref == "local:worker" {
			return
		}
	}
	t.Fatal("established watch did not survive originating tool context")
}

type outageWatchFixture struct {
	root     *Session
	jm       *jobmgr.Manager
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
		cfg.testOnly.hubWatchRetryDelay = opts.retryDelay
		cfg.testOnly.hubWatchStateOutageBudget = opts.outageBudget
	})
	snapshot := managerWatchSnapshot(ref, instance, generation)
	first := make(chan appwire.SessionWatchUpdate, 1)
	first <- snapshot
	base := &managerRecoverClient{
		view:         appwire.ManagerView{Ref: "local:manager", InstanceID: "manager-instance", Manager: true},
		streams:      make(chan chan appwire.SessionWatchUpdate, opts.capacity),
		watches:      make(chan struct{}, opts.capacity),
		offlineReads: make(chan struct{}, 16),
		ended:        make(chan struct{}, 2),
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
			if !jm.HubWatchPresent(watchID) {
				t.Fatal("binding outage ended the watch before the connection restored; a restored connection must retain the watch")
			}
			t.Fatal("state reads stopped failing while the binding was still offline")
		}
	}
	if !jm.HubWatchPresent(watchID) {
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
	if jm.HubWatchPresent(watchID) {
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
	jm.SetTestHooks(jobmgr.TestHooks{WrapEnqueue: func(func(delivery.JobNotification)) func(delivery.JobNotification) {
		return func(n delivery.JobNotification) { tokens <- n }
	}})
	watch, err := configureHubWatch(jm, "local:worker", "worker-instance", "7@worker", "local:manager", []string{"communicate"}, true)
	if err != nil {
		t.Fatal(err)
	}
	observation := func(entry string) appwire.SessionWatchUpdate {
		return appwire.SessionWatchUpdate{Event: "communicate", Metadata: appwire.SessionObservationMetadata{Ref: "local:worker", InstanceID: "worker-instance", GenerationID: "7@worker", EntryID: entry, TurnID: "turn-A", CausalKnown: true}}
	}
	if err := onHubObservation(jm, watch.WatchID, observation("prior")); err != nil {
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
	jm.SetTestHooks(jobmgr.TestHooks{AfterHubWatchDetach: func() {
		atEndedOnce.Do(func() { close(atEnded) })
		<-release
	}})
	defer jm.SetTestHooks(jobmgr.TestHooks{})
	finished := make(chan error, 1)
	accepted := true
	terminal := observation("terminal")
	terminal.Metadata.EndTurn = true
	terminal.Metadata.EndReason = "done"
	terminal.Metadata.TerminalAccepted = &accepted
	go func() { finished <- onHubObservation(jm, watch.WatchID, terminal) }()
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

	send, ok := jm.ResolveWatchSendToken(completion.WatchSend)
	if !ok {
		t.Fatal("queued completion token did not resolve after the watch ended")
	}
	if err := send.Settle(); err != nil {
		t.Fatalf("settle completion wake: %v", err)
	}
	identity := jobmgr.HubObservationIdentity(terminal.Metadata) + ":communicate:completed"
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

type overflowRecoveryPeer struct {
	initial          appwire.SessionWatchUpdate
	stalled, healthy chan appwire.SessionWatchUpdate
	started          chan context.Context
}

func (*overflowRecoveryPeer) State(context.Context) (appwire.ManagerView, error) {
	return appwire.ManagerView{Ref: "local:manager", InstanceID: "manager-instance", Manager: true}, nil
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

// countWatchSends counts journaled watch-send events for watchID whose trigger
// identity equals want.
func countWatchSends(t *testing.T, jm *jobmgr.Manager, watchID, want string) int {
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

func configureHubWatch(jm *jobmgr.Manager, ref, instance, generation, caller string, selectors []string, completion bool) (watch.Result, error) {
	return jm.ConfigureHubWatchContext(context.Background(), ref, instance, generation, caller, selectors, completion, "", 0)
}

func (c *managerSetupCancelClient) State(context.Context) (appwire.ManagerView, error) {
	return c.view, nil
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
	retryDelay   time.Duration
	outageBudget time.Duration
	capacity     int
	client       func(*managerRecoverClient) SessionHubClient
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
