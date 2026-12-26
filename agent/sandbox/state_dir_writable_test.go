package sandbox

import (
	"os"
	"path/filepath"
	"testing"
)

// A sandboxed session refuses to start when a writable root contains evener's
// state: the session's state dir, the state root, or the hub state root.
func TestResolveRefusesAWritableRootContainingEvenerState(t *testing.T) {
	workspace := clean(t.TempDir())
	elsewhere := clean(t.TempDir())
	net := true
	probed := func(env func(string) map[string]string) func(*HostFacts, string) {
		return func(h *HostFacts, p string) {
			h.EvenerStateRoots = probeHost(stubProbeSystem{env: env(p)}).EvenerStateRoots
		}
	}
	for name, set := range map[string]func(*HostFacts, string){
		"session state dir": func(h *HostFacts, p string) { h.SessionStateDir = p },
		"state root":        probed(func(p string) map[string]string { return map[string]string{"XDG_STATE_HOME": filepath.Dir(p)} }),
		"hub state root":    probed(func(p string) map[string]string { return map[string]string{"EVENER_HUB_STATE_ROOT": p} }),
	} {
		t.Run(name, func(t *testing.T) {
			host := bwrapFacts(clean(t.TempDir()))
			set(&host, filepath.Join(workspace, "state", "evener"))
			_, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite, Network: &net}, host, workspace)
			requirePolicyRefusal(t, err)

			extra := SandboxPolicy{Mode: ModeRestricted, Network: &net, ExtraWritableRoots: []string{workspace}}
			_, err = Resolve(extra, host, elsewhere)
			requirePolicyRefusal(t, err)

			if _, err := Resolve(SandboxPolicy{Mode: ModeReadOnly, Network: &net}, host, workspace); err != nil {
				t.Errorf("a read-only session over evener's state was refused: %v", err)
			}
			set(&host, filepath.Join(elsewhere, "state"))
			if _, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite, Network: &net}, host, workspace); err != nil {
				t.Errorf("a workspace that does not contain evener's state was refused: %v", err)
			}
		})
	}
}

// A relative state dir is judged where it actually is: inside the workspace
// when the process runs there.
func TestResolveRefusesARelativeStateDirInsideTheWorkspace(t *testing.T) {
	workspace := clean(t.TempDir())
	t.Chdir(workspace)
	net := true
	host := bwrapFacts(clean(t.TempDir()))
	host.SessionStateDir = "state"
	_, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite, Network: &net}, host, workspace)
	requirePolicyRefusal(t, err)
}

// A state dir reached through a link is judged by where it lands, whether or not
// it exists yet, and by the place of each link on the way.
func TestResolveRefusesAStateDirReachedThroughALinkIntoTheWorkspace(t *testing.T) {
	net := true
	for name, stateDir := range map[string]func(t *testing.T, workspace, outside string) string{
		"missing below a link to the workspace": func(t *testing.T, workspace, outside string) string {
			symlink(t, workspace, filepath.Join(outside, "link"))
			return filepath.Join(outside, "link", "state", "evener")
		},
		"a dangling link into the workspace": func(t *testing.T, workspace, outside string) string {
			symlink(t, filepath.Join(workspace, "state"), filepath.Join(outside, "link"))
			return filepath.Join(outside, "link")
		},
		"through a link kept in the workspace": func(t *testing.T, workspace, outside string) string {
			if err := os.Mkdir(filepath.Join(outside, "state"), 0o700); err != nil {
				t.Fatal(err)
			}
			symlink(t, outside, filepath.Join(workspace, "link"))
			return filepath.Join(workspace, "link", "state")
		},
	} {
		t.Run(name, func(t *testing.T) {
			workspace, outside := clean(t.TempDir()), clean(t.TempDir())
			host := bwrapFacts(clean(t.TempDir()))
			host.SessionStateDir = stateDir(t, workspace, outside)
			_, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite, Network: &net}, host, workspace)
			requirePolicyRefusal(t, err)
		})
	}
}

// A writable root that does not exist yet is judged where creating it would put
// it, whatever its spelling.
func TestResolveRefusesAMissingWritableRootThatWouldHoldTheState(t *testing.T) {
	net := true
	for name, link := range map[string]func(t *testing.T, outside, link string) string{
		"below a link": func(t *testing.T, outside, link string) string {
			symlink(t, outside, link)
			return filepath.Join(link, "root")
		},
		"a dangling link": func(t *testing.T, outside, link string) string {
			symlink(t, filepath.Join(outside, "root"), link)
			return link
		},
	} {
		t.Run(name, func(t *testing.T) {
			outside := clean(t.TempDir())
			host := bwrapFacts(clean(t.TempDir()))
			host.SessionStateDir = filepath.Join(outside, "root", "state")
			root := link(t, outside, filepath.Join(clean(t.TempDir()), "link"))
			_, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite, Network: &net, ExtraWritableRoots: []string{root}}, host, clean(t.TempDir()))
			requirePolicyRefusal(t, err)
		})
	}
}

func symlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
}

// A temp base that does not exist yet is listed where creating it would put it,
// so Evener's per-user directory there is protected inside a writable root.
func TestSessionScratchTreeBasesPlaceAMissingBaseWhereItLands(t *testing.T) {
	workspace, outside := clean(t.TempDir()), clean(t.TempDir())
	symlink(t, workspace, filepath.Join(outside, "link"))
	bases := SessionScratchTreeBases(filepath.Join(outside, "link", "tmp"))
	if want := filepath.Join(workspace, "tmp"); bases[0] != want {
		t.Errorf("base = %s, want %s", bases[0], want)
	}
}
