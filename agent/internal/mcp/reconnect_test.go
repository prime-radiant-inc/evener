package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/mcpconfig"
	"primeradiant.com/evener/llm"
)

// newReconnectTestServer builds an in-memory MCP server named name, exposing
// one tool (toolName) that always replies with reply, and returns both the
// server's own *mcpsdk.ServerSession (so a test can force-close the server
// side of the connection) and the client-side transport ready for dial.
func newReconnectTestServer(t *testing.T, name, toolName, reply string) (*mcpsdk.ServerSession, mcpsdk.Transport) {
	t.Helper()
	return newManagerInMemoryServer(t, name, map[string]string{toolName: reply})
}

// spyCloseConnection wraps an mcpsdk.Connection, counting Close calls via
// closes so a test can observe whether (and how many times) the underlying
// transport-level connection was torn down.
type spyCloseConnection struct {
	mcpsdk.Connection
	closes *int32
}

func (s spyCloseConnection) Close() error {
	atomic.AddInt32(s.closes, 1)
	return s.Connection.Close()
}

// spyCloseTransport wraps an mcpsdk.Transport so every Connection it
// produces counts its Close calls into closes.
type spyCloseTransport struct {
	inner  mcpsdk.Transport
	closes *int32
}

func (t spyCloseTransport) Connect(ctx context.Context) (mcpsdk.Connection, error) {
	conn, err := t.inner.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return spyCloseConnection{Connection: conn, closes: t.closes}, nil
}

// execTool executes the named tool via reg.ExecuteCall with empty arguments,
// returning (Output, IsError). It's a small helper shared by every case below
// to keep the setup/assert boilerplate down.
func execTool(ctx context.Context, reg *tool.Registry, t *testing.T, name string) (string, bool) {
	t.Helper()
	env := &agenttest.FakeEnv{WorkDir: t.TempDir()}
	res := reg.ExecuteCall(ctx, env, llm.ToolCallData{
		ID: "c", Name: name, Arguments: json.RawMessage(`{}`),
	})
	return res.Output, res.IsError
}

// execProbe is execTool fixed to the "s__probe" tool name used by every case
// whose server exposes a single "probe" tool.
func execProbe(ctx context.Context, reg *tool.Registry, t *testing.T) (string, bool) {
	t.Helper()
	return execTool(ctx, reg, t, "s__probe")
}

