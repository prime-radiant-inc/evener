package sandbox

import (
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/envvars/userdirs"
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
