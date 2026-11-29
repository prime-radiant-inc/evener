package appwire

import (
	"bufio"
	"context"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"time"
)

// ErrStreamFrameTooLarge is returned when a frame exceeds the transport's read
// limit, whether the transport is asked to write one or reads one. One value on
// both paths, so callers and tests can match it with errors.Is.
var ErrStreamFrameTooLarge = errors.New("appwire stream: frame exceeds read limit")

// ErrStreamClosed is returned by Send and Recv after Close. The closed state is
// latched rather than left to the underlying stream: bufio.Reader may already
// hold prefetched frames, so a Recv after Close would otherwise still deliver
// messages from a transport the caller has finished with.
var ErrStreamClosed = errors.New("appwire stream: closed")

// ErrStreamWriteTimeout is the terminal cause latched when a shared transport's
// internal write deadline expires. It is its own error rather than
// context.DeadlineExceeded so error mapping classifies the stalled write as
// transport loss, not as the caller's deadline: the caller's context did not
// expire. NewSharedStreamTransport documents the shared-write contract.
var ErrStreamWriteTimeout = errors.New("appwire stream: write timed out")

// defaultStreamFrameLimit caps a single framed message: the same backstop the
// WebSocket transport uses. Tests that need a smaller cap build a transport with
// NewStreamTransportWithLimit rather than mutating a package-level value.
const defaultStreamFrameLimit = appWireWebSocketReadLimit

// sharedStreamWriteChunkBytes bounds each Write on a shared transport so its
// internal write timeout acts as a per-chunk progress deadline: a stalled link
// still trips ErrStreamWriteTimeout while a slow-but-progressing 20+ MiB upload
// completes without tearing down the host-wide bridge.
const sharedStreamWriteChunkBytes = 256 * 1024

// streamCloseDrainTimeout bounds every wait in Close: the underlying rw.Close()
// and the admitted-write drain. The accepted-stream contract narrows the stream
// to one whose Close interrupts a blocked Read and Write, but the transport
// cannot enforce that — so this backstop is what keeps a non-conforming stream
// (one whose Close or pending Write never returns) from hanging shutdown.
//
// It is a const because the seam is per transport (closeTimeout), not a mutable
// package global: a test shrinks the one transport it is exercising.
const streamCloseDrainTimeout = 5 * time.Second