func TestReconnectDroppedConnectionClassification(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{name: "sdk sentinel", err: mcpsdk.ErrConnectionClosed, want: true},
		{name: "wrapped closed pipe", err: fmt.Errorf("calling %q: %w", "tools/call", io.ErrClosedPipe), want: true},
		{name: "wrapped EOF", err: fmt.Errorf("calling %q: %w", "tools/call", io.EOF), want: true},
		{name: "context cancellation", err: context.Canceled, want: false},
		{name: "application error", err: errors.New("boom: rpc-level failure"), want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isDroppedConn(tc.err); got != tc.want {
				t.Fatalf("isDroppedConn(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

// TestReconnect_ClosureReachesNewSession_ZeroInitBackoff is the primary
// reconnect-matrix case: dial #1 works, gets dropped from the server side,
// and the VERY NEXT call (backoff starts at zero) redials and succeeds
// against dial #2 — proven by dial #2's distinct reply reaching the caller,
// as a retry-once success rather than an error.
func TestReconnect_ClosureReachesNewSession_ZeroInitBackoff(t *testing.T) {
	ctx := context.Background()

	ss1, ct1 := newReconnectTestServer(t, "s", "probe", "dial1-reply")
	_, ct2 := newReconnectTestServer(t, "s", "probe", "dial2-reply")

	var dialCalls atomic.Int32
	dial := func(context.Context) (mcpsdk.Transport, error) {
		n := dialCalls.Add(1)
		if n == 1 {
			return ct1, nil
		}
		return ct2, nil
	}

	mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{{Name: "s", Type: "stdio"}},
		[]func(context.Context) (mcpsdk.Transport, error){dial})
	if len(outcomes) != 0 {
		t.Fatalf("NewManager: %+v", outcomes)
	}
	defer mgr.Close()

	reg := tool.NewRegistry()
	if outs := mgr.RegisterTools(reg); len(outs) != 0 {
		t.Fatalf("RegisterTools: %+v", outs)
	}

	// First call succeeds against dial #1.
	out, isErr := execProbe(ctx, reg, t)
	if isErr || out != "dial1-reply" {
		t.Fatalf("first call: IsError=%v Output=%q, want dial1-reply", isErr, out)
	}

	// Force the connection closed from the SERVER side.
	if err := ss1.Close(); err != nil {
		t.Fatalf("server-side close: %v", err)
	}

	// The very next call must trigger a lazy reconnect (backoff zero) and
	// succeed against dial #2 via the retry-once — not surface an error.
	out, isErr = execProbe(ctx, reg, t)
	if isErr {
		t.Fatalf("expected retry-once success after reconnect, got error output: %s", out)
	}
	if out != "dial2-reply" {
		t.Errorf("Output = %q, want dial #2's distinct reply %q", out, "dial2-reply")
	}
	if got := dialCalls.Load(); got != 2 {
		t.Errorf("dial factory called %d times, want exactly 2 (initial connect + one reconnect)", got)
	}
	if got := mgr.conns[0].status; got != "connected" {
		t.Errorf("conn.status = %q, want connected after a successful reconnect", got)
	}
}

// TestReconnect_Discrimination_PlainJSONRPCError_NoRedial proves the
// discrimination half of the matrix (J1/Decision 4): a tool handler that
// fails at the RPC-application level (a Go error returned from the handler,
// not a dropped transport) must never be mistaken for a dropped connection.
func TestReconnect_Discrimination_PlainJSONRPCError_NoRedial(t *testing.T) {
	ctx := context.Background()

	server := mcpsdk.NewServer(&mcpsdk.Implementation{Name: "s", Version: "v1"}, nil)
	server.AddTool(&mcpsdk.Tool{
		Name:        "boom",
		Description: "always fails at the RPC-application level",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{}},
	}, func(ctx context.Context, req *mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
		return nil, errors.New("boom: rpc-level failure")
	})
	_, ct := connectManagerInMemoryServer(t, server)

	var dialCalls atomic.Int32
	dial := func(context.Context) (mcpsdk.Transport, error) {
		dialCalls.Add(1)
		return ct, nil
	}

	mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{{Name: "s", Type: "stdio"}},
		[]func(context.Context) (mcpsdk.Transport, error){dial})
	if len(outcomes) != 0 {
		t.Fatalf("NewManager: %+v", outcomes)
	}
	defer mgr.Close()

	reg := tool.NewRegistry()
	if outs := mgr.RegisterTools(reg); len(outs) != 0 {
		t.Fatalf("RegisterTools: %+v", outs)
	}

	_, isErr := execTool(ctx, reg, t, "s__boom")
	if !isErr {
		t.Fatal("expected an error result for a plain RPC-application error, got success")
	}
	if got := dialCalls.Load(); got != 1 {
		t.Errorf("dial factory called %d times, want exactly 1 (no redial for a plain RPC error)", got)
	}
	if got := mgr.conns[0].status; got != "connected" {
		t.Errorf("conn.status = %q, want connected (a plain RPC error must not degrade the conn)", got)
	}
}

// TestReconnect_Discrimination_CtxCancelled_NoRedial proves the other half
// of the discrimination matrix: a call whose ctx is cancelled must never be
// mistaken for a dropped connection either, even though the server-side
// handler observes the SAME cancellation (via the SDK's own
// cancelled-notification forwarding) and returns ctx.Err().
func TestReconnect_Discrimination_CtxCancelled_NoRedial(t *testing.T) {
	ctx := context.Background()

	server := mcpsdk.NewServer(&mcpsdk.Implementation{Name: "s", Version: "v1"}, nil)
	server.AddTool(&mcpsdk.Tool{
		Name:        "slow",
		Description: "blocks until the caller gives up",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{}},
	}, func(ctx context.Context, req *mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	})
	_, ct := connectManagerInMemoryServer(t, server)

	var dialCalls atomic.Int32
	dial := func(context.Context) (mcpsdk.Transport, error) {
		dialCalls.Add(1)
		return ct, nil
	}

	mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{{Name: "s", Type: "stdio"}},
		[]func(context.Context) (mcpsdk.Transport, error){dial})
	if len(outcomes) != 0 {
		t.Fatalf("NewManager: %+v", outcomes)
	}
	defer mgr.Close()

	reg := tool.NewRegistry()
	if outs := mgr.RegisterTools(reg); len(outs) != 0 {
		t.Fatalf("RegisterTools: %+v", outs)
	}

	callCtx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	_, isErr := execTool(callCtx, reg, t, "s__slow")
	if !isErr {
		t.Fatal("expected an error result for a ctx-cancelled call, got success")
	}
	if got := dialCalls.Load(); got != 1 {
		t.Errorf("dial factory called %d times, want exactly 1 (no redial on ctx cancellation)", got)
	}
	if got := mgr.conns[0].status; got != "connected" {
		t.Errorf("conn.status = %q, want connected (ctx cancellation must not degrade the conn)", got)
	}
}

