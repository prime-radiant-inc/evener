package main

import (
	"io"
	"os"
	"path/filepath"
	"testing"
)

// dispatchTMPDIR runs mainWithDeps with a dispatch stub and returns the TMPDIR
// the dispatched command would see. The sentinel distinguishes "dispatch never
// ran" from an unset TMPDIR.
func dispatchTMPDIR(t *testing.T, args []string) string {
	t.Helper()
	deps := defaultMainDeps()
	seen := "\x00"
	deps.dispatch = func([]string, io.Reader, io.Writer, io.Writer) (bool, string, error) {
		seen = os.Getenv("TMPDIR")
		return true, "", nil
	}
	deps.exit = func(int) {}
	deps.args = args
	mainWithDeps(deps)
	return seen
}

// The repair must happen before dispatch, so `evener serve --resume` and the
// `evener hub` subcommand both start from a usable temp dir.
func TestMainWithDepsDropsDeadTMPDIRBeforeDispatch(t *testing.T) {
	dead := filepath.Join(t.TempDir(), "gone", "tmp")
	t.Setenv("TMPDIR", dead)
	if seen := dispatchTMPDIR(t, []string{"serve"}); seen != "" {
		t.Fatalf("dispatch saw TMPDIR %q; a dead value must be removed, not just changed", seen)
	}
}

// A hub or serve daemon outlives the session that launched it. Its TMPDIR can
// name a live session temp directory or scratch tree that the session's
// teardown reclaims, so the daemon must not keep one even though it exists.
func TestMainWithDepsDropsSessionScopedTMPDIRForDaemons(t *testing.T) {
	tests := []struct {
		command string
		dir     string
	}{
		{command: "hub", dir: filepath.Join("evener-1000", "tmp", "session")},
		{command: "serve", dir: filepath.Join("evener-1000", "scratch", "root", "session")},
	}
	for _, tt := range tests {
		t.Run(tt.command, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), tt.dir)
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("TMPDIR", dir)
			if seen := dispatchTMPDIR(t, []string{tt.command}); seen != "" {
				t.Fatalf("dispatch saw TMPDIR %q; a session-scoped temp dir must be dropped", seen)
			}
		})
	}
}

// The interactive session itself must keep its session temp dir: it is the
// sandbox contract for the commands the session runs.
func TestMainWithDepsKeepsSessionScopedTMPDIRForSessionCommands(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "evener-1000", "tmp", "session")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", dir)
	if seen := dispatchTMPDIR(t, nil); seen != dir {
		t.Fatalf("dispatch saw TMPDIR %q; an interactive session must keep its session temp dir", seen)
	}
}
