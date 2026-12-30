package appsource

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/appserver"
)

// ObserveRelayCaptureAppend, when non-nil, runs after a notification has been
// appended to a read's open capture. It is a test-only delivery barrier:
// writing a frame to a transport proves nothing about when, or whether, the
// session consumed it, so a test that must interrupt a read with a
// notification provably pending waits here instead. Production never assigns
// it; each append pays one atomic load and a nil check.
var ObserveRelayCaptureAppend atomic.Pointer[func(appwire.Notification)]

type relaySessionConnect func(context.Context, uint64, func(uint64, appwire.Message, error)) (*appwire.Client, appwire.Transport, error)

type relaySession struct {
	ctx     context.Context
	cancel  context.CancelFunc
	connect relaySessionConnect
	onIdle  func(*relaySession)

	commandGate chan struct{}
	publishWake chan struct{}
	publishMu   sync.Mutex
	publishJobs []relayPublishJob
	// publishBoundary makes epoch revocation and the handoff of a queued
	// notification one linearizable operation. A publisher may block on the
	// listener's private channel while holding the read side, but never while
	// waiting for downstream acknowledgement. Revocation closes the epoch's
	// fence before taking the write side so a blocked send can be interrupted
	// without allowing a revoked epoch to enter a listener after replacement.
	publishBoundary          sync.RWMutex
	publishEntryHook         func()
	invalidateConnectionHook func(*relaySession)
	publicationEpoch         uint64
	publicationFence         *relayPublicationFence

	mu             sync.Mutex
	epoch          uint64
	connection     *relayConnection
	capture        *relayCapture
	nextGeneration uint64
	nextLease      uint64
	nextListener   uint64
	leases         map[uint64]*relaySessionLease
	listeners      map[uint64]*relayListener
	commandOwners  int
	readParams     appwire.ThreadReadParams
	recovering     bool
	// resyncPending records that the feed listeners are on was interrupted and
	// has not yet been resumed. The next connection this session installs
	// publishes one evener/thread/resync ahead of anything that connection
	// produces, whichever caller drove the reconnect (kata 8nyk).
	resyncPending bool
	// connectionEnded wakes a recovery pass that backs off: the connection it
	// waits to ask again is gone.
	connectionEnded chan struct{}
	closed          bool
}

type relayConnection struct {
	epoch        uint64
	client       *appwire.Client
	transport    appwire.Transport
	disconnected bool
}

// relayCapture classifies frames around the exact upstream response marker.
// Existing listeners must acknowledge every pre-cut delivery before Read can
// return; post-cut frames remain private until the downstream handoff resolves.
type relayCapture struct {
	epoch           uint64
	generation      uint64
	prepared        bool
	routesPublished bool
	cutSeen         bool
	beforeCut       []appwire.Notification
	afterCut        []appwire.Notification
	flushed         chan struct{}
	release         sync.Once
}

type relayPublishJob struct {
	epoch         uint64
	fence         *relayPublicationFence
	notifications []appwire.Notification
	done          chan struct{}
	// daemonGone marks the relay's own daemon-gone announcement; it reaches
	// listeners as RelayDelivery.DaemonGone.
	daemonGone bool
}

type relayPublicationFence struct {
	revoked chan struct{}
}

type relayDeliveryWait struct {
	ack          <-chan struct{}
	listenerDone <-chan struct{}
	listenerCtx  <-chan struct{}
}

type relayListener struct {
	id      uint64
	leaseID uint64
	ctx     context.Context
	in      chan RelayDelivery
	out     chan RelayDelivery
	done    chan struct{}
	stop    sync.Once
}

type relaySessionLease struct {
	session *relaySession
	id      uint64
	once    sync.Once
	// subscribedRefs records the params of every read that asked the daemon
	// to subscribe one delivery target. Recovery re-subscribes the canonical feed only
	// while some live lease holds demand, and releasing the last demanding
	// lease withdraws the subscription: a binding-retention lease that never
	// asked must not keep the daemon counting a consumer that either left
	// or never existed. The params are kept, not just the ref, because
	// recovery must re-issue each demanded read; the last reader's params
	// alone cannot rebuild a subscription a later snapshot read overwrote.
	// Guarded by session.mu.
	subscribedRefs map[string]relaySubscriptionDemand
}

// relaySubscriptionDemand is one live lease's subscription to one canonical
// delivery target. WireRef is the exact ref the daemon was asked to subscribe,
// retained for withdrawal because an alias and the canonical root can name the
// same subscription. Params is the replayable read, canonicalized on success.
type relaySubscriptionDemand struct {
	Key     string
	WireRef string
	Params  appwire.ThreadReadParams
}

func (d relaySubscriptionDemand) unsubscribeParams() appwire.ThreadUnsubscribeParams {
	if d.WireRef != "" {
		return appwire.ThreadUnsubscribeParams{Ref: d.WireRef}
	}
	return appwire.ThreadUnsubscribeParams{ThreadID: d.Params.ThreadID}
}

type relayHandoff struct {
	session    *relaySession
	epoch      uint64
	generation uint64
	// resynced marks a read that announced the pending resync of its
	// connection, under the ref it read.
	resynced bool
	mu       sync.Mutex
	prepared bool
	terminal bool
}

func newRelaySession(connect relaySessionConnect, onIdle func(*relaySession)) *relaySession {
	ctx, cancel := context.WithCancel(context.Background())
	session := &relaySession{
		ctx:              ctx,
		cancel:           cancel,
		connect:          connect,
		onIdle:           onIdle,
		commandGate:      make(chan struct{}, 1),
		publishWake:      make(chan struct{}, 1),
		connectionEnded:  make(chan struct{}, 1),
		leases:           map[uint64]*relaySessionLease{},
		listeners:        map[uint64]*relayListener{},
		publicationFence: &relayPublicationFence{revoked: make(chan struct{})},
	}
	session.commandGate <- struct{}{}
	go session.publishLoop()
	return session
}

func (s *relaySession) acquire() *relaySessionLease {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.nextLease++
	lease := &relaySessionLease{session: s, id: s.nextLease}
	s.leases[lease.id] = lease
	return lease
}

func (l *relaySessionLease) Read(ctx context.Context, params appwire.ThreadReadParams) (RelayReadResult, error) {
	if l == nil || l.session == nil {
		return RelayReadResult{}, appwire.SessionUnavailable("relay session is unavailable")
	}
	return l.session.read(ctx, l, params)
}

