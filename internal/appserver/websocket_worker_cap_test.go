package appserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/testwait"
)

// parkedSlowReadServer builds a captureLogf server whose thread/read handler
// parks each call until it receives one release token, reporting each start
// with its ThreadID marker. Cleanup floods the token channel so no handler
// outlives the test.
func parkedSlowReadServer(t *testing.T) (*Server, func() string, chan string, chan struct{}) {
	t.Helper()
	server, logged := captureLogfServer()
	started := make(chan string, slowReadDispatchCap*2+4)
	releases := make(chan struct{}, slowReadDispatchCap*2+4)
	HandleTyped(server.Router(), appwire.MethodThreadRead, func(ctx context.Context, params appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
		owner := appwire.Ref{SourceID: "private-source", ThreadID: "private-shared"}
		switch params.ThreadID {
		case "private-read-2": // still resolving, no known owner
		case "private-read-3":
			MarkSlowRead(ctx, "relay", owner)
			MarkSlowRead(ctx, "daemon", appwire.Ref{})
		case "private-read-4":
			owner.ThreadID = "private-other"
			MarkSlowRead(ctx, "publish", owner)
		default:
			MarkSlowRead(ctx, "relay", owner)
		}
		started <- params.ThreadID
		<-releases
		return appwire.ThreadReadResponse{Thread: appwire.Thread{ID: params.ThreadID}}, nil
	})
	// Closing the token channel unparks every present and future receiver;
	// all test-body sends complete before cleanup runs.
	t.Cleanup(func() { close(releases) })
	return server, logged, started, releases
}

// fillSlowReadCap issues slowReadDispatchCap concurrent slow reads through
// the client and waits until every one is parked in its handler.
func fillSlowReadCap(t *testing.T, client *appwire.Client, started chan string, done chan error) {
	t.Helper()
	ctx := context.Background()
	for i := range slowReadDispatchCap {
		go func() {
			_, err := client.ThreadRead(ctx, appwire.ThreadReadParams{ThreadID: fmt.Sprintf("read-%d", i)})
			done <- err
		}()
	}
	for range slowReadDispatchCap {
		waitFor(t, "a slow read to park in its handler", started)
	}
}

// TestServeWebSocketSlowReadCapBlocksNextReadWithOneAdvisory pins test 10(a):
// with slowReadDispatchCap slow reads parked, the next slow read does not
// start; no wire error or eviction occurred — the connection is healthy, just
// full, and ping still answers — and the one-shot cap advisory reached Logf.
func TestServeWebSocketSlowReadCapBlocksNextReadWithOneAdvisory(t *testing.T) {
	server, logged, started, releases := parkedSlowReadServer(t)
	httpServer := serveWebSocketHTTP(t, server)
	client := dialAppWireClient(t, httpServer)
	ctx := context.Background()

	done := make(chan error, slowReadDispatchCap+1)
	fillSlowReadCap(t, client, started, done)

	go func() {
		_, err := client.ThreadRead(ctx, appwire.ThreadReadParams{ThreadID: "read-beyond-cap"})
		done <- err
	}()
	select {
	case id := <-started:
		t.Fatalf("slow read %q started beyond the cap", id)
	case <-time.After(150 * time.Millisecond):
	}

	var out appwire.EmptyResponse
	if err := client.Request(ctx, appwire.MethodPing, appwire.EmptyParams{}, &out); err != nil {
		t.Fatalf("ping failed while the cap was saturated: %v", err)
	}
	logs := logged()
	if strings.Contains(logs, "evicting") {
		t.Fatalf("cap saturation caused an eviction:\n%s", logs)
	}
	advisories := strings.Count(logs, "slow-read")
	if advisories != 1 {
		t.Fatalf("cap advisories = %d, want exactly 1 in:\n%s", advisories, logs)
	}

	for range slowReadDispatchCap + 1 {
		releases <- struct{}{}
	}
	for range slowReadDispatchCap + 1 {
		if err := waitFor(t, "a released slow read to complete", done); err != nil {
			t.Fatalf("slow read failed after release: %v", err)
		}
	}
	waitFor(t, "the blocked read to start once a slot freed", started)
}

// rawParkedCapConnection stands up the raw-transport fixture the ordering and
// teardown cases share: slowReadDispatchCap parked reads with distinctive
// request IDs and a dequeue signal when the worker reaches the beyond-cap read.
func rawParkedCapConnection(t *testing.T, server *Server, started chan string) (*appwire.WSTransport, *Connection) {
	t.Helper()
	beyondCapDequeued := make(chan struct{})
	var readDequeues atomic.Int64
	server.afterWorkerDequeue = func(msg appwire.Message) {
		if msg.Request == nil || msg.Request.Method != appwire.MethodThreadRead {
			return
		}
		if readDequeues.Add(1) == slowReadDispatchCap+1 {
			close(beyondCapDequeued)
		}
	}
	httpServer := serveWebSocketHTTP(t, server)
	transport := dialRawAppWire(t, httpServer)
	initializeRaw(t, transport)
	conn := registeredConnection(t, server)

	for i := int64(2); i < slowReadDispatchCap+2; i++ {
		sendRaw(t, transport, rawRequest(t, 87654000+i, appwire.MethodThreadRead, appwire.ThreadReadParams{ThreadID: fmt.Sprintf("private-read-%d", i)}))
		waitFor(t, "a slow read to park in its handler", started)
	}
	sendRaw(t, transport, rawRequest(t, 87654000+slowReadDispatchCap+2, appwire.MethodThreadRead, appwire.ThreadReadParams{ThreadID: "read-beyond-cap"}))
	waitFor(t, "the worker to dequeue the beyond-cap read", beyondCapDequeued)
	return transport, conn
}

