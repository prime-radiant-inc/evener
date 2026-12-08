package hubcore

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/rendezvous"
)

func BenchmarkStatusProbePooled(b *testing.B) {
	prober, entry := startProbeDaemon(b, probeDaemonConfig{
		sessionID: "root",
		state:     appwire.ThreadStatusIdle,
	})
	if result := prober.Probe(entry); !result.OK {
		b.Fatal("warm-up probe failed")
	}
	b.ResetTimer()
	for range b.N {
		if result := prober.Probe(entry); !result.OK {
			b.Fatal("pooled probe failed")
		}
	}
}

// BenchmarkStatusProbeFreshDial measures the pre-pooling shape: a dial,
// AppWire handshake, and probe conversation per status read.
func BenchmarkStatusProbeFreshDial(b *testing.B) {
	prober, entry := startProbeDaemon(b, probeDaemonConfig{
		sessionID: "root",
		state:     appwire.ThreadStatusIdle,
	})
	b.ResetTimer()
	for range b.N {
		deadline := time.Now().Add(500 * time.Millisecond)
		transport, client, lifetime, _ := prober.dialDaemon(entry, deadline)
		if transport == nil {
			b.Fatal("dial failed")
		}
		if result, stale := probeConversation(entry, client, deadline); stale || !result.OK {
			retireProbeConn(&pooledProbeConn{transport: transport, lifetime: lifetime})
			b.Fatal("fresh-dial probe failed")
		}
		retireProbeConn(&pooledProbeConn{transport: transport, lifetime: lifetime})
	}
}

// countingTransport counts the WebSocket upgrade requests that reach the
// daemon: one per dialed connection, zero for the requests that ride a
// connection already established.
type countingTransport struct {
	rt    http.RoundTripper
	dials atomic.Int64
}

func (t *countingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	t.dials.Add(1)
	return t.rt.RoundTrip(r)
}

func (t *countingTransport) Load() int64 { return t.dials.Load() }

// countedProber wraps the fixture prober's HTTP client so the test can
// assert how many daemon connections were dialed.
func countedProber(prober *StatusProber) *countingTransport {
	base := prober.client
	counts := &countingTransport{rt: base.Transport}
	prober.client = &http.Client{Transport: counts, Timeout: base.Timeout}
	return counts
}

// The roster probes every daemon every few seconds: a probe dials a fresh
// daemon connection each time, paying a WebSocket upgrade and AppWire
// handshake per status read. A probe must reuse one pooled connection
// across probes of the same daemon.
func TestProbeReusesTheDaemonConnection(t *testing.T) {
	prober, entry := startProbeDaemon(t, probeDaemonConfig{
		sessionID: "root",
		state:     appwire.ThreadStatusIdle,
	})
	dials := countedProber(prober)

	first := prober.Probe(entry)
	if !first.OK {
		t.Fatal("first probe failed")
	}
	second := prober.Probe(entry)
	if !second.OK {
		t.Fatal("second probe failed")
	}
	if got := dials.Load(); got != 1 {
		t.Fatalf("two probes dialed %d daemon connections, want 1 reused connection", got)
	}
}

// A pooled connection the daemon closed between probes (restart, idle
// close) must not read as a dead daemon: the probe replaces it with a fresh
// dial before it reports anything.
func TestProbeReplacesAStalePooledConnection(t *testing.T) {
	prober, entry := startProbeDaemon(t, probeDaemonConfig{
		sessionID: "root",
		state:     appwire.ThreadStatusIdle,
	})
	dials := countedProber(prober)

	first := prober.Probe(entry)
	if !first.OK {
		t.Fatal("first probe failed")
	}
	// The daemon's side of the pooled connection goes away between probes.
	pooled := prober.pooled[probePoolKey{endpoint: entry.Endpoint, token: entry.HubToken, pid: entry.PID, protocol: entry.Protocol}]
	if pooled == nil {
		t.Fatal("first probe did not pool a connection")
	}
	if err := pooled.transport.Close(); err != nil {
		t.Fatal(err)
	}

	second := prober.Probe(entry)
	if !second.OK {
		t.Fatal("probe after the daemon closed the pooled connection failed")
	}
	if got := dials.Load(); got != 2 {
		t.Fatalf("stale connection was replaced with %d dials, want the first and one replacement", got)
	}
}

// dyingTransport models a daemon connection that died mid-wait: writes are
// accepted into the dead socket, but nothing will ever read them back.
type dyingTransport struct{}

func (dyingTransport) Send(context.Context, appwire.Message) error { return nil }

func (dyingTransport) Recv(context.Context) (appwire.Message, error) {
	return appwire.Message{}, errors.New("connection dropped mid-wait")
}

func (dyingTransport) Close() error { return nil }

// A connection that dies between the thread list's request frame and its
// answer fails as a client-synthesized transport failure, which embeds a
// WireError. The conversation must classify that shape as a lost connection
// rather than a daemon answer, or the pool reports a live daemon as dead
// instead of re-dialing.
func TestProbeConversationTreatsAMidWaitDeathAsStale(t *testing.T) {
	client := appwire.NewClient(dyingTransport{})
	client.Start(t.Context())

	_, stale := probeConversation(rendezvous.Entry{}, client, time.Now().Add(time.Second))
	if !stale {
		t.Fatal("a connection that died mid-wait was classified as an answer; want stale so the pool re-dials")
	}
}

