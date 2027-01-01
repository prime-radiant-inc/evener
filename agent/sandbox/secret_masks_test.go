package sandbox

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"primeradiant.com/evener/agent/mcpauth"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/gittest"
	"primeradiant.com/evener/internal/testperm"
)

type credentialRootFixture struct {
	host        HostFacts
	root        string
	sessionDirs func(t *testing.T) SessionDirs
}

func prepareOwnStateRoot(t *testing.T, stateRoot func(home string) string) credentialRootFixture {
	t.Helper()
	home := clean(t.TempDir())
	root := stateRoot(home)
	for _, dir := range []string{"auth", "run"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	token := filepath.Join(root, "auth-token")
	if err := os.WriteFile(token, []byte("synthetic"), 0o600); err != nil {
		t.Fatal(err)
	}
	browsers := filepath.Join(root, "browser-sessions.json")
	if err := os.WriteFile(browsers, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	host := bwrapHost()
	host.Home = home
	host.EvenerSecretPaths = userdirs.StateCredentialPaths(root)
	return credentialRootFixture{host: host, root: root, sessionDirs: func(t *testing.T) SessionDirs {
		return SessionDirs{Scratch: t.TempDir()}
	}}
}

func prepareHubStateRoot(t *testing.T) credentialRootFixture {
	t.Helper()
	root := canonicalTempDir(t)
	token := filepath.Join(root, "auth-token")
	if err := os.WriteFile(token, []byte("synthetic"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"auth", "run"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	host := bwrapHost()
	host.EvenerSecretPaths = userdirs.StateCredentialPaths(root)
	return credentialRootFixture{host: host, root: root, sessionDirs: func(t *testing.T) SessionDirs {
		return SessionDirs{}
	}}
}

func prepareMCPStateRoot(t *testing.T, stateRoot func(t *testing.T) string) credentialRootFixture {
	t.Helper()
	root := stateRoot(t)
	store := filepath.Join(root, "mcp-oauth")
	if err := os.MkdirAll(filepath.Join(store, "tokens"), 0o700); err != nil {
		t.Fatal(err)
	}
	record := filepath.Join(store, "tokens", "credential.json")
	if err := os.WriteFile(record, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	host := bwrapHost()
	host.EvenerSecretPaths = userdirs.StateCredentialPaths(root)
	return credentialRootFixture{host: host, root: root, sessionDirs: func(t *testing.T) SessionDirs {
		return SessionDirs{}
	}}
}

// Evener's credential paths under its state roots (the hub auth token, its
// signed-in browsers, provider OAuth records, run/ tokens and MCP OAuth stores)
// must be masked wherever the root lives, in every sandboxed mode, through both
// the file tool and the spawned-process mask. HostFacts.EvenerSecretPaths names
// the root's credential children; the rows cover the root origins that publish
// them.
func TestCredentialRootMasksEveryCredentialPath(t *testing.T) {
	t.Parallel()
	ownDefaultRoot := func(t *testing.T) credentialRootFixture {
		return prepareOwnStateRoot(t, func(home string) string {
			return filepath.Join(home, ".local", "state", "evener")
		})
	}
	ownRelocatedRoot := func(t *testing.T) credentialRootFixture {
		return prepareOwnStateRoot(t, func(home string) string {
			return filepath.Join(home, "xdg-state", "evener")
		})
	}
	mcpDefaultRoot := func(t *testing.T) credentialRootFixture {
		return prepareMCPStateRoot(t, func(t *testing.T) string {
			return filepath.Join(canonicalTempDir(t), "state", "evener")
		})
	}
	mcpRelocatedRoot := func(t *testing.T) credentialRootFixture {
		return prepareMCPStateRoot(t, canonicalTempDir)
	}
	for _, tc := range []struct {
		name       string
		prepare    func(t *testing.T) credentialRootFixture
		credential string
		wantBwrap  [][]string
	}{
		{"EvenerSecretPaths auth-token default state root", ownDefaultRoot, "auth-token", [][]string{{"--ro-bind", "/dev/null", "auth-token"}}},
		{"EvenerSecretPaths browser-sessions.json default state root", ownDefaultRoot, "browser-sessions.json", [][]string{{"--ro-bind", "/dev/null", "browser-sessions.json"}}},
		{"EvenerSecretPaths hub.sock default state root", ownDefaultRoot, "hub.sock", nil},
		{"EvenerSecretPaths auth/openai.json default state root", ownDefaultRoot, "auth/openai.json", [][]string{{"--tmpfs", "auth"}}},
		{"EvenerSecretPaths run/token default state root", ownDefaultRoot, "run/token", [][]string{{"--tmpfs", "run"}}},
		{"EvenerSecretPaths auth-token relocated state root", ownRelocatedRoot, "auth-token", [][]string{{"--ro-bind", "/dev/null", "auth-token"}}},
		{"EvenerSecretPaths browser-sessions.json relocated state root", ownRelocatedRoot, "browser-sessions.json", [][]string{{"--ro-bind", "/dev/null", "browser-sessions.json"}}},
		{"EvenerSecretPaths hub.sock relocated state root", ownRelocatedRoot, "hub.sock", nil},
		{"EvenerSecretPaths auth/openai.json relocated state root", ownRelocatedRoot, "auth/openai.json", [][]string{{"--tmpfs", "auth"}}},
		{"EvenerSecretPaths run/token relocated state root", ownRelocatedRoot, "run/token", [][]string{{"--tmpfs", "run"}}},
		{"EvenerSecretPaths auth-token hub state root", prepareHubStateRoot, "auth-token", [][]string{{"--ro-bind", "/dev/null", "auth-token"}, {"--tmpfs", "auth"}, {"--tmpfs", "run"}}},
		{"EvenerSecretPaths mcp-oauth/tokens/credential.json MCP default state root", mcpDefaultRoot, "mcp-oauth/tokens/credential.json", [][]string{{"--tmpfs", "mcp-oauth"}}},
		{"EvenerSecretPaths mcp-oauth/tokens/credential.json MCP relocated state root", mcpRelocatedRoot, "mcp-oauth/tokens/credential.json", [][]string{{"--tmpfs", "mcp-oauth"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fixture := tc.prepare(t)
			path := filepath.Join(fixture.root, tc.credential)
			cwd := mainRepo(t)
			for _, mode := range []Mode{ModeReadOnly, ModeWorkspaceWrite, ModeRestricted} {
				rp := mustResolve(t, SandboxPolicy{Mode: mode, Network: new(true)}, fixture.host, cwd)
				if rp.FileToolCanRead(path) {
					t.Errorf("%v: file tool must not read %s: %v", mode, path, rp.MaskedPaths)
				}
				if !rp.Masks(path) {
					t.Errorf("%v: spawned-process mask must cover %s: %v", mode, path, rp.MaskedPaths)
				}
				if !rp.MasksWrite(path) {
					t.Errorf("%v: credential path must be write-masked %s: %v", mode, path, rp.MaskedPaths)
				}
				args := buildBwrapArgv(rp, fixture.sessionDirs(t), cwd)
				for _, want := range tc.wantBwrap {
					seq := slices.Clone(want)
					seq[len(seq)-1] = filepath.Join(fixture.root, seq[len(seq)-1])
					if !hasSeq(args, seq...) {
						t.Errorf("%v: bwrap argv must mask %s with %v: %v", mode, path, seq, args)
					}
				}
			}
		})
	}
}

// The probe finds Evener's credential roots the way Evener does: under
// $XDG_CONFIG_HOME or $XDG_STATE_HOME, a relative value ignored, and from the
// hub's state root or MCP OAuth store root when passed. Each row names the
// host field it checks and the environment that names the root.
func TestCredentialRootProbeFindsSecretsByFieldAndEnvironment(t *testing.T) {
	t.Parallel()
	const (
		defaultConfigRoot = "/Users/tester/.config/evener"
	)
	for _, tc := range []struct {
		name           string
		env            map[string]string
		wantConfigRoot string
		wantSecret     string
	}{
		{"EvenerConfigRoot default", nil, "/Users/tester/.config/evener", "/Users/tester/.config/evener/hub.toml"},
		{"EvenerConfigRoot XDG_CONFIG_HOME", map[string]string{"XDG_CONFIG_HOME": "/xdg"}, "/xdg/evener", "/xdg/evener/hub.toml"},
		{"EvenerConfigRoot relative XDG_CONFIG_HOME is ignored", map[string]string{"XDG_CONFIG_HOME": "rel"}, defaultConfigRoot, "/Users/tester/.config/evener/hub.toml"},
		{"EvenerSecretPaths default state root auth-token", nil, defaultConfigRoot, "/Users/tester/.local/state/evener/auth-token"},
		{"EvenerSecretPaths XDG_STATE_HOME auth-token", map[string]string{"XDG_STATE_HOME": "/xdg-state"}, defaultConfigRoot, "/xdg-state/evener/auth-token"},
		{"EvenerSecretPaths relative XDG_STATE_HOME is ignored auth-token", map[string]string{"XDG_STATE_HOME": "rel"}, defaultConfigRoot, "/Users/tester/.local/state/evener/auth-token"},
		{"EvenerSecretPaths EVENER_HUB_STATE_ROOT auth-token", map[string]string{"EVENER_HUB_STATE_ROOT": "/var/lib/evener/state/evener"}, defaultConfigRoot, "/var/lib/evener/state/evener/auth-token"},
		{"EvenerSecretPaths EVENER_MCP_OAUTH_STORE_ROOT mcp-oauth", map[string]string{"EVENER_MCP_OAUTH_STORE_ROOT": "/var/lib/evener/state/evener/mcp-oauth"}, defaultConfigRoot, "/var/lib/evener/state/evener/mcp-oauth"},
		{"EvenerSecretPaths empty EVENER_MCP_OAUTH_STORE_ROOT fallback mcp-oauth", map[string]string{"EVENER_MCP_OAUTH_STORE_ROOT": ""}, defaultConfigRoot, "/Users/tester/.local/state/evener/mcp-oauth"},
		{"EvenerSecretPaths relative EVENER_MCP_OAUTH_STORE_ROOT ignored mcp-oauth", map[string]string{"EVENER_MCP_OAUTH_STORE_ROOT": "relative/mcp-oauth"}, defaultConfigRoot, "/Users/tester/.local/state/evener/mcp-oauth"},
		{"EvenerSecretPaths leading-space EVENER_MCP_OAUTH_STORE_ROOT ignored mcp-oauth", map[string]string{"EVENER_MCP_OAUTH_STORE_ROOT": " /var/lib/evener/state/evener/mcp-oauth"}, defaultConfigRoot, "/Users/tester/.local/state/evener/mcp-oauth"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			host := probeHost(stubProbeSystem{env: tc.env})
			if got := host.EvenerConfigRoot; got != tc.wantConfigRoot {
				t.Errorf("EvenerConfigRoot = %q, want %q", got, tc.wantConfigRoot)
			}
			for _, secret := range host.EvenerSecretPaths {
				if !filepath.IsAbs(secret.Path) {
					t.Errorf("%s published the relative path %q", tc.name, secret.Path)
				}
			}
			assertProbedSecret(t, tc.env, tc.wantSecret)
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

// The hub passes its resolved state root to each spawned session. Its
// credential paths must stay masked beside managed worktrees, and the
// hub-supplied root keeps its token masked even when the token is a symlink.
func TestHubStateRootMaskPreservesManagedWorktrees(t *testing.T) {
	requireGit(t)
	stateRoot := clean(t.TempDir())
	main := clean(t.TempDir())
	newRepository(t, main)
	worktree := filepath.Join(stateRoot, "projects", "p", "worktrees", "wt")
	if err := os.MkdirAll(filepath.Dir(worktree), 0o755); err != nil {
		t.Fatal(err)
	}
	newWorktree(t, main, worktree)
	extra := filepath.Join(stateRoot, "projects", "p", "worktrees", "extra")
	if err := os.MkdirAll(extra, 0o755); err != nil {
		t.Fatal(err)
	}

	secretDir := clean(t.TempDir())
	secret := filepath.Join(secretDir, "hub-token")
	if err := os.WriteFile(secret, []byte("synthetic"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(stateRoot, "auth-token")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(stateRoot, "auth"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(stateRoot, "run"), 0o700); err != nil {
		t.Fatal(err)
	}

	host := bwrapHost()
	host.EvenerSecretPaths = userdirs.StateCredentialPaths(stateRoot)
	rp := mustResolve(t, SandboxPolicy{
		Mode:               ModeWorkspaceWrite,
		Network:            new(true),
		ExtraWritableRoots: []string{extra},
	}, host, worktree)

	worktreeFile := filepath.Join(worktree, "file.txt")
	if err := os.WriteFile(worktreeFile, []byte("synthetic"), 0o600); err != nil {
		t.Fatal(err)
	}
	extraFile := filepath.Join(extra, "file.txt")
	if err := os.WriteFile(extraFile, []byte("synthetic"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !rp.FileToolCanRead(worktreeFile) || rp.MasksWrite(worktreeFile) {
		t.Errorf("active worktree must stay readable and writable: read=%v writeMasked=%v masked=%v",
			rp.FileToolCanRead(worktreeFile), rp.MasksWrite(worktreeFile), rp.MaskedPaths)
	}
	if !slices.Contains(rp.FileTool.WriteRoots, extra) || !rp.FileToolCanRead(extraFile) || rp.MasksWrite(extraFile) {
		t.Errorf("extra writable root must stay writable: roots=%v read=%v writeMasked=%v",
			rp.FileTool.WriteRoots, rp.FileToolCanRead(extraFile), rp.MasksWrite(extraFile))
	}
	for _, path := range []string{
		filepath.Join(stateRoot, "auth-token"),
		filepath.Join(stateRoot, "auth"),
		filepath.Join(stateRoot, "run"),
		secret,
	} {
		if rp.FileToolCanRead(path) || !rp.MasksWrite(path) {
			t.Errorf("hub credential path %q must stay masked: read=%v writeMasked=%v",
				path, rp.FileToolCanRead(path), rp.MasksWrite(path))
		}
	}
}

func TestHubStateRootMaskPreservesTrailingSpace(t *testing.T) {
	root := mainRepo(t)
	host := bwrapHost()
	stateRoot := filepath.Join(canonicalTempDir(t), "state") + " "
	host.EvenerSecretPaths = userdirs.StateCredentialPaths(stateRoot)
	rp := mustResolve(t, SandboxPolicy{Mode: ModeWorkspaceWrite, Network: new(true)}, host, root)
	if rp.FileToolCanRead(filepath.Join(stateRoot, "auth-token")) {
		t.Errorf("the configured trailing space must be preserved in the mask: %v", rp.MaskedPaths)
	}
}

// A session whose launch layer overrides the state root must still mask the
// MCP OAuth store root the hub carried past that override.
func TestMCPOAuthStoreCarriedRootIsMasked(t *testing.T) {
	t.Parallel()
	overrideRoot := canonicalTempDir(t)
	overrideStore := filepath.Join(overrideRoot, "mcp-oauth")
	if err := os.MkdirAll(overrideStore, 0o700); err != nil {
		t.Fatal(err)
	}
	carriedRoot := filepath.Join(canonicalTempDir(t), "host-state", "mcp-oauth")
	if err := os.MkdirAll(filepath.Join(carriedRoot, "tokens"), 0o700); err != nil {
		t.Fatal(err)
	}
	carriedRecord := filepath.Join(carriedRoot, "tokens", "credential.json")
	if err := os.WriteFile(carriedRecord, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	host := bwrapHost()
	host.EvenerSecretPaths = userdirs.StateCredentialPaths(overrideRoot)
	host.AddSessionCredentialDirs(carriedRoot, "")
	cwd := mainRepo(t)
	for _, mode := range []Mode{ModeReadOnly, ModeWorkspaceWrite, ModeRestricted} {
		rp := mustResolve(t, SandboxPolicy{Mode: mode, Network: new(true)}, host, cwd)
		for _, path := range []string{carriedRecord, filepath.Join(overrideStore, "tokens", "credential.json")} {
			if rp.FileToolCanRead(path) {
				t.Errorf("%v: file tools can read MCP OAuth path %q", mode, path)
			}
			if !rp.Masks(path) || !rp.MasksWrite(path) {
				t.Errorf("%v: MCP OAuth path %q must be masked for reads and writes: masks=%v writeMasked=%v",
					mode, path, rp.Masks(path), rp.MasksWrite(path))
			}
		}
		args := buildBwrapArgv(rp, SessionDirs{}, cwd)
		for _, store := range []string{carriedRoot, overrideStore} {
			if !hasSeq(args, "--tmpfs", store) {
				t.Errorf("%v: bwrap argv must mask MCP OAuth store %q: %v", mode, store, args)
			}
		}
	}
}

func TestMCPOAuthStoreMaskLeavesManagedWorktreesUsable(t *testing.T) {
	t.Parallel()
	requireGit(t)
	stateRoot := clean(t.TempDir())
	main := clean(t.TempDir())
	newRepository(t, main)
	worktree := filepath.Join(stateRoot, "projects", "p", "worktrees", "wt")
	if err := os.MkdirAll(filepath.Dir(worktree), 0o755); err != nil {
		t.Fatal(err)
	}
	newWorktree(t, main, worktree)
	store := filepath.Join(stateRoot, "mcp-oauth")
	if err := os.MkdirAll(store, 0o700); err != nil {
		t.Fatal(err)
	}
	record := filepath.Join(store, "record.json")
	if err := os.WriteFile(record, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	host := bwrapHost()
	host.EvenerSecretPaths = userdirs.StateCredentialPaths(stateRoot)
	host.AddSessionCredentialDirs(store, "")
	rp := mustResolve(t, SandboxPolicy{Mode: ModeWorkspaceWrite, Network: new(true)}, host, worktree)
	worktreeFile := filepath.Join(worktree, "file.txt")
	if err := os.WriteFile(worktreeFile, []byte("work"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !rp.FileToolCanRead(worktreeFile) || rp.MasksWrite(worktreeFile) {
		t.Errorf("managed worktree must stay readable and writable: read=%v writeMasked=%v masked=%v",
			rp.FileToolCanRead(worktreeFile), rp.MasksWrite(worktreeFile), rp.MaskedPaths)
	}
	if rp.FileToolCanRead(record) || !rp.Masks(record) || !rp.MasksWrite(record) {
		t.Errorf("MCP OAuth record must stay masked beside managed worktrees: read=%v masks=%v writeMasked=%v",
			rp.FileToolCanRead(record), rp.Masks(record), rp.MasksWrite(record))
	}
}

// When XDG_CONFIG_HOME moves Evener's config root, the credential mask follows
// it, since hub configuration and credentials live wherever that root is
// (#4232).
func TestEvenerConfigRootIsMaskedWhereverItLives(t *testing.T) {
	root := mainRepo(t)
	host := bwrapHost()
	host.EvenerConfigRoot = "/xdg/evener"
	for _, mode := range []Mode{ModeReadOnly, ModeWorkspaceWrite, ModeRestricted} {
		rp := mustResolve(t, SandboxPolicy{Mode: mode, Network: new(true)}, host, root)
		if rp.FileToolCanRead("/xdg/evener/hub.toml") {
			t.Errorf("%v: the relocated config root must be masked: %v", mode, rp.MaskedPaths)
		}
	}
	// Removing ~/.config/evener from the denylist removes both.
	rp := mustResolve(t, SandboxPolicy{Mode: ModeReadOnly, Network: new(true), DenylistRemove: []string{".config/evener"}}, host, root)
	if !rp.FileToolCanRead("/xdg/evener/hub.toml") {
		t.Errorf("removing ~/.config/evener from the denylist must unmask the relocated root too: %v", rp.MaskedPaths)
	}
}

// A masked directory reached through a symlink is masked at its real location
// too, so the file tools cannot read the same secrets by the target's spelling.
func TestMasksCoverASymlinkedMasksRealLocation(t *testing.T) {
	root := mainRepo(t)
	home := clean(t.TempDir())
	realConfig := filepath.Join(clean(t.TempDir()), "real-config")
	if err := os.MkdirAll(filepath.Join(realConfig, "evener"), 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(clean(t.TempDir()), "config-link")
	if err := os.Symlink(realConfig, link); err != nil {
		t.Fatal(err)
	}
	host := bwrapHost()
	host.Home = home
	host.EvenerConfigRoot = filepath.Join(link, "evener")
	rp := mustResolve(t, SandboxPolicy{Mode: ModeReadOnly, Network: new(true)}, host, root)
	if rp.FileToolCanRead(filepath.Join(realConfig, "evener", "credentials.toml")) {
		t.Errorf("the relocated config root must be masked at its real location: %v", rp.MaskedPaths)
	}
}

// Removing the relocated config root itself from the denylist unmasks it, like
// any other denylist removal.
func TestDenylistRemoveUnmasksTheRelocatedConfigRoot(t *testing.T) {
	root := mainRepo(t)
	host := bwrapHost()
	host.EvenerConfigRoot = "/xdg/evener"
	rp := mustResolve(t, SandboxPolicy{Mode: ModeReadOnly, Network: new(true), DenylistRemove: []string{"/xdg/evener"}}, host, root)
	if !rp.FileToolCanRead("/xdg/evener/hub.toml") {
		t.Errorf("removing /xdg/evener from the denylist must unmask it: %v", rp.MaskedPaths)
	}
}

func TestMCPOAuthStoreMaskMatchesStoreRootWhitespace(t *testing.T) {
	// Not parallel: t.Setenv mutates process-wide environment state.
	stateHome := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateHome)
	defaultRoot := filepath.Join(stateHome, "evener", "mcp-oauth")
	rawRoot := filepath.Join(canonicalTempDir(t), "mcp-oauth") + " "
	if err := os.MkdirAll(filepath.Join(rawRoot, "tokens"), 0o700); err != nil {
		t.Fatal(err)
	}
	cwd := mainRepo(t)

	t.Run("trailing whitespace opens and masks the same path", func(t *testing.T) {
		t.Setenv("EVENER_MCP_OAUTH_STORE_ROOT", rawRoot)
		opened, err := mcpauth.StoreRootFromEnv()
		if err != nil {
			t.Fatalf("StoreRootFromEnv: %v", err)
		}
		host := bwrapHost()
		host.EvenerSecretPaths = userdirs.StateCredentialPaths(filepath.Join(stateHome, "evener"))
		host.AddSessionCredentialDirs(rawRoot, "")
		rp := mustResolve(t, SandboxPolicy{Mode: ModeWorkspaceWrite, Network: new(true)}, host, cwd)
		record := filepath.Join(opened, "tokens", "credential.json")
		if rp.FileToolCanRead(record) || !rp.Masks(record) || !rp.MasksWrite(record) {
			t.Fatalf("sandbox does not mask the store root StoreRootFromEnv opened (%q): read=%v masks=%v writeMasked=%v masked=%v",
				opened, rp.FileToolCanRead(record), rp.Masks(record), rp.MasksWrite(record), rp.MaskedPaths)
		}
		args := buildBwrapArgv(rp, SessionDirs{}, cwd)
		if !hasSeq(args, "--tmpfs", opened) {
			t.Fatalf("bwrap argv does not mask the opened store root %q: %v", opened, args)
		}
	})

	t.Run("leading whitespace falls back to the default root on both sides", func(t *testing.T) {
		t.Setenv("EVENER_MCP_OAUTH_STORE_ROOT", " "+rawRoot)
		opened, err := mcpauth.StoreRootFromEnv()
		if err != nil || opened != defaultRoot {
			t.Fatalf("StoreRootFromEnv = (%q, %v), want default %q", opened, err, defaultRoot)
		}
		host := bwrapHost()
		host.EvenerSecretPaths = userdirs.StateCredentialPaths(filepath.Join(stateHome, "evener"))
		host.AddSessionCredentialDirs(" "+rawRoot, "")
		rp := mustResolve(t, SandboxPolicy{Mode: ModeWorkspaceWrite, Network: new(true)}, host, cwd)
		record := filepath.Join(opened, "tokens", "credential.json")
		if rp.FileToolCanRead(record) || !rp.Masks(record) || !rp.MasksWrite(record) {
			t.Fatalf("sandbox does not mask the default store root %q opened after ignoring a leading-space carrier: read=%v masks=%v writeMasked=%v masked=%v",
				opened, rp.FileToolCanRead(record), rp.Masks(record), rp.MasksWrite(record), rp.MaskedPaths)
		}
	})
}

func TestMCPOAuthStoreRootIsCreatedOwnerOnlyBeforeBwrapMask(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		configure func(host *HostFacts, base string) string
	}{
		{"state root", func(host *HostFacts, base string) string {
			root := filepath.Join(base, "state")
			host.EvenerSecretPaths = userdirs.StateCredentialPaths(root)
			return filepath.Join(root, "mcp-oauth")
		}},
		{"carried root", func(host *HostFacts, base string) string {
			store := filepath.Join(base, "host-state", "mcp-oauth")
			host.AddSessionCredentialDirs(store, "")
			return store
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			host := bwrapHost()
			store := tc.configure(&host, canonicalTempDir(t))
			if _, err := os.Lstat(store); !os.IsNotExist(err) {
				t.Fatalf("precondition: store root %q exists before Resolve: %v", store, err)
			}
			cwd := mainRepo(t)
			rp := mustResolve(t, SandboxPolicy{Mode: ModeWorkspaceWrite, Network: new(true)}, host, cwd)
			info, err := os.Lstat(store)
			if err != nil {
				t.Fatalf("OAuth store root %q was not created before sandbox start: %v", store, err)
			}
			if !info.IsDir() || info.Mode().Perm() != 0o700 {
				t.Fatalf("OAuth store root %q mode = %v, want directory with mode 0700", store, info.Mode())
			}
			for _, entry := range []string{"tokens", "locks", "clients", "challenges"} {
				if _, err := os.Lstat(filepath.Join(store, entry)); !os.IsNotExist(err) {
					t.Fatalf("sandbox preparation created credential layout entry %q in %q: %v", entry, store, err)
				}
			}
			args := buildBwrapArgv(rp, SessionDirs{}, cwd)
			if !hasSeq(args, "--tmpfs", store) {
				t.Fatalf("bwrap argv must mask created OAuth store root %q: %v", store, args)
			}
		})
	}

	t.Run("absent default fallback beside active custom store is created and masked", func(t *testing.T) {
		t.Parallel()
		base := canonicalTempDir(t)
		customStore := filepath.Join(base, "custom-state", "mcp-oauth")
		if err := os.MkdirAll(customStore, 0o700); err != nil {
			t.Fatal(err)
		}
		stateRoot := filepath.Join(base, "default-state", "evener")
		fallbackStore := filepath.Join(stateRoot, "mcp-oauth")
		host := bwrapHost()
		host.EvenerSecretPaths = userdirs.StateCredentialPaths(stateRoot)
		host.AddSessionCredentialDirs(customStore, "")
		cwd := mainRepo(t)
		if _, err := os.Lstat(fallbackStore); !os.IsNotExist(err) {
			t.Fatalf("precondition: fallback store %q exists before Resolve: %v", fallbackStore, err)
		}
		rp := mustResolve(t, SandboxPolicy{Mode: ModeWorkspaceWrite, Network: new(true)}, host, cwd)
		info, err := os.Lstat(fallbackStore)
		if err != nil {
			t.Fatalf("absent default fallback %q was not created: %v", fallbackStore, err)
		}
		if !info.IsDir() || info.Mode().Perm() != 0o700 {
			t.Fatalf("default fallback %q mode = %v, want directory with mode 0700", fallbackStore, info.Mode())
		}
		args := buildBwrapArgv(rp, SessionDirs{}, cwd)
		for _, store := range []string{customStore, fallbackStore} {
			if !hasSeq(args, "--tmpfs", store) {
				t.Fatalf("bwrap argv must mask OAuth store %q: %v", store, args)
			}
		}
	})

	t.Run("non-bwrap paths leave store absent", func(t *testing.T) {
		t.Parallel()
		stateRoot := canonicalTempDir(t)
		store := filepath.Join(stateRoot, "mcp-oauth")
		host := darwinSeatbeltHost()
		host.EvenerSecretPaths = userdirs.StateCredentialPaths(stateRoot)
		mustResolve(t, SandboxPolicy{Mode: ModeWorkspaceWrite, Network: new(true)}, host, mainRepo(t))
		if _, err := os.Lstat(store); !os.IsNotExist(err) {
			t.Fatalf("non-bwrap resolution created MCP OAuth store root %q: %v", store, err)
		}
	})

	t.Run("symlinked existing store masks resolved target", func(t *testing.T) {
		t.Parallel()
		base := canonicalTempDir(t)
		realStore := filepath.Join(base, "real", "mcp-oauth")
		if err := os.MkdirAll(filepath.Join(realStore, "tokens"), 0o700); err != nil {
			t.Fatal(err)
		}
		record := filepath.Join(realStore, "tokens", "credential.json")
		if err := os.WriteFile(record, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
		stateRoot := filepath.Join(base, "state")
		if err := os.MkdirAll(stateRoot, 0o700); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(stateRoot, "mcp-oauth")
		if err := os.Symlink(realStore, link); err != nil {
			t.Fatal(err)
		}
		host := bwrapHost()
		host.EvenerSecretPaths = userdirs.StateCredentialPaths(stateRoot)
		cwd := mainRepo(t)
		rp := mustResolve(t, SandboxPolicy{Mode: ModeWorkspaceWrite, Network: new(true)}, host, cwd)
		if rp.FileToolCanRead(record) || !rp.Masks(record) || !rp.MasksWrite(record) {
			t.Fatalf("symlinked MCP OAuth record must be masked: read=%v masks=%v writeMasked=%v",
				rp.FileToolCanRead(record), rp.Masks(record), rp.MasksWrite(record))
		}
		args := buildBwrapArgv(rp, SessionDirs{}, cwd)
		if !hasSeq(args, "--tmpfs", realStore) {
			t.Fatalf("bwrap argv must mask resolved symlink target %q: %v", realStore, args)
		}
	})

	t.Run("broken symlink store root is created where it leads and masked", func(t *testing.T) {
		t.Parallel()
		base := canonicalTempDir(t)
		stateRoot := filepath.Join(base, "state")
		if err := os.MkdirAll(stateRoot, 0o700); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(base, "missing-store")
		if err := os.Symlink(target, filepath.Join(stateRoot, "mcp-oauth")); err != nil {
			t.Fatal(err)
		}
		host := bwrapHost()
		host.EvenerSecretPaths = userdirs.StateCredentialPaths(stateRoot)
		cwd := mainRepo(t)
		assertSecret(t, host, cwd, filepath.Join(stateRoot, "mcp-oauth"), filepath.Join(target, "tokens", "credential.json"))
		args := buildBwrapArgv(mustResolve(t, SandboxPolicy{Mode: ModeWorkspaceWrite, Network: new(true)}, host, cwd), SessionDirs{}, cwd)
		if !hasSeq(args, "--tmpfs", target) {
			t.Fatalf("bwrap argv must mask where the broken link leads: %v", args)
		}
	})
}

func TestUnusedMCPOAuthStoreDoesNotAbortSandboxStartup(t *testing.T) {
	t.Parallel()

	t.Run("absent fallback under read-only state home", func(t *testing.T) {
		t.Parallel()
		testperm.RequireUnwritableDirEnforced(t)
		base := canonicalTempDir(t)
		stateHome := filepath.Join(base, "read-only-state-home")
		if err := os.MkdirAll(stateHome, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(stateHome, 0o700) })
		carriedStore := filepath.Join(base, "writable-state", "mcp-oauth")
		if err := os.MkdirAll(filepath.Join(carriedStore, "tokens"), 0o700); err != nil {
			t.Fatal(err)
		}
		carriedRecord := filepath.Join(carriedStore, "tokens", "credential.json")
		if err := os.WriteFile(carriedRecord, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
		stateRoot := filepath.Join(stateHome, "evener")
		fallbackStore := filepath.Join(stateRoot, "mcp-oauth")
		host := bwrapHost()
		host.EvenerSecretPaths = userdirs.StateCredentialPaths(stateRoot)
		host.AddSessionCredentialDirs(carriedStore, "")
		cwd := mainRepo(t)
		rp := mustResolve(t, SandboxPolicy{Mode: ModeWorkspaceWrite, Network: new(true)}, host, cwd)
		if _, err := os.Lstat(fallbackStore); !os.IsNotExist(err) {
			t.Fatalf("inactive fallback store %q must stay absent: %v", fallbackStore, err)
		}
		if rp.FileToolCanRead(carriedRecord) || !rp.Masks(carriedRecord) || !rp.MasksWrite(carriedRecord) {
			t.Fatalf("carried store record %q must be masked: read=%v masks=%v writeMasked=%v",
				carriedRecord, rp.FileToolCanRead(carriedRecord), rp.Masks(carriedRecord), rp.MasksWrite(carriedRecord))
		}
		args := buildBwrapArgv(rp, SessionDirs{}, cwd)
		if !hasSeq(args, "--tmpfs", carriedStore) {
			t.Fatalf("bwrap argv must mask carried OAuth store %q: %v", carriedStore, args)
		}
	})

	t.Run("existing fallback remains masked beside carried store", func(t *testing.T) {
		t.Parallel()
		base := canonicalTempDir(t)
		stateRoot := filepath.Join(base, "state")
		fallbackStore := filepath.Join(stateRoot, "mcp-oauth")
		if err := os.MkdirAll(filepath.Join(fallbackStore, "tokens"), 0o700); err != nil {
			t.Fatal(err)
		}
		fallbackRecord := filepath.Join(fallbackStore, "tokens", "credential.json")
		if err := os.WriteFile(fallbackRecord, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
		carriedStore := filepath.Join(base, "carried", "mcp-oauth")
		if err := os.MkdirAll(filepath.Join(carriedStore, "tokens"), 0o700); err != nil {
			t.Fatal(err)
		}
		host := bwrapHost()
		host.EvenerSecretPaths = userdirs.StateCredentialPaths(stateRoot)
		host.AddSessionCredentialDirs(carriedStore, "")
		cwd := mainRepo(t)
		rp := mustResolve(t, SandboxPolicy{Mode: ModeWorkspaceWrite, Network: new(true)}, host, cwd)
		if rp.FileToolCanRead(fallbackRecord) || !rp.Masks(fallbackRecord) || !rp.MasksWrite(fallbackRecord) {
			t.Fatalf("existing fallback store record %q must be masked: read=%v masks=%v writeMasked=%v",
				fallbackRecord, rp.FileToolCanRead(fallbackRecord), rp.Masks(fallbackRecord), rp.MasksWrite(fallbackRecord))
		}
		args := buildBwrapArgv(rp, SessionDirs{}, cwd)
		for _, store := range []string{carriedStore, fallbackStore} {
			if !hasSeq(args, "--tmpfs", store) {
				t.Fatalf("bwrap argv must mask OAuth store %q: %v", store, args)
			}
		}
	})
}

// A store this process cannot create holds no credential, so the session
// starts, with the path masked should one appear there later.
func TestUncreatableMCPOAuthStoreIsMaskedWithoutAbortingStartup(t *testing.T) {
	t.Parallel()
	testperm.RequireUnwritableDirEnforced(t)
	stateHome := filepath.Join(canonicalTempDir(t), "read-only-state-home")
	if err := os.MkdirAll(stateHome, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(stateHome, 0o700) })
	host := bwrapHost()
	host.EvenerSecretPaths = userdirs.StateCredentialPaths(filepath.Join(stateHome, "evener"))
	host.AddSessionCredentialDirs(filepath.Join(stateHome, "mcp-oauth"), "")
	assertSecret(t, host, mainRepo(t), filepath.Join(stateHome, "evener", "mcp-oauth", "tokens"), filepath.Join(stateHome, "mcp-oauth", "tokens"))
}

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

func TestRunDirMasks(t *testing.T) {
	t.Parallel()
	t.Run("relocated", func(t *testing.T) {
		runDir := filepath.Join(canonicalTempDir(t), "rendezvous")
		entry := writeSecretFile(t, filepath.Join(runDir, "42.json"))
		assertSecret(t, probedBwrapHost(t, map[string]string{"EVENER_RUN_DIR": runDir}), mainRepo(t), entry)
	})
	t.Run("top-level", func(t *testing.T) {
		assertProbedSecret(t, map[string]string{"EVENER_RUN_DIR": "/evener-run"}, "/evener-run/42.json")
	})
	t.Run("shared with worktree", func(t *testing.T) {
		cwd := mainRepo(t)
		assertReadable(t, probedBwrapHost(t, map[string]string{"EVENER_RUN_DIR": filepath.Dir(cwd)}), cwd, filepath.Join(cwd, "main.go"))
	})
	t.Run("shared with state root", func(t *testing.T) {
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
