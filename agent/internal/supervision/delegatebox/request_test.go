package delegatebox

import (
	"errors"
	"slices"
	"testing"

	"primeradiant.com/evener/agent/sandbox"
)

func requireRefusal(t *testing.T, policy *sandbox.SandboxPolicy, err error, fields ...string) {
	t.Helper()
	refusal, ok := errors.AsType[*RequestError](err)
	if policy != nil || !ok || refusal.Class != "invalid_request" || !slices.Equal(refusal.InvalidParameters, fields) {
		t.Fatalf("policy=%+v refusal=%#v (%v), want nil policy and invalid parameters %v", policy, refusal, err, fields)
	}
}

// TestBuildDelegateSandboxPolicy_ModeFloor: a delegate may only request a box at
// least as confining as its parent's. Under a restricted parent every looser mode
// is refused with a legible invalid_request error; under an off parent every mode
// is allowed (off is loosest).
func TestBuildDelegateSandboxPolicy_ModeFloor(t *testing.T) {
	t.Parallel()

	// Restricted parent (net on): only restricted is allowed; off/read-only/
	// workspace-write all grant more access and must be refused.
	for _, mode := range []string{"off", "read-only", "workspace-write"} {
		pol, err := buildPolicy(mode, nil, sandbox.ModeRestricted, true)
		requireRefusal(t, pol, err, "sandbox")
	}
	if _, err := buildPolicy("restricted", nil, sandbox.ModeRestricted, true); err != nil {
		t.Errorf("restricted delegate under a restricted parent must be allowed, got %v", err)
	}

	// Off parent: every NON-OFF mode is allowed and carries the requested mode; an
	// explicit off with no net is treated as inherit (nil policy — no needless clone).
	for name, mode := range map[string]sandbox.Mode{
		"read-only":       sandbox.ModeReadOnly,
		"workspace-write": sandbox.ModeWorkspaceWrite,
		"restricted":      sandbox.ModeRestricted,
	} {
		pol, err := buildPolicy(name, nil, sandbox.ModeOff, true)
		if err != nil {
			t.Errorf("delegate %q under an off parent must be allowed, got %v", name, err)
			continue
		}
		if pol == nil || pol.Mode != mode {
			t.Errorf("delegate %q under an off parent = %+v, want mode %v", name, pol, mode)
		}
	}
	if pol, err := buildPolicy("off", nil, sandbox.ModeOff, true); err != nil || pol != nil {
		t.Errorf("explicit off under an off parent must be inherit (nil), got %+v, %v", pol, err)
	}
}

// TestBuildDelegateSandboxPolicy_FloorErrorNamesAxisAndAllowedSet: the floor refusal
// must not read as false for the incomparable pair (a read-only parent refusing a
// restricted child — restricted is intuitively tighter; the real reason is the WRITE
// axis). It names the confinement failure and lists the recoverable set, mirroring
// the delegation-allowance error's "valid grants" style.
func TestBuildDelegateSandboxPolicy_FloorErrorNamesAxisAndAllowedSet(t *testing.T) {
	t.Parallel()
	policy, err := buildPolicy("restricted", nil, sandbox.ModeReadOnly, true)
	requireRefusal(t, policy, err, "sandbox")
	allowed := AllowedModes(sandbox.ModeReadOnly)
	if !slices.Equal(allowed, []string{"read-only"}) {
		t.Fatalf("recovery modes = %v", allowed)
	}
	policy, err = buildPolicy(allowed[0], nil, sandbox.ModeReadOnly, true)
	if err != nil || !blocksPersistentWrites(policy) {
		t.Fatalf("recovery must preserve the write floor: policy=%+v err=%v", policy, err)
	}
}

// TestBuildDelegateSandboxPolicy_OffWithNetRefused: sandbox="off" applies no
// network confinement (Resolve hard-codes net on for ModeOff and EnableSandbox
// treats an off policy as a no-op), so pairing it with an explicit sandbox_net is a
// contradiction that would run the delegate with full network while the caller
// believes egress is off. It must be refused loudly, not silently accepted.
func TestBuildDelegateSandboxPolicy_OffWithNetRefused(t *testing.T) {
	t.Parallel()
	for _, net := range []*bool{new(false), new(true)} {
		policy, err := buildPolicy("off", net, sandbox.ModeOff, true)
		requireRefusal(t, policy, err, "sandbox", "sandbox_net")
	}
	// off with NO explicit net is still fine (an off delegate under an off parent).
	if _, err := buildPolicy("off", nil, sandbox.ModeOff, true); err != nil {
		t.Errorf("sandbox=off with no net must be allowed, got %v", err)
	}
	// Resolve routes an explicit off+net through the same
	// refusal (the mode is present, so it does not hit the mode-absent guard).
	policy, err := Resolve("off", new(false), sandbox.ModeOff, true)
	requireRefusal(t, policy, err, "sandbox", "sandbox_net")
}