// TestServeWebSocketSlowReadCapBeyondCapKeepsSerialMoving pins #8840: with
// the cap full and a beyond-cap slow read waiting for a slot, a later serial
// request executes while that read still waits; releasing one parked read
// starts the beyond-cap read and the composition drains.
func TestServeWebSocketSlowReadCapBeyondCapKeepsSerialMoving(t *testing.T) {
	server, _, started, releases := parkedSlowReadServer(t)
	serialStarted := make(chan struct{})
	HandleTyped(server.Router(), appwire.MethodThreadList, func(_ context.Context, _ appwire.ThreadListParams) (appwire.ThreadListResponse, error) {
		close(serialStarted)
		return appwire.ThreadListResponse{}, nil
	})
	transport, _ := rawParkedCapConnection(t, server, started)
	frames := collectFrames(transport)
	serialID := int64(slowReadDispatchCap + 3)
	sendRaw(t, transport, rawRequest(t, serialID, appwire.MethodThreadList, appwire.ThreadListParams{}))
	waitFor(t, "the serial request to execute while the beyond-cap read waits", serialStarted)
	if msg := waitForFrameID(t, frames, serialID); msg.Response == nil {
		t.Fatalf("serial response = %+v, want success", msg)
	}
	select {
	case id := <-started:
		t.Fatalf("slow read %q started beyond the cap", id)
	default:
	}

	releases <- struct{}{}
	if id := waitFor(t, "the blocked slow read to start once a slot freed", started); id != "read-beyond-cap" {
		t.Fatalf("started read = %q, want the cap-blocked one", id)
	}

	for range slowReadDispatchCap {
		releases <- struct{}{}
	}
	responses := 1
	deadline := time.After(5 * time.Second)
	for responses < slowReadDispatchCap+2 {
		select {
		case msg := <-frames:
			if msg.Error != nil {
				t.Fatalf("wire error under cap saturation: %+v", msg.Error)
			}
			if msg.Response != nil {
				responses++
			}
		case <-deadline:
			t.Fatalf("responses = %d of %d after draining", responses, slowReadDispatchCap+2)
		}
	}
}

// TestServeWebSocketSlowReadCapBeyondCapKeepsOrderedActionsMoving pins #8840:
// with the slow-read cap full and another read waiting for a slot, a later
// ordered user action still dispatches and answers; the waiting read starts
// once a slot frees.
func TestServeWebSocketSlowReadCapBeyondCapKeepsOrderedActionsMoving(t *testing.T) {
	server, _, started, releases := parkedSlowReadServer(t)
	actionStarted := make(chan struct{})
	HandleTyped(server.Router(), appwire.MethodTurnStart, func(_ context.Context, _ appwire.TurnStartParams) (appwire.TurnStartResponse, error) {
		close(actionStarted)
		return appwire.TurnStartResponse{Turn: appwire.Turn{ID: "turn_user_action"}}, nil
	})
	transport, _ := rawParkedCapConnection(t, server, started)
	frames := collectFrames(transport)
	actionID := int64(slowReadDispatchCap + 3)
	sendRaw(t, transport, rawRequest(t, actionID, appwire.MethodTurnStart, appwire.TurnStartParams{
		Ref: "local:th_1", ExpectedInstanceID: "inst_1", ClientMutationID: "cm_user_action",
		Input: []appwire.InputItem{{Type: "text", Text: "hello"}},
	}))
	waitFor(t, "ordered user action to start while the slow-read cap is full", actionStarted)
	if msg := waitForFrameID(t, frames, actionID); msg.Response == nil {
		t.Fatalf("user action response = %+v, want success", msg)
	}
	select {
	case id := <-started:
		t.Fatalf("slow read %q started beyond the cap", id)
	default:
	}

	releases <- struct{}{}
	if id := waitFor(t, "the cap-blocked read to start once a slot freed", started); id != "read-beyond-cap" {
		t.Fatalf("started read = %q, want the cap-blocked one", id)
	}
	for range slowReadDispatchCap {
		releases <- struct{}{}
	}
}

// TestServeWebSocketSlowReadCapAcquireExitsOnClose pins test 10(c): a close
// arriving while the worker is parked in the cap acquire exits the worker
// promptly — the acquire selects on ctx.Done — and teardown completes without
// waiting for the parked reads.
func TestServeWebSocketSlowReadCapAcquireExitsOnClose(t *testing.T) {
	server, _, started, _ := parkedSlowReadServer(t)
	transport, conn := rawParkedCapConnection(t, server, started)

	if err := transport.Close(); err != nil {
		t.Fatalf("close transport: %v", err)
	}
	waitFor(t, "the worker to exit from the parked acquire", conn.workerExited)
	waitUnregistered(t, server)
	select {
	case id := <-started:
		t.Fatalf("slow read %q started during teardown", id)
	default:
	}
	// The parked reads are released by the fixture's cleanup close, so
	// "never returns" stays a property under test, not a goroutine
	// bequeathed to the next test.
}

// TestServeWebSocketSlowReadCapAcquireRaceNeverStartsAfterCancel pins test
// 10(d) deterministically: park the worker in the after-acquire hook with a
// slot held, cancel the connection, release the hook — the slow read never
// starts and the slot was released.
func TestServeWebSocketSlowReadCapAcquireRaceNeverStartsAfterCancel(t *testing.T) {
	for _, tc := range []struct {
		method     string
		admissions int
	}{
		{appwire.MethodThreadRead, 1},
		{appwire.MethodThreadHistoryRead, 1},
		{appwire.MethodThreadHistoryTurnsList, 0},
	} {
		method := tc.method
		t.Run(method, func(t *testing.T) {
			server := NewServer(ServerConfig{
				ServerName: "test-server", Version: "test", SourceID: "local",
				SubscriptionAdmissionResolver: func(appwire.Message) SubscriptionAdmissionResolution {
					return SubscriptionAdmissionResolution{Key: "read-racing-cancel", Intent: SubscriptionAdmissionResolved}
				},
			})
			hookEntered := make(chan struct{})
			hookRelease := make(chan struct{})
			server.afterSlowReadAcquire = func() {
				close(hookEntered)
				<-hookRelease
			}
			var readCalls atomic.Int64
			HandleTyped(server.Router(), method, func(_ context.Context, _ appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
				readCalls.Add(1)
				return appwire.ThreadReadResponse{}, nil
			})
			httpServer := serveWebSocketHTTP(t, server)
			transport := dialRawAppWire(t, httpServer)
			initializeRaw(t, transport)
			conn := registeredConnection(t, server)

			sendRaw(t, transport, rawRequest(t, 2, method, appwire.ThreadReadParams{ThreadID: "read-racing-cancel", Subscribe: true}))
			waitFor(t, "the worker to park in the after-acquire hook", hookEntered)
			conn.admissionMu.Lock()
			pendingBeforeCancel := len(conn.pendingAdmissions)
			conn.admissionMu.Unlock()
			if pendingBeforeCancel != tc.admissions {
				t.Fatalf("pending admissions at acquire = %d, want %d", pendingBeforeCancel, tc.admissions)
			}

			if err := transport.Close(); err != nil {
				t.Fatalf("close transport: %v", err)
			}
			waitUnregistered(t, server)
			close(hookRelease)

			waitFor(t, "the worker to exit at the post-acquire re-check", conn.workerExited)
			if got := readCalls.Load(); got != 0 {
				t.Fatalf("slow read ran %d times after cancellation was observable at the acquire, want 0", got)
			}
			if held := len(conn.slowReadSlots); held != 0 {
				t.Fatalf("cap slots still held after the canceled acquire = %d, want 0", held)
			}
			conn.admissionMu.Lock()
			pending := len(conn.pendingAdmissions)
			conn.admissionMu.Unlock()
			if pending != 0 {
				t.Fatalf("pending admissions after canceled acquire = %d, want 0", pending)
			}
		})
	}
}

