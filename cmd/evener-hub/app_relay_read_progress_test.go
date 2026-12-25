package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime/pprof"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/internal/appserver"
	"primeradiant.com/evener/rendezvous"
	daemonserver "primeradiant.com/evener/server"
)

func slowReadTestServer() (*appserver.Server, <-chan string) {
	stall := make(chan string, 1)
	server := appserver.NewServer(appserver.ServerConfig{Logf: func(format string, args ...any) {
		if line := fmt.Sprintf(format, args...); strings.Contains(line, "stall_ms=") {
			stall <- line
		}
	}})
	return server, stall
}

func slowReadTestClient(t *testing.T, server *appserver.Server) *appwire.Client {
	t.Helper()
	transport, err := server.NewInProcessTransport(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	client := appwire.NewClient(transport)
	client.Start(t.Context())
	if _, err := client.Initialize(t.Context(), appwire.InitializeParams{}); err != nil {
		t.Fatal(err)
	}
	return client
}

func TestHubSlowReadWaits(t *testing.T) {
	for _, tc := range []struct {
		wait string
		want []string
	}{
		{"subscription", []string{"targets=2", "subscribe=2", "relay_ready=14", "subscribe_max_ms=30000", "relay_ready_max_ms=30000"}},
		{"roster", []string{"targets=1", "roster=16", "roster_max_ms=30000"}},
		{"fallback", []string{"targets=1", "fallback=16", "fallback_max_ms=30000"}},
	} {
		t.Run(tc.wait, func(t *testing.T) {
			refresh, capture := hubRosterRefresh, afterSavedSubscriptionCapture
			defer func() { hubRosterRefresh, afterSavedSubscriptionCapture = refresh, capture }()
			synctest.Test(t, func(t *testing.T) {
				const id = "private-thread"
				server, stall := slowReadTestServer()
				cfg := hubcore.WebConfig{}
				sources := appsource.NewRegistry()
				var refs []string
				if tc.wait == "subscription" {
					for _, source := range []string{"private-a", "private-b"} {
						ref := source + ":" + id
						refs = append(refs, ref)
						thread := appwire.Thread{ID: id, Source: source, Evener: appwire.EvenerThread{Ref: ref}}
						sources.Add(&scriptedRelaySource{id: source, thread: thread, subscribeCalls: make(chan struct{}, 1)})
					}
				} else {
					refs = []string{"local:" + id}
					sources.Add(&pastFallbackRelaySource{readErr: appwire.SessionUnavailable(threadNotFoundMessagePrefix + id)})
					release := make(chan struct{})
					defer close(release)
					if tc.wait == "roster" {
						cfg.Roster = hubcore.NewRoster(t.TempDir(), nil)
						hubRosterRefresh = func(context.Context, *hubcore.Roster) error { <-release; return context.Canceled }
					} else {
						afterSavedSubscriptionCapture = func(appwire.ThreadReadParams) { <-release }
					}
				}
				ops := &sessionOperations{cfg: cfg, sources: sources, server: server, relays: newHubRelay(server, cfg, sources)}
				appserver.HandleThreadHistory(server.Router(), ops.Read, ops.turns)
				client := slowReadTestClient(t, server)
				defer client.Close()
				read := func(ref string) {
					_, _ = client.ThreadHistoryRead(t.Context(), appwire.ThreadReadParams{Ref: ref, Subscribe: true})
				}
				for i := range 16 {
					go read(refs[i%len(refs)])
				}
				synctest.Wait()
				go read("local:private-queued")
				checkSlowReadStall(t, stall, append(tc.want, "owners=0", "evener/thread/history/read=16")...)
			})
		})
	}
}

func TestHubSlowReadPageAndItemTargets(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server, stall := slowReadTestServer()
		release := make(chan struct{})
		defer close(release)
		sources := appsource.NewRegistry()
		sources.Add(appsource.NewLocalDaemonSource("local", func() []rendezvous.Entry {
			<-release
			return nil
		}, nil))
		registerThreadHandlers(server, hubcore.WebConfig{}, sources, nil, nil)
		client := slowReadTestClient(t, server)
		defer client.Close()
		page := appwire.ThreadTurnsListParams{Ref: "local:private-page", Before: &appwire.ThreadItemPosition{Entry: 2}}
		for range 8 {
			go client.ThreadHistoryTurnsList(t.Context(), page)
			go client.ThreadHistoryItemsFetch(t.Context(), appwire.ThreadHistoryItemsFetchParams{
				ThreadID: "private-item", Incarnation: "inc", Positions: []appwire.ThreadItemPosition{{Entry: 1}},
			})
		}
		synctest.Wait()
		go client.ThreadHistoryRead(t.Context(), appwire.ThreadReadParams{Ref: "local:private-queued"})
		checkSlowReadStall(t, stall, "targets=2", "evener/thread/history/turns/list=8", "evener/thread/history/items/fetch=8")
	})
}