// TestReconnect_BackoffWindow_SkipsRedialUntilElapsed locks in the behavior
// of the backoffUntil "else" branch: after a successful reconnect sets
// backoffUntil to now+30s, a SECOND drop within that window must not trigger
// a second redial — the call simply fails fast with the connection-closed
// error, rather than each paying a fresh dial attempt.
func TestReconnect_BackoffWindow_SkipsRedialUntilElapsed(t *testing.T) {
	ctx := context.Background()

	ss1, ct1 := newReconnectTestServer(t, "s", "probe", "dial1-reply")
	ss2, ct2 := newReconnectTestServer(t, "s", "probe", "dial2-reply")

	var dialCalls atomic.Int32
	dial := func(context.Context) (mcpsdk.Transport, error) {
		n := dialCalls.Add(1)
		if n == 1 {
			return ct1, nil
		}
		if n == 2 {
			return ct2, nil
		}
		t.Errorf("dial factory called a 3rd time; the backoff window should have suppressed this redial")
		return ct2, nil
	}

	mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{{Name: "s", Type: "stdio"}},
		[]func(context.Context) (mcpsdk.Transport, error){dial})
	if len(outcomes) != 0 {
		t.Fatalf("NewManager: %+v", outcomes)
	}
	defer mgr.Close()

	reg := tool.NewRegistry()
	if outs := mgr.RegisterTools(reg); len(outs) != 0 {
		t.Fatalf("RegisterTools: %+v", outs)
	}

	// Prime dial #1, drop it, and let the first reconnect (zero backoff)
	// swap in dial #2.
	if _, isErr := execProbe(ctx, reg, t); isErr {
		t.Fatal("priming call against dial #1 unexpectedly failed")
	}
	if err := ss1.Close(); err != nil {
		t.Fatalf("server-side close (dial #1): %v", err)
	}
	out, isErr := execProbe(ctx, reg, t)
	if isErr || out != "dial2-reply" {
		t.Fatalf("first reconnect: IsError=%v Output=%q, want success with dial2-reply", isErr, out)
	}
	if got := dialCalls.Load(); got != 2 {
		t.Fatalf("dial factory called %d times after the first reconnect, want 2", got)
	}

	// Drop dial #2 immediately (well within the 30s backoff window the
	// first reconnect just set) and confirm the NEXT call fails fast
	// without attempting a third dial.
	if err := ss2.Close(); err != nil {
		t.Fatalf("server-side close (dial #2): %v", err)
	}
	_, isErr = execProbe(ctx, reg, t)
	if !isErr {
		t.Fatal("expected the call to fail while backoff is active (no server to serve it), got success")
	}
	if got := dialCalls.Load(); got != 2 {
		t.Errorf("dial factory called %d times, want still 2 (backoff window should suppress the 3rd redial)", got)
	}
	if got := mgr.conns[0].status; got != "degraded" {
		t.Errorf("conn.status = %q, want degraded (dropped again, but backoff suppressed recovery)", got)
	}
}