// TestServeWebSocketSlowReadCapStallAdvisoryNamesWedgedLane pins #8840's
// diagnostic: with the cap full of parked reads and a beyond-cap read waiting
// off-worker, ping and a serial request both answer, the stall advisory
// reaches Logf naming the in-flight methods, and the worker is not parked in
// the slot wait.
func TestServeWebSocketSlowReadCapStallAdvisoryNamesWedgedLane(t *testing.T) {
	server, logged, started, releases := parkedSlowReadServer(t)
	server.slowReadStallThreshold = 100 * time.Millisecond
	serialStarted := make(chan struct{})
	HandleTyped(server.Router(), appwire.MethodThreadList, func(_ context.Context, _ appwire.ThreadListParams) (appwire.ThreadListResponse, error) {
		close(serialStarted)
		return appwire.ThreadListResponse{}, nil
	})
	transport, conn := rawParkedCapConnection(t, server, started)
	sendRaw(t, transport, rawRequest(t, slowReadDispatchCap+3, appwire.MethodThreadList, appwire.ThreadListParams{}))
	frames := collectFrames(transport)
	waitFor(t, "the serial request to execute while the beyond-cap read waits", serialStarted)

	// The client's liveness signal keeps answering.
	sendRaw(t, transport, rawRequest(t, 100, appwire.MethodPing, appwire.EmptyParams{}))
	pong := waitForFrameID(t, frames, 100)
	if pong.Response == nil {
		t.Fatalf("frame = %+v, want ping response id 100", pong)
	}

	methodCount := fmt.Sprintf("%s=%d", appwire.MethodThreadRead, slowReadDispatchCap)
	testwait.Until(t, "the stall advisory to reach Logf", func() bool {
		return strings.Contains(logged(), "stall_ms=")
	})
	immediate, stall, _ := strings.Cut(logged(), "\n")
	for _, line := range []string{immediate, stall} {
		checkDispatchFields(t, line, methodCount, "daemon=1 ", "handler=1 ", "publish=1 ",
			fmt.Sprintf("relay=%d;", slowReadDispatchCap-3), "owners=2 ", "outbound=", "oldest_ms=")
	}
	_, fields, _ := strings.Cut(stall, "outbound=")
	var depth, millis int64
	if _, err := fmt.Sscanf(fields, "%d oldest_ms=%d", &depth, &millis); err != nil || depth < 0 || depth > 1 || millis < server.slowReadStallThreshold.Milliseconds() {
		t.Errorf("unexpected queue depth or in-flight age: %s", stall)
	}
	if logs := logged(); strings.Contains(logs, "private-") || strings.Contains(logs, "read-beyond-cap") || strings.Contains(logs, "876540") {
		t.Errorf("logged request or owner identifiers: %s", logs)
	}
	if strings.Contains(stall, "worker_phase=slot") {
		t.Errorf("worker reported parked in slot wait while ordered requests ran: %s", stall)
	}
	for range slowReadDispatchCap + 1 {
		releases <- struct{}{}
	}
	waitFor(t, "parked read to start", started)
	testwait.Until(t, "all slots and observations released", func() bool {
		return len(conn.slowReadSlots) == 0 && !strings.Contains(conn.dispatchSnapshot(), appwire.MethodThreadRead)
	})
}

func checkDispatchFields(t *testing.T, line string, fields ...string) {
	t.Helper()
	for _, field := range fields {
		if !strings.Contains(line, field) {
			t.Errorf("missing %s in %s", field, line)
		}
	}
}

func TestQueueRefusalWorkerSnapshot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server, logged := captureLogfServer()
		server.requestQueueCapacity = 1
		conn := server.NewConnection("test")
		conn.setInitialized()
		conn.send = make(chan appwire.Message, 1)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		conn.setCancel(cancel)
		release := make(chan struct{})
		HandleTyped(server.Router(), appwire.MethodThreadList, func(context.Context, appwire.ThreadListParams) (appwire.ThreadListResponse, error) {
			<-release
			return appwire.ThreadListResponse{}, nil
		})
		go conn.runWorker(ctx)
		conn.enqueueRequest(ctx, rawRequest(t, 1, appwire.MethodThreadList, appwire.ThreadListParams{}))
		synctest.Wait()
		conn.enqueueRequest(ctx, rawRequest(t, 2, appwire.MethodThreadList, appwire.ThreadListParams{}))
		time.Sleep(time.Second)
		conn.enqueueRequest(ctx, rawRequest(t, 3, appwire.MethodTurnStart, appwire.TurnStartParams{ClientMutationID: "private-id"}))
		// The mutation refusal fills the output buffer, blocking the worker's reply.
		close(release)
		synctest.Wait()
		time.Sleep(2 * time.Second)
		conn.enqueueRequest(ctx, rawRequest(t, 4, "private-method", nil))
		high, full, _ := strings.Cut(logged(), "\n")
		checkDispatchFields(t, high, "refused="+appwire.MethodTurnStart, "worker="+appwire.MethodThreadList,
			"worker_phase=handler", "worker_ms=1000", "reads=0", "outbound=0")
		checkDispatchFields(t, full, "refused=unknown", "worker="+appwire.MethodThreadList,
			"worker_phase=reply", "worker_ms=3000", "reads=0", "outbound=1")
		if strings.Contains(logged(), "private-") {
			t.Errorf("logged client data: %s", logged())
		}
	})
}

