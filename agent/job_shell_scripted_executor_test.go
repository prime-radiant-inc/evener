package agent

import (
	"context"
	"io"

	"primeradiant.com/evener/agent/execenv"
)

// scriptedShellExecutor is a StreamingExecutor that never forks a process. It
// writes its chunks to the job's output synchronously, before returning the
// handle, then hands back a StreamHandle whose Wait returns exitCode and
// waitErr and whose Signal closes signaled when set. On startErr it returns
// (nil, startErr); otherwise it always returns a handle with non-nil Wait and
// Signal.
type scriptedShellExecutor struct {
	chunks   [][]byte
	exitCode int
	waitErr  error
	startErr error
	signaled chan struct{}
}

func (e *scriptedShellExecutor) StreamCommand(_ context.Context, _ string, _ string, _ map[string]string, out io.Writer) (*execenv.StreamHandle, error) {
	if e.startErr != nil {
		return nil, e.startErr
	}
	// Writes flow through shellOutputWriter -> appendJobOutput -> OutputStore in
	// runShell's own goroutine, so the whole log is durable before Wait returns
	// and the foreground capture path reads a settled store.
	for _, c := range e.chunks {
		_, _ = out.Write(c)
	}
	return &execenv.StreamHandle{
		Wait: func() (int, error) { return e.exitCode, e.waitErr },
		Signal: func() {
			if e.signaled != nil {
				select {
				case <-e.signaled:
				default:
					close(e.signaled)
				}
			}
		},
	}, nil
}
