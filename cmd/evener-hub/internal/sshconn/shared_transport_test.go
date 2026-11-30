package sshconn

// TestAttachWiresASharedStreamTransport pins what attach() builds for a host.
// Every caller of the host shares that transport, so a caller that goes away
// while its frame is still being written must not end the transport: the write
// finishes and the next caller can send. An ordinary StreamTransport instead
// tears itself down at the first caller's cancellation, which is the behavior
// a dropped browser tab would inflict on the host-wide bridge.

import (
	"context"
	"errors"
	"io"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
)

// signalingStdin reports when a frame write reaches the bridge's stdin, before
// the write itself blocks there.
type signalingStdin struct {
	io.WriteCloser
	entered chan struct{}
}

func (s *signalingStdin) Write(p []byte) (int, error) {
	select {
	case s.entered <- struct{}{}:
	default:
	}
	return s.WriteCloser.Write(p)
}

// stallingStdio is the Stdio of a bridge that answers the AppWire handshake and
// then stops reading its input until the test resumes it.
type stallingStdio struct {
	inW      *signalingStdin
	inR      *io.PipeReader
	outR     *io.PipeReader
	outW     *io.PipeWriter
	killOnce sync.Once
	waitDone chan struct{}
}

func (s *stallingStdio) Stdin() io.WriteCloser { return s.inW }
func (s *stallingStdio) Stdout() io.ReadCloser { return s.outR }

func (s *stallingStdio) Kill() error {
	s.killOnce.Do(func() {
		_ = s.inW.Close()
		_ = s.inR.Close()
		_ = s.outR.Close()
		_ = s.outW.Close()
		close(s.waitDone)
	})
	return nil
}

func (s *stallingStdio) Wait() error {
	<-s.waitDone
	return nil
}

// newStallingBridge answers initialize over fake pipes, then parks until the
// test resumes it, so the controller's next frame write blocks in the stream.
func newStallingBridge(initProtocol string) (*stallingStdio, chan struct{}, chan struct{}, chan error) {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	entered := make(chan struct{}, 1)
	resumed := make(chan struct{})
	bridgeDone := make(chan error, 4)
	stdio := &stallingStdio{
		inW:      &signalingStdin{WriteCloser: inW, entered: entered},
		inR:      inR,
		outR:     outR,
		outW:     outW,
		waitDone: make(chan struct{}),
	}
	go func() {
		srv := appwire.NewStreamTransport(&stdioReadWriter{in: outW, out: inR})
		msg, err := srv.Recv(context.Background())
		if err != nil {
			bridgeDone <- err
			return
		}
		if msg.Request == nil || msg.Request.Method != appwire.MethodInitialize {
			bridgeDone <- errors.New("bridge: first frame is not initialize")
			return
		}
		resp := appwire.InitializeResponse{ProtocolVersion: initProtocol, SourceID: "local"}
		if err := srv.Send(context.Background(), appwire.ResponseMessage(msg.Request.ID, resp)); err != nil {
			bridgeDone <- err
			return
		}
		// The client announces the completed handshake before attach returns.
		// Consume it here so the bridge parks with nothing in flight: the
		// test's own frame is then the only write that can block.
		if _, err := srv.Recv(context.Background()); err != nil {
			bridgeDone <- err
			return
		}
		bridgeDone <- nil
		<-resumed
		for {
			if _, err := srv.Recv(context.Background()); err != nil {
				bridgeDone <- err
				return
			}
		}
	}()
	return stdio, entered, resumed, bridgeDone
}

func TestAttachWiresASharedStreamTransport(t *testing.T) {
	stdio, entered, resumed, bridgeDone := newStallingBridge(appwire.ProtocolVersion)
	fr := &fakeRunner{
		runFn: cannedRun(nil),
		startFn: func(context.Context, []string, io.Writer) (Stdio, error) {
			return stdio, nil
		},
	}
	m := newTestManager(t, testRegistry(t, attachUnderGateHost()), fr, Options{controllerVersionOverride: "dev"})
	host, ok := m.reg.Get(attachUnderGateHost().Name)
	if !ok {
		t.Fatalf("the test registry holds no %q", attachUnderGateHost().Name)
	}

	release, err := m.TryAcquire(host.Name, attachUnderGateCaller())
	if err != nil {
		t.Fatalf("TryAcquire: %v", err)
	}
	defer release()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	ch, _, err := m.AttachUnderGate(ctx, host, attachUnderGateCaller(), true)
	if err != nil {
		select {
		case berr := <-bridgeDone:
			t.Logf("bridge state: %v", berr)
		default:
		}
		t.Fatalf("AttachUnderGate: %v", err)
	}
	transport := ch.Transport()

	// The handshake's own write signaled too; clear it so the next signal is
	// provably the frame this test writes.
	select {
	case <-entered:
	default:
	}

	// The bridge has stopped reading, so this frame's write cannot complete.
	callerCtx, cancelCaller := context.WithCancel(context.Background())
	defer cancelCaller()
	first := make(chan error, 1)
	go func() {
		first <- transport.Send(callerCtx, appwire.NotificationMessage("noop", map[string]int{"seq": 1}))
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the frame never reached the bridge's stdin")
	}

	cancelCaller()
	select {
	case err := <-first:
		t.Fatalf("Send returned after its caller canceled while the write was still blocked: %v", err)
	case <-time.After(50 * time.Millisecond):
	}

	// Let the bridge read the blocked frame: the admitted write completes and
	// the transport stays usable.
	close(resumed)
	select {
	case err := <-first:
		if err != nil {
			t.Fatalf("Send after its caller canceled: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the blocked Send never completed")
	}

	second := make(chan error, 1)
	go func() {
		second <- transport.Send(context.Background(), appwire.NotificationMessage("noop", map[string]int{"seq": 2}))
	}()
	select {
	case err := <-second:
		if err != nil {
			t.Fatalf("Send after another caller canceled: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the send after another caller canceled never completed")
	}
}