// TestReconnect_FailedConn_NeverGetsExecClosure pins the structural
// invariant: a conn that never leaves "failed" at startup has session == nil
// and contributes no tools, so RegisterTools never builds an exec closure
// for it — meaning reconnect is never invoked for a conn that was never
// healthy in the first place.
func TestReconnect_FailedConn_NeverGetsExecClosure(t *testing.T) {
	ctx := context.Background()
	sentinel := errors.New("reconnect: dial refused")

	mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{{Name: "down", Type: "stdio"}},
		[]func(context.Context) (mcpsdk.Transport, error){
			func(context.Context) (mcpsdk.Transport, error) { return nil, sentinel },
		})
	if len(outcomes) != 1 || outcomes[0].Name != "down" || outcomes[0].Stage != "connect" {
		t.Fatalf("NewManager: %+v", outcomes)
	}
	defer mgr.Close()

	if mgr.conns[0].session != nil {
		t.Error("a startup-failed conn must have a nil session")
	}
	if mgr.conns[0].status != "failed" {
		t.Errorf("conn.status = %q, want failed", mgr.conns[0].status)
	}

	reg := tool.NewRegistry()
	regOutcomes := mgr.RegisterTools(reg)
	if len(regOutcomes) != 0 {
		t.Fatalf("RegisterTools should have nothing to do for an all-failed manager, got %+v", regOutcomes)
	}
	if names := reg.Names(); len(names) != 0 {
		t.Errorf("expected zero registered tools for an all-failed manager, got %v", names)
	}
}

// TestReconnect_CloseVsSwapRace checks that Close() aborts and joins a
// reconnect dial while it is in flight: the dial is canceled before it can
// connect its transport, so no session is leaked or published as the conn's
// live session. The interleaving is forced by signaling dialStarted inside
// conn.dial (after reconnect unlocked c.mu) and calling Close while the dial
// is still blocked.
func TestReconnect_CloseVsSwapRace(t *testing.T) {
	ctx := context.Background()

	_, ct1 := newReconnectTestServer(t, "s", "probe", "dial1-reply")
	_, ct2 := newReconnectTestServer(t, "s2", "probe", "dial2-reply")

	var dial2Closes int32
	spiedCt2 := spyCloseTransport{inner: ct2, closes: &dial2Closes}

	mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{{Name: "s", Type: "stdio"}},
		[]func(context.Context) (mcpsdk.Transport, error){staticDial(ct1)})
	if len(outcomes) != 0 {
		t.Fatalf("NewManager: %+v", outcomes)
	}

	dialStarted := make(chan struct{})
	proceedDial := make(chan struct{})
	c := &mgr.conns[0]
	c.mu.Lock()
	c.dial = func(dialCtx context.Context) (mcpsdk.Transport, error) {
		close(dialStarted)
		select {
		case <-proceedDial:
			return spiedCt2, nil
		case <-dialCtx.Done():
			return nil, dialCtx.Err()
		}
	}
	c.mu.Unlock()

	var newSess *mcpsdk.ClientSession
	var ok bool
	done := make(chan struct{})
	go func() {
		defer close(done)
		newSess, ok = c.reconnect(ctx)
	}()

	<-dialStarted // reconnect has unlocked c.mu and is blocked inside the dial
	mgr.Close()   // aborts the flight and waits for its dial goroutine
	close(proceedDial)
	<-done

	if ok || newSess != nil {
		t.Errorf("reconnect should report failure with a nil session when Close() wins the race, got ok=%v, newSess=%v", ok, newSess)
	}
	if !c.closed {
		t.Error("conn.closed should be true after Close()")
	}
	if got := atomic.LoadInt32(&dial2Closes); got != 0 {
		t.Errorf("post-Close dial's session Close() called %d times, want 0 (dial aborted before connecting)", got)
	}
}

