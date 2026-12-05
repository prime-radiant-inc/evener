package acpinstall

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// The Linux pins import versioned glibc symbols. Pi and Codex both ship Node,
// which raises their minimum above that of their native harness executable.
func (h platform) prerequisite(ctx context.Context, id string) string {
	if h.os != "linux" {
		return ""
	}
	var minor int
	switch id {
	case "opencode":
		minor = 17
	case "claude":
		minor = 26
	case "pi", "codex":
		minor = 28
	default:
		return ""
	}
	var loader string
	switch h.arch {
	case "amd64":
		loader = "/lib64/ld-linux-x86-64.so.2"
	case "arm64":
		loader = "/lib/ld-linux-aarch64.so.1"
	default:
		return ""
	}
	required := fmt.Sprintf("This installer requires glibc 2.%d or newer", minor)
	// Have the pinned interpreter resolve libc with its own library search path.
	// Older supported interpreters do not implement --version.
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, filepath.Join(h.root, loader), "libc.so.6")
	cmd.Env, cmd.Dir = []string{"LC_ALL=C"}, h.root
	out, err := cmd.Output()
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Sprintf("%s. This host is missing the loader %s.", required, loader)
	}
	_, version, found := strings.Cut(string(out), "release version ")
	var major, got int
	if n, _ := fmt.Sscanf(version, "%d.%d", &major, &got); err != nil || !found || n != 2 {
		return fmt.Sprintf("%s. This host could not load and identify libc.so.6 using %s.", required, loader)
	}
	if major < 2 || major == 2 && got < minor {
		return fmt.Sprintf("%s. This host has glibc %d.%d.", required, major, got)
	}
	return ""
}