// TestBuildDelegateSandboxPolicy_NetworkFloor: a delegate may turn the network OFF
// (tighter) but never ON. An omitted net inherits the parent's effective net; an
// explicit net-on under a net-off parent is refused.
func TestBuildDelegateSandboxPolicy_NetworkFloor(t *testing.T) {
	t.Parallel()

	// Net omitted under a net-off parent inherits off (stays tight).
	pol, err := buildPolicy("restricted", nil, sandbox.ModeRestricted, false)
	if err != nil {
		t.Fatalf("restricted delegate under a net-off restricted parent must be allowed: %v", err)
	}
	if pol.Network == nil || *pol.Network {
		t.Errorf("omitted net under a net-off parent must inherit off, got %+v", pol.Network)
	}

	// Explicit net-on under a net-off parent is refused.
	pol, err = buildPolicy("restricted", new(true), sandbox.ModeRestricted, false)
	requireRefusal(t, pol, err, "sandbox_net")

	// Explicit net-off under a net-on parent is allowed (tightening).
	pol, err = buildPolicy("restricted", new(false), sandbox.ModeRestricted, true)
	if err != nil {
		t.Fatalf("explicit net-off under a net-on parent must be allowed: %v", err)
	}
	if pol.Network == nil || *pol.Network {
		t.Errorf("explicit net-off must yield Network=false, got %+v", pol.Network)
	}

	// Net omitted under a net-on parent inherits on.
	pol, err = buildPolicy("restricted", nil, sandbox.ModeOff, true)
	if err != nil {
		t.Fatalf("restricted delegate under an off (net-on) parent must be allowed: %v", err)
	}
	if pol.Network == nil || !*pol.Network {
		t.Errorf("omitted net under a net-on parent must inherit on, got %+v", pol.Network)
	}
}

// TestResolveDelegateSandboxRequest_NetOnlyInheritsMode: an explicit sandbox_net
// WITHOUT a mode is not silently dropped. Under a sandboxed parent it inherits the
// parent's mode and applies the (tighter) network; under an unsandboxed parent it
// is an error, since network confinement is meaningless without a sandbox. Neither
// arg set is the inherit path (nil, nil).
func TestResolveDelegateSandboxRequest_NetOnlyInheritsMode(t *testing.T) {
	t.Parallel()

	// Neither set → inherit path.
	pol, err := Resolve("", nil, sandbox.ModeRestricted, true)
	if err != nil || pol != nil {
		t.Errorf("neither arg set must be the inherit path (nil, nil), got %+v, %v", pol, err)
	}

	// Net-only under a sandboxed parent inherits the mode + tightens the network.
	pol, err = Resolve("", new(false), sandbox.ModeRestricted, true)
	if err != nil {
		t.Fatalf("net-only tightening under a sandboxed parent must be allowed: %v", err)
	}
	if pol == nil || pol.Mode != sandbox.ModeRestricted {
		t.Errorf("net-only request must inherit the parent's restricted mode, got %+v", pol)
	}
	if pol.Network == nil || *pol.Network {
		t.Errorf("net-only request must apply the requested net-off, got %+v", pol.Network)
	}

	// Net-only under an UNSANDBOXED parent is an error, not a silent no-op.
	pol, err = Resolve("", new(false), sandbox.ModeOff, true)
	requireRefusal(t, pol, err, "sandbox", "sandbox_net")

	// Net-only cannot ESCALATE the network (net-on under a net-off sandboxed parent).
	pol, err = Resolve("", new(true), sandbox.ModeRestricted, false)
	requireRefusal(t, pol, err, "sandbox_net")

	// An explicit mode is honored as before, independent of net.
	pol, err = Resolve("read-only", nil, sandbox.ModeOff, true)
	if err != nil || pol == nil || pol.Mode != sandbox.ModeReadOnly {
		t.Errorf("explicit mode must resolve normally, got %+v, %v", pol, err)
	}
}

// TestBuildDelegateSandboxPolicy_UnknownMode: a mistyped mode fails loudly as an
// invalid_request rather than silently disabling the box.
func TestBuildDelegateSandboxPolicy_UnknownMode(t *testing.T) {
	t.Parallel()
	policy, err := buildPolicy("bogus", nil, sandbox.ModeOff, true)
	requireRefusal(t, policy, err, "sandbox")
}

func TestResolveDelegateSandboxRequest_Inherit(t *testing.T) {
	t.Parallel()
	pol, err := Resolve("", nil, sandbox.ModeOff, true)
	if err != nil || pol != nil {
		t.Fatalf("inherit: pol=%v err=%v, want nil, nil", pol, err)
	}
}

