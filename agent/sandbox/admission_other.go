//go:build !linux

package sandbox

import (
	"context"
	"os/exec"
)

// holdForAdmission leaves argv as it is: only bubblewrap, on Linux, mounts
// anything for Admit to check.
func (w *Wrapper) holdForAdmission(_ *exec.Cmd, argv []string) ([]string, error) {
	return argv, nil
}

// admitPending has nothing to admit where nothing was held.
func admitPending(context.Context, *exec.Cmd) error { return nil }
