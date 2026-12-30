package delegatebox

import (
	"encoding/json"
	"slices"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/sandbox"
)

func TestSandboxSnapshotRoundTrip(t *testing.T) {
	t.Parallel()
	lane, facts := sandboxLane(t)
	net := true
	inputs := sandbox.SandboxPolicy{
		Mode:               sandbox.ModeRestricted,
		Network:            &net,
		DenylistAdd:        []string{"/opt/tight-secret"},
		DenylistRemove:     []string{"/home/x/.kube"},
		ExtraWritableRoots: []string{"/srv/build"},
		ExtraReadRoots:     []string{"/srv/ro"},
	}
	snapshot := Snapshot(&inputs)
	if snapshot == nil {
		t.Fatal("a sandboxed policy must yield a snapshot")
	}
	policy := PolicyFromSnapshot(snapshot)
	if policy == nil || policy.Mode != sandbox.ModeRestricted ||
		!slices.Contains(policy.DenylistAdd, "/opt/tight-secret") ||
		!slices.Contains(policy.DenylistRemove, "/home/x/.kube") ||
		!slices.Contains(policy.ExtraWritableRoots, "/srv/build") ||
		!slices.Contains(policy.ExtraReadRoots, "/srv/ro") {
		t.Fatalf("stable snapshot round trip lost policy inputs: %#v", policy)
	}
	policy.DenylistAdd[0] = "mutated"
	if snapshot.DenylistAdd[0] != "/opt/tight-secret" {
		t.Fatal("stable sandbox policy aliases its durable descriptor")
	}

	resolved, err := sandbox.Resolve(sandbox.SandboxPolicy{Mode: inputs.Mode, Network: inputs.Network, DenylistAdd: inputs.DenylistAdd}, facts, lane)
	if err != nil {
		t.Fatal(err)
	}
	env := &execenv.LocalExecutionEnvironment{Sandbox: &resolved}
	if envSnapshot := SnapshotFromEnv(env); envSnapshot == nil || !slices.Contains(envSnapshot.DenylistAdd, "/opt/tight-secret") {
		t.Fatalf("environment snapshot lost the denylist delta: %#v", envSnapshot)
	}
}

func TestSandboxSnapshotOffIsNil(t *testing.T) {
	t.Parallel()
	env := execenv.NewLocalExecutionEnvironment(t.TempDir())
	if snapshot := SnapshotFromEnv(env); snapshot != nil {
		t.Fatalf("an off environment must yield a nil snapshot, got %#v", snapshot)
	}
	if policy := PolicyFromSnapshot(&delegatestore.SandboxSnapshot{Mode: "not-a-mode"}); policy != nil {
		t.Fatalf("malformed stable sandbox mode yielded a policy: %#v", policy)
	}
}

func TestDelegateDescriptorJSONRoundTripSnapshot(t *testing.T) {
	t.Parallel()
	net := false
	descriptor := delegatestore.Descriptor{
		ChildSessionID: "child",
		Sandbox: Snapshot(&sandbox.SandboxPolicy{
			Mode:        sandbox.ModeWorkspaceWrite,
			Network:     &net,
			DenylistAdd: []string{"/opt/a"},
		}),
	}
	encoded, err := json.Marshal(descriptor)
	if err != nil {
		t.Fatal(err)
	}
	var restored delegatestore.Descriptor
	if err := json.Unmarshal(encoded, &restored); err != nil {
		t.Fatal(err)
	}
	if restored.Sandbox == nil || restored.Sandbox.Mode != "workspace-write" || restored.Sandbox.Network == nil || *restored.Sandbox.Network || !slices.Contains(restored.Sandbox.DenylistAdd, "/opt/a") {
		t.Fatalf("stable descriptor lost sandbox snapshot: %#v", restored.Sandbox)
	}
}

