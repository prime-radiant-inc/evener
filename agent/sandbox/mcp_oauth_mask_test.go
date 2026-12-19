package sandbox

import (
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/mcpauth"
	"primeradiant.com/evener/gittest"
)

func TestMCPOAuthStoreIsMasked(t *testing.T) {
	t.Parallel()
	modes := []Mode{ModeReadOnly, ModeWorkspaceWrite, ModeRestricted}

	t.Run("state roots", func(t *testing.T) {
		t.Parallel()
		defaultRoot := filepath.Join(canonicalTempDir(t), "state", "evener")
		relocatedRoot := canonicalTempDir(t)
		for _, tc := range []struct {
			name string
			root string
			hub  bool
		}{
			{"default", defaultRoot, false},
			{"relocated", relocatedRoot, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				store := filepath.Join(tc.root, "mcp-oauth")
				if err := os.MkdirAll(filepath.Join(store, "tokens"), 0o700); err != nil {
					t.Fatal(err)
				}
				record := filepath.Join(store, "tokens", "credential.json")
				if err := os.WriteFile(record, []byte("{}"), 0o600); err != nil {
					t.Fatal(err)
				}
				host := bwrapHost()
				if tc.hub {
					host.EvenerHubStateRoot = tc.root
				} else {
					host.EvenerStateRoot = tc.root
				}
				cwd := mainRepo(t)
				for _, mode := range modes {
					rp := mustResolve(t, SandboxPolicy{Mode: mode, Network: new(true)}, host, cwd)
					if rp.FileToolCanRead(record) {
						t.Errorf("%v: file tools can read MCP OAuth record %q", mode, record)
					}
					if !rp.Masks(record) || !rp.MasksWrite(record) {
						t.Errorf("%v: MCP OAuth record %q must be masked for reads and writes: masks=%v writeMasked=%v",
							mode, record, rp.Masks(record), rp.MasksWrite(record))
					}
					args := buildBwrapArgv(rp, "", cwd)
					if !hasSeq(args, "--tmpfs", store) {
						t.Errorf("%v: bwrap argv must mask MCP OAuth store %q: %v", mode, store, args)
					}
				}
			})
		}
	})

	t.Run("carried pre-overlay root", func(t *testing.T) {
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
		host.EvenerStateRoot = overrideRoot
		host.EvenerMCPOAuthStoreRoot = carriedRoot
		cwd := mainRepo(t)
		for _, mode := range modes {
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
			args := buildBwrapArgv(rp, "", cwd)
			for _, store := range []string{carriedRoot, overrideStore} {
				if !hasSeq(args, "--tmpfs", store) {
					t.Errorf("%v: bwrap argv must mask MCP OAuth store %q: %v", mode, store, args)
				}
			}
		}
	})

	t.Run("managed worktree stays usable", func(t *testing.T) {
		t.Parallel()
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
		store := filepath.Join(stateRoot, "mcp-oauth")
		if err := os.MkdirAll(store, 0o700); err != nil {
			t.Fatal(err)
		}
		record := filepath.Join(store, "record.json")
		if err := os.WriteFile(record, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
		host := bwrapHost()
		host.EvenerStateRoot = stateRoot
		host.EvenerMCPOAuthStoreRoot = store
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
	})
}

