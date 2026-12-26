package appwire

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestStreamTransportRoundTrip(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close() //nolint:errcheck // test cleanup
	defer b.Close() //nolint:errcheck // test cleanup
	ta := NewStreamTransport(a)
	tb := NewStreamTransport(b)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	serverErr := make(chan error, 1)
	go func() {
		msg, err := tb.Recv(ctx)
		if err != nil {
			serverErr <- fmt.Errorf("server recv: %w", err)
			return
		}
		if msg.Request == nil || msg.Request.Method != MethodThreadList {
			serverErr <- fmt.Errorf("server got %+v, want thread/list request", msg)
			return
		}
		serverErr <- tb.Send(ctx, ResponseMessage(msg.Request.ID, json.RawMessage(`{"ok":true}`)))
	}()

	if err := ta.Send(ctx, RequestMessage(NewIntID(1), MethodThreadList, ThreadListParams{})); err != nil {
		t.Fatalf("client send: %v", err)
	}
	resp, err := ta.Recv(ctx)
	if err != nil {
		t.Fatalf("client recv: %v", err)
	}
	if resp.Response == nil {
		t.Fatalf("client got %+v, want response", resp)
	}
	if err := <-serverErr; err != nil {
		t.Fatal(err)
	}
}

// TestStreamTransportBacksClient proves the stream transport is a drop-in for
// the appwire.Client, which is what a controller would use over SSH.
func TestStreamTransportBacksClient(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close() //nolint:errcheck // test cleanup
	defer b.Close() //nolint:errcheck // test cleanup

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	server := NewStreamTransport(b)
	go func() {
		for {
			msg, err := server.Recv(ctx)
			if err != nil {
				return
			}
			if msg.Request == nil {
				continue
			}
			var result []byte
			switch msg.Request.Method {
			case MethodInitialize:
				result, _ = json.Marshal(InitializeResponse{ProtocolVersion: ProtocolVersion, SourceID: "local"})
			case MethodThreadList:
				result, _ = json.Marshal(ThreadListResponse{})
			}
			_ = server.Send(ctx, ResponseMessage(msg.Request.ID, json.RawMessage(result)))
		}
	}()

	c := NewClient(NewStreamTransport(a))
	c.Start(ctx)
	defer c.Close() //nolint:errcheck // test cleanup

	init, err := c.Initialize(ctx, InitializeParams{ClientInfo: ClientInfo{Name: "spike"}})
	if err != nil {
		t.Fatalf("initialize: %v", err)
	}
	if init.ProtocolVersion != ProtocolVersion {
		t.Fatalf("protocol = %q, want %q", init.ProtocolVersion, ProtocolVersion)
	}
	if _, err := c.ThreadList(ctx, ThreadListParams{}); err != nil {
		t.Fatalf("thread/list: %v", err)
	}
}

// feedLine writes raw bytes to the far end of a fresh pipe and returns the read
// side's transport. The write happens in a goroutine because net.Pipe is
// synchronous.
func feedLine(t *testing.T, limit int, raw []byte, closeAfter bool) *StreamTransport {
	t.Helper()
	a, b := net.Pipe()
	t.Cleanup(func() {
		_ = a.Close()
		_ = b.Close()
	})
	go func() {
		_, _ = a.Write(raw)
		if closeAfter {
			_ = a.Close()
		}
	}()
	return NewStreamTransportWithLimit(b, limit)
}

func TestStreamTransportReadLineFraming(t *testing.T) {
	cases := []struct {
		name          string
		limit         int
		raw           []byte
		closeAfter    bool
		wantLine      string
		wantErr       error
		wantPoisonErr error
	}{
		{"payload exactly at limit", 4, []byte("abcd\n"), false, "abcd", nil, nil},
		{"payload over limit", 4, []byte("abcde\n"), true, "", ErrStreamFrameTooLarge, nil},
		{"torn frame", 64, []byte("abcd"), true, "", io.ErrUnexpectedEOF, io.ErrUnexpectedEOF},
		{"clean end of stream", 64, nil, true, "", io.EOF, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tr := feedLine(t, tc.limit, tc.raw, tc.closeAfter)
			line, err := tr.readLine()
			if tc.wantErr == nil {
				if err != nil {
					t.Fatalf("readLine err = %v, want success", err)
				}
			} else if !errors.Is(err, tc.wantErr) {
				t.Fatalf("readLine err = %v, want %v", err, tc.wantErr)
			}
			if string(line) != tc.wantLine {
				t.Fatalf("readLine = %q, want %q", line, tc.wantLine)
			}
			if tc.wantPoisonErr != nil {
				if _, err := tr.Recv(context.Background()); !errors.Is(err, tc.wantPoisonErr) {
					t.Fatalf("Recv after a torn frame = %v, want the poisoning %v", err, tc.wantPoisonErr)
				}
			}
		})
	}
}

// Newline framing is safe only because marshaling cannot emit a raw newline:
// json.Marshal compacts a json.RawMessage's inter-token whitespace away, and a
// raw newline inside a string is invalid JSON it refuses outright. Pinning that
// here is what lets Send write a frame without scanning it for '\n'.
func TestStreamTransportMarshalNeverEmitsNewline(t *testing.T) {
	for _, result := range []json.RawMessage{
		json.RawMessage("{\"a\":\n1}"),
		json.RawMessage("{\n  \"a\": 1,\n  \"b\": 2\n}"),
		json.RawMessage("{\"a\":\r\n1}"),
		json.RawMessage(`{"a":"plain"}`),
	} {
		data, err := json.Marshal(ResponseMessage(NewIntID(1), result))
		if err != nil {
			t.Fatalf("marshal(%q): %v", result, err)
		}
		if bytes.ContainsAny(data, "\n\r") {
			t.Fatalf("marshal(%q) = %q, want no raw newline", result, data)
		}
	}

	// A raw newline inside a string literal reaches the wire only if marshaling
	// lets it through, so it must be an error rather than a split frame.
	if _, err := json.Marshal(ResponseMessage(NewIntID(1), json.RawMessage("{\"a\":\"x\ny\"}"))); err == nil {
		t.Fatal("marshal accepted a raw newline inside a string literal")
	}
}

func TestStreamTransportSendRejectsOversizeFrame(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close() //nolint:errcheck // test cleanup
	defer b.Close() //nolint:errcheck // test cleanup

	tr := NewStreamTransportWithLimit(a, 8)
	msg := ResponseMessage(NewIntID(1), json.RawMessage(`{"payload":"far longer than eight bytes"}`))
	if err := tr.Send(context.Background(), msg); !errors.Is(err, ErrStreamFrameTooLarge) {
		t.Fatalf("Send err = %v, want ErrStreamFrameTooLarge", err)
	}
}