// A daemon endpoint that completes the WebSocket upgrade and then never
// answers models the silent-loss case a probe can dial into: the probe must
// return its miss within its own budget. Discarding the fresh connection
// must not wait on the WebSocket close handshake — a silent peer holds it
// for five full seconds, and the roster pass waits for every probe before
// publishing.
func TestProbeMissesAPromptlyWhenAFreshConnectionGoesSilent(t *testing.T) {
	silent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		<-r.Context().Done() // hold the upgraded connection open, never answering
	}))
	t.Cleanup(silent.Close)
	prober := &StatusProber{Timeout: 100 * time.Millisecond, client: silent.Client()}
	entry := rendezvous.Entry{Endpoint: "ws" + strings.TrimPrefix(silent.URL, "http") + "/rpc"}

	start := time.Now()
	if prober.Probe(entry).OK {
		t.Fatal("expected a miss against a silent daemon")
	}
	if elapsed := time.Since(start); elapsed > 900*time.Millisecond {
		t.Fatalf("probe took %s against a silent daemon; the discarded connection's close handshake is in the probe's path", elapsed)
	}
}

// retireOrderTransport records whether its connection closed before the
// keepalive's lifetime was stopped.
type retireOrderTransport struct {
	stopped     *atomic.Bool
	closedEarly *atomic.Bool
	closed      chan struct{}
}

func (retireOrderTransport) Send(context.Context, appwire.Message) error { return nil }

func (retireOrderTransport) Recv(context.Context) (appwire.Message, error) {
	return appwire.Message{}, errors.New("not serving")
}

func (t retireOrderTransport) Close() error {
	if !t.stopped.Load() {
		t.closedEarly.Store(true)
	}
	close(t.closed)
	return nil
}

// Retiring a connection stops its keepalive before its socket closes: a
// deliberately discarded connection must never ping its own corpse, because
// the ping failure logs into the hub's append-only log forever.
func TestRetireProbeConnStopsTheKeepaliveBeforeClosing(t *testing.T) {
	stopped := &atomic.Bool{}
	closedEarly := &atomic.Bool{}
	closed := make(chan struct{})
	conn := &pooledProbeConn{
		transport: retireOrderTransport{stopped: stopped, closedEarly: closedEarly, closed: closed},
		lifetime:  func() { stopped.Store(true) },
	}

	retireProbeConn(conn)
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("retireProbeConn never closed the connection")
	}
	if closedEarly.Load() {
		t.Fatal("the connection closed before its keepalive was stopped")
	}
}

// The roster runs probe passes concurrently, and a pass can overlap the one
// before it: concurrent probes of the same daemon must share its pooled
// connection safely, not each dial their own.
func TestProbeConcurrentProbesShareOneConnection(t *testing.T) {
	prober, entry := startProbeDaemon(t, probeDaemonConfig{
		sessionID: "root",
		state:     appwire.ThreadStatusIdle,
	})
	dials := countedProber(prober)

	// Warm the pool first: the cold start dials once per concurrent probe,
	// and the claim under test is that steady-state probes share it.
	if result := prober.Probe(entry); !result.OK {
		t.Fatal("warm-up probe failed")
	}
	var wg sync.WaitGroup
	probes := 4
	perGoroutine := 25
	for g := range probes {
		wg.Go(func() {
			for range perGoroutine {
				if result := prober.Probe(entry); !result.OK {
					t.Errorf("goroutine %d: probe failed", g)
					return
				}
			}
		})
	}
	wg.Wait()
	if got := dials.Load(); got != 1 {
		t.Fatalf("%d concurrent probes dialed %d daemon connections, want 1 shared connection", probes*perGoroutine, got)
	}
}

// A cleanly retired daemon is never probed again, so nothing fails its
// pooled connection: the pool must evict the oldest entries when a new
// daemon needs a slot, and never evict the ones probes still use.
func TestProbePoolEvictsRetiredDaemons(t *testing.T) {
	prober, entry := startProbeDaemon(t, probeDaemonConfig{
		sessionID: "root",
		state:     appwire.ThreadStatusIdle,
	})
	// One real connection stands in for the retired daemons': eviction
	// closes each pooled entry's transport, and the shared one tolerates the
	// repeats.
	fake, _, _, _ := prober.dialDaemon(entry, time.Now().Add(time.Second))
	if fake == nil {
		t.Fatal("dial for the fake pooled transports failed")
	}
	prober.pooled = make(map[probePoolKey]*pooledProbeConn)
	for i := range probePoolCapacity {
		key := probePoolKey{endpoint: fmt.Sprintf("ws://retired-%d/rpc", i), token: fmt.Sprintf("token-%d", i)}
		prober.pooled[key] = &pooledProbeConn{transport: fake, lastUse: time.Now().Add(-time.Hour)}
	}

	result := prober.Probe(entry)
	if !result.OK {
		t.Fatal("probe failed")
	}
	if got := len(prober.pooled); got > probePoolCapacity {
		t.Fatalf("pool holds %d connections over capacity %d", got, probePoolCapacity)
	}
	live := probePoolKey{endpoint: entry.Endpoint, token: entry.HubToken, pid: entry.PID, protocol: entry.Protocol}
	if prober.pooled[live] == nil {
		t.Fatal("eviction dropped the live daemon's connection")
	}
}

