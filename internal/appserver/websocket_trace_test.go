package appserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/testwait"
)

type decodedWebSocketTraceRecord struct {
	Timestamp  string  `json:"timestamp"`
	Connection string  `json:"connection"`
	Event      string  `json:"event"`
	Direction  string  `json:"direction"`
	Bytes      *int    `json:"bytes"`
	Frame      *string `json:"frame"`
	Error      string  `json:"error"`
}

type failingTraceWriteCloser struct {
	err error
}

func (w failingTraceWriteCloser) Write([]byte) (int, error) { return 0, w.err }
func (w failingTraceWriteCloser) Close() error              { return nil }

func TestNewWebSocketTraceCreatesPrivateFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "trace.jsonl")
	trace, err := NewWebSocketTrace(path)
	if err != nil {
		t.Fatalf("NewWebSocketTrace: %v", err)
	}
	if err := trace.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat trace: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("trace permissions = %04o, want 0600", got)
	}
}

func TestNewWebSocketTraceRefusesExistingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "trace.jsonl")
	if err := os.WriteFile(path, []byte("keep me"), 0o600); err != nil {
		t.Fatalf("seed existing file: %v", err)
	}

	trace, err := NewWebSocketTrace(path)
	if err == nil {
		trace.Close() //nolint:errcheck // failure cleanup
		t.Fatal("NewWebSocketTrace succeeded for an existing file")
	}
	got, readErr := os.ReadFile(path)
	if readErr != nil {
		t.Fatalf("read existing file: %v", readErr)
	}
	if string(got) != "keep me" {
		t.Fatalf("existing file = %q, want unchanged content", got)
	}
}

func TestWebSocketTraceRecordsPerConnectionFrameDetails(t *testing.T) {
	path := filepath.Join(t.TempDir(), "trace.jsonl")
	trace, err := NewWebSocketTrace(path)
	if err != nil {
		t.Fatalf("NewWebSocketTrace: %v", err)
	}
	trace.now = func() time.Time {
		return time.Date(2026, time.August, 31, 21, 0, 0, 123456789, time.UTC)
	}

	observer := trace.Observer("conn-9")
	observer.RecordRecv([]byte(`{ "method": "ping" }`))
	observer.RecordSend([]byte(`{"id":9,"result":{}}`))
	if err := trace.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	records := readWebSocketTraceRecords(t, path)
	if len(records) != 2 {
		t.Fatalf("record count = %d, want 2: %+v", len(records), records)
	}
	wantTimestamp := "2026-08-31T21:00:00.123456789Z"
	wantFrames := []struct {
		direction string
		bytes     int
		frame     string
	}{
		{direction: "browser_to_hub", bytes: 20, frame: `{ "method": "ping" }`},
		{direction: "hub_to_browser", bytes: 20, frame: `{"id":9,"result":{}}`},
	}
	for i, want := range wantFrames {
		got := records[i]
		if got.Timestamp != wantTimestamp || got.Connection != "conn-9" || got.Event != "frame" || got.Direction != want.direction {
			t.Errorf("record %d identity = %+v, want timestamp=%q connection=conn-9 event=frame direction=%q", i, got, wantTimestamp, want.direction)
		}
		if got.Bytes == nil || *got.Bytes != want.bytes {
			t.Errorf("record %d bytes = %v, want %d", i, got.Bytes, want.bytes)
		}
		if got.Frame == nil || *got.Frame != want.frame {
			t.Errorf("record %d frame = %v, want %q", i, got.Frame, want.frame)
		}
	}
}

