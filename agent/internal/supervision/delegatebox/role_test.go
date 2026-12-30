package delegatebox

import (
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/gittest"
)

func sandboxLane(t *testing.T) (string, sandbox.HostFacts) {
	t.Helper()
	_, lane := gittest.NewLinkedWorktree(t)
	return lane, sandbox.HostFacts{OS: "linux", Home: t.TempDir(), BwrapPath: "/usr/bin/bwrap", BwrapCapable: true}
}

// TestReadOnlyDelegateSandbox_RestrictedParentBlocksWrites keeps the restricted
// parent's narrower read surface while removing every persistent write root. A
// read-only child under a restricted parent must not fall back to the parent's
// ordinary workspace-write scope just because ModeReadOnly and ModeRestricted are
// incomparable in the normal mode lattice.
func TestReadOnlyDelegateSandbox_RestrictedParentBlocksWrites(t *testing.T) {
	t.Parallel()
	lane, facts := sandboxLane(t)
	resolved, err := sandbox.Resolve(sandbox.SandboxPolicy{Mode: sandbox.ModeRestricted, Network: new(true)}, facts, lane)
	if err != nil {
		t.Fatal(err)
	}
	local := execenv.NewLocalExecutionEnvironment(lane)
	local.Sandbox = &resolved
	parent := Parent(local)

	policy, err := parent.ReadOnly(func() sandbox.HostFacts {
		t.Fatal("a restricted parent must not probe the host")
		return facts
	}, execenv.FileToolEnforceable)
	if err != nil {
		t.Fatalf("readOnlyDelegateSandbox: %v", err)
	}
	if policy == nil || policy.Mode != sandbox.ModeRestricted || !policy.WriteBlocked {
		t.Fatalf("restricted read-only delegate policy = %+v, want restricted/write-blocked", policy)
	}
	rp, err := ResolveForLaunch(local, *policy, facts)
	if err != nil {
		t.Fatalf("Resolve restricted read-only delegate policy: %v", err)
	}
	if len(rp.FileTool.WriteRoots) != 0 || len(rp.Spawned.WriteRoots) != 0 {
		t.Fatalf("write-blocked policy retained persistent write roots: file=%v spawned=%v", rp.FileTool.WriteRoots, rp.Spawned.WriteRoots)
	}
}

// TestReadOnlyDelegateSandbox_DegradesWhenHostCannotEnforce: choosing a read-only
// delegate scope is not, by itself, a request the host must be able to satisfy
// with an OS sandbox. Where no backend can enforce ModeReadOnly the derived scope
// becomes write-blocked OFF — the delegate keeps its capability and loses every
// file-tool write root — instead of refusing the spawn.
func TestReadOnlyDelegateSandbox_DegradesWhenHostCannotEnforce(t *testing.T) {
	t.Parallel()
	lane, enforcing := sandboxLane(t)
	facts := sandbox.HostFacts{OS: "linux", Home: enforcing.Home}
	parent := Parent(&execenv.LocalExecutionEnvironment{})

	policy, err := parent.ReadOnly(func() sandbox.HostFacts { return facts }, execenv.FileToolEnforceable)
	if err != nil {
		t.Fatalf("a derived read-only scope must not refuse on a backendless host: %v", err)
	}
	if policy == nil || policy.Mode != sandbox.ModeOff || !policy.WriteBlocked {
		t.Fatalf("degraded read-only delegate policy = %+v, want off/write-blocked", policy)
	}
	rp, err := sandbox.Resolve(*policy, facts, lane)
	if err != nil {
		t.Fatalf("Resolve degraded policy: %v", err)
	}
	if rp.Enforced() {
		t.Error("the degraded policy must not claim an OS sandbox it does not have")
	}
	if !rp.FileToolConfined() {
		t.Error("the degraded policy must confine the file tools")
	}
	if len(rp.FileTool.WriteRoots) != 0 || len(rp.Spawned.WriteRoots) != 0 {
		t.Errorf("degraded policy retained write roots: file=%v spawned=%v", rp.FileTool.WriteRoots, rp.Spawned.WriteRoots)
	}

	// The same derivation on a host that CAN enforce is untouched: degrading is a
	// last resort, never a shortcut past a working backend.
	enforced, err := parent.ReadOnly(func() sandbox.HostFacts { return enforcing }, execenv.FileToolEnforceable)
	if err != nil {
		t.Fatalf("readOnlyDelegateSandbox on a bwrap host: %v", err)
	}
	if enforced == nil || enforced.Mode != sandbox.ModeReadOnly {
		t.Fatalf("read-only delegate on a bwrap host = %+v, want an enforced read-only box", enforced)
	}
}

// TestRestoreDelegateSandboxFloorDegradesForReadOnlyCeiling: a degraded delegate
// persists no sandbox snapshot (there is no OS box to record), so resuming it
// re-derives the floor from its structured tool ceiling. That derivation must
// produce the same write-blocked box and must not trip the write-capable guard
// that exists to stop a read-only delegate resuming with workspace writes.
func TestRestoreDelegateSandboxFloorDegradesForReadOnlyCeiling(t *testing.T) {
	t.Parallel()
	lane, enforcing := sandboxLane(t)
	env := execenv.NewLocalExecutionEnvironment(lane)
	host := func() sandbox.HostFacts { return sandbox.HostFacts{OS: "linux", Home: enforcing.Home} }

	descriptor := delegatestore.Descriptor{ToolNameCeiling: []string{"read_file", "grep", "glob"}}
	policy, err := Restore(&descriptor, func() execenv.ExecutionEnvironment { return env }, host, execenv.FileToolEnforceable)
	if err != nil {
		t.Fatalf("restoring a read-only delegate on a backendless host must not fail closed: %v", err)
	}
	if policy == nil || policy.Mode != sandbox.ModeOff || !policy.WriteBlocked {
		t.Fatalf("restored floor = %+v, want the degraded off/write-blocked box", policy)
	}
	if descriptor.Sandbox != nil {
		t.Fatalf("degraded policy persisted as %+v", descriptor.Sandbox)
	}
}
