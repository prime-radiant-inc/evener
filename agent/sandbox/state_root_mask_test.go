package sandbox

import (
	"path/filepath"
	"testing"
)

// The hub passes its resolved state root to each spawned session. Every
// sandboxed mode must mask it even when it lives outside the XDG state home,
// because the hub capability token lives there.
func TestHubStateRootIsMaskedWhereverItLives(t *testing.T) {
	root := mainRepo(t)
	host := bwrapHost()
	host.EvenerHubStateRoot = "/var/lib/evener/state/evener"
	for _, mode := range []Mode{ModeReadOnly, ModeWorkspaceWrite, ModeRestricted} {
		rp := mustResolve(t, SandboxPolicy{Mode: mode, Network: new(true)}, host, root)
		if rp.FileToolCanRead(filepath.Join(host.EvenerHubStateRoot, "auth-token")) {
			t.Errorf("%v: the hub state root must be masked: %v", mode, rp.MaskedPaths)
		}
	}
}

func TestProbeFindsHubStateRoot(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		env  map[string]string
		want string
	}{
		{"unset", nil, ""},
		{"set", map[string]string{"EVENER_HUB_STATE_ROOT": "/var/lib/evener/state/evener"}, "/var/lib/evener/state/evener"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := probeHost(stubProbeSystem{env: tc.env}).EvenerHubStateRoot; got != tc.want {
				t.Errorf("EvenerHubStateRoot = %q, want %q", got, tc.want)
			}
		})
	}
}