// StreamTransport carries AppWire Messages over any byte stream as
// newline-delimited JSON: Send writes one marshaled Message plus '\n', Recv
// reads through the next '\n'. A marshaled Message never contains a raw newline
// — json.Marshal compacts a json.RawMessage's inter-token whitespace and rejects
// a newline inside a string — so the framing is unambiguous.
// TestStreamTransportMarshalNeverEmitsNewline pins that invariant.
//
// This is the spike for the SSH stdio transport: it lets a controller speak
// AppWire to a remote hub over an io.ReadWriteCloser (a spawned `ssh` process's
// stdin/stdout) instead of a WebSocket.
//
// Cancellation: the underlying stream is an io.ReadWriteCloser with no deadline
// API, so a blocked Write or Read cannot be interrupted any other way. While a
// call is in flight a canceled ctx closes the stream to unblock it, and the call
// then returns ctx.Err(). The transport is unusable afterwards, which is the
// deliberate contract: cancellation means teardown, not a retry.
//
// A transport built by NewSharedStreamTransport divides that differently for
// Send: its stream is shared by every caller, so one caller's cancellation
// must not end it. The write watches the channel's lifetime bounded by an
// internal write timeout instead, and either ending latches ErrStreamClosed or
// ErrStreamWriteTimeout — never a context error — because it is transport
// loss, not caller cancellation.
//
// Failure is terminal once the framing itself breaks. A write that lands only
// part of a frame, or a frame too large to read, leaves bytes on the wire whose
// alignment cannot be recovered — draining an oversize frame would itself be
// unbounded work over attacker-influenced input. The transport poisons itself in
// that case: the stream is closed and every later Send or Recv returns the
// failure that poisoned it, rather than decoding the tail of a rejected frame as
// if it were a message.
//
// It does not implement Pinger, so the client's keepalive loop skips it.
type StreamTransport struct {
	rw    io.ReadWriteCloser
	br    *bufio.Reader
	limit int
	// sharedChannelCtx and sharedWriteTimeout switch Send to shared-write mode:
	// the write watches the channel's lifetime bounded by the timeout instead
	// of the caller's context. Both stay nil/zero on an ordinary transport.
	sharedChannelCtx   context.Context
	sharedWriteTimeout time.Duration
	// closeTimeout bounds every wait in Close. It defaults to
	// streamCloseDrainTimeout; a test shrinks it on the transport it builds.
	closeTimeout time.Duration
	// send is the write lock, a buffered channel rather than a sync.Mutex so a
	// send queued behind another stalled write can still obey its context.
	send chan struct{}
	// opMu admits writes. Close latches under mu and then closes the stream; the
	// read lock makes "check the latch, then write" atomic with respect to that,
	// and the bounded drain on Close is what makes "Close has returned" mean no
	// write can still begin.
	opMu sync.RWMutex

	mu       sync.Mutex
	poisoned error
	// latched is closed when the terminal cause is first recorded. A Send that
	// arrives after the latch selects on it and is refused immediately instead of
	// queueing on send behind a stranded writer or drainer.
	latched chan struct{}
	// latchedOnce guards the latch signal itself (under mu), so the signal and the
	// recorded cause stay in sync even if the cause is nil: a second latch must
	// not close latched twice.
	latchedOnce bool
	// closeStarted flips atomically once, when the first caller starts teardown.
	// startClose never holds a lock another caller needs and never waits for the
	// underlying close, so a later caller cannot strand behind the initiator.
	closeStarted atomic.Bool
	closeDone    chan struct{}
	closeErr     error
	// drainOnce starts the admitted-write drain exactly once; drainDone is closed
	// when every admitted write has finished (or the barrier is abandoned, in
	// which case a stalled write holds opMu and drainDone never closes). Repeated
	// Close calls share the one drain rather than each spawning a stranded waiter.
	drainOnce sync.Once
	drainDone chan struct{}
}

// NewStreamTransport returns a transport with the default frame limit.
func NewStreamTransport(rw io.ReadWriteCloser) *StreamTransport {
	return NewStreamTransportWithLimit(rw, defaultStreamFrameLimit)
}

// NewStreamTransportWithLimit returns a transport whose frames may carry at most
// limit bytes of payload. The reader's chunk buffer stays modest (it grows a
// frame by chunks rather than preallocating the whole limit), but readLine
// enforces limit exactly, so a maximum-size frame is accepted while anything
// larger fails without buffering it all.
func NewStreamTransportWithLimit(rw io.ReadWriteCloser, limit int) *StreamTransport {
	if limit < 1 {
		// The limit is a caller-supplied seam (production goes through
		// NewStreamTransport). A non-positive one is arithmetic nonsense —
		// limit+1 would size the reader buffer at zero — and would leave a
		// transport that silently rejects every frame while looking configured.
		limit = 1
	}
	return &StreamTransport{
		rw:           rw,
		br:           bufio.NewReaderSize(rw, min(4096, limit+1)),
		limit:        limit,
		closeTimeout: streamCloseDrainTimeout,
		send:         make(chan struct{}, 1),
		latched:      make(chan struct{}),
		closeDone:    make(chan struct{}),
		drainDone:    make(chan struct{}),
	}
}

// NewSharedStreamTransport returns a transport whose stream many callers
// share — one remote hub's SSH bridge — so a Send must not end it on the
// caller's cancellation. A browser tab closing mid-upload would otherwise
// close a channel every other request over the host uses.
//
// Each Send writes under a deadline of writeTimeout derived from channelCtx.
// Either ending interrupts the write and is latched as transport loss:
// ErrStreamClosed when channelCtx ended, ErrStreamWriteTimeout when the
// internal deadline fired. Neither wraps context.Canceled or
// context.DeadlineExceeded, so remote error mapping reports host
// unavailability instead of caller cancellation. The transport is terminal
// afterwards.
//
// channelCtx must not be nil and writeTimeout must be positive.
func NewSharedStreamTransport(rw io.ReadWriteCloser, channelCtx context.Context, writeTimeout time.Duration) *StreamTransport {
	tr := NewStreamTransport(rw)
	tr.sharedChannelCtx = channelCtx
	tr.sharedWriteTimeout = writeTimeout
	return tr
}