func TestProbeFindsMCPOAuthStoreRoot(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		env  map[string]string
		want string
	}{
		{"unset", nil, ""},
		{"set", map[string]string{"EVENER_MCP_OAUTH_STORE_ROOT": "/var/lib/evener/state/evener/mcp-oauth"}, "/var/lib/evener/state/evener/mcp-oauth"},
		{"relative dropped", map[string]string{"EVENER_MCP_OAUTH_STORE_ROOT": "relative/mcp-oauth"}, ""},
		{"leading whitespace dropped", map[string]string{"EVENER_MCP_OAUTH_STORE_ROOT": " /var/lib/evener/mcp-oauth"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := probeHost(stubProbeSystem{env: tc.env}).EvenerMCPOAuthStoreRoot; got != tc.want {
				t.Errorf("EvenerMCPOAuthStoreRoot = %q, want %q", got, tc.want)
			}
		})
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
		host.EvenerStateRoot = filepath.Join(stateHome, "evener")
		host.EvenerMCPOAuthStoreRoot = rawRoot
		rp := mustResolve(t, SandboxPolicy{Mode: ModeWorkspaceWrite, Network: new(true)}, host, cwd)
		record := filepath.Join(opened, "tokens", "credential.json")
		if rp.FileToolCanRead(record) || !rp.Masks(record) || !rp.MasksWrite(record) {
			t.Fatalf("sandbox does not mask the store root StoreRootFromEnv opened (%q): read=%v masks=%v writeMasked=%v masked=%v",
				opened, rp.FileToolCanRead(record), rp.Masks(record), rp.MasksWrite(record), rp.MaskedPaths)
		}
		args := buildBwrapArgv(rp, "", cwd)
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
		host.EvenerStateRoot = filepath.Join(stateHome, "evener")
		host.EvenerMCPOAuthStoreRoot = " " + rawRoot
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
			host.EvenerStateRoot = root
			return filepath.Join(root, "mcp-oauth")
		}},
		{"carried root", func(host *HostFacts, base string) string {
			store := filepath.Join(base, "host-state", "mcp-oauth")
			host.EvenerMCPOAuthStoreRoot = store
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
			args := buildBwrapArgv(rp, "", cwd)
			if !hasSeq(args, "--tmpfs", store) {
				t.Fatalf("bwrap argv must mask created OAuth store root %q: %v", store, args)
			}
		})
	}

	t.Run("inactive hub state fallback is created owner-only and masked", func(t *testing.T) {
		t.Parallel()
		host := bwrapHost()
		root := filepath.Join(canonicalTempDir(t), "hub-state")
		host.EvenerHubStateRoot = root
		store := filepath.Join(root, "mcp-oauth")
		cwd := mainRepo(t)
		rp := mustResolve(t, SandboxPolicy{Mode: ModeWorkspaceWrite, Network: new(true)}, host, cwd)
		info, err := os.Lstat(store)
		if err != nil {
			t.Fatalf("inactive hub state MCP OAuth fallback %q was not created: %v", store, err)
		}
		if !info.IsDir() || info.Mode().Perm() != 0o700 {
			t.Fatalf("inactive hub state MCP OAuth fallback %q mode = %v, want directory with mode 0700", store, info.Mode())
		}
		args := buildBwrapArgv(rp, "", cwd)
		if !hasSeq(args, "--tmpfs", store) {
			t.Fatalf("bwrap argv must mask created hub state fallback %q: %v", store, args)
		}
	})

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
		host.EvenerStateRoot = stateRoot
		host.EvenerMCPOAuthStoreRoot = customStore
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
		args := buildBwrapArgv(rp, "", cwd)
		for _, store := range []string{customStore, fallbackStore} {
			if !hasSeq(args, "--tmpfs", store) {
				t.Fatalf("bwrap argv must mask OAuth store %q: %v", store, args)
			}
		}
	})

	t.Run("inactive fallback broken symlink refused", func(t *testing.T) {
		t.Parallel()
		base := canonicalTempDir(t)
		customStore := filepath.Join(base, "custom-state", "mcp-oauth")
		if err := os.MkdirAll(customStore, 0o700); err != nil {
			t.Fatal(err)
		}
		stateRoot := filepath.Join(base, "default-state", "evener")
		if err := os.MkdirAll(stateRoot, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(base, "missing-store"), filepath.Join(stateRoot, "mcp-oauth")); err != nil {
			t.Fatal(err)
		}
		host := bwrapHost()
		host.EvenerStateRoot = stateRoot
		host.EvenerMCPOAuthStoreRoot = customStore
		if _, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite, Network: new(true)}, host, mainRepo(t)); err == nil {
			t.Fatal("Resolve accepted a broken symlink inactive MCP OAuth fallback")
		}
	})

	t.Run("non-bwrap paths leave store absent", func(t *testing.T) {
		t.Parallel()
		stateRoot := canonicalTempDir(t)
		store := filepath.Join(stateRoot, "mcp-oauth")
		host := darwinSeatbeltHost()
		host.EvenerStateRoot = stateRoot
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
		host.EvenerStateRoot = stateRoot
		cwd := mainRepo(t)
		rp := mustResolve(t, SandboxPolicy{Mode: ModeWorkspaceWrite, Network: new(true)}, host, cwd)
		if rp.FileToolCanRead(record) || !rp.Masks(record) || !rp.MasksWrite(record) {
			t.Fatalf("symlinked MCP OAuth record must be masked: read=%v masks=%v writeMasked=%v",
				rp.FileToolCanRead(record), rp.Masks(record), rp.MasksWrite(record))
		}
		args := buildBwrapArgv(rp, "", cwd)
		if !hasSeq(args, "--tmpfs", realStore) {
			t.Fatalf("bwrap argv must mask resolved symlink target %q: %v", realStore, args)
		}
	})

	t.Run("broken symlink store root refused", func(t *testing.T) {
		t.Parallel()
		base := canonicalTempDir(t)
		stateRoot := filepath.Join(base, "state")
		if err := os.MkdirAll(stateRoot, 0o700); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(stateRoot, "mcp-oauth")
		if err := os.Symlink(filepath.Join(base, "missing-store"), link); err != nil {
			t.Fatal(err)
		}
		host := bwrapHost()
		host.EvenerStateRoot = stateRoot
		if _, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite, Network: new(true)}, host, mainRepo(t)); err == nil {
			t.Fatal("Resolve accepted a broken symlink MCP OAuth store root")
		}
	})
}

