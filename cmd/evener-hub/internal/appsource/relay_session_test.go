package appsource

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/rendezvous"
)

type relayReadCall struct {
	request   appwire.Request
	transport *scriptedAppwireTransport
}

type relayTestDaemon struct {
	reads        chan relayReadCall
	unsubscribes chan appwire.Request
	dials        atomic.Int32
	mu           sync.Mutex
	open         int
}

func newRelayTestSource(t *testing.T, entries []rendezvous.Entry) (*LocalDaemonSource, *relayTestDaemon) {
	t.Helper()
	return newRelayTestSourceListing(t, func() []rendezvous.Entry { return entries })
}

// newRelayTestSourceListing is newRelayTestSource over a live entry list, for
// tests where a daemon leaves the roster mid-test.
func newRelayTestSourceListing(t *testing.T, list func() []rendezvous.Entry) (*LocalDaemonSource, *relayTestDaemon) {
	t.Helper()
	daemon := &relayTestDaemon{reads: make(chan relayReadCall, 16), unsubscribes: make(chan appwire.Request, 16)}
	source := NewLocalDaemonSourceWithEntries("local", func() []LocalDaemonEntry {
		entries := list()
		out := make([]LocalDaemonEntry, 0, len(entries))
		for _, entry := range entries {
			out = append(out, LocalDaemonEntry{Entry: entry})
		}
		return out
	}, nil)
	source.dial = relayTestDial(daemon)
	return source, daemon
}

// rosterListing lists entries until leaveRoster is called, then lists nothing:
// the daemon behind them has left the roster. The roster replaces its listing
// before it announces a departure (hubcore publishListingLocked, then fire),
// so a test that announces a daemon gone empties the listing first; otherwise
// recovery re-dials the still-listed entry and, when the scripted daemon
// answers, publishes the reconnect's own resync ahead of the announcement.
// Recovery reads the listing from its own goroutine, hence the atomic.
func rosterListing[T any](entries []T) (list func() []T, leaveRoster func()) {
	var gone atomic.Bool
	return func() []T {
		if gone.Load() {
			return nil
		}
		return entries
	}, func() { gone.Store(true) }
}

// relayTestDial is the scripted daemon's side of a relay dial.
func relayTestDial(daemon *relayTestDaemon) appwireDialFunc {
	return func(_ context.Context, endpoint string, _ *http.Client, _ http.Header) (appwire.Transport, error) {
		daemon.dials.Add(1)
		var transport *scriptedAppwireTransport
		transport = newScriptedAppwireTransport(func(_ context.Context, message appwire.Message) error {
			if message.Request == nil {
				return nil
			}
			switch message.Request.Method {
			case appwire.MethodInitialize:
				transport.recv <- appwire.ResponseMessage(message.Request.ID, appwire.InitializeResponse{
					ProtocolVersion: appwire.ProtocolVersion,
				})
			case appwire.MethodThreadRead:
				daemon.reads <- relayReadCall{request: *message.Request, transport: transport}
			case appwire.MethodThreadUnsubscribe:
				daemon.unsubscribes <- *message.Request
				transport.recv <- appwire.ResponseMessage(message.Request.ID, appwire.EmptyResponse{})
			default:
				return fmt.Errorf("unexpected %s request to %s", message.Request.Method, endpoint)
			}
			return nil
		})
		daemon.mu.Lock()
		daemon.open++
		daemon.mu.Unlock()
		return &countedRelayTransport{
			scriptedAppwireTransport: transport,
			onClose: func() {
				daemon.mu.Lock()
				daemon.open--
				daemon.mu.Unlock()
			},
		}, nil
	}
}

type countedRelayTransport struct {
	*scriptedAppwireTransport
	once    sync.Once
	onClose func()
}

func (t *countedRelayTransport) Close() error {
	err := t.scriptedAppwireTransport.Close()
	t.once.Do(t.onClose)
	return err
}

func relayEntry(threadID string) rendezvous.Entry {
	return rendezvous.Entry{
		Protocol:  appwire.ProtocolVersion,
		Endpoint:  "ws://" + threadID,
		SourceID:  "local",
		ThreadID:  threadID,
		SessionID: threadID,
	}
}

func readRelayAsync(ctx context.Context, lease RelaySessionLease, params appwire.ThreadReadParams) <-chan relayReadOutcome {
	result := make(chan relayReadOutcome, 1)
	go func() {
		read, err := lease.Read(ctx, params)
		result <- relayReadOutcome{result: read, err: err}
	}()
	return result
}

type relayReadOutcome struct {
	result RelayReadResult
	err    error
}

func relaySnapshot(threadID, text string) appwire.ThreadReadResponse {
	return appwire.ThreadReadResponse{Thread: appwire.Thread{
		ID:      threadID,
		Source:  "local",
		Evener:  appwire.EvenerThread{Ref: "local:" + threadID},
		Preview: text,
	}}
}

// startRecoveryForTest claims the session's recovery pass and starts it, the way
// disconnect and the failed-read paths do, so the pass a test drives is the
// session's only one. A call without the claim lets the first dial error start a
// second worker beside this one.
func startRecoveryForTest(session *relaySession) <-chan struct{} {
	session.mu.Lock()
	session.recovering = true
	session.mu.Unlock()
	done := make(chan struct{})
	go func() {
		session.recoverCanonicalFeed()
		close(done)
	}()
	return done
}

// relaySessionFor reaches the single live actor a test source owns. Frames can
// then be handed to its ordered observer directly, which is the only way to
// know a notification has actually landed in the open capture: the scripted
// transport's receive channel is buffered, so writing to it proves nothing
// about when -- or whether -- the actor consumed the frame.
func relaySessionFor(t *testing.T, source *LocalDaemonSource) *relaySession {
	t.Helper()
	source.relayMu.Lock()
	defer source.relayMu.Unlock()
	for _, session := range source.relaySessions {
		return session
	}
	t.Fatal("no relay session")
	return nil
}

// waitForRelayCommandsIdle waits for a failed read's queued subscription
// withdrawal to return the command gate. A post-capture failure removes the
// demand the read added and queues an idempotent withdrawal, so the gate is
// briefly held after Read returns.
func waitForRelayCommandsIdle(t *testing.T, session *relaySession) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		session.mu.Lock()
		owners := session.commandOwners
		available := len(session.commandGate)
		session.mu.Unlock()
		if owners == 0 && available > 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("relay command gate did not settle: commandOwners=%d available=%d", owners, available)
		}
		time.Sleep(time.Millisecond)
	}
}

// observeRelayFrame delivers a notification through the actor's ordered frame
// handler and returns only once it has been accepted, so the caller can order
// what follows against it.
func observeRelayFrame(t *testing.T, session *relaySession, notification appwire.Notification) {
	t.Helper()
	session.mu.Lock()
	epoch := session.epoch
	session.mu.Unlock()
	session.observe(epoch, appwire.Message{Notification: &notification}, nil)
}

func relayDelta(threadID, delta string) appwire.Notification {
	return *appwire.NotificationMessage(appwire.NotifyOverlayDelta, appwire.OverlayDeltaParams{
		ThreadID: threadID,
		Ref:      "local:" + threadID,
		Delta:    delta,
	}).Notification
}

type relayPublicationBarrier struct {
	session  *relaySession
	listener *relayListener
}

type relayPublisherEntryBarrier struct {
	session     *relaySession
	entered     chan struct{}
	release     chan struct{}
	enteredOnce sync.Once
	releaseOnce sync.Once
}

func newRelayPublisherEntryBarrier(t *testing.T, session *relaySession) *relayPublisherEntryBarrier {
	t.Helper()
	barrier := &relayPublisherEntryBarrier{
		session: session,
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	session.publishBoundary.Lock()
	session.publishEntryHook = func() {
		barrier.enteredOnce.Do(func() { close(barrier.entered) })
		<-barrier.release
	}
	session.publishBoundary.Unlock()
	t.Cleanup(func() {
		barrier.releasePublisher()
		barrier.disable()
	})
	return barrier
}

func (b *relayPublisherEntryBarrier) releasePublisher() {
	b.releaseOnce.Do(func() { close(b.release) })
}

func (b *relayPublisherEntryBarrier) disable() {
	b.session.publishBoundary.Lock()
	b.session.publishEntryHook = nil
	b.session.publishBoundary.Unlock()
}

func newRelayPublicationBarrier(t *testing.T, session *relaySession, leaseID uint64) *relayPublicationBarrier {
	t.Helper()
	barrier := &relayPublicationBarrier{
		session: session,
	}
	session.mu.Lock()
	session.nextListener++
	barrier.listener = &relayListener{
		id:      session.nextListener,
		leaseID: leaseID,
		ctx:     t.Context(),
		in:      make(chan RelayDelivery),
		out:     make(chan RelayDelivery, 1),
		done:    make(chan struct{}),
	}
	session.listeners[barrier.listener.id] = barrier.listener
	// A one-slot output makes the two direct input sends a deterministic
	// in->out barrier: the second send is accepted only after forward has
	// consumed the first and is blocked on the full output buffer.
	session.mu.Unlock()
	go barrier.listener.forward()
	barrier.listener.in <- RelayDelivery{}
	barrier.listener.in <- RelayDelivery{}
	t.Cleanup(func() {
		session.removeListener(barrier.listener.id)
		session.maybeIdle()
	})
	return barrier
}

func queueRelayNotificationAtEpoch(session *relaySession, epoch uint64, notification appwire.Notification) <-chan struct{} {
	done := make(chan struct{})
	session.mu.Lock()
	session.queuePublishLocked(epoch, []appwire.Notification{notification}, done)
	session.mu.Unlock()
	return done
}

// acquireRelayLease resolves the target and acquires the canonical relay
// session lease, failing the test when the session cannot start.
func acquireRelayLease(t *testing.T, source *LocalDaemonSource, params appwire.ThreadReadParams) *relaySessionLease {
	t.Helper()
	leaseValue, err := source.acquireRelaySession(params)
	if err != nil {
		t.Fatalf("AcquireRelaySession: %v", err)
	}
	lease, ok := leaseValue.(*relaySessionLease)
	if !ok {
		t.Fatalf("lease type = %T, want *relaySessionLease", leaseValue)
	}
	return lease
}

// relayReadRequest starts a lease read and hands back the daemon call it
// issued, so the test can inspect the request or interleave frames before the
// reply, together with the channel that delivers the outcome.
func relayReadRequest(ctx context.Context, lease RelaySessionLease, params appwire.ThreadReadParams, daemon *relayTestDaemon) (relayReadCall, <-chan relayReadOutcome) {
	read := readRelayAsync(ctx, lease, params)
	return <-daemon.reads, read
}

func replyRelaySnapshot(call relayReadCall, snapshot appwire.ThreadReadResponse) {
	call.transport.recv <- appwire.ResponseMessage(call.request.ID, snapshot)
}

// relayReadOutcomeFor waits for a read to finish and fails the test when the
// read returned an error.
func relayReadOutcomeFor(t *testing.T, read <-chan relayReadOutcome) relayReadOutcome {
	t.Helper()
	outcome := <-read
	if outcome.err != nil {
		t.Fatal(outcome.err)
	}
	return outcome
}

// commitRelayHandoff resolves a read handoff by committing it and fails the
// test when another outcome already won.
func commitRelayHandoff(t *testing.T, handoff RelayHandoff) {
	t.Helper()
	if !handoff.Commit() {
		t.Fatal("handoff commit lost")
	}
}

// drainRelayDeliveries listens on the lease and immediately acknowledges every
// delivery, so reconnect publications cannot stall the read path.
func drainRelayDeliveries(t *testing.T, lease RelaySessionLease) {
	t.Helper()
	deliveries, err := lease.Listen(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for delivery := range deliveries {
			if delivery.Acknowledge != nil {
				delivery.Acknowledge()
			}
		}
	}()
}

func TestRelaySessionSnapshotCutFlushesPreCutAndHoldsPostCut(t *testing.T) {
	source, daemon := newRelayTestSource(t, []rendezvous.Entry{relayEntry("thread-1")})
	params := appwire.ThreadReadParams{Ref: "local:thread-1", Subscribe: true}
	lease, err := source.acquireRelaySession(params)
	if err != nil {
		t.Fatalf("AcquireRelaySession: %v", err)
	}
	defer lease.Close()
	listenCtx, stopListening := context.WithCancel(t.Context())
	defer stopListening()
	deliveries, err := lease.Listen(listenCtx)
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}

	read := readRelayAsync(context.Background(), lease, params)
	call := <-daemon.reads
	call.transport.recv <- appwire.Message{Notification: new(relayDelta("thread-1", "before"))}
	call.transport.recv <- appwire.ResponseMessage(call.request.ID, relaySnapshot("thread-1", "snapshot includes before"))
	call.transport.recv <- appwire.Message{Notification: new(relayDelta("thread-1", "after"))}

	before := <-deliveries
	if got := decodeRelayDelta(t, before.Notification); got != "before" {
		t.Fatalf("pre-cut delivery = %q, want before", got)
	}
	select {
	case outcome := <-read:
		t.Fatalf("Read returned before existing-reader acknowledgment: %+v", outcome)
	default:
	}
	before.Acknowledge()

	outcome := <-read
	if outcome.err != nil {
		t.Fatalf("Read: %v", outcome.err)
	}
	if outcome.result.Response.Thread.Preview != "snapshot includes before" {
		t.Fatalf("snapshot = %+v", outcome.result.Response.Thread)
	}
	select {
	case delivery := <-deliveries:
		t.Fatalf("post-cut delivery escaped before handoff commit: %+v", delivery.Notification)
	default:
	}
	if !outcome.result.Handoff.Commit() {
		t.Fatal("handoff commit lost")
	}
	after := <-deliveries
	if got := decodeRelayDelta(t, after.Notification); got != "after" {
		t.Fatalf("post-cut delivery = %q, want after", got)
	}
	after.Acknowledge()
}