func checkSlowReadStall(t *testing.T, stall <-chan string, want ...string) {
	t.Helper()
	select {
	case line := <-stall:
		fields := strings.FieldsFunc(line, func(r rune) bool { return strings.ContainsRune(" ();", r) })
		for _, field := range want {
			if !slices.Contains(fields, field) {
				t.Errorf("missing %s in %s", field, line)
			}
		}
		if strings.Contains(line, "private-") {
			t.Errorf("logged a private request address: %s", line)
		}
	case <-time.After(31 * time.Second):
		t.Fatal("no stall warning")
	}
}

func TestHubRelaySlowReadDiscoveryDoesNotImplyTransfer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server, stall := slowReadTestServer()
		relays := newHubRelay(server, hubcore.WebConfig{}, appsource.NewRegistry())
		release := make(chan struct{})
		defer close(release)
		// Each lease calls Begin, then parks without sending a daemon request.
		source := &relaySessionTestSource{lease: &scriptedRelaySessionLease{
			deliveries: make(chan appsource.RelayDelivery),
			readHook:   func() { <-release },
			readErr:    context.Canceled,
		}}
		appserver.HandleTyped(server.Router(), appwire.MethodThreadRead, func(ctx context.Context, params appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
			_, err := relays.readThread(ctx, source, params)
			return appwire.ThreadReadResponse{}, err
		})
		client := slowReadTestClient(t, server)
		defer client.Close()
		for range 17 {
			go func() {
				_, _ = client.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: "local:root", Subscribe: true})
			}()
		}
		if line := <-stall; !strings.Contains(line, "relay=16;") || !strings.Contains(line, "owners=1 ") {
			t.Fatalf("unexpected discovery phases: %s", line)
		}
	})
}

// This exercises the source's real response-cut acknowledgement barrier. A
// scripted lease returning a response independently of delivery acknowledgements
// cannot reproduce the circular wait between a read and its unbound child event.
func TestHubRelayRetiredChildDoesNotBlockRootRead(t *testing.T) {
	testHubRelayRetiredChildReadProgress(t, false, false, 1)
}

func TestHubRelayRetiredChildReadWithBackgroundConsumer(t *testing.T) {
	testHubRelayRetiredChildReadProgress(t, false, true, 1)
}

func TestHubRelayQueuedReadDoesNotHoldPreCutAcknowledgement(t *testing.T) {
	testHubRelayRetiredChildReadProgress(t, true, false, 1)
}

func TestHubRelayPendingTargetBurstMakesProgress(t *testing.T) {
	testHubRelayRetiredChildReadProgress(t, true, false, hubRelayPendingDeliveryLimit+1)
}

