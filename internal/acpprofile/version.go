package acpprofile

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"strings"
	"time"
)

// versionProbeTimeout bounds an agent's --version run so a hung agent degrades
// to no reported version rather than holding the caller.
const versionProbeTimeout = 2 * time.Second

// versionProbeOutput bounds the bytes kept from an agent's stdout: a version
// line is short, and a chatty agent must not make the probe hold its flood.
const versionProbeOutput = 4096

// Version runs the profile's standard --version probe and returns the first
// output line. The probe is a vendor invocation like any other: it runs in the
// profile's filtered environment and never inherits Evener's bearer or
// configuration, it runs in a disposable directory rather than the hub's own,
// and its diagnostics on stderr never become a version. A manual row resolves
// no agent path, so its command is the agent. A failed, silent, or slow probe
// degrades to no version: an agent without a working --version still launches.
func (p Profile) Version(ctx context.Context) string {
	path := p.agentPath
	if path == "" {
		path = p.Command
	}
	if path == "" {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, versionProbeTimeout)
	defer cancel()
	dir, err := os.MkdirTemp("", "evener-acp-version-")
	if err != nil {
		return ""
	}
	defer func() { _ = os.RemoveAll(dir) }()
	cmd := exec.CommandContext(ctx, path, "--version")
	cmd.Dir = dir
	cmd.Env = p.Environment(os.Environ())
	// A killed shell can leave a pipe-holding child alive; bound the wait so a
	// slow probe never outlives its timeout.
	cmd.WaitDelay = 250 * time.Millisecond
	var out boundedBuffer
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		return ""
	}
	line, _, _ := strings.Cut(out.String(), "\n")
	return strings.TrimSpace(line)
}

// boundedBuffer keeps at most versionProbeOutput bytes and reports every write
// as consumed, so the child is never blocked by the cap. The buffer is a field
// rather than an embedding: an embedded bytes.Buffer's ReadFrom would bypass
// Write and take the whole flood.
type boundedBuffer struct{ buf bytes.Buffer }

func (b *boundedBuffer) Write(p []byte) (int, error) {
	if remaining := versionProbeOutput - b.buf.Len(); remaining > 0 {
		if len(p) > remaining {
			_, _ = b.buf.Write(p[:remaining])
		} else {
			_, _ = b.buf.Write(p)
		}
	}
	return len(p), nil
}

func (b *boundedBuffer) String() string { return b.buf.String() }