// Same contract on the write path: a peer that has stopped reading must not pin
// Send (and the send mutex behind it) forever.
func TestStreamTransportSendUnblocksOnCancel(t *testing.T) {
	a, b := net.Pipe()
	defer b.Close() //nolint:errcheck // test cleanup
	writer := &signalingPipeEnd{Conn: a, entered: make(chan struct{}, 1)}
	tr := NewStreamTransport(writer)
	ctx, cancel := context.WithCancel(t.Context())

	done := make(chan error, 1)
	go func() {
		done <- tr.Send(ctx, ResponseMessage(NewIntID(1), json.RawMessage(`{"ok":true}`)))
	}()
	// net.Pipe writes block until the far end reads, which it never does; wait
	// until the write is in the stream before cancelling, so this proves the
	// in-flight write is unblocked rather than that Send returned early.
	select {
	case <-writer.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("Send never reached the stream")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Send err = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Send did not return after cancellation")
	}
}

// blockingWriteStream stalls inside Write until released, so a test can hold the
// transport's write lock deterministically instead of racing a sleep.
type blockingWriteStream struct {
	entered chan struct{}
	release chan struct{}
}

func (s *blockingWriteStream) Read([]byte) (int, error) { return 0, io.EOF }

func (s *blockingWriteStream) Write(p []byte) (int, error) {
	select {
	case s.entered <- struct{}{}:
	default:
	}
	<-s.release
	return len(p), nil
}

func (s *blockingWriteStream) Close() error { return nil }

// awaitWrite waits for a write to have started, by synchronization rather than
// by polling: a sleep-based wait is flaky under load.
func (s *blockingWriteStream) awaitWrite(t *testing.T) {
	t.Helper()
	select {
	case <-s.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("write never started")
	}
}

// shortWriteStream accepts only part of every write, the way a stream that fails
// mid-frame behaves.
type shortWriteStream struct {
	io.Reader
	limit int
}

func (s *shortWriteStream) Write([]byte) (int, error) { return s.limit, nil }
func (s *shortWriteStream) Close() error              { return nil }

// memoryStream serves reads from a fixed byte stream and records writes, so a
// test can feed frames and assert what was written without net.Pipe's
// synchronous handshake.
type memoryStream struct {
	r *bytes.Reader
	w bytes.Buffer
}

func (m *memoryStream) Read(p []byte) (int, error)  { return m.r.Read(p) }
func (m *memoryStream) Write(p []byte) (int, error) { return m.w.Write(p) }
func (m *memoryStream) Close() error                { return nil }

// The rejections that leave the stream aligned must not kill it: a Send refused
// before it wrote, and a whole frame consumed but undecodable, both leave the
// next frame readable.
func TestStreamTransportNonTerminalRejectionsLeaveStreamUsable(t *testing.T) {
	const limit = 64
	valid, err := json.Marshal(ResponseMessage(NewIntID(2), json.RawMessage(`{"ok":true}`)))
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	feed := append([]byte("not json at all\n"), append(valid, '\n')...)
	stream := &memoryStream{r: bytes.NewReader(feed)}
	tr := NewStreamTransportWithLimit(stream, limit)

	// Refused before the write, so nothing reached the wire.
	tooBig := ResponseMessage(NewIntID(1), json.RawMessage(`{"padding":"`+string(bytes.Repeat([]byte("x"), limit))+`"}`))
	if err := tr.Send(context.Background(), tooBig); !errors.Is(err, ErrStreamFrameTooLarge) {
		t.Fatalf("Send err = %v, want ErrStreamFrameTooLarge", err)
	}
	if stream.w.Len() != 0 {
		t.Fatalf("a refused Send wrote %d bytes", stream.w.Len())
	}

	// The whole bad frame was consumed, so the valid one that follows still reads.
	if _, err := tr.Recv(context.Background()); err == nil {
		t.Fatal("Recv accepted a non-JSON frame")
	}
	if _, err := tr.Recv(context.Background()); err != nil {
		t.Fatalf("Recv after two non-terminal rejections = %v, want the valid frame", err)
	}
}

// An over-limit frame is terminal however it was detected. That matters for the
// path where the reader's buffer (bufio floors it at 16 bytes, above limit+1 for
// small limits) held the whole line: terminality must not depend on chunking.
func TestStreamTransportBufferedOversizeIsTerminal(t *testing.T) {
	const limit = 8
	// A payload over the limit whose line still fits bufio's minimum buffer.
	feed := append(bytes.Repeat([]byte("x"), limit+4), '\n')
	tr := NewStreamTransportWithLimit(&memoryStream{r: bytes.NewReader(feed)}, limit)

	if _, err := tr.Recv(context.Background()); !errors.Is(err, ErrStreamFrameTooLarge) {
		t.Fatalf("Recv err = %v, want ErrStreamFrameTooLarge", err)
	}
	if _, err := tr.Recv(context.Background()); !errors.Is(err, ErrStreamFrameTooLarge) {
		t.Fatalf("second Recv = %v, want the poisoning ErrStreamFrameTooLarge", err)
	}
}

// cancelOnWriteStream cancels the caller's context from inside Write, the way a
// cancellation racing a failing write arrives.
type cancelOnWriteStream struct {
	cancel context.CancelFunc
}

func (s *cancelOnWriteStream) Read([]byte) (int, error) { return 0, io.EOF }

func (s *cancelOnWriteStream) Write(p []byte) (int, error) {
	s.cancel()
	// One byte short and an error: part of the frame reached the wire.
	return len(p) - 1, errors.New("write failed midway")
}

func (s *cancelOnWriteStream) Close() error { return nil }

// zeroWriteErrorStream fails without putting a byte on the wire, the way a
// broken pipe, a reset, or an already-closed stream does.
type zeroWriteErrorStream struct{ err error }

func (s *zeroWriteErrorStream) Read([]byte) (int, error)  { return 0, io.EOF }
func (s *zeroWriteErrorStream) Write([]byte) (int, error) { return 0, s.err }
func (s *zeroWriteErrorStream) Close() error              { return nil }

// fullWriteErrorStream reports an error after writing the whole frame, which
// io.Writer permits.
type fullWriteErrorStream struct{ err error }

func (s *fullWriteErrorStream) Read([]byte) (int, error)    { return 0, io.EOF }
func (s *fullWriteErrorStream) Write(p []byte) (int, error) { return len(p), s.err }
func (s *fullWriteErrorStream) Close() error                { return nil }

// A zero-byte write failure must surface the real cause: calling it a short
// write would discard EPIPE/net.ErrClosed and claim part of a frame was sent.
func TestStreamTransportZeroByteWriteErrorIsNotShortWrite(t *testing.T) {
	writeErr := errors.New("broken pipe")
	tr := NewStreamTransport(&zeroWriteErrorStream{err: writeErr})

	err := tr.Send(context.Background(), ResponseMessage(NewIntID(1), json.RawMessage(`{"ok":true}`)))
	if !errors.Is(err, writeErr) {
		t.Fatalf("Send err = %v, want the underlying write error", err)
	}
	if errors.Is(err, io.ErrShortWrite) {
		t.Fatal("a zero-byte write failure was reported as a short write")
	}
}