func TestWebSocketTraceRecordsConnectionLifecycle(t *testing.T) {
	path := filepath.Join(t.TempDir(), "trace.jsonl")
	trace, err := NewWebSocketTrace(path)
	if err != nil {
		t.Fatalf("NewWebSocketTrace: %v", err)
	}
	trace.now = func() time.Time {
		return time.Date(2026, time.August, 31, 21, 5, 0, 0, time.UTC)
	}

	trace.ConnectionOpened("conn-4")
	trace.ConnectionClosed("conn-4", errors.New("peer vanished"))
	if err := trace.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	records := readWebSocketTraceRecords(t, path)
	if len(records) != 2 {
		t.Fatalf("record count = %d, want 2: %+v", len(records), records)
	}
	if got := records[0]; got.Connection != "conn-4" || got.Event != "open" || got.Direction != "" || got.Bytes != nil || got.Frame != nil || got.Error != "" {
		t.Errorf("open record = %+v, want lifecycle-only conn-4 open", got)
	}
	if got := records[1]; got.Connection != "conn-4" || got.Event != "close" || got.Error != "peer vanished" || got.Direction != "" || got.Bytes != nil || got.Frame != nil {
		t.Errorf("close record = %+v, want conn-4 close with error", got)
	}
}

func TestWebSocketTraceRedactsMCPOAuthCredentials(t *testing.T) {
	path := filepath.Join(t.TempDir(), "trace.jsonl")
	trace, err := NewWebSocketTrace(path)
	if err != nil {
		t.Fatalf("NewWebSocketTrace: %v", err)
	}
	observer := trace.Observer("conn-redact")
	const (
		directSecret   = "direct-client-secret"
		wrappedSecret  = "wrapped-client-secret"
		arraySecret    = "array-client-secret"
		redirectCode   = "wrapped-auth-code"
		redirectState  = "wrapped-auth-state"
		redirectURLVal = "http://127.0.0.1:18901/mcp-oauth/callback?code=" + redirectCode + "&state=" + redirectState
	)
	directLogin := []byte(`{"id":1,"method":"mcpServer/oauth/login","params":{"name":"alpha","clientId":"client-id","clientSecret":"` + directSecret + `"}}`)
	wrappedLogin := []byte(`{"id":2,"method":"evener/host/request","params":{"host":"m4","method":"mcpServer/oauth/login","params":{"name":"alpha","clientId":"client-id","clientSecret":"` + wrappedSecret + `"}}}`)
	wrappedComplete := []byte(`{"id":3,"method":"evener/host/request","params":{"host":"m4","method":"mcpServer/oauth/complete","params":{"name":"alpha","flowId":"flow-1","redirectUrl":"` + redirectURLVal + `"}}}`)
	nestedArray := []byte(`{"id":4,"method":"evener/host/request","params":{"host":"m4","method":"mcpServer/oauth/login","params":{"items":[{"clientSecret":"` + arraySecret + `","name":"nested"}]}}}`)
	unrelated := []byte(`{"id":5,"method":"ping","params":{"nested":[1,2]}}`)
	malformed := []byte(`{not-json`)
	frames := [][]byte{directLogin, wrappedLogin, wrappedComplete, nestedArray, unrelated, malformed}
	for _, frame := range frames {
		observer.RecordRecv(frame)
	}
	if err := trace.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read trace: %v", err)
	}
	for _, secret := range []string{directSecret, wrappedSecret, arraySecret, redirectCode, redirectState} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("trace leaked %q: %s", secret, raw)
		}
	}
	records := readWebSocketTraceRecords(t, path)
	if len(records) != len(frames) {
		t.Fatalf("record count = %d, want %d: %+v", len(records), len(frames), records)
	}
	for i, record := range records {
		if record.Bytes == nil || *record.Bytes != len(frames[i]) {
			t.Fatalf("record %d bytes = %v, want original length %d", i, record.Bytes, len(frames[i]))
		}
		if record.Frame == nil {
			t.Fatalf("record %d frame = nil", i)
		}
	}

	var direct struct {
		Method string `json:"method"`
		Params struct {
			Name         string `json:"name"`
			ClientID     string `json:"clientId"`
			ClientSecret string `json:"clientSecret"`
		} `json:"params"`
	}
	if err := json.Unmarshal([]byte(*records[0].Frame), &direct); err != nil {
		t.Fatalf("decode direct frame: %v", err)
	}
	if direct.Method != "mcpServer/oauth/login" || direct.Params.Name != "alpha" || direct.Params.ClientID != "client-id" || direct.Params.ClientSecret == directSecret {
		t.Fatalf("direct frame = %+v, want non-sensitive fields preserved and secret removed", direct)
	}

	var wrapped struct {
		Method string `json:"method"`
		Params struct {
			Host   string `json:"host"`
			Method string `json:"method"`
			Params struct {
				Name        string `json:"name"`
				ClientID    string `json:"clientId"`
				FlowID      string `json:"flowId"`
				RedirectURL string `json:"redirectUrl"`
				Items       []struct {
					Name         string `json:"name"`
					ClientSecret string `json:"clientSecret"`
				} `json:"items"`
			} `json:"params"`
		} `json:"params"`
	}
	if err := json.Unmarshal([]byte(*records[1].Frame), &wrapped); err != nil {
		t.Fatalf("decode wrapped login frame: %v", err)
	}
	if wrapped.Method != "evener/host/request" || wrapped.Params.Host != "m4" || wrapped.Params.Method != "mcpServer/oauth/login" ||
		wrapped.Params.Params.Name != "alpha" || wrapped.Params.Params.ClientID != "client-id" {
		t.Fatalf("wrapped login frame = %+v, want non-sensitive fields preserved", wrapped)
	}
	if err := json.Unmarshal([]byte(*records[2].Frame), &wrapped); err != nil {
		t.Fatalf("decode wrapped complete frame: %v", err)
	}
	if wrapped.Params.Host != "m4" || wrapped.Params.Method != "mcpServer/oauth/complete" ||
		wrapped.Params.Params.Name != "alpha" || wrapped.Params.Params.FlowID != "flow-1" ||
		wrapped.Params.Params.RedirectURL == redirectURLVal {
		t.Fatalf("wrapped complete frame = %+v, want non-sensitive fields preserved and redirect removed", wrapped)
	}
	if err := json.Unmarshal([]byte(*records[3].Frame), &wrapped); err != nil {
		t.Fatalf("decode nested array frame: %v", err)
	}
	if len(wrapped.Params.Params.Items) != 1 || wrapped.Params.Params.Items[0].Name != "nested" || wrapped.Params.Params.Items[0].ClientSecret == arraySecret {
		t.Fatalf("nested array frame = %+v, want item preserved and secret removed", wrapped.Params.Params.Items)
	}
	if got := *records[4].Frame; got != string(unrelated) {
		t.Fatalf("unrelated frame = %q, want unchanged %q", got, unrelated)
	}
	if got := *records[5].Frame; got != string(malformed) {
		t.Fatalf("malformed frame = %q, want unchanged %q", got, malformed)
	}
}