func TestSlowReadPhaseAge(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server, _ := captureLogfServer()
		conn := server.NewConnection("test")
		conn.setInitialized()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		started := make(chan context.Context)
		HandleTyped(server.Router(), appwire.MethodThreadRead, func(ctx context.Context, _ appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
			started <- ctx
			<-ctx.Done()
			return appwire.ThreadReadResponse{}, ctx.Err()
		})
		for id := range int64(2) {
			conn.executeOrdered(ctx, rawRequest(t, id+1, appwire.MethodThreadRead, appwire.ThreadReadParams{}))
		}
		first, second := <-started, <-started
		time.Sleep(5 * time.Second)
		if got := conn.dispatchSnapshot(); !strings.Contains(got, "handler_max_ms=5000;") {
			t.Errorf("unexpected initial phase age: %s", got)
		}
		MarkSlowRead(first, "relay", appwire.Ref{})
		time.Sleep(time.Second)
		MarkSlowRead(first, "relay", appwire.Ref{})
		MarkSlowRead(second, "relay", appwire.Ref{})
		time.Sleep(time.Second)
		fields := strings.Fields(strings.ReplaceAll(conn.dispatchSnapshot(), ";", ""))
		for _, want := range []string{"oldest_ms=7000", "relay=2", "relay_max_ms=2000", "targets=0"} {
			if !slices.Contains(fields, want) {
				t.Errorf("missing %s in %v", want, fields)
			}
		}
	})
}

func TestSlowReadPhasesWhileReplyQueueIsFull(t *testing.T) {
	server, _ := captureLogfServer()
	conn := server.NewConnection("test")
	conn.setInitialized()
	conn.send = make(chan appwire.Message, 1)
	conn.send <- appwire.ResponseMessage(appwire.NewIntID(1), nil)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	HandleTyped(server.Router(), appwire.MethodThreadRead, func(ctx context.Context, params appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
		owner := appwire.Ref{SourceID: "private-source", ThreadID: "private-root"}
		if params.ThreadID == "second" {
			owner.ThreadID = "other-root"
		}
		MarkSlowReadTarget(ctx, "private-"+params.ThreadID)
		MarkSlowRead(ctx, "relay", owner)
		if params.ThreadID != "ready" {
			<-ctx.Done()
		}
		return appwire.ThreadReadResponse{}, nil
	})
	for i, id := range []string{"ready", "sibling", "second"} {
		conn.executeOrdered(ctx, rawRequest(t, int64(1000000+i), appwire.MethodThreadRead, appwire.ThreadReadParams{ThreadID: id}))
	}
	testwait.Until(t, "two relays and one queued reply", func() bool {
		s := conn.dispatchSnapshot()
		return strings.Contains(s, "relay=2") && strings.Contains(s, "reply=1")
	})
	s := conn.dispatchSnapshot()
	if !strings.Contains(s, "targets=3") || !strings.Contains(s, "owners=2") || !strings.Contains(s, "outbound=1") || strings.Contains(s, "private-") || strings.Contains(s, "100000") {
		t.Fatalf("unexpected slow read summary: %s", s)
	}
	cancel()
	testwait.Until(t, "cancelled reads to release", func() bool { return len(conn.slowReadSlots) == 0 })
	if s := conn.dispatchSnapshot(); !strings.Contains(s, "targets=0 ") || !strings.Contains(s, "owners=0 ") {
		t.Errorf("cancelled reads still counted: %s", s)
	}
}

// TestSlowReadStallIsReportedOnce pins one advisory per stalled read, however
// long the read waits for a slot.
func TestSlowReadStallIsReportedOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server, logged := captureLogfServer()
		conn := server.NewConnection("test")
		conn.setInitialized()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		HandleTyped(server.Router(), appwire.MethodThreadRead, func(ctx context.Context, _ appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
			<-ctx.Done()
			return appwire.ThreadReadResponse{}, ctx.Err()
		})
		for id := range int64(slowReadDispatchCap + 1) {
			conn.executeOrdered(ctx, rawRequest(t, id+1, appwire.MethodThreadRead, appwire.ThreadReadParams{}))
		}
		advisories := func() int { return strings.Count(logged(), "stall_ms=") }

		time.Sleep(server.slowReadStallThreshold - time.Nanosecond)
		synctest.Wait()
		if got := advisories(); got != 0 {
			t.Fatalf("%d stall advisories before the threshold, want none", got)
		}
		time.Sleep(10 * server.slowReadStallThreshold)
		synctest.Wait()
		if got := advisories(); got != 1 {
			t.Fatalf("%d stall advisories for one stalled read, want 1", got)
		}
	})
}