// A write that reports an error after landing the whole frame is still sticky:
// the caller cannot tell whether the peer flushed it, so the transport is done.
func TestStreamTransportFullWriteWithErrorPoisons(t *testing.T) {
	writeErr := errors.New("write failed")
	tr := NewStreamTransport(&fullWriteErrorStream{err: writeErr})

	msg := ResponseMessage(NewIntID(1), json.RawMessage(`{"ok":true}`))
	if err := tr.Send(context.Background(), msg); !errors.Is(err, writeErr) {
		t.Fatalf("Send err = %v, want the write error", err)
	}
	if err := tr.Send(context.Background(), msg); !errors.Is(err, writeErr) {
		t.Fatalf("second Send err = %v, want the sticky write error", err)
	}
}

// A canceled Recv closes the stream underneath itself, so the cancellation has
// to latch: otherwise a later Recv reports a clean io.EOF for a local stop.
func TestStreamTransportCanceledRecvLatches(t *testing.T) {
	stream := &parkedReadStream{entered: make(chan struct{}, 1), release: make(chan struct{})}
	tr := NewStreamTransport(stream)
	ctx, cancel := context.WithCancel(t.Context())

	done := make(chan error, 1)
	go func() {
		_, err := tr.Recv(ctx)
		done <- err
	}()
	// Wait until Recv is provably parked inside Read, so the cancellation below
	// cannot land before the call that has to latch it.
	select {
	case <-stream.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("Recv never reached the stream")
	}
	cancel()
	close(stream.release)
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Recv err = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Recv did not return after cancellation")
	}

	// The stream ends here; a non-latching transport would report a clean EOF.
	if _, err := tr.Recv(context.Background()); !errors.Is(err, context.Canceled) {
		t.Fatalf("Recv after a canceled Recv = %v, want the latched context.Canceled", err)
	}
}

// parkedReadStream signals when a Read has started and then blocks until
// released, so a test can cancel provably in the middle of a read.
type parkedReadStream struct {
	entered chan struct{}
	release chan struct{}
}

// signalingPipeEnd wraps a real pipe end and signals when a Read has started.
// Unlike parkedReadStream its Close is the real one, so a cancel unblocks the
// read with an error — the path the SSH channel actually takes.
type signalingPipeEnd struct {
	net.Conn
	entered chan struct{}
}

func (s *signalingPipeEnd) Read(p []byte) (int, error) {
	select {
	case s.entered <- struct{}{}:
	default:
	}
	return s.Conn.Read(p)
}

func (s *signalingPipeEnd) Write(p []byte) (int, error) {
	select {
	case s.entered <- struct{}{}:
	default:
	}
	return s.Conn.Write(p)
}

// The parked-read test above uses a stream whose Close is a no-op, so it never
// exercises the cancel-induced close error path. Here the close really
// interrupts the read, and the cancellation — not the close error it produced —
// must be what later calls report.
func TestStreamTransportRealCloseLatchReportsCancellation(t *testing.T) {
	a, b := net.Pipe()
	t.Cleanup(func() {
		_ = a.Close()
		_ = b.Close()
	})
	reader := &signalingPipeEnd{Conn: b, entered: make(chan struct{}, 1)}
	tr := NewStreamTransport(reader)
	ctx, cancel := context.WithCancel(t.Context())

	done := make(chan error, 1)
	go func() {
		_, err := tr.Recv(ctx)
		done <- err
	}()
	select {
	case <-reader.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("Recv never reached the stream")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Recv err = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Recv did not return after cancellation")
	}

	if _, err := tr.Recv(context.Background()); !errors.Is(err, context.Canceled) {
		t.Fatalf("Recv after the cancel-induced close = %v, want the latched context.Canceled", err)
	}
}

// The production limit is far larger than the reader's 4096-byte buffer, so a
// frame arrives as several chunks and the size check has to decide after the
// line has outgrown one buffer. Every other test uses a limit below the buffer
// size, where the first full buffer already proves oversize.
func TestStreamTransportMultiChunkFrame(t *testing.T) {
	const limit = 8192
	payload := string(bytes.Repeat([]byte("x"), limit-256))
	frame, err := json.Marshal(ResponseMessage(NewIntID(1), json.RawMessage(`{"pad":"`+payload+`"}`)))
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if len(frame) <= 4096 || len(frame) > limit {
		t.Fatalf("frame is %d bytes; the test needs it above the 4096-byte buffer and within the %d limit", len(frame), limit)
	}
	tr := NewStreamTransportWithLimit(&memoryStream{r: bytes.NewReader(append(frame, '\n'))}, limit)
	if _, err := tr.Recv(context.Background()); err != nil {
		t.Fatalf("Recv of a multi-chunk frame within the limit = %v, want success", err)
	}

	// And one past the limit fails only after growing across chunks.
	over := append(bytes.Repeat([]byte("x"), limit+512), '\n')
	trOver := NewStreamTransportWithLimit(&memoryStream{r: bytes.NewReader(over)}, limit)
	if _, err := trOver.Recv(context.Background()); !errors.Is(err, ErrStreamFrameTooLarge) {
		t.Fatalf("Recv err = %v, want ErrStreamFrameTooLarge", err)
	}
}

func (s *parkedReadStream) Read([]byte) (int, error) {
	select {
	case s.entered <- struct{}{}:
	default:
	}
	<-s.release
	return 0, io.EOF
}

func (s *parkedReadStream) Write(p []byte) (int, error) { return len(p), nil }
func (s *parkedReadStream) Close() error                { return nil }

// blockingCloseStream parks in Close until released and reports when it has been
// entered, so a test can hold a close in progress.
type blockingCloseStream struct {
	entered  chan struct{}
	released chan struct{}
}

func (s *blockingCloseStream) Read([]byte) (int, error)    { return 0, io.EOF }
func (s *blockingCloseStream) Write(p []byte) (int, error) { return len(p), nil }

func (s *blockingCloseStream) Close() error {
	select {
	case s.entered <- struct{}{}:
	default:
	}
	<-s.released
	return nil
}

// A Close that arrives while the underlying close is still running must wait for
// it: otherwise it reports the transport closed while the stream is still open
// and blocked I/O has not been unblocked.
func TestStreamTransportCloseWaitsForInProgressClose(t *testing.T) {
	stream := &blockingCloseStream{entered: make(chan struct{}, 1), released: make(chan struct{})}
	tr := NewStreamTransport(stream)

	poisoned := make(chan struct{})
	go func() {
		tr.poison(errors.New("teardown"))
		close(poisoned)
	}()
	select {
	case <-stream.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("poison never reached the underlying close")
	}

	closed := make(chan struct{})
	go func() {
		_ = tr.Close()
		close(closed)
	}()
	select {
	case <-closed:
		t.Fatal("Close returned while the underlying close was still in progress")
	case <-time.After(200 * time.Millisecond):
	}

	close(stream.released)
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not return after the underlying close finished")
	}
	<-poisoned
}