func TestWebSocketTraceCloseReportsWriteFailure(t *testing.T) {
	want := errors.New("disk full")
	trace := &WebSocketTrace{
		file: failingTraceWriteCloser{err: want},
		now:  time.Now,
	}

	trace.ConnectionOpened("conn-1")
	if err := trace.Close(); !errors.Is(err, want) {
		t.Fatalf("Close error = %v, want write failure %v", err, want)
	}
}

func TestServeWebSocketTraceSeparatesConnections(t *testing.T) {
	path := filepath.Join(t.TempDir(), "trace.jsonl")
	trace, err := NewWebSocketTrace(path)
	if err != nil {
		t.Fatalf("NewWebSocketTrace: %v", err)
	}
	server := NewServer(ServerConfig{
		ServerName:     "test-server",
		Version:        "test",
		SourceID:       "local",
		WebSocketTrace: trace,
	})
	httpServer := httptest.NewServer(http.HandlerFunc(server.ServeWebSocket))

	ctx := context.Background()
	url := "ws" + strings.TrimPrefix(httpServer.URL, "http")
	first := dialTraceWebSocket(ctx, t, url, httpServer.Client())
	second := dialTraceWebSocket(ctx, t, url, httpServer.Client())
	requests := []string{
		`{"id":41,"method":"initialize","params":{"protocolVersion":"evener-appwire-v7"}}`,
		`{"id":42,"method":"initialize","params":{"protocolVersion":"evener-appwire-v7"}}`,
	}
	for i, conn := range []*websocket.Conn{first, second} {
		if err := conn.Write(ctx, websocket.MessageText, []byte(requests[i])); err != nil {
			t.Fatalf("connection %d write: %v", i, err)
		}
		if _, _, err := conn.Read(ctx); err != nil {
			t.Fatalf("connection %d read: %v", i, err)
		}
	}
	if err := first.Close(websocket.StatusNormalClosure, ""); err != nil {
		t.Fatalf("close first: %v", err)
	}
	if err := second.Close(websocket.StatusNormalClosure, ""); err != nil {
		t.Fatalf("close second: %v", err)
	}
	// ServeWebSocket writes its close record from a defer that only runs once
	// the handler goroutine finishes teardown. That goroutine's completion is
	// independent of the client-side Close calls above: websocket.Accept
	// hijacks the connection immediately, so httptest.Server's own shutdown
	// bookkeeping stops tracking it long before the handler actually returns,
	// and httpServer.Close below won't wait for it either. Wait for every
	// connection's close record to land before stopping the trace, or
	// trace.Close can race the still-running handler and silently drop it
	// (WebSocketTrace.record discards writes once closed).
	var records []decodedWebSocketTraceRecord
	testwait.Until(t, "both connections' open, outbound frame, and close records to land in the trace", func() bool {
		records = readWebSocketTraceRecords(t, path)
		byConnection, _ := groupWebSocketTraceRecordsByConnection(records)
		if len(byConnection) != 2 {
			return false
		}
		for _, conn := range byConnection {
			if !conn.sawOpen || !conn.sawClose || !conn.sawOutbound {
				return false
			}
		}
		return true
	})
	httpServer.Close()
	if err := trace.Close(); err != nil {
		t.Fatalf("close trace: %v", err)
	}

	records = readWebSocketTraceRecords(t, path)
	byConnection, seenRequests := groupWebSocketTraceRecordsByConnection(records)
	if len(byConnection) != 2 {
		t.Fatalf("traced connections = %d, want 2: %+v", len(byConnection), records)
	}
	for connection, conn := range byConnection {
		if !conn.sawOpen || !conn.sawClose || !conn.sawOutbound {
			t.Errorf("connection %q records = %+v, want open, outbound frame, and close", connection, conn.records)
		}
	}
	for _, request := range requests {
		if !seenRequests[request] {
			t.Errorf("missing exact inbound request %q in trace", request)
		}
	}
}