func TestSandboxSnapshotFromInputs_Off(t *testing.T) {
	t.Parallel()
	snap := Snapshot(&sandbox.SandboxPolicy{Mode: sandbox.ModeOff})
	if snap != nil {
		t.Fatal("expected nil for off mode")
	}
}

func TestSandboxSnapshotFromInputs_WithNetwork(t *testing.T) {
	t.Parallel()
	net := false
	snap := Snapshot(&sandbox.SandboxPolicy{
		Mode:    sandbox.ModeReadOnly,
		Network: &net,
	})
	if snap == nil {
		t.Fatal("expected non-nil snapshot")
	}
	if snap.Mode != "read-only" {
		t.Fatalf("mode = %q, want read_only", snap.Mode)
	}
	if snap.Network == nil || *snap.Network != false {
		t.Fatalf("network = %v, want false", snap.Network)
	}
}

func TestSandboxSnapshotFromInputs_WithoutNetwork(t *testing.T) {
	t.Parallel()
	snap := Snapshot(&sandbox.SandboxPolicy{
		Mode: sandbox.ModeReadOnly,
	})
	if snap == nil {
		t.Fatal("expected non-nil snapshot")
	}
	if snap.Network != nil {
		t.Fatal("expected nil network")
	}
}

func TestSandboxSnapshotFromEnv_NonLocal(t *testing.T) {
	t.Parallel()
	// Use a nil env — should return nil.
	if got := SnapshotFromEnv(nil); got != nil {
		t.Fatal("expected nil for non-local env")
	}
}

func TestParentSandboxModeNet_NonLocal(t *testing.T) {
	t.Parallel()
	if got := Parent(nil); got != (Floor{Mode: sandbox.ModeOff, Network: true}) {
		t.Fatalf("non-local parent = %+v", got)
	}
}

func TestDelegateSandboxSnapshot(t *testing.T) {
	t.Parallel()
	// Nil policy returns nil.
	if got := Snapshot(nil); got != nil {
		t.Fatal("nil policy should return nil")
	}
	// ModeOff returns nil.
	off := &sandbox.SandboxPolicy{Mode: sandbox.ModeOff}
	if got := Snapshot(off); got != nil {
		t.Fatal("ModeOff should return nil")
	}
	// Active policy produces a snapshot with copied slices.
	net := true
	policy := &sandbox.SandboxPolicy{
		Mode:               sandbox.ModeWorkspaceWrite,
		DenylistAdd:        []string{"a"},
		DenylistRemove:     []string{"b"},
		ExtraWritableRoots: []string{"c"},
		ExtraReadRoots:     []string{"d"},
		Network:            &net,
	}
	got := Snapshot(policy)
	if got == nil || got.Mode != "workspace-write" {
		t.Fatalf("snapshot = %+v", got)
	}
	if got.Network == nil || !*got.Network {
		t.Error("network not copied")
	}
	if len(got.DenylistAdd) != 1 || got.DenylistAdd[0] != "a" {
		t.Errorf("denylistAdd = %v", got.DenylistAdd)
	}
	// Nil network stays nil.
	policy.Network = nil
	got = Snapshot(policy)
	if got.Network != nil {
		t.Error("nil network should stay nil")
	}
}

func TestSandboxSnapshotFromEnvNilEnv(t *testing.T) {
	t.Parallel()
	if SnapshotFromEnv(nil) != nil {
		t.Fatalf("expected nil for nil env")
	}
}

