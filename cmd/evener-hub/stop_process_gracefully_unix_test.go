//go:build linux || darwin

package hub

import (
	"context"
	"os"
	"os/exec"
	"syscall"
	"time"
)

const testProcessStopGrace = 2 * time.Second

func stopProcessGracefully(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil || cmd.ProcessState != nil {
		return
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = cmd.Wait()
	}()
	stopProcessWithWait(cmd.Process, done)
}

func stopProcessWithWait[T any](proc *os.Process, done <-chan T) {
	if proc == nil {
		return
	}
	_ = proc.Signal(syscall.SIGTERM)
	ctx, cancel := context.WithTimeout(context.Background(), testProcessStopGrace)
	defer cancel()
	select {
	case <-done:
		return
	case <-ctx.Done():
	}
	_ = proc.Kill()
	<-done
}