func TestRelaySessionSnapshotCutWaitsForQueuedPreCaptureNotification(t *testing.T) {
	source, daemon := newRelayTestSource(t, []rendezvous.Entry{relayEntry("thread-1")})
	params := appwire.ThreadReadParams{Ref: "local:thread-1", Subscribe: true}
	leaseValue, err := source.acquireRelaySession(params)
	if err != nil {
		t.Fatalf("AcquireRelaySession: %v", err)
	}
	lease := leaseValue.(*relaySessionLease)
	defer lease.Close()
	listenCtx, stopListening := context.WithCancel(t.Context())
	defer stopListening()
	deliveries, err := lease.Listen(listenCtx)
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}

	initial := readRelayAsync(t.Context(), lease, params)
	initialCall := <-daemon.reads
	initialCall.transport.recv <- appwire.ResponseMessage(
		initialCall.request.ID,
		relaySnapshot("thread-1", "initial"),
	)
	initialResult := <-initial
	if initialResult.err != nil {
		t.Fatalf("initial Read: %v", initialResult.err)
	}
	if !initialResult.result.Handoff.Commit() {
		t.Fatal("initial handoff commit lost")
	}

	lease.session.mu.Lock()
	epoch := lease.session.connection.epoch
	lease.session.mu.Unlock()
	lease.session.observe(epoch, appwire.Message{
		Notification: new(relayDelta("thread-1", "blocker")),
	}, nil)
	blocker := <-deliveries
	defer blocker.Acknowledge()
	if got := decodeRelayDelta(t, blocker.Notification); got != "blocker" {
		t.Fatalf("blocking delivery = %q, want blocker", got)
	}

	// This notification is accepted while no capture exists and queues behind
	// the unacknowledged delivery. The next snapshot already contains it.
	lease.session.observe(epoch, appwire.Message{
		Notification: new(relayDelta("thread-1", "included")),
	}, nil)
	read := readRelayAsync(t.Context(), lease, params)
	call := <-daemon.reads

	lease.session.mu.Lock()
	capture := lease.session.capture
	lease.session.mu.Unlock()
	if capture == nil {
		t.Fatal("Read did not install a capture")
	}
	response := appwire.ResponseMessage(
		call.request.ID,
		relaySnapshot("thread-1", "snapshot includes included"),
	)
	// Drive the ordered cut synchronously so the assertion below is about actor
	// queue ownership, not receive-loop scheduling.
	lease.session.observe(epoch, response, nil)
	select {
	case <-capture.flushed:
		t.Fatal("snapshot cut stopped waiting for a notification queued before capture")
	default:
	}
	call.transport.recv <- response

	blocker.Acknowledge()
	included := <-deliveries
	if got := decodeRelayDelta(t, included.Notification); got != "included" {
		t.Fatalf("queued pre-capture delivery = %q, want included", got)
	}
	select {
	case <-capture.flushed:
		t.Fatal("Read flush completed before the queued pre-capture delivery was acknowledged")
	default:
	}
	included.Acknowledge()

	result := <-read
	if result.err != nil {
		t.Fatalf("Read: %v", result.err)
	}
	if result.result.Response.Thread.Preview != "snapshot includes included" {
		t.Fatalf("snapshot = %+v", result.result.Response.Thread)
	}
	if !result.result.Handoff.Commit() {
		t.Fatal("handoff commit lost")
	}
	select {
	case delivery := <-deliveries:
		t.Fatalf("queued pre-capture notification duplicated after Read: %+v", delivery.Notification)
	default:
	}
}