// Nothing may reach the stream after Close returns: a write that starts later is
// refused before it touches the closer.
func TestStreamTransportCloseAdmitsNoFurtherWrites(t *testing.T) {
	stream := &memoryStream{r: bytes.NewReader(nil)}
	tr := NewStreamTransport(stream)
	if err := tr.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	before := stream.w.Len()
	if err := tr.Send(context.Background(), ResponseMessage(NewIntID(1), json.RawMessage(`{"ok":true}`))); !errors.Is(err, ErrStreamClosed) {
		t.Fatalf("Send after Close = %v, want ErrStreamClosed", err)
	}
	if stream.w.Len() != before {
		t.Fatalf("a Send after Close wrote %d bytes to the stream", stream.w.Len()-before)
	}
}

// Close latches: a frame bufio already prefetched must not be delivered by a
// Recv after the caller closed the transport.
func TestStreamTransportCloseLatchesClosedState(t *testing.T) {
	var frames []byte
	for id := range 2 {
		frame, err := json.Marshal(ResponseMessage(NewIntID(int64(id+1)), json.RawMessage(`{"ok":true}`)))
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		frames = append(append(frames, frame...), '\n')
	}
	tr := NewStreamTransport(&memoryStream{r: bytes.NewReader(frames)})

	if _, err := tr.Recv(context.Background()); err != nil {
		t.Fatalf("first Recv: %v", err)
	}
	if err := tr.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := tr.Recv(context.Background()); !errors.Is(err, ErrStreamClosed) {
		t.Fatalf("Recv after Close = %v, want ErrStreamClosed", err)
	}
	if err := tr.Send(context.Background(), ResponseMessage(NewIntID(3), json.RawMessage(`{}`))); !errors.Is(err, ErrStreamClosed) {
		t.Fatalf("Send after Close = %v, want ErrStreamClosed", err)
	}
}

// A write that fails as the context is canceled has still desynchronized the
// stream, so the next Send must find a poisoned transport rather than appending
// a whole frame after the orphaned bytes. WHICH cause is recorded is a race this
// test cannot control: the cancel callback latches the cancellation and the
// write path latches the short write, and both are terminal for the stream. The
// property under test is that it is poisoned at all.
func TestStreamTransportCanceledPartialWriteStillPoisons(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	tr := NewStreamTransport(&cancelOnWriteStream{cancel: cancel})

	_ = tr.Send(ctx, ResponseMessage(NewIntID(1), json.RawMessage(`{"ok":true}`)))

	err := tr.Send(context.Background(), ResponseMessage(NewIntID(2), json.RawMessage(`{"ok":true}`)))
	if err == nil {
		t.Fatal("a transport with a canceled partial write still accepted a frame")
	}
	if !errors.Is(err, io.ErrShortWrite) && !errors.Is(err, context.Canceled) {
		t.Fatalf("Send after a canceled partial write = %v, want the short write or the cancellation", err)
	}
}

// A non-positive limit is clamped rather than leaving a transport whose reader
// buffer is sized at zero and which rejects every frame.
func TestStreamTransportLimitIsClamped(t *testing.T) {
	tr := NewStreamTransportWithLimit(&memoryStream{r: bytes.NewReader([]byte("a\n"))}, 0)

	line, err := tr.readLine()
	if err != nil {
		t.Fatalf("readLine with a non-positive limit = %v, want the frame accepted", err)
	}
	if string(line) != "a" {
		t.Fatalf("readLine = %q, want %q", line, "a")
	}
}

// A send queued behind another stalled write must obey its own context rather
// than wait for a lock it may never get.
func TestStreamTransportQueuedSendHonorsCancel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st := &blockingWriteStream{entered: make(chan struct{}, 1), release: make(chan struct{})}
		tr := NewStreamTransport(st)

		holder := make(chan error, 1)
		go func() {
			holder <- tr.Send(context.Background(), ResponseMessage(NewIntID(1), json.RawMessage(`{"ok":true}`)))
		}()
		// Once the first send is inside Write it owns the lock.
		st.awaitWrite(t)

		queuedCtx, cancelQueued := context.WithCancel(context.Background())
		queued := make(chan error, 1)
		go func() { queued <- tr.Send(queuedCtx, ResponseMessage(NewIntID(2), json.RawMessage(`{"ok":true}`))) }()
		// The send is parked on the lock now, past its entry checks.
		synctest.Wait()
		cancelQueued()

		select {
		case err := <-queued:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("queued Send err = %v, want context.Canceled", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("a Send queued on the write lock did not honor its canceled context")
		}

		close(st.release)
		<-holder
	})
}

// A send that was already queued on the write lock when the transport got
// poisoned must observe the poisoning, not write into a stream that is gone.
func TestStreamTransportQueuedSendSeesPoison(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st := &blockingWriteStream{entered: make(chan struct{}, 1), release: make(chan struct{})}
		tr := NewStreamTransport(st)

		holder := make(chan error, 1)
		go func() {
			holder <- tr.Send(context.Background(), ResponseMessage(NewIntID(1), json.RawMessage(`{"ok":true}`)))
		}()
		st.awaitWrite(t)

		queued := make(chan error, 1)
		go func() {
			queued <- tr.Send(context.Background(), ResponseMessage(NewIntID(2), json.RawMessage(`{"ok":true}`)))
		}()

		// The send is parked on the lock now, past its entry checks. Poison while
		// the first send still holds the lock, then let it finish.
		synctest.Wait()
		tr.poison(io.ErrShortWrite)
		close(st.release)
		<-holder

		select {
		case err := <-queued:
			if !errors.Is(err, io.ErrShortWrite) {
				t.Fatalf("queued Send err = %v, want the poisoning io.ErrShortWrite", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("queued Send did not return")
		}
	})
}

// A canceled send that never wrote a byte must not tear the stream down for the
// callers that are still using it.
func TestStreamTransportCanceledSendLeavesStreamUsable(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close() //nolint:errcheck // test cleanup
	defer b.Close() //nolint:errcheck // test cleanup
	tr := NewStreamTransport(b)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := tr.Send(ctx, ResponseMessage(NewIntID(1), json.RawMessage(`{"ok":true}`))); !errors.Is(err, context.Canceled) {
		t.Fatalf("Send err = %v, want context.Canceled", err)
	}

	frame, err := json.Marshal(ResponseMessage(NewIntID(1), json.RawMessage(`{"ok":true}`)))
	if err != nil {
		t.Fatalf("marshal probe frame: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := tr.Recv(context.Background())
		done <- err
	}()
	if _, err := a.Write(append(frame, '\n')); err != nil {
		t.Fatalf("write after the canceled Send: %v", err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Recv after a canceled Send: %v, want the stream to still work", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the stream was torn down by a Send that never wrote")
	}
}

// An oversize frame leaves its tail on the wire, so the transport poisons
// itself: a reader that resynchronized would decode the tail as a message.
func TestStreamTransportOversizeFramePoisons(t *testing.T) {
	const limit = 64
	a, b := net.Pipe()
	t.Cleanup(func() {
		_ = a.Close()
		_ = b.Close()
	})
	tr := NewStreamTransportWithLimit(b, limit)

	go func() {
		// An oversize frame with no newline, immediately followed by bytes that
		// look like a valid frame.
		_, _ = a.Write(bytes.Repeat([]byte("x"), 4*limit))
		_, _ = a.Write([]byte("{\"response\":{\"id\":1,\"result\":{}}}\n"))
	}()

	if _, err := tr.Recv(context.Background()); !errors.Is(err, ErrStreamFrameTooLarge) {
		t.Fatalf("Recv err = %v, want ErrStreamFrameTooLarge", err)
	}
	if _, err := tr.Recv(context.Background()); !errors.Is(err, ErrStreamFrameTooLarge) {
		t.Fatalf("second Recv err = %v, want the poisoning ErrStreamFrameTooLarge", err)
	}
}

// A short write leaves a partial frame on the wire, which cannot be repaired, so
// every later call must fail rather than write into a desynchronized stream.
func TestStreamTransportPartialWritePoisons(t *testing.T) {
	tr := NewStreamTransport(&shortWriteStream{Reader: bytes.NewReader(nil), limit: 4})

	err := tr.Send(context.Background(), ResponseMessage(NewIntID(1), json.RawMessage(`{"ok":true}`)))
	if !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("Send err = %v, want io.ErrShortWrite", err)
	}
	if err := tr.Send(context.Background(), ResponseMessage(NewIntID(2), json.RawMessage(`{"ok":true}`))); !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("second Send err = %v, want the poisoning io.ErrShortWrite", err)
	}
}

