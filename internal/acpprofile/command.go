package acpprofile

import (
	"context"
	"os"
	"os/exec"
)

// NewCommand uses the same working directory and host environment policy for
// both an ordinary session and a disposable connection check.
func (p Profile) NewCommand(ctx context.Context, cwd string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, p.Command, p.Args...)
	cmd.Dir = cwd
	cmd.Env = p.Environment(os.Environ())
	return cmd
}