func TestHubRelayPendingTargetBurstAtCapacity(t *testing.T) {
	// Not parallel: installs package-wide relay seams.
	const pendingCapacity = 64
	var maxOccupancy, currentOccupancy, burstAccepted atomic.Int64
	occupancyViolation := make(chan int, 1)
	backpressure := make(chan struct{})
	backpressureReached := sync.OnceFunc(func() { close(backpressure) })
	publicationEntered := make(chan struct{})
	publicationReleased := make(chan struct{})
	releasePublication := sync.OnceFunc(func() { close(publicationReleased) })
	var publicationArmed atomic.Bool
	var readStarted bool
	readFinished := make(chan struct{})

	pendingObservation := func(n int) {
		currentOccupancy.Store(int64(n))
		for {
			seen := maxOccupancy.Load()
			if int64(n) <= seen || maxOccupancy.CompareAndSwap(seen, int64(n)) {
				break
			}
		}
		if n > pendingCapacity {
			select {
			case occupancyViolation <- n:
			default:
			}
		}
	}
	backpressureObservation := func() {
		backpressureReached()
	}
	publicationObservation := func() {
		if publicationArmed.CompareAndSwap(true, false) {
			close(publicationEntered)
			<-publicationReleased
		}
	}
	deliveryObservation := func(routingKey string) {
		if routingKey == childRef {
			burstAccepted.Add(1)
		}
	}
	restorePending := installAtomicObserver(&observeHubRelayPending, pendingObservation)
	restoreBackpressure := installAtomicObserver(&observeHubRelayPendingBackpressure, backpressureObservation)
	restorePublication := installAtomicObserver(&observeHubRelayRoutePublication, publicationObservation)
	restoreDelivery := installAtomicObserver(&observeHubRelayDeliveryRead, deliveryObservation)
	// Register the restore before the fixture so LIFO runs it after the
	// fixture's stopCanonicalRelay cleanup. Releasing the publication here also
	// unblocks every failure path, and the read wait leaves no in-flight read
	// behind before the observations are dropped.
	t.Cleanup(func() {
		releasePublication()
		if readStarted {
			<-readFinished
		}
		restorePending()
		restoreBackpressure()
		restorePublication()
		restoreDelivery()
	})

	f := newHubRelayProgressFixture(t, hubcore.RelayLifecycleHooks{})
	ctx, daemon := f.ctx, f.daemon
	root, _ := openRootWithRetiredChild(t, f, false)

	f.gateArmed.Store(true)
	readDone := make(chan readOutcome, 1)
	readStarted = true
	go func() {
		defer close(readFinished)
		response, err := root.ThreadRead(ctx, appwire.ThreadReadParams{Ref: rootRef, Subscribe: true})
		readDone <- readOutcome{response, err}
	}()
	awaitActivityRelaySignal(ctx, t, f.gateEntered, "root read did not reach the daemon subscription gate")

	// The source captures notifications received during the in-flight read and
	// publishes them at the response cut, so this burst is ordered behind the
	// held authoritative publication rather than racing it.
	burstAccepted.Store(0)
	for i := range pendingCapacity + 1 {
		daemon.RecordDescendantAppEvent(rootID, events.SessionEvent{
			Kind: events.EventNotesUpdated, SessionID: childID,
			Data: events.NotesUpdatedData{HumanNote: fmt.Sprintf("pending-capacity-%02d", i)},
		})
	}

	publicationArmed.Store(true)
	f.releaseGate()
	awaitActivityRelaySignal(ctx, t, publicationEntered, "authoritative publication did not reach the held barrier")

	select {
	case <-backpressure:
	case n := <-occupancyViolation:
		t.Fatalf("pending occupancy %d exceeded capacity %d before publication resolved routing", n, pendingCapacity)
	case <-ctx.Done():
		var stacks bytes.Buffer
		_ = pprof.Lookup("goroutine").WriteTo(&stacks, 1)
		t.Fatalf("pending buffer never reached its %d-delivery bound: max=%d\n%s", pendingCapacity, maxOccupancy.Load(), stacks.String())
	}
	if got := maxOccupancy.Load(); got != pendingCapacity {
		t.Fatalf("max pending occupancy = %d, want exactly %d", got, pendingCapacity)
	}
	if got := burstAccepted.Load(); got != pendingCapacity {
		t.Fatalf("child deliveries accepted before publication release = %d, want exactly %d", got, pendingCapacity)
	}

	releasePublication()
	select {
	case result := <-readDone:
		if result.err != nil || result.response.Thread.ID != rootID {
			t.Fatalf("root read: thread=%s err=%v", result.response.Thread.ID, result.err)
		}
	case <-ctx.Done():
		t.Fatal("root read did not complete after publication release")
	}
	if _, err := root.ThreadRead(ctx, appwire.ThreadReadParams{Ref: rootRef, Subscribe: true}); err != nil {
		t.Fatalf("subsequent root read: %v", err)
	}

	daemon.RecordAppEvent(events.SessionEvent{Kind: events.EventNotesUpdated, SessionID: rootID, Data: events.NotesUpdatedData{HumanNote: "root-sentinel"}})
	daemon.RecordAppEvent(events.SessionEvent{Kind: events.EventNotesUpdated, SessionID: rootID, Data: events.NotesUpdatedData{HumanNote: "root-fence"}})
	assertHubRelayRootNotes(ctx, t, root)

	if got := burstAccepted.Load(); got < pendingCapacity+1 {
		t.Fatalf("child deliveries accepted after publication release = %d, want at least %d", got, pendingCapacity+1)
	}
	awaitActivityRelayCondition(ctx, t, func() bool { return currentOccupancy.Load() == 0 }, "pending deliveries did not drain after publication")
	select {
	case n := <-occupancyViolation:
		t.Fatalf("pending occupancy %d exceeded capacity %d", n, pendingCapacity)
	default:
	}
}

func openRootWithRetiredChild(t *testing.T, f hubRelayProgressFixture, backgroundConsumer bool) (*appwire.Client, []*appwire.Client) {
	t.Helper()
	ctx := f.ctx
	root, child := f.open(), f.open()
	for _, target := range []struct {
		client *appwire.Client
		ref    string
	}{{root, rootRef}, {child, childRef}} {
		if _, err := target.client.ThreadRead(ctx, appwire.ThreadReadParams{Ref: target.ref, Subscribe: true}); err != nil {
			t.Fatal(err)
		}
	}
	consumers := []*appwire.Client{root}
	if backgroundConsumer {
		background := f.open()
		if _, err := background.ThreadRead(ctx, appwire.ThreadReadParams{Ref: rootRef, Subscribe: true}); err != nil {
			t.Fatal(err)
		}
		consumers = append(consumers, background)
	}
	// The child's read releases its relay command only after the response is
	// handed off; the unsubscribe must land on an idle route. A departure
	// consumed while the command is still held is spent — the closed
	// departure channel is re-read as a fresh open one, and nothing
	// re-announces a departure that already happened — so retirement would
	// wait for the idle tick, which the fixture's deadline cannot cover at
	// the production interval.
	awaitActivityRelayCondition(ctx, t, func() bool { return f.relays.relayCommandCount(childRef) == 0 }, "child read command release")
	if _, err := child.ThreadUnsubscribe(ctx, appwire.ThreadUnsubscribeParams{Ref: childRef}); err != nil {
		t.Fatal(err)
	}
	select {
	case id := <-f.idleDeleted:
		if id != rootID || f.relays.relayPublished(childRef) || !f.relays.relayPublished(rootRef) {
			t.Fatalf("unexpected retirement: canonical=%s child=%v root=%v", id, f.relays.relayPublished(childRef), f.relays.relayPublished(rootRef))
		}
	case <-ctx.Done():
		t.Fatal("child route did not retire")
	}
	if got := f.daemon.AppServer().SubscriberCount(childID); got != 1 {
		t.Fatalf("retained upstream child subscriptions = %d, want 1", got)
	}
	return root, consumers
}