func (t *StreamTransport) Send(ctx context.Context, msg Message) error {
	if err := t.poisonErr(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	data, err := marshalWSMessage(msg)
	if err != nil {
		return err
	}
	if len(data) > t.limit {
		return ErrStreamFrameTooLarge
	}
	// Reserve the newline slot up front so the append cannot reallocate and
	// copy the whole frame on the hot path.
	buf := make([]byte, 0, len(data)+1)
	buf = append(buf, data...)
	buf = append(buf, '\n')

	// Prefer a latched stop over taking the token: a Send that arrives after the
	// latch must be refused before it acquires admission, not one step later. The
	// select below can still race a free token against a latch that closes in the
	// same instant; the poisonErr re-check under the lock refuses that case
	// without writing, so the ordering is belt-and-suspenders rather than load
	// bearing.
	select {
	case <-t.latched:
		return t.poisonErr()
	default:
	}

	// A send queued behind another stalled write must still obey its own
	// context, so the write lock is acquired through a select rather than a
	// plain lock.
	select {
	case t.send <- struct{}{}:
	case <-ctx.Done():
		// The latch is the stronger cause: if the transport went terminal in the
		// same instant the context was canceled, report the latch so this call
		// agrees with every later call.
		select {
		case <-t.latched:
			return t.poisonErr()
		default:
		}
		return ctx.Err()
	case <-t.latched:
		// A terminal cause is latched: admit nothing, and do not queue behind a
		// writer or drainer that may be stranded. Report the latched cause — a
		// Close's ErrStreamClosed or the error that poisoned the transport — so
		// this call agrees with every later call.
		return t.poisonErr()
	}
	// The token is released after opMu.RUnlock (defers run LIFO, and RUnlock is
	// registered later below), so a write stalled inside rw.Write holds BOTH the
	// token and the read lock. No second Send can therefore reach opMu.RLock
	// while a writer is stalled, and a drain waiting on opMu.Lock cannot strand
	// one.
	defer func() { <-t.send }()

	// Re-check under the lock. Another call may have poisoned the transport
	// while this one waited for it — a Recv that read an oversize frame, or a
	// Send that wrote only part of one — and writing now would either return the
	// stream's close error instead of the sticky cause, or, on a stream that
	// tolerates writes after close, push a frame into a desynchronized stream.
	if err := t.poisonErr(); err != nil {
		return err
	}
	// A context canceled while we waited must neither write a frame nor tear the
	// stream down for the call that holds the lock.
	if err := ctx.Err(); err != nil {
		return err
	}
	if t.sharedChannelCtx == nil || len(buf) <= sharedStreamWriteChunkBytes {
		return t.writeChunk(ctx, buf)
	}
	for offset := 0; offset < len(buf); offset += sharedStreamWriteChunkBytes {
		end := min(offset+sharedStreamWriteChunkBytes, len(buf))
		if err := t.writeChunk(ctx, buf[offset:end]); err != nil {
			return err
		}
	}
	return nil
}

func (t *StreamTransport) writeChunk(ctx context.Context, buf []byte) error {
	// Cancellation must be RECORDED before the close it performs is observable.
	// Closing alone let a concurrent call observe the close first and latch the
	// close error, so the transport then reported io.ErrClosedPipe for a teardown
	// the caller had asked for. poison latches under the lock and only then
	// closes, which is the order this needs; and because poison keeps the first
	// cause, a frame that was already broken stays the reported one.
	watch, stopWatch, writeCause := t.writeWatch(ctx)
	defer stopWatch()
	// A write context that has already ended — a shared channel that is gone, an
	// internal deadline that expired while this call waited — must not put a
	// frame on a stream the transport already treats as lost.
	if watchErr := watch.Err(); watchErr != nil {
		t.poison(writeCause())
		return t.writeWatchErr(watchErr)
	}
	stop := context.AfterFunc(watch, func() { t.poison(writeCause()) })
	defer stop()

	// Admission, taken atomically with the latch check: a write that starts after
	// Close returned is impossible, and one already in flight is interrupted by
	// Close's own rw.Close() rather than waited for.
	t.opMu.RLock()
	defer t.opMu.RUnlock()
	if err := t.poisonErr(); err != nil {
		return err
	}
	n, err := t.rw.Write(buf)
	if err != nil {
		// Decide terminality from the write itself, before consulting the
		// context: a write that landed only part of a frame has desynchronized
		// the stream whether or not the caller also canceled, and the deferred
		// stop above can cancel the AfterFunc that would otherwise have closed
		// it. Consulting the context first left a desynchronized stream open and
		// let the next Send append a whole frame after the orphaned bytes.
		// Only a write that actually put bytes on the wire is a SHORT write. A
		// zero-byte failure — a broken pipe, a reset, an already-closed stream —
		// is the underlying error, and reporting it as a short write would both
		// discard the real cause and claim part of a frame reached the peer.
		if n > 0 && n != len(buf) {
			t.poison(io.ErrShortWrite)
		} else if watch.Err() != nil {
			// A zero-byte failure that coincides with the watch ending IS that
			// ending: the AfterFunc closed the stream under this write. Latching
			// anything else would report a bare close error instead of the cause
			// this call and every later call have to agree on.
			t.poison(writeCause())
		} else {
			t.poison(err)
		}
		if watchErr := watch.Err(); watchErr != nil {
			return t.writeWatchErr(watchErr)
		}
		if pErr := t.poisonErr(); pErr != nil {
			return pErr
		}
		return err
	}
	if n != len(buf) {
		// A short write leaves a partial frame on the wire; the stream cannot be
		// resynchronized mid-frame, so the transport is done. Report whatever
		// actually won the latch — a cancellation or a Close racing this write
		// may have recorded its cause first — so this call's error agrees with
		// the one every later call reports.
		t.poison(io.ErrShortWrite)
		return t.poisonErr()
	}
	// The frame is on the wire, but the write's watch ended while it was being
	// written and has already closed the stream underneath: latch that, so later
	// calls report the same cause instead of a bare close error.
	if watchErr := watch.Err(); watchErr != nil {
		t.poison(writeCause())
		return t.writeWatchErr(watchErr)
	}
	// stop() reports whether it prevented the callback. If it returns false the
	// watch ended in the window since the check above, so the AfterFunc already
	// closed the stream and the cause has to be latched even though this frame
	// went out. The deferred stop is an idempotent safety net.
	if err := t.latchLateWatch(watch, stop, writeCause); err != nil {
		return t.writeWatchErr(err)
	}
	// Close may have latched while this frame was being written. Reporting
	// success would tell the caller a closed transport still works.
	if pErr := t.poisonErr(); pErr != nil {
		return pErr
	}
	return nil
}

// writeWatch selects what one Send's write must watch, the cancel that releases
// any timer it started, and the error to latch if it ends.
//
// An ordinary transport watches the caller's context: a caller's cancellation
// stops and tears down this transport. A shared transport watches the channel's
// lifetime bounded by the internal write timeout, because one caller's
// cancellation must not close a stream every caller shares.
func (t *StreamTransport) writeWatch(ctx context.Context) (context.Context, context.CancelFunc, func() error) {
	if t.sharedChannelCtx == nil {
		return ctx, func() {}, func() error { return ctx.Err() }
	}
	writeCtx, cancel := context.WithTimeout(t.sharedChannelCtx, t.sharedWriteTimeout)
	return writeCtx, cancel, t.sharedWriteCause
}

// sharedWriteCause names why a shared write was interrupted. The channel ending
// is the stronger cause: the transport is gone for good. Anything else that
// ended the write context is the internal write deadline. Neither is the
// caller's context ending, so neither may be a context error.
func (t *StreamTransport) sharedWriteCause() error {
	if t.sharedChannelCtx.Err() != nil {
		return ErrStreamClosed
	}
	return ErrStreamWriteTimeout
}

// writeWatchErr maps the end of the context a write watched to what its caller
// sees. An ordinary transport reports the caller's own context error. A shared
// transport reports the latched transport cause instead: its write never
// watched the caller, so a context error here would blame the caller for
// transport loss.
func (t *StreamTransport) writeWatchErr(watchErr error) error {
	if t.sharedChannelCtx != nil {
		return t.poisonErr()
	}
	return watchErr
}

// recvWatch mirrors writeWatch for Recv: an ordinary transport watches the
// caller's context and latches ctx.Err(); a shared transport watches the
// channel's lifetime and latches ErrStreamClosed so bridge teardown is
// classified as transport loss rather than caller cancellation.
func (t *StreamTransport) recvWatch(ctx context.Context) (context.Context, func() error) {
	if t.sharedChannelCtx == nil {
		return ctx, func() error { return ctx.Err() }
	}
	return t.sharedChannelCtx, func() error { return ErrStreamClosed }
}

func (t *StreamTransport) Recv(ctx context.Context) (Message, error) {
	msg, _, err := t.recvBound(ctx, nil)
	return msg, err
}

// recvBound reads one frame and decodes it through decodeFrameBound, so a large
// response's result is decoded straight into the storage bind resolves for its
// id instead of being scanned a second time by the client.
func (t *StreamTransport) recvBound(ctx context.Context, bind frameBinder) (Message, any, error) {
	if err := t.poisonErr(); err != nil {
		return Message{}, nil, err
	}
	watch, recvCause := t.recvWatch(ctx)
	if watchErr := watch.Err(); watchErr != nil {
		if t.sharedChannelCtx != nil {
			t.poison(recvCause())
			return Message{}, nil, t.writeWatchErr(watchErr)
		}
		return Message{}, nil, watchErr
	}
	if t.sharedChannelCtx != nil && ctx != t.sharedChannelCtx {
		if err := ctx.Err(); err != nil {
			return Message{}, nil, err
		}
	}
	// Same ordering as Send: record the cancellation before the close that
	// unblocks this read can be observed by anyone else.
	stop := context.AfterFunc(watch, func() { t.poison(recvCause()) })
	defer stop()
	line, err := t.readLine()
	if err != nil {
		// The recorded cause comes first. readLine poisons a framing break, and
		// the cancel callback poisons the cancellation before performing the
		// close that unblocks this read — so whichever it was is what every later
		// call reports, and this call must not disagree with it by preferring a
		// cancellation that did not actually win.
		if pErr := t.poisonErr(); pErr != nil {
			return Message{}, nil, pErr
		}
		if watchErr := watch.Err(); watchErr != nil {
			// Nothing was recorded yet, so this read was unblocked by something
			// other than a teardown we know about. Latch the cancellation: the
			// stream is closed underneath, so leaving it unset makes a later Recv
			// report an orderly io.EOF for a local cancellation.
			t.poison(recvCause())
			return Message{}, nil, t.writeWatchErr(watchErr)
		}
		// A cancellation landing after those checks but before the deferred stop
		// must not be reported as a clean end of stream.
		if err := t.latchLateWatch(watch, stop, recvCause); err != nil {
			return Message{}, nil, t.writeWatchErr(err)
		}
		// A read that consumed no bytes left the framing intact but the stream
		// broken; a clean io.EOF is the stream simply ending. Latch the former
		// so every later call reports it rather than a bare close error.
		if !errors.Is(err, io.EOF) {
			t.poison(err)
		}
		return Message{}, nil, err
	}
	// A complete line can still arrive after the context was canceled — bufio
	// may have prefetched it — and cancellation still wins: the caller asked to
	// stop and the stream is being closed under this call.
	if watchErr := watch.Err(); watchErr != nil {
		t.poison(recvCause())
		return Message{}, nil, t.writeWatchErr(watchErr)
	}
	msg, bound, err := decodeFrameBound(line, bind)
	if err != nil {
		// Decoding a large frame takes long enough for a cancellation to land and
		// close the stream, so the same latch applies before reporting a decode
		// failure — otherwise later calls see a raw close error for a teardown
		// the caller asked for.
		if err := t.latchLateWatch(watch, stop, recvCause); err != nil {
			return Message{}, nil, t.writeWatchErr(err)
		}
		return Message{}, nil, err
	}
	// Same window on the read side: a cancellation after the check above and
	// before the deferred stop closed the stream, so the message is not
	// delivered and the cancellation is latched.
	if err := t.latchLateWatch(watch, stop, recvCause); err != nil {
		return Message{}, nil, t.writeWatchErr(err)
	}
	// Same on the read side: a Close that landed while this frame was being read
	// or decoded must not be answered with a message from a closed transport.
	if pErr := t.poisonErr(); pErr != nil {
		return Message{}, nil, pErr
	}
	return msg, bound, nil
}

// readLine reads one newline-terminated frame, bounded by the transport's limit.
// The delimiter is REQUIRED: a stream that ends mid-frame is a torn write, not a
// short message, so it reports io.ErrUnexpectedEOF instead of decoding a
// truncated frame as if it were complete. A clean end of stream is io.EOF.
func (t *StreamTransport) readLine() ([]byte, error) {
	var line []byte
	for {
		chunk, err := t.br.ReadSlice('\n')
		if errors.Is(err, bufio.ErrBufferFull) {
			line = append(line, chunk...)
			if len(line) > t.limit {
				// The rest of the oversize frame is still on the wire, so the
				// stream is out of alignment from here on.
				t.poison(ErrStreamFrameTooLarge)
				return nil, ErrStreamFrameTooLarge
			}
			continue
		}
		if err != nil {
			line = append(line, chunk...)
			switch {
			case errors.Is(err, io.EOF) && len(line) == 0:
				return nil, io.EOF
			case len(line) > t.limit:
				// The frame had already outgrown the limit before the stream
				// ended, so the size is the more specific cause.
				t.poison(ErrStreamFrameTooLarge)
				return nil, ErrStreamFrameTooLarge
			case errors.Is(err, io.EOF):
				// The stream ended mid-frame. Poisoning keeps that sticky: a
				// later Recv would otherwise report a clean io.EOF, which reads
				// as an orderly close rather than a truncated message.
				t.poison(io.ErrUnexpectedEOF)
				return nil, io.ErrUnexpectedEOF
			default:
				// A read error that consumed part of a frame ends it mid-message,
				// and those bytes are gone: resuming would read this frame's tail
				// as the next message. With NO bytes consumed nothing is broken
				// by the read itself — and the zero-byte error a cancellation's
				// Close produces arrives this way — so the cause is left to Recv,
				// which knows whether the context was canceled.
				if len(line) > 0 {
					t.poison(err)
				}
				return nil, err
			}
		}
		line = append(line, chunk...)
		// The trailing newline is framing, not payload: a frame whose payload is
		// exactly the limit is in bounds. An over-limit frame is terminal on this
		// path too: whether the line happened to fit the reader's buffer must not
		// decide whether a protocol violation kills the stream.
		if len(line)-1 > t.limit {
			t.poison(ErrStreamFrameTooLarge)
			return nil, ErrStreamFrameTooLarge
		}
		return line[:len(line)-1], nil
	}
}

// poison records the failure that broke the framing and closes the stream, once.
// Every later call returns that failure. The close happens outside the lock:
// closing can block, and every call that reads the recorded cause would wait
// behind it.
//
// It deliberately does NOT take opMu. Taking the write lock here would wait for
// a write already in flight — and this close is what unblocks that write — so
// poisoning would deadlock against the very write it exists to interrupt. The
// consequence is that a write already past its latch check can still reach the
// stream; it is writing to a stream this call just closed, its own error path
// reports the recorded cause, and nothing new can be admitted.
func (t *StreamTransport) poison(err error) {
	if t.latch(err) {
		t.startClose()
	}
}

// latch records the terminal cause exactly once and closes the latched signal so
// a Send blocked on admission wakes. It reports whether this call recorded the
// cause; a later latch leaves the first one in place.
//
// A latched transport must always report a terminal cause — Send's latch-gated
// admission returns poisonErr(), so a nil cause would make a finished transport
// answer Send with success. No caller passes nil today; substituting
// ErrStreamClosed here keeps that invariant local to the latch instead of
// trusting every caller and every future refactor.
func (t *StreamTransport) latch(err error) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.latchedOnce {
		return false
	}
	t.latchedOnce = true
	if err == nil {
		err = ErrStreamClosed
	}
	t.poisoned = err
	close(t.latched)
	return true
}