func TestRelaySessionDeferredDeliveryAllowsLaterPublicationAndPreservesReadBarrier(t *testing.T) {
	source, daemon := newRelayTestSource(t, []rendezvous.Entry{relayEntry("thread-deferred")})
	params := appwire.ThreadReadParams{Ref: "local:thread-deferred", Subscribe: true}
	lease, err := source.acquireRelaySession(params)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	deliveries, err := lease.Listen(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	initial := readRelayAsync(t.Context(), lease, params)
	initialCall := <-daemon.reads
	initialCall.transport.recv <- appwire.ResponseMessage(initialCall.request.ID, relaySnapshot("thread-deferred", "initial"))
	initialResult := <-initial
	if initialResult.err != nil {
		t.Fatal(initialResult.err)
	}
	if !initialResult.result.Handoff.Commit() {
		t.Fatal("initial handoff commit lost")
	}

	session := relaySessionFor(t, source)
	observeRelayFrame(t, session, relayDelta("thread-deferred", "pending unknown"))
	pending := <-deliveries
	if pending.Proceed == nil {
		pending.Acknowledge()
		t.Fatal("RelayDelivery has no non-acknowledging continuation signal")
	}
	observeRelayFrame(t, session, relayDelta("thread-deferred", "later known"))

	read := readRelayAsync(t.Context(), lease, params)
	call := <-daemon.reads
	pending.Proceed()
	later := <-deliveries
	if got := decodeRelayDelta(t, later.Notification); got != "later known" {
		t.Fatalf("publication after deferred delivery = %q, want later known", got)
	}
	later.Acknowledge()
	call.transport.recv <- appwire.ResponseMessage(call.request.ID, relaySnapshot("thread-deferred", "replacement"))
	select {
	case result := <-read:
		t.Fatalf("Read crossed its pre-capture publication barrier before deferred acknowledgement: %+v", result)
	default:
	}
	pending.Acknowledge()
	result := <-read
	if result.err != nil {
		t.Fatal(result.err)
	}
	result.result.Handoff.Abort()
}

func TestRelaySessionReadPublishesRoutesBeforeWaitingForPreCutAcknowledgement(t *testing.T) {
	source, daemon := newRelayTestSource(t, []rendezvous.Entry{relayEntry("thread-route-publication")})
	params := appwire.ThreadReadParams{Ref: "local:thread-route-publication", Subscribe: true}
	lease, err := source.acquireRelaySession(params)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	deliveries, err := lease.Listen(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	type routePublishingLease interface {
		ReadWithRoutePublication(context.Context, appwire.ThreadReadParams, *RelayRoutePublication) (RelayReadResult, error)
	}
	publishingLease, ok := lease.(routePublishingLease)
	if !ok {
		t.Fatal("production relay lease cannot publish authoritative routes before its pre-cut acknowledgement barrier")
	}
	routesPublished := make(chan appwire.Thread, 1)
	result := make(chan relayReadOutcome, 1)
	go func() {
		read, err := publishingLease.ReadWithRoutePublication(t.Context(), params, &RelayRoutePublication{Publish: func(_ context.Context, thread appwire.Thread) error {
			routesPublished <- thread
			return nil
		}})
		result <- relayReadOutcome{result: read, err: err}
	}()
	call := <-daemon.reads
	call.transport.recv <- appwire.Message{Notification: new(relayDelta("thread-route-publication", "before"))}
	call.transport.recv <- appwire.ResponseMessage(call.request.ID, relaySnapshot("thread-route-publication", "snapshot"))
	before := <-deliveries
	select {
	case thread := <-routesPublished:
		if thread.ID != "thread-route-publication" {
			t.Fatalf("published route thread = %q", thread.ID)
		}
	case <-time.After(time.Second):
		before.Acknowledge()
		t.Fatal("authoritative route callback did not run before pre-cut acknowledgement")
	}
	select {
	case outcome := <-result:
		before.Acknowledge()
		t.Fatalf("Read returned before pre-cut acknowledgement: %+v", outcome)
	default:
	}
	before.Acknowledge()
	outcome := <-result
	if outcome.err != nil {
		t.Fatal(outcome.err)
	}
	outcome.result.Handoff.Abort()
}

func TestRelaySessionRoutePublicationPanicReleasesCapture(t *testing.T) {
	testRelaySessionRoutePanicReleasesCapture(t, false)
}

func TestRelaySessionRouteBeginPanicReleasesCapture(t *testing.T) {
	testRelaySessionRoutePanicReleasesCapture(t, true)
}

func testRelaySessionRoutePanicReleasesCapture(t *testing.T, begin bool) {
	t.Helper()
	source, daemon := newRelayTestSource(t, []rendezvous.Entry{relayEntry("thread-route-panic")})
	params := appwire.ThreadReadParams{Ref: "local:thread-route-panic", Subscribe: true}
	leaseValue, err := source.acquireRelaySession(params)
	if err != nil {
		t.Fatal(err)
	}
	lease := leaseValue.(*relaySessionLease)
	defer func() {
		lease.session.cancel()
		lease.Close()
	}()
	recovered := make(chan any, 1)
	go func() {
		defer func() { recovered <- recover() }()
		routes := &RelayRoutePublication{Publish: func(context.Context, appwire.Thread) error {
			panic("route callback panic")
		}}
		if begin {
			routes.Begin = func() { panic("route begin panic") }
		}
		_, _ = lease.ReadWithRoutePublication(t.Context(), params, routes)
	}()
	if !begin {
		call := <-daemon.reads
		call.transport.recv <- appwire.ResponseMessage(call.request.ID, relaySnapshot("thread-route-panic", "snapshot"))
	}
	if got := <-recovered; got == nil {
		t.Fatal("route publication callback did not panic as arranged")
	}
	lease.session.mu.Lock()
	owners := lease.session.commandOwners
	captureLive := lease.session.capture != nil
	lease.session.mu.Unlock()
	if owners != 0 || captureLive {
		t.Fatalf("route callback panic leaked session command/capture state: commandOwners=%d captureLive=%v", owners, captureLive)
	}
	second := readRelayAsync(t.Context(), lease, params)
	secondCall := <-daemon.reads
	secondCall.transport.recv <- appwire.ResponseMessage(secondCall.request.ID, relaySnapshot("thread-route-panic", "second"))
	secondResult := <-second
	if secondResult.err != nil {
		t.Fatalf("command gate remained stranded after callback panic: %v", secondResult.err)
	}
	secondResult.result.Handoff.Abort()
}

func TestRelaySessionRoutePublicationErrorReleasesCapture(t *testing.T) {
	source, daemon := newRelayTestSource(t, []rendezvous.Entry{relayEntry("thread-route-error")})
	params := appwire.ThreadReadParams{Ref: "local:thread-route-error", Subscribe: true}
	leaseValue, err := source.acquireRelaySession(params)
	if err != nil {
		t.Fatal(err)
	}
	lease := leaseValue.(*relaySessionLease)
	defer lease.Close()
	publicationErr := errors.New("route publication canceled")
	result := make(chan error, 1)
	go func() {
		_, err := lease.ReadWithRoutePublication(t.Context(), params, &RelayRoutePublication{Publish: func(context.Context, appwire.Thread) error {
			return publicationErr
		}})
		result <- err
	}()
	call := <-daemon.reads
	call.transport.recv <- appwire.ResponseMessage(call.request.ID, relaySnapshot("thread-route-error", "snapshot"))
	if err := <-result; !errors.Is(err, publicationErr) {
		t.Fatalf("route publication error = %v, want %v", err, publicationErr)
	}
	select {
	case <-daemon.unsubscribes:
	case <-time.After(5 * time.Second):
		t.Fatal("failed read did not queue the subscription withdrawal")
	}
	waitForRelayCommandsIdle(t, lease.session)
	lease.session.mu.Lock()
	captureLive := lease.session.capture != nil
	lease.session.mu.Unlock()
	if captureLive {
		t.Fatal("route callback error leaked the session capture")
	}
	second := readRelayAsync(t.Context(), lease, params)
	secondCall := <-daemon.reads
	secondCall.transport.recv <- appwire.ResponseMessage(secondCall.request.ID, relaySnapshot("thread-route-error", "second"))
	secondResult := <-second
	if secondResult.err != nil {
		t.Fatalf("command gate remained stranded after callback error: %v", secondResult.err)
	}
	secondResult.result.Handoff.Abort()
}

func TestRelaySessionRacingReadsDoNotOverlap(t *testing.T) {
	source, daemon := newRelayTestSource(t, []rendezvous.Entry{relayEntry("thread-1")})
	params := appwire.ThreadReadParams{Ref: "local:thread-1", Subscribe: true}
	lease, err := source.acquireRelaySession(params)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()

	first := readRelayAsync(context.Background(), lease, params)
	firstCall := <-daemon.reads
	second := readRelayAsync(context.Background(), lease, params)
	select {
	case call := <-daemon.reads:
		t.Fatalf("second read overlapped first request: %+v", call.request)
	default:
	}
	firstCall.transport.recv <- appwire.ResponseMessage(firstCall.request.ID, relaySnapshot("thread-1", "first"))
	firstResult := <-first
	if firstResult.err != nil {
		t.Fatal(firstResult.err)
	}
	select {
	case call := <-daemon.reads:
		t.Fatalf("second read started before first handoff resolved: %+v", call.request)
	default:
	}
	if !firstResult.result.Handoff.Commit() {
		t.Fatal("first commit lost")
	}

	secondCall := <-daemon.reads
	secondCall.transport.recv <- appwire.ResponseMessage(secondCall.request.ID, relaySnapshot("thread-1", "second"))
	secondResult := <-second
	if secondResult.err != nil {
		t.Fatal(secondResult.err)
	}
	if !secondResult.result.Handoff.Abort() {
		t.Fatal("second abort lost")
	}
}

func TestRelaySessionCanceledListenerCannotStrandPreCutFlush(t *testing.T) {
	source, daemon := newRelayTestSource(t, []rendezvous.Entry{relayEntry("thread-1")})
	params := appwire.ThreadReadParams{Ref: "local:thread-1", Subscribe: true}
	lease, err := source.acquireRelaySession(params)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	listenCtx, cancelListener := context.WithCancel(context.Background())
	deliveries, err := lease.Listen(listenCtx)
	if err != nil {
		t.Fatal(err)
	}

	read := readRelayAsync(context.Background(), lease, params)
	call := <-daemon.reads
	call.transport.recv <- appwire.Message{Notification: new(relayDelta("thread-1", "before"))}
	call.transport.recv <- appwire.ResponseMessage(call.request.ID, relaySnapshot("thread-1", "snapshot"))
	<-deliveries
	cancelListener()

	outcome := <-read
	if outcome.err != nil {
		t.Fatalf("Read remained stranded after listener cancellation: %v", outcome.err)
	}
	outcome.result.Handoff.Abort()
}

func TestRelaySessionCanceledListenerIsSafeAfterPublisherSnapshotsIt(t *testing.T) {
	source, _ := newRelayTestSource(t, []rendezvous.Entry{relayEntry("thread-1")})
	params := appwire.ThreadReadParams{Ref: "local:thread-1", Subscribe: true}
	leaseValue, err := source.acquireRelaySession(params)
	if err != nil {
		t.Fatal(err)
	}
	lease := leaseValue.(*relaySessionLease)
	defer lease.Close()
	listenCtx, cancel := context.WithCancel(context.Background())
	if _, err := lease.Listen(listenCtx); err != nil {
		t.Fatal(err)
	}
	lease.session.mu.Lock()
	var snapshotted *relayListener
	for _, listener := range lease.session.listeners {
		snapshotted = listener
	}
	lease.session.mu.Unlock()
	if snapshotted == nil {
		t.Fatal("listener was not registered")
	}

	cancel()
	<-snapshotted.done
	if lease.session.publishToListener(snapshotted, relayDelta("thread-1", "late")) {
		t.Fatal("delivery succeeded after the snapshotted listener was canceled")
	}
}

func TestRelaySessionCancellationBeforeCutResumesFeedAndFencesLateResponse(t *testing.T) {
	source, daemon := newRelayTestSource(t, []rendezvous.Entry{relayEntry("thread-1")})
	params := appwire.ThreadReadParams{Ref: "local:thread-1", Subscribe: true}
	lease, err := source.acquireRelaySession(params)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	listenCtx, stopListening := context.WithCancel(t.Context())
	defer stopListening()
	deliveries, err := lease.Listen(listenCtx)
	if err != nil {
		t.Fatal(err)
	}

	readCtx, cancelRead := context.WithCancel(context.Background())
	first := readRelayAsync(readCtx, lease, params)
	firstCall := <-daemon.reads
	// The frame is handed to the actor synchronously: it is in the open
	// capture's pre-cut buffer before the cancellation below, which is the
	// whole point. Queueing it on the transport instead would let the
	// cancellation win the race, and the notification would then be published
	// by the ordinary no-capture path rather than requeued by the cancellation.
	observeRelayFrame(t, relaySessionFor(t, source), relayDelta("thread-1", "before cancel"))
	cancelRead()
	firstResult := <-first
	if firstResult.err == nil {
		t.Fatal("canceled pre-cut read succeeded")
	}
	preserved := <-deliveries
	if got := decodeRelayDelta(t, preserved.Notification); got != "before cancel" {
		t.Fatalf("preserved delta = %q", got)
	}
	preserved.Acknowledge()

	second := readRelayAsync(context.Background(), lease, params)
	secondCall := <-daemon.reads
	firstCall.transport.recv <- appwire.ResponseMessage(firstCall.request.ID, relaySnapshot("thread-1", "stale response"))
	secondCall.transport.recv <- appwire.Message{Notification: new(relayDelta("thread-1", "second pre-cut"))}
	secondCall.transport.recv <- appwire.ResponseMessage(secondCall.request.ID, relaySnapshot("thread-1", "current response"))
	secondPreCut := <-deliveries
	if got := decodeRelayDelta(t, secondPreCut.Notification); got != "second pre-cut" {
		t.Fatalf("second pre-cut delta = %q", got)
	}
	secondPreCut.Acknowledge()
	secondResult := <-second
	if secondResult.err != nil {
		t.Fatalf("second Read: %v", secondResult.err)
	}
	if secondResult.result.Response.Thread.Preview != "current response" {
		t.Fatalf("second snapshot = %q, want current response", secondResult.result.Response.Thread.Preview)
	}
	secondResult.result.Handoff.Commit()
}

func TestRelaySessionAbortAfterCutReleasesPostCutFeedOnce(t *testing.T) {
	source, daemon := newRelayTestSource(t, []rendezvous.Entry{relayEntry("thread-1")})
	params := appwire.ThreadReadParams{Ref: "local:thread-1", Subscribe: true}
	lease, err := source.acquireRelaySession(params)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	ctx := t.Context()
	deliveries, err := lease.Listen(ctx)
	if err != nil {
		t.Fatal(err)
	}

	read := readRelayAsync(context.Background(), lease, params)
	call := <-daemon.reads
	call.transport.recv <- appwire.ResponseMessage(call.request.ID, relaySnapshot("thread-1", "snapshot"))
	call.transport.recv <- appwire.Message{Notification: new(relayDelta("thread-1", "after"))}
	result := <-read
	if result.err != nil {
		t.Fatal(result.err)
	}
	if !result.result.Handoff.Abort() {
		t.Fatal("abort lost")
	}
	after := <-deliveries
	if got := decodeRelayDelta(t, after.Notification); got != "after" {
		t.Fatalf("released delta = %q", got)
	}
	after.Acknowledge()
	if result.result.Handoff.Abort() || result.result.Handoff.Commit() {
		t.Fatal("repeated terminal call released the feed again")
	}
}

func TestRelaySessionDisconnectDuringReadCannotReturnSnapshot(t *testing.T) {
	source, daemon := newRelayTestSource(t, []rendezvous.Entry{relayEntry("thread-1")})
	params := appwire.ThreadReadParams{Ref: "local:thread-1", Subscribe: true}
	lease, err := source.acquireRelaySession(params)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()

	read := readRelayAsync(context.Background(), lease, params)
	call := <-daemon.reads
	if err := call.transport.Close(); err != nil {
		t.Fatal(err)
	}
	outcome := <-read
	if outcome.err == nil {
		t.Fatalf("Read returned a snapshot after its continuation disconnected: %+v", outcome.result.Response)
	}

	recovered := readRelayAsync(context.Background(), lease, params)
	recoveryCall := <-daemon.reads
	daemon.mu.Lock()
	openDuringRecovery := daemon.open
	daemon.mu.Unlock()
	if openDuringRecovery != 1 {
		t.Fatalf("open connections during recovery = %d, want one canonical stream", openDuringRecovery)
	}
	recoveryCall.transport.recv <- appwire.ResponseMessage(recoveryCall.request.ID, relaySnapshot("thread-1", "recovered"))
	recoveryResult := <-recovered
	if recoveryResult.err != nil {
		t.Fatalf("recovery Read: %v", recoveryResult.err)
	}
	if !recoveryResult.result.Handoff.Commit() {
		t.Fatal("recovery handoff did not commit")
	}
	if got := daemon.dials.Load(); got != 2 {
		t.Fatalf("dial count = %d, want one replacement canonical connection", got)
	}
}

// TestRelaySessionRecoveryKeepsConsumerSubscriptionAfterRetentionRead pins
// recovery's demand rule: the canonical feed reconnects with a subscription
// while a consumer lease is live, even when a binding-retention read (which
// never subscribes) was the last read stored. Replaying that stored request
// verbatim would leave the consumer without its feed.
func TestRelaySessionRecoveryKeepsConsumerSubscriptionAfterRetentionRead(t *testing.T) {
	source, daemon := newRelayTestSource(t, []rendezvous.Entry{relayEntry("thread-1")})
	consumerParams := appwire.ThreadReadParams{Ref: "local:thread-1", Subscribe: true}
	consumer, err := source.acquireRelaySession(consumerParams)
	if err != nil {
		t.Fatal(err)
	}
	defer consumer.Close()
	ctx := t.Context()
	deliveries, err := consumer.Listen(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// The hub's retention worker only drains and acknowledges; mirror it so
	// the reconnect's resync publication cannot stall recovery's read.
	go func() {
		for delivery := range deliveries {
			if delivery.Acknowledge != nil {
				delivery.Acknowledge()
			}
		}
	}()

	read := readRelayAsync(context.Background(), consumer, consumerParams)
	call := <-daemon.reads
	var readParams appwire.ThreadReadParams
	if err := json.Unmarshal(call.request.Params, &readParams); err != nil {
		t.Fatal(err)
	}
	if !readParams.Subscribe {
		t.Fatal("consumer read did not ask the daemon for a subscription")
	}
	call.transport.recv <- appwire.ResponseMessage(call.request.ID, relaySnapshot("thread-1", "snapshot"))
	result := <-read
	if result.err != nil {
		t.Fatal(result.err)
	}
	if !result.result.Handoff.Commit() {
		t.Fatal("consumer handoff commit lost")
	}

	// A binding-retention lease reads the same canonical ref without
	// subscribing, exactly as RunSessionTools does.
	retention, err := source.acquireRelaySession(appwire.ThreadReadParams{Ref: "local:thread-1"})
	if err != nil {
		t.Fatal(err)
	}
	defer retention.Close()
	retentionRead := readRelayAsync(context.Background(), retention, appwire.ThreadReadParams{Ref: "local:thread-1"})
	retentionCall := <-daemon.reads
	retentionCall.transport.recv <- appwire.ResponseMessage(retentionCall.request.ID, relaySnapshot("thread-1", "retention"))
	retentionResult := <-retentionRead
	if retentionResult.err != nil {
		t.Fatal(retentionResult.err)
	}
	if !retentionResult.result.Handoff.Commit() {
		t.Fatal("retention handoff commit lost")
	}

	// The daemon connection drops while the consumer's listener is live.
	if err := call.transport.Close(); err != nil {
		t.Fatal(err)
	}

	recoveryCall := <-daemon.reads
	if err := json.Unmarshal(recoveryCall.request.Params, &readParams); err != nil {
		t.Fatal(err)
	}
	if !readParams.Subscribe {
		t.Fatal("recovery reconnected without the live consumer's subscription")
	}
	recoveryCall.transport.recv <- appwire.ResponseMessage(recoveryCall.request.ID, relaySnapshot("thread-1", "recovered"))
}

func TestRelaySessionRecoveryNormalizesFetchReadForSubscriber(t *testing.T) {
	source, daemon := newRelayTestSource(t, []rendezvous.Entry{relayEntry("thread-1")})
	consumerParams := appwire.ThreadReadParams{Ref: "local:thread-1", Subscribe: true}
	consumer, err := source.acquireRelaySession(consumerParams)
	if err != nil {
		t.Fatal(err)
	}
	defer consumer.Close()
	deliveries, err := consumer.Listen(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for delivery := range deliveries {
			if delivery.Acknowledge != nil {
				delivery.Acknowledge()
			}
		}
	}()

	read := readRelayAsync(context.Background(), consumer, consumerParams)
	call := <-daemon.reads
	call.transport.recv <- appwire.ResponseMessage(call.request.ID, relaySnapshot("thread-1", "snapshot"))
	result := <-read
	if result.err != nil {
		t.Fatal(result.err)
	}
	if !result.result.Handoff.Commit() {
		t.Fatal("consumer handoff commit lost")
	}

	fetchParams := appwire.ThreadReadParams{Ref: "local:thread-1", FetchCursor: "opaque"}
	fetch, err := source.acquireRelaySession(fetchParams)
	if err != nil {
		t.Fatal(err)
	}
	defer fetch.Close()
	fetchRead := readRelayAsync(context.Background(), fetch, fetchParams)
	fetchCall := <-daemon.reads
	fetchCall.transport.recv <- appwire.ResponseMessage(fetchCall.request.ID, relaySnapshot("thread-1", "fetch"))
	fetchResult := <-fetchRead
	if fetchResult.err != nil {
		t.Fatal(fetchResult.err)
	}
	if !fetchResult.result.Handoff.Commit() {
		t.Fatal("fetch handoff commit lost")
	}

	if err := call.transport.Close(); err != nil {
		t.Fatal(err)
	}
	recoveryCall := <-daemon.reads
	var recoveryParams appwire.ThreadReadParams
	if err := json.Unmarshal(recoveryCall.request.Params, &recoveryParams); err != nil {
		t.Fatal(err)
	}
	if recoveryParams.FetchCursor != "" || !recoveryParams.Subscribe {
		t.Fatalf("fetch recovery params = %+v, want ordinary subscribed feed", recoveryParams)
	}
	if err := appwire.ValidateThreadReadParams(recoveryParams); err != nil {
		t.Fatalf("fetch recovery params rejected: %v", err)
	}
	recoveryCall.transport.recv <- appwire.ResponseMessage(recoveryCall.request.ID, relaySnapshot("thread-1", "recovered"))
}

func TestRelaySessionRecoveryPreservesLiveSubscriptionDemand(t *testing.T) {
	for _, tc := range []struct {
		name  string
		fetch bool
	}{
		{name: "retention read"},
		{name: "fetch read", fetch: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source, daemon := newRelayTestSource(t, []rendezvous.Entry{relayEntry("thread-1")})
			consumerParams := appwire.ThreadReadParams{Ref: "local:thread-1", Subscribe: true}
			consumer := acquireRelayLease(t, source, consumerParams)
			defer consumer.Close()
			drainRelayDeliveries(t, consumer)

			consumerRead := readRelayAsync(context.Background(), consumer, consumerParams)
			call := <-daemon.reads
			var readParams appwire.ThreadReadParams
			if err := json.Unmarshal(call.request.Params, &readParams); err != nil {
				t.Fatal(err)
			}
			if !readParams.Subscribe {
				t.Fatal("consumer read did not ask the daemon for a subscription")
			}
			replyRelaySnapshot(call, relaySnapshot("thread-1", "snapshot"))
			commitRelayHandoff(t, relayReadOutcomeFor(t, consumerRead).result.Handoff)

			if tc.fetch {
				fetchParams := appwire.ThreadReadParams{Ref: "local:thread-1", FetchCursor: "opaque"}
				fetch := acquireRelayLease(t, source, fetchParams)
				defer fetch.Close()
				fetchRead := readRelayAsync(context.Background(), fetch, fetchParams)
				fetchCall := <-daemon.reads
				replyRelaySnapshot(fetchCall, relaySnapshot("thread-1", "fetch"))
				commitRelayHandoff(t, relayReadOutcomeFor(t, fetchRead).result.Handoff)
			} else {
				// A binding-retention lease reads the same canonical ref without
				// subscribing, exactly as RunSessionTools does.
				retentionParams := appwire.ThreadReadParams{Ref: "local:thread-1"}
				retention := acquireRelayLease(t, source, retentionParams)
				defer retention.Close()
				retentionRead := readRelayAsync(context.Background(), retention, retentionParams)
				retentionCall := <-daemon.reads
				replyRelaySnapshot(retentionCall, relaySnapshot("thread-1", "retention"))
				commitRelayHandoff(t, relayReadOutcomeFor(t, retentionRead).result.Handoff)
			}

			// The daemon connection drops while the consumer's listener is live.
			if err := call.transport.Close(); err != nil {
				t.Fatal(err)
			}
			recoveryCall := <-daemon.reads
			var recoveryParams appwire.ThreadReadParams
			if err := json.Unmarshal(recoveryCall.request.Params, &recoveryParams); err != nil {
				t.Fatal(err)
			}
			if tc.fetch {
				if recoveryParams.FetchCursor != "" || !recoveryParams.Subscribe {
					t.Fatalf("fetch recovery params = %+v, want ordinary subscribed feed", recoveryParams)
				}
				if err := appwire.ValidateThreadReadParams(recoveryParams); err != nil {
					t.Fatalf("fetch recovery params rejected: %v", err)
				}
			} else if !recoveryParams.Subscribe {
				t.Fatal("recovery reconnected without the live consumer's subscription")
			}
			replyRelaySnapshot(recoveryCall, relaySnapshot("thread-1", "recovered"))
		})
	}
}

// TestRelaySessionRecoveryRestoresSubscriptionOverwrittenByDescendantSnapshot
// pins the multi-ref half of recovery's demand rule. A Manager snapshot read
// of a descendant overwrites the stored read params with the descendant's
// ref, so recovery must re-read every ref with live demand — the root's
// consumer subscription — instead of only the last reader's ref.
func TestRelaySessionRecoveryRestoresSubscriptionOverwrittenByDescendantSnapshot(t *testing.T) {
	root := relayEntry("thread-1")
	root.WorkspaceRef = "local:thread-1"
	daemon := &relayTestDaemon{reads: make(chan relayReadCall, 16), unsubscribes: make(chan appwire.Request, 16)}
	source := NewLocalDaemonSourceWithEntries("local", func() []LocalDaemonEntry {
		return []LocalDaemonEntry{
			{Entry: root},
			{Entry: root, SessionID: "sess_alias", OwnerSessionID: "thread-1", ReadOnlyAlias: true},
		}
	}, nil)
	source.dial = relayTestDial(daemon)
	consumerParams := appwire.ThreadReadParams{Ref: "local:thread-1", Subscribe: true}
	consumer, err := source.acquireRelaySession(consumerParams)
	if err != nil {
		t.Fatal(err)
	}
	defer consumer.Close()
	ctx := t.Context()
	deliveries, err := consumer.Listen(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// The hub's retention worker only drains and acknowledges; mirror it so
	// the reconnect's resync publication cannot stall recovery's read.
	go func() {
		for delivery := range deliveries {
			if delivery.Acknowledge != nil {
				delivery.Acknowledge()
			}
		}
	}()

	read := readRelayAsync(context.Background(), consumer, consumerParams)
	call := <-daemon.reads
	call.transport.recv <- appwire.ResponseMessage(call.request.ID, relaySnapshot("thread-1", "snapshot"))
	result := <-read
	if result.err != nil {
		t.Fatal(result.err)
	}
	if !result.result.Handoff.Commit() {
		t.Fatal("consumer handoff commit lost")
	}

	// A Manager snapshot read of the descendant shares the root's relay
	// session and overwrites the stored read params with its own ref.
	snapshot, err := source.acquireRelaySession(appwire.ThreadReadParams{Ref: "local:sess_alias"})
	if err != nil {
		t.Fatal(err)
	}
	defer snapshot.Close()
	snapshotRead := readRelayAsync(context.Background(), snapshot, appwire.ThreadReadParams{Ref: "local:sess_alias"})
	snapshotCall := <-daemon.reads
	if snapshotCall.transport != call.transport {
		t.Fatal("descendant snapshot read did not share the root's relay connection")
	}
	var snapshotParams appwire.ThreadReadParams
	if err := json.Unmarshal(snapshotCall.request.Params, &snapshotParams); err != nil {
		t.Fatal(err)
	}
	if snapshotParams.Ref != "local:sess_alias" {
		t.Fatalf("descendant snapshot read ref = %q", snapshotParams.Ref)
	}
	snapshotCall.transport.recv <- appwire.ResponseMessage(snapshotCall.request.ID, relaySnapshot("sess_alias", "descendant"))
	snapshotResult := <-snapshotRead
	if snapshotResult.err != nil {
		t.Fatal(snapshotResult.err)
	}
	if !snapshotResult.result.Handoff.Commit() {
		t.Fatal("descendant snapshot handoff commit lost")
	}

	// The shared daemon connection drops while the root consumer listens.
	if err := call.transport.Close(); err != nil {
		t.Fatal(err)
	}

	// Recovery must re-read the root's live subscription even though the
	// descendant's snapshot read was the last to store its params: the
	// warming read of the last reader's ref may come first, but the root's
	// subscribing read must follow.
	restoredRoot := false
	deadline := time.After(5 * time.Second)
	for !restoredRoot {
		select {
		case recoveryCall := <-daemon.reads:
			var recoveryParams appwire.ThreadReadParams
			if err := json.Unmarshal(recoveryCall.request.Params, &recoveryParams); err != nil {
				t.Fatal(err)
			}
			recoveryCall.transport.recv <- appwire.ResponseMessage(recoveryCall.request.ID, relaySnapshot("thread-1", "recovered"))
			if recoveryParams.Ref == "local:thread-1" && recoveryParams.Subscribe {
				restoredRoot = true
			}
		case <-deadline:
			t.Fatal("recovery never restored the root's live subscription")
		}
	}
}

// TestRelaySessionRecoverySkipsReleasedSubscriptionMidPlan pins the release
// half of recovery's demand rule. A lease can release while an earlier plan
// read is in flight: its orphaned-subscription withdrawal queues on the
// command gate, but the plan was built before the release, so a later plan
// read that replays its stale Subscribe would re-create a subscription nobody
// demands and nothing would withdraw again — the daemon would count a
// consumer that left forever. Recovery must recompute each read's demand
// against the live leases rather than trust the plan snapshot.
func TestRelaySessionRecoverySkipsReleasedSubscriptionMidPlan(t *testing.T) {
	root := relayEntry("thread-1")
	root.WorkspaceRef = "local:thread-1"
	daemon := &relayTestDaemon{reads: make(chan relayReadCall, 16), unsubscribes: make(chan appwire.Request, 16)}
	source := NewLocalDaemonSourceWithEntries("local", func() []LocalDaemonEntry {
		return []LocalDaemonEntry{
			{Entry: root},
			{Entry: root, SessionID: "sess_alias", OwnerSessionID: "thread-1", ReadOnlyAlias: true},
			{Entry: root, SessionID: "sess_warm", OwnerSessionID: "thread-1", ReadOnlyAlias: true},
		}
	}, nil)
	source.dial = relayTestDial(daemon)

	// A consumer on the root ref keeps its delivery channel drained so the
	// recovery's resync publications cannot stall the read loop.
	consumerParams := appwire.ThreadReadParams{Ref: "local:thread-1", Subscribe: true}
	consumer, err := source.acquireRelaySession(consumerParams)
	if err != nil {
		t.Fatal(err)
	}
	defer consumer.Close()
	ctx := t.Context()
	deliveries, err := consumer.Listen(ctx)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for delivery := range deliveries {
			if delivery.Acknowledge != nil {
				delivery.Acknowledge()
			}
		}
	}()
	read := readRelayAsync(context.Background(), consumer, consumerParams)
	call := <-daemon.reads
	call.transport.recv <- appwire.ResponseMessage(call.request.ID, relaySnapshot("thread-1", "snapshot"))
	result := <-read
	if result.err != nil {
		t.Fatal(result.err)
	}
	if !result.result.Handoff.Commit() {
		t.Fatal("consumer handoff commit lost")
	}

	// A second consumer subscribes an alias ref of the same session.
	aliasParams := appwire.ThreadReadParams{Ref: "local:sess_alias", Subscribe: true}
	aliasConsumer, err := source.acquireRelaySession(aliasParams)
	if err != nil {
		t.Fatal(err)
	}
	aliasRead := readRelayAsync(context.Background(), aliasConsumer, aliasParams)
	aliasCall := <-daemon.reads
	if aliasCall.transport != call.transport {
		t.Fatal("alias read did not share the root's relay connection")
	}
	aliasCall.transport.recv <- appwire.ResponseMessage(aliasCall.request.ID, relaySnapshot("sess_alias", "alias"))
	aliasResult := <-aliasRead
	if aliasResult.err != nil {
		t.Fatal(aliasResult.err)
	}
	if !aliasResult.result.Handoff.Commit() {
		t.Fatal("alias handoff commit lost")
	}

	// A non-subscribing snapshot read of a second alias leaves the stored
	// params on a ref no lease demands: recovery's plan reads that warming
	// ref first, then each ref with live demand.
	snapshot, err := source.acquireRelaySession(appwire.ThreadReadParams{Ref: "local:sess_warm"})
	if err != nil {
		t.Fatal(err)
	}
	defer snapshot.Close()
	snapshotRead := readRelayAsync(context.Background(), snapshot, appwire.ThreadReadParams{Ref: "local:sess_warm"})
	snapshotCall := <-daemon.reads
	snapshotCall.transport.recv <- appwire.ResponseMessage(snapshotCall.request.ID, relaySnapshot("sess_warm", "warm"))
	snapshotResult := <-snapshotRead
	if snapshotResult.err != nil {
		t.Fatal(snapshotResult.err)
	}
	if !snapshotResult.result.Handoff.Commit() {
		t.Fatal("snapshot handoff commit lost")
	}

	// The shared daemon connection drops; recovery builds its plan.
	if err := call.transport.Close(); err != nil {
		t.Fatal(err)
	}

	// The first recovery read holds the command gate while it waits for its
	// answer. Release the alias lease inside that window: its withdrawal
	// queues on the gate behind the read, exactly as when the last demanding
	// lease closes mid-recovery.
	first := <-daemon.reads
	if first.transport == call.transport {
		t.Fatal("recovery read reused the dropped connection")
	}
	aliasConsumer.Close()
	first.transport.recv <- appwire.ResponseMessage(first.request.ID, relaySnapshot("sess_warm", "recovered"))

	// The alias lease released before this read ran, so the plan's stale
	// Subscribe for it must not reach the daemon: the released ref is read
	// without re-subscribing it.
	second := <-daemon.reads
	var secondParams appwire.ThreadReadParams
	if err := json.Unmarshal(second.request.Params, &secondParams); err != nil {
		t.Fatal(err)
	}
	if secondParams.Ref != "local:sess_alias" {
		t.Fatalf("second recovery read ref = %q, want the released alias", secondParams.Ref)
	}
	if secondParams.Subscribe {
		t.Fatal("recovery re-subscribed a ref whose demanding lease released mid-plan")
	}
	second.transport.recv <- appwire.ResponseMessage(second.request.ID, relaySnapshot("sess_alias", "recovered"))

	// The root's live subscription is still demanded and must be restored.
	third := <-daemon.reads
	var thirdParams appwire.ThreadReadParams
	if err := json.Unmarshal(third.request.Params, &thirdParams); err != nil {
		t.Fatal(err)
	}
	if thirdParams.Ref != "local:thread-1" || !thirdParams.Subscribe {
		t.Fatalf("root recovery read = ref %q subscribe %v, want the root's live subscription", thirdParams.Ref, thirdParams.Subscribe)
	}
	third.transport.recv <- appwire.ResponseMessage(third.request.ID, relaySnapshot("thread-1", "recovered"))

	// The release's withdrawal lands once the gate frees: the alias
	// subscription is withdrawn, not re-created behind the withdrawal's back.
	withdrawal := <-daemon.unsubscribes
	var withdrawn appwire.ThreadUnsubscribeParams
	if err := json.Unmarshal(withdrawal.Params, &withdrawn); err != nil {
		t.Fatal(err)
	}
	if withdrawn.Ref != "local:sess_alias" {
		t.Fatalf("withdrew subscription for %q, want local:sess_alias", withdrawn.Ref)
	}
}

// TestRelaySessionReleaseWithdrawsUndemandedSubscription pins the
// release-side of the demand rule: when the last lease asking for a
// subscription releases while another lease keeps the canonical relay
// connected (a session-tools binding), the relay withdraws the daemon-side
// subscription so the daemon stops counting a consumer that left.
func TestRelaySessionReleaseWithdrawsUndemandedSubscription(t *testing.T) {
	source, daemon := newRelayTestSource(t, []rendezvous.Entry{relayEntry("thread-1")})
	consumerParams := appwire.ThreadReadParams{Ref: "local:thread-1", Subscribe: true}
	consumer, err := source.acquireRelaySession(consumerParams)
	if err != nil {
		t.Fatal(err)
	}
	read := readRelayAsync(context.Background(), consumer, consumerParams)
	call := <-daemon.reads
	call.transport.recv <- appwire.ResponseMessage(call.request.ID, relaySnapshot("thread-1", "snapshot"))
	result := <-read
	if result.err != nil {
		t.Fatal(result.err)
	}
	if !result.result.Handoff.Commit() {
		t.Fatal("consumer handoff commit lost")
	}

	// A binding-retention lease keeps the canonical relay connected without
	// demanding a subscription, exactly as RunSessionTools does.
	retention, err := source.acquireRelaySession(appwire.ThreadReadParams{Ref: "local:thread-1"})
	if err != nil {
		t.Fatal(err)
	}
	defer retention.Close()
	retentionRead := readRelayAsync(context.Background(), retention, appwire.ThreadReadParams{Ref: "local:thread-1"})
	retentionCall := <-daemon.reads
	retentionCall.transport.recv <- appwire.ResponseMessage(retentionCall.request.ID, relaySnapshot("thread-1", "retention"))
	retentionResult := <-retentionRead
	if retentionResult.err != nil {
		t.Fatal(retentionResult.err)
	}
	if !retentionResult.result.Handoff.Commit() {
		t.Fatal("retention handoff commit lost")
	}

	consumer.Close()
	withdrawal := <-daemon.unsubscribes
	var withdrawn appwire.ThreadUnsubscribeParams
	if err := json.Unmarshal(withdrawal.Params, &withdrawn); err != nil {
		t.Fatal(err)
	}
	if withdrawn.Ref != "local:thread-1" {
		t.Fatalf("withdrew subscription for %q, want local:thread-1", withdrawn.Ref)
	}
}

// TestRelaySessionRecoveryWithoutDemandDoesNotResubscribe pins the other half
// of recovery's demand rule. The stored read params are the LAST reader's, so
// a consumer that read with Subscribe true and then left leaves that flag
// behind while the retention lease keeps the relay connected. Replaying the
// stale flag on reconnect would restore a daemon-side subscription with no
// live lease demanding one, and the daemon would count a consumer that left.
func TestRelaySessionRecoveryWithoutDemandDoesNotResubscribe(t *testing.T) {
	source, daemon := newRelayTestSource(t, []rendezvous.Entry{relayEntry("thread-1")})

	// A binding-retention lease holds the canonical relay open without
	// demanding a subscription, exactly as RunSessionTools does, and keeps
	// a listener so the drop below is recovered rather than ignored.
	retention, err := source.acquireRelaySession(appwire.ThreadReadParams{Ref: "local:thread-1"})
	if err != nil {
		t.Fatal(err)
	}
	defer retention.Close()
	retentionDeliveries, err := retention.Listen(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for delivery := range retentionDeliveries {
			if delivery.Acknowledge != nil {
				delivery.Acknowledge()
			}
		}
	}()
	retentionRead := readRelayAsync(context.Background(), retention, appwire.ThreadReadParams{Ref: "local:thread-1"})
	retentionCall := <-daemon.reads
	var retentionParams appwire.ThreadReadParams
	if err := json.Unmarshal(retentionCall.request.Params, &retentionParams); err != nil {
		t.Fatal(err)
	}
	if retentionParams.Subscribe {
		t.Fatal("retention read asked the daemon for a subscription")
	}
	retentionCall.transport.recv <- appwire.ResponseMessage(retentionCall.request.ID, relaySnapshot("thread-1", "retention"))
	retentionResult := <-retentionRead
	if retentionResult.err != nil {
		t.Fatal(retentionResult.err)
	}
	if !retentionResult.result.Handoff.Commit() {
		t.Fatal("retention handoff commit lost")
	}

	// A consumer subscribes, and its read is the last one stored.
	consumerParams := appwire.ThreadReadParams{Ref: "local:thread-1", Subscribe: true}
	consumer, err := source.acquireRelaySession(consumerParams)
	if err != nil {
		t.Fatal(err)
	}
	read := readRelayAsync(context.Background(), consumer, consumerParams)
	call := <-daemon.reads
	var readParams appwire.ThreadReadParams
	if err := json.Unmarshal(call.request.Params, &readParams); err != nil {
		t.Fatal(err)
	}
	if !readParams.Subscribe {
		t.Fatal("consumer read did not ask the daemon for a subscription")
	}
	call.transport.recv <- appwire.ResponseMessage(call.request.ID, relaySnapshot("thread-1", "snapshot"))
	result := <-read
	if result.err != nil {
		t.Fatal(result.err)
	}
	if !result.result.Handoff.Commit() {
		t.Fatal("consumer handoff commit lost")
	}

	// The consumer leaves; the relay withdraws the daemon-side subscription
	// while the retention lease keeps the connection alive.
	consumer.Close()
	withdrawal := <-daemon.unsubscribes
	var withdrawn appwire.ThreadUnsubscribeParams
	if err := json.Unmarshal(withdrawal.Params, &withdrawn); err != nil {
		t.Fatal(err)
	}
	if withdrawn.Ref != "local:thread-1" {
		t.Fatalf("withdrew subscription for %q, want local:thread-1", withdrawn.Ref)
	}

	// The daemon connection drops. No live lease demands a subscription, so
	// the recovery read must not resubscribe.
	if err := retentionCall.transport.Close(); err != nil {
		t.Fatal(err)
	}

	recoveryCall := <-daemon.reads
	if err := json.Unmarshal(recoveryCall.request.Params, &readParams); err != nil {
		t.Fatal(err)
	}
	if readParams.Subscribe {
		t.Fatal("recovery resubscribed with no live lease demanding a subscription")
	}
	recoveryCall.transport.recv <- appwire.ResponseMessage(recoveryCall.request.ID, relaySnapshot("thread-1", "recovered"))
}
func TestRelaySessionEOFBeforeConnectionInstallForcesNextReadToRedial(t *testing.T) {
	var dials atomic.Int32
	liveReads := make(chan relayReadCall, 1)
	deadClientReused := make(chan struct{}, 1)

	session := newRelaySession(
		func(ctx context.Context, epoch uint64, observe func(uint64, appwire.Message, error)) (*appwire.Client, appwire.Transport, error) {
			dial := dials.Add(1)
			eofObserved := make(chan struct{})
			var eofOnce sync.Once
			var deadReadAttempts atomic.Int32
			var transport *scriptedAppwireTransport
			transport = newScriptedAppwireTransport(func(_ context.Context, message appwire.Message) error {
				if message.Request != nil {
					switch message.Request.Method {
					case appwire.MethodInitialize:
						transport.recv <- appwire.ResponseMessage(message.Request.ID, appwire.InitializeResponse{
							ProtocolVersion: appwire.ProtocolVersion,
						})
						return nil
					case appwire.MethodThreadRead:
						if dial == 1 {
							if deadReadAttempts.Add(1) == 2 {
								deadClientReused <- struct{}{}
							}
							return io.EOF
						}
						liveReads <- relayReadCall{request: *message.Request, transport: transport}
						return nil
					default:
						return fmt.Errorf("unexpected request method %q", message.Request.Method)
					}
				}
				if message.Notification != nil && message.Notification.Method == appwire.MethodInitialized && dial == 1 {
					if err := transport.Close(); err != nil {
						return err
					}
					<-eofObserved
				}
				return nil
			})
			client := appwire.NewClient(transport)
			client.SetOrderedFrameHandler(func(message appwire.Message, err error) {
				observe(epoch, message, err)
				if err != nil {
					eofOnce.Do(func() { close(eofObserved) })
				}
			})
			client.Start(ctx)
			if _, err := client.Initialize(ctx, appwire.InitializeParams{
				ClientInfo: appwire.ClientInfo{Name: "evener-hub"},
			}); err != nil {
				return nil, nil, err
			}
			return client, transport, nil
		},
		nil,
	)
	lease := session.acquire()
	if lease == nil {
		t.Fatal("relay session did not issue a lease")
	}
	defer lease.Close()
	params := appwire.ThreadReadParams{Ref: "local:thread-1", Subscribe: true}

	if _, err := lease.Read(t.Context(), params); err == nil {
		t.Fatal("Read on connection that reached EOF before installation succeeded")
	}

	retried := readRelayAsync(t.Context(), lease, params)
	select {
	case <-deadClientReused:
		t.Fatalf("retried Read reused the dead client; dials = %d, want 2", dials.Load())
	case call := <-liveReads:
		call.transport.recv <- appwire.ResponseMessage(
			call.request.ID,
			relaySnapshot("thread-1", "redialed"),
		)
	}
	result := <-retried
	if result.err != nil {
		t.Fatalf("retried Read: %v", result.err)
	}
	if !result.result.Handoff.Commit() {
		t.Fatal("retried Read handoff commit lost")
	}
	if got := dials.Load(); got != 2 {
		t.Fatalf("dial count = %d, want 2", got)
	}
}

// TestRelaySessionInvalidateConnectionLeavesNoStaleConnection pins the
// invalidation race behind #5530: a connect that installs its connection after
// invalidateConnection observed none must not survive the epoch advance as a
// live connection. A surviving connection is returned by the next
// ensureConnection with a revoked epoch, so its notifications are discarded and
// disconnect ignores its transport.
func TestRelaySessionInvalidateConnectionLeavesNoStaleConnection(t *testing.T) {
	session := newRelaySession(func(context.Context, uint64, func(uint64, appwire.Message, error)) (*appwire.Client, appwire.Transport, error) {
		t.Fatal("invalidateConnection must not dial")
		return nil, nil, nil
	}, nil)
	t.Cleanup(session.cancel)
	session.invalidateConnectionHook = func(s *relaySession) {
		s.mu.Lock()
		s.connection = &relayConnection{epoch: s.epoch, transport: newScriptedAppwireTransport(nil)}
		s.mu.Unlock()
	}

	session.invalidateConnection()

	session.mu.Lock()
	connection := session.connection
	epoch := session.epoch
	session.mu.Unlock()
	if connection != nil && !connection.disconnected && connection.epoch != epoch {
		t.Fatalf("invalidateConnection left a live connection at epoch %d while the session advanced to %d", connection.epoch, epoch)
	}
}

func TestRelaySessionCommitAbortRaceHasOneWinner(t *testing.T) {
	source, daemon := newRelayTestSource(t, []rendezvous.Entry{relayEntry("thread-1")})
	params := appwire.ThreadReadParams{Ref: "local:thread-1", Subscribe: true}
	lease, err := source.acquireRelaySession(params)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	read := readRelayAsync(context.Background(), lease, params)
	call := <-daemon.reads
	call.transport.recv <- appwire.ResponseMessage(call.request.ID, relaySnapshot("thread-1", "snapshot"))
	result := <-read
	if result.err != nil {
		t.Fatal(result.err)
	}

	start := make(chan struct{})
	winners := make(chan bool, 2)
	go func() {
		<-start
		winners <- result.result.Handoff.Commit()
	}()
	go func() {
		<-start
		winners <- result.result.Handoff.Abort()
	}()
	close(start)
	winnerCount := 0
	for range 2 {
		if <-winners {
			winnerCount++
		}
	}
	if winnerCount != 1 {
		t.Fatalf("terminal winner count = %d, want 1", winnerCount)
	}
	if result.result.Handoff.Commit() || result.result.Handoff.Abort() {
		t.Fatal("repeated terminal calls reported another winner")
	}
}

func TestRelaySessionPreparedHandoffPinsEpochUntilResponseOutcome(t *testing.T) {
	source, daemon := newRelayTestSource(t, []rendezvous.Entry{relayEntry("thread-1")})
	params := appwire.ThreadReadParams{Ref: "local:thread-1", Subscribe: true}
	leaseValue, err := source.acquireRelaySession(params)
	if err != nil {
		t.Fatal(err)
	}
	lease := leaseValue.(*relaySessionLease)
	defer lease.Close()

	read := readRelayAsync(context.Background(), lease, params)
	call := <-daemon.reads
	call.transport.recv <- appwire.ResponseMessage(call.request.ID, relaySnapshot("thread-1", "snapshot"))
	result := <-read
	if result.err != nil {
		t.Fatal(result.err)
	}
	if !result.result.Handoff.Prepare() {
		t.Fatal("current handoff could not pin its live continuation")
	}
	lease.session.mu.Lock()
	epoch := lease.session.connection.epoch
	lease.session.mu.Unlock()
	lease.session.disconnect(epoch)
	if !result.result.Handoff.Commit() {
		t.Fatal("disconnect invalidated a prepared handoff before its response outcome")
	}
	lease.session.mu.Lock()
	if lease.session.connection != nil {
		t.Fatal("committed handoff did not apply its deferred disconnect")
	}
	lease.session.mu.Unlock()
}

func TestRelaySessionPreparedHandoffAbortAppliesDeferredDisconnectAndRecoversListener(t *testing.T) {
	source, daemon := newRelayTestSource(t, []rendezvous.Entry{relayEntry("thread-1")})
	params := appwire.ThreadReadParams{Ref: "local:thread-1", Subscribe: true}
	leaseValue, err := source.acquireRelaySession(params)
	if err != nil {
		t.Fatal(err)
	}
	lease := leaseValue.(*relaySessionLease)
	defer lease.Close()
	listenCtx, cancel := context.WithCancel(t.Context())
	defer cancel()
	deliveries, err := lease.Listen(listenCtx)
	if err != nil {
		t.Fatal(err)
	}

	read := readRelayAsync(context.Background(), lease, params)
	call := <-daemon.reads
	call.transport.recv <- appwire.ResponseMessage(call.request.ID, relaySnapshot("thread-1", "snapshot"))
	result := <-read
	if result.err != nil {
		t.Fatal(result.err)
	}
	if !result.result.Handoff.Prepare() {
		t.Fatal("current handoff could not pin its live continuation")
	}
	lease.session.mu.Lock()
	epoch := lease.session.connection.epoch
	lease.session.mu.Unlock()
	lease.session.disconnect(epoch)
	if !result.result.Handoff.Abort() {
		t.Fatal("disconnect invalidated a prepared abort before its response outcome")
	}

	recoveryCall := <-daemon.reads
	recoveryCall.transport.recv <- appwire.ResponseMessage(
		recoveryCall.request.ID,
		relaySnapshot("thread-1", "recovered"),
	)
	resync := <-deliveries
	if resync.Notification.Method != appwire.NotifyEvenerThreadResync {
		t.Fatalf("recovery delivery method = %q, want %q", resync.Notification.Method, appwire.NotifyEvenerThreadResync)
	}
	resync.Acknowledge()
}

func TestRelaySessionHandoffCannotPrepareAfterEpochDisconnect(t *testing.T) {
	source, daemon := newRelayTestSource(t, []rendezvous.Entry{relayEntry("thread-1")})
	params := appwire.ThreadReadParams{Ref: "local:thread-1", Subscribe: true}
	leaseValue, err := source.acquireRelaySession(params)
	if err != nil {
		t.Fatal(err)
	}
	lease := leaseValue.(*relaySessionLease)
	defer lease.Close()

	read := readRelayAsync(context.Background(), lease, params)
	call := <-daemon.reads
	call.transport.recv <- appwire.ResponseMessage(call.request.ID, relaySnapshot("thread-1", "snapshot"))
	result := <-read
	if result.err != nil {
		t.Fatal(result.err)
	}
	lease.session.mu.Lock()
	epoch := lease.session.connection.epoch
	lease.session.mu.Unlock()
	lease.session.disconnect(epoch)

	if result.result.Handoff.Prepare() {
		t.Fatal("stale handoff pinned a disconnected epoch")
	}
	if result.result.Handoff.Commit() || result.result.Handoff.Abort() {
		t.Fatal("stale handoff reported a terminal winner after disconnect")
	}
}

func TestRelaySessionPreparedHandoffResponseOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name     string
		outcome  string
		listener bool
	}{
		{name: "commit applies deferred disconnect", outcome: "commit"},
		{name: "abort applies deferred disconnect and recovers listener", outcome: "abort", listener: true},
		{name: "prepare after disconnect fails", outcome: "disconnectBeforePrepare"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source, daemon := newRelayTestSource(t, []rendezvous.Entry{relayEntry("thread-1")})
			params := appwire.ThreadReadParams{Ref: "local:thread-1", Subscribe: true}
			lease := acquireRelayLease(t, source, params)
			defer lease.Close()
			var deliveries <-chan RelayDelivery
			if tc.listener {
				listenCtx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var err error
				deliveries, err = lease.Listen(listenCtx)
				if err != nil {
					t.Fatal(err)
				}
			}

			read := readRelayAsync(context.Background(), lease, params)
			call := <-daemon.reads
			replyRelaySnapshot(call, relaySnapshot("thread-1", "snapshot"))
			result := relayReadOutcomeFor(t, read)

			lease.session.mu.Lock()
			epoch := lease.session.connection.epoch
			lease.session.mu.Unlock()
			if tc.outcome == "disconnectBeforePrepare" {
				lease.session.disconnect(epoch)
				if result.result.Handoff.Prepare() {
					t.Fatal("stale handoff pinned a disconnected epoch")
				}
				if result.result.Handoff.Commit() || result.result.Handoff.Abort() {
					t.Fatal("stale handoff reported a terminal winner after disconnect")
				}
				return
			}
			if !result.result.Handoff.Prepare() {
				t.Fatal("current handoff could not pin its live continuation")
			}
			lease.session.disconnect(epoch)
			if tc.outcome == "abort" {
				if !result.result.Handoff.Abort() {
					t.Fatal("disconnect invalidated a prepared abort before its response outcome")
				}
				recoveryCall := <-daemon.reads
				replyRelaySnapshot(recoveryCall, relaySnapshot("thread-1", "recovered"))
				resync := <-deliveries
				if resync.Notification.Method != appwire.NotifyEvenerThreadResync {
					t.Fatalf("recovery delivery method = %q, want %q", resync.Notification.Method, appwire.NotifyEvenerThreadResync)
				}
				resync.Acknowledge()
				return
			}
			if !result.result.Handoff.Commit() {
				t.Fatal("disconnect invalidated a prepared handoff before its response outcome")
			}
			lease.session.mu.Lock()
			if lease.session.connection != nil {
				t.Fatal("committed handoff did not apply its deferred disconnect")
			}
			lease.session.mu.Unlock()
		})
	}
}