func (l *relaySessionLease) ReadWithRoutePublication(
	ctx context.Context,
	params appwire.ThreadReadParams,
	routes *RelayRoutePublication,
) (RelayReadResult, error) {
	if l == nil || l.session == nil {
		return RelayReadResult{}, appwire.SessionUnavailable("relay session is unavailable")
	}
	return l.session.readWithRoutePublication(ctx, l, params, routes)
}

func (l *relaySessionLease) Listen(ctx context.Context) (<-chan RelayDelivery, error) {
	if l == nil || l.session == nil {
		return nil, appwire.SessionUnavailable("relay session is unavailable")
	}
	return l.session.listen(ctx, l.id)
}

// SessionToolsSupported reports the feature negotiated on the current serving
// daemon connection. known is false until a connection has been established.
func (s *relaySession) SessionToolsSupported() (supported, known bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.connection == nil || s.connection.disconnected {
		return false, false
	}
	return s.connection.client.Features().SessionTools, true
}

// connectionEpochLive reports whether epoch still names the relay's connected
// daemon link. The daemon cancels a session-tools binding when its connection
// closes, so a binding cached under a dead epoch must not vouch for Manager
// input: only the connected epoch's binding is still honored.
func (s *relaySession) connectionEpochLive(epoch uint64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.connection != nil && s.connection.epoch == epoch && !s.connection.disconnected
}

func (l *relaySessionLease) Close() {
	if l == nil || l.session == nil {
		return
	}
	l.once.Do(func() {
		l.session.releaseLease(l.id)
	})
}

func (s *relaySession) listen(ctx context.Context, leaseID uint64) (<-chan RelayDelivery, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	if s.closed || s.leases[leaseID] == nil {
		s.mu.Unlock()
		return nil, appwire.SessionUnavailable("relay session is unavailable")
	}
	s.nextListener++
	listener := &relayListener{
		id:      s.nextListener,
		leaseID: leaseID,
		ctx:     ctx,
		in:      make(chan RelayDelivery),
		out:     make(chan RelayDelivery),
		done:    make(chan struct{}),
	}
	s.listeners[listener.id] = listener
	s.mu.Unlock()
	go listener.forward()
	context.AfterFunc(ctx, func() {
		s.removeListener(listener.id)
	})
	return listener.out, nil
}

func (l *relayListener) forward() {
	// This goroutine is the sole closer of out. Publishers use the private in
	// channel and done signal, so cancellation cannot race a send with close.
	defer close(l.out)
	for {
		select {
		case <-l.done:
			return
		case <-l.ctx.Done():
			return
		case delivery := <-l.in:
			select {
			case l.out <- delivery:
			case <-l.done:
				return
			case <-l.ctx.Done():
				return
			}
		}
	}
}

func (l *relayListener) close() {
	l.stop.Do(func() {
		close(l.done)
	})
}

func (s *relaySession) read(ctx context.Context, lease *relaySessionLease, params appwire.ThreadReadParams) (RelayReadResult, error) {
	return s.readWithRoutePublication(ctx, lease, params, nil)
}

type relayDemandRollback struct {
	lease             *relaySessionLease
	provisionalKey    string
	provisional       relaySubscriptionDemand
	provisionalBefore relaySubscriptionDemand
	hadProvisional    bool
	canonicalKey      string
	canonicalBefore   relaySubscriptionDemand
	hadCanonical      bool
	recorded          bool
}

// runDemandRollback restores exactly the subscription state the failed read
// displaced. A demand another live lease also holds is never withdrawn.
func (s *relaySession) runDemandRollback(rollback relayDemandRollback) {
	if rollback.lease == nil || rollback.provisionalKey == "" {
		return
	}
	s.mu.Lock()
	if rollback.recorded && rollback.canonicalKey != rollback.provisionalKey {
		if rollback.hadCanonical {
			rollback.lease.subscribedRefs[rollback.canonicalKey] = rollback.canonicalBefore
		} else {
			delete(rollback.lease.subscribedRefs, rollback.canonicalKey)
		}
	}
	if rollback.hadProvisional {
		rollback.lease.subscribedRefs[rollback.provisionalKey] = rollback.provisionalBefore
	} else {
		delete(rollback.lease.subscribedRefs, rollback.provisionalKey)
	}
	withdraw := !rollback.hadProvisional &&
		(!rollback.recorded || rollback.canonicalKey == rollback.provisionalKey || !rollback.hadCanonical)
	if withdraw {
		if s.refDemandedLocked(rollback.provisional.Key) ||
			s.wireDemandedLocked(rollback.provisional.WireRef, rollback.provisional.Params.ThreadID) {
			withdraw = false
		}
	}
	if withdraw {
		for _, other := range s.leases {
			if other != rollback.lease && len(other.subscribedRefs) != 0 {
				// Relay leases in one session address the same root thread
				// family; an alias withdrawal could drop the root family's
				// subscription another lease still holds.
				withdraw = false
				break
			}
		}
	}
	demand := rollback.provisional
	s.mu.Unlock()
	if withdraw {
		go s.dropOrphanedSubscriptions([]relaySubscriptionDemand{demand})
	}
}

// relayWireRef is the exact ref selector sent to the daemon. An empty value
// means the read addressed the target by ThreadID.
func relayWireRef(params appwire.ThreadReadParams) string {
	return strings.TrimSpace(params.Ref)
}

// relayDemandKey is the provisional delivery key before a response names the
// canonical target: the wire ref, else the bare thread id.
func relayDemandKey(params appwire.ThreadReadParams) string {
	if ref := strings.TrimSpace(params.Ref); ref != "" {
		return ref
	}
	if threadID := strings.TrimSpace(params.ThreadID); threadID != "" {
		return "thread:" + threadID
	}
	return ""
}

// relayCanonicalDeliveryKey resolves the target a subscription actually
// covers. A root read is delivered by its stable workspace ref, whatever
// alias addressed it; a descendant is delivered by its bare instance id and
// must keep the wire ref recovery used.
func relayCanonicalDeliveryKey(params appwire.ThreadReadParams, response appwire.ThreadReadResponse) (string, appwire.ThreadReadParams) {
	replay := params
	thread := response.Thread
	if thread.Evener.Kind == "subagent" {
		key := strings.TrimSpace(thread.ID)
		if key == "" {
			key = strings.TrimSpace(params.ThreadID)
		}
		if key == "" && params.Ref != "" {
			if ref, err := appwire.ParseRef(params.Ref); err == nil {
				key = ref.ThreadID
			}
		}
		return key, replay
	}
	if ref := strings.TrimSpace(thread.Evener.Ref); ref != "" {
		replay.Ref = ref
		replay.ThreadID = ""
		return ref, replay
	}
	return relayDemandKey(params), replay
}

