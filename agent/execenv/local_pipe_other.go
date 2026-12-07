//go:build !unix

package execenv

import (
	"os"
	"syscall"
)

func pipeProcessSysProcAttr() *syscall.SysProcAttr {
	return nil
}

func killPipeProcessGroup(pid int) {
	if pid <= 0 {
		return
	}
	if proc, err := os.FindProcess(pid); err == nil {
		_ = proc.Kill()
	}
}