// startClose runs the underlying close exactly once, on its own goroutine, and
// returns immediately: a stream whose Close blocks must not block the caller
// that starts it. The goroutine stores closeErr and closes closeDone when the
// close returns, which is what waitClose bounds against.
//
// io.Closer's post-close behavior is undefined, so only the first caller reaches
// the closer; every other caller waits on closeDone rather than calling Close a
// second time.
func (t *StreamTransport) startClose() {
	if !t.closeStarted.CompareAndSwap(false, true) {
		return
	}
	go func() {
		err := t.rw.Close()
		t.closeErr = err
		close(t.closeDone)
	}()
}

// waitClose waits for the underlying close to finish, bounded by closeTimeout. It
// reports whether the close completed before the bound expired.
func (t *StreamTransport) waitClose() bool {
	return t.awaitWithin(t.closeDone)
}

// awaitWithin waits for done to close, bounded by closeTimeout. It reports
// whether the signal arrived before the bound expired.
func (t *StreamTransport) awaitWithin(done <-chan struct{}) bool {
	timer := time.NewTimer(t.closeTimeout)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C:
		return false
	}
}

func (t *StreamTransport) poisonErr() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.poisoned
}

// latchLateWatch closes the window between an operation's last check of the
// context it watches and its deferred stop. Every path that can return has to
// apply the same rule, and four copies of it drifted apart once already.
//
// watch is the context the operation watches and cause is the error to latch if
// it has ended: the caller's own error on an ordinary transport, the
// transport's own cause on a shared one. The context is the authority, not
// stop(): stop reports whether it suppressed the callback, and an ending can
// land in the same instant and be suppressed with it, in which case nobody has
// latched anything. So watch is checked unconditionally, and a live context is
// the only case that returns nil.
func (t *StreamTransport) latchLateWatch(watch context.Context, stop func() bool, cause func() error) error {
	stop()
	if watch.Err() == nil {
		return nil
	}
	causeErr := cause()
	t.poison(causeErr)
	return causeErr
}