// streamCloseTestBound is the wall-clock budget for a test that proves Close is
// bounded. It is 60x the 50ms seam those tests set, so a loaded machine still has
// ample margin, while a pre-fix hang reports as a failure rather than hanging the
// suite (the form used for the RED evidence).
const streamCloseTestBound = 3 * time.Second

// newShortTimeoutTransport builds a transport whose shutdown waits use the small
// test seam instead of the production default, so a bounded Close is provable in
// milliseconds rather than seconds.
func newShortTimeoutTransport(t *testing.T, rw io.ReadWriteCloser) *StreamTransport {
	t.Helper()
	tr := NewStreamTransport(rw)
	tr.closeTimeout = 50 * time.Millisecond
	return tr
}

// requireErrWithin waits for one transport result within streamCloseTestBound and
// asserts it reports want. It keeps the bounded-wait assertion in one place so
// the three calls below cannot drift apart.
func requireErrWithin(t *testing.T, what string, result <-chan error, want error) {
	t.Helper()
	select {
	case err := <-result:
		if !errors.Is(err, want) {
			t.Fatalf("%s = %v, want %v", what, err, want)
		}
	case <-time.After(streamCloseTestBound):
		t.Fatalf("%s did not return within %s", what, streamCloseTestBound)
	}
}

// TestStreamTransportCloseBoundedByBlockingUnderlyingClose is the regression
// guard for the bounded-Close requirement: a stream whose own Close blocks
// forever must not hang the transport's Close. The drain timeout alone does not
// cover this — the underlying close is called first — so Close must bound the
// underlying rw.Close() too.
func TestStreamTransportCloseBoundedByBlockingUnderlyingClose(t *testing.T) {
	stream := &blockingCloseStream{entered: make(chan struct{}, 1), released: make(chan struct{})}
	tr := newShortTimeoutTransport(t, stream)
	defer close(stream.released)

	done := make(chan error, 1)
	go func() { done <- tr.Close() }()

	requireErrWithin(t, "Close with the underlying Close blocked", done, ErrStreamClosed)

	if err := tr.Send(context.Background(), ResponseMessage(NewIntID(1), json.RawMessage(`{"ok":true}`))); !errors.Is(err, ErrStreamClosed) {
		t.Fatalf("Send after a timed-out Close = %v, want ErrStreamClosed", err)
	}
	if _, err := tr.Recv(context.Background()); !errors.Is(err, ErrStreamClosed) {
		t.Fatalf("Recv after a timed-out Close = %v, want ErrStreamClosed", err)
	}
}

// TestStreamTransportCloseBoundedByStalledWrite is the regression guard for the
// accepted-stream contract: a stream whose Close does not interrupt a blocked
// Write must still not hang Close. Close must return within the bound, report the
// terminal cause, abandon the stalled write, and refuse a later Send immediately
// rather than queue it behind the stranded writer.
func TestStreamTransportCloseBoundedByStalledWrite(t *testing.T) {
	stream := &blockingWriteStream{entered: make(chan struct{}, 1), release: make(chan struct{})}
	tr := newShortTimeoutTransport(t, stream)

	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(stream.release) }) }
	defer release()

	firstDone := make(chan error, 1)
	go func() {
		firstDone <- tr.Send(context.Background(), ResponseMessage(NewIntID(1), json.RawMessage(`{"ok":true}`)))
	}()
	// Wait until the write is provably admitted and holding the write lock, so
	// the drain below has something to abandon rather than racing a sleep.
	stream.awaitWrite(t)

	// Park a second Send behind the stalled writer BEFORE Close latches, so it is
	// genuinely waiting on the send token when the latch closes. The only way it
	// can then return is the latch-gated admission case; without that case it
	// blocks until the writer is released. If it returns here, it was never
	// parked, and the assertion below would prove nothing.
	parked := make(chan error, 1)
	go func() {
		parked <- tr.Send(context.Background(), ResponseMessage(NewIntID(2), json.RawMessage(`{"ok":true}`)))
	}()
	select {
	case err := <-parked:
		t.Fatalf("a Send behind the stalled writer returned before Close: %v", err)
	case <-time.After(200 * time.Millisecond):
	}

	done := make(chan error, 1)
	go func() { done <- tr.Close() }()
	requireErrWithin(t, "Close with a stalled write", done, ErrStreamClosed)
	requireErrWithin(t, "a Send parked behind the stranded writer", parked, ErrStreamClosed)

	if _, err := tr.Recv(context.Background()); !errors.Is(err, ErrStreamClosed) {
		t.Fatalf("Recv after a timed-out Close = %v, want ErrStreamClosed", err)
	}

	release()
	requireErrWithin(t, "the admitted Send after the writer is released", firstDone, ErrStreamClosed)
}

// The latch signal is the one-shot source of truth even when the recorded cause
// is nil: a first latch(nil) followed by a second latch must not close the
// latched channel twice, the second latch must report that it recorded nothing,
// and a latched transport must never answer Send with success.
func TestStreamTransportLatchIsOneShotWithNilCause(t *testing.T) {
	tr := NewStreamTransport(&memoryStream{r: bytes.NewReader(nil)})

	if !tr.latch(nil) {
		t.Fatal("first latch did not record the cause")
	}
	if tr.latch(errors.New("later")) {
		t.Fatal("second latch recorded a cause after the first")
	}
	select {
	case <-tr.latched:
	default:
		t.Fatal("the latch signal was not closed")
	}
	if err := tr.Send(context.Background(), ResponseMessage(NewIntID(1), json.RawMessage(`{"ok":true}`))); !errors.Is(err, ErrStreamClosed) {
		t.Fatalf("Send after a nil-cause latch = %v, want ErrStreamClosed, not success", err)
	}
}