func testHubRelayRetiredChildReadProgress(t *testing.T, queuedRead, backgroundConsumer bool, childEvents int) {
	t.Helper()
	f := newHubRelayProgressFixture(t, hubcore.RelayLifecycleHooks{})
	ctx, daemon, relays, open := f.ctx, f.daemon, f.relays, f.open
	gateEntered, releaseGate := f.gateEntered, f.releaseGate
	root, consumers := openRootWithRetiredChild(t, f, backgroundConsumer)

	f.gateArmed.Store(true)
	readDone := make(chan readOutcome, 1)
	go func() {
		response, err := root.ThreadRead(ctx, appwire.ThreadReadParams{Ref: rootRef, Subscribe: true})
		readDone <- readOutcome{response, err}
	}()
	awaitActivityRelaySignal(ctx, t, gateEntered, "root read did not reach the daemon subscription gate")
	queuedDone := make(chan readOutcome, 1)
	if queuedRead {
		second := open()
		go func() {
			response, err := second.ThreadRead(ctx, appwire.ThreadReadParams{Ref: rootRef, Subscribe: true})
			queuedDone <- readOutcome{response, err}
		}()
		// No admission hook exists here. Observe ownership, not elapsed time,
		// before releasing the source command ahead of this one.
		awaitActivityRelayCondition(ctx, t, func() bool {
			return relays.relayCommandCount(rootRef) == 2
		}, "second read did not acquire its hub owner")
	}
	// CommitProjection sends the real child notification before the gated read
	// can capture its response. The source publishes it at that response's cut.
	for range childEvents {
		daemon.RecordDescendantAppEvent(rootID, events.SessionEvent{
			Kind: events.EventExecutionStarted, SessionID: childID,
			Data: events.ExecutionStartedData{TurnID: "child-execution"},
		})
	}
	releaseGate()
	select {
	case result := <-readDone:
		if result.err != nil || result.response.Thread.ID != rootID {
			t.Fatalf("root read: thread=%s err=%v", result.response.Thread.ID, result.err)
		}
	case <-time.After(time.Second):
		var stacks bytes.Buffer
		_ = pprof.Lookup("goroutine").WriteTo(&stacks, 1)
		t.Fatalf("root read blocked after the response cut: pendingDelivery=%v commands=%d\n%s", f.pendingWait.Load(), relays.relayCommandCount(rootRef), stacks.String())
	}
	if queuedRead {
		select {
		case result := <-queuedDone:
			if result.err != nil || result.response.Thread.ID != rootID {
				t.Fatalf("queued root read: thread=%s err=%v", result.response.Thread.ID, result.err)
			}
		case <-ctx.Done():
			t.Fatal("queued root read did not finish")
		}
	}
	if _, err := root.ThreadRead(ctx, appwire.ThreadReadParams{Ref: rootRef, Subscribe: true}); err != nil {
		t.Fatalf("subsequent root read: %v", err)
	}

	// A following root note is the stream fence for both duplicate and
	// cross-target leakage checks. These events traverse the real projector.
	daemon.RecordAppEvent(events.SessionEvent{Kind: events.EventNotesUpdated, SessionID: rootID, Data: events.NotesUpdatedData{HumanNote: "root-sentinel"}})
	daemon.RecordAppEvent(events.SessionEvent{Kind: events.EventNotesUpdated, SessionID: rootID, Data: events.NotesUpdatedData{HumanNote: "root-fence"}})
	for _, consumer := range consumers {
		assertHubRelayRootNotes(ctx, t, consumer)
	}
}