// webSocketTraceConnection is one connection's trace records plus whether
// its lifecycle events (open, an outbound frame, close) were all seen.
type webSocketTraceConnection struct {
	records                        []decodedWebSocketTraceRecord
	sawOpen, sawClose, sawOutbound bool
}

// groupWebSocketTraceRecordsByConnection groups trace records by connection
// and classifies each connection's lifecycle coverage, alongside the exact
// inbound request payloads seen across all connections.
func groupWebSocketTraceRecordsByConnection(records []decodedWebSocketTraceRecord) (byConnection map[string]*webSocketTraceConnection, seenRequests map[string]bool) {
	byConnection = make(map[string]*webSocketTraceConnection)
	seenRequests = make(map[string]bool)
	for _, record := range records {
		conn := byConnection[record.Connection]
		if conn == nil {
			conn = &webSocketTraceConnection{}
			byConnection[record.Connection] = conn
		}
		conn.records = append(conn.records, record)
		switch {
		case record.Event == "open":
			conn.sawOpen = true
		case record.Event == "close":
			conn.sawClose = true
		case record.Event == "frame" && record.Direction == "hub_to_browser":
			conn.sawOutbound = true
		case record.Event == "frame" && record.Direction == "browser_to_hub" && record.Frame != nil:
			seenRequests[*record.Frame] = true
		}
	}
	return byConnection, seenRequests
}

func TestServerShutdownDrainsOpenTracedWebSocket(t *testing.T) {
	testServerShutdownDrainsOpenTracedWebSocket(t, false)
}

func TestServerShutdownBeforeTracedWebSocketReceive(t *testing.T) {
	testServerShutdownDrainsOpenTracedWebSocket(t, true)
}

func TestWebSocketReceiveCloseModes(t *testing.T) {
	exerciseReceiveLoops(t)
}

type stackTransport struct {
	messages []appwire.Message
	err      error
}