func TestRelaySessionStaleEpochNotificationCannotPublish(t *testing.T) {
	source, daemon := newRelayTestSource(t, []rendezvous.Entry{relayEntry("thread-1")})
	params := appwire.ThreadReadParams{Ref: "local:thread-1", Subscribe: true}
	leaseValue, err := source.acquireRelaySession(params)
	if err != nil {
		t.Fatal(err)
	}
	lease := leaseValue.(*relaySessionLease)
	defer lease.Close()
	ctx := t.Context()
	deliveries, err := lease.Listen(ctx)
	if err != nil {
		t.Fatal(err)
	}
	read := readRelayAsync(context.Background(), lease, params)
	call := <-daemon.reads
	call.transport.recv <- appwire.ResponseMessage(call.request.ID, relaySnapshot("thread-1", "snapshot"))
	result := <-read
	result.result.Handoff.Commit()

	session := relaySessionFor(t, source)
	lease.session.mu.Lock()
	staleEpoch := lease.session.connection.epoch
	lease.session.mu.Unlock()
	// Hold the publisher after it has accepted a live notification. This is an
	// event barrier, not a timing assumption: the stale notification is queued
	// behind the blocked job and the epoch is revoked before the publisher can
	// dequeue it.
	observeRelayFrame(t, session, relayDelta("thread-1", "barrier"))
	barrier := <-deliveries
	if got := decodeRelayDelta(t, barrier.Notification); got != "barrier" {
		t.Fatalf("barrier delivery = %q, want barrier", got)
	}
	session.observe(staleEpoch, appwire.Message{Notification: new(relayDelta("thread-1", "stale"))}, nil)
	lease.session.disconnect(staleEpoch)
	recoveryCall := <-daemon.reads
	recoveryCall.transport.recv <- appwire.ResponseMessage(
		recoveryCall.request.ID,
		relaySnapshot("thread-1", "recovered"),
	)
	barrier.Acknowledge()
	resync := <-deliveries
	if resync.Notification.Method != appwire.NotifyEvenerThreadResync {
		t.Fatalf("recovery delivery = %+v, want resync", resync.Notification)
	}
	resync.Acknowledge()
	select {
	case delivery := <-deliveries:
		t.Fatalf("stale epoch published %+v", delivery.Notification)
	default:
	}
}