// relayMetadataReadParams builds the metadata-only read recovery issues for one
// target: its selector and subscribe decision, with every content selector left
// zero, so recovery re-establishes a subscription without replaying a window.
func relayMetadataReadParams(params appwire.ThreadReadParams) appwire.ThreadReadParams {
	return appwire.ThreadReadParams{
		Ref:       params.Ref,
		ThreadID:  params.ThreadID,
		Subscribe: params.Subscribe,
	}
}

func sameRelayTarget(a, b appwire.ThreadReadParams) bool {
	return strings.TrimSpace(a.Ref) == strings.TrimSpace(b.Ref) &&
		strings.TrimSpace(a.ThreadID) == strings.TrimSpace(b.ThreadID)
}

func (s *relaySession) readWithRoutePublication(
	ctx context.Context,
	lease *relaySessionLease,
	params appwire.ThreadReadParams,
	routes *RelayRoutePublication,
) (RelayReadResult, error) {
	select {
	case <-ctx.Done():
		return RelayReadResult{}, ctx.Err()
	case <-s.ctx.Done():
		return RelayReadResult{}, appwire.SessionUnavailable("relay session is closed")
	case <-s.commandGate:
	}
	if err := ctx.Err(); err != nil {
		s.commandGate <- struct{}{}
		return RelayReadResult{}, err
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		s.releaseCommand()
		return RelayReadResult{}, appwire.SessionUnavailable("relay session is closed")
	}
	s.commandOwners++
	if lease == nil && params.Subscribe {
		// A recovery read re-subscribes on behalf of the leases that demanded
		// the target when the recovery plan was built. A demanding lease can
		// release while an earlier plan read holds the command gate: the
		// release queues an orphaned-subscription withdrawal on this gate, but
		// replaying the plan's stale Subscribe would re-create the
		// subscription after the withdrawal ran, and nothing would withdraw it
		// again: the daemon would count a consumer that left forever.
		// Recompute demand here, under the gate, so a released target is read
		// without re-subscribing it; a lease that releases after this point
		// queues a withdrawal behind this read that still covers it.
		params.Subscribe = s.recoveryRefDemandedLocked(params.Ref, params.ThreadID)
	}
	s.mu.Unlock()

	connection, err := s.ensureConnection(ctx)
	if err != nil {
		// The read failed with no connection to describe, so nothing has
		// recorded the target recovery must resume: a dial that failed and a
		// connection revoked before it was installed both land here, and
		// without this record recovery plans nothing and never redials.
		s.mu.Lock()
		spawn := s.recordRecoveryTargetLocked(params)
		s.mu.Unlock()
		s.releaseCommand()
		if spawn {
			go s.recoverCanonicalFeed()
		}
		return RelayReadResult{}, err
	}
	features := connection.client.Features()
	if outlineUnsupportedForPeer(features, params.ItemsView) {
		s.releaseCommand()
		return RelayReadResult{}, appwire.OutlineUnsupported()
	}
	params.ItemLimit = clampLegacyItemLimit(features, params.ItemLimit)

	rollback := relayDemandRollback{lease: lease}
	s.mu.Lock()
	if s.closed || s.connection != connection || (lease != nil && s.leases[lease.id] != lease) {
		// The connection is already gone, before an accepted read could record
		// its target: keep the target so recovery redials it.
		spawn := s.recordRecoveryTargetLocked(params)
		s.mu.Unlock()
		s.releaseCommand()
		if spawn {
			go s.recoverCanonicalFeed()
		}
		return RelayReadResult{}, appwire.SessionUnavailable("relay session is closed")
	}
	if lease != nil && params.Subscribe {
		rollback.provisionalKey = relayDemandKey(params)
		rollback.provisional = relaySubscriptionDemand{Key: rollback.provisionalKey, WireRef: relayWireRef(params), Params: params}
		if lease.subscribedRefs == nil {
			lease.subscribedRefs = map[string]relaySubscriptionDemand{}
		}
		rollback.provisionalBefore, rollback.hadProvisional = lease.subscribedRefs[rollback.provisionalKey]
		lease.subscribedRefs[rollback.provisionalKey] = rollback.provisional
	}
	s.readParams = params
	s.mu.Unlock()

	resynced := s.publishPendingResync(params)

	s.mu.Lock()
	s.nextGeneration++
	capture := &relayCapture{
		epoch:      connection.epoch,
		generation: s.nextGeneration,
		flushed:    make(chan struct{}),
	}
	s.capture = capture
	s.mu.Unlock()

	// Both routing callbacks run outside the source lock. A panicking owner
	// must still release the capture and serialized command for later reads.
	defer func() {
		if recovered := recover(); recovered != nil {
			s.cancelCapture(capture)
			panic(recovered)
		}
	}()
	if routes != nil && routes.Begin != nil {
		routes.Begin()
	}
	// The caller owns the subscription, not the relay: consumers (the hub's
	// relayed thread/read, every SubscribeThread) pass Subscribe true, while
	// a binding-retention read passes false so an unwatched session does not
	// count a subscriber that cannot answer its approval cards. Recovery
	// derives its own demand from the leases rather than these params.
	appserver.MarkSlowRead(ctx, "daemon", appwire.Ref{})
	response, err := readThreadWindowTransfer(ctx, connection.client, params)
	appserver.MarkSlowRead(ctx, "hub", appwire.Ref{})
	if err != nil {
		s.runDemandRollback(rollback)
		s.cancelCapture(capture)
		if callerErr := ctx.Err(); callerErr != nil {
			return RelayReadResult{}, callerErr
		}
		return RelayReadResult{}, localDaemonSubscribeReadError(err)
	}
	canonical, replay := relayCanonicalDeliveryKey(params, response)
	s.mu.Lock()
	if s.closed || s.connection != connection || (lease != nil && s.leases[lease.id] != lease) {
		s.mu.Unlock()
		s.runDemandRollback(rollback)
		s.cancelCapture(capture)
		return RelayReadResult{}, appwire.RetryableSessionUnavailable("relay connection ended before route publication")
	}
	if lease != nil && params.Subscribe {
		if canonical != rollback.provisionalKey {
			delete(lease.subscribedRefs, rollback.provisionalKey)
		}
		rollback.canonicalKey = canonical
		rollback.canonicalBefore, rollback.hadCanonical = lease.subscribedRefs[canonical]
		lease.subscribedRefs[canonical] = relaySubscriptionDemand{Key: canonical, WireRef: relayWireRef(params), Params: replay}
		rollback.recorded = true
	}
	s.readParams = replay
	s.mu.Unlock()
	if routes != nil && routes.Publish != nil {
		s.mu.Lock()
		valid := !s.closed && s.capture == capture && s.connection == connection && capture.cutSeen
		if valid {
			// Once routing publication starts, disconnect preserves this capture
			// exactly as Prepare does. The already-materialized response and every
			// pre-cut delivery still complete their acknowledgement barrier before
			// Read returns; a disconnected handoff is rejected by Prepare later.
			capture.routesPublished = true
		}
		s.mu.Unlock()
		if !valid {
			s.runDemandRollback(rollback)
			s.cancelCapture(capture)
			return RelayReadResult{}, appwire.RetryableSessionUnavailable("relay connection ended before route publication")
		}
		publicationErr := routes.Publish(ctx, response.Thread)
		if publicationErr != nil {
			s.runDemandRollback(rollback)
			s.cancelCapture(capture)
			return RelayReadResult{}, publicationErr
		}
	}

	select {
	case <-capture.flushed:
	case <-ctx.Done():
		s.runDemandRollback(rollback)
		s.cancelCapture(capture)
		return RelayReadResult{}, ctx.Err()
	case <-s.ctx.Done():
		s.runDemandRollback(rollback)
		s.cancelCapture(capture)
		return RelayReadResult{}, appwire.SessionUnavailable("relay session is closed")
	}

	s.mu.Lock()
	valid := !s.closed && s.capture == capture && s.connection == connection && capture.cutSeen
	s.mu.Unlock()
	if !valid {
		s.runDemandRollback(rollback)
		s.cancelCapture(capture)
		return RelayReadResult{}, appwire.RetryableSessionUnavailable("relay connection ended during thread rejoin")
	}

	return RelayReadResult{
		Response: response,
		Handoff: &relayHandoff{
			session:    s,
			epoch:      capture.epoch,
			generation: capture.generation,
			resynced:   resynced,
		},
	}, nil
}