func (s *stackTransport) Send(context.Context, appwire.Message) error { return nil }
func (s *stackTransport) Recv(context.Context) (appwire.Message, error) {
	if len(s.messages) == 0 {
		return appwire.Message{}, s.err
	}
	msg := s.messages[0]
	s.messages = s.messages[1:]
	return msg, nil
}

// ctxTransport adapts stackTransport to the receive loop's termination
// contract: Recv must fail once the dispatch policy cancels the connection
// context, the way the real websocket transport's read does. A transport whose
// Recv keeps returning (Message{}, nil) after cancellation would spin the
// receive loop forever — the loop only exits via a Recv error.
type ctxTransport struct {
	stackTransport
	ctx context.Context
}

func (s *ctxTransport) Recv(ctx context.Context) (appwire.Message, error) {
	if len(s.messages) == 0 {
		<-s.ctx.Done()
		if s.err != nil {
			return appwire.Message{}, s.err
		}
		return appwire.Message{}, context.Canceled
	}
	return s.stackTransport.Recv(ctx)
}

type stackCloser struct {
	closes    int
	immediate int
}

func (s *stackCloser) Close(websocket.StatusCode, string) error { s.closes++; return nil }
func (s *stackCloser) CloseNow() error                          { s.immediate++; return nil }

func exerciseReceiveLoops(t *testing.T) {
	t.Helper()
	s := NewServer(ServerConfig{})
	c := s.NewConnection("recv")
	closer := &stackCloser{}
	normal := websocket.CloseError{Code: websocket.StatusNormalClosure}
	if err := runWebSocketReceiveLoop(context.Background(), closer, &stackTransport{
		messages: []appwire.Message{appwire.NotificationMessage("ignored", nil)},
		err:      normal,
	}, c, newWebSocketReadGate()); err != nil {
		t.Fatalf("normal receive loop error = %v", err)
	}
	if closer.closes != 0 {
		t.Fatalf("normal receive close count = %d", closer.closes)
	}
	recvErr := errors.New("recv")
	if err := runWebSocketReceiveLoop(context.Background(), closer, &stackTransport{err: recvErr}, c, newWebSocketReadGate()); !errors.Is(err, recvErr) {
		t.Fatalf("abnormal receive loop error = %v, want %v", err, recvErr)
	}
	if closer.closes != 1 {
		t.Fatalf("abnormal receive close count = %d", closer.closes)
	}
	if closer.immediate != 0 {
		t.Fatalf("noncancelled immediate close count = %d", closer.immediate)
	}
	c.closeSend()
	ctx, cancel := context.WithCancel(context.Background())
	c.setCancel(cancel)
	transport := &ctxTransport{ctx: ctx}
	transport.messages = []appwire.Message{appwire.RequestMessage(appwire.NewIntID(1), appwire.MethodPing, nil)}
	if err := runWebSocketReceiveLoop(ctx, closer, transport, c, newWebSocketReadGate()); err != nil {
		t.Fatalf("closed-send receive loop error = %v", err)
	}
	if closer.closes != 1 || closer.immediate != 1 {
		t.Fatalf("cancelled close counts = graceful %d, immediate %d", closer.closes, closer.immediate)
	}
}

type shutdownQueueTransport struct {
	webSocketTransport
	overflowReceived chan struct{}
}

func (w *shutdownQueueTransport) Recv(ctx context.Context) (appwire.Message, error) {
	msg, err := w.webSocketTransport.Recv(ctx)
	if msg.Request != nil && msg.Request.Method == "test/overflow" {
		close(w.overflowReceived)
	}
	return msg, err
}