func assertHubRelayRootNotes(ctx context.Context, t *testing.T, root *appwire.Client) {
	t.Helper()
	sentinels := 0
	for {
		select {
		case note, ok := <-root.Notifications():
			if !ok {
				t.Fatal("root notification stream closed")
			}
			if note.Method == appwire.NotifyThreadStatusChanged {
				var params appwire.ThreadStatusChangedParams
				if err := json.Unmarshal(note.Params, &params); err != nil {
					t.Fatal(err)
				}
				if params.ThreadID != rootID || params.Ref != rootRef {
					t.Fatalf("foreign status reached root: %+v", params)
				}
			}
			if note.Method != appwire.NotifyEvenerNotesUpdated {
				continue
			}
			var params appwire.NotesUpdatedParams
			if err := json.Unmarshal(note.Params, &params); err != nil {
				t.Fatal(err)
			}
			if params.ThreadID != rootID || params.Ref != rootRef {
				t.Fatalf("foreign note reached root: %+v", params)
			}
			if params.HumanNote == "root-sentinel" {
				sentinels++
			}
			if params.HumanNote == "root-fence" {
				if sentinels != 1 {
					t.Fatalf("root sentinel count = %d, want 1", sentinels)
				}
				return
			}
		case <-ctx.Done():
			t.Fatal("root live note did not arrive after the reads")
		}
	}
}

const rootID, childID = "read-progress-root", "read-progress-child"
const rootRef, childRef = "local:" + rootID, "local:" + childID

type readOutcome struct {
	response appwire.ThreadReadResponse
	err      error
}

func TestHubRelayRoutePublicationUnblocksPendingDelivery(t *testing.T) {
	oldEntered, oldRelease := make(chan struct{}), make(chan struct{})
	var oldArmed atomic.Bool
	releaseOld := sync.OnceFunc(func() { close(oldRelease) })
	f := newHubRelayProgressFixture(t, hubcore.RelayLifecycleHooks{
		AfterCanonicalPublishEntry: func(key string, _ appwire.Notification) {
			if key == childRef && oldArmed.CompareAndSwap(true, false) {
				close(oldEntered)
				<-oldRelease
			}
		},
	})
	t.Cleanup(releaseOld)
	existing := f.open()
	if _, err := existing.ThreadRead(f.ctx, appwire.ThreadReadParams{Ref: childRef, Subscribe: true}); err != nil {
		t.Fatal(err)
	}
	oldArmed.Store(true)
	f.daemon.RecordDescendantAppEvent(rootID, events.SessionEvent{Kind: events.EventNotesUpdated, SessionID: childID, Data: events.NotesUpdatedData{HumanNote: "old-owner"}})
	awaitActivityRelaySignal(f.ctx, t, oldEntered, "old publication did not enter")

	const replacementID = "read-progress-replacement"
	replacement := daemonserver.NewServer(daemonserver.ServerConfig{})
	t.Cleanup(replacement.Close)
	identity, err := daemonserver.PrepareAppIdentityForRef("local", replacementID, "local:"+replacementID, "")
	if err != nil {
		t.Fatal(err)
	}
	replacement.ReplaceAppIdentity(identity.WithBootGeneration("1"), nil)
	seedDaemonStatus(replacement, daemonserver.StatusInfo{SessionID: replacementID, State: "idle"})
	replacement.RecordDescendantAppEvent(replacementID, events.SessionEvent{Kind: events.EventSessionStart, SessionID: childID, Data: events.SessionStartData{}})
	gateArmed, gateEntered, releaseGate := installRelayProgressGate(f.ctx, replacement.AppServer())
	replacementHTTP := httptest.NewServer(http.HandlerFunc(replacement.AppServer().ServeWebSocket))
	t.Cleanup(replacementHTTP.Close)
	t.Cleanup(func() { releaseOld(); releaseGate() })
	f.remapChild(rendezvous.Entry{Protocol: appwire.ProtocolVersion, Endpoint: replacementHTTP.URL, SourceID: "local", ThreadID: replacementID, SessionID: replacementID, WorkspaceRef: "local:" + replacementID})
	canonical := appwire.Ref{SourceID: "local", ThreadID: replacementID}
	t.Cleanup(func() { f.relays.stopCanonicalRelay(canonical) })
	// Retain a real upstream subscription before the hub learns the replacement
	// route. This is the same source-owned subscription lifetime as a retired
	// downstream route, without a scripted lease or fabricated wire frame.
	lease, err := f.source.AcquireRelaySession(canonical)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(lease.Close)
	primed, err := lease.Read(f.ctx, appwire.ThreadReadParams{Ref: childRef, Subscribe: true})
	if err != nil {
		t.Fatal(err)
	}
	if !primed.Handoff.Prepare() || !primed.Handoff.Commit() {
		t.Fatal("upstream subscription handoff failed")
	}
	joining := f.open()
	gateArmed.Store(true)
	// Publication waits once for the displaced route, and the first child
	// notification parks once behind unresolved routing. Later same-target
	// notifications join that pending queue without another wait callback.
	waits := make(chan struct{}, 8)
	installObserveHubRelayWait(func() { waits <- struct{}{} })
	type outcome struct {
		response appwire.ThreadReadResponse
		err      error
	}
	joined := make(chan outcome, 1)
	go func() {
		response, err := joining.ThreadRead(f.ctx, appwire.ThreadReadParams{Ref: childRef, Subscribe: true})
		joined <- outcome{response, err}
	}()
	awaitActivityRelaySignal(f.ctx, t, gateEntered, "replacement read did not enter")
	// The second notification makes the relay go over its pending queue while
	// the route is still unresolved. Bind the route right after that pass has
	// kept the first notification and before it looks at the second: the
	// second must not overtake the first.
	bothWaiting := make(chan struct{})
	var bindDuringPass sync.Once
	t.Cleanup(installAtomicObserver(&observeHubRelayPendingKept, func() {
		bindDuringPass.Do(func() {
			f.relays.mu.Lock()
			routeBound := f.relays.canonical[canonical].routeChanged
			f.relays.mu.Unlock()
			select {
			case <-bothWaiting:
			case <-f.ctx.Done():
				return
			}
			releaseOld()
			select {
			case <-routeBound:
			case <-f.ctx.Done():
			}
		})
	}))
	for _, note := range []string{"replacement-first", "replacement-second"} {
		replacement.RecordDescendantAppEvent(replacementID, events.SessionEvent{Kind: events.EventNotesUpdated, SessionID: childID, Data: events.NotesUpdatedData{HumanNote: note}})
	}
	releaseGate()
	for i := range 2 {
		select {
		case <-waits:
		case <-time.After(time.Second):
			var stacks bytes.Buffer
			_ = pprof.Lookup("goroutine").WriteTo(&stacks, 1)
			t.Fatalf("replacement wait count = %d, want 2\n%s", i, stacks.String())
		}
	}
	close(bothWaiting)
	select {
	case result := <-joined:
		if result.err != nil || result.response.Thread.Evener.HumanNote != "replacement-second" {
			t.Fatalf("replacement snapshot: note=%q err=%v", result.response.Thread.Evener.HumanNote, result.err)
		}
	case <-time.After(time.Second):
		t.Fatal("route publication did not wake its retained deliveries")
	}
	for _, want := range []string{"old-owner", "replacement-first", "replacement-second"} {
		if got := nextRelayProgressNote(f.ctx, t, existing); got.Ref != childRef || got.HumanNote != want {
			t.Fatalf("existing consumer got %+v, want %s on %s", got, want, childRef)
		}
	}
	replacement.RecordDescendantAppEvent(replacementID, events.SessionEvent{Kind: events.EventNotesUpdated, SessionID: childID, Data: events.NotesUpdatedData{HumanNote: "replacement-live"}})
	for _, client := range []*appwire.Client{existing, joining} {
		if got := nextRelayProgressNote(f.ctx, t, client); got.Ref != childRef || got.HumanNote != "replacement-live" {
			t.Fatalf("post-handoff consumer got %+v", got)
		}
	}
}