func (s *relaySession) ensureConnection(ctx context.Context) (*relayConnection, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	if connection := s.connection; connection != nil && !connection.disconnected {
		s.mu.Unlock()
		return connection, nil
	}
	s.advanceEpochLocked()
	epoch := s.epoch
	s.mu.Unlock()

	connectionCtx, cancelConnection := context.WithCancel(s.ctx)
	stopCallerCancellation := context.AfterFunc(ctx, cancelConnection)
	client, transport, err := s.connect(connectionCtx, epoch, s.observe)
	if err != nil {
		cancelConnection()
		if callerErr := ctx.Err(); callerErr != nil {
			return nil, callerErr
		}
		return nil, err
	}
	if !stopCallerCancellation() {
		_ = transport.Close()
		return nil, ctx.Err()
	}
	connection := &relayConnection{epoch: epoch, client: client, transport: transport}

	s.mu.Lock()
	if s.closed || s.epoch != epoch || s.connection != nil {
		s.mu.Unlock()
		_ = transport.Close()
		return nil, appwire.RetryableSessionUnavailable("relay connection was superseded")
	}
	s.connection = connection
	s.mu.Unlock()
	return connection, nil
}

func (s *relaySession) observe(epoch uint64, message appwire.Message, recvErr error) {
	if recvErr != nil {
		s.disconnect(epoch)
		return
	}

	s.mu.Lock()
	if s.closed || s.connection == nil || s.connection.epoch != epoch || s.connection.disconnected {
		s.mu.Unlock()
		return
	}
	capture := s.capture
	var captured *appwire.Notification
	switch {
	case message.Notification != nil:
		notification := *message.Notification
		if capture == nil {
			s.queuePublishLocked(epoch, []appwire.Notification{notification}, nil)
		} else if capture.epoch != epoch {
			// A revoked epoch never contributes to the current feed.
		} else if capture.cutSeen {
			capture.afterCut = append(capture.afterCut, notification)
			captured = &notification
		} else {
			capture.beforeCut = append(capture.beforeCut, notification)
			captured = &notification
		}
	case (message.Response != nil || message.Error != nil) && capture != nil && capture.epoch == epoch && !capture.cutSeen:
		// The ordered client invokes this synchronously before waking the
		// request waiter, so later frames cannot cross this source cut. The
		// empty job is also a FIFO barrier for notifications accepted before
		// this capture was installed.
		capture.cutSeen = true
		s.queuePublishLocked(capture.epoch, capture.beforeCut, capture.flushed)
		capture.beforeCut = nil
	}
	s.mu.Unlock()
	if captured != nil {
		if observe := ObserveRelayCaptureAppend.Load(); observe != nil {
			(*observe)(*captured)
		}
	}
}

func (s *relaySession) disconnect(epoch uint64) {
	s.mu.Lock()
	if s.closed || s.epoch != epoch {
		s.mu.Unlock()
		return
	}
	if s.connection == nil {
		// Revoke a connection attempt whose receive loop ended before the
		// initialized client could be installed.
		s.advanceEpochLocked()
		s.mu.Unlock()
		return
	}
	if s.connection.epoch != epoch {
		s.mu.Unlock()
		return
	}
	connection := s.connection
	capture := s.capture
	// Whatever listeners have seen so far belongs to the daemon behind this
	// connection. A replacement daemon is a new turn-id generation, so the
	// feed cannot resume against that state without a re-read first.
	s.resyncPending = true
	select {
	case s.connectionEnded <- struct{}{}:
	default:
	}
	if capture != nil && capture.epoch == epoch && (capture.prepared || capture.routesPublished) {
		connection.disconnected = true
		s.mu.Unlock()
		_ = connection.transport.Close()
		return
	}
	s.connection = nil
	s.advanceEpochLocked()
	if capture != nil && capture.epoch == epoch {
		s.capture = nil
		capture.release.Do(func() {
			if !capture.cutSeen {
				close(capture.flushed)
			}
			s.commandOwners--
			s.commandGate <- struct{}{}
		})
	}
	startRecovery := len(s.listeners) > 0 && s.claimRecoveryLocked()
	s.mu.Unlock()
	_ = connection.transport.Close()
	s.maybeIdle()
	if startRecovery {
		go s.recoverCanonicalFeed()
	}
}

