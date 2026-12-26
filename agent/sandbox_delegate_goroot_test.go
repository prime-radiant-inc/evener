package agent

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/sandbox/sandboxtest"
	"primeradiant.com/evener/gittest"
)

// grantsToolchain reports whether a policy admits dir as a read root of its
// own.
func grantsToolchain(rp *sandbox.ResolvedPolicy, dir string) bool {
	if rp == nil {
		return false
	}
	want, err := os.Stat(dir)
	if err != nil {
		return false
	}
	return slices.ContainsFunc(rp.Spawned.ReadRoots, func(root string) bool {
		got, err := os.Stat(root)
		return err == nil && os.SameFile(got, want)
	})
}

// A Go toolchain the parent session keeps inside its own worktree is admitted
// with that worktree. A delegate started in another worktree with an explicit
// sandbox must not receive it as a read root of its own: the parent can write
// that tree, so a task there could replace the toolchain with a link and have
// the delegate read wherever the link leads. A toolchain outside every
// worktree is granted as usual.
func TestExplicitDelegateSandboxLeavesTheParentWorktreeToolchainBehind(t *testing.T) {
	main := t.TempDir()
	gittest.Run(t, main, "init", "-q")
	gittest.Run(t, main, "commit", "-q", "--allow-empty", "-m", "init")
	laneA := main + "-a"
	laneB := main + "-b"
	gittest.Run(t, main, "worktree", "add", "-q", laneA)
	gittest.Run(t, main, "worktree", "add", "-q", laneB)

	delegate := func(toolchain string) *sandbox.ResolvedPolicy {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(toolchain, "bin"), 0o755); err != nil {
			t.Fatal(err)
		}
		facts := sandbox.HostFacts{OS: "linux", Home: t.TempDir(), BwrapPath: "/usr/bin/bwrap", BwrapCapable: true, GoRoot: toolchain}
		net := true
		parent, err := sandbox.Resolve(sandbox.SandboxPolicy{Mode: sandbox.ModeRestricted, Network: &net}, facts, laneA)
		if err != nil {
			t.Fatalf("resolve the parent policy: %v", err)
		}
		env := execenv.NewLocalExecutionEnvironment(laneA)
		env.Sandbox = &parent
		t.Cleanup(env.Cleanup)
		s := &Session{cfg: SessionConfig{
			Sandbox:    sandbox.ModeRestricted.String(),
			SandboxNet: &net,
			testOnly:   testConfig{sandboxProber: sandboxtest.FakeProber{Facts: facts}},
		}, env: env}

		child, owns, err := s.prepareSubagentEnvironmentFor(laneB, &sandbox.SandboxPolicy{Mode: sandbox.ModeRestricted, Network: &net}, "", "")
		if err != nil {
			t.Fatalf("prepare the delegate environment: %v", err)
		}
		if !owns {
			t.Fatal("the delegate must own a fresh environment")
		}
		local, ok := child.(*execenv.LocalExecutionEnvironment)
		if !ok {
			t.Fatalf("delegate environment is %T, want a local execution environment", child)
		}
		return local.Sandbox
	}

	if rp := delegate(filepath.Join(laneA, "vendor", "go")); grantsToolchain(rp, filepath.Join(laneA, "vendor", "go")) {
		t.Errorf("a toolchain inside the parent's worktree became a read root of the delegate's: %v", rp.Spawned.ReadRoots)
	}
	outside := filepath.Join(t.TempDir(), "sdk", "go")
	if rp := delegate(outside); !grantsToolchain(rp, outside) {
		t.Errorf("a toolchain outside every worktree was not granted to the delegate: %v", rp.Spawned.ReadRoots)
	}
}