func TestInactiveMCPOAuthFallbackStoreDoesNotAbortSandboxStartup(t *testing.T) {
	t.Parallel()

	t.Run("absent fallback under read-only state home", func(t *testing.T) {
		t.Parallel()
		requireUnwritableDir(t)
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
		host.EvenerStateRoot = stateRoot
		host.EvenerMCPOAuthStoreRoot = carriedStore
		cwd := mainRepo(t)
		rp := mustResolve(t, SandboxPolicy{Mode: ModeWorkspaceWrite, Network: new(true)}, host, cwd)
		if _, err := os.Lstat(fallbackStore); !os.IsNotExist(err) {
			t.Fatalf("inactive fallback store %q must stay absent: %v", fallbackStore, err)
		}
		if rp.FileToolCanRead(carriedRecord) || !rp.Masks(carriedRecord) || !rp.MasksWrite(carriedRecord) {
			t.Fatalf("carried store record %q must be masked: read=%v masks=%v writeMasked=%v",
				carriedRecord, rp.FileToolCanRead(carriedRecord), rp.Masks(carriedRecord), rp.MasksWrite(carriedRecord))
		}
		args := buildBwrapArgv(rp, "", cwd)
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
		host.EvenerStateRoot = stateRoot
		host.EvenerMCPOAuthStoreRoot = carriedStore
		cwd := mainRepo(t)
		rp := mustResolve(t, SandboxPolicy{Mode: ModeWorkspaceWrite, Network: new(true)}, host, cwd)
		if rp.FileToolCanRead(fallbackRecord) || !rp.Masks(fallbackRecord) || !rp.MasksWrite(fallbackRecord) {
			t.Fatalf("existing fallback store record %q must be masked: read=%v masks=%v writeMasked=%v",
				fallbackRecord, rp.FileToolCanRead(fallbackRecord), rp.Masks(fallbackRecord), rp.MasksWrite(fallbackRecord))
		}
		args := buildBwrapArgv(rp, "", cwd)
		for _, store := range []string{carriedStore, fallbackStore} {
			if !hasSeq(args, "--tmpfs", store) {
				t.Fatalf("bwrap argv must mask OAuth store %q: %v", store, args)
			}
		}
	})
}

func TestUnwritableActiveMCPOAuthStoreStillFailsSandboxStartup(t *testing.T) {
	t.Parallel()
	requireUnwritableDir(t)
	base := canonicalTempDir(t)
	stateHome := filepath.Join(base, "read-only-state-home")
	if err := os.MkdirAll(stateHome, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(stateHome, 0o700) })
	for _, tc := range []struct {
		name      string
		configure func(host *HostFacts)
	}{
		{"active state-root store", func(host *HostFacts) {
			host.EvenerStateRoot = filepath.Join(stateHome, "evener")
		}},
		{"active carried store", func(host *HostFacts) {
			host.EvenerMCPOAuthStoreRoot = filepath.Join(stateHome, "mcp-oauth")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host := bwrapHost()
			tc.configure(&host)
			if _, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite, Network: new(true)}, host, mainRepo(t)); err == nil {
				t.Fatal("Resolve accepted an uncreatable active MCP OAuth store root")
			}
		})
	}
}

func requireUnwritableDir(t *testing.T) {
	t.Helper()
	probeDir := filepath.Join(t.TempDir(), "probe")
	if err := os.MkdirAll(probeDir, 0o700); err != nil {
		t.Fatalf("MkdirAll probe: %v", err)
	}
	if err := os.Chmod(probeDir, 0o500); err != nil {
		t.Fatalf("Chmod probe: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(probeDir, 0o700) })
	f, err := os.OpenFile(filepath.Join(probeDir, "check"), os.O_CREATE|os.O_WRONLY, 0o600)
	if err == nil {
		_ = f.Close()
		_ = os.Remove(filepath.Join(probeDir, "check"))
		t.Skipf("host allows writes into mode-0500 dir (euid=%d)", os.Geteuid())
	}
}
