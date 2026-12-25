package hub

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/testwait"
)

// failAfterWriter forwards writes until fail is closed, then returns err.
type failAfterWriter struct {
	io.Writer
	fail    <-chan struct{}
	partial bool
	err     error
}

func (w failAfterWriter) Write(p []byte) (int, error) {
	select {
	case <-w.fail:
		if w.partial {
			return 1, w.err
		}
		return 0, w.err
	default:
		return w.Writer.Write(p)
	}
}

// The peer of an attach can go away while the hub still has a message for it.
// Its stdin stays open here, so the failed write is the only thing that can
// tell the bridge.
func TestAttachTreatsAHangUpFoundByAWriteAsACleanClose(t *testing.T) {
	root, state := endpointTestRoot(t)
	path := endpointTestConfig(t, root, state, "127.0.0.1:0")
	runSocketTestHub(t, path, state)
	errOther := errors.New("stdout failed")
	for name, tc := range map[string]struct {
		err     error
		partial bool
		want    error
	}{
		"before a frame":        {err: io.ErrClosedPipe},
		"partway through one":   {err: io.ErrClosedPipe, partial: true},
		"any other write error": {err: errOther, want: errOther},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), testwait.Budget(t))
			defer cancel()
			stdin, input := io.Pipe()
			defer input.Close()
			output, stdout := io.Pipe()
			defer output.Close()
			hungUp := make(chan struct{})
			deps := defaultMainDeps()
			deps.stdin, deps.stdout = stdin, failAfterWriter{Writer: stdout, fail: hungUp, partial: tc.partial, err: tc.err}
			deps.notifyContext = func(context.Context, ...os.Signal) (context.Context, context.CancelFunc) {
				return context.WithCancel(ctx)
			}
			done := make(chan error, 1)
			go func() { done <- runAttach([]string{"--stdio", "--config", path}, io.Discard, deps) }()
			hangUpWithAReplyDue(ctx, t, input, output, func() { close(hungUp) })
			if err := <-done; !errors.Is(err, tc.want) || ctx.Err() != nil {
				t.Fatalf("attach = %v (context %v), want %v", err, ctx.Err(), tc.want)
			}
		})
	}
}

func TestAttachProcessExitsCleanlyWhenItsReaderLeaves(t *testing.T) {
	root, state := endpointTestRoot(t)
	bin := filepath.Join(liveStackBinaries(t, repoRootForTestMain()), "evener")
	path := endpointTestConfig(t, root, state, "127.0.0.1:0")
	runSocketTestHub(t, path, state)
	ctx, cancel := context.WithTimeout(t.Context(), testwait.Budget(t))
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "hub", "attach", "--stdio", "--config", path)
	input, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	output, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	hangUpWithAReplyDue(ctx, t, input, output, func() { _ = output.Close() })
	// StdinPipe is closed by Wait only after the process has exited.
	if err := cmd.Wait(); err != nil {
		t.Fatalf("attach exit: %v", err)
	}
}

// hangUpWithAReplyDue completes a handshake through the bridge, stops reading,
// and then asks the hub for one more reply.
func hangUpWithAReplyDue(ctx context.Context, t *testing.T, input io.WriteCloser, output io.ReadCloser, hangUp func()) {
	t.Helper()
	peer := appwire.NewStreamTransport(&endpointJourneyStdio{ReadCloser: output, WriteCloser: input})
	request := func(id int64, method string, params any) {
		t.Helper()
		if err := peer.Send(ctx, appwire.RequestMessage(appwire.NewIntID(id), method, params)); err != nil {
			t.Fatal(err)
		}
	}
	request(1, appwire.MethodInitialize, appwire.InitializeParams{ProtocolVersion: appwire.ProtocolVersion})
	reply, err := peer.Recv(ctx)
	if err != nil || reply.Response == nil {
		t.Fatalf("initialize through attach: %+v, %v", reply, err)
	}
	hangUp()
	request(2, appwire.MethodPing, nil)
}
