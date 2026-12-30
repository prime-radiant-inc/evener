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

// The peer of an attach can go away while the hub still has a message for it.
// Its stdin stays open here, so the failed write is the only thing that can
// tell the bridge.
func TestAttachTreatsAHangUpFoundByAWriteAsACleanClose(t *testing.T) {
	root, state := endpointTestRoot(t)
	path := endpointTestConfig(t, root, state, "127.0.0.1:0")
	runSocketTestHub(t, path, state)
	errOther := errors.New("stdout failed")
	for name, tc := range map[string]struct {
		writeErr error
		midFrame bool
		want     error
	}{
		"before a frame":        {writeErr: io.ErrClosedPipe},
		"partway through one":   {writeErr: io.ErrClosedPipe, midFrame: true},
		"any other write error": {writeErr: errOther, want: errOther},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), testwait.Budget(t))
			defer cancel()
			stdin, input := io.Pipe()
			defer input.Close()
			output, stdout := io.Pipe()
			defer output.Close()
			deps := defaultMainDeps()
			deps.stdin, deps.stdout = stdin, stdout
			deps.notifyContext = func(context.Context, ...os.Signal) (context.Context, context.CancelFunc) {
				return context.WithCancel(ctx)
			}
			done := make(chan error, 1)
			go func() { done <- runAttach([]string{"--stdio", "--config", path}, io.Discard, deps) }()
			ping := initializeThroughAttach(ctx, t, input, output)
			if tc.midFrame {
				// The pipe holds nothing, so one byte read leaves the bridge
				// partway through writing a frame.
				if err := ping(); err != nil {
					t.Fatal(err)
				}
				if _, err := io.ReadFull(output, make([]byte, 1)); err != nil {
					t.Fatal(err)
				}
				_ = output.CloseWithError(tc.writeErr)
			} else {
				_ = output.CloseWithError(tc.writeErr)
				_ = ping()
			}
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
	ping := initializeThroughAttach(ctx, t, input, output)
	_ = output.Close()
	_ = ping()
	// StdinPipe is closed by Wait only after the process has exited.
	if err := cmd.Wait(); err != nil {
		t.Fatalf("attach exit: %v", err)
	}
}

// initializeThroughAttach completes a handshake through the bridge. The returned
// ping makes the hub owe the bridge one more frame. After the peer has stopped
// reading, a ping can fail: a notification the hub sent on its own may already
// have shown the bridge that its peer is gone.
func initializeThroughAttach(ctx context.Context, t *testing.T, input io.WriteCloser, output io.ReadCloser) (ping func() error) {
	t.Helper()
	peer := appwire.NewStreamTransport(&endpointJourneyStdio{ReadCloser: output, WriteCloser: input})
	if err := peer.Send(ctx, appwire.RequestMessage(appwire.NewIntID(1), appwire.MethodInitialize, appwire.InitializeParams{ProtocolVersion: appwire.ProtocolVersion})); err != nil {
		t.Fatal(err)
	}
	for {
		msg, err := peer.Recv(ctx)
		if err != nil {
			t.Fatalf("initialize through attach: %v", err)
		}
		if msg.Notification != nil {
			continue
		}
		if msg.Response == nil {
			t.Fatalf("initialize through attach: %+v", msg)
		}
		return func() error {
			return peer.Send(ctx, appwire.RequestMessage(appwire.NewIntID(2), appwire.MethodPing, nil))
		}
	}
}