// TestReconnect_ConcurrentSameConn_NoClobberedSession: reconnect's own doc
// comment promises "the new session and true" on success, which the exec
// closure trusts for its retry-once. Two calls that each observed
// ErrConnectionClosed at nearly the same moment could both pass the
// closed/backoffUntil gate — backoffUntil is only updated once a dial
// finishes, so a second concurrent caller sees the SAME gate state the first
// one did — and both dial and swap. The second commit then treats the
// first's freshly-committed session as displaced and closes it, silently
// invalidating a session the first caller was already told ok=true to retry
// against.
//
// This test drives conn.reconnect directly (not through a triggering
// CallTool — more reliable to force concurrently) from two goroutines at
// once, with the dial itself artificially slowed well beyond the nanosecond
// cost of the gate's lock/check/unlock, so both goroutines are guaranteed to
// reach the gate before either could possibly have finished a dial —
// reproducing the race deterministically rather than leaving it to
// scheduler luck. It asserts the property the reconnect contract requires,
// regardless of mechanism: every caller that gets ok=true back has a session
// that is STILL c's live session once both attempts have finished — i.e., no
// caller is ever handed a session that a concurrent sibling then clobbers.
func TestReconnect_ConcurrentSameConn_NoClobberedSession(t *testing.T) {
	ctx := context.Background()

	client := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "evener", Version: "v1"}, nil)
	_, ct0 := newReconnectTestServer(t, "s0", "probe", "dial0-reply")
	sess0, err := client.Connect(ctx, ct0, nil)
	if err != nil {
		t.Fatalf("initial connect: %v", err)
	}

	_, ctA := newReconnectTestServer(t, "sA", "probe", "dialA-reply")
	_, ctB := newReconnectTestServer(t, "sB", "probe", "dialB-reply")

	c := &conn{name: "s", client: client, session: sess0}
	var dialN atomic.Int32
	c.dial = func(context.Context) (mcpsdk.Transport, error) {
		n := dialN.Add(1)
		// Widen the race window far beyond the nanosecond cost of the gate's
		// lock/check/unlock, so both goroutines are guaranteed to have
		// passed the gate before either of them gets here.
		time.Sleep(10 * time.Millisecond)
		if n == 1 {
			return ctA, nil
		}
		return ctB, nil
	}

	const goroutines = 2
	start := make(chan struct{})
	sessions := make([]*mcpsdk.ClientSession, goroutines)
	oks := make([]bool, goroutines)
	var wg sync.WaitGroup
	wg.Add(goroutines)
	for i := range goroutines {
		go func(i int) {
			defer wg.Done()
			<-start
			sessions[i], oks[i] = c.reconnect(ctx)
		}(i)
	}
	close(start)
	wg.Wait()

	c.mu.Lock()
	final := c.session
	c.mu.Unlock()
	defer func() {
		if final != nil {
			_ = final.Close()
		}
	}()

	successes := 0
	for i := range goroutines {
		if !oks[i] {
			continue
		}
		successes++
		if sessions[i] != final {
			t.Errorf("goroutine %d: reconnect() returned ok=true, but its session is no longer c's live session — a concurrent sibling clobbered it after telling this caller it could retry", i)
		}
	}
	if successes == 0 {
		t.Fatal("expected at least one of the concurrent reconnect attempts to succeed")
	}
}

// TestReconnect_DisplacedSessionClosedByReconnectItself pins that reconnect
// closes the session it displaces, once. The SDK closes a dropped connection's
// transport by itself, so a test that drops the connection cannot tell whose
// Close it saw. Here neither transport is ever dropped and reconnect is called
// directly, so only its own close of the old session can reach the spy.
func TestReconnect_DisplacedSessionClosedByReconnectItself(t *testing.T) {
	ctx := context.Background()

	client := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "evener", Version: "v1"}, nil)

	_, ctOld := newReconnectTestServer(t, "old", "probe", "old-reply")
	var oldCloses int32
	oldSess, err := client.Connect(ctx, spyCloseTransport{inner: ctOld, closes: &oldCloses}, nil)
	if err != nil {
		t.Fatalf("connect old session (healthy, never dropped): %v", err)
	}

	_, ctNew := newReconnectTestServer(t, "new", "probe", "new-reply")

	c := &conn{name: "s", client: client, session: oldSess, dial: staticDial(ctNew)}

	newSess, ok := c.reconnect(ctx)
	if !ok || newSess == nil {
		t.Fatalf("reconnect() = (%v, %v), want a non-nil session and ok=true — both the old and new transports are healthy, so there is no reason for this to fail", newSess, ok)
	}
	defer func() { _ = newSess.Close() }()

	if got := atomic.LoadInt32(&oldCloses); got != 1 {
		t.Errorf("displaced (old) session's underlying connection Close() called %d times, want exactly 1 — neither transport was ever dropped, so only reconnect's own old.Close() call can have done this", got)
	}
}