// TestServeWebSocketSlowReadCapComposedSaturationKeepsOrderedActionsMoving
// pins the #8840 composed case: with the cap full, a beyond-cap read waiting
// off-worker, a full off-worker waiter backlog, and a two-frame inbound
// queue, ordered requests still drain with no refusal, ping answers, a
// further read parks the worker until a slot frees, and the ordered request
// behind it resumes and answers.
func TestServeWebSocketSlowReadCapComposedSaturationKeepsOrderedActionsMoving(t *testing.T) {
	server, logged, started, releases := parkedSlowReadServer(t)
	server.requestQueueCapacity = 2
	var serialRuns atomic.Int64
	HandleTyped(server.Router(), appwire.MethodThreadList, func(_ context.Context, _ appwire.ThreadListParams) (appwire.ThreadListResponse, error) {
		serialRuns.Add(1)
		return appwire.ThreadListResponse{}, nil
	})
	transport, conn := rawParkedCapConnection(t, server, started)
	frames := collectFrames(transport)
	testwait.Until(t, "the first beyond-cap read to wait off-worker", func() bool {
		return len(conn.slowReadWaiters) == 1
	})
	base := int64(slowReadDispatchCap + 3)
	for i := base; i < base+3; i++ {
		sendRaw(t, transport, rawRequest(t, i, appwire.MethodThreadList, appwire.ThreadListParams{}))
		if msg := waitForFrameID(t, frames, i); msg.Response == nil {
			t.Fatalf("serial response %d = %+v, want success", i, msg)
		}
	}
	if runs := serialRuns.Load(); runs != 3 {
		t.Fatalf("serial requests ran %d times, want 3", runs)
	}
	sendRaw(t, transport, rawRequest(t, 101, appwire.MethodPing, appwire.EmptyParams{}))
	if pong := waitForFrameID(t, frames, 101); pong.Response == nil {
		t.Fatalf("ping while cap full = %+v, want a response", pong)
	}
	select {
	case id := <-started:
		t.Fatalf("slow read %q started beyond the cap", id)
	default:
	}

	for i := 1; i < slowReadWaitCap; i++ {
		sendRaw(t, transport, rawRequest(t, int64(2000+i), appwire.MethodThreadRead, appwire.ThreadReadParams{ThreadID: fmt.Sprintf("private-wait-%d", i)}))
		want := i + 1
		testwait.Until(t, fmt.Sprintf("%d off-worker slow-read waiters", want), func() bool {
			return len(conn.slowReadWaiters) == want
		})
	}
	if got := len(conn.slowReadSlots); got != slowReadDispatchCap {
		t.Fatalf("slow-read slots held = %d, want %d", got, slowReadDispatchCap)
	}
	select {
	case id := <-started:
		t.Fatalf("slow read %q started while the cap and waiter backlog were full", id)
	default:
	}

	const overflowReadID, orderedID = int64(3000), int64(3001)
	sendRaw(t, transport, rawRequest(t, overflowReadID, appwire.MethodThreadRead, appwire.ThreadReadParams{ThreadID: "private-wait-overflow"}))
	sendRaw(t, transport, rawRequest(t, orderedID, appwire.MethodThreadList, appwire.ThreadListParams{}))
	testwait.Until(t, "the ordered worker to park behind the full waiter backlog", func() bool {
		return strings.Contains(conn.dispatchSnapshot(), "worker_phase=slot")
	})
	if got := len(conn.slowReadWaiters); got != slowReadWaitCap {
		t.Fatalf("waiter backlog under overflow = %d, want %d", got, slowReadWaitCap)
	}
	if got := serialRuns.Load(); got != 3 {
		t.Fatalf("ordered request behind the parked worker ran %d times, want 3 before slots release", got)
	}
	select {
	case id := <-started:
		t.Fatalf("slow read %q started while the waiter backlog was full", id)
	default:
	}

	releases <- struct{}{}
	if id := waitFor(t, "the blocked read to start once a slot freed", started); id != "read-beyond-cap" {
		t.Fatalf("started read = %q, want the cap-blocked one", id)
	}
	for range slowReadDispatchCap - 1 {
		releases <- struct{}{}
	}
	orderedWant := appwire.NewIntID(orderedID).String()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case msg := <-frames:
			if msg.IDString() == orderedWant {
				if msg.Response == nil {
					t.Fatalf("ordered response while waiter backlog drains = %+v, want success", msg)
				}
				goto orderedDone
			}
		case <-started:
			releases <- struct{}{}
		case <-deadline:
			t.Fatalf("ordered request did not complete after releasing parked reads (waiters=%d slots=%d)", len(conn.slowReadWaiters), len(conn.slowReadSlots))
		}
	}

orderedDone:
	if got := len(conn.slowReadWaiters); got > slowReadWaitCap {
		t.Fatalf("waiter backlog grew to %d, want at most %d", got, slowReadWaitCap)
	}
	if got := len(conn.slowReadSlots); got > slowReadDispatchCap {
		t.Fatalf("slow-read slots grew to %d, want at most %d", got, slowReadDispatchCap)
	}
	if strings.Contains(logged(), "refused=") {
		t.Fatalf("ordered requests were refused under slow-read saturation:\n%s", logged())
	}
}

// TestServeWebSocketConcurrentRequestsTakeTheirOwnSlots pins that a request
// the server's ConcurrentRequest admits leaves the worker on a pool of its
// own: a full pool of them (a stalled remote host's forwarded reads) takes
// none of the slow-read slots thread reads need, and one more is refused at
// once as Unavailable instead of parking the worker, so the socket's other
// requests keep answering. A slot frees when its request finishes, so the
// pool admits again.
func TestServeWebSocketConcurrentRequestsTakeTheirOwnSlots(t *testing.T) {
	server, logged, started, _ := parkedSlowReadServer(t)
	server.cfg.ConcurrentRequest = func(method string, _ json.RawMessage) (string, bool) {
		return "lists", method == appwire.MethodThreadList
	}
	listsStarted, listReleases := parkThreadLists(t, server)
	httpServer := serveWebSocketHTTP(t, server)
	client := dialAppWireClient(t, httpServer)
	ctx := context.Background()

	listsDone := make(chan error, concurrentRequestCap+1)
	for range concurrentRequestCap {
		go func() {
			_, err := client.ThreadList(ctx, appwire.ThreadListParams{})
			listsDone <- err
		}()
	}
	for range concurrentRequestCap {
		waitFor(t, "an admitted request to park in its handler", listsStarted)
	}

	// Two requests beyond the full pool are both refused, and the pool's
	// saturation advisory reaches Logf once for the pool, as the slow-read
	// cap's does once per connection.
	for range 2 {
		beyond := make(chan error, 1)
		go func() {
			_, err := client.ThreadList(ctx, appwire.ThreadListParams{})
			beyond <- err
		}()
		err := waitFor(t, "a request beyond its full pool to be answered", beyond)
		var wireErr appwire.WireError
		if !errors.As(err, &wireErr) || wireErr.Code != appwire.CodeUnavailable {
			t.Fatalf("a request beyond its full pool answered %v, want Unavailable", err)
		}
	}
	if advisories := strings.Count(logged(), "concurrent request pool is full"); advisories != 1 {
		t.Fatalf("pool advisories = %d, want exactly 1 in:\n%s", advisories, logged())
	}

	ordered := make(chan error, 1)
	go func() {
		ordered <- client.ThreadModelSet(ctx, appwire.ThreadModelSetParams{Ref: "local:th_1", ModelProvider: "p", Model: "m"})
	}()
	if err := waitFor(t, "an ordered request to answer beside a full pool", ordered); err != nil {
		t.Fatalf("ordered request: %v", err)
	}
	reads := make(chan error, slowReadDispatchCap)
	fillSlowReadCap(t, client, started, reads)

	// One admitted request finishing frees its slot: the pool drains and
	// admits again rather than refusing every later request for good.
	listReleases <- struct{}{}
	if err := waitFor(t, "a released admitted request to answer", listsDone); err != nil {
		t.Fatalf("released admitted request: %v", err)
	}
	// The slot frees just after the response is queued, so the client can
	// hear the answer a moment before the slot is back; wait for the slot.
	conn := registeredConnection(t, server)
	testwait.Until(t, "the finished request's slot to free", func() bool {
		conn.requestPoolsMu.Lock()
		defer conn.requestPoolsMu.Unlock()
		return conn.requestPools["lists"] < concurrentRequestCap
	})
	go func() {
		_, err := client.ThreadList(ctx, appwire.ThreadListParams{})
		listsDone <- err
	}()
	waitFor(t, "a request to be admitted into the slot a finished one freed", listsStarted)
}