// invalidateConnection drops the current daemon link so the next command
// redials through the source's current roster route. It is the transport-loss
// path: listeners get the pending resync and recovery, and an in-flight
// capture is revoked. A relay session is keyed by the canonical ref, so a
// replacement daemon reuses the same session and must not inherit the
// superseded daemon's socket.
func (s *relaySession) invalidateConnection() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	connection := s.connection
	if connection == nil {
		// Advance the epoch under this lock. A dial that resolved the
		// pre-replacement route installs under the same lock, so it observes
		// the revocation and cannot leave a stale connection installed.
		s.advanceEpochLocked()
	}
	s.mu.Unlock()
	if hook := s.invalidateConnectionHook; hook != nil {
		hook(s)
	}
	if connection != nil {
		s.disconnect(connection.epoch)
	}
}

// publishPendingResync tells listeners to re-read once, before any frame from
// the connection that just replaced an interrupted one reaches them.
//
// It lives on the read path rather than in recoverCanonicalFeed because the
// reconnect is what invalidates a listener's state, and recovery is not the
// only caller that performs one. A user's send relaunches an exited daemon and
// reads through it (hub startTurn -> prepareRelay -> readThread), which
// resumes the feed on a brand-new daemon generation while recovery is still
// asleep in backoff -- so the resync has to be attached to the reconnect
// itself or that send delivers the new generation's turn ids into a model
// still holding the old generation's (kata 8nyk).
//
// The publish is queued, not awaited: publishLoop is FIFO and this job is
// enqueued before the read that follows can produce one, so ordering holds
// without blocking the command gate on listener acknowledgement. It reports
// whether this read was the one that announced.
func (s *relaySession) publishPendingResync(params appwire.ThreadReadParams) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.resyncPending || s.closed {
		return false
	}
	s.resyncPending = false
	s.queueResyncLocked(params)
	return true
}

// publishDaemonGoneResync tells listeners to re-read: the roster has seen
// the daemon this session relayed leave for good. A disconnect revokes
// whatever the daemon said last and was still unpublished (its own close
// frame included), counting on the reconnect to carry the resync - and a
// daemon that exited never reconnects, so without this the listener keeps the
// state from before the exit indefinitely. The pending resync is left armed:
// a daemon that comes back is a new generation and still owes its own re-read.
//
// The job is queued with no epoch and no fence, so it is not revoked by the
// epoch advance a later reconnect attempt makes: recovery keeps trying after
// the announcement, and a listener busy with an earlier delivery would
// otherwise lose the one instruction that tells it the daemon is gone. That
// is safe where a daemon frame would not be: this frame belongs to no daemon
// generation, and being re-read late costs one extra read.
func (s *relaySession) publishDaemonGoneResync() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.enqueuePublishJob(relayPublishJob{notifications: []appwire.Notification{DaemonGoneResync()}, daemonGone: true})
	s.mu.Unlock()
}

// DaemonGoneResync is the re-read instruction recovery publishes once the
// daemon a session relayed has left the roster for good. It names no ref: a
// read-only child alias shares the root's relay session, and nothing else will
// ever tell that subscriber its daemon is gone, so the hub's relay fans this
// out to every route it serves and stamps each route's own identity in. The
// delivery is marked DaemonGone; the hub keys the fan-out on that mark, not
// on the absent ref, which a malformed daemon frame could share.
func DaemonGoneResync() appwire.Notification {
	return appwire.Notification{Method: appwire.NotifyEvenerThreadResync, Params: json.RawMessage("{}")}
}

func (s *relaySession) queueResyncLocked(params appwire.ThreadReadParams) {
	resync := *appwire.NotificationMessage(appwire.NotifyEvenerThreadResync, appwire.ThreadResyncParams{
		ThreadID: params.ThreadID,
		Ref:      params.Ref,
	}).Notification
	s.queuePublishLocked(s.epoch, []appwire.Notification{resync}, nil)
}

// claimRecoveryLocked gives the caller the session's single recovery pass and
// reports whether it must run it. Guarded by s.mu.
func (s *relaySession) claimRecoveryLocked() bool {
	if s.recovering {
		return false
	}
	s.recovering = true
	return true
}

// planRecoveryLocked returns the reads this pass must issue, and retires the
// claim in the same critical section that finds nothing to plan. The plan
// covers every target recorded up to this lock, so a failed read that records
// one after it sees the claim retired and starts a pass of its own instead of
// trusting a pass that has already planned. Guarded by s.mu.
func (s *relaySession) planRecoveryLocked() (plan []appwire.ThreadReadParams, retiring bool) {
	plan = s.recoveryReadPlanLocked()
	if len(plan) == 0 {
		s.recovering = false
		return nil, true
	}
	return plan, false
}

// recordRecoveryTargetLocked keeps the target of a read that failed before its
// connection existed, and claims the pass that redials it when none is running.
// Recording and claiming are one step, so no interleaving leaves a recorded
// target with no pass to resume it. It reports whether the caller must run
// recoverCanonicalFeed. Guarded by s.mu.
func (s *relaySession) recordRecoveryTargetLocked(params appwire.ThreadReadParams) bool {
	if s.readParams.Ref == "" && s.readParams.ThreadID == "" {
		s.readParams = params
	}
	if s.closed || len(s.listeners) == 0 {
		return false
	}
	return s.claimRecoveryLocked()
}