// TestReconnect_FailedReconnect_BackoffSuppressesImmediateRetry checks that
// backoffUntil is set not only after a SUCCESSFUL reconnect (see
// TestReconnect_BackoffWindow_SkipsRedialUntilElapsed) but also after a
// FAILED one, on the reasoning that a persistently-dead server shouldn't
// force every subsequent call to eat a fresh reconnectDialTimeout: after a
// reconnect attempt's dial itself fails, a SECOND call within the backoff
// window must not attempt a second redial — it must fail fast, surfacing its
// own error, exactly as the successful-reconnect backoff case already does.
func TestReconnect_FailedReconnect_BackoffSuppressesImmediateRetry(t *testing.T) {
	ctx := context.Background()

	ss1, ct1 := newReconnectTestServer(t, "s", "probe", "dial1-reply")
	dialErr := errors.New("reconnect: dial refused (server permanently down)")

	var dialCalls atomic.Int32
	dial := func(context.Context) (mcpsdk.Transport, error) {
		n := dialCalls.Add(1)
		if n == 1 {
			return ct1, nil
		}
		// Every reconnect attempt after the initial connect fails, as if the
		// server died and never came back.
		return nil, dialErr
	}

	// A fixed, non-advancing fake clock: the failure branch sets
	// backoffUntil = fakeNow + reconnectBackoff, and since fakeNow never
	// moves, a subsequent clock() read is ALWAYS strictly before that
	// deadline — deterministic regardless of real elapsed wall-clock time
	// under parallel test load. Replaces the previous reliance on real
	// wall-clock time staying well inside the 30s backoff window between
	// calls, which occasionally eroded under heavy CI/test parallelism
	// (see docs/superpowers/agent-handoff-notes.md).
	fakeNow := time.Unix(0, 0)
	clock := func() time.Time { return fakeNow }

	mgr, outcomes := newManagerWithClock(ctx, []mcpconfig.ServerConfig{{Name: "s", Type: "stdio"}},
		[]func(context.Context) (mcpsdk.Transport, error){dial}, clock)
	if len(outcomes) != 0 {
		t.Fatalf("NewManager: %+v", outcomes)
	}
	defer mgr.Close()

	reg := tool.NewRegistry()
	if outs := mgr.RegisterTools(reg); len(outs) != 0 {
		t.Fatalf("RegisterTools: %+v", outs)
	}

	if _, isErr := execProbe(ctx, reg, t); isErr {
		t.Fatal("priming call against dial #1 unexpectedly failed")
	}
	if err := ss1.Close(); err != nil {
		t.Fatalf("server-side close: %v", err)
	}

	// First post-drop call: triggers a reconnect attempt (dial #2), which
	// fails outright (dead server). The call must surface an error either way.
	if _, isErr := execProbe(ctx, reg, t); !isErr {
		t.Fatal("expected the call to fail: the server is down and reconnect's own dial fails too")
	}
	if got := dialCalls.Load(); got != 2 {
		t.Fatalf("dial factory called %d times after the first failed reconnect, want 2", got)
	}

	// Second post-drop call, still well within the failure-branch backoff
	// window: must NOT attempt another redial — it should fail fast without
	// paying a second dial timeout.
	if _, isErr := execProbe(ctx, reg, t); !isErr {
		t.Fatal("expected the call to still fail (dead server)")
	}
	if got := dialCalls.Load(); got != 2 {
		t.Errorf("dial factory called %d times, want still 2 — the failure-branch backoff should have suppressed this 3rd redial attempt", got)
	}
	if got := mgr.conns[0].status; got != "degraded" {
		t.Errorf("conn.status = %q, want degraded", got)
	}
}

// TestReconnect_ClearsReconnectingFlagOnFailure pins that a failed reconnect
// attempt (dial error) always leaves c.reconnecting cleared, so a future call
// is free to try again instead of wedging the conn forever.
func TestReconnect_ClearsReconnectingFlagOnFailure(t *testing.T) {
	c := &conn{status: "connected", client: nil}
	c.dial = func(context.Context) (mcpsdk.Transport, error) { return nil, errors.New("dial refused") }
	_, ok := c.reconnect(context.Background())
	if ok {
		t.Fatal("reconnect should fail when dial fails")
	}
	c.mu.Lock()
	stuck := c.reconnecting
	c.mu.Unlock()
	if stuck {
		t.Fatal("reconnecting flag left set after a failed reconnect — a future call would wedge")
	}
}