func TestRelaySessionDisconnectRevokesBlockedPublicationBeforeRecovery(t *testing.T) {
	source, daemon := newRelayTestSource(t, []rendezvous.Entry{relayEntry("thread-1")})
	params := appwire.ThreadReadParams{Ref: "local:thread-1", Subscribe: true}
	leaseValue, err := source.acquireRelaySession(params)
	if err != nil {
		t.Fatal(err)
	}
	lease := leaseValue.(*relaySessionLease)
	defer lease.Close()

	read := readRelayAsync(context.Background(), lease, params)
	call := <-daemon.reads
	call.transport.recv <- appwire.ResponseMessage(call.request.ID, relaySnapshot("thread-1", "snapshot"))
	result := <-read
	if result.err != nil {
		t.Fatal(result.err)
	}
	if !result.result.Handoff.Commit() {
		t.Fatal("initial handoff commit lost")
	}

	session := relaySessionFor(t, source)
	barrier := newRelayPublicationBarrier(t, session, lease.id)
	entry := newRelayPublisherEntryBarrier(t, session)
	session.mu.Lock()
	epoch := session.epoch
	fence := session.publicationFence
	session.recovering = true
	session.mu.Unlock()
	staleDone := queueRelayNotificationAtEpoch(session, epoch, relayDelta("thread-1", "stale"))

	// The entry barrier proves the stale job passed its old token check and
	// acquired the publication read lock before revocation begins.
	<-entry.entered
	disconnectDone := make(chan struct{})
	go func() {
		session.disconnect(epoch)
		close(disconnectDone)
	}()
	<-fence.revoked
	entry.releasePublisher()
	<-staleDone
	<-disconnectDone
	entry.disable()
	<-barrier.listener.out
	<-barrier.listener.out

	_ = startRecoveryForTest(session)
	recoveryCall := <-daemon.reads
	recoveryCall.transport.recv <- appwire.ResponseMessage(
		recoveryCall.request.ID,
		relaySnapshot("thread-1", "recovered"),
	)
	resync := <-barrier.listener.out
	if resync.Notification.Method != appwire.NotifyEvenerThreadResync {
		t.Fatalf("recovery delivery = %+v, want resync", resync.Notification)
	}
	resync.Acknowledge()

	session.mu.Lock()
	if session.publicationEpoch != session.epoch {
		t.Fatalf("publication epoch = %d, authoritative epoch = %d", session.publicationEpoch, session.epoch)
	}
	session.mu.Unlock()
}