func TestCovSandboxPolicyFromStableSnapshot(t *testing.T) {
	t.Parallel()
	// nil snapshot — nil.
	if PolicyFromSnapshot(nil) != nil {
		t.Fatal("nil snapshot should return nil")
	}

	// Invalid mode — nil.
	policy := PolicyFromSnapshot(&delegatestore.SandboxSnapshot{Mode: "invalid_mode"})
	if policy != nil {
		t.Fatal("invalid mode should return nil")
	}

	for _, tc := range []struct {
		name string
		want sandbox.Mode
	}{
		{name: "off", want: sandbox.ModeOff},
		{name: "read-only", want: sandbox.ModeReadOnly},
		{name: "workspace-write", want: sandbox.ModeWorkspaceWrite},
		{name: "restricted", want: sandbox.ModeRestricted},
	} {
		policy = PolicyFromSnapshot(&delegatestore.SandboxSnapshot{Mode: tc.name})
		if policy == nil {
			t.Fatalf("mode %q returned nil", tc.name)
		}
		if policy.Mode != tc.want {
			t.Fatalf("mode %q restored as %v, want %v", tc.name, policy.Mode, tc.want)
		}
		if policy.Network != nil {
			t.Fatalf("mode %q supplied an unset network value: %v", tc.name, *policy.Network)
		}
	}

	// Valid mode with network=true.
	network := true
	policy = PolicyFromSnapshot(&delegatestore.SandboxSnapshot{Mode: "read-only", Network: &network})
	if policy == nil {
		t.Fatal("valid with network should return non-nil")
	}
	if policy.Mode != sandbox.ModeReadOnly {
		t.Fatalf("mode = %v, want %v", policy.Mode, sandbox.ModeReadOnly)
	}
	if policy.Network == nil || !*policy.Network {
		t.Fatal("network should be true")
	}

	// Valid mode with network=false.
	network = false
	policy = PolicyFromSnapshot(&delegatestore.SandboxSnapshot{Mode: "off", Network: &network})
	if policy == nil {
		t.Fatal("valid with network=false should return non-nil")
	}
	if policy.Network == nil || *policy.Network {
		t.Fatal("network should be false")
	}

	// All collection fields and the network pointer are copied rather than
	// sharing mutable snapshot storage.
	network = true
	snapshot := &delegatestore.SandboxSnapshot{
		Mode:               "workspace-write",
		Network:            &network,
		DenylistAdd:        []string{"/bin"},
		DenylistRemove:     []string{"/usr/bin/git"},
		ExtraWritableRoots: []string{"/tmp/write"},
		ExtraReadRoots:     []string{"/tmp/read"},
	}
	policy = PolicyFromSnapshot(snapshot)
	if policy == nil {
		t.Fatal("should return non-nil")
	}
	if policy.Mode != sandbox.ModeWorkspaceWrite {
		t.Fatalf("mode = %v, want %v", policy.Mode, sandbox.ModeWorkspaceWrite)
	}
	if len(policy.DenylistAdd) != 1 || policy.DenylistAdd[0] != "/bin" {
		t.Fatalf("denylist add: %+v", policy.DenylistAdd)
	}
	if len(policy.DenylistRemove) != 1 || policy.DenylistRemove[0] != "/usr/bin/git" {
		t.Fatalf("denylist remove: %+v", policy.DenylistRemove)
	}
	if len(policy.ExtraWritableRoots) != 1 || policy.ExtraWritableRoots[0] != "/tmp/write" {
		t.Fatalf("writable roots: %+v", policy.ExtraWritableRoots)
	}
	if len(policy.ExtraReadRoots) != 1 || policy.ExtraReadRoots[0] != "/tmp/read" {
		t.Fatalf("read roots: %+v", policy.ExtraReadRoots)
	}
	policy.DenylistAdd[0] = "/mutated"
	policy.DenylistRemove[0] = "/mutated"
	policy.ExtraWritableRoots[0] = "/mutated"
	policy.ExtraReadRoots[0] = "/mutated"
	*policy.Network = false
	if snapshot.DenylistAdd[0] != "/bin" || snapshot.DenylistRemove[0] != "/usr/bin/git" || snapshot.ExtraWritableRoots[0] != "/tmp/write" || snapshot.ExtraReadRoots[0] != "/tmp/read" || !*snapshot.Network {
		t.Fatalf("restored policy shares mutable storage with snapshot: snapshot=%+v", snapshot)
	}
}