func TestServerShutdownWithFullWebSocketRequestQueue(t *testing.T) {
	server := NewServer(ServerConfig{ServerName: "test-server", SourceID: "local"})
	server.requestQueueCapacity = 1
	entered, release := make(chan struct{}), make(chan struct{})
	server.Router().Handle("test/block", func(context.Context, json.RawMessage) (any, error) {
		close(entered)
		<-release
		return nil, nil
	})
	overflowReceived := make(chan struct{})
	server.wrapWebSocketTransport = func(inner webSocketTransport) webSocketTransport {
		return &shutdownQueueTransport{webSocketTransport: inner, overflowReceived: overflowReceived}
	}
	httpServer := httptest.NewServer(http.HandlerFunc(server.ServeWebSocket))
	defer httpServer.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	conn := dialTraceWebSocket(ctx, t, "ws"+strings.TrimPrefix(httpServer.URL, "http"), httpServer.Client())
	defer conn.CloseNow()
	defer close(release)
	write := func(frame string) {
		t.Helper()
		if err := conn.Write(ctx, websocket.MessageText, []byte(frame)); err != nil {
			t.Fatal(err)
		}
	}
	write(`{"id":1,"method":"initialize","params":{"protocolVersion":"` + appwire.ProtocolVersion + `"}}`)
	if _, _, err := conn.Read(ctx); err != nil {
		t.Fatal(err)
	}
	write(`{"id":2,"method":"test/block"}`)
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("worker did not enter blocking request")
	}
	write(`{"id":3,"method":"test/queued"}`)
	write(`{"id":4,"method":"test/overflow"}`)
	select {
	case <-overflowReceived:
	case <-ctx.Done():
		t.Fatal("receive loop did not reach full queue")
	}
	_, frame, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("read overflow refusal: %v", err)
	}
	var refusal appwire.Message
	if err := json.Unmarshal(frame, &refusal); err != nil {
		t.Fatalf("decode overflow refusal: %v", err)
	}
	requireQueueRefusal(t, "overflow before shutdown", refusal, 4, "", appwire.RetryDispositionNone)
	// The serial worker remains blocked and the preceding request fills its
	// only queue slot. Shutdown must close the connection without releasing it.
	shutdownCtx, shutdownCancel := context.WithTimeout(ctx, 2*time.Second)
	defer shutdownCancel()
	if err := server.Shutdown(shutdownCtx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if _, _, err := conn.Read(shutdownCtx); err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("peer read after shutdown = %v, want closed socket", err)
	}
}

// A canceled receive may return before entering the socket read (for example,
// while acquiring coder/websocket's read lock), leaving the socket open. Keep
// the real initialization exchange, then deterministically select that boundary.
type shutdownBeforeReceiveTransport struct {
	webSocketTransport
	initialized bool
}

func (w *shutdownBeforeReceiveTransport) Recv(ctx context.Context) (appwire.Message, error) {
	if !w.initialized {
		w.initialized = true
		return w.webSocketTransport.Recv(ctx)
	}
	<-ctx.Done()
	return appwire.Message{}, ctx.Err()
}

// tracedWebSocketShutdownTripwire bounds the traced-shutdown tests' wait for
// the connection to drain. It is a tripwire, never the synchronisation
// mechanism: server.Shutdown already awaits the real completion -- it blocks
// on webSocketDrained, which the connection handler closes only after writing
// the traced close record and unregistering. The ceiling exists only so a
// genuine hang fails the test instead of blocking forever, and it sits far
// above the expected drain time so scheduler contention under -race cannot
// turn a slow drain into a false failure (#907). Do not tune it toward the
// real drain time; the wait itself is the real completion.
const tracedWebSocketShutdownTripwire = 90 * time.Second