func TestReconnectNoticePrecedesFailedRetry(t *testing.T) {
	t.Parallel()
	for _, rpcError := range []bool{false, true} {
		t.Run(fmt.Sprintf("rpc-error-%v", rpcError), func(t *testing.T) {
			ctx := context.Background()
			ss1, ct1 := newReconnectTestServer(t, "s", "probe", "initial")
			t.Cleanup(func() { _ = ss1.Close() })
			var notices, retries atomic.Int32
			server := mcpsdk.NewServer(&mcpsdk.Implementation{Name: "s", Version: "v1"}, nil)
			server.AddTool(&mcpsdk.Tool{Name: "probe", InputSchema: map[string]any{"type": "object"}},
				func(context.Context, *mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
					if notices.Load() != 1 {
						t.Error("retry reached the server before the connection recovery notice")
					}
					retries.Add(1)
					if rpcError {
						return nil, errors.New("retry-failure-sentinel")
					}
					return &mcpsdk.CallToolResult{IsError: true, Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: "retry-failure-sentinel"}}}, nil
				})
			ss2, ct2 := connectManagerInMemoryServer(t, server)
			t.Cleanup(func() { _ = ss2.Close() })
			var dials atomic.Int32
			mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{{Name: "s", Type: "stdio"}},
				[]func(context.Context) (mcpsdk.Transport, error){func(context.Context) (mcpsdk.Transport, error) {
					if dials.Add(1) == 1 {
						return ct1, nil
					}
					return ct2, nil
				}})
			if len(outcomes) != 0 {
				t.Fatal(outcomes)
			}
			t.Cleanup(mgr.Close)
			mgr.OnReconnect = func(name string) {
				if name != "s" {
					t.Errorf("recovered server = %q", name)
				}
				notices.Add(1)
			}
			reg := tool.NewRegistry()
			if outcomes := mgr.RegisterTools(reg); len(outcomes) != 0 {
				t.Fatal(outcomes)
			}
			if err := ss1.Close(); err != nil {
				t.Fatal(err)
			}
			out, isError := execProbe(ctx, reg, t)
			if !isError || !strings.Contains(out, "retry-failure-sentinel") {
				t.Fatalf("failed retry lost: IsError=%v Output=%q", isError, out)
			}
			if dials.Load() != 2 || notices.Load() != 1 || retries.Load() != 1 {
				t.Fatalf("dials=%d notices=%d retries=%d, want 2/1/1", dials.Load(), notices.Load(), retries.Load())
			}
		})
	}
}

// TestRedial_NewManager_CallsDialFactoryExactlyOnce constructs a manager via
// a factory slice and asserts the factory is called exactly once for the
// initial connect, and that the successful conn stores it.
func TestRedial_NewManager_CallsDialFactoryExactlyOnce(t *testing.T) {
	ctx := context.Background()
	ct := newParallelTestServer(t, "r1", "t1")

	var calls atomic.Int32
	spy := func(context.Context) (mcpsdk.Transport, error) {
		calls.Add(1)
		return ct, nil
	}

	mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{
		{Name: "r1", Type: "stdio"},
	}, []func(context.Context) (mcpsdk.Transport, error){spy})
	if len(outcomes) != 0 {
		t.Fatalf("NewManager: %+v", outcomes)
	}
	defer mgr.Close()

	if got := calls.Load(); got != 1 {
		t.Errorf("dial factory called %d times, want exactly 1", got)
	}
	if mgr.conns[0].dial == nil {
		t.Error("conn.dial should be stored after a successful connect")
	}
}

// TestRedial_FailedConn_StillStoresDial checks a conn whose initial connect
// fails must still retain its dial factory. Losing dial on failure would make
// the most-needed case (a server that's currently down) unable to ever
// recover.
func TestRedial_FailedConn_StillStoresDial(t *testing.T) {
	ctx := context.Background()
	sentinel := errors.New("redial: dial refused")

	var calls atomic.Int32
	spy := func(context.Context) (mcpsdk.Transport, error) {
		calls.Add(1)
		return nil, sentinel
	}

	mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{
		{Name: "r2", Type: "stdio"},
	}, []func(context.Context) (mcpsdk.Transport, error){spy})
	if len(outcomes) != 1 || outcomes[0].Name != "r2" || outcomes[0].Stage != "connect" {
		t.Fatalf("want one connect outcome for %q, got %+v", "r2", outcomes)
	}
	defer mgr.Close()

	if got := calls.Load(); got != 1 {
		t.Errorf("dial factory called %d times, want exactly 1", got)
	}
	if mgr.conns[0].dial == nil {
		t.Error("conn.dial should be stored even when the initial connect fails")
	}
}