// Close ends the transport. The closed state is latched, so Send and Recv keep
// reporting ErrStreamClosed afterwards even when the reader still holds frames
// it prefetched. Only the first caller starts the underlying close:
// io.Closer's post-close behavior is undefined, so a repeat must not call an
// arbitrary closer a second time.
//
// Every wait is bounded by closeTimeout: the underlying close runs on its own
// goroutine, and the admitted-write drain runs on its own goroutine, so a
// non-conforming stream — one whose own Close or pending Write never returns —
// cannot hang shutdown. The two waits run in sequence (close, then drain), so
// the worst-case Close blocks for at most 2×closeTimeout (~10s by default) when
// both a blocked underlying close and a stranded write are present. On expiry
// Close returns the latched terminal cause: that tells the caller shutdown did
// not complete cleanly, but it does NOT tell the caller the underlying resource
// was released, because on that path the close goroutine (and a stranded writer)
// are abandoned.
//
// A clean close returns whatever the underlying closer's Close reported (usually
// nil), or nil on a repeat call. Close's return therefore cannot with certainty
// distinguish a timed-out close from an underlying closer that itself returned
// an error — including one that happens to return ErrStreamClosed; treat a
// non-nil Close result as "shutdown may be incomplete" and inspect the stream if
// that matters.
func (t *StreamTransport) Close() error {
	first := t.latch(ErrStreamClosed)
	t.startClose()
	if !t.waitClose() {
		return t.poisonErr()
	}
	// Wait for admitted writes to finish: after this returns, no write can still
	// reach the stream. The close above is what unblocks one already in flight,
	// so for an accepted stream this drain does not stall.
	if !t.drainWrites() {
		return t.poisonErr()
	}
	if first {
		// waitClose observed closeDone, so the close goroutine's write of closeErr
		// happens-before this read.
		return t.closeErr
	}
	return nil
}

// drainWrites waits until every admitted write has finished, bounded by
// closeTimeout. Acquiring the write lock IS the wait, so it runs on its own
// goroutine: a stream whose Close does not interrupt a blocked Write leaves that
// write abandoned rather than hanging Close. It reports whether the drain
// completed before the bound expired.
func (t *StreamTransport) drainWrites() bool {
	t.drainOnce.Do(func() {
		go func() {
			t.opMu.Lock()
			//nolint:gocritic // deliberate barrier: acquiring the lock IS the wait for admitted writes
			defer t.opMu.Unlock()
			close(t.drainDone)
		}()
	})
	return t.awaitWithin(t.drainDone)
}
