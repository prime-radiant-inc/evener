package sandbox

import (
	"os"
	"path/filepath"
	"testing"
)

// Evener's state root holds the hub auth token, provider OAuth records and
// run/ tokens. It must be masked wherever XDG_STATE_HOME puts it, in every
// sandboxed mode, since read-only and workspace-write read anywhere else.
func TestEvenerStateRootIsMaskedWhereverItLives(t *testing.T) {
	root := mainRepo(t)
	host := bwrapHost()
	host.EvenerStateRoot = "/xdg-state/evener"
	for _, mode := range []Mode{ModeReadOnly, ModeWorkspaceWrite, ModeRestricted} {
		rp := mustResolve(t, SandboxPolicy{Mode: mode, Network: new(true)}, host, root)
		for _, path := range []string{
			"/xdg-state/evener/auth-token",
			"/xdg-state/evener/auth/openai.json",
			"/xdg-state/evener/run/token",
		} {
			if rp.FileToolCanRead(path) {
				t.Errorf("%v: the relocated state root must be masked: %v", mode, rp.MaskedPaths)
			}
		}
	}
}

// The state root is not part of the config denylist entry, so removing
// ~/.config/evener must not unmask it.
func TestStateRootMaskIsIndependentOfTheConfigDenylist(t *testing.T) {
	root := mainRepo(t)
	host := bwrapHost()
	host.EvenerStateRoot = "/xdg-state/evener"
	rp := mustResolve(t, SandboxPolicy{Mode: ModeReadOnly, Network: new(true), DenylistRemove: []string{".config/evener"}}, host, root)
	if rp.FileToolCanRead("/xdg-state/evener/auth-token") {
		t.Errorf("removing ~/.config/evener from the denylist must not unmask the state root: %v", rp.MaskedPaths)
	}
}

// The probe finds Evener's state root the way Evener does: under
// $XDG_STATE_HOME, else ~/.local/state, a relative XDG_STATE_HOME resolved
// against the working directory.
func TestProbeFindsEvenerStateRoot(t *testing.T) {
	t.Parallel()
	rel, err := filepath.Abs(filepath.Join("rel", "evener"))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		env  map[string]string
		want string
	}{
		{"default", nil, "/Users/tester/.local/state/evener"},
		{"XDG_STATE_HOME", map[string]string{"XDG_STATE_HOME": "/xdg-state"}, "/xdg-state/evener"},
		{"relative XDG_STATE_HOME", map[string]string{"XDG_STATE_HOME": "rel"}, rel},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := probeHost(stubProbeSystem{env: tc.env}).EvenerStateRoot; got != tc.want {
				t.Errorf("EvenerStateRoot = %q, want %q", got, tc.want)
			}
		})
	}
}

// A state root reached through a symlink is masked at its real location too,
// so the file tools cannot read the same secrets by the target's spelling.
func TestStateMaskCoversASymlinkedRootsRealLocation(t *testing.T) {
	root := mainRepo(t)
	realState := filepath.Join(clean(t.TempDir()), "real-state")
	if err := os.MkdirAll(filepath.Join(realState, "evener"), 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(clean(t.TempDir()), "state-link")
	if err := os.Symlink(realState, link); err != nil {
		t.Fatal(err)
	}
	host := bwrapHost()
	host.EvenerStateRoot = filepath.Join(link, "evener")
	rp := mustResolve(t, SandboxPolicy{Mode: ModeReadOnly, Network: new(true)}, host, root)
	if rp.FileToolCanRead(filepath.Join(realState, "evener", "auth-token")) {
		t.Errorf("the relocated state root must be masked at its real location: %v", rp.MaskedPaths)
	}
}
