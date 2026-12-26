//go:build linux

package execenv

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/sandbox"
)

// A session whose workspace holds the temp dir writes nothing outside its policy,
// and its end removes nothing outside its own directories, whatever its commands
// did in the workspace.
func TestSandboxedSessionStaysInsideItsPolicyWithTheTempDirInTheWorkspace(t *testing.T) {
	bwrapPath := realBwrapPath(t)
	// Outside /tmp, which the sandbox replaces with its own.
	root, err := os.MkdirTemp("/var/tmp", "evener-outside-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	workspace, outside := filepath.Join(root, "work"), filepath.Join(root, "outside")
	for _, dir := range []string{workspace, filepath.Join(outside, "S1")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	transcript := filepath.Join(outside, "S1", "transcript")
	if err := os.WriteFile(transcript, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	workspaceHoldingTheTempDir(t, workspace, openTempBase(t, filepath.Join(root, "base")))

	policy, err := sandbox.Resolve(sandbox.SandboxPolicy{Mode: sandbox.ModeWorkspaceWrite},
		sandbox.HostFacts{OS: "linux", Home: t.TempDir(), BwrapPath: bwrapPath, BwrapCapable: true}, workspace)
	if err != nil {
		t.Fatal(err)
	}
	env := NewLocalExecutionEnvironment(workspace)
	env.SetScratchIdentity("S1", "S1")
	if err := env.EnableSandbox(&policy); err != nil {
		t.Fatalf("EnableSandbox: %v", err)
	}
	run := func(script string) string {
		t.Helper()
		result, _ := env.ExecCommand(context.Background(), script, 20000, "", nil)
		return result.Stdout
	}
	tmpDir := strings.TrimSpace(run(`printf %s "$TMPDIR"`))
	if tmpDir == "" {
		t.Fatal("command ran with empty TMPDIR")
	}
	if _, err := os.Stat(tmpDir); err != nil {
		t.Fatalf("TMPDIR %s does not exist before teardown: %v", tmpDir, err)
	}
	out := run(`echo RAN; touch '` + outside + `/added'; touch "$EVENER_SCRATCH_DIR/own" && echo SCRATCH`)
	for _, marker := range []string{"RAN", "SCRATCH"} {
		if !strings.Contains(out, marker) {
			t.Errorf("the session stopped working, missing %s: %q", marker, out)
		}
	}
	env.Cleanup()
	if err := env.EndSessionScratch(); err != nil {
		t.Errorf("EndSessionScratch: %v", err)
	}
	if _, err := os.Lstat(tmpDir); !os.IsNotExist(err) {
		t.Errorf("ending the session did not remove its temp directory %s: %v", tmpDir, err)
	}
	if _, err := os.Lstat(filepath.Join(outside, "added")); !os.IsNotExist(err) {
		t.Errorf("a command wrote outside the sandbox: %v", err)
	}
	if _, err := os.Stat(transcript); err != nil {
		t.Errorf("ending the session removed a file outside its directories: %v", err)
	}
}