// parkThreadLists registers a thread/list handler that signals started and
// then parks until released, plus a thread/model/set handler that answers at
// once. One token on releases frees one parked handler; cleanup frees the rest.
func parkThreadLists(t *testing.T, server *Server) (started, releases chan struct{}) {
	t.Helper()
	started = make(chan struct{}, concurrentRequestTotalCap+1)
	releases = make(chan struct{}, concurrentRequestTotalCap+1)
	t.Cleanup(func() { close(releases) })
	HandleTyped(server.Router(), appwire.MethodThreadList, func(_ context.Context, _ appwire.ThreadListParams) (appwire.ThreadListResponse, error) {
		started <- struct{}{}
		<-releases
		return appwire.ThreadListResponse{}, nil
	})
	HandleTyped(server.Router(), appwire.MethodThreadModelSet, func(_ context.Context, _ appwire.ThreadModelSetParams) (appwire.EmptyResponse, error) {
		return appwire.EmptyResponse{}, nil
	})
	return started, releases
}

// TestServeWebSocketConcurrentRequestsHaveATotalCap pins the connection-wide
// bound across pools: pool names come from the request (the hub's are host
// names a client chose), so without it a client naming a new pool per request
// could hold any number of goroutines.
func TestServeWebSocketConcurrentRequestsHaveATotalCap(t *testing.T) {
	server, logged := captureLogfServer()
	var pools atomic.Int64
	var hookDecisions atomic.Int64
	server.cfg.ConcurrentRequest = func(method string, _ json.RawMessage) (string, bool) {
		pool := pools.Add(1)
		admit := method == appwire.MethodThreadList
		hookDecisions.Add(1)
		return fmt.Sprintf("pool-%d", pool), admit
	}
	listsStarted, _ := parkThreadLists(t, server)
	httpServer := serveWebSocketHTTP(t, server)
	client := dialAppWireClient(t, httpServer)
	ctx := context.Background()

	earlyResults := make(chan error, concurrentRequestTotalCap)
	var earlyResult string
	for observedStarts := range concurrentRequestTotalCap {
		go func() {
			_, err := client.ThreadList(ctx, appwire.ThreadListParams{})
			earlyResults <- err
		}()
		// Keep the existing five-second deadlock tripwire per handler start;
		// it diagnoses failure to fill this request's own pool, not scheduling.
		timer := time.NewTimer(5 * time.Second)
		for {
			select {
			case <-listsStarted:
				timer.Stop()
				goto nextStart
			case err := <-earlyResults:
				if earlyResult == "" {
					earlyResult = fmt.Sprintf("%v", err)
				}
			case <-timer.C:
				t.Fatalf("timed out waiting for a request in a pool of its own to park: launched=%d observed_starts=%d hook_decisions=%d early_thread_list_result=%q", observedStarts+1, observedStarts, hookDecisions.Load(), earlyResult)
			}
		}
	nextStart:
	}
	// Two requests beyond the total are both refused, and the total's
	// advisory reaches Logf once.
	for range 2 {
		beyond := make(chan error, 1)
		go func() {
			_, err := client.ThreadList(ctx, appwire.ThreadListParams{})
			beyond <- err
		}()
		err := waitFor(t, "a request beyond the connection's total to be answered", beyond)
		var wireErr appwire.WireError
		if !errors.As(err, &wireErr) || wireErr.Code != appwire.CodeUnavailable {
			t.Fatalf("a request beyond the connection's total answered %v, want Unavailable", err)
		}
	}
	if n := strings.Count(logged(), "pools are full in total"); n != 1 {
		t.Fatalf("total advisories = %d, want 1 in:\n%s", n, logged())
	}
}

// TestServeWebSocketConcurrentRequestPoolsAreSeparate pins that each pool
// ConcurrentRequest names has its own slots: with one pool full (one slow
// remote host's forwarded reads), a request for another pool (another host)
// still runs instead of being refused.
func TestServeWebSocketConcurrentRequestPoolsAreSeparate(t *testing.T) {
	server := NewServer(ServerConfig{ServerName: "test-server", Version: "test", SourceID: "local"})
	server.cfg.ConcurrentRequest = func(method string, _ json.RawMessage) (string, bool) {
		switch method {
		case appwire.MethodThreadList:
			return "slow-host", true
		case appwire.MethodThreadModelSet:
			return "other-host", true
		}
		return "", false
	}
	listsStarted, _ := parkThreadLists(t, server)
	httpServer := serveWebSocketHTTP(t, server)
	client := dialAppWireClient(t, httpServer)
	ctx := context.Background()

	for range concurrentRequestCap {
		go func() { _, _ = client.ThreadList(ctx, appwire.ThreadListParams{}) }()
	}
	for range concurrentRequestCap {
		waitFor(t, "a slow pool's request to park in its handler", listsStarted)
	}
	other := make(chan error, 1)
	go func() {
		other <- client.ThreadModelSet(ctx, appwire.ThreadModelSetParams{Ref: "local:th_1", ModelProvider: "p", Model: "m"})
	}()
	if err := waitFor(t, "another pool's request to answer beside a full pool", other); err != nil {
		t.Fatalf("another pool's request beside a full pool answered %v, want success", err)
	}
}