func testServerShutdownDrainsOpenTracedWebSocket(t *testing.T, beforeReceive bool) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "trace.jsonl")
	trace, err := NewWebSocketTrace(path)
	if err != nil {
		t.Fatalf("NewWebSocketTrace: %v", err)
	}
	server := NewServer(ServerConfig{
		ServerName:     "test-server",
		Version:        "test",
		SourceID:       "local",
		WebSocketTrace: trace,
	})
	if beforeReceive {
		server.wrapWebSocketTransport = func(inner webSocketTransport) webSocketTransport {
			return &shutdownBeforeReceiveTransport{webSocketTransport: inner}
		}
	}
	httpServer := httptest.NewServer(http.HandlerFunc(server.ServeWebSocket))
	defer httpServer.Close()

	ctx := context.Background()
	conn := dialTraceWebSocket(ctx, t, "ws"+strings.TrimPrefix(httpServer.URL, "http"), httpServer.Client())
	defer conn.CloseNow()
	request := []byte(`{"id":51,"method":"initialize","params":{"protocolVersion":"evener-appwire-v7"}}`)
	if err := conn.Write(ctx, websocket.MessageText, request); err != nil {
		t.Fatalf("write initialize: %v", err)
	}
	if _, _, err := conn.Read(ctx); err != nil {
		t.Fatalf("read initialize response: %v", err)
	}
	// The traced connection must be registered before shutdown, or Shutdown
	// returns immediately and the test exercises nothing but its own setup.
	registeredConnection(t, server)

	// Await the real completion instead of a wall-clock budget: server.Shutdown
	// returns as soon as the connection handler finishes draining, and that
	// handler writes the traced close record before it does, so both conditions
	// this test covers -- the traced socket reported closed and Shutdown
	// returned -- are awaited, not timed. A deadline tuned near the drain's
	// real time flaked under -race on a loaded runner (#907); the tripwire
	// below only bounds a genuine hang.
	shutdownDone := make(chan error, 1)
	go func() { shutdownDone <- server.Shutdown(context.Background()) }()
	select {
	case err := <-shutdownDone:
		if err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
	case <-time.After(tracedWebSocketShutdownTripwire):
		t.Fatalf("Shutdown did not drain the traced connection within %s", tracedWebSocketShutdownTripwire)
	}
	readCtx, cancelRead := context.WithTimeout(ctx, tracedWebSocketShutdownTripwire)
	defer cancelRead()
	if _, _, err := conn.Read(readCtx); err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("peer read after shutdown = %v, want closed socket", err)
	}
	conn.CloseNow()
	httpServer.Close()
	if err := trace.Close(); err != nil {
		t.Fatalf("close trace: %v", err)
	}

	records := readWebSocketTraceRecords(t, path)
	if len(records) < 4 {
		t.Fatalf("records = %+v, want open, inbound, outbound, and close", records)
	}
	if got := records[len(records)-1]; got.Event != "close" {
		t.Fatalf("final record = %+v, want close", got)
	}
}

type errOnSignalTransport struct {
	webSocketTransport
	initialized bool
	trigger     <-chan struct{}
	err         error
}

func (w *errOnSignalTransport) Recv(ctx context.Context) (appwire.Message, error) {
	if !w.initialized {
		w.initialized = true
		return w.webSocketTransport.Recv(ctx)
	}
	select {
	case <-w.trigger:
		return appwire.Message{}, w.err
	case <-ctx.Done():
		return appwire.Message{}, ctx.Err()
	}
}