func TestHubRelayReadCancellationAllowsNextRead(t *testing.T) {
	testHubRelayInterruptedRead(t, false)
}

func TestHubRelayReconnectAfterPendingRead(t *testing.T) {
	testHubRelayInterruptedRead(t, true)
}

func testHubRelayInterruptedRead(t *testing.T, disconnect bool) {
	t.Helper()
	f := newHubRelayProgressFixture(t, hubcore.RelayLifecycleHooks{})
	client := f.open()
	if _, err := client.ThreadRead(f.ctx, appwire.ThreadReadParams{Ref: rootRef, Subscribe: true}); err != nil {
		t.Fatal(err)
	}
	// The hub releases a read's command owner when the response enters the
	// connection's send queue, which can follow the client receiving it. Wait
	// for that release so the count below belongs to the interrupted read.
	awaitActivityRelayCondition(f.ctx, t, func() bool {
		return f.relays.relayCommandCount(rootRef) == 0
	}, "initial read did not release its owner")
	readCtx, cancelRead := context.WithCancel(f.ctx)
	t.Cleanup(cancelRead)
	f.gateArmed.Store(true)
	finished := make(chan error, 1)
	go func() {
		// Calling the actual hub read boundary lets cancellation reach the
		// server-side owner. Canceling an AppWire client call alone only removes
		// that client's response waiter, not the server's dispatched request.
		read, err := f.relays.readThread(readCtx, f.source, appwire.ThreadReadParams{Ref: rootRef, Subscribe: true})
		if read != nil {
			read.finish(false)
		}
		finished <- err
	}()
	awaitActivityRelaySignal(f.ctx, t, f.gateEntered, "read did not acquire the upstream subscription gate")
	if disconnect {
		// The note has to be in the read's pending capture before the socket
		// closes, or the relay never sees it and the stale-note assertions
		// below can pass without the condition they exist to catch. A frame
		// written to the transport proves nothing about when the session
		// consumed it, so wait for the capture append itself.
		captured := make(chan appwire.Notification, 1)
		restoreAppend := installAtomicObserver(&appsource.ObserveRelayCaptureAppend, func(note appwire.Notification) {
			select {
			case captured <- note:
			default:
			}
		})
		t.Cleanup(restoreAppend)
		f.daemon.RecordAppEvent(events.SessionEvent{Kind: events.EventNotesUpdated, SessionID: rootID, Data: events.NotesUpdatedData{HumanNote: "old-epoch"}})
		select {
		case <-captured:
		case <-f.ctx.Done():
			t.Fatal("the relay never captured the old epoch's note before the upstream closed")
		}
		f.closeUpstream()
	} else {
		cancelRead()
	}
	select {
	case err := <-finished:
		if err == nil || (!disconnect && !errors.Is(err, context.Canceled)) {
			t.Fatalf("interrupted read returned %v", err)
		}
	case <-f.ctx.Done():
		t.Fatal("interrupted read did not release its owner")
	}
	f.releaseGate()
	if got := f.relays.relayCommandCount(rootRef); got != 0 {
		t.Fatalf("interrupted read retained %d command owners", got)
	}
	// The read after the interruption must be served *and subscribed*, and the
	// subscription has to be this read's own: Subscriptions delivers a note only
	// to the connections holding a subscription for it
	// (internal/appserver/subscriptions.go), so the follow-up read runs on a
	// fresh downstream client and the notes below arrive only if that read
	// subscribed it.
	after := f.open()
	served, err := after.ThreadRead(f.ctx, appwire.ThreadReadParams{Ref: rootRef, Subscribe: true})
	if err != nil {
		t.Fatalf("read after interruption: %v", err)
	}
	// Assert the read the hub served, not the absence of an error string.
	if served.Thread.Evener.Ref != rootRef {
		t.Fatalf("read after interruption served ref %q, want %q", served.Thread.Evener.Ref, rootRef)
	}
	for _, value := range []string{"new-epoch-first", "new-epoch-second"} {
		f.daemon.RecordAppEvent(events.SessionEvent{Kind: events.EventNotesUpdated, SessionID: rootID, Data: events.NotesUpdatedData{HumanNote: value}})
	}
	for _, want := range []string{"new-epoch-first", "new-epoch-second"} {
		got := nextRelayProgressNote(f.ctx, t, after)
		if got.Ref != rootRef || got.ThreadID != rootID || got.HumanNote != want {
			t.Fatalf("notification after interruption = %+v, want %s on %s", got, want, rootRef)
		}
	}
	// Both subscribers are asserted, because a note delivered to the wrong one
	// is invisible if you only read the right one. `client`'s pre-interruption
	// rootRef subscription is still live, so a note leaked from the old epoch
	// would already sit in its queue ahead of the two below: reading them in
	// order on that connection is the ordered barrier, and a leak fails on the
	// value it receives first rather than on a wait.
	for _, want := range []string{"new-epoch-first", "new-epoch-second"} {
		got := nextRelayProgressNote(f.ctx, t, client)
		if got.Ref != rootRef || got.ThreadID != rootID || got.HumanNote != want {
			t.Fatalf("original subscriber got %+v, want %s on %s: a note reached the wrong subscriber", got, want, rootRef)
		}
	}
}