func TestRelaySessionPreparedHandoffDisconnectRevokesBlockedPublicationBeforeRecovery(t *testing.T) {
	source, daemon := newRelayTestSource(t, []rendezvous.Entry{relayEntry("thread-1")})
	params := appwire.ThreadReadParams{Ref: "local:thread-1", Subscribe: true}
	leaseValue, err := source.acquireRelaySession(params)
	if err != nil {
		t.Fatal(err)
	}
	lease := leaseValue.(*relaySessionLease)
	defer lease.Close()

	read := readRelayAsync(context.Background(), lease, params)
	call := <-daemon.reads
	call.transport.recv <- appwire.ResponseMessage(call.request.ID, relaySnapshot("thread-1", "snapshot"))
	result := <-read
	if result.err != nil {
		t.Fatal(result.err)
	}
	if !result.result.Handoff.Prepare() {
		t.Fatal("current handoff could not pin its live continuation")
	}

	session := relaySessionFor(t, source)
	barrier := newRelayPublicationBarrier(t, session, lease.id)
	entry := newRelayPublisherEntryBarrier(t, session)
	session.mu.Lock()
	epoch := session.epoch
	fence := session.publicationFence
	session.recovering = true
	session.mu.Unlock()
	staleDone := queueRelayNotificationAtEpoch(session, epoch, relayDelta("thread-1", "stale"))

	// Ordinary disconnect only marks a prepared connection. The terminal
	// handoff outcome is the deferred boundary that must revoke this epoch.
	<-entry.entered
	session.disconnect(epoch)
	commitDone := make(chan bool, 1)
	go func() { commitDone <- result.result.Handoff.Commit() }()
	<-fence.revoked
	entry.releasePublisher()
	<-staleDone
	if !<-commitDone {
		t.Fatal("prepared handoff commit lost")
	}
	entry.disable()
	<-barrier.listener.out
	<-barrier.listener.out

	_ = startRecoveryForTest(session)
	recoveryCall := <-daemon.reads
	recoveryCall.transport.recv <- appwire.ResponseMessage(
		recoveryCall.request.ID,
		relaySnapshot("thread-1", "recovered"),
	)
	resync := <-barrier.listener.out
	if resync.Notification.Method != appwire.NotifyEvenerThreadResync {
		t.Fatalf("recovery delivery = %+v, want resync", resync.Notification)
	}
	resync.Acknowledge()

	session.mu.Lock()
	if session.publicationEpoch != session.epoch {
		t.Fatalf("publication epoch = %d, authoritative epoch = %d", session.publicationEpoch, session.epoch)
	}
	session.mu.Unlock()
}

func TestRelaySessionBlockedPublicationRevokedBeforeRecovery(t *testing.T) {
	for _, tc := range []struct {
		name     string
		prepared bool
	}{
		{name: "ordinary disconnect"},
		{name: "prepared handoff", prepared: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source, daemon := newRelayTestSource(t, []rendezvous.Entry{relayEntry("thread-1")})
			params := appwire.ThreadReadParams{Ref: "local:thread-1", Subscribe: true}
			lease := acquireRelayLease(t, source, params)
			defer lease.Close()

			call, read := relayReadRequest(context.Background(), lease, params, daemon)
			replyRelaySnapshot(call, relaySnapshot("thread-1", "snapshot"))
			result := relayReadOutcomeFor(t, read)
			if tc.prepared {
				if !result.result.Handoff.Prepare() {
					t.Fatal("current handoff could not pin its live continuation")
				}
			} else if !result.result.Handoff.Commit() {
				t.Fatal("initial handoff commit lost")
			}

			session := relaySessionFor(t, source)
			barrier := newRelayPublicationBarrier(t, session, lease.id)
			entry := newRelayPublisherEntryBarrier(t, session)
			session.mu.Lock()
			epoch := session.epoch
			fence := session.publicationFence
			session.recovering = true
			session.mu.Unlock()
			staleDone := queueRelayNotificationAtEpoch(session, epoch, relayDelta("thread-1", "stale"))

			if tc.prepared {
				// Ordinary disconnect only marks a prepared connection. The terminal
				// handoff outcome is the deferred boundary that must revoke this epoch.
				<-entry.entered
				session.disconnect(epoch)
				commitDone := make(chan bool, 1)
				go func() { commitDone <- result.result.Handoff.Commit() }()
				<-fence.revoked
				entry.releasePublisher()
				<-staleDone
				if !<-commitDone {
					t.Fatal("prepared handoff commit lost")
				}
				entry.disable()
			} else {
				// The entry barrier proves the stale job passed its old token check and
				// acquired the publication read lock before revocation begins.
				<-entry.entered
				disconnectDone := make(chan struct{})
				go func() {
					session.disconnect(epoch)
					close(disconnectDone)
				}()
				<-fence.revoked
				entry.releasePublisher()
				<-staleDone
				<-disconnectDone
				entry.disable()
			}
			<-barrier.listener.out
			<-barrier.listener.out

			_ = startRecoveryForTest(session)
			recoveryCall := <-daemon.reads
			recoveryCall.transport.recv <- appwire.ResponseMessage(
				recoveryCall.request.ID,
				relaySnapshot("thread-1", "recovered"),
			)
			resync := <-barrier.listener.out
			if resync.Notification.Method != appwire.NotifyEvenerThreadResync {
				t.Fatalf("recovery delivery = %+v, want resync", resync.Notification)
			}
			resync.Acknowledge()

			session.mu.Lock()
			if session.publicationEpoch != session.epoch {
				t.Fatalf("publication epoch = %d, authoritative epoch = %d", session.publicationEpoch, session.epoch)
			}
			session.mu.Unlock()
		})
	}
}

func TestRelaySessionIdleClosesCanonicalConnectionAfterLastOwner(t *testing.T) {
	source, daemon := newRelayTestSource(t, []rendezvous.Entry{relayEntry("thread-1")})
	params := appwire.ThreadReadParams{Ref: "local:thread-1", Subscribe: true}
	lease, err := source.acquireRelaySession(params)
	if err != nil {
		t.Fatal(err)
	}
	read := readRelayAsync(context.Background(), lease, params)
	call := <-daemon.reads
	call.transport.recv <- appwire.ResponseMessage(call.request.ID, relaySnapshot("thread-1", "snapshot"))
	result := <-read
	lease.Close()
	daemon.mu.Lock()
	openBeforeTerminal := daemon.open
	daemon.mu.Unlock()
	if openBeforeTerminal != 1 {
		t.Fatalf("open connections before handoff terminal = %d, want 1", openBeforeTerminal)
	}
	result.result.Handoff.Abort()
	daemon.mu.Lock()
	openAfterTerminal := daemon.open
	daemon.mu.Unlock()
	if openAfterTerminal != 0 {
		t.Fatalf("open connections after last owner = %d, want 0", openAfterTerminal)
	}
}

func TestRelaySessionPreparedHandoffDefersIdleUntilResponseOutcome(t *testing.T) {
	source, daemon := newRelayTestSource(t, []rendezvous.Entry{relayEntry("thread-1")})
	params := appwire.ThreadReadParams{Ref: "local:thread-1", Subscribe: true}
	lease, err := source.acquireRelaySession(params)
	if err != nil {
		t.Fatal(err)
	}
	read := readRelayAsync(context.Background(), lease, params)
	call := <-daemon.reads
	call.transport.recv <- appwire.ResponseMessage(call.request.ID, relaySnapshot("thread-1", "snapshot"))
	result := <-read
	if result.err != nil {
		t.Fatal(result.err)
	}
	if !result.result.Handoff.Prepare() {
		t.Fatal("current handoff could not pin its live continuation")
	}

	lease.Close()
	daemon.mu.Lock()
	openBeforeTerminal := daemon.open
	daemon.mu.Unlock()
	if openBeforeTerminal != 1 {
		t.Fatalf("open connections before prepared handoff terminal = %d, want 1", openBeforeTerminal)
	}
	if !result.result.Handoff.Abort() {
		t.Fatal("prepared abort lost")
	}
	daemon.mu.Lock()
	openAfterTerminal := daemon.open
	daemon.mu.Unlock()
	if openAfterTerminal != 0 {
		t.Fatalf("open connections after prepared handoff terminal = %d, want 0", openAfterTerminal)
	}
}

func TestRelaySessionIdleClosesCanonicalConnectionAfterResponseOutcome(t *testing.T) {
	for _, tc := range []struct {
		name     string
		prepared bool
	}{
		{name: "last owner releases before terminal outcome"},
		{name: "prepared handoff defers idle until terminal outcome", prepared: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source, daemon := newRelayTestSource(t, []rendezvous.Entry{relayEntry("thread-1")})
			params := appwire.ThreadReadParams{Ref: "local:thread-1", Subscribe: true}
			lease := acquireRelayLease(t, source, params)
			read := readRelayAsync(context.Background(), lease, params)
			call := <-daemon.reads
			replyRelaySnapshot(call, relaySnapshot("thread-1", "snapshot"))
			result := relayReadOutcomeFor(t, read)
			if tc.prepared && !result.result.Handoff.Prepare() {
				t.Fatal("current handoff could not pin its live continuation")
			}
			lease.Close()
			daemon.mu.Lock()
			openBeforeTerminal := daemon.open
			daemon.mu.Unlock()
			if openBeforeTerminal != 1 {
				t.Fatalf("open connections before handoff terminal = %d, want 1", openBeforeTerminal)
			}
			if tc.prepared {
				if !result.result.Handoff.Abort() {
					t.Fatal("prepared abort lost")
				}
			} else {
				result.result.Handoff.Abort()
			}
			daemon.mu.Lock()
			openAfterTerminal := daemon.open
			daemon.mu.Unlock()
			if openAfterTerminal != 0 {
				t.Fatalf("open connections after last owner = %d, want 0", openAfterTerminal)
			}
		})
	}
}

