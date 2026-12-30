//go:build !linux && !darwin

package hub

import (
	"os"
	"os/exec"
)

func stopProcessGracefully(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil || cmd.ProcessState != nil {
		return
	}
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
}

func stopProcessWithWait[T any](proc *os.Process, done <-chan T) {
	if proc == nil {
		return
	}
	_ = proc.Kill()
	<-done
}