func (s *relaySession) recoverCanonicalFeed() {
	// Recovery uses the same serialized atomic read as a downstream rejoin.
	// Only after the replacement connection has a live subscribed continuation
	// do listeners receive resync and resume the canonical feed. The resync is
	// published by the read itself (publishPendingResync), so a command-path
	// reconnect that beats this loop to the daemon emits it too.
	//
	// owed is what the connection of epoch still has to resume. A ref leaves
	// it once its read succeeded and its listeners were told, so retrying a
	// ref the daemon refuses neither re-reads nor re-announces the others.
	// A refused ref stays owed only while a live lease demands it: the last
	// read's target is planned without any demand. Only a replaced connection
	// makes every planned ref owed again. It is asked at once.
	var owed []appwire.ThreadReadParams
	var epoch uint64
	// attempt counts the failures in a row on the connection of attemptEpoch,
	// and at zero the dials that failed. A connection that answers therefore
	// starts the backoff anew, whether it follows another one or failed dials.
	attempt, attemptEpoch := 0, uint64(0)
	for {
		s.mu.Lock()
		if s.closed || len(s.listeners) == 0 {
			s.recovering = false
			s.mu.Unlock()
			return
		}
		if live := s.liveEpochLocked(); live == 0 || live != epoch {
			owed, _ = s.planRecoveryLocked()
			epoch = live
		} else {
			owed = slices.DeleteFunc(owed, func(params appwire.ThreadReadParams) bool {
				return !s.recoveryRefDemandedLocked(params.Ref, params.ThreadID)
			})
		}
		if len(owed) == 0 {
			s.recovering = false
			s.mu.Unlock()
			return
		}
		select {
		case <-s.connectionEnded:
		default:
		}
		s.mu.Unlock()

		var backoff bool
		owed, epoch, backoff = s.resumeOwedRefs(owed, epoch)
		if epoch != attemptEpoch {
			attempt, attemptEpoch = 0, epoch
		}
		if !backoff {
			continue
		}

		attempt++
		delay := 100 * time.Millisecond
		for i := 1; i < attempt && delay < 5*time.Second; i++ {
			delay *= 2
		}
		if delay > 5*time.Second {
			delay = 5 * time.Second
		}
		// A connection that ends before it answered anything counts as a failed
		// dial and waits like one.
		var ended <-chan struct{}
		if epoch != 0 {
			ended = s.connectionEnded
		}
		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
		case <-ended:
			timer.Stop()
		case <-s.ctx.Done():
			timer.Stop()
			s.mu.Lock()
			s.recovering = false
			s.mu.Unlock()
			return
		}
	}
}

// resumeOwedRefs reads each owed ref once and tells the listeners of every ref
// it resumed to re-read. It returns the refs whose read failed, the epoch of
// the connection the others were resumed on, and whether the caller must back
// off before the next pass. A refused ref does not hold up the refs after it.
// An epoch of zero passed in adopts the connection the first read uses. When
// the connection ends, nothing this pass resumed still holds: the epoch comes
// back as it was passed in and is live no more, and only a connection that did
// not outlive its first pass is backed off from.
func (s *relaySession) resumeOwedRefs(owed []appwire.ThreadReadParams, epoch uint64) (refused []appwire.ThreadReadParams, resumedEpoch uint64, backoff bool) {
	started := epoch
	for _, params := range owed {
		result, err := s.read(s.ctx, nil, params)
		if err != nil {
			s.mu.Lock()
			live := s.liveEpochLocked()
			s.mu.Unlock()
			if live == 0 || (epoch != 0 && live != epoch) {
				return nil, started, started == 0
			}
			epoch = live
			refused = append(refused, params)
			continue
		}
		handoff := result.Handoff.(*relayHandoff)
		readEpoch := handoff.epoch
		handoffResolved := handoff.Abort()
		s.mu.Lock()
		if !handoffResolved || s.liveEpochLocked() != readEpoch || (epoch != 0 && epoch != readEpoch) {
			s.mu.Unlock()
			return nil, started, false
		}
		epoch = readEpoch
		// The connection-wide pending resync is consumed by whichever
		// read lands first, here or on a racing command-path read, under
		// that read's ref. Every other ref still owes its listeners its
		// own.
		if !handoff.resynced {
			s.queueResyncLocked(params)
		}
		s.mu.Unlock()
	}
	return refused, epoch, len(refused) != 0
}

// liveEpochLocked returns the epoch of the connected daemon link, or zero when
// there is none. Guarded by s.mu.
func (s *relaySession) liveEpochLocked() uint64 {
	if s.connection == nil || s.connection.disconnected {
		return 0
	}
	return s.connection.epoch
}

// recoveryReadPlanLocked returns the reads recovery must issue, in order:
// the last reader's target first, then every other canonical delivery target
// a live lease still demands. The stored params are the LAST reader's, so
// their Subscribe flag can misstate current demand in both directions: a
// retention read stores false while a consumer is live, and a departed
// consumer leaves a stale true behind. Ask the live leases instead. Every
// plan read is metadata-only: recovery restores a feed, never a transcript
// window. It returns nil when no target was ever stored and no lease demands
// one, so recovery exits without reading. Guarded by s.mu.
func (s *relaySession) recoveryReadPlanLocked() []appwire.ThreadReadParams {
	plan := make([]appwire.ThreadReadParams, 0, 4)
	metadata := relayMetadataReadParams(s.readParams)
	if metadata.Ref != "" || metadata.ThreadID != "" {
		metadata.Subscribe = s.recoveryRefDemandedLocked(metadata.Ref, metadata.ThreadID)
		plan = append(plan, metadata)
	}

	keys := make([]string, 0, 4)
	demanded := make(map[string]relaySubscriptionDemand, 4)
	for _, lease := range s.leases {
		for key, demand := range lease.subscribedRefs {
			if _, seen := demanded[key]; !seen {
				demanded[key] = demand
				keys = append(keys, key)
			}
		}
	}
	slices.Sort(keys)
	for _, key := range keys {
		params := relayMetadataReadParams(demanded[key].Params)
		params.Subscribe = true
		if len(plan) != 0 && sameRelayTarget(plan[0], params) {
			continue
		}
		plan = append(plan, params)
	}
	if len(plan) == 0 {
		return nil
	}
	return plan
}

// refDemandedLocked reports whether any live lease still demands this
// canonical delivery key. Guarded by s.mu.
func (s *relaySession) refDemandedLocked(ref string) bool {
	for _, lease := range s.leases {
		if _, ok := lease.subscribedRefs[ref]; ok {
			return true
		}
	}
	return false
}

// recoveryRefDemandedLocked reports whether a stored target is still demanded
// either by its canonical key or by the wire selector a descendant read used.
// Guarded by s.mu.
func (s *relaySession) recoveryRefDemandedLocked(ref, threadID string) bool {
	ref = strings.TrimSpace(ref)
	if ref != "" && s.refDemandedLocked(ref) {
		return true
	}
	return s.wireDemandedLocked(ref, threadID)
}

// wireDemandedLocked reports whether a live lease still holds a subscription
// asked for with this exact wire selector. Guarded by s.mu.
func (s *relaySession) wireDemandedLocked(wireRef, threadID string) bool {
	wireRef = strings.TrimSpace(wireRef)
	threadID = strings.TrimSpace(threadID)
	for _, lease := range s.leases {
		for _, demand := range lease.subscribedRefs {
			if wireRef != "" && demand.WireRef == wireRef {
				return true
			}
			if wireRef == "" && threadID != "" && strings.TrimSpace(demand.Params.ThreadID) == threadID {
				return true
			}
		}
	}
	return false
}