func TestRelaySessionAcquireReplacesClosedActorBeforeIdleMapRemoval(t *testing.T) {
	source, _ := newRelayTestSource(t, []rendezvous.Entry{relayEntry("thread-1")})
	params := appwire.ThreadReadParams{Ref: "local:thread-1", Subscribe: true}
	firstValue, err := source.acquireRelaySession(params)
	if err != nil {
		t.Fatal(err)
	}
	first := firstValue.(*relaySessionLease)
	idleEntered := make(chan struct{})
	releaseIdle := make(chan struct{})
	first.session.onIdle = func(*relaySession) {
		close(idleEntered)
		<-releaseIdle
	}
	closed := make(chan struct{})
	go func() {
		first.Close()
		close(closed)
	}()
	<-idleEntered

	secondValue, err := source.acquireRelaySession(params)
	if err != nil {
		t.Fatalf("AcquireRelaySession while closed actor awaited map removal: %v", err)
	}
	if secondValue == nil {
		t.Fatal("AcquireRelaySession returned a nil lease for a closed mapped actor")
	}
	second := secondValue.(*relaySessionLease)
	if second.session == first.session {
		t.Fatal("AcquireRelaySession reused the closed actor")
	}
	second.Close()
	close(releaseIdle)
	<-closed
}

func TestRelaySessionUnrelatedActorProgressesWhileSnapshotBlocked(t *testing.T) {
	source, daemon := newRelayTestSource(t, []rendezvous.Entry{relayEntry("thread-1"), relayEntry("thread-2")})
	firstParams := appwire.ThreadReadParams{Ref: "local:thread-1", Subscribe: true}
	secondParams := appwire.ThreadReadParams{Ref: "local:thread-2", Subscribe: true}
	firstLease, err := source.acquireRelaySession(firstParams)
	if err != nil {
		t.Fatal(err)
	}
	defer firstLease.Close()
	secondLease, err := source.acquireRelaySession(secondParams)
	if err != nil {
		t.Fatal(err)
	}
	defer secondLease.Close()

	first := readRelayAsync(context.Background(), firstLease, firstParams)
	firstCall := <-daemon.reads
	second := readRelayAsync(context.Background(), secondLease, secondParams)
	secondCall := <-daemon.reads
	if secondCall.request.Params == nil {
		t.Fatal("unrelated actor did not issue its snapshot request")
	}
	secondCall.transport.recv <- appwire.ResponseMessage(secondCall.request.ID, relaySnapshot("thread-2", "second"))
	secondResult := <-second
	if secondResult.err != nil {
		t.Fatal(secondResult.err)
	}
	secondResult.result.Handoff.Commit()

	firstCall.transport.recv <- appwire.ResponseMessage(firstCall.request.ID, relaySnapshot("thread-1", "first"))
	firstResult := <-first
	if firstResult.err != nil {
		t.Fatal(firstResult.err)
	}
	firstResult.result.Handoff.Commit()
}

func TestRelaySessionPreparedHandoffDoesNotBlockUnrelatedActor(t *testing.T) {
	source, daemon := newRelayTestSource(t, []rendezvous.Entry{relayEntry("thread-1"), relayEntry("thread-2")})
	firstParams := appwire.ThreadReadParams{Ref: "local:thread-1", Subscribe: true}
	secondParams := appwire.ThreadReadParams{Ref: "local:thread-2", Subscribe: true}
	firstLease, err := source.acquireRelaySession(firstParams)
	if err != nil {
		t.Fatal(err)
	}
	defer firstLease.Close()
	secondLease, err := source.acquireRelaySession(secondParams)
	if err != nil {
		t.Fatal(err)
	}
	defer secondLease.Close()

	first := readRelayAsync(context.Background(), firstLease, firstParams)
	firstCall := <-daemon.reads
	firstCall.transport.recv <- appwire.ResponseMessage(firstCall.request.ID, relaySnapshot("thread-1", "first"))
	firstResult := <-first
	if firstResult.err != nil {
		t.Fatal(firstResult.err)
	}
	if !firstResult.result.Handoff.Prepare() {
		t.Fatal("first actor could not prepare its handoff")
	}

	second := readRelayAsync(context.Background(), secondLease, secondParams)
	secondCall := <-daemon.reads
	secondCall.transport.recv <- appwire.ResponseMessage(secondCall.request.ID, relaySnapshot("thread-2", "second"))
	secondResult := <-second
	if secondResult.err != nil {
		t.Fatal(secondResult.err)
	}
	if !secondResult.result.Handoff.Commit() {
		t.Fatal("unrelated actor did not complete while first actor handoff remained prepared")
	}
	if !firstResult.result.Handoff.Abort() {
		t.Fatal("first actor could not resolve its prepared handoff")
	}
}

func TestRelaySessionUnrelatedActorProgressesWhileFirstActorHandoffBlocked(t *testing.T) {
	for _, tc := range []struct {
		name     string
		prepared bool
	}{
		{name: "snapshot blocked"},
		{name: "prepared handoff", prepared: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source, daemon := newRelayTestSource(t, []rendezvous.Entry{relayEntry("thread-1"), relayEntry("thread-2")})
			firstParams := appwire.ThreadReadParams{Ref: "local:thread-1", Subscribe: true}
			secondParams := appwire.ThreadReadParams{Ref: "local:thread-2", Subscribe: true}
			firstLease := acquireRelayLease(t, source, firstParams)
			defer firstLease.Close()
			secondLease := acquireRelayLease(t, source, secondParams)
			defer secondLease.Close()

			if tc.prepared {
				first := readRelayAsync(context.Background(), firstLease, firstParams)
				firstCall := <-daemon.reads
				replyRelaySnapshot(firstCall, relaySnapshot("thread-1", "first"))
				firstResult := relayReadOutcomeFor(t, first)
				if !firstResult.result.Handoff.Prepare() {
					t.Fatal("first actor could not prepare its handoff")
				}
				second := readRelayAsync(context.Background(), secondLease, secondParams)
				secondCall := <-daemon.reads
				replyRelaySnapshot(secondCall, relaySnapshot("thread-2", "second"))
				secondResult := relayReadOutcomeFor(t, second)
				if !secondResult.result.Handoff.Commit() {
					t.Fatal("unrelated actor did not complete while first actor handoff remained prepared")
				}
				if !firstResult.result.Handoff.Abort() {
					t.Fatal("first actor could not resolve its prepared handoff")
				}
				return
			}
			first := readRelayAsync(context.Background(), firstLease, firstParams)
			firstCall := <-daemon.reads
			second := readRelayAsync(context.Background(), secondLease, secondParams)
			secondCall := <-daemon.reads
			if secondCall.request.Params == nil {
				t.Fatal("unrelated actor did not issue its snapshot request")
			}
			replyRelaySnapshot(secondCall, relaySnapshot("thread-2", "second"))
			secondResult := relayReadOutcomeFor(t, second)
			secondResult.result.Handoff.Commit()
			replyRelaySnapshot(firstCall, relaySnapshot("thread-1", "first"))
			firstResult := relayReadOutcomeFor(t, first)
			firstResult.result.Handoff.Commit()
		})
	}
}

func TestRelaySessionCanonicalFeedDoesNotOverflowUnusedClientNotificationBuffer(t *testing.T) {
	source, daemon := newRelayTestSource(t, []rendezvous.Entry{relayEntry("thread-1")})
	params := appwire.ThreadReadParams{Ref: "local:thread-1", Subscribe: true}
	lease, err := source.acquireRelaySession(params)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	listenCtx := t.Context()
	deliveries, err := lease.Listen(listenCtx)
	if err != nil {
		t.Fatal(err)
	}
	received := make(chan struct{})
	go func() {
		for range 4097 {
			delivery := <-deliveries
			delivery.Acknowledge()
		}
		close(received)
	}()

	initial := readRelayAsync(context.Background(), lease, params)
	initialCall := <-daemon.reads
	initialCall.transport.recv <- appwire.ResponseMessage(initialCall.request.ID, relaySnapshot("thread-1", "initial"))
	initialResult := <-initial
	if initialResult.err != nil {
		t.Fatal(initialResult.err)
	}
	initialResult.result.Handoff.Commit()

	for range 4097 {
		initialCall.transport.recv <- appwire.Message{Notification: new(relayDelta("thread-1", "x"))}
	}
	<-received

	stillLive := readRelayAsync(context.Background(), lease, params)
	liveCall := <-daemon.reads
	liveCall.transport.recv <- appwire.ResponseMessage(liveCall.request.ID, relaySnapshot("thread-1", "still live"))
	liveResult := <-stillLive
	if liveResult.err != nil {
		t.Fatalf("canonical connection overflowed an unused client notification buffer: %v", liveResult.err)
	}
	liveResult.result.Handoff.Commit()
	if got := daemon.dials.Load(); got != 1 {
		t.Fatalf("dial count = %d, want the original canonical connection", got)
	}
}

func TestRelaySessionRecoversCanonicalFeedAndEmitsResyncWithoutAnotherRead(t *testing.T) {
	source, daemon := newRelayTestSource(t, []rendezvous.Entry{relayEntry("thread-1")})
	params := appwire.ThreadReadParams{Ref: "local:thread-1", Subscribe: true}
	lease, err := source.acquireRelaySession(params)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	listenCtx := t.Context()
	deliveries, err := lease.Listen(listenCtx)
	if err != nil {
		t.Fatal(err)
	}

	initial := readRelayAsync(context.Background(), lease, params)
	initialCall := <-daemon.reads
	initialCall.transport.recv <- appwire.ResponseMessage(initialCall.request.ID, relaySnapshot("thread-1", "initial"))
	initialResult := <-initial
	if initialResult.err != nil {
		t.Fatal(initialResult.err)
	}
	initialResult.result.Handoff.Commit()

	if err := initialCall.transport.Close(); err != nil {
		t.Fatal(err)
	}
	recoveryCall := <-daemon.reads
	recoveryCall.transport.recv <- appwire.ResponseMessage(recoveryCall.request.ID, relaySnapshot("thread-1", "recovered"))

	resync := <-deliveries
	if resync.Notification.Method != appwire.NotifyEvenerThreadResync {
		t.Fatalf("recovery delivery method = %q, want %q", resync.Notification.Method, appwire.NotifyEvenerThreadResync)
	}
	resync.Acknowledge()
	recoveryCall.transport.recv <- appwire.Message{Notification: new(relayDelta("thread-1", "live again"))}
	live := <-deliveries
	if got := decodeRelayDelta(t, live.Notification); got != "live again" {
		t.Fatalf("recovered live delta = %q", got)
	}
	live.Acknowledge()
	sessionLease := lease.(*relaySessionLease)
	awaitRecoveryLatchRelease(t, sessionLease.session)
	sessionLease.session.mu.Lock()
	listenerCount := len(sessionLease.session.listeners)
	listenerStarts := sessionLease.session.nextListener
	sessionLease.session.mu.Unlock()
	if listenerCount != 1 || listenerStarts != 1 {
		t.Fatalf("listeners after reconnect: live=%d started=%d, want one resumed listener", listenerCount, listenerStarts)
	}
	if got := daemon.dials.Load(); got != 2 {
		t.Fatalf("dial count = %d, want exactly one replacement connection", got)
	}
}

func TestRelaySessionRecoveryDisconnectBeforeHandoffResolutionStartsSuccessor(t *testing.T) {
	source, daemon := newRelayTestSource(t, []rendezvous.Entry{relayEntry("thread-1")})
	params := appwire.ThreadReadParams{Ref: "local:thread-1", Subscribe: true}
	leaseValue, err := source.acquireRelaySession(params)
	if err != nil {
		t.Fatal(err)
	}
	lease := leaseValue.(*relaySessionLease)
	defer lease.Close()
	listenCtx, cancel := context.WithCancel(t.Context())
	defer cancel()
	deliveries, err := lease.Listen(listenCtx)
	if err != nil {
		t.Fatal(err)
	}

	initial := readRelayAsync(context.Background(), lease, params)
	initialCall := <-daemon.reads
	initialCall.transport.recv <- appwire.ResponseMessage(initialCall.request.ID, relaySnapshot("thread-1", "initial"))
	initialResult := <-initial
	if initialResult.err != nil {
		t.Fatal(initialResult.err)
	}
	if !initialResult.result.Handoff.Commit() {
		t.Fatal("initial handoff did not commit")
	}

	if err := initialCall.transport.Close(); err != nil {
		t.Fatal(err)
	}
	firstRecovery := <-daemon.reads
	firstRecovery.transport.recv <- appwire.ResponseMessage(
		firstRecovery.request.ID,
		relaySnapshot("thread-1", "first recovery"),
	)
	firstResync := <-deliveries
	if firstResync.Notification.Method != appwire.NotifyEvenerThreadResync {
		t.Fatalf("first recovery delivery method = %q, want %q", firstResync.Notification.Method, appwire.NotifyEvenerThreadResync)
	}

	lease.session.mu.Lock()
	firstRecoveryEpoch := lease.session.connection.epoch
	lease.session.mu.Unlock()
	lease.session.disconnect(firstRecoveryEpoch)
	firstResync.Acknowledge()

	successor := <-daemon.reads
	successor.transport.recv <- appwire.ResponseMessage(
		successor.request.ID,
		relaySnapshot("thread-1", "successor recovery"),
	)
	successorResync := <-deliveries
	if successorResync.Notification.Method != appwire.NotifyEvenerThreadResync {
		t.Fatalf("successor recovery delivery method = %q, want %q", successorResync.Notification.Method, appwire.NotifyEvenerThreadResync)
	}
	successorResync.Acknowledge()
	successor.transport.recv <- appwire.Message{
		Notification: new(relayDelta("thread-1", "live after successor")),
	}
	live := <-deliveries
	if got := decodeRelayDelta(t, live.Notification); got != "live after successor" {
		t.Fatalf("successor live delta = %q", got)
	}
	live.Acknowledge()
}