// TestServeWebSocketRequestsTheHookRefusesStayInOrder pins the other half of
// the ConcurrentRequest contract deterministically: with a hook installed, a
// request it does not admit (the hub's forwarded mutations) still waits in
// the queue behind an inline request that is running, rather than leaving
// the worker.
func TestServeWebSocketRequestsTheHookRefusesStayInOrder(t *testing.T) {
	server := NewServer(ServerConfig{ServerName: "test-server", Version: "test", SourceID: "local"})
	server.cfg.ConcurrentRequest = func(method string, _ json.RawMessage) (string, bool) {
		return "lists", method == appwire.MethodThreadList
	}
	entered := make(chan struct{}, 2)
	// One token lets one handler finish; closing it lets the rest.
	release := make(chan struct{}, 2)
	t.Cleanup(func() { close(release) })
	HandleTyped(server.Router(), appwire.MethodThreadModelSet, func(_ context.Context, _ appwire.ThreadModelSetParams) (appwire.EmptyResponse, error) {
		entered <- struct{}{}
		<-release
		return appwire.EmptyResponse{}, nil
	})
	httpServer := serveWebSocketHTTP(t, server)
	client := dialAppWireClient(t, httpServer)
	conn := registeredConnection(t, server)
	ctx := context.Background()

	answered := make(chan error, 2)
	set := func() {
		go func() {
			answered <- client.ThreadModelSet(ctx, appwire.ThreadModelSetParams{Ref: "local:th_1", ModelProvider: "p", Model: "m"})
		}()
	}
	set()
	waitFor(t, "the first request to run inline", entered)
	set()
	// Ends either way: the second request either waits in the queue or runs.
	// Seen in the queue, it stays there: the worker that would dequeue it is
	// the one running the first request.
	testwait.Until(t, "the second request to queue or run", func() bool {
		return len(conn.requests) == 1 || len(entered) > 0
	})
	if len(entered) > 0 {
		t.Fatal("a request the hook refused ran beside the inline request ahead of it")
	}

	// Queued, not parked: once the first finishes, the second runs.
	release <- struct{}{}
	if err := waitFor(t, "the first request to answer", answered); err != nil {
		t.Fatalf("first request: %v", err)
	}
	waitFor(t, "the queued request to run once the first finished", entered)
	release <- struct{}{}
	if err := waitFor(t, "the queued request to answer", answered); err != nil {
		t.Fatalf("queued request: %v", err)
	}
}

// TestServeWebSocketPoolFullAdvisoryIsPerPool pins that each pool that fills
// reports once: a second host's pool filling after the first's is logged too,
// and a pool already reported stays quiet.
func TestServeWebSocketPoolFullAdvisoryIsPerPool(t *testing.T) {
	server, logged := captureLogfServer()
	server.cfg.ConcurrentRequest = func(method string, params json.RawMessage) (string, bool) {
		var list appwire.ThreadListParams
		_ = json.Unmarshal(params, &list)
		return list.SearchTerm, method == appwire.MethodThreadList
	}
	listsStarted, _ := parkThreadLists(t, server)
	httpServer := serveWebSocketHTTP(t, server)
	client := dialAppWireClient(t, httpServer)
	ctx := context.Background()

	refuse := func(pool string) {
		t.Helper()
		_, err := client.ThreadList(ctx, appwire.ThreadListParams{SearchTerm: pool})
		var wireErr appwire.WireError
		if !errors.As(err, &wireErr) || wireErr.Code != appwire.CodeUnavailable {
			t.Fatalf("a request beyond pool %s answered %v, want Unavailable", pool, err)
		}
	}
	for _, pool := range []string{"host-a", "host-b"} {
		for range concurrentRequestCap {
			go func() { _, _ = client.ThreadList(ctx, appwire.ThreadListParams{SearchTerm: pool}) }()
		}
		for range concurrentRequestCap {
			waitFor(t, "a request to park in pool "+pool, listsStarted)
		}
		refuse(pool)
	}
	refuse("host-a")
	for _, pool := range []string{"host-a", "host-b"} {
		if n := strings.Count(logged(), fmt.Sprintf("pool is full for %q", pool)); n != 1 {
			t.Fatalf("advisories for %s = %d, want 1 in:\n%s", pool, n, logged())
		}
	}
}

// TestServeWebSocketPoolFullAdvisoryForgetsADrainedPool pins that the
// advisory's memory is bounded by the pools in use: pool names come from
// requests, so a drained pool's entry goes with it, and the pool reports
// again if it fills again.
func TestServeWebSocketPoolFullAdvisoryForgetsADrainedPool(t *testing.T) {
	server, logged := captureLogfServer()
	server.cfg.ConcurrentRequest = func(method string, _ json.RawMessage) (string, bool) {
		return "host-a", method == appwire.MethodThreadList
	}
	listsStarted, releases := parkThreadLists(t, server)
	httpServer := serveWebSocketHTTP(t, server)
	client := dialAppWireClient(t, httpServer)
	conn := registeredConnection(t, server)
	ctx := context.Background()

	fillAndRefuse := func() {
		t.Helper()
		done := make(chan error, concurrentRequestCap)
		for range concurrentRequestCap {
			go func() {
				_, err := client.ThreadList(ctx, appwire.ThreadListParams{})
				done <- err
			}()
		}
		for range concurrentRequestCap {
			waitFor(t, "a request to park in the pool", listsStarted)
		}
		if _, err := client.ThreadList(ctx, appwire.ThreadListParams{}); err == nil {
			t.Fatal("a request beyond the full pool was admitted")
		}
		for range concurrentRequestCap {
			releases <- struct{}{}
		}
		for range concurrentRequestCap {
			if err := waitFor(t, "a released request to answer", done); err != nil {
				t.Fatalf("released request: %v", err)
			}
		}
		testwait.Until(t, "the drained pool to be forgotten", func() bool {
			conn.requestPoolsMu.Lock()
			defer conn.requestPoolsMu.Unlock()
			return len(conn.requestPools) == 0 && len(conn.requestPoolSaturationAdvised) == 0
		})
	}
	fillAndRefuse()
	fillAndRefuse()
	if n := strings.Count(logged(), `pool is full for "host-a"`); n != 2 {
		t.Fatalf("advisories = %d, want one per time the pool filled in:\n%s", n, logged())
	}
}