// slowWriteStream is deliberately slow: each Write pauses before appending. A
// transport that did not serialize writes would let two Sends overlap inside it,
// and the recorded bytes would then not split into whole frames. The mutex
// protects the record itself; the pause is what widens the interleave window.
type slowWriteStream struct {
	mu  sync.Mutex
	buf bytes.Buffer
	// active and peak record overlapping Write calls. The transport serializes
	// writes, so peak must stay 1; a transport that stopped serializing would let
	// two Sends overlap and peak would climb.
	active atomic.Int32
	peak   atomic.Int32
}

func (s *slowWriteStream) Read([]byte) (int, error) { return 0, io.EOF }

func (s *slowWriteStream) Write(p []byte) (int, error) {
	n := s.active.Add(1)
	defer s.active.Add(-1)
	for {
		peak := s.peak.Load()
		if n <= peak || s.peak.CompareAndSwap(peak, n) {
			break
		}
	}
	time.Sleep(time.Millisecond)
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *slowWriteStream) Close() error { return nil }

func (s *slowWriteStream) written() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return bytes.Clone(s.buf.Bytes())
}

// Concurrent Sends must not interleave: the transport serializes writes, so each
// frame reaches the stream whole. The slow stream widens the window an
// unserialized write would need to interleave in.
func TestStreamTransportConcurrentSendsDoNotInterleave(t *testing.T) {
	const senders = 16
	stream := &slowWriteStream{}
	tr := NewStreamTransport(stream)

	var wg sync.WaitGroup
	errs := make(chan error, senders)
	for i := range senders {
		wg.Add(1)
		go func(id int64) {
			defer wg.Done()
			errs <- tr.Send(context.Background(), ResponseMessage(NewIntID(id), json.RawMessage(`{"ok":true}`)))
		}(int64(i + 1))
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent Send: %v", err)
		}
	}

	// The transport must serialize writes: no two Sends may be inside the stream
	// at once. This is what "each frame arrives whole" rests on, and it fails if
	// the send token stops guarding admission.
	if peak := stream.peak.Load(); peak != 1 {
		t.Fatalf("peak concurrent Writes = %d, want 1 (writes must be serialized)", peak)
	}

	raw := stream.written()
	if len(raw) == 0 || raw[len(raw)-1] != '\n' {
		t.Fatalf("stream content %q does not end in a frame delimiter", raw)
	}
	lines := bytes.Split(raw[:len(raw)-1], []byte("\n"))
	if len(lines) != senders {
		t.Fatalf("stream holds %d frames, want %d", len(lines), senders)
	}
	seen := make(map[int64]bool, senders)
	for _, line := range lines {
		var msg Message
		if err := json.Unmarshal(line, &msg); err != nil {
			t.Fatalf("frame %q is not a whole JSON frame: %v", line, err)
		}
		if msg.Response == nil || msg.Response.ID.IsZero() {
			t.Fatalf("frame %q is not a response frame", line)
		}
		seen[msg.Response.ID.Int64()] = true
	}
	if len(seen) != senders {
		t.Fatalf("saw %d distinct frame ids, want %d", len(seen), senders)
	}
}

// sharedWriteStream blocks inside Write until released, and its Close
// interrupts the blocked Write the way an os.Pipe does, so an internal write
// timeout can unwind the write it timed out.
type sharedWriteStream struct {
	entered   chan struct{}
	release   chan struct{}
	closed    chan struct{}
	closeOnce sync.Once
	writes    atomic.Int32
}

func newSharedWriteStream() *sharedWriteStream {
	return &sharedWriteStream{
		entered: make(chan struct{}, 4),
		release: make(chan struct{}, 4),
		closed:  make(chan struct{}),
	}
}

func (s *sharedWriteStream) Read([]byte) (int, error) { return 0, io.EOF }

func (s *sharedWriteStream) Write(p []byte) (int, error) {
	s.writes.Add(1)
	select {
	case s.entered <- struct{}{}:
	default:
	}
	select {
	case <-s.release:
		return len(p), nil
	case <-s.closed:
		return 0, io.ErrClosedPipe
	}
}

func (s *sharedWriteStream) Close() error {
	s.closeOnce.Do(func() { close(s.closed) })
	return nil
}

func (s *sharedWriteStream) awaitWrite(t *testing.T) {
	t.Helper()
	select {
	case <-s.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the write never started")
	}
}

// A caller's cancellation must not end a stream every caller shares: one
// browser tab closing mid-upload would otherwise poison the host-wide SSH
// channel for every other request. Only the channel ending, or the internal
// write timeout, may end it.
func TestSharedStreamTransportCallerCancelDoesNotPoisonChannel(t *testing.T) {
	stream := newSharedWriteStream()
	channelCtx, cancelChannel := context.WithCancel(context.Background())
	t.Cleanup(cancelChannel)
	tr := NewSharedStreamTransport(channelCtx, stream, time.Minute)
	t.Cleanup(func() { _ = tr.Close() })

	// A caller canceled before its write was admitted is refused without
	// writing anything.
	canceledCtx, cancelCaller := context.WithCancel(context.Background())
	cancelCaller()
	if err := tr.Send(canceledCtx, ResponseMessage(NewIntID(1), json.RawMessage(`{"ok":true}`))); !errors.Is(err, context.Canceled) {
		t.Fatalf("Send with an already-canceled caller = %v, want context.Canceled", err)
	}
	if got := stream.writes.Load(); got != 0 {
		t.Fatalf("a Send refused before its write wrote %d frames", got)
	}

	first := make(chan error, 1)
	firstCtx, cancelFirst := context.WithCancel(context.Background())
	go func() {
		first <- tr.Send(firstCtx, ResponseMessage(NewIntID(2), json.RawMessage(`{"ok":true}`)))
	}()
	stream.awaitWrite(t)

	cancelFirst()
	// The frame is already on its way to the shared stream: the cancellation
	// must neither return early nor tear the stream down.
	select {
	case err := <-first:
		t.Fatalf("Send returned after its caller canceled while the write was still blocked: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	if err := tr.poisonErr(); err != nil {
		t.Fatalf("a caller's cancellation poisoned the shared transport: %v", err)
	}
	stream.release <- struct{}{}
	if err := <-first; err != nil {
		t.Fatalf("Send after its caller canceled = %v, want the admitted frame written", err)
	}

	second := make(chan error, 1)
	go func() {
		second <- tr.Send(context.Background(), ResponseMessage(NewIntID(3), json.RawMessage(`{"ok":true}`)))
	}()
	stream.awaitWrite(t)
	stream.release <- struct{}{}
	select {
	case err := <-second:
		if err != nil {
			t.Fatalf("second Send after the first caller canceled: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the second Send did not complete")
	}
}

// requireNotContextErr asserts a transport failure is reported as its own
// cause, not as the caller's context expiring: remote error mapping reads the
// difference as host unavailability versus caller cancellation.
func requireNotContextErr(t *testing.T, err error) {
	t.Helper()
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		t.Fatalf("Send err = %v, want a non-context transport cause", err)
	}
}

// An internal write timeout, or the channel ending, while the caller is still
// waiting is transport loss: it must latch a non-context error so
// RemoteHubSource maps it to host unavailability rather than caller
// cancellation.
func TestSharedStreamTransportInternalTimeoutLatchesNonContextError(t *testing.T) {
	msg := ResponseMessage(NewIntID(1), json.RawMessage(`{"ok":true}`))

	t.Run("write timeout", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			stream := newSharedWriteStream()
			tr := NewSharedStreamTransport(context.Background(), stream, 30*time.Millisecond)
			defer func() { _ = tr.Close() }()

			done := make(chan error, 1)
			go func() { done <- tr.Send(context.Background(), msg) }()
			stream.awaitWrite(t)

			select {
			case err := <-done:
				if !errors.Is(err, ErrStreamWriteTimeout) {
					t.Fatalf("Send err = %v, want ErrStreamWriteTimeout", err)
				}
				requireNotContextErr(t, err)
				if err := tr.Send(context.Background(), msg); !errors.Is(err, ErrStreamWriteTimeout) {
					t.Fatalf("Send after the write timed out = %v, want the latched ErrStreamWriteTimeout", err)
				}
			case <-time.After(streamCloseTestBound):
				t.Fatal("Send did not return after the internal write timeout")
			}
		})
	})

	t.Run("channel ended", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			stream := newSharedWriteStream()
			channelCtx, cancelChannel := context.WithCancel(context.Background())
			defer cancelChannel()
			tr := NewSharedStreamTransport(channelCtx, stream, time.Minute)
			defer func() { _ = tr.Close() }()

			done := make(chan error, 1)
			go func() { done <- tr.Send(context.Background(), msg) }()
			stream.awaitWrite(t)

			cancelChannel()
			select {
			case err := <-done:
				if !errors.Is(err, ErrStreamClosed) {
					t.Fatalf("Send err = %v, want ErrStreamClosed", err)
				}
				requireNotContextErr(t, err)
			case <-time.After(streamCloseTestBound):
				t.Fatal("Send did not return after the shared channel ended")
			}
		})
	})
}