func (s *relaySession) cancelCapture(capture *relayCapture) {
	s.mu.Lock()
	if s.capture == capture {
		s.capture = nil
		notifications := append(append([]appwire.Notification{}, capture.beforeCut...), capture.afterCut...)
		if len(notifications) > 0 {
			s.queuePublishLocked(capture.epoch, notifications, nil)
		}
	}
	capture.release.Do(func() {
		if !capture.cutSeen {
			close(capture.flushed)
		}
		s.commandOwners--
		s.commandGate <- struct{}{}
	})
	s.mu.Unlock()
	s.maybeIdle()
}

func (h *relayHandoff) Prepare() bool {
	if h == nil || h.session == nil {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.terminal || h.prepared {
		return false
	}
	h.session.mu.Lock()
	capture := h.session.capture
	valid := !h.session.closed &&
		h.session.connection != nil &&
		h.session.connection.epoch == h.epoch &&
		!h.session.connection.disconnected &&
		capture != nil &&
		capture.epoch == h.epoch &&
		capture.generation == h.generation
	if !valid {
		h.session.mu.Unlock()
		return false
	}
	capture.prepared = true
	h.session.mu.Unlock()
	h.prepared = true
	return true
}

func (h *relayHandoff) Commit() bool {
	return h.finish()
}

func (h *relayHandoff) Abort() bool {
	return h.finish()
}

func (h *relayHandoff) finish() bool {
	if h == nil || h.session == nil {
		return false
	}
	h.mu.Lock()
	if h.terminal {
		h.mu.Unlock()
		return false
	}
	won := h.session.finishHandoff(h.epoch, h.generation)
	h.terminal = true
	h.mu.Unlock()
	if won {
		h.session.maybeIdle()
	}
	return won
}

func (s *relaySession) finishHandoff(epoch, generation uint64) bool {
	s.mu.Lock()
	capture := s.capture
	if capture == nil || capture.epoch != epoch || capture.generation != generation {
		s.mu.Unlock()
		return false
	}
	s.capture = nil
	if s.connection != nil && s.connection.epoch == epoch && len(capture.afterCut) > 0 {
		s.queuePublishLocked(capture.epoch, capture.afterCut, nil)
	}
	capture.release.Do(func() {
		s.commandOwners--
		s.commandGate <- struct{}{}
	})
	startRecovery := false
	if s.connection != nil && s.connection.epoch == epoch && s.connection.disconnected {
		s.connection = nil
		s.advanceEpochLocked()
		startRecovery = len(s.listeners) > 0 && s.claimRecoveryLocked()
	}
	s.mu.Unlock()
	if startRecovery {
		go s.recoverCanonicalFeed()
	}
	return true
}

func (s *relaySession) queuePublishLocked(epoch uint64, notifications []appwire.Notification, done chan struct{}) {
	s.enqueuePublishJob(relayPublishJob{
		epoch:         epoch,
		fence:         s.publicationFence,
		notifications: append([]appwire.Notification(nil), notifications...),
		done:          done,
	})
}

// enqueuePublishJob appends one job to the FIFO and wakes the publisher. A job
// with no epoch and no fence is dispatched whatever epoch is current.
func (s *relaySession) enqueuePublishJob(job relayPublishJob) {
	s.publishMu.Lock()
	s.publishJobs = append(s.publishJobs, job)
	s.publishMu.Unlock()
	select {
	case s.publishWake <- struct{}{}:
	default:
	}
}

func (s *relaySession) publishLoop() {
	closed := make(chan struct{})
	close(closed)
	barrierTail := (<-chan struct{})(closed)
	var pending []relayDeliveryWait
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-s.publishWake:
			for {
				s.publishMu.Lock()
				if len(s.publishJobs) == 0 {
					s.publishMu.Unlock()
					break
				}
				job := s.publishJobs[0]
				s.publishJobs[0] = relayPublishJob{}
				s.publishJobs = s.publishJobs[1:]
				s.publishMu.Unlock()
				pending = s.pruneDeliveryWaits(pending)
				for _, notification := range job.notifications {
					pending = append(pending, s.publishNotification(job, notification)...)
				}
				if job.done != nil {
					waits := append([]relayDeliveryWait(nil), pending...)
					pending = nil
					previous := barrierTail
					barrier := make(chan struct{})
					barrierTail = barrier
					go s.finishPublicationBarrier(previous, waits, job.done, barrier)
				}
			}
		}
	}
}

func (s *relaySession) publishNotification(job relayPublishJob, notification appwire.Notification) []relayDeliveryWait {
	s.mu.Lock()
	listeners := make([]*relayListener, 0, len(s.listeners))
	for _, listener := range s.listeners {
		listeners = append(listeners, listener)
	}
	s.mu.Unlock()

	waits := make([]relayDeliveryWait, 0, len(listeners))
	for _, listener := range listeners {
		published, wait := s.dispatchToListenerAtEpoch(job, listener, notification)
		if wait != nil {
			waits = append(waits, *wait)
		}
		if !published && s.ctx.Err() != nil {
			return waits
		}
	}
	return waits
}

func (s *relaySession) publishToListener(listener *relayListener, notification appwire.Notification) bool {
	published, wait := s.dispatchToListenerAtEpoch(relayPublishJob{}, listener, notification)
	if wait != nil {
		return s.waitForDelivery(*wait)
	}
	return published
}

func (s *relaySession) dispatchToListenerAtEpoch(
	job relayPublishJob,
	listener *relayListener,
	notification appwire.Notification,
) (bool, *relayDeliveryWait) {
	ack := make(chan struct{})
	proceed := make(chan struct{})
	var ackOnce sync.Once
	var proceedOnce sync.Once
	delivery := RelayDelivery{
		Notification: notification,
		DaemonGone:   job.daemonGone,
		Acknowledge: func() {
			ackOnce.Do(func() { close(ack) })
		},
		Proceed: func() { proceedOnce.Do(func() { close(proceed) }) },
	}
	s.publishBoundary.RLock()
	if job.epoch != 0 && (s.publicationEpoch != job.epoch || s.publicationFence != job.fence) {
		s.publishBoundary.RUnlock()
		return false, nil
	}
	if hook := s.publishEntryHook; hook != nil {
		hook()
	}
	select {
	case listener.in <- delivery:
	case <-listener.ctx.Done():
		s.publishBoundary.RUnlock()
		s.removeListener(listener.id)
		return false, nil
	case <-listener.done:
		s.publishBoundary.RUnlock()
		return false, nil
	case <-fenceRevoked(job.fence):
		s.publishBoundary.RUnlock()
		return false, nil
	case <-s.ctx.Done():
		s.publishBoundary.RUnlock()
		return false, nil
	}
	s.publishBoundary.RUnlock()
	select {
	case <-ack:
		return true, nil
	case <-proceed:
		return true, &relayDeliveryWait{ack: ack, listenerDone: listener.done, listenerCtx: listener.ctx.Done()}
	case <-listener.ctx.Done():
		s.removeListener(listener.id)
		return false, nil
	case <-listener.done:
		return false, nil
	case <-s.ctx.Done():
		return false, nil
	}
}