func TestResolveDelegateSandboxRequest_NetOnlyUnderOffParent(t *testing.T) {
	t.Parallel()
	policy, err := Resolve("", new(false), sandbox.ModeOff, true)
	requireRefusal(t, policy, err, "sandbox", "sandbox_net")
}

func TestResolveDelegateSandboxRequest_NetOnlyUnderSandboxedParent(t *testing.T) {
	t.Parallel()
	pol, err := Resolve("", new(false), sandbox.ModeReadOnly, true)
	if err != nil || pol == nil || pol.Mode != sandbox.ModeReadOnly || pol.Network == nil || *pol.Network {
		t.Fatalf("net-only request = %+v, %v", pol, err)
	}
}

func TestBuildDelegateSandboxPolicy_InvalidMode(t *testing.T) {
	t.Parallel()
	policy, err := buildPolicy("bogus", nil, sandbox.ModeOff, true)
	requireRefusal(t, policy, err, "sandbox")
}

func TestBuildDelegateSandboxPolicy_NotConfining(t *testing.T) {
	t.Parallel()
	policy, err := buildPolicy("off", nil, sandbox.ModeReadOnly, true)
	requireRefusal(t, policy, err, "sandbox")
}

func TestBuildDelegateSandboxPolicy_OffWithNet(t *testing.T) {
	t.Parallel()
	policy, err := buildPolicy("off", new(true), sandbox.ModeOff, true)
	requireRefusal(t, policy, err, "sandbox", "sandbox_net")
}

func TestBuildDelegateSandboxPolicy_OffWithoutNet(t *testing.T) {
	t.Parallel()
	pol, err := buildPolicy("off", nil, sandbox.ModeOff, true)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if pol != nil {
		t.Fatal("expected nil policy for off under off parent")
	}
}

func TestBuildDelegateSandboxPolicy_NetEscalation(t *testing.T) {
	t.Parallel()
	policy, err := buildPolicy("read-only", new(true), sandbox.ModeReadOnly, false)
	requireRefusal(t, policy, err, "sandbox_net")
}

func TestBuildDelegateSandboxPolicy_Success(t *testing.T) {
	t.Parallel()
	netFalse := false
	pol, err := buildPolicy("read-only", &netFalse, sandbox.ModeReadOnly, true)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if pol == nil {
		t.Fatal("expected non-nil policy")
	}
	if pol.Mode != sandbox.ModeReadOnly {
		t.Fatalf("mode = %v, want read_only", pol.Mode)
	}
}

func TestAllowedDelegateModes(t *testing.T) {
	t.Parallel()
	got := AllowedModes(sandbox.ModeOff)
	if !slices.Equal(got, []string{"off", "read-only", "workspace-write", "restricted"}) {
		t.Fatalf("modes under off = %v", got)
	}

	// Under a more confining mode, fewer modes should be allowed.
	got = AllowedModes(sandbox.ModeReadOnly)
	if !slices.Equal(got, []string{"read-only"}) {
		t.Fatalf("modes under read-only = %v", got)
	}
}

// A hub-creation call never launches the ordinary delegate the sandbox guard
// protects, so on the composed Manager delegate — the only schema that
// declares hub — the guard must leave those calls to the hub-branch refusal,
// which names every rejected argument, placeholders included. A plain
// delegate schema declares no hub and has no hub-branch refusal: a hub
// object a caller sends there is repair's unknown to drop, and the
// confinement request traveling beside it is exactly what the guard must
// refuse. A null hub still marks an ordinary call and keeps the guard.
func TestSandboxControlsGuardSkipsHubCalls(t *testing.T) {
	t.Parallel()
	plain := map[string]any{"properties": map[string]any{"prompt": map[string]any{"type": "string"}}}
	composed := map[string]any{"properties": map[string]any{
		"prompt": map[string]any{"type": "string"},
		"hub":    map[string]any{"type": "object"},
	}}
	hubCall := map[string]any{
		"prompt":  "worker task",
		"hub":     map[string]any{"cwd": "/tmp", "model": "m", "watch": map[string]any{"completion": true}},
		"sandbox": "read-only",
	}
	if err := RejectUnavailableControls("delegate", composed, hubCall); err != nil {
		t.Fatalf("hub call was refused by the sandbox controls guard: %v", err)
	}
	if err := RejectUnavailableControls("delegate", plain, hubCall); err == nil {
		t.Fatal("hub object on a schema that does not declare hub lost the sandbox controls guard")
	}
	nullHub := map[string]any{"prompt": "worker task", "hub": nil, "sandbox": "read-only"}
	if err := RejectUnavailableControls("delegate", composed, nullHub); err == nil {
		t.Fatal("ordinary call with a null hub lost the sandbox controls guard")
	}
}