type blockingReadStream struct {
	entered   chan struct{}
	closed    chan struct{}
	closeOnce sync.Once
}

func newBlockingReadStream() *blockingReadStream {
	return &blockingReadStream{
		entered: make(chan struct{}, 2),
		closed:  make(chan struct{}),
	}
}

func (s *blockingReadStream) Read([]byte) (int, error) {
	select {
	case s.entered <- struct{}{}:
	default:
	}
	<-s.closed
	return 0, io.ErrClosedPipe
}

func (s *blockingReadStream) Write(p []byte) (int, error) { return len(p), nil }

func (s *blockingReadStream) Close() error {
	s.closeOnce.Do(func() { close(s.closed) })
	return nil
}

// On a shared transport, the read pump receives the channel context rather than
// a per-request context. When that channel ends, Recv must latch ErrStreamClosed
// rather than context.Canceled so in-flight remote mutations classify the event
// as transport loss rather than caller cancellation.
func TestSharedStreamTransportRecvChannelEndLatchesErrStreamClosed(t *testing.T) {
	t.Run("mid-read channel end", func(t *testing.T) {
		stream := newBlockingReadStream()
		channelCtx, cancelChannel := context.WithCancel(context.Background())
		tr := NewSharedStreamTransport(channelCtx, stream, time.Minute)
		t.Cleanup(func() { _ = tr.Close() })

		done := make(chan error, 1)
		go func() {
			_, err := tr.Recv(channelCtx)
			done <- err
		}()
		select {
		case <-stream.entered:
		case <-time.After(5 * time.Second):
			t.Fatal("Recv never started reading")
		}

		cancelChannel()
		select {
		case err := <-done:
			if !errors.Is(err, ErrStreamClosed) {
				t.Fatalf("Recv err = %v, want ErrStreamClosed", err)
			}
			requireNotContextErr(t, err)
			if _, err := tr.Recv(context.Background()); !errors.Is(err, ErrStreamClosed) {
				t.Fatalf("Recv after channel end = %v, want latched ErrStreamClosed", err)
			}
		case <-time.After(streamCloseTestBound):
			t.Fatal("Recv did not return after the shared channel ended")
		}
	})

	t.Run("already-ended channel", func(t *testing.T) {
		stream := newBlockingReadStream()
		channelCtx, cancelChannel := context.WithCancel(context.Background())
		cancelChannel()
		tr := NewSharedStreamTransport(channelCtx, stream, time.Minute)
		t.Cleanup(func() { _ = tr.Close() })

		_, err := tr.Recv(channelCtx)
		if !errors.Is(err, ErrStreamClosed) {
			t.Fatalf("Recv err = %v, want ErrStreamClosed", err)
		}
		requireNotContextErr(t, err)
	})
}

type pacedWriteStream struct {
	bytesPerMs int
	closed     chan struct{}
	closeOnce  sync.Once
	mu         sync.Mutex
	buf        bytes.Buffer
	writes     int
}

func newPacedWriteStream(bytesPerMs int) *pacedWriteStream {
	return &pacedWriteStream{
		bytesPerMs: bytesPerMs,
		closed:     make(chan struct{}),
	}
}

func (s *pacedWriteStream) Read([]byte) (int, error) { return 0, io.EOF }

func (s *pacedWriteStream) Write(p []byte) (int, error) {
	ms := (len(p) + s.bytesPerMs - 1) / s.bytesPerMs
	timer := time.NewTimer(time.Duration(ms) * time.Millisecond)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-s.closed:
		return 0, io.ErrClosedPipe
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.writes++
	return s.buf.Write(p)
}

func (s *pacedWriteStream) Close() error {
	s.closeOnce.Do(func() { close(s.closed) })
	return nil
}

// A slow-but-progressing large frame on a shared SSH transport must complete
// when each 256 KiB chunk makes progress within writeTimeout, even when the
// cumulative frame duration exceeds writeTimeout.
func TestSharedStreamTransportSlowProgressingLargeFrameCompletes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Rate-limited at 4 KiB/ms on the synctest fake clock: a single unchunked
		// 600 KiB write takes ~150ms (> 100ms writeTimeout), whereas 256 KiB chunks
		// take <= 64ms each and restart the idle write deadline on every chunk.
		stream := newPacedWriteStream(4 * 1024)
		tr := NewSharedStreamTransport(context.Background(), stream, 100*time.Millisecond)
		defer func() { _ = tr.Close() }()

		payload := string(bytes.Repeat([]byte{'a'}, 600*1024))
		raw, err := json.Marshal(map[string]string{"payload": payload})
		if err != nil {
			t.Fatalf("marshal payload: %v", err)
		}
		msg := ResponseMessage(NewIntID(7), json.RawMessage(raw))

		if err := tr.Send(context.Background(), msg); err != nil {
			t.Fatalf("Send slow-progressing large frame = %v, want nil", err)
		}
		stream.mu.Lock()
		writes := stream.writes
		written := append([]byte(nil), stream.buf.Bytes()...)
		stream.mu.Unlock()
		if writes < 3 {
			t.Fatalf("Write call count = %d, want >= 3 chunked writes for 600 KiB frame", writes)
		}
		var got Message
		if err := got.UnmarshalJSON(bytes.TrimSuffix(written, []byte{'\n'})); err != nil {
			t.Fatalf("UnmarshalJSON of concatenated chunks: %v", err)
		}
		if got.Response == nil {
			t.Fatalf("decoded message has nil Response")
		}
		gotResult, err := json.Marshal(got.Response.Result)
		if err != nil {
			t.Fatalf("marshal decoded result: %v", err)
		}
		if !bytes.Equal(gotResult, raw) {
			t.Fatalf("decoded result length = %d, want %d", len(gotResult), len(raw))
		}
	})
}

