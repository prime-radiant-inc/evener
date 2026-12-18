package acpprofile

import (
	"context"
	"os/exec"
	"strings"
	"time"
)

// versionProbeTimeout bounds an agent's --version run so a hung agent degrades
// to no reported version rather than holding the caller.
const versionProbeTimeout = 2 * time.Second

// Version runs an agent's standard --version probe and returns the first output
// line. A failed, silent, or slow probe degrades to no version: an agent
// without a working --version still launches.
func Version(ctx context.Context, path string) string {
	ctx, cancel := context.WithTimeout(ctx, versionProbeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "--version")
	// A killed shell can leave a pipe-holding child alive; bound the wait so a
	// slow probe never outlives its timeout.
	cmd.WaitDelay = 250 * time.Millisecond
	out, err := cmd.CombinedOutput()
	if err != nil {
		return ""
	}
	line, _, _ := strings.Cut(string(out), "\n")
	return strings.TrimSpace(line)
}
