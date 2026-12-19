package sandbox

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"primeradiant.com/evener/gittest"
)

// The hub passes its resolved state root to each spawned session. Every
// sandboxed mode must mask it even when it lives outside the XDG state home,
// because the hub capability token lives there.
func TestHubStateRootIsMaskedWhereverItLives(t *testing.T) {
	stateRoot := canonicalTempDir(t)
	token := filepath.Join(stateRoot, "auth-token")
	if err := os.WriteFile(token, []byte("synthetic"), 0o600); err != nil {
		t.Fatal(err)
	}
	authDir := filepath.Join(stateRoot, "auth")
	if err := os.MkdirAll(authDir, 0o700); err != nil {
		t.Fatal(err)
	}
	runDir := filepath.Join(stateRoot, "run")
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cwd := mainRepo(t)
	host := bwrapHost()
	host.EvenerHubStateRoot = stateRoot
	for _, mode := range []Mode{ModeReadOnly, ModeWorkspaceWrite, ModeRestricted} {
		rp := mustResolve(t, SandboxPolicy{Mode: mode, Network: new(true)}, host, cwd)
		if rp.FileToolCanRead(token) || !rp.Masks(token) || !rp.MasksWrite(token) {
			t.Errorf("%v: the hub token must be masked for file tools and spawned processes: read=%v masked=%v writeMasked=%v",
				mode, rp.FileToolCanRead(token), rp.Masks(token), rp.MasksWrite(token))
		}
		args := buildBwrapArgv(rp, "", cwd)
		if !hasSeq(args, "--ro-bind", "/dev/null", token) {
			t.Errorf("%v: bwrap must mask the exact hub token path: %v", mode, args)
		}
		if !hasSeq(args, "--tmpfs", authDir) || !hasSeq(args, "--tmpfs", runDir) {
			t.Errorf("%v: bwrap must mask the hub auth and run directories: %v", mode, args)
		}
	}
}

func TestHubStateRootMaskPreservesManagedWorktrees(t *testing.T) {
	requireGit(t)
	stateRoot := clean(t.TempDir())
	main := clean(t.TempDir())
	gittest.Run(t, main, "init", "-q")
	gittest.Run(t, main, "commit", "-q", "--allow-empty", "-m", "init")
	worktree := filepath.Join(stateRoot, "projects", "p", "worktrees", "wt")
	if err := os.MkdirAll(filepath.Dir(worktree), 0o755); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, main, "worktree", "add", "-q", worktree)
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
	host.EvenerHubStateRoot = stateRoot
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
	host.EvenerHubStateRoot = stateRoot
	rp := mustResolve(t, SandboxPolicy{Mode: ModeWorkspaceWrite, Network: new(true)}, host, root)
	if rp.FileToolCanRead(filepath.Join(stateRoot, "auth-token")) {
		t.Errorf("the configured trailing space must be preserved in the mask: %v", rp.MaskedPaths)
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
