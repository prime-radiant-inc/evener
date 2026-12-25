package sandbox

import (
	"errors"
	"testing"
)

// TestResolveNamedOffNeedsNoHost: every spelling of off resolves to no policy
// without consulting host facts.
func TestResolveNamedOffNeedsNoHost(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"off", " off ", "OFF", ""} {
		rp, err := ResolveNamed(name, nil, HostFacts{}, t.TempDir(), nil)
		if err != nil || rp != nil {
			t.Errorf("ResolveNamed(%q) = (%v, %v), want (nil, nil)", name, rp, err)
		}
	}
}

func TestResolveNamedRejectsAnUnknownMode(t *testing.T) {
	t.Parallel()
	if rp, err := ResolveNamed("not-a-mode", nil, bwrapHost(), t.TempDir(), nil); err == nil {
		t.Fatalf("ResolveNamed accepted an unknown mode: %+v", rp)
	}
}

// TestResolveNamedResolvesAPersistedMode: a stored mode name resolves through the
// same resolver as a typed policy, picking the host's backend and carrying the
// network choice.
func TestResolveNamedResolvesAPersistedMode(t *testing.T) {
	t.Parallel()
	dir := clean(t.TempDir())
	for _, tc := range []struct {
		name    string
		mode    Mode
		host    HostFacts
		backend Backend
	}{
		{"restricted", ModeRestricted, darwinSeatbeltHost(), BackendSeatbelt},
		{"read-only", ModeReadOnly, bwrapHost(), BackendBwrap},
		{"workspace-write", ModeWorkspaceWrite, bwrapHost(), BackendBwrap},
	} {
		rp, err := ResolveNamed(tc.name, new(false), tc.host, dir, nil)
		if err != nil || rp == nil {
			t.Fatalf("ResolveNamed(%q) = (%v, %v)", tc.name, rp, err)
		}
		if rp.Mode != tc.mode || rp.Backend != tc.backend || rp.Network {
			t.Errorf("ResolveNamed(%q) = mode %v backend %v network %v, want %v %v false", tc.name, rp.Mode, rp.Backend, rp.Network, tc.mode, tc.backend)
		}
	}
}

// TestResolveRefusesARelativeHome: a home that is not absolute cannot anchor the
// credential denylist, so every sandboxed mode refuses it.
func TestResolveRefusesARelativeHome(t *testing.T) {
	t.Parallel()
	dir := clean(t.TempDir())
	host := HostFacts{OS: "linux", Home: "relative/home", BwrapPath: "/usr/bin/bwrap", BwrapCapable: true}
	for _, mode := range []Mode{ModeReadOnly, ModeWorkspaceWrite, ModeRestricted} {
		mustRefuse(t, SandboxPolicy{Mode: mode, Network: new(true)}, host, dir, "")
	}
	if _, err := ResolveNamed("read-only", nil, host, dir, nil); err == nil {
		t.Error("ResolveNamed resolved a sandboxed mode against a relative home")
	}
}

// TestResolveRefusesAnUnresolvableWorkingDirectory: when the session's cwd cannot
// be made absolute the resolver refuses rather than keep a relative root. Only
// an unreadable process working directory fails filepath.Abs, which a test
// cannot arrange portably, so this swaps resolveAbs.
func TestResolveRefusesAnUnresolvableWorkingDirectory(t *testing.T) {
	prev := resolveAbs
	resolveAbs = func(string) (string, error) { return "", errors.New("no working directory") }
	t.Cleanup(func() { resolveAbs = prev })
	mustRefuse(t, SandboxPolicy{Mode: ModeReadOnly}, bwrapHost(), "relative", "")
}