// TestServeWebSocketConcurrentRequestRunsWhileSerialHandlerBlocks pins that an
// initialized request admitted by ConcurrentRequest enters its pool directly
// from receiveInbound instead of waiting behind an inline serial handler on the
// same connection (such as a reconnect mutation-status query arriving behind an
// in-flight upload on a shared SSH bridge).
func TestServeWebSocketConcurrentRequestRunsWhileSerialHandlerBlocks(t *testing.T) {
	server := NewServer(ServerConfig{
		ServerName: "test-server",
		Version:    "test",
		SourceID:   "local",
		ConcurrentRequest: func(method string, _ json.RawMessage) (string, bool) {
			return "local", method == appwire.MethodEvenerMutationStatus
		},
	})
	uploadEntered := make(chan struct{}, 1)
	uploadRelease := make(chan struct{})
	t.Cleanup(func() { close(uploadRelease) })
	HandleTyped(server.Router(), appwire.MethodTurnStart, func(_ context.Context, _ appwire.TurnStartParams) (appwire.TurnStartResponse, error) {
		uploadEntered <- struct{}{}
		<-uploadRelease
		return appwire.TurnStartResponse{Turn: appwire.Turn{ID: "turn_upload"}}, nil
	})
	HandleTyped(server.Router(), appwire.MethodEvenerMutationStatus, func(_ context.Context, params appwire.MutationStatusParams) (appwire.MutationStatusResponse, error) {
		return appwire.MutationStatusResponse{
			Receipts: []appwire.MutationReceipt{{
				ClientMutationID: params.ClientMutationIDs[0],
				Disposition:      appwire.MutationDispositionApplied,
				ProjectionState:  appwire.MutationProjectionReflected,
			}},
		}, nil
	})
	httpServer := serveWebSocketHTTP(t, server)
	client := dialAppWireClient(t, httpServer)
	ctx := context.Background()

	uploadDone := make(chan error, 1)
	go func() {
		_, err := client.TurnStart(ctx, appwire.TurnStartParams{
			Ref:                "local:th_1",
			ClientMutationID:   "cm_upload_1",
			ExpectedInstanceID: "inst_1",
			Input:              []appwire.InputItem{{Type: "file", Name: "big.bin", MediaType: "application/octet-stream", Data: []byte("abc")}},
		})
		uploadDone <- err
	}()
	select {
	case <-uploadEntered:
	case err := <-uploadDone:
		t.Fatalf("TurnStart returned before entering handler: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the serial upload handler to start running")
	}

	statusDone := make(chan appwire.MutationStatusResponse, 1)
	statusErr := make(chan error, 1)
	go func() {
		var resp appwire.MutationStatusResponse
		err := client.Request(ctx, appwire.MethodEvenerMutationStatus, appwire.MutationStatusParams{
			Ref:               "local:th_1",
			ClientMutationIDs: []string{"cm_upload_1"},
		}, &resp)
		if err != nil {
			statusErr <- err
			return
		}
		statusDone <- resp
	}()

	select {
	case err := <-statusErr:
		t.Fatalf("MutationStatus failed while upload was in flight: %v", err)
	case resp := <-statusDone:
		if len(resp.Receipts) != 1 || resp.Receipts[0].ClientMutationID != "cm_upload_1" || resp.Receipts[0].Disposition != appwire.MutationDispositionApplied {
			t.Fatalf("MutationStatus receipts = %+v, want applied receipt for cm_upload_1", resp.Receipts)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("MutationStatus stalled behind the blocked inline TurnStart handler on the same connection")
	}

	uploadRelease <- struct{}{}
	if err := waitFor(t, "the upload handler to complete after release", uploadDone); err != nil {
		t.Fatalf("TurnStart failed after release: %v", err)
	}
}

// TestServeWebSocketSlowReadCapBeyondCapKeepsWorkMoving tables the beyond-cap
// saturating cases: a serial request and an ordered user action both execute
// while the cap-blocked read waits, and the read starts once a slot frees.
func TestServeWebSocketSlowReadCapBeyondCapKeepsWorkMoving(t *testing.T) {
	cases := []struct {
		name     string
		register func(*Server, chan struct{})
		method   string
		params   any
		drain    bool
	}{
		{
			name: "serial request moves",
			register: func(server *Server, started chan struct{}) {
				HandleTyped(server.Router(), appwire.MethodThreadList, func(_ context.Context, _ appwire.ThreadListParams) (appwire.ThreadListResponse, error) {
					close(started)
					return appwire.ThreadListResponse{}, nil
				})
			},
			method: appwire.MethodThreadList,
			params: appwire.ThreadListParams{},
			drain:  true,
		},
		{
			name: "ordered user action moves",
			register: func(server *Server, started chan struct{}) {
				HandleTyped(server.Router(), appwire.MethodTurnStart, func(_ context.Context, _ appwire.TurnStartParams) (appwire.TurnStartResponse, error) {
					close(started)
					return appwire.TurnStartResponse{Turn: appwire.Turn{ID: "turn_user_action"}}, nil
				})
			},
			method: appwire.MethodTurnStart,
			params: appwire.TurnStartParams{
				Ref: "local:th_1", ExpectedInstanceID: "inst_1", ClientMutationID: "cm_user_action",
				Input: []appwire.InputItem{{Type: "text", Text: "hello"}},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server, _, started, releases := parkedSlowReadServer(t)
			workStarted := make(chan struct{})
			tc.register(server, workStarted)
			transport, _ := rawParkedCapConnection(t, server, started)
			frames := collectFrames(transport)
			workID := int64(slowReadDispatchCap + 3)
			sendRaw(t, transport, rawRequest(t, workID, tc.method, tc.params))
			if tc.drain {
				waitFor(t, "the serial request to execute while the beyond-cap read waits", workStarted)
			} else {
				waitFor(t, "ordered user action to start while the slow-read cap is full", workStarted)
			}
			if msg := waitForFrameID(t, frames, workID); msg.Response == nil {
				t.Fatalf("work response = %+v, want success", msg)
			}
			select {
			case id := <-started:
				t.Fatalf("slow read %q started beyond the cap", id)
			default:
			}

			releases <- struct{}{}
			if id := waitFor(t, "the blocked slow read to start once a slot freed", started); id != "read-beyond-cap" {
				t.Fatalf("started read = %q, want the cap-blocked one", id)
			}

			for range slowReadDispatchCap {
				releases <- struct{}{}
			}
			if !tc.drain {
				return
			}
			responses := 1
			deadline := time.After(5 * time.Second)
			for responses < slowReadDispatchCap+2 {
				select {
				case msg := <-frames:
					if msg.Error != nil {
						t.Fatalf("wire error under cap saturation: %+v", msg.Error)
					}
					if msg.Response != nil {
						responses++
					}
				case <-deadline:
					t.Fatalf("responses = %d of %d after draining", responses, slowReadDispatchCap+2)
				}
			}
		})
	}
}
