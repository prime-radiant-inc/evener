package sandbox

import (
	"maps"
	"os"
	"path/filepath"
	"testing"
)

func writeSecretFile(t *testing.T, path string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("synthetic"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// probedBwrapHost is a bwrap host whose Evener paths are the ones a session
// started with env resolves.
func probedBwrapHost(t *testing.T, env map[string]string) HostFacts {
	t.Helper()
	merged := map[string]string{"XDG_STATE_HOME": filepath.Join(canonicalTempDir(t), "state")}
	maps.Copy(merged, env)
	probed := probeHost(stubProbeSystem{env: merged})
	host := bwrapHost()
	probed.OS, probed.Home = host.OS, host.Home
	probed.BwrapPath, probed.BwrapCapable, probed.OverlaySupported = host.BwrapPath, host.BwrapCapable, host.OverlaySupported
	return probed
}

// assertSecret checks that every sandboxed mode masks paths.
func assertSecret(t *testing.T, host HostFacts, cwd string, paths ...string) {
	t.Helper()
	for _, mode := range []Mode{ModeReadOnly, ModeWorkspaceWrite, ModeRestricted} {
		assertSecretIn(t, mode, host, cwd, paths...)
	}
}

func assertSecretIn(t *testing.T, mode Mode, host HostFacts, cwd string, paths ...string) {
	t.Helper()
	rp := mustResolve(t, SandboxPolicy{Mode: mode, Network: new(true)}, host, cwd)
	for _, path := range paths {
		if rp.FileToolCanRead(path) || !rp.Masks(path) || !rp.MasksWrite(path) {
			t.Errorf("%v: %q must be masked: read=%v masks=%v writeMasked=%v", mode, path,
				rp.FileToolCanRead(path), rp.Masks(path), rp.MasksWrite(path))
		}
	}
}

// assertProbedSecret checks path against a session whose environment is env,
// resolved without a backend that would create directories on this host. The
// environment decides which paths the probe publishes, and no mode takes part in
// that, so one mode shows the path is found; assertSecret covers the modes.
func assertProbedSecret(t *testing.T, env map[string]string, path string) {
	t.Helper()
	host := probeHost(stubProbeSystem{env: env})
	host.SandboxExecPath = "/usr/bin/sandbox-exec"
	assertSecretIn(t, ModeWorkspaceWrite, host, mainRepo(t), path)
}

func assertReadable(t *testing.T, host HostFacts, cwd string, paths ...string) {
	t.Helper()
	rp := mustResolve(t, SandboxPolicy{Mode: ModeWorkspaceWrite, Network: new(true)}, host, cwd)
	for _, path := range paths {
		if !rp.FileToolCanRead(path) {
			t.Errorf("%q must stay readable: masked=%v", path, rp.MaskedPaths)
		}
	}
}

func TestRelocatedProviderFilesAreMasked(t *testing.T) {
	t.Parallel()
	dir := canonicalTempDir(t)
	providers := writeSecretFile(t, filepath.Join(dir, "etc", "providers.toml"))
	sibling := writeSecretFile(t, filepath.Join(dir, "etc", "credentials.toml"))
	other := writeSecretFile(t, filepath.Join(dir, "vault", "keys.toml"))
	neighbour := writeSecretFile(t, filepath.Join(dir, "etc", "notes.txt"))
	cwd := mainRepo(t)

	t.Run("credentials beside the providers file", func(t *testing.T) {
		host := probedBwrapHost(t, map[string]string{"EVENER_PROVIDERS_CONFIG": providers})
		assertSecret(t, host, cwd, providers, sibling)
		assertReadable(t, host, cwd, neighbour, other)
		args := buildBwrapArgv(mustResolve(t, SandboxPolicy{Mode: ModeWorkspaceWrite, Network: new(true)}, host, cwd), SessionDirs{}, cwd)
		for _, path := range []string{providers, sibling} {
			if !hasSeq(args, "--ro-bind", "/dev/null", path) {
				t.Errorf("bwrap must mask %q: %v", path, args)
			}
		}
	})
	t.Run("credentials named on their own", func(t *testing.T) {
		host := probedBwrapHost(t, map[string]string{"EVENER_CREDENTIALS_CONFIG": other})
		assertSecret(t, host, cwd, other)
		assertReadable(t, host, cwd, neighbour)
	})
	t.Run("symlinked credentials", func(t *testing.T) {
		link := filepath.Join(dir, "link.toml")
		if err := os.Symlink(other, link); err != nil {
			t.Fatal(err)
		}
		assertSecret(t, probedBwrapHost(t, map[string]string{"EVENER_CREDENTIALS_CONFIG": link}), cwd, link, other)
	})
	t.Run("a device is not a secret file", func(t *testing.T) {
		host := probedBwrapHost(t, map[string]string{"EVENER_PROVIDERS_CONFIG": os.DevNull})
		assertReadable(t, host, cwd, os.DevNull)
	})
}

// A hub whose providers.toml stopped loading hands each child a private copy
// of the last good one, beside the original.
func TestRetainedProvidersCopyAndItsOriginalAreMasked(t *testing.T) {
	t.Parallel()
	dir := canonicalTempDir(t)
	original := writeSecretFile(t, filepath.Join(dir, "house.toml"))
	own := writeSecretFile(t, filepath.Join(dir, "retained-providers-1", "house.toml"))
	siblings := writeSecretFile(t, filepath.Join(dir, "retained-providers-2", "house.toml"))
	host := probedBwrapHost(t, map[string]string{"EVENER_PROVIDERS_CONFIG": own})
	assertSecret(t, host, mainRepo(t), original, own, siblings)

	// The hub removes a copy when its child exits; resolving again (a later
	// delegate) must not bring the directory back.
	if err := os.RemoveAll(filepath.Dir(siblings)); err != nil {
		t.Fatal(err)
	}
	mustResolve(t, SandboxPolicy{Mode: ModeReadOnly, Network: new(true)}, host, mainRepo(t))
	if _, err := os.Lstat(filepath.Dir(siblings)); !os.IsNotExist(err) {
		t.Errorf("resolving recreated a removed copy: %v", err)
	}
}

func TestRelocatedRunDirIsMasked(t *testing.T) {
	t.Parallel()
	base := canonicalTempDir(t)
	runDir := filepath.Join(base, "rendezvous")
	entry := writeSecretFile(t, filepath.Join(runDir, "42.json"))
	assertSecret(t, probedBwrapHost(t, map[string]string{"EVENER_RUN_DIR": runDir}), mainRepo(t), entry)
}

// How close to the root a run directory of its own sits does not matter.
func TestTopLevelRunDirIsMasked(t *testing.T) {
	t.Parallel()
	assertProbedSecret(t, map[string]string{"EVENER_RUN_DIR": "/evener-run"}, "/evener-run/42.json")
}

// A run directory that also holds the user's work or Evener's other state
// cannot be masked whole without hiding what the session may read.
func TestSharedRunDirDoesNotHideOtherContent(t *testing.T) {
	t.Parallel()
	t.Run("holding the worktree", func(t *testing.T) {
		cwd := mainRepo(t)
		assertReadable(t, probedBwrapHost(t, map[string]string{"EVENER_RUN_DIR": filepath.Dir(cwd)}), cwd, filepath.Join(cwd, "main.go"))
	})
	t.Run("holding the state root", func(t *testing.T) {
		stateRoot := filepath.Join(canonicalTempDir(t), "hub")
		lane := writeSecretFile(t, filepath.Join(stateRoot, "projects", "p", "worktrees", "wt", "main.go"))
		token := writeSecretFile(t, filepath.Join(stateRoot, "auth-token"))
		host := probedBwrapHost(t, map[string]string{"EVENER_HUB_STATE_ROOT": stateRoot, "EVENER_RUN_DIR": stateRoot})
		assertReadable(t, host, mainRepo(t), lane)
		assertSecret(t, host, mainRepo(t), token)
	})
}

func TestStateRootSecretsAreMaskedAndTheRestStaysReadable(t *testing.T) {
	t.Parallel()
	stateRoot := filepath.Join(canonicalTempDir(t), "hub")
	key := writeSecretFile(t, filepath.Join(stateRoot, "endpoint-fingerprint.key"))
	index := writeSecretFile(t, filepath.Join(stateRoot, "index.db"))
	host := probedBwrapHost(t, map[string]string{"EVENER_HUB_STATE_ROOT": stateRoot})
	assertSecret(t, host, mainRepo(t), key)
	assertReadable(t, host, mainRepo(t), index, filepath.Join(stateRoot, "projects", "p", "sessions", "s.jsonl"))
	// bwrap only masks what exists, so a login during a running command must
	// find its directory already there.
	for _, dir := range []string{"auth", "run", "mcp-oauth"} {
		info, err := os.Lstat(filepath.Join(stateRoot, dir))
		if err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 {
			t.Errorf("%s must be created owner-only before a bwrap spawn: %v %v", dir, info, err)
		}
	}
}