// blockingTransport accepts every write but never answers a request: a
// model of a pooled connection whose peer went silent without closing the
// socket. Its Close is observable, so a test can tell a dropped connection
// the pool actually closed from one abandoned behind its keepalive.
type blockingTransport struct {
	closed atomic.Bool
}

func (t *blockingTransport) Send(context.Context, appwire.Message) error { return nil }

func (t *blockingTransport) Recv(ctx context.Context) (appwire.Message, error) {
	<-ctx.Done()
	return appwire.Message{}, ctx.Err()
}

func (t *blockingTransport) Close() error {
	t.closed.Store(true)
	return nil
}

// closeHoldingTransport blocks in Close until its gate opens, modeling a
// stalled peer that never finishes the WebSocket close handshake.
type closeHoldingTransport struct {
	gate chan struct{}
}

func (closeHoldingTransport) Send(context.Context, appwire.Message) error { return nil }

func (closeHoldingTransport) Recv(context.Context) (appwire.Message, error) {
	return appwire.Message{}, errors.New("not serving")
}

func (t closeHoldingTransport) Close() error {
	<-t.gate
	return nil
}

// A dropped connection's close can stall for seconds on a peer that never
// finishes the close handshake. The pool must not hold its mutex across
// that wait: other probes still take their connections while the stalled
// close is pending.
func TestProbePoolStaysUsableWhileADroppedConnectionCloses(t *testing.T) {
	prober, entry := startProbeDaemon(t, probeDaemonConfig{
		sessionID: "root",
		state:     appwire.ThreadStatusIdle,
	})
	if result := prober.Probe(entry); !result.OK {
		t.Fatal("first probe failed")
	}
	gate := make(chan struct{})
	key := probePoolKey{endpoint: entry.Endpoint, token: entry.HubToken, pid: entry.PID, protocol: entry.Protocol}
	pooled := prober.pooled[key]
	if pooled == nil {
		t.Fatal("first probe did not pool a connection")
	}
	stalled := closeHoldingTransport{gate: gate}
	pooled.transport = stalled

	dropDone := make(chan struct{})
	go func() {
		prober.dropPooled(key, pooled)
		close(dropDone)
	}()
	select {
	case <-dropDone:
	case <-time.After(2 * time.Second):
		t.Fatal("dropPooled waited for the stalled close handshake")
	}

	// The pool mutex is free while the stalled close is still pending: another
	// probe can take a different daemon's connection without waiting for it.
	takeDone := make(chan struct{})
	go func() {
		prober.takePooled(probePoolKey{endpoint: "ws://another/rpc"})
		close(takeDone)
	}()
	select {
	case <-takeDone:
	case <-time.After(2 * time.Second):
		t.Fatal("a stalled close handshake held the pool mutex")
	}
	close(gate)
}

// A pooled connection that goes silent — the peer neither answers nor
// closes — burns the probe's budget waiting. The probe must still answer
// for the daemon: it drops the connection, re-dials on a fresh budget, and
// closes the dropped transport instead of leaving its keepalive pinging a
// live peer forever.
func TestProbeReDialsASilentPooledConnection(t *testing.T) {
	prober, entry := startProbeDaemon(t, probeDaemonConfig{
		sessionID: "root",
		state:     appwire.ThreadStatusIdle,
	})
	dials := countedProber(prober)
	if result := prober.Probe(entry); !result.OK {
		t.Fatal("first probe failed")
	}

	silent := &blockingTransport{}
	silentClient := appwire.NewClient(silent)
	silentClient.Start(t.Context())
	key := probePoolKey{endpoint: entry.Endpoint, token: entry.HubToken, pid: entry.PID, protocol: entry.Protocol}
	prober.pooled[key] = &pooledProbeConn{transport: silent, client: silentClient}
	prober.Timeout = 50 * time.Millisecond

	result := prober.Probe(entry)
	if !result.OK {
		t.Fatal("probe failed after the pooled connection went silent")
	}
	if got := dials.Load(); got != 2 {
		t.Fatalf("silent connection replaced with %d dials, want the first and one re-dial on a fresh budget", got)
	}
	// The dropped connection is closed asynchronously — a stalled peer can
	// hold the close handshake — so the close surfaces here shortly.
	closedDeadline := time.Now().Add(2 * time.Second)
	for !silent.closed.Load() && time.Now().Before(closedDeadline) {
		time.Sleep(time.Millisecond)
	}
	if !silent.closed.Load() {
		t.Fatal("the dropped connection was left open behind its keepalive")
	}
}