func nextRelayProgressNote(ctx context.Context, t *testing.T, client *appwire.Client) appwire.NotesUpdatedParams {
	t.Helper()
	for {
		select {
		case note, ok := <-client.Notifications():
			if !ok {
				t.Fatal("notification stream closed")
			}
			if note.Method != appwire.NotifyEvenerNotesUpdated {
				continue
			}
			var params appwire.NotesUpdatedParams
			if err := json.Unmarshal(note.Params, &params); err != nil {
				t.Fatal(err)
			}
			return params
		case <-ctx.Done():
			t.Fatal("ordered live note did not arrive")
		}
	}
}

func installRelayProgressGate(ctx context.Context, server *appserver.Server) (*atomic.Bool, <-chan struct{}, func()) {
	armed := new(atomic.Bool)
	entered, released := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(released) })
	server.SetBeforeSubscriptionGate(func() {
		if armed.CompareAndSwap(true, false) {
			close(entered)
			select {
			case <-released:
			case <-ctx.Done():
			}
		}
	})
	return armed, entered, release
}

type hubRelayProgressFixture struct {
	ctx           context.Context
	daemon        *daemonserver.Server
	source        *appsource.LocalDaemonSource
	relays        *hubRelay
	open          func() *appwire.Client
	idleDeleted   <-chan string
	gateArmed     *atomic.Bool
	gateEntered   <-chan struct{}
	releaseGate   func()
	pendingWait   *atomic.Bool
	closeUpstream func()
	remapChild    func(rendezvous.Entry)
}

func newHubRelayProgressFixture(t *testing.T, hooks hubcore.RelayLifecycleHooks) hubRelayProgressFixture {
	return newHubRelayProgressFixtureWithSessionTools(t, hooks, true)
}