func (s *relaySession) waitForDelivery(wait relayDeliveryWait) bool {
	select {
	case <-wait.ack:
		return true
	case <-wait.listenerCtx:
		return false
	case <-wait.listenerDone:
		return false
	case <-s.ctx.Done():
		return false
	}
}

func (s *relaySession) pruneDeliveryWaits(waits []relayDeliveryWait) []relayDeliveryWait {
	kept := waits[:0]
	for _, wait := range waits {
		select {
		case <-wait.ack:
			continue
		case <-wait.listenerCtx:
			continue
		case <-wait.listenerDone:
			continue
		case <-s.ctx.Done():
			return nil
		default:
			kept = append(kept, wait)
		}
	}
	return kept
}

func (s *relaySession) finishPublicationBarrier(
	previous <-chan struct{},
	waits []relayDeliveryWait,
	done chan struct{},
	barrier chan struct{},
) {
	defer close(barrier)
	defer close(done)
	select {
	case <-previous:
	case <-s.ctx.Done():
		return
	}
	for _, wait := range waits {
		if !s.waitForDelivery(wait) && s.ctx.Err() != nil {
			return
		}
	}
}

// advanceEpochLocked revokes the old publication epoch at the same boundary
// used by publishToListenerAtEpoch. The caller must hold s.mu.
func (s *relaySession) advanceEpochLocked() {
	if s.publicationFence == nil {
		s.publicationFence = &relayPublicationFence{revoked: make(chan struct{})}
	}
	close(s.publicationFence.revoked)
	s.publishBoundary.Lock()
	s.epoch++
	s.publicationEpoch = s.epoch
	s.publicationFence = &relayPublicationFence{revoked: make(chan struct{})}
	s.publishBoundary.Unlock()
}

func fenceRevoked(fence *relayPublicationFence) <-chan struct{} {
	if fence == nil {
		return nil
	}
	return fence.revoked
}

func (s *relaySession) removeListener(id uint64) {
	s.mu.Lock()
	listener := s.listeners[id]
	if listener != nil {
		delete(s.listeners, id)
		listener.close()
	}
	s.mu.Unlock()
}

func (s *relaySession) releaseLease(id uint64) {
	s.mu.Lock()
	lease := s.leases[id]
	if lease == nil {
		s.mu.Unlock()
		return
	}
	delete(s.leases, id)
	for listenerID, listener := range s.listeners {
		if listener.leaseID == id {
			delete(s.listeners, listenerID)
			listener.close()
		}
	}
	// A subscription whose demanding lease just released must not outlive it
	// on a connection that other leases keep open: a session-tools binding
	// retains the canonical relay forever, and a leftover subscription would
	// keep the daemon counting a consumer that left (an unwatched session's
	// approval cards would block with nobody to answer them). The last lease
	// needs no withdrawal: maybeIdle below closes the connection itself.
	var orphaned []relaySubscriptionDemand
	if len(lease.subscribedRefs) != 0 && len(s.leases) != 0 && !s.closed {
		for key, demand := range lease.subscribedRefs {
			if !s.refDemandedLocked(key) && !s.wireDemandedLocked(demand.WireRef, demand.Params.ThreadID) {
				orphaned = append(orphaned, demand)
			}
		}
	}
	s.mu.Unlock()
	if len(orphaned) != 0 {
		go s.dropOrphanedSubscriptions(orphaned)
	}
	s.maybeIdle()
}

// relayUnsubscribeTimeout bounds one subscription withdrawal. It only guards
// a stuck daemon: the gate serializes this against reads, so a slow
// unsubscribe delays the next read by at most this long.
const relayUnsubscribeTimeout = 2 * time.Second

// dropOrphanedSubscriptions withdraws subscriptions no live lease demands.
// It takes the command gate so it cannot interleave a read establishing a new
// subscription: a read that subscribed after the orphan check either holds
// the gate (this waits for it) or already marked its lease (the recheck skips
// its ref).
func (s *relaySession) dropOrphanedSubscriptions(demands []relaySubscriptionDemand) {
	select {
	case <-s.ctx.Done():
		return
	case <-s.commandGate:
	}
	s.mu.Lock()
	s.commandOwners++
	connection := s.connection
	keep := demands[:0]
	if !s.closed && connection != nil && !connection.disconnected {
		for _, demand := range demands {
			if !s.refDemandedLocked(demand.Key) && !s.wireDemandedLocked(demand.WireRef, demand.Params.ThreadID) {
				keep = append(keep, demand)
			}
		}
	}
	s.mu.Unlock()
	defer s.releaseCommand()
	for _, demand := range keep {
		ctx, cancel := context.WithTimeout(s.ctx, relayUnsubscribeTimeout)
		_, _ = connection.client.ThreadUnsubscribe(ctx, demand.unsubscribeParams())
		cancel()
	}
}

func (s *relaySession) releaseCommand() {
	s.mu.Lock()
	s.commandOwners--
	s.commandGate <- struct{}{}
	s.mu.Unlock()
	s.maybeIdle()
}

func (s *relaySession) maybeIdle() {
	s.mu.Lock()
	if s.closed || len(s.leases) != 0 || s.commandOwners != 0 || s.capture != nil {
		s.mu.Unlock()
		return
	}
	s.closed = true
	connection := s.connection
	s.connection = nil
	s.cancel()
	for id, listener := range s.listeners {
		delete(s.listeners, id)
		listener.close()
	}
	onIdle := s.onIdle
	s.mu.Unlock()
	if connection != nil {
		_ = connection.transport.Close()
	}
	if onIdle != nil {
		onIdle(s)
	}
}
