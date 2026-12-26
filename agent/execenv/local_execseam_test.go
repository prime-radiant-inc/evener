package execenv

import (
	"context"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

// TestResolveOSVersionFallsBackWhenProbeFails forces the uname/ver probe command
// to fail and asserts resolveOSVersion returns the GOOS/GOARCH fallback string.
// This drives the previously-uncovered probe-error path + fallback return
// through the execCommandContext seam, without depending on the host's uname.
func TestResolveOSVersionFallsBackWhenProbeFails(t *testing.T) {
	orig := execCommandContext
	t.Cleanup(func() { execCommandContext = orig })
	missing := filepath.Join(t.TempDir(), "no-such-probe-binary")
	execCommandContext = func(ctx context.Context, _ string, _ ...string) *exec.Cmd {
		// A path that cannot exist, so .Output() returns a start error and the
		// switch arm falls through to the GOOS/GOARCH fallback.
		return exec.CommandContext(ctx, missing)
	}

	got := resolveOSVersion()
	want := runtime.GOOS + "/" + runtime.GOARCH
	if got != want {
		t.Fatalf("resolveOSVersion() = %q, want fallback %q", got, want)
	}
}