func newHubRelayProgressFixtureWithSessionTools(t *testing.T, hooks hubcore.RelayLifecycleHooks, supported bool) hubRelayProgressFixture {
	t.Helper()
	// Not parallel: observes the package's relay functions and pending wait.
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)

	var relays *hubRelay
	var pendingWait atomic.Bool
	previousFunctions := observeHubRelay
	observeHubRelay = func(f *hubRelay) { relays = f }
	restoreWait := installObserveHubRelayWait(func() { pendingWait.Store(true) })
	t.Cleanup(func() {
		observeHubRelay = previousFunctions
		restoreWait()
	})

	daemon := daemonserver.NewServer(daemonserver.ServerConfig{})
	t.Cleanup(daemon.Close)
	prepared, err := daemonserver.PrepareAppIdentityForRef("local", rootID, rootRef, "")
	if err != nil {
		t.Fatal(err)
	}
	daemon.ReplaceAppIdentity(prepared.WithBootGeneration("1"), nil)
	seedDaemonStatus(daemon, daemonserver.StatusInfo{SessionID: rootID, State: "idle"})
	daemon.RecordDescendantAppEvent(rootID, events.SessionEvent{
		Kind: events.EventSessionStart, SessionID: childID, Data: events.SessionStartData{},
	})

	gateArmed, gateEntered, releaseGate := installRelayProgressGate(ctx, daemon.AppServer())
	t.Cleanup(releaseGate)
	var connectionsMu sync.Mutex
	var connections []net.Conn
	daemonHTTP := httptest.NewUnstartedServer(http.HandlerFunc(daemon.AppServer().ServeWebSocket))
	daemonHTTP.Config.ConnState = func(conn net.Conn, state http.ConnState) {
		if state == http.StateHijacked {
			connectionsMu.Lock()
			connections = append(connections, conn)
			connectionsMu.Unlock()
		}
	}
	daemonHTTP.Start()
	closeUpstream := func() {
		connectionsMu.Lock()
		old := connections
		connections = nil
		connectionsMu.Unlock()
		for _, conn := range old {
			_ = conn.Close()
		}
	}
	t.Cleanup(closeUpstream)
	t.Cleanup(daemonHTTP.Close)
	entry := rendezvous.Entry{Protocol: appwire.ProtocolVersion, Endpoint: daemonHTTP.URL, SourceID: "local", ThreadID: rootID, SessionID: rootID, WorkspaceRef: rootRef}
	var inventoryMu sync.Mutex
	inventory := []appsource.LocalDaemonEntry{
		{Entry: entry, SessionID: rootID},
		{Entry: entry, SessionID: childID, OwnerSessionID: rootID, ReadOnlyAlias: true},
	}
	source := appsource.NewLocalDaemonSourceWithEntries("local", func() []appsource.LocalDaemonEntry {
		inventoryMu.Lock()
		defer inventoryMu.Unlock()
		return slices.Clone(inventory)
	}, daemonHTTP.Client())
	if supported {
		configureObservationTargetSessionTools(daemon, source)
	}
	remapChild := func(replacement rendezvous.Entry) {
		inventoryMu.Lock()
		defer inventoryMu.Unlock()
		inventory = []appsource.LocalDaemonEntry{
			{Entry: entry, SessionID: rootID},
			{Entry: replacement, SessionID: replacement.SessionID},
			{Entry: replacement, SessionID: childID, OwnerSessionID: replacement.SessionID, ReadOnlyAlias: true},
		}
	}
	sources := appsource.NewRegistry()
	sources.Add(source)
	idleDeleted := make(chan string, 4)
	hooks.AfterIdleDelete = func(id string) { idleDeleted <- id }
	hubServer := newHubAppServer(hubcore.WebConfig{
		HubStateRoot: t.TempDir(), Past: hubcore.NewPastIndex(""),
		// A real hub has a durable identity, which is what makes it advertise
		// session tools to peers: remote completion watches are refused without it.
		HubID: "hub-test", RelayHooks: hooks,
	}, sources)
	hubHTTP := httptest.NewServer(http.HandlerFunc(hubServer.ServeWebSocket))
	t.Cleanup(hubHTTP.Close)
	t.Cleanup(func() { relays.stopCanonicalRelay(appwire.Ref{SourceID: "local", ThreadID: rootID}) })
	open := func() *appwire.Client {
		client := dialHubRPC(t, hubHTTP)
		t.Cleanup(func() { _ = client.Close() })
		if _, err := client.Initialize(ctx, appwire.InitializeParams{ProtocolVersion: appwire.ProtocolVersion}); err != nil {
			t.Fatal(err)
		}
		return client
	}

	// Release any test-owned barrier before waiting for server shutdown.
	t.Cleanup(func() { releaseGate(); cancel() })
	return hubRelayProgressFixture{
		ctx: ctx, daemon: daemon, source: source, relays: relays, open: open,
		idleDeleted: idleDeleted, gateArmed: gateArmed, gateEntered: gateEntered,
		releaseGate: releaseGate, pendingWait: &pendingWait, closeUpstream: closeUpstream, remapChild: remapChild,
	}
}