// TestStreamTransportOversizeFrameIsTerminal proves an over-limit frame is
// terminal whether the whole line was buffered or arrived on the wire followed
// by bytes that look like a valid frame.
func TestStreamTransportOversizeFrameIsTerminal(t *testing.T) {
	cases := []struct {
		name         string
		newTransport func(*testing.T) *StreamTransport
		secondFatal  string
	}{
		{
			name: "buffered over-limit line",
			newTransport: func(*testing.T) *StreamTransport {
				const limit = 8
				feed := append(bytes.Repeat([]byte("x"), limit+4), '\n')
				return NewStreamTransportWithLimit(&memoryStream{r: bytes.NewReader(feed)}, limit)
			},
			secondFatal: "second Recv = %v, want the poisoning ErrStreamFrameTooLarge",
		},
		{
			name: "oversize frame followed by valid frame",
			newTransport: func(t *testing.T) *StreamTransport {
				const limit = 64
				a, b := net.Pipe()
				t.Cleanup(func() {
					_ = a.Close()
					_ = b.Close()
				})
				tr := NewStreamTransportWithLimit(b, limit)
				go func() {
					_, _ = a.Write(bytes.Repeat([]byte("x"), 4*limit))
					_, _ = a.Write([]byte("{\"response\":{\"id\":1,\"result\":{}}}\n"))
				}()
				return tr
			},
			secondFatal: "second Recv err = %v, want the poisoning ErrStreamFrameTooLarge",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tr := tc.newTransport(t)
			if _, err := tr.Recv(context.Background()); !errors.Is(err, ErrStreamFrameTooLarge) {
				t.Fatalf("Recv err = %v, want ErrStreamFrameTooLarge", err)
			}
			if _, err := tr.Recv(context.Background()); !errors.Is(err, ErrStreamFrameTooLarge) {
				t.Fatalf(tc.secondFatal, err)
			}
		})
	}
}

// TestStreamTransportCanceledRecvReportsCancellation pins that a canceled Recv
// latches context.Canceled whether the read was parked on a no-op close stream
// or on a real pipe whose Close interrupted the read.
func TestStreamTransportCanceledRecvReportsCancellation(t *testing.T) {
	cases := []struct {
		name       string
		setup      func(*testing.T) (*StreamTransport, <-chan struct{}, func())
		finalFatal string
	}{
		{
			name: "parked read stream",
			setup: func(*testing.T) (*StreamTransport, <-chan struct{}, func()) {
				stream := &parkedReadStream{entered: make(chan struct{}, 1), release: make(chan struct{})}
				return NewStreamTransport(stream), stream.entered, func() { close(stream.release) }
			},
			finalFatal: "Recv after a canceled Recv = %v, want the latched context.Canceled",
		},
		{
			name: "real close interrupts read",
			setup: func(t *testing.T) (*StreamTransport, <-chan struct{}, func()) {
				a, b := net.Pipe()
				t.Cleanup(func() {
					_ = a.Close()
					_ = b.Close()
				})
				reader := &signalingPipeEnd{Conn: b, entered: make(chan struct{}, 1)}
				return NewStreamTransport(reader), reader.entered, func() {}
			},
			finalFatal: "Recv after the cancel-induced close = %v, want the latched context.Canceled",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tr, entered, release := tc.setup(t)
			ctx, cancel := context.WithCancel(t.Context())

			done := make(chan error, 1)
			go func() {
				_, err := tr.Recv(ctx)
				done <- err
			}()
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("Recv never reached the stream")
			}
			cancel()
			release()
			select {
			case err := <-done:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("Recv err = %v, want context.Canceled", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("Recv did not return after cancellation")
			}
			if _, err := tr.Recv(context.Background()); !errors.Is(err, context.Canceled) {
				t.Fatalf(tc.finalFatal, err)
			}
		})
	}
}

// TestStreamTransportQueuedSendHonorsCancelOrSeesPoison pins the two outcomes
// for a send queued behind a stalled write: its own canceled context, or the
// poisoning that lands while the holder still owns the lock.
func TestStreamTransportQueuedSendHonorsCancelOrSeesPoison(t *testing.T) {
	cases := []struct {
		name            string
		queuedContext   func() (context.Context, context.CancelFunc)
		act             func(context.CancelFunc, *StreamTransport)
		waitHolderFirst bool
		wantErr         error
		errFatal        string
		timeoutFatal    string
	}{
		{
			name: "honors canceled context",
			queuedContext: func() (context.Context, context.CancelFunc) {
				return context.WithCancel(context.Background())
			},
			act:          func(cancel context.CancelFunc, _ *StreamTransport) { cancel() },
			wantErr:      context.Canceled,
			errFatal:     "queued Send err = %v, want context.Canceled",
			timeoutFatal: "a Send queued on the write lock did not honor its canceled context",
		},
		{
			name: "sees poisoning",
			queuedContext: func() (context.Context, context.CancelFunc) {
				return context.Background(), func() {}
			},
			act:             func(_ context.CancelFunc, tr *StreamTransport) { tr.poison(io.ErrShortWrite) },
			waitHolderFirst: true,
			wantErr:         io.ErrShortWrite,
			errFatal:        "queued Send err = %v, want the poisoning io.ErrShortWrite",
			timeoutFatal:    "queued Send did not return",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				st := &blockingWriteStream{entered: make(chan struct{}, 1), release: make(chan struct{})}
				tr := NewStreamTransport(st)
				holder := make(chan error, 1)
				go func() {
					holder <- tr.Send(context.Background(), ResponseMessage(NewIntID(1), json.RawMessage(`{"ok":true}`)))
				}()
				st.awaitWrite(t)

				queuedCtx, cancelQueued := tc.queuedContext()
				queued := make(chan error, 1)
				go func() {
					queued <- tr.Send(queuedCtx, ResponseMessage(NewIntID(2), json.RawMessage(`{"ok":true}`)))
				}()
				synctest.Wait()
				tc.act(cancelQueued, tr)
				if tc.waitHolderFirst {
					close(st.release)
					<-holder
				}
				select {
				case err := <-queued:
					if !errors.Is(err, tc.wantErr) {
						t.Fatalf(tc.errFatal, err)
					}
				case <-time.After(5 * time.Second):
					t.Fatal(tc.timeoutFatal)
				}
				if !tc.waitHolderFirst {
					close(st.release)
					<-holder
				}
			})
		})
	}
}