// TestMCPManager_ChannelBError_IsErrorTypedResult verifies that a Channel-B
// error (CallToolResult.IsError==true, e.g. a Linear 400) reaches
// tool.Registry.ExecuteCall as an error-typed ExecResult, not a green
// success carrying the error text.
func TestMCPManager_ChannelBError_IsErrorTypedResult(t *testing.T) {
	ctx := context.Background()
	server := mcpsdk.NewServer(&mcpsdk.Implementation{Name: "s", Version: "v1"}, nil)
	server.AddTool(&mcpsdk.Tool{
		Name:        "fail",
		Description: "Always reports a server-side error",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{}},
	}, func(ctx context.Context, req *mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
		return &mcpsdk.CallToolResult{
			IsError: true,
			Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: "boom: upstream 400"}},
		}, nil
	})
	st, ct := mcpsdk.NewInMemoryTransports()
	if _, err := server.Connect(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	mgr, err := NewManager(ctx, []mcpconfig.ServerConfig{{Name: "s", Type: "stdio"}}, []func(context.Context) (mcpsdk.Transport, error){staticDial(ct)})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.Close()
	reg := tool.NewRegistry()
	if err := mgr.RegisterTools(reg); err != nil {
		t.Fatalf("RegisterTools: %v", err)
	}
	res := reg.ExecuteCall(ctx, &agenttest.FakeEnv{WorkDir: t.TempDir()}, llm.ToolCallData{
		ID: "c", Name: "s__fail", Arguments: json.RawMessage(`{}`),
	})
	if !res.IsError {
		t.Fatalf("Channel-B error rendered as success: IsError=false, output=%q", res.Output)
	}
	if !strings.Contains(res.Output, "boom: upstream 400") {
		t.Errorf("error body missing from result: %q", res.Output)
	}

	// Task 13: the conn's live Servers() snapshot must surface the
	// Channel-B failure as Error text, without demoting Status — the
	// server is still reachable and responding, just reporting an
	// application-level error for this call.
	servers := mgr.Servers()
	if len(servers) != 1 {
		t.Fatalf("expected 1 server, got %d", len(servers))
	}
	if servers[0].Status != "connected" {
		t.Errorf("status = %q, want connected (Channel-B failure must not demote)", servers[0].Status)
	}
	if !strings.Contains(servers[0].Error, "upstream 400") {
		t.Errorf("Error = %q, want it to contain %q", servers[0].Error, "upstream 400")
	}
}

// TestConnMutex_ServersAndCloseConcurrent: Servers() reads live per-conn
// state instead of copying a conn (and its mutex) by value. Servers() and
// Close() are called concurrently from two goroutines; under -race, any
// unsynchronized access to conn's session/status/closed fields must be
// caught. Afterward, Servers() must still return the server's row (status may
// read "connected" or "failed" depending on scheduling, but must never panic
// or produce a torn read), and the conn must be marked closed.
func TestConnMutex_ServersAndCloseConcurrent(t *testing.T) {
	ctx := context.Background()
	ct := newParallelTestServer(t, "s1", "t1")

	mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{
		{Name: "s1", Type: "stdio"},
	}, []func(context.Context) (mcpsdk.Transport, error){staticDial(ct)})
	if len(outcomes) != 0 {
		t.Fatalf("NewManager: %+v", outcomes)
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for range 50 {
			_ = mgr.Servers()
		}
	}()
	go func() {
		defer wg.Done()
		mgr.Close()
	}()
	wg.Wait()

	// Post-Close: Servers() must still return the server's row without
	// panicking or a torn read, and Close must have marked the conn closed.
	servers := mgr.Servers()
	if len(servers) != 1 || servers[0].Name != "s1" {
		t.Fatalf("Servers() after Close = %+v, want one row named s1", servers)
	}
	if servers[0].Status != "connected" && servers[0].Status != "failed" {
		t.Errorf("Servers()[0].Status = %q, want connected or failed", servers[0].Status)
	}
	if !mgr.conns[0].closed {
		t.Error("conn.closed should be true after Close()")
	}
}
