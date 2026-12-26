package sandbox

import (
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/gittest"
)

// The credential-bearing paths under Evener's state root (the hub auth token,
// its signed-in browsers, provider OAuth records and run/ tokens) must be masked wherever
// XDG_STATE_HOME puts the root, in every sandboxed mode, through both the file
// tool and the spawned-process mask.
func TestEvenerStateRootIsMaskedWhereverItLives(t *testing.T) {
	home := clean(t.TempDir())
	for _, tc := range []struct {
		name      string
		stateRoot func(home string) string
	}{
		{"default", func(home string) string { return filepath.Join(home, ".local", "state", "evener") }},
		{"relocated", func(home string) string { return filepath.Join(home, "xdg-state", "evener") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stateRoot := tc.stateRoot(home)
			for _, dir := range []string{"auth", "run"} {
				if err := os.MkdirAll(filepath.Join(stateRoot, dir), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			token := filepath.Join(stateRoot, "auth-token")
			if err := os.WriteFile(token, []byte("synthetic"), 0o600); err != nil {
				t.Fatal(err)
			}
			browsers := filepath.Join(stateRoot, "browser-sessions.json")
			if err := os.WriteFile(browsers, []byte("{}"), 0o600); err != nil {
				t.Fatal(err)
			}
			host := bwrapHost()
			host.Home = home
			host.EvenerSecretPaths = userdirs.StateCredentialPaths(stateRoot)
			repo := mainRepo(t)
			for _, mode := range []Mode{ModeReadOnly, ModeWorkspaceWrite, ModeRestricted} {
				t.Run(mode.String(), func(t *testing.T) {
					rp := mustResolve(t, SandboxPolicy{Mode: mode, Network: new(true)}, host, repo)
					for _, path := range []string{
						token,
						browsers,
						filepath.Join(stateRoot, "hub.sock"),
						filepath.Join(stateRoot, "auth", "openai.json"),
						filepath.Join(stateRoot, "run", "token"),
					} {
						if rp.FileToolCanRead(path) {
							t.Errorf("file tool must not read %s: %v", path, rp.MaskedPaths)
						}
						if !rp.Masks(path) {
							t.Errorf("spawned-process mask must cover %s: %v", path, rp.MaskedPaths)
						}
						if !rp.MasksWrite(path) {
							t.Errorf("credential path must be write-masked %s: %v", path, rp.MaskedPaths)
						}
					}
					args := buildBwrapArgv(rp, SessionDirs{Scratch: t.TempDir()}, repo)
					for _, file := range []string{token, browsers} {
						if !hasSeq(args, "--ro-bind", "/dev/null", file) {
							t.Errorf("bwrap must mask the file %s: %v", file, args)
						}
					}
					for _, dir := range []string{"auth", "run"} {
						if !hasSeq(args, "--tmpfs", filepath.Join(stateRoot, dir)) {
							t.Errorf("bwrap must mask the %s directory: %v", dir, args)
						}
					}
				})
			}
		})
	}
}

// A managed delegate checkout lives under the state root, so masking the
// credential paths must not mask the root itself: the checkout stays readable
// and writable through both a normal working directory and an extra writable
// root, while the credentials beside it stay masked.
func TestStateRootCredentialMaskLeavesManagedWorktreesUsable(t *testing.T) {
	home := clean(t.TempDir())
	stateRoot := filepath.Join(home, ".local", "state", "evener")
	for _, dir := range []string{"auth", "run"} {
		if err := os.MkdirAll(filepath.Join(stateRoot, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(stateRoot, "auth-token"), []byte("synthetic"), 0o600); err != nil {
		t.Fatal(err)
	}
	host := bwrapHost()
	host.Home = home
	host.EvenerSecretPaths = userdirs.StateCredentialPaths(stateRoot)

	check := func(t *testing.T, rp ResolvedPolicy, root, cwd string) {
		t.Helper()
		file := filepath.Join(root, "main.go")
		if !rp.FileToolCanRead(file) {
			t.Errorf("managed worktree must be readable: %v", rp.MaskedPaths)
		}
		if !isUnderAnyRoot(file, rp.FileTool.WriteRoots) || rp.MasksWrite(file) {
			t.Errorf("managed worktree must be writable by file tools: writeRoots=%v masked=%v", rp.FileTool.WriteRoots, rp.MasksWrite(file))
		}
		if !isUnderAnyRoot(file, rp.Spawned.WriteRoots) || rp.MasksWrite(file) {
			t.Errorf("managed worktree must be writable by spawned processes: writeRoots=%v", rp.Spawned.WriteRoots)
		}
		args := buildBwrapArgv(rp, SessionDirs{Scratch: t.TempDir()}, cwd)
		if !hasSeq(args, "--bind", root, root) {
			t.Errorf("bwrap must bind the managed worktree writable: %v", args)
		}
		if hasSeq(args, "--tmpfs", stateRoot) {
			t.Errorf("bwrap must not mask the whole state root: %v", args)
		}
		if !hasSeq(args, "--ro-bind", "/dev/null", filepath.Join(stateRoot, "auth-token")) {
			t.Errorf("bwrap must mask the auth token file: %v", args)
		}
		for _, dir := range []string{"auth", "run"} {
			if !hasSeq(args, "--tmpfs", filepath.Join(stateRoot, dir)) {
				t.Errorf("bwrap must mask the %s directory: %v", dir, args)
			}
		}
	}

	t.Run("working-dir", func(t *testing.T) {
		wt := filepath.Join(stateRoot, "projects", "proj", "worktrees", "wt")
		if err := os.MkdirAll(wt, 0o700); err != nil {
			t.Fatal(err)
		}
		requireGit(t)
		gittest.Run(t, wt, "init", "-q")
		rp := mustResolve(t, SandboxPolicy{Mode: ModeWorkspaceWrite, Network: new(true)}, host, wt)
		check(t, rp, wt, wt)
	})

	t.Run("extra-writable-root", func(t *testing.T) {
		extra := filepath.Join(stateRoot, "projects", "proj", "worktrees", "extra")
		if err := os.MkdirAll(extra, 0o700); err != nil {
			t.Fatal(err)
		}
		cwd := mainRepo(t)
		rp := mustResolve(t, SandboxPolicy{Mode: ModeWorkspaceWrite, Network: new(true), ExtraWritableRoots: []string{extra}}, host, cwd)
		check(t, rp, extra, cwd)
	})
}

// The state root is not part of the config denylist entry, so removing
// ~/.config/evener must not unmask it.
func TestStateRootMaskIsIndependentOfTheConfigDenylist(t *testing.T) {
	root := mainRepo(t)
	host := bwrapHost()
	stateRoot := filepath.Join(canonicalTempDir(t), "xdg-state", "evener")
	host.EvenerSecretPaths = userdirs.StateCredentialPaths(stateRoot)
	rp := mustResolve(t, SandboxPolicy{Mode: ModeReadOnly, Network: new(true), DenylistRemove: []string{".config/evener"}}, host, root)
	if rp.FileToolCanRead(filepath.Join(stateRoot, "auth-token")) {
		t.Errorf("removing ~/.config/evener from the denylist must not unmask the state root: %v", rp.MaskedPaths)
	}
}

// The probe finds Evener's state root the way Evener does: under
// $XDG_STATE_HOME, else ~/.local/state, a relative XDG_STATE_HOME ignored.
func TestProbeFindsEvenerStateRoot(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		env  map[string]string
		want string
	}{
		{"default", nil, "/Users/tester/.local/state/evener"},
		{"XDG_STATE_HOME", map[string]string{"XDG_STATE_HOME": "/xdg-state"}, "/xdg-state/evener"},
		{"relative XDG_STATE_HOME is ignored", map[string]string{"XDG_STATE_HOME": "rel"}, "/Users/tester/.local/state/evener"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assertProbedSecret(t, tc.env, filepath.Join(tc.want, "auth-token"))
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
	host.EvenerSecretPaths = userdirs.StateCredentialPaths(filepath.Join(link, "evener"))
	rp := mustResolve(t, SandboxPolicy{Mode: ModeReadOnly, Network: new(true)}, host, root)
	if rp.FileToolCanRead(filepath.Join(realState, "evener", "auth-token")) {
		t.Errorf("the relocated state root must be masked at its real location: %v", rp.MaskedPaths)
	}
}