// awaitRecoveryLatchRelease blocks until recoverCanonicalFeed has left the
// session, which no frame the replacement connection delivers can prove.
// Resolving the recovery handoff is what queues that connection's first live
// frames, and the loop clears the latch on a later, separate acquisition of
// the session lock -- so a listener holding such a frame is ordered before the
// clear, not after it.
func awaitRecoveryLatchRelease(t *testing.T, session *relaySession) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		session.mu.Lock()
		recovering := session.recovering
		session.mu.Unlock()
		if !recovering {
			return
		}
		select {
		case <-deadline:
			t.Fatal("relay session still marked recovering after replacement feed resumed")
		case <-time.After(time.Millisecond):
		}
	}
}

func decodeRelayDelta(t *testing.T, notification appwire.Notification) string {
	t.Helper()
	var params appwire.OverlayDeltaParams
	if err := json.Unmarshal(notification.Params, &params); err != nil {
		t.Fatalf("decode delta: %v", err)
	}
	return params.Delta
}

// TestRelaySessionCommandReadResyncsListenersOnReplacementConnection (kata
// 8nyk) pins the resync to the RECONNECT rather than to the goroutine that
// usually drives it.
//
// A daemon that exits and is relaunched is a new turn-id generation. Live
// "turn_%d" ids and the transcript's entry-index "turn_%d" ids are one
// namespace with two counters, and only the live one can run ahead: a
// no-active-turn announcement between two real turns mints a turn id that
// never becomes a transcript entry (preTurnAnnouncementTurnID, kata 9ekv), and
// a released turn reservation burns one too. The replacement daemon seeds its
// projector from the transcript (PrepareAppIdentityForRef -> SeedPersistedTurns), so
// its first live turn can carry an id the DEAD generation already published.
// A browser still holding the dead generation's model then takes turn/started
// for a turn it already has, which is the turn-id-uniqueness invariant the
// reducer logs.
//
// The repair for that is the resync this session already publishes when it
// resumes a feed on a replacement connection: the client re-reads and its
// model is replaced. The defect is WHERE that publication lives. Today only
// recoverCanonicalFeed emits it, and recovery is asleep in backoff for up to
// five seconds while a user's send relaunches the daemon and drives a
// command-path read through the very same reconnect -- so the send that
// resumes the feed is exactly the one that skips the resync.
//
// The listener is attached AFTER the drop here so recoverCanonicalFeed never
// starts (it is gated on listeners existing at disconnect). In the live hub
// the fanout listener is attached throughout and recovery merely loses the
// race; removing the goroutine from the test removes the race instead of
// depending on which side of it wins.
func TestRelaySessionCommandReadResyncsListenersOnReplacementConnection(t *testing.T) {
	source, daemon := newRelayTestSource(t, []rendezvous.Entry{relayEntry("thread-1")})
	params := appwire.ThreadReadParams{Ref: "local:thread-1", Subscribe: true}
	lease, err := source.acquireRelaySession(params)
	if err != nil {
		t.Fatalf("AcquireRelaySession: %v", err)
	}
	defer lease.Close()

	// Generation 1: the daemon whose turns the browser is holding.
	read := readRelayAsync(context.Background(), lease, params)
	call := <-daemon.reads
	call.transport.recv <- appwire.ResponseMessage(call.request.ID, relaySnapshot("thread-1", "generation 1"))
	outcome := <-read
	if outcome.err != nil {
		t.Fatalf("first Read: %v", outcome.err)
	}
	if !outcome.result.Handoff.Commit() {
		t.Fatal("first handoff commit lost")
	}

	// The daemon exits.
	session := relaySessionFor(t, source)
	session.mu.Lock()
	epoch := session.connection.epoch
	session.mu.Unlock()
	session.disconnect(epoch)

	// The hub's fanout is delivering to browser subscribers that hydrated from
	// generation 1.
	listenCtx, stopListening := context.WithCancel(t.Context())
	defer stopListening()
	deliveries, err := lease.Listen(listenCtx)
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}

	// The user's send relaunches the daemon and reads through it. That read is
	// what puts generation 2's frames on the feed.
	replacementRead := readRelayAsync(context.Background(), lease, params)
	replacementCall := <-daemon.reads
	replacementCall.transport.recv <- appwire.Message{
		Notification: new(relayDelta("thread-1", "generation 2")),
	}
	replacementCall.transport.recv <- appwire.ResponseMessage(
		replacementCall.request.ID,
		relaySnapshot("thread-1", "generation 2"),
	)

	first := <-deliveries
	if first.Notification.Method != appwire.NotifyEvenerThreadResync {
		t.Fatalf("first delivery after the replacement connection = %q, want %q -- generation 2's frames reached a listener still holding generation 1's model",
			first.Notification.Method, appwire.NotifyEvenerThreadResync)
	}
	first.Acknowledge()

	second := <-deliveries
	if got := decodeRelayDelta(t, second.Notification); got != "generation 2" {
		t.Fatalf("delivery after the resync = %q, want the replacement connection's own frame", got)
	}
	second.Acknowledge()

	replacementOutcome := <-replacementRead
	if replacementOutcome.err != nil {
		t.Fatalf("replacement Read: %v", replacementOutcome.err)
	}
	if !replacementOutcome.result.Handoff.Commit() {
		t.Fatal("replacement handoff commit lost")
	}
}

// A daemon that exits for good never reconnects, so the resync a reconnect
// would carry never comes. Its last frames, if still unpublished when its
// socket closed, were revoked with the epoch (the contract
// TestRelaySessionStaleEpochNotificationCannotPublish pins), so a listener is
// left holding the state from before the exit with nothing on the way to
// correct it: a web pane keeps reading "Message the agent…" on a session
// whose daemon is gone (issue #1318). The roster sees the daemon go and the
// source announces it to the daemon's relay session, which owes the listener
// the re-read instruction.
func TestRelaySessionDaemonGoneTellsListenersToReread(t *testing.T) {
	listing, leaveRoster := rosterListing([]rendezvous.Entry{relayEntry("thread-1")})
	source, daemon := newRelayTestSourceListing(t, listing)
	_, deliveries, call := openCommittedRelay(t, source, daemon, "thread-1")

	// The daemon exits: its rendezvous entry goes, its socket closes, and the
	// roster (here, the test) announces it.
	leaveRoster()
	if err := call.transport.Close(); err != nil {
		t.Fatal(err)
	}
	source.AnnounceDaemonGone(relayEntry("thread-1"), "thread-1")

	select {
	case delivery := <-deliveries:
		expectDaemonGoneResync(t, delivery)
		delivery.Acknowledge()
	case <-time.After(5 * time.Second):
		t.Fatal("no resync reached the listener after the daemon exited for good")
	}
	if dials := daemon.dials.Load(); dials != 1 {
		t.Fatalf("dials = %d, want 1: a daemon that left the roster is not dialled", dials)
	}
}

func TestRelaySessionDaemonGoneResyncReachesListener(t *testing.T) {
	for _, tc := range []struct {
		name     string
		threadID string
		legacy   bool
	}{
		{name: "session entry", threadID: "thread-1"},
		{name: "legacy entry through resolved session", threadID: "resolved", legacy: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var (
				source      *LocalDaemonSource
				daemon      *relayTestDaemon
				announced   rendezvous.Entry
				leaveRoster func()
			)
			if tc.legacy {
				// A legacy rendezvous entry names no session; the probe resolved
				// one, and the relay session was keyed by it. The departure
				// announcement must use that resolved id, or it never finds the
				// relay session to tell.
				announced = rendezvous.Entry{Protocol: appwire.ProtocolVersion, Endpoint: "ws://thread-1", SourceID: "local", ThreadID: "thread-1"}
				daemon = &relayTestDaemon{reads: make(chan relayReadCall, 16)}
				var listing func() []LocalDaemonEntry
				listing, leaveRoster = rosterListing([]LocalDaemonEntry{{Entry: announced, SessionID: tc.threadID}})
				source = NewLocalDaemonSourceWithEntries("local", listing, nil)
				source.dial = relayTestDial(daemon)
			} else {
				announced = relayEntry("thread-1")
				var listing func() []rendezvous.Entry
				listing, leaveRoster = rosterListing([]rendezvous.Entry{announced})
				source, daemon = newRelayTestSourceListing(t, listing)
			}
			_, deliveries, call := openCommittedRelay(t, source, daemon, tc.threadID)
			leaveRoster()
			if err := call.transport.Close(); err != nil {
				t.Fatal(err)
			}
			source.AnnounceDaemonGone(announced, tc.threadID)

			select {
			case delivery := <-deliveries:
				expectDaemonGoneResync(t, delivery)
				delivery.Acknowledge()
			case <-time.After(5 * time.Second):
				t.Fatal("no resync reached the listener after the daemon exited for good")
			}
			if dials := daemon.dials.Load(); dials != 1 {
				t.Fatalf("dials = %d, want 1: a daemon that left the roster is not dialled", dials)
			}
		})
	}
}

// expectDaemonGoneResync asserts the re-read instruction recovery publishes
// for a daemon that is gone: a resync that names no ref, marked as the relay's
// own so the hub fans it out to every route this session serves (a read-only
// child alias shares the root's relay session) and stamps each route's own
// identity in - a marking no daemon frame can carry, malformed or not.
func expectDaemonGoneResync(t *testing.T, delivery RelayDelivery) {
	t.Helper()
	if !delivery.DaemonGone {
		t.Fatalf("daemon-gone resync is not marked as the relay's own: %+v", delivery.Notification)
	}
	notification := delivery.Notification
	if notification.Method != appwire.NotifyEvenerThreadResync {
		t.Fatalf("delivery = %+v, want resync", notification)
	}
	var params map[string]any
	if err := json.Unmarshal(notification.Params, &params); err != nil {
		t.Fatalf("resync params: %v", err)
	}
	if _, targeted := params["ref"]; targeted {
		t.Fatalf("daemon-gone resync names ref %v; it must be untargeted so every route hears it", params["ref"])
	}
	if _, targeted := params["threadId"]; targeted {
		t.Fatalf("daemon-gone resync names threadId %v; it must be untargeted so every route hears it", params["threadId"])
	}
}

// Recovery keeps retrying after the daemon is gone (it may come back), and
// every attempt advances the publication epoch, which revokes whatever is
// still queued - a queued daemon-gone resync included, when the listener is
// busy. The resync is the one thing that must survive that: it is published
// outside the revocable epoch.
func TestRelaySessionDaemonGoneResyncSurvivesTheNextReconnectAttempt(t *testing.T) {
	listing, leaveRoster := rosterListing([]rendezvous.Entry{relayEntry("thread-1")})
	source, daemon := newRelayTestSourceListing(t, listing)
	_, deliveries, call := openCommittedRelay(t, source, daemon, "thread-1")
	session := relaySessionFor(t, source)

	// A delivery the listener has not acknowledged holds the publisher, so
	// the resync queued behind it is still waiting when the epoch moves.
	observeRelayFrame(t, session, relayDelta("thread-1", "barrier"))
	barrier := <-deliveries
	if got := decodeRelayDelta(t, barrier.Notification); got != "barrier" {
		t.Fatalf("barrier delivery = %q, want barrier", got)
	}
	leaveRoster()
	if err := call.transport.Close(); err != nil {
		t.Fatal(err)
	}
	// The roster announces the daemon gone while the publisher is still held,
	// then a reconnect attempt does what it does: advance the epoch, revoking
	// the current publication fence.
	source.AnnounceDaemonGone(relayEntry("thread-1"), "thread-1")
	session.mu.Lock()
	session.advanceEpochLocked()
	session.mu.Unlock()
	barrier.Acknowledge()

	select {
	case delivery := <-deliveries:
		expectDaemonGoneResync(t, delivery)
		delivery.Acknowledge()
	case <-time.After(5 * time.Second):
		t.Fatal("the daemon-gone resync was revoked with the epoch and never re-sent")
	}
}

// openCommittedRelay subscribes to threadID through source: it acquires the
// relay lease, listens, answers the daemon's read with a snapshot and commits
// the handoff, and returns the lease, the listener's deliveries and the
// daemon-side call whose transport the test can close to end the connection.
func openCommittedRelay(t *testing.T, source *LocalDaemonSource, daemon *relayTestDaemon, threadID string) (*relaySessionLease, <-chan RelayDelivery, relayReadCall) {
	t.Helper()
	params := appwire.ThreadReadParams{Ref: "local:" + threadID, Subscribe: true}
	leaseValue, err := source.acquireRelaySession(params)
	if err != nil {
		t.Fatal(err)
	}
	lease := leaseValue.(*relaySessionLease)
	t.Cleanup(lease.Close)
	deliveries, err := lease.Listen(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	read := readRelayAsync(context.Background(), lease, params)
	call := <-daemon.reads
	call.transport.recv <- appwire.ResponseMessage(call.request.ID, relaySnapshot(threadID, "snapshot"))
	result := <-read
	if result.err != nil {
		t.Fatal(result.err)
	}
	if !result.result.Handoff.Commit() {
		t.Fatal("initial handoff did not commit")
	}
	return lease, deliveries, call
}

// A legacy rendezvous entry names no session; the probe resolved one, and the
// relay session was keyed by it. The departure announcement must use that
// resolved id, or it never finds the relay session to tell.
func TestRelaySessionDaemonGoneReachesALegacyEntryThroughItsResolvedSession(t *testing.T) {
	legacy := rendezvous.Entry{Protocol: appwire.ProtocolVersion, Endpoint: "ws://thread-1", SourceID: "local", ThreadID: "thread-1"}
	daemon := &relayTestDaemon{reads: make(chan relayReadCall, 16)}
	listing, leaveRoster := rosterListing([]LocalDaemonEntry{{Entry: legacy, SessionID: "resolved"}})
	source := NewLocalDaemonSourceWithEntries("local", listing, nil)
	source.dial = relayTestDial(daemon)
	_, deliveries, call := openCommittedRelay(t, source, daemon, "resolved")

	// The daemon exits and the roster announces it by the session it resolved.
	leaveRoster()
	if err := call.transport.Close(); err != nil {
		t.Fatal(err)
	}
	source.AnnounceDaemonGone(legacy, "resolved")
	select {
	case delivery := <-deliveries:
		expectDaemonGoneResync(t, delivery)
		delivery.Acknowledge()
	case <-time.After(5 * time.Second):
		t.Fatal("the legacy entry's subscriber was never told the daemon is gone")
	}
	if dials := daemon.dials.Load(); dials != 1 {
		t.Fatalf("dials = %d, want 1: a daemon that left the roster is not dialled", dials)
	}
}