func TestWebSocketTraceRecordsDisconnectError(t *testing.T) {
	t.Parallel()
	sentinelErr := errors.New("ws-trace-recv-sentinel")
	tests := []struct {
		name      string
		injectErr error
		closePeer func(t *testing.T, ctx context.Context, conn *websocket.Conn, trigger chan struct{})
		wantErr   string
		wantAny   bool
	}{
		{
			name: "normal_closure_omits_error",
			closePeer: func(t *testing.T, _ context.Context, conn *websocket.Conn, _ chan struct{}) {
				t.Helper()
				if err := conn.Close(websocket.StatusNormalClosure, ""); err != nil {
					t.Fatalf("close normal: %v", err)
				}
			},
		},
		{
			name:    "abnormal_peer_drop_records_error",
			wantAny: true,
			closePeer: func(t *testing.T, _ context.Context, conn *websocket.Conn, _ chan struct{}) {
				t.Helper()
				if err := conn.CloseNow(); err != nil {
					t.Fatalf("close now: %v", err)
				}
			},
		},
		{
			name:    "non_normal_close_status_records_error",
			wantAny: true,
			closePeer: func(t *testing.T, _ context.Context, conn *websocket.Conn, _ chan struct{}) {
				t.Helper()
				if err := conn.Close(websocket.StatusPolicyViolation, "policy"); err != nil {
					t.Fatalf("close policy violation: %v", err)
				}
			},
		},
		{
			name:      "injected_recv_error_records_exact_error",
			injectErr: sentinelErr,
			wantErr:   sentinelErr.Error(),
			closePeer: func(_ *testing.T, ctx context.Context, conn *websocket.Conn, trigger chan struct{}) {
				close(trigger)
				_, _, _ = conn.Read(ctx)
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "trace.jsonl")
			trace, err := NewWebSocketTrace(path)
			if err != nil {
				t.Fatalf("NewWebSocketTrace: %v", err)
			}
			server := NewServer(ServerConfig{
				ServerName:     "test-server",
				Version:        "test",
				SourceID:       "local",
				WebSocketTrace: trace,
			})
			trigger := make(chan struct{})
			if tc.injectErr != nil {
				server.wrapWebSocketTransport = func(inner webSocketTransport) webSocketTransport {
					return &errOnSignalTransport{
						webSocketTransport: inner,
						trigger:            trigger,
						err:                tc.injectErr,
					}
				}
			}
			httpServer := httptest.NewServer(http.HandlerFunc(server.ServeWebSocket))
			defer httpServer.Close()

			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			conn := dialTraceWebSocket(ctx, t, "ws"+strings.TrimPrefix(httpServer.URL, "http"), httpServer.Client())
			defer conn.CloseNow()
			initReq := `{"id":1,"method":"initialize","params":{"protocolVersion":"` + appwire.ProtocolVersion + `"}}`
			if err := conn.Write(ctx, websocket.MessageText, []byte(initReq)); err != nil {
				t.Fatalf("write initialize: %v", err)
			}
			if _, _, err := conn.Read(ctx); err != nil {
				t.Fatalf("read initialize response: %v", err)
			}

			tc.closePeer(t, ctx, conn, trigger)

			var records []decodedWebSocketTraceRecord
			testwait.Until(t, "close record in trace", func() bool {
				records = readWebSocketTraceRecords(t, path)
				for _, rec := range records {
					if rec.Event == "close" {
						return true
					}
				}
				return false
			})
			httpServer.Close()
			if err := trace.Close(); err != nil {
				t.Fatalf("close trace: %v", err)
			}

			rawLines := readRawWebSocketTraceLines(t, path)
			var closeLine map[string]any
			for _, raw := range rawLines {
				if raw["event"] == "close" {
					closeLine = raw
				}
			}
			if closeLine == nil {
				t.Fatalf("missing close record in %v", rawLines)
			}
			errVal, hasError := closeLine["error"]
			switch {
			case tc.wantErr != "":
				if !hasError || errVal != tc.wantErr {
					t.Fatalf("close record error = %v (present=%t), want %q", errVal, hasError, tc.wantErr)
				}
			case tc.wantAny:
				errStr, ok := errVal.(string)
				if !hasError || !ok || errStr == "" {
					t.Fatalf("close record error = %v (present=%t), want non-empty error", errVal, hasError)
				}
			default:
				if hasError {
					t.Fatalf("close record unexpectedly included error=%v on normal closure", errVal)
				}
			}
		})
	}
}

func readRawWebSocketTraceLines(t *testing.T, path string) []map[string]any {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read trace: %v", err)
	}
	var out []map[string]any
	for _, line := range bytesLines(data) {
		var entry map[string]any
		if err := json.Unmarshal(line, &entry); err != nil {
			t.Fatalf("decode raw trace line %q: %v", line, err)
		}
		out = append(out, entry)
	}
	return out
}

func dialTraceWebSocket(ctx context.Context, t *testing.T, url string, client *http.Client) *websocket.Conn {
	t.Helper()
	conn, _, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPClient: client})
	if err != nil {
		t.Fatalf("dial %s: %v", url, err)
	}
	return conn
}

func readWebSocketTraceRecords(t *testing.T, path string) []decodedWebSocketTraceRecord {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read trace: %v", err)
	}
	var records []decodedWebSocketTraceRecord
	for _, line := range bytesLines(data) {
		var record decodedWebSocketTraceRecord
		if err := json.Unmarshal(line, &record); err != nil {
			t.Fatalf("decode trace line %q: %v", line, err)
		}
		records = append(records, record)
	}
	return records
}

func bytesLines(data []byte) [][]byte {
	return bytes.FieldsFunc(data, func(r rune) bool { return r == '\n' })
}
