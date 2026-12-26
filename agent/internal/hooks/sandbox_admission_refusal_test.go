//go:build linux

package hooks

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/sandbox/sandboxtest"
)

// A hook whose sandbox does not match its policy is refused: the refusal reaches
// Run's caller, the hook never runs, and its launcher is reaped.
func TestHookRefusedAtAdmissionRunsNothingAndReapsTheLauncher(t *testing.T) {
	if testing.Short() {
		t.Skip("real-bwrap integration test skipped under -short")
	}
	facts := sandbox.RealProber{}.Probe()
	if facts.OS != "linux" || !facts.BwrapCapable || facts.BwrapPath == "" {
		t.Skip("bwrap not capable on this host")
	}
	facts.Home = t.TempDir()
	cwd := sandboxtest.MaterializeWorkspace(t, sandbox.MainCheckout)
	extra, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	rp, err := sandbox.Resolve(sandbox.SandboxPolicy{Mode: sandbox.ModeWorkspaceWrite, ExtraWritableRoots: []string{extra}}, facts, cwd)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	w, err := sandbox.NewWrapper(rp, facts.BwrapPath, sandbox.SessionDirs{Scratch: t.TempDir(), Tmp: t.TempDir()})
	if err != nil {
		t.Fatalf("NewWrapper: %v", err)
	}
	reaped := false
	runtime := systemCommandHookRuntime{run: func(ctx context.Context, inv commandHookInvocation, cmd *exec.Cmd) error {
		restore := sandboxtest.ReplaceWithLink(t, extra, outside)
		err := runSystemCommandHookProcess(ctx, inv, cmd)
		restore()
		reaped = cmd.ProcessState != nil
		return err
	}}
	_, err = runtime.Run(context.Background(), commandHookInvocation{
		Program: "/bin/sh", Args: []string{"-c", "echo x > " + filepath.Join(extra, "marker")},
		Dir: cwd, Timeout: 20 * time.Second, Env: []string{"PATH=/usr/bin:/bin", "HOME=" + facts.Home}, SandboxWrapper: w,
	})
	if _, refused := errors.AsType[*sandbox.RefusalError](err); !refused {
		t.Fatalf("Run = %v, want a sandbox refusal", err)
	}
	if !reaped {
		t.Error("the refused launcher was not reaped")
	}
	for _, dir := range []string{extra, outside} {
		if _, err := os.Lstat(filepath.Join(dir, "marker")); err == nil {
			t.Errorf("the refused hook wrote into %s", dir)
		}
	}
}
