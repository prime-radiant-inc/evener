package sandbox

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"primeradiant.com/evener/identifier"
)

// The probe lists the plugin store's installed plugin files and the user skills
// directory under Evener's config root, wherever XDG_CONFIG_HOME puts it.
func TestProbeFindsEvenerContentRoots(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		env  map[string]string
		root string
	}{
		{"default", nil, "/Users/tester/.config/evener"},
		{"XDG_CONFIG_HOME", map[string]string{"XDG_CONFIG_HOME": "/xdg"}, "/xdg/evener"},
		// Evener ignores a relative XDG_CONFIG_HOME, as the XDG spec requires.
		{"relative XDG_CONFIG_HOME is ignored", map[string]string{"XDG_CONFIG_HOME": "rel"}, "/Users/tester/.config/evener"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			facts := probeHost(stubProbeSystem{env: tc.env})
			want := []string{tc.root + "/plugins/cache", tc.root + "/plugins/bundled", tc.root + "/skills"}
			if !slices.Equal(facts.EvenerContentRoots, want) {
				t.Errorf("probe = %v, want %v", facts.EvenerContentRoots, want)
			}
		})
	}
}

// A session run with EVENER_NO_USER_SKILLS=1 loads no user skills, so the probe
// leaves that directory out; installed plugins stay, since their hooks run.
func TestProbeLeavesUserSkillsOutWhenTheyAreNotLoaded(t *testing.T) {
	t.Parallel()
	facts := probeHost(stubProbeSystem{env: map[string]string{"EVENER_NO_USER_SKILLS": "1"}})
	if slices.Contains(facts.EvenerContentRoots, "/Users/tester/.config/evener/skills") {
		t.Errorf("user skills must be left out when EVENER_NO_USER_SKILLS=1: %v", facts.EvenerContentRoots)
	}
	if !slices.Contains(facts.EvenerContentRoots, "/Users/tester/.config/evener/plugins/cache") {
		t.Errorf("installed plugins must stay: %v", facts.EvenerContentRoots)
	}
}

// The plugin store and the user skills directory hold content the session
// loads (skills it hands the model by BaseDirectory, hook scripts it runs), so
// every mode reads them, read-only, through the ~/.config/evener credential
// mask (#4171). The rest of ~/.config/evener stays masked.
func TestEvenerContentRootsAreReadableThroughTheCredentialMask(t *testing.T) {
	for _, mode := range []Mode{ModeReadOnly, ModeWorkspaceWrite, ModeRestricted} {
		t.Run(mode.String(), func(t *testing.T) {
			fx := resolveContentCarveOut(t, contentCarveOutOptions{
				home:   testHome,
				policy: SandboxPolicy{Mode: mode, Network: new(true)},
			})
			store, skills := fx.store, fx.skills
			skillFile := filepath.Join(store, "cache", "mkt", "plugin", "abc", "skills", "review", "template.md")
			userSkillFile := filepath.Join(skills, "mine", "SKILL.md")
			credential := filepath.Join(testHome, ".config", "evener", "hub.toml")
			// The store's own metadata records marketplace URLs, which may carry tokens.
			metadata := []string{filepath.Join(store, "known_marketplaces.json"), filepath.Join(store, "marketplaces", "mkt", ".git", "config")}
			// An installed copy cloned from git keeps its remote URL, which may carry a
			// token, in its .git; skills and hooks never need it, so it stays masked.
			metadata = append(metadata,
				filepath.Join(store, "cache", "mkt", "plugin", "abc", ".git", "config"),
				filepath.Join(store, "cache", "mkt", "plugin", "abc", ".git"),
				filepath.Join(skills, "mine", ".git", "config"),
				// On a case-insensitive filesystem .GIT is the same directory.
				filepath.Join(store, "cache", "mkt", "plugin", "abc", ".GIT", "config"))
			rp := fx.rp
			for _, path := range []string{skillFile, userSkillFile} {
				if !rp.FileToolCanRead(path) {
					t.Errorf("the file tools must read %q", path)
				}
				if rp.Masks(path) {
					t.Errorf("%q must not be masked", path)
				}
			}
			for _, path := range append([]string{credential}, metadata...) {
				if rp.FileToolCanRead(path) || !rp.Masks(path) {
					t.Errorf("the rest of ~/.config/evener, store metadata included, must stay masked: %q", path)
				}
			}
			for _, w := range slices.Concat(rp.FileTool.WriteRoots, rp.Spawned.WriteRoots) {
				if identifier.PathUnder(w, store) || identifier.PathUnder(store, w) {
					t.Errorf("the plugin store must never be writable: write root %q", w)
				}
			}
		})
	}
}

// A content root may not unmask what it contains, sit under the pseudo-fs
// floor, or reach above the home directory, worktree or temp roots.
func TestEvenerContentRootsRefuseRootsThatWouldUnmaskSecrets(t *testing.T) {
	for _, bad := range []string{
		filepath.Join(testHome, ".config", "evener"),
		filepath.Join(testHome, ".config"),
		testHome,
		"/proc/self",
		"relative/plugins",
	} {
		t.Run(bad, func(t *testing.T) {
			rp := resolveContentCarveOut(t, contentCarveOutOptions{
				home:   testHome,
				roots:  []string{bad},
				policy: SandboxPolicy{Mode: ModeReadOnly, Network: new(true)},
			}).rp
			if len(rp.UnmaskedRoots) != 0 {
				t.Errorf("content root %q must be refused, got %v", bad, rp.UnmaskedRoots)
			}
			if !rp.Masks(filepath.Join(testHome, ".config", "evener", "hub.toml")) {
				t.Errorf("content root %q must not unmask the credential directory", bad)
			}
		})
	}
}

// When XDG_CONFIG_HOME moves Evener's config root, the mask follows it (the
// credentials live there), and the carve-out is cut from that mask instead.
func TestEvenerContentRootsCarveOutInsideARelocatedConfigRoot(t *testing.T) {
	for _, mode := range []Mode{ModeReadOnly, ModeWorkspaceWrite, ModeRestricted} {
		rp := resolveContentCarveOut(t, contentCarveOutOptions{
			home:   testHome,
			config: "/xdg/evener",
			roots:  []string{"/xdg/evener/plugins/cache", "/xdg/evener/plugins/bundled", "/xdg/evener/skills"},
			policy: SandboxPolicy{Mode: mode, Network: new(true)},
		}).rp
		if !rp.Masks("/xdg/evener/hub.toml") || !rp.Masks("/xdg/evener/plugins/known_marketplaces.json") {
			t.Errorf("%v: the relocated config root must be masked: %v", mode, rp.MaskedPaths)
		}
		if rp.Masks("/xdg/evener/plugins/cache/mkt/p/abc/SKILL.md") || !rp.FileToolCanRead("/xdg/evener/skills/mine/SKILL.md") {
			t.Errorf("%v: the carve-out must apply inside the relocated config root: %v", mode, rp.UnmaskedRoots)
		}
	}
}

// A content root the session could write through (inside the worktree, say)
// would not stay read-only, so it is refused and stays masked.
func TestEvenerContentRootsUnderAWriteRootAreRefused(t *testing.T) {
	root := mainRepo(t)
	config := filepath.Join(root, ".xdg", "evener")
	rp := resolveContentCarveOut(t, contentCarveOutOptions{
		home:   testHome,
		config: config,
		roots:  []string{filepath.Join(config, "plugins", "cache")},
		policy: SandboxPolicy{Mode: ModeWorkspaceWrite, Network: new(true)},
	}).rp
	if len(rp.UnmaskedRoots) != 0 {
		t.Errorf("a content root under a write root must be refused, got %v", rp.UnmaskedRoots)
	}
	if !rp.Masks(filepath.Join(config, "plugins", "cache", "x")) {
		t.Errorf("the refused content root must stay masked")
	}
}

// A user denylist entry over a config root, under any spelling or case the
// filesystem treats as that directory, is the user's boundary: no content root
// under it is carved out and its content stays masked.
func TestEvenerContentRootsHonourUserMasksOverTheConfigRoot(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T) userMaskBoundaryFixture
	}{
		{
			// The carve-out cuts only Evener's own config mask. A denylist entry the user
			// added above it (masking all of ~/.config) keeps the content masked.
			name: "user mask above the default config root",
			setup: func(t *testing.T) userMaskBoundaryFixture {
				rp := resolveContentCarveOut(t, contentCarveOutOptions{
					home:   testHome,
					policy: SandboxPolicy{Mode: ModeReadOnly, Network: new(true), DenylistAdd: []string{"~/.config"}},
				}).rp
				return userMaskBoundaryFixture{
					rp:     rp,
					masked: filepath.Join(testHome, ".config", "evener", "plugins", "cache", "x"),
				}
			},
		},
		{
			// A denylist entry the user added for a relocated config root is the user's
			// boundary, not Evener's automatic config mask, so it is not carved.
			name: "user mask on the relocated config root",
			setup: func(t *testing.T) userMaskBoundaryFixture {
				rp := resolveContentCarveOut(t, contentCarveOutOptions{
					home:   testHome,
					config: "/xdg/evener",
					roots:  []string{"/xdg/evener/plugins/cache"},
					policy: SandboxPolicy{Mode: ModeReadOnly, Network: new(true), DenylistAdd: []string{"/xdg/evener"}},
				}).rp
				return userMaskBoundaryFixture{
					rp:     rp,
					masked: "/xdg/evener/plugins/cache/x",
				}
			},
		},
		{
			// Adding ~/.config/evener to the denylist yourself is your own boundary, so
			// nothing is carved out of it.
			name: "explicit mask of the default config root",
			setup: func(t *testing.T) userMaskBoundaryFixture {
				rp := resolveContentCarveOut(t, contentCarveOutOptions{
					home:   testHome,
					policy: SandboxPolicy{Mode: ModeReadOnly, Network: new(true), DenylistAdd: []string{".config/evener"}},
				}).rp
				return userMaskBoundaryFixture{
					rp:     rp,
					masked: filepath.Join(testHome, ".config", "evener", "plugins", "cache", "x"),
				}
			},
		},
		{
			// An explicit denylist entry naming the real location of a symlinked config
			// root is the user's boundary under both spellings, so nothing is carved.
			name: "explicit mask of the real location of a symlinked config root",
			setup: func(t *testing.T) userMaskBoundaryFixture {
				home := clean(t.TempDir())
				realConfig := filepath.Join(clean(t.TempDir()), "real-evener")
				rp := resolveContentCarveOut(t, contentCarveOutOptions{
					home: home,
					dirs: []contentCarveOutDir{
						{filepath.Join(realConfig, "plugins", "cache"), 0o755},
						{filepath.Join(home, ".config"), 0o755},
					},
					roots:  []string{filepath.Join(home, ".config", "evener", "plugins", "cache")},
					policy: SandboxPolicy{Mode: ModeReadOnly, Network: new(true), DenylistAdd: []string{realConfig}},
					prepare: func(t *testing.T, _ contentCarveOut) {
						if err := os.Symlink(realConfig, filepath.Join(home, ".config", "evener")); err != nil {
							t.Fatal(err)
						}
					},
				}).rp
				return userMaskBoundaryFixture{
					rp:     rp,
					masked: filepath.Join(home, ".config", "evener", "plugins", "cache", "x"),
				}
			},
		},
		{
			// On a case-insensitive volume (macOS's default), denylisting the config root
			// under another case is the same directory, so nothing is carved from it.
			name: "case-variant mask of the config root",
			setup: func(t *testing.T) userMaskBoundaryFixture {
				home := clean(t.TempDir())
				cache := filepath.Join(home, ".config", "evener", "plugins", "cache")
				rp := resolveContentCarveOut(t, contentCarveOutOptions{
					home:   home,
					dirs:   []contentCarveOutDir{{cache, 0o755}},
					roots:  []string{cache},
					policy: SandboxPolicy{Mode: ModeReadOnly, Network: new(true), DenylistAdd: []string{".CONFIG/EVENER"}},
					prepare: func(t *testing.T, _ contentCarveOut) {
						if _, err := os.Stat(filepath.Join(home, ".CONFIG", "EVENER")); err != nil {
							t.Skip("this volume is case-sensitive")
						}
					},
				}).rp
				return userMaskBoundaryFixture{
					rp:     rp,
					masked: filepath.Join(cache, "x"),
				}
			},
		},
		{
			// An explicit denylist entry spelling the config root as it is stored on disk,
			// while home is configured in another case and the config directory does not
			// exist yet, is still the user's boundary: nothing is carved from it.
			name: "stored-spelling mask of the config root before it exists",
			setup: func(t *testing.T) userMaskBoundaryFixture {
				parent := clean(t.TempDir())
				stored := filepath.Join(parent, "casehome")
				spelled := filepath.Join(parent, "CASEHOME")
				skills := filepath.Join(spelled, ".config", "evener", "skills")
				rp := resolveContentCarveOut(t, contentCarveOutOptions{
					home:   spelled,
					dirs:   []contentCarveOutDir{{stored, 0o755}},
					roots:  []string{skills},
					policy: SandboxPolicy{Mode: ModeReadOnly, Network: new(true), DenylistAdd: []string{filepath.Join(stored, ".config", "evener")}},
					prepare: func(t *testing.T, _ contentCarveOut) {
						if _, err := os.Stat(spelled); err != nil {
							t.Skip("this volume is case-sensitive")
						}
					},
				}).rp
				return userMaskBoundaryFixture{
					rp:     rp,
					masked: filepath.Join(skills, "x"),
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := tc.setup(t)
			if len(fx.rp.UnmaskedRoots) != 0 {
				t.Errorf("a user denylist entry over the config root must leave no unmasked content root, got %v", fx.rp.UnmaskedRoots)
			}
			if !fx.rp.Masks(fx.masked) {
				t.Errorf("content under the user's boundary must stay masked")
			}
		})
	}
}

// userMaskBoundaryFixture is one resolved user-mask boundary case and a path
// under the denied config root that must stay masked.
type userMaskBoundaryFixture struct {
	rp     ResolvedPolicy
	masked string
}

// A content root that resolves, through a symlink, into another masked
// directory is refused: re-granting it would expose that directory.
func TestEvenerContentRootsRefuseASymlinkIntoAnotherMask(t *testing.T) {
	home := clean(t.TempDir())
	ssh := filepath.Join(home, ".ssh")
	config := filepath.Join(home, ".config", "evener")
	rp := resolveContentCarveOut(t, contentCarveOutOptions{
		home:   home,
		dirs:   []contentCarveOutDir{{filepath.Join(ssh, "cache"), 0o700}, {config, 0o700}},
		roots:  []string{filepath.Join(config, "plugins", "cache")},
		policy: SandboxPolicy{Mode: ModeReadOnly, Network: new(true)},
		prepare: func(t *testing.T, f contentCarveOut) {
			if err := os.Symlink(ssh, filepath.Join(f.config, "plugins")); err != nil {
				t.Fatal(err)
			}
		},
	}).rp
	if len(rp.UnmaskedRoots) != 0 {
		t.Errorf("a content root resolving into ~/.ssh must be refused, got %v", rp.UnmaskedRoots)
	}
}

// A content root that is itself a symlink pointing elsewhere inside Evener's
// config mask (to the config root, or to the plugin store with its metadata)
// is refused: the backends re-grant the resolved path, which would expose the
// credentials and marketplace URLs the carve-out keeps masked.
func TestEvenerContentRootsRefuseASymlinkWithinTheConfigMask(t *testing.T) {
	for _, target := range []string{".", "plugins"} {
		t.Run(target, func(t *testing.T) {
			home := clean(t.TempDir())
			config := filepath.Join(home, ".config", "evener")
			store := filepath.Join(config, "plugins")
			cache := filepath.Join(store, "cache")
			rp := resolveContentCarveOut(t, contentCarveOutOptions{
				home:   home,
				dirs:   []contentCarveOutDir{{store, 0o700}},
				roots:  []string{cache},
				policy: SandboxPolicy{Mode: ModeReadOnly, Network: new(true)},
				prepare: func(t *testing.T, f contentCarveOut) {
					if err := os.WriteFile(filepath.Join(f.config, "hub.toml"), []byte("x"), 0o600); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(filepath.Join(f.config, target), cache); err != nil {
						t.Fatal(err)
					}
				},
			}).rp
			if len(rp.UnmaskedRoots) != 0 {
				t.Errorf("a content root symlinked to %q inside the config mask must be refused, got %v", target, rp.UnmaskedRoots)
			}
			// The backends re-check each spawn (a symlink can appear after
			// resolution) with the same predicate.
			resolved, err := filepath.EvalSymlinks(cache)
			if err != nil {
				t.Fatal(err)
			}
			if !carveOutEscapes(resolved, cache, rp.MaskedPaths, &pathReads{}) {
				t.Errorf("the backends' re-check must refuse %q resolving to %q", cache, resolved)
			}
		})
	}
}

// A carve-out that resolves to an ancestor of a masked path (cache -> ~/.config,
// holding ~/.config/gcloud) is refused even when Evener's config mask itself was
// removed from the denylist, since re-granting it would expose that mask.
func TestEvenerContentRootsRefuseAResolutionAboveAMask(t *testing.T) {
	home := clean(t.TempDir())
	dotConfig := filepath.Join(home, ".config")
	store := filepath.Join(dotConfig, "evener", "plugins")
	cache := filepath.Join(store, "cache")
	rp := resolveContentCarveOut(t, contentCarveOutOptions{
		home:   home,
		dirs:   []contentCarveOutDir{{filepath.Join(dotConfig, "gcloud"), 0o700}, {store, 0o700}},
		roots:  []string{cache},
		policy: SandboxPolicy{Mode: ModeReadOnly, Network: new(true), DenylistRemove: []string{".config/evener"}},
		prepare: func(t *testing.T, _ contentCarveOut) {
			if err := os.Symlink(dotConfig, cache); err != nil {
				t.Fatal(err)
			}
		},
	}).rp
	if len(rp.UnmaskedRoots) != 0 {
		t.Errorf("a content root resolving above ~/.config/gcloud must be refused, got %v", rp.UnmaskedRoots)
	}
}

// A masked path that is itself a symlink into a content root (~/.ssh pointing at
// a directory under the skills dir) would make its secrets readable through the
// carve-out, so that content root is refused.
func TestEvenerContentRootsRefuseOneHoldingAMasksTarget(t *testing.T) {
	home := clean(t.TempDir())
	skills := filepath.Join(home, ".config", "evener", "skills")
	keys := filepath.Join(skills, "mine", "ssh")
	rp := resolveContentCarveOut(t, contentCarveOutOptions{
		home:   home,
		dirs:   []contentCarveOutDir{{keys, 0o700}},
		roots:  []string{skills},
		policy: SandboxPolicy{Mode: ModeReadOnly, Network: new(true)},
		prepare: func(t *testing.T, _ contentCarveOut) {
			if err := os.Symlink(keys, filepath.Join(home, ".ssh")); err != nil {
				t.Fatal(err)
			}
		},
	}).rp
	if len(rp.UnmaskedRoots) != 0 {
		t.Errorf("a content root holding ~/.ssh's target must be refused, got %v", rp.UnmaskedRoots)
	}
}

// Until the backends re-check carve-outs at each spawn, only the file tools get
// them: spawned processes keep the whole mask, so their read roots (which a
// backend grants at their canonical path) never include a carve-out.
func TestEvenerContentRootsStayOutOfTheSpawnedLayer(t *testing.T) {
	store := filepath.Join(testHome, ".config", "evener", "plugins")
	plugin := filepath.Join(store, "cache", "mkt", "plugin", "abc")
	rp := resolveContentCarveOut(t, contentCarveOutOptions{
		home:   testHome,
		policy: SandboxPolicy{Mode: ModeRestricted, Network: new(true), InfraReadRoots: []string{plugin}},
	}).rp
	for _, r := range rp.Spawned.ReadRoots {
		if isUnderAnyRoot(r, rp.UnmaskedRoots) {
			t.Errorf("spawned read root %q lies in a carve-out: %v", r, rp.Spawned.ReadRoots)
		}
	}
}

// With the home reached through a symlink (macOS /var -> /private/var, a
// symlinked /home), the config mask is listed under both spellings, and the
// carve-out still applies under both: the file tools see an opened directory by
// its real path.
func TestEvenerContentRootsSurviveASymlinkedHome(t *testing.T) {
	realHome := clean(t.TempDir())
	linkHome := filepath.Join(clean(t.TempDir()), "home-link")
	if err := os.Symlink(realHome, linkHome); err != nil {
		t.Fatal(err)
	}
	cache := filepath.Join(linkHome, ".config", "evener", "plugins", "cache")
	rp := resolveContentCarveOut(t, contentCarveOutOptions{
		home:   linkHome,
		dirs:   []contentCarveOutDir{{cache, 0o755}},
		roots:  []string{cache},
		policy: SandboxPolicy{Mode: ModeReadOnly, Network: new(true)},
	}).rp
	realCache := filepath.Join(realHome, ".config", "evener", "plugins", "cache")
	for _, p := range []string{filepath.Join(cache, "x"), filepath.Join(realCache, "x")} {
		if rp.Masks(p) {
			t.Errorf("%q must not be masked: unmasked %v, masked %v", p, rp.UnmaskedRoots, rp.MaskedPaths)
		}
	}
	if !rp.Masks(filepath.Join(realHome, ".config", "evener", "hub.toml")) {
		t.Errorf("the config root must stay masked under its real spelling: %v", rp.MaskedPaths)
	}
}

// A writable root that is a symlink to a content root would let writes reach
// the carve-out through its alias, so overlap is judged by resolved location.
func TestEvenerContentRootsRefuseOneAWritableRootAliases(t *testing.T) {
	home := clean(t.TempDir())
	cache := filepath.Join(home, ".config", "evener", "plugins", "cache")
	alias := filepath.Join(clean(t.TempDir()), "writable-alias")
	rp := resolveContentCarveOut(t, contentCarveOutOptions{
		home:   home,
		dirs:   []contentCarveOutDir{{cache, 0o755}},
		roots:  []string{cache},
		policy: SandboxPolicy{Mode: ModeWorkspaceWrite, Network: new(true), ExtraWritableRoots: []string{alias}},
		prepare: func(t *testing.T, _ contentCarveOut) {
			if err := os.Symlink(cache, alias); err != nil {
				t.Fatal(err)
			}
		},
	}).rp
	if len(rp.UnmaskedRoots) != 0 {
		t.Errorf("a content root a writable root aliases must be refused, got %v", rp.UnmaskedRoots)
	}
}

// .git stays masked under a content root's resolved spelling too (a symlinked
// config directory), not just its literal one.
func TestEvenerContentRootsKeepGitMaskedUnderTheResolvedSpelling(t *testing.T) {
	home := clean(t.TempDir())
	realConfig := filepath.Join(clean(t.TempDir()), "srv-evener-config")
	rp := resolveContentCarveOut(t, contentCarveOutOptions{
		home: home,
		dirs: []contentCarveOutDir{
			{filepath.Join(realConfig, "plugins", "cache"), 0o755},
			{filepath.Join(home, ".config"), 0o755},
		},
		roots:  []string{filepath.Join(home, ".config", "evener", "plugins", "cache")},
		policy: SandboxPolicy{Mode: ModeRestricted, Network: new(true)},
		prepare: func(t *testing.T, _ contentCarveOut) {
			if err := os.Symlink(realConfig, filepath.Join(home, ".config", "evener")); err != nil {
				t.Fatal(err)
			}
		},
	}).rp
	realCache := filepath.Join(realConfig, "plugins", "cache")
	if rp.Masks(filepath.Join(realCache, "p", "SKILL.md")) {
		t.Errorf("ordinary content must stay readable under the resolved spelling: %v / %v", rp.UnmaskedRoots, rp.MaskedPaths)
	}
	if !rp.Masks(filepath.Join(realCache, "p", ".git", "config")) {
		t.Errorf(".git must stay masked under the resolved spelling")
	}
}

// A content root that does not exist yet still gets its resolved spelling
// registered (from its existing ancestors), so content installed mid-session
// under a symlinked home reads by its canonical path too.
func TestEvenerContentRootsRegisterAMissingRootsResolvedSpelling(t *testing.T) {
	realHome := clean(t.TempDir())
	linkHome := filepath.Join(clean(t.TempDir()), "home-link")
	if err := os.Symlink(realHome, linkHome); err != nil {
		t.Fatal(err)
	}
	rp := resolveContentCarveOut(t, contentCarveOutOptions{
		home:   linkHome,
		dirs:   []contentCarveOutDir{{filepath.Join(realHome, ".config", "evener", "plugins"), 0o755}},
		roots:  []string{filepath.Join(linkHome, ".config", "evener", "plugins", "cache")},
		policy: SandboxPolicy{Mode: ModeReadOnly, Network: new(true)},
	}).rp
	if rp.Masks(filepath.Join(realHome, ".config", "evener", "plugins", "cache", "new", "SKILL.md")) {
		t.Errorf("a missing root's resolved spelling must be carved out too: %v", rp.UnmaskedRoots)
	}
}

// A content root missing at resolution is pinned to where creating it would
// land: installing it there later reads normally, while redirecting an
// enclosing directory before its first read cannot move the grant.
func TestCarveOutPinsAMissingRootToWhereItWouldLand(t *testing.T) {
	home := clean(t.TempDir())
	config := filepath.Join(home, ".config", "evener")
	cache := filepath.Join(config, "plugins", "cache")
	rp := resolveContentCarveOut(t, contentCarveOutOptions{
		home:   home,
		dirs:   []contentCarveOutDir{{filepath.Dir(cache), 0o755}},
		roots:  []string{cache},
		policy: SandboxPolicy{Mode: ModeReadOnly, Network: new(true)},
	}).rp
	if !slices.Contains(rp.UnmaskedRoots, cache) {
		t.Fatalf("a missing content root must still be carved out: %v", rp.UnmaskedRoots)
	}
	if err := os.Mkdir(cache, 0o755); err != nil {
		t.Fatal(err)
	}
	if !rp.CarveOutIntact(cache) {
		t.Errorf("a root installed in place mid-session must be granted")
	}
	elsewhere := filepath.Join(home, "elsewhere")
	if err := os.MkdirAll(filepath.Join(elsewhere, "plugins", "cache"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(config, filepath.Join(home, "evener-moved")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, config); err != nil {
		t.Fatal(err)
	}
	if rp.CarveOutIntact(cache) {
		t.Errorf("a missing root whose enclosing directory was redirected must not be granted")
	}
}

// Under a symlinked home whose ~/.config/evener does not exist yet, the
// content roots are still carved out (the missing mask is resolved through
// its existing ancestors like the roots are), content installed later reads
// under both spellings, and the rest of the config stays masked under both.
func TestEvenerContentRootsBeforeTheConfigDirExistsUnderASymlinkedHome(t *testing.T) {
	realHome := clean(t.TempDir())
	linkHome := filepath.Join(clean(t.TempDir()), "home-link")
	if err := os.Symlink(realHome, linkHome); err != nil {
		t.Fatal(err)
	}
	cache := filepath.Join(linkHome, ".config", "evener", "plugins", "cache")
	rp := resolveContentCarveOut(t, contentCarveOutOptions{
		home:   linkHome,
		roots:  []string{cache},
		policy: SandboxPolicy{Mode: ModeReadOnly, Network: new(true)},
	}).rp
	if !slices.Contains(rp.UnmaskedRoots, cache) {
		t.Fatalf("a content root under a missing config dir must be carved out: %v", rp.UnmaskedRoots)
	}
	realCache := filepath.Join(realHome, ".config", "evener", "plugins", "cache")
	if err := os.MkdirAll(realCache, 0o755); err != nil {
		t.Fatal(err)
	}
	if !rp.CarveOutIntact(cache) {
		t.Errorf("content installed in place must be granted")
	}
	for _, p := range []string{filepath.Join(cache, "p", "SKILL.md"), filepath.Join(realCache, "p", "SKILL.md")} {
		if rp.Masks(p) {
			t.Errorf("%s must be readable", p)
		}
	}
	for _, p := range []string{filepath.Join(linkHome, ".config", "evener", "hub.toml"), filepath.Join(realHome, ".config", "evener", "hub.toml")} {
		if !rp.Masks(p) {
			t.Errorf("%s must stay masked", p)
		}
	}
}

// On a case-insensitive volume, a denylist entry naming a content root (or a
// directory inside one) under another case is the same directory, so that
// root is not carved out and stays masked.
func TestEvenerContentRootsHonourACaseVariantMaskOfAContentRoot(t *testing.T) {
	home := clean(t.TempDir())
	skills := filepath.Join(home, ".config", "evener", "skills")
	for _, entry := range []string{".config/evener/SKILLS", ".config/evener/skills/MINE/PRIVATE"} {
		rp := resolveContentCarveOut(t, contentCarveOutOptions{
			home:   home,
			dirs:   []contentCarveOutDir{{filepath.Join(skills, "mine", "private"), 0o755}},
			roots:  []string{skills},
			policy: SandboxPolicy{Mode: ModeReadOnly, Network: new(true), DenylistAdd: []string{entry}},
			prepare: func(t *testing.T, _ contentCarveOut) {
				if _, err := os.Stat(filepath.Join(home, ".config", "evener", "SKILLS")); err != nil {
					t.Skip("this volume is case-sensitive")
				}
			},
		}).rp
		if slices.Contains(rp.UnmaskedRoots, skills) {
			t.Errorf("denylisting %s must keep the skills dir masked, got %v", entry, rp.UnmaskedRoots)
		}
		if !rp.Masks(filepath.Join(skills, "mine", "private", "notes.md")) {
			t.Errorf("denylisting %s: the denied directory must stay masked", entry)
		}
	}
}

// Letter case is ignored only where resolution saw a case-insensitive volume.
// On a case-sensitive one, a carve-out swapped after resolution for a link to a
// separate directory spelled in another case is a different place, refused.
func TestCarveOutRefusesACaseVariantRedirectOnACaseSensitiveVolume(t *testing.T) {
	home := clean(t.TempDir())
	cache := filepath.Join(home, ".config", "evener", "plugins", "cache")
	other := filepath.Join(home, ".config", "evener", "plugins", "CACHE")
	rp := resolveContentCarveOut(t, contentCarveOutOptions{
		home:   home,
		dirs:   []contentCarveOutDir{{cache, 0o755}},
		roots:  []string{cache},
		policy: SandboxPolicy{Mode: ModeReadOnly, Network: new(true)},
		prepare: func(t *testing.T, _ contentCarveOut) {
			if _, err := os.Stat(filepath.Join(home, ".CONFIG")); err == nil {
				t.Skip("this volume is case-insensitive")
			}
			if err := os.MkdirAll(other, 0o755); err != nil {
				t.Fatal(err)
			}
		},
	}).rp
	if err := os.Rename(cache, cache+".moved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, cache); err != nil {
		t.Fatal(err)
	}
	if rp.CarveOutIntact(cache) || rp.CarveOutResolvesTo(cache, other) {
		t.Errorf("a case-variant directory on a case-sensitive volume must not pass for the carve-out")
	}
}

// An explicit denylist entry for the config root spelled in another case, made
// while the directory did not exist, is still the user's boundary once the
// directory is created: it is never mistaken for Evener's own config mask.
func TestCarveOutHonoursACaseVariantConfigMaskCreatedLater(t *testing.T) {
	home := clean(t.TempDir())
	skills := filepath.Join(home, ".config", "evener", "skills")
	rp := resolveContentCarveOut(t, contentCarveOutOptions{
		home:   home,
		dirs:   []contentCarveOutDir{{filepath.Join(home, ".config"), 0o755}},
		roots:  []string{skills},
		policy: SandboxPolicy{Mode: ModeReadOnly, Network: new(true), DenylistAdd: []string{".CONFIG/EVENER"}},
		prepare: func(t *testing.T, _ contentCarveOut) {
			if _, err := os.Stat(filepath.Join(home, ".CONFIG")); err != nil {
				t.Skip("this volume is case-sensitive")
			}
		},
	}).rp
	if err := os.MkdirAll(skills, 0o755); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(rp.UnmaskedRoots, skills) && rp.CarveOutIntact(skills) {
		t.Errorf("an explicit case-variant config mask must keep the skills dir masked once it exists")
	}
}

// Denylisting the real location of a symlinked config root that does not
// exist yet is the user's boundary too: content installed there later stays
// masked under both spellings.
func TestEvenerContentRootsHonourAnExplicitMaskOfAMissingRealConfigRoot(t *testing.T) {
	realHome := clean(t.TempDir())
	linkHome := filepath.Join(clean(t.TempDir()), "home-link")
	if err := os.Symlink(realHome, linkHome); err != nil {
		t.Fatal(err)
	}
	cache := filepath.Join(linkHome, ".config", "evener", "plugins", "cache")
	realConfig := filepath.Join(realHome, ".config", "evener")
	rp := resolveContentCarveOut(t, contentCarveOutOptions{
		home:   linkHome,
		roots:  []string{cache},
		policy: SandboxPolicy{Mode: ModeReadOnly, Network: new(true), DenylistAdd: []string{realConfig}},
	}).rp
	if err := os.MkdirAll(filepath.Join(realConfig, "plugins", "cache"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{filepath.Join(cache, "p", "SKILL.md"), filepath.Join(realConfig, "plugins", "cache", "p", "SKILL.md")} {
		if !rp.Masks(p) {
			t.Errorf("%s must stay masked under an explicit mask of the real config root: %v", p, rp.UnmaskedRoots)
		}
	}
}

// A mask made to point into, above or at a carve-out after resolution must
// stop the carve-out's grant, because re-granting the root would expose the
// mask's target. Removing the link restores the grant.
func TestCarveOutIsRefusedWhileAMaskPointsIntoIt(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T) transientMaskFixture
	}{
		{
			// A mask redirected into an admitted carve-out after resolution (~/.ssh made a
			// link into the skills dir before the next spawn) must stop the carve-out's
			// grant: re-granting the root would expose the mask's target.
			name: "mask points into the skills dir",
			setup: func(t *testing.T) transientMaskFixture {
				home := clean(t.TempDir())
				skills := filepath.Join(home, ".config", "evener", "skills")
				keys := filepath.Join(skills, "mine", "ssh")
				rp := resolveContentCarveOut(t, contentCarveOutOptions{
					home:   home,
					dirs:   []contentCarveOutDir{{keys, 0o700}},
					roots:  []string{skills},
					policy: SandboxPolicy{Mode: ModeReadOnly, Network: new(true)},
				}).rp
				return transientMaskFixture{
					root:   skills,
					link:   filepath.Join(home, ".ssh"),
					target: keys,
					masked: filepath.Join(keys, "id_ed25519"),
					rp:     rp,
				}
			},
		},
		{
			// A mask pointed at a directory above a carve-out after resolution (~/.ssh
			// made a link to ~/.config/evener/plugins) holds the carve-out, so the
			// carve-out is refused until the link goes.
			name: "mask points above the plugin cache",
			setup: func(t *testing.T) transientMaskFixture {
				home := clean(t.TempDir())
				plugins := filepath.Join(home, ".config", "evener", "plugins")
				cache := filepath.Join(plugins, "cache")
				rp := resolveContentCarveOut(t, contentCarveOutOptions{
					home:   home,
					dirs:   []contentCarveOutDir{{cache, 0o755}},
					roots:  []string{cache},
					policy: SandboxPolicy{Mode: ModeReadOnly, Network: new(true)},
				}).rp
				return transientMaskFixture{
					root:   cache,
					link:   filepath.Join(home, ".ssh"),
					target: plugins,
					masked: filepath.Join(cache, "p", "SKILL.md"),
					rp:     rp,
				}
			},
		},
		{
			// A mask pointed at Evener's config root itself after resolution (~/.ssh made
			// a link to ~/.config/evener) is not Evener's own config mask: the carve-outs
			// under it are refused until the link goes.
			name: "mask points at the config root",
			setup: func(t *testing.T) transientMaskFixture {
				home := clean(t.TempDir())
				config := filepath.Join(home, ".config", "evener")
				skills := filepath.Join(config, "skills")
				rp := resolveContentCarveOut(t, contentCarveOutOptions{
					home:   home,
					dirs:   []contentCarveOutDir{{skills, 0o755}},
					roots:  []string{skills},
					policy: SandboxPolicy{Mode: ModeReadOnly, Network: new(true)},
				}).rp
				return transientMaskFixture{
					root:   skills,
					link:   filepath.Join(home, ".ssh"),
					target: config,
					masked: filepath.Join(skills, "mine", "SKILL.md"),
					rp:     rp,
				}
			},
		},
		{
			// On a case-insensitive volume, a mask pointed after resolution at a
			// directory inside a carve-out spelled in another case is still caught.
			name: "mask points into the skills dir in another case",
			setup: func(t *testing.T) transientMaskFixture {
				home := clean(t.TempDir())
				skills := filepath.Join(home, ".config", "evener", "skills")
				keys := filepath.Join(skills, "mine", "ssh")
				rp := resolveContentCarveOut(t, contentCarveOutOptions{
					home:   home,
					dirs:   []contentCarveOutDir{{keys, 0o700}},
					roots:  []string{skills},
					policy: SandboxPolicy{Mode: ModeReadOnly, Network: new(true)},
					prepare: func(t *testing.T, _ contentCarveOut) {
						if _, err := os.Stat(filepath.Join(home, ".config", "evener", "SKILLS")); err != nil {
							t.Skip("this volume is case-sensitive")
						}
					},
				}).rp
				return transientMaskFixture{
					root:   skills,
					link:   filepath.Join(home, ".ssh"),
					target: filepath.Join(home, ".config", "evener", "SKILLS", "mine", "ssh"),
					masked: filepath.Join(keys, "id_ed25519"),
					rp:     rp,
				}
			},
		},
		{
			// A mask reached through an ancestor made a symlink after resolution (~/.docker
			// linked to a directory inside the skills dir, so ~/.docker/config.json lands
			// there) refuses the carve-out too, until the link goes.
			name: "mask ancestor points into the skills dir",
			setup: func(t *testing.T) transientMaskFixture {
				home := clean(t.TempDir())
				skills := filepath.Join(home, ".config", "evener", "skills")
				mine := filepath.Join(skills, "mine")
				rp := resolveContentCarveOut(t, contentCarveOutOptions{
					home:   home,
					dirs:   []contentCarveOutDir{{mine, 0o755}},
					roots:  []string{skills},
					policy: SandboxPolicy{Mode: ModeReadOnly, Network: new(true)},
					prepare: func(t *testing.T, _ contentCarveOut) {
						if err := os.WriteFile(filepath.Join(mine, "config.json"), []byte("{}\n"), 0o600); err != nil {
							t.Fatal(err)
						}
					},
				}).rp
				if !slices.Contains(rp.MaskedPaths, filepath.Join(home, ".docker", "config.json")) {
					t.Skipf("~/.docker/config.json is not in the default denylist: %v", rp.MaskedPaths)
				}
				return transientMaskFixture{
					root:   skills,
					link:   filepath.Join(home, ".docker"),
					target: mine,
					masked: filepath.Join(mine, "config.json"),
					rp:     rp,
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := tc.setup(t)
			if !slices.Contains(fx.rp.UnmaskedRoots, fx.root) {
				t.Fatalf("the carve-out must be admitted at resolution: %v", fx.rp.UnmaskedRoots)
			}
			if !fx.rp.CarveOutIntact(fx.root) {
				t.Fatalf("an intact carve-out must be granted: %v", fx.rp.UnmaskedRoots)
			}
			if err := os.Symlink(fx.target, fx.link); err != nil {
				t.Fatal(err)
			}
			if fx.rp.CarveOutIntact(fx.root) {
				t.Errorf("a carve-out whose mask points into it must not be granted")
			}
			if !fx.rp.Masks(fx.masked) {
				t.Errorf("content under a mask's new target must be masked")
			}
			if err := os.Remove(fx.link); err != nil {
				t.Fatal(err)
			}
			if !fx.rp.CarveOutIntact(fx.root) {
				t.Errorf("the carve-out must be granted again once the link is gone")
			}
			if fx.rp.Masks(fx.masked) {
				t.Errorf("content must be readable again once the link is gone")
			}
		})
	}
}

// transientMaskFixture is one resolved content root and the mask link a row
// creates after resolution to point at part of it.
type transientMaskFixture struct {
	root   string
	link   string
	target string
	masked string
	rp     ResolvedPolicy
}

// A config root configured through the macOS data-volume firmlink spelling
// (/System/Volumes/Data/Users/...) keeps that spelling: skill paths that carry
// it read through the carve-out, while the rest of the config stays masked.
func TestEvenerContentRootsKeepTheFirmlinkSpelling(t *testing.T) {
	home := clean(t.TempDir())
	cache := filepath.Join(home, ".config", "evener", "plugins", "cache")
	alias := dataVolumePrefix + home
	rp := resolveContentCarveOut(t, contentCarveOutOptions{
		home:   home,
		config: filepath.Join(alias, ".config", "evener"),
		dirs:   []contentCarveOutDir{{cache, 0o755}},
		roots:  []string{filepath.Join(alias, ".config", "evener", "plugins", "cache")},
		policy: SandboxPolicy{Mode: ModeReadOnly, Network: new(true)},
		host:   &HostFacts{OS: "darwin", Home: home, SandboxExecPath: "/fixture/sandbox-exec"},
		prepare: func(t *testing.T, _ contentCarveOut) {
			if _, err := os.Stat(alias); err != nil {
				t.Skip("no data-volume firmlink spelling on this host")
			}
		},
	}).rp
	if rp.Masks(filepath.Join(alias, ".config", "evener", "plugins", "cache", "p", "SKILL.md")) {
		t.Errorf("a skill under the firmlink spelling must be readable: %v", rp.UnmaskedRoots)
	}
	if !rp.Masks(filepath.Join(alias, ".config", "evener", "hub.toml")) {
		t.Errorf("the rest of the config must stay masked under the firmlink spelling")
	}
}

// Adding the session scratch re-filters the grants, but a mask pointed into a
// carve-out at that moment is a transient condition the file tools deny at
// access: it does not drop the carve-out for the rest of the session.
func TestSessionScratchKeepsACarveOutAMaskTransientlyPointsInto(t *testing.T) {
	home := clean(t.TempDir())
	skills := filepath.Join(home, ".config", "evener", "skills")
	keys := filepath.Join(skills, "mine", "ssh")
	rp := resolveContentCarveOut(t, contentCarveOutOptions{
		home:   home,
		dirs:   []contentCarveOutDir{{keys, 0o700}},
		roots:  []string{skills},
		policy: SandboxPolicy{Mode: ModeRestricted, Network: new(true)},
	}).rp
	link := filepath.Join(home, ".ssh")
	if err := os.Symlink(keys, link); err != nil {
		t.Fatal(err)
	}
	withScratch := rp.WithSessionScratch(filepath.Join(clean(t.TempDir()), "scratch"))
	if !slices.Contains(withScratch.FileTool.ReadRoots, skills) {
		t.Errorf("a transient overlap must not drop the carve-out's read root: %v", withScratch.FileTool.ReadRoots)
	}
	if withScratch.CarveOutIntact(skills) {
		t.Errorf("while the mask points into it, the carve-out must still be refused at access")
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if !withScratch.CarveOutIntact(skills) {
		t.Errorf("the carve-out must be granted again once the link is gone")
	}
}

// On a normalization-insensitive volume (APFS), a denylist entry spelling the
// home path in another Unicode normalization names the same directory, so a
// skills dir it masks that is created after resolution stays masked.
func TestCarveOutHonoursANormalizationVariantMaskCreatedLater(t *testing.T) {
	home := filepath.Join(clean(t.TempDir()), "café")
	nfdHome := filepath.Join(filepath.Dir(home), "café")
	skills := filepath.Join(home, ".config", "evener", "skills")
	rp := resolveContentCarveOut(t, contentCarveOutOptions{
		home:   home,
		dirs:   []contentCarveOutDir{{filepath.Join(home, ".config", "evener"), 0o755}},
		roots:  []string{skills},
		policy: SandboxPolicy{Mode: ModeReadOnly, Network: new(true), DenylistAdd: []string{filepath.Join(nfdHome, ".config", "evener", "skills")}},
		prepare: func(t *testing.T, _ contentCarveOut) {
			if _, err := os.Stat(nfdHome); err != nil {
				t.Skip("this volume is normalization-sensitive")
			}
		},
	}).rp
	if err := os.MkdirAll(skills, 0o755); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(rp.UnmaskedRoots, skills) && rp.CarveOutIntact(skills) {
		t.Errorf("a normalization-variant mask of the skills dir must keep it masked once it exists")
	}
}

// A reported location is spelled on disk without following symlinks: a path
// that is (now) a link to the carve-out is not the carve-out. Otherwise a
// directory opened elsewhere, renamed and replaced by a link to the carve-out,
// would pass when its reported path is checked.
func TestCarveOutRefusesALocationReachedThroughALink(t *testing.T) {
	home := clean(t.TempDir())
	cache := filepath.Join(home, ".config", "evener", "plugins", "cache")
	rp := resolveContentCarveOut(t, contentCarveOutOptions{
		home:   home,
		dirs:   []contentCarveOutDir{{cache, 0o755}},
		roots:  []string{cache},
		policy: SandboxPolicy{Mode: ModeReadOnly, Network: new(true)},
	}).rp
	if !rp.CarveOutResolvesTo(cache, cache) {
		t.Fatalf("the intact carve-out must be accepted")
	}
	elsewhere := filepath.Join(home, "elsewhere")
	if err := os.Symlink(cache, elsewhere); err != nil {
		t.Fatal(err)
	}
	if rp.CarveOutResolvesTo(cache, elsewhere) {
		t.Errorf("a reported location that is a link to the carve-out must not pass for it")
	}
}

// A path named through the macOS data-volume firmlink spelling is masked as
// its plain spelling is: .git inside a carve-out and the rest of the config
// stay masked under /System/Volumes/Data too.
func TestMasksJudgeTheFirmlinkSpellingAsThePlainOne(t *testing.T) {
	home := clean(t.TempDir())
	cache := filepath.Join(home, ".config", "evener", "plugins", "cache")
	rp := resolveContentCarveOut(t, contentCarveOutOptions{
		home:   home,
		dirs:   []contentCarveOutDir{{cache, 0o755}},
		roots:  []string{cache},
		policy: SandboxPolicy{Mode: ModeReadOnly, Network: new(true)},
		host:   &HostFacts{OS: "darwin", Home: home, SandboxExecPath: "/fixture/sandbox-exec"},
	}).rp
	alias := dataVolumePrefix + cache
	if !rp.Masks(filepath.Join(alias, "p", ".git", "config")) {
		t.Errorf(".git inside the carve-out must stay masked under the firmlink spelling")
	}
	if !rp.Masks(dataVolumePrefix + filepath.Join(home, ".config", "evener", "hub.toml")) {
		t.Errorf("the rest of the config must stay masked under the firmlink spelling")
	}
	if rp.Masks(filepath.Join(alias, "p", "SKILL.md")) {
		t.Errorf("content must stay readable under the firmlink spelling")
	}
}

// TestCarveOutAcceptsARootCreatedLaterUnderAnotherCase pins a carve-out root
// that did not exist at resolution: it is pinned with its literal trailing
// spelling, and a directory created later under another letter case on a
// case-insensitive volume reports the stored spelling, so the exact comparison
// refused it for the rest of the session. The pin is re-derived only for the
// same directory: its parent is the pinned parent and the names differ only by
// case.
func TestCarveOutAcceptsARootCreatedLaterUnderAnotherCase(t *testing.T) {
	parent := clean(t.TempDir())
	storedHome := filepath.Join(parent, "casehome")
	spelledHome := filepath.Join(parent, "CASEHOME")
	skills := filepath.Join(spelledHome, ".config", "evener", "skills")
	rp := resolveContentCarveOut(t, contentCarveOutOptions{
		home:   spelledHome,
		dirs:   []contentCarveOutDir{{filepath.Join(storedHome, ".config", "evener"), 0o755}},
		roots:  []string{skills},
		policy: SandboxPolicy{Mode: ModeReadOnly, Network: new(true)},
		prepare: func(t *testing.T, _ contentCarveOut) {
			if _, err := os.Stat(spelledHome); err != nil {
				t.Skip("this volume is case-sensitive")
			}
		},
	}).rp
	if len(rp.UnmaskedRoots) == 0 {
		t.Fatalf("fixture: the missing skills dir was not admitted as a carve-out: %v", rp.UnmaskedRoots)
	}

	// The directory appears after resolution under the stored spelling, and its
	// final name is another letter case than the configured one.
	storedSkills := filepath.Join(storedHome, ".config", "evener", "SKILLS")
	if err := os.MkdirAll(storedSkills, 0o755); err != nil {
		t.Fatal(err)
	}
	if !rp.CarveOutResolvesTo(skills, storedSkills) {
		t.Errorf("a carve-out root created later under another case must be accepted: pinned %q", rp.carveOutAt[skills])
	}
	if !rp.CarveOutIntact(skills) {
		t.Errorf("CarveOutIntact must accept the root the kernel now reports")
	}
	skill := filepath.Join(storedSkills, "SKILL.md")
	if err := os.WriteFile(skill, []byte("skill\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{skill, filepath.Join(skills, "SKILL.md")} {
		if rp.Masks(p) {
			t.Errorf("content under the re-derived carve-out must stay readable: %s is masked", p)
		}
	}
	if !rp.Masks(filepath.Join(storedSkills, ".git", "config")) {
		t.Errorf(".git inside the re-derived carve-out must stay masked")
	}

	// The same case-fold name under a different parent is a different directory.
	elsewhere := filepath.Join(parent, "elsewhere", "casehome", "SKILLS")
	if err := os.MkdirAll(elsewhere, 0o755); err != nil {
		t.Fatal(err)
	}
	if rp.CarveOutResolvesTo(skills, elsewhere) {
		t.Errorf("a case-fold name under a different parent must not be accepted")
	}
}

// TestCarveOutKeepsAnExistingRootsExactPin pins the boundary of the
// re-derivation: only a root that did not exist at resolution may move to the
// stored spelling. A root that existed keeps its exact pin, so deleting and
// recreating it under another case is still refused.
func TestCarveOutKeepsAnExistingRootsExactPin(t *testing.T) {
	t.Parallel()
	dir := clean(t.TempDir())
	skills := filepath.Join(dir, "skills")
	if err := os.Mkdir(skills, 0o755); err != nil {
		t.Fatal(err)
	}
	pinned := filepath.Join(dir, "SKILLS")
	missing := ResolvedPolicy{
		carveOutAt:      map[string]string{skills: pinned},
		carveOutMissing: map[string]bool{skills: true},
	}
	if !missing.CarveOutResolvesTo(skills, skills) {
		t.Errorf("a root missing at resolution must be re-derived to the stored spelling")
	}
	existing := ResolvedPolicy{
		carveOutAt:      map[string]string{skills: pinned},
		carveOutMissing: map[string]bool{skills: false},
	}
	if existing.CarveOutResolvesTo(skills, skills) {
		t.Errorf("a root that existed at resolution must keep its exact pin")
	}
}

func TestBwrapCleanManagedRootSkipsWalkButUserSkillsStillWalk(t *testing.T) {
	home := canonicalTempDir(t)
	cache := filepath.Join(home, ".config", "evener", "plugins", "cache")
	skills := filepath.Join(home, ".config", "evener", "skills")
	cacheGit := filepath.Join(cache, "mkt", "plugin", "abc", ".git")
	skillGit := filepath.Join(skills, "mine", ".git")
	for _, dir := range []string{cacheGit, skillGit} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	facts := bwrapFacts(home)
	facts.EvenerContentRoots = []string{cache, skills}
	facts.EvenerManagedContentRoots = []string{cache}
	facts.EvenerManagedContentClean = true
	cwd := materializeWorkspace(t, MainCheckout)
	rp, err := Resolve(SandboxPolicy{Mode: ModeRestricted, Network: new(true)}, facts, cwd)
	if err != nil {
		t.Fatal(err)
	}
	args := buildBwrapArgv(rp, SessionDirs{Scratch: t.TempDir()}, cwd)
	if !hasSeq(args, "--ro-bind", cache, cache) {
		t.Errorf("clean managed root must stay granted: %v", args)
	}
	if hasSeq(args, "--tmpfs", cacheGit) {
		t.Errorf("clean managed root was still walked and masked: %v", args)
	}
	if !hasSeq(args, "--tmpfs", skillGit) {
		t.Errorf("user skills .git must still be masked: %v", args)
	}
}

func TestBwrapUnverifiedManagedRootKeepsWalk(t *testing.T) {
	home := canonicalTempDir(t)
	cache := filepath.Join(home, ".config", "evener", "plugins", "cache")
	skills := filepath.Join(home, ".config", "evener", "skills")
	cacheGit := filepath.Join(cache, "mkt", "plugin", "abc", ".git")
	skillGit := filepath.Join(skills, "mine", ".git")
	for _, dir := range []string{cacheGit, skillGit} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	facts := bwrapFacts(home)
	facts.EvenerContentRoots = []string{cache, skills}
	facts.EvenerManagedContentRoots = []string{cache}
	facts.EvenerManagedContentClean = false
	cwd := materializeWorkspace(t, MainCheckout)
	rp, err := Resolve(SandboxPolicy{Mode: ModeRestricted, Network: new(true)}, facts, cwd)
	if err != nil {
		t.Fatal(err)
	}
	args := buildBwrapArgv(rp, SessionDirs{Scratch: t.TempDir()}, cwd)
	if !hasSeq(args, "--ro-bind", cache, cache) || !hasSeq(args, "--tmpfs", cacheGit) {
		t.Errorf("unverified managed root must keep its grant and walk: %v", args)
	}
	if !hasSeq(args, "--tmpfs", skillGit) {
		t.Errorf("user skills .git must still be masked: %v", args)
	}
}

func TestSeatbeltCleanManagedRootSkipsLinkedTargetWalk(t *testing.T) {
	host := seatbeltHost()
	host.Home = canonicalTempDir(t)
	config := filepath.Join(host.Home, ".config", "evener")
	cache := filepath.Join(config, "plugins", "cache")
	skills := filepath.Join(config, "skills")
	cacheTarget := filepath.Join(cache, "mkt", "plugin", "abc", "metadata")
	skillTarget := filepath.Join(skills, "mine", "metadata")
	for _, dir := range []string{cacheTarget, skillTarget} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("metadata", filepath.Join(cache, "mkt", "plugin", "abc", ".git")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("metadata", filepath.Join(skills, "mine", ".git")); err != nil {
		t.Fatal(err)
	}
	host.EvenerContentRoots = []string{cache, skills}
	host.EvenerManagedContentRoots = []string{cache}
	host.EvenerManagedContentClean = true
	cwd := materializeWorkspace(t, MainCheckout)
	rp, err := Resolve(SandboxPolicy{Mode: ModeRestricted, Network: new(true)}, host, cwd)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		text, params := SeatbeltPolicy(rp, SessionDirs{Scratch: "/evener-session-tmp"}, identityCanon)
		if !strings.Contains(text, `regex #"`+gitBelowRootRegex(cache)+`"`) {
			t.Errorf("Seatbelt must keep its path-free .git name rule for a clean managed root:\n%s", text)
		}
		for _, p := range params {
			if p.Path == cacheTarget {
				t.Errorf("clean managed root was still walked to %q", cacheTarget)
			}
		}
		foundSkill := false
		for _, p := range params {
			if p.Path == skillTarget {
				foundSkill = true
			}
		}
		if !foundSkill {
			t.Error("user skills linked .git target was not walked")
		}
	}

	host.EvenerManagedContentClean = false
	unverified, err := Resolve(SandboxPolicy{Mode: ModeRestricted, Network: new(true)}, host, cwd)
	if err != nil {
		t.Fatal(err)
	}
	_, unverifiedParams := SeatbeltPolicy(unverified, SessionDirs{Scratch: "/evener-session-tmp"}, identityCanon)
	foundCache := false
	foundSkill := false
	for _, p := range unverifiedParams {
		if p.Path == cacheTarget {
			foundCache = true
		}
		if p.Path == skillTarget {
			foundSkill = true
		}
	}
	if !foundCache || !foundSkill {
		t.Errorf("unverified store must walk managed and user roots: cache=%v skills=%v", foundCache, foundSkill)
	}
}

type managedProbeSystem struct {
	stubProbeSystem
	home string
}

func (s managedProbeSystem) environ() []string             { return nil }
func (s managedProbeSystem) userHomeDir() (string, error)  { return s.home, nil }
func (s managedProbeSystem) loginHomeDir() (string, error) { return s.home, nil }
func (s managedProbeSystem) nonDirectoryFile(path string) bool {
	return path == "/usr/bin/sandbox-exec"
}
func (s managedProbeSystem) readFile(path string) ([]byte, error) {
	return os.ReadFile(path)
}
func (s managedProbeSystem) output(context.Context, string, ...string) ([]byte, error) {
	return nil, errors.New("no")
}

// A symlinked config root reaches cache and bundled by a different spelling
// than the probe records. The exemption must still match, and a user-skills
// root that resolves elsewhere must keep its walk.
func TestProbeResolveSeatbeltWithASymlinkedManagedRoot(t *testing.T) {
	home := t.TempDir()
	configBase := t.TempDir()
	realConfig := t.TempDir()
	if err := os.MkdirAll(configBase, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realConfig, filepath.Join(configBase, "evener")); err != nil {
		t.Fatal(err)
	}
	cache := filepath.Join(realConfig, "plugins", "cache")
	skills := filepath.Join(realConfig, "skills")
	cacheTarget := filepath.Join(cache, "mkt", "plugin", "abc", "metadata")
	skillTarget := filepath.Join(skills, "mine", "metadata")
	for _, dir := range []string{cacheTarget, skillTarget} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("metadata", filepath.Join(cache, "mkt", "plugin", "abc", ".git")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("metadata", filepath.Join(skills, "mine", ".git")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realConfig, "plugins", "store-format.json"), []byte(`{"version":1,"managed_content":"clean"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	stubProbe := stubProbeSystem{env: map[string]string{"XDG_CONFIG_HOME": configBase}}
	facts := probeHost(managedProbeSystem{home: home, stubProbeSystem: stubProbe})
	if !facts.EvenerManagedContentClean {
		t.Fatal("probe did not read the clean store marker through the symlinked config root")
	}
	rp, err := Resolve(SandboxPolicy{Mode: ModeRestricted, Network: new(true)}, facts, materializeWorkspace(t, MainCheckout))
	if err != nil {
		t.Fatal(err)
	}
	resolve := func(p string) string {
		if resolved, err := filepath.EvalSymlinks(p); err == nil {
			return resolved
		}
		return p
	}
	lexicalCache := filepath.Join(configBase, "evener", "plugins", "cache")
	if !rp.ManagedWalkExempt(lexicalCache) || !rp.ManagedWalkExempt(resolve(lexicalCache)) {
		t.Fatalf("managed root exemption missed lexical or resolved spelling: %+v", rp.ManagedContentRoots)
	}
	if rp.ManagedWalkExempt(resolve(filepath.Join(configBase, "evener", "skills"))) {
		t.Fatal("user-skills root was exempted")
	}
	text, params := SeatbeltPolicy(rp, SessionDirs{Scratch: "/evener-session-tmp"}, resolve)
	for _, p := range params {
		if p.Path == resolve(cacheTarget) {
			t.Errorf("symlinked managed root was still walked: %s", p.Path)
		}
	}
	foundSkill := false
	for _, p := range params {
		if p.Path == resolve(skillTarget) {
			foundSkill = true
		}
	}
	if !foundSkill {
		t.Errorf("user-skills linked .git target was not walked:\n%s", text)
	}
}

// probeReader overrides only the file read, so the table below proves
// managedContentCleanAt's own parsing and version/word checks rather than a
// test double of the whole host boundary.
type probeReader struct {
	managedProbeSystem
	data []byte
	err  error
}

func (s probeReader) readFile(string) ([]byte, error) { return s.data, s.err }

func TestManagedContentCleanAtFailsClosed(t *testing.T) {
	tests := []struct {
		name string
		data string
		err  error
		want bool
	}{
		{name: "missing file", err: fs.ErrNotExist, want: false},
		{name: "malformed JSON", data: `{`, want: false},
		{name: "wrong version", data: `{"version":2,"managed_content":"clean"}`, want: false},
		{name: "unknown word", data: `{"version":1,"managed_content":"unverified"}`, want: false},
		{name: "non-object JSON", data: `[]`, want: false},
		{name: "exact", data: `{"version":1,"managed_content":"clean"}`, want: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			system := probeReader{data: []byte(test.data), err: test.err}
			if got := managedContentCleanAt(system, "/store"); got != test.want {
				t.Fatalf("managedContentCleanAt(%q) = %v, want %v", test.data, got, test.want)
			}
		})
	}

	system := probeReader{managedProbeSystem: managedProbeSystem{}, data: []byte(`{"version":1,"managed_content":"clean"}`)}
	if managedContentCleanAt(system, "") {
		t.Fatal("an empty store root was claimed clean")
	}
}

func TestMissingManagedRootUsesProspectiveResolvedSpelling(t *testing.T) {
	home := canonicalTempDir(t)
	realConfig := canonicalTempDir(t)
	if err := os.MkdirAll(filepath.Join(home, ".config"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realConfig, filepath.Join(home, ".config", "evener")); err != nil {
		t.Fatal(err)
	}
	cache := filepath.Join(home, ".config", "evener", "plugins", "cache")
	facts := bwrapFacts(home)
	facts.EvenerContentRoots = []string{cache}
	facts.EvenerManagedContentRoots = []string{cache}
	facts.EvenerManagedContentClean = true
	rp, err := Resolve(SandboxPolicy{Mode: ModeRestricted, Network: new(true)}, facts, materializeWorkspace(t, MainCheckout))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cache, 0o755); err != nil {
		t.Fatal(err)
	}
	resolved := filepath.Join(realConfig, "plugins", "cache")
	if !rp.ManagedWalkExempt(resolved) {
		t.Fatalf("a managed root created after resolution was not exempt at %q", resolved)
	}
}

func TestManagedWalkExemptUsesRecordedOnDiskSpelling(t *testing.T) {
	home := t.TempDir()
	cache := filepath.Join(home, ".config", "evener", "plugins", "cache")
	if err := os.MkdirAll(cache, 0o755); err != nil {
		t.Fatal(err)
	}
	facts := bwrapFacts(home)
	facts.EvenerContentRoots = []string{cache}
	facts.EvenerManagedContentRoots = []string{cache}
	facts.EvenerManagedContentClean = true
	rp, err := Resolve(SandboxPolicy{Mode: ModeRestricted, Network: new(true)}, facts, materializeWorkspace(t, MainCheckout))
	if err != nil {
		t.Fatal(err)
	}
	disk := onDiskSpelling(resolveExistingPrefix(cache))
	if !rp.ManagedWalkExempt(disk) {
		t.Fatalf("recorded on-disk spelling %q is not exempt", disk)
	}
	found := false
	for _, recorded := range rp.managedContentRootsOnDisk {
		if recorded == disk {
			found = true
		}
	}
	if !found {
		t.Fatalf("on-disk spelling %q was not recorded: %v", disk, rp.managedContentRootsOnDisk)
	}
	sibling := filepath.Join(home, ".config", "evener", "plugins", "cache2")
	if err := os.MkdirAll(sibling, 0o755); err != nil {
		t.Fatal(err)
	}
	if rp.ManagedWalkExempt(sibling) {
		t.Fatal("a non-managed sibling was exempted")
	}
	facts.EvenerManagedContentClean = false
	unverified, err := Resolve(SandboxPolicy{Mode: ModeRestricted, Network: new(true)}, facts, materializeWorkspace(t, MainCheckout))
	if err != nil {
		t.Fatal(err)
	}
	if unverified.ManagedWalkExempt(disk) {
		t.Fatal("an unverified store exempted its managed root")
	}

	// On Linux the filesystem spelling equals the lexical one, so a separate
	// literal policy proves the recorded list is consulted, not only populated.
	literal := ResolvedPolicy{
		ManagedContentClean:         true,
		ManagedContentRoots:         []string{"/fixture/configured"},
		managedContentRootsOnDisk:   []string{"/fixture/on-disk"},
		managedContentRootsResolved: nil,
	}
	if !literal.ManagedWalkExempt("/fixture/on-disk") {
		t.Fatal("the recorded on-disk spelling was not consulted")
	}
	if literal.ManagedWalkExempt("/fixture/not-recorded") {
		t.Fatal("a spelling not recorded in any list was exempted")
	}
}

// APFS may return the filesystem's own case or Unicode spelling to a backend.
// These tests run only on a volume that actually exhibits the behavior; Linux
// CI is case-sensitive and skips them.
func TestManagedWalkExemptNativeCaseSpelling(t *testing.T) {
	home := canonicalTempDir(t)
	actual := filepath.Join(home, ".config", "evener", "plugins", "Cache")
	if err := os.MkdirAll(actual, 0o755); err != nil {
		t.Fatal(err)
	}
	variant := filepath.Join(home, ".config", "evener", "plugins", "cache")
	if _, err := os.Stat(variant); err != nil {
		t.Skip("filesystem is case-sensitive; APFS case spelling not available")
	}
	facts := bwrapFacts(home)
	facts.EvenerContentRoots = []string{variant}
	facts.EvenerManagedContentRoots = []string{variant}
	facts.EvenerManagedContentClean = true
	rp, err := Resolve(SandboxPolicy{Mode: ModeRestricted, Network: new(true)}, facts, materializeWorkspace(t, MainCheckout))
	if err != nil {
		t.Fatal(err)
	}
	if !rp.ManagedWalkExempt(actual) {
		t.Fatalf("actual case spelling %q is not exempt", actual)
	}
}

func TestManagedWalkExemptNativeUnicodeSpelling(t *testing.T) {
	home := canonicalTempDir(t)
	actual := filepath.Join(home, ".config", "evener", "plugins", "café")
	if err := os.MkdirAll(actual, 0o755); err != nil {
		t.Fatal(err)
	}
	const combiningAcute = string(rune(0x0301))
	variant := filepath.Join(home, ".config", "evener", "plugins", "cafe"+combiningAcute)
	if _, err := os.Stat(variant); err != nil {
		t.Skip("filesystem does not normalize Unicode; APFS spelling not available")
	}
	facts := bwrapFacts(home)
	facts.EvenerContentRoots = []string{variant}
	facts.EvenerManagedContentRoots = []string{variant}
	facts.EvenerManagedContentClean = true
	rp, err := Resolve(SandboxPolicy{Mode: ModeRestricted, Network: new(true)}, facts, materializeWorkspace(t, MainCheckout))
	if err != nil {
		t.Fatal(err)
	}
	if !rp.ManagedWalkExempt(actual) {
		t.Fatalf("actual Unicode spelling %q is not exempt", actual)
	}
}

// A backend can receive either APFS spelling of an admitted managed root.
// Comparing spelling instead of identity must not restart its metadata walk.
func TestManagedWalkExemptDataVolumeAliases(t *testing.T) {
	t.Parallel()
	const plain = "/Users/fixture/.config/evener/plugins/cache"
	const alias = "/System/Volumes/Data/Users/fixture/.config/evener/plugins/cache"
	for _, root := range []string{plain, alias} {
		for _, clean := range []bool{false, true} {
			policy := ResolvedPolicy{ManagedContentClean: clean, ManagedContentRoots: []string{root}}
			for _, path := range []string{plain, alias} {
				if got := policy.ManagedWalkExempt(path); got != clean {
					t.Errorf("root %q, path %q, clean %v: exemption = %v", root, path, clean, got)
				}
			}
			for _, path := range []string{
				"/System/Volumes/Data/Users/fixture/.config/evener/skills",
				alias + "/plugin",
				alias + "-other",
			} {
				if policy.ManagedWalkExempt(path) {
					t.Errorf("non-managed root %q was exempted", path)
				}
			}
		}
	}
}

func TestSeatbeltManagedAliasSkipsLinkedTargetWalk(t *testing.T) {
	t.Parallel()
	host := seatbeltHost()
	host.Home = canonicalTempDir(t)
	cache := filepath.Join(host.Home, ".config", "evener", "plugins", "cache")
	target := filepath.Join(cache, "market", "plugin", "revision", "metadata")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("metadata", filepath.Join(filepath.Dir(target), ".git")); err != nil {
		t.Fatal(err)
	}
	host.EvenerContentRoots = []string{cache}
	// The backend opens the plain spelling while the probe records its alias.
	host.EvenerManagedContentRoots = []string{"/System/Volumes/Data" + cache}
	cwd := materializeWorkspace(t, MainCheckout)
	for _, clean := range []bool{false, true} {
		host.EvenerManagedContentClean = clean
		policy, err := Resolve(SandboxPolicy{Mode: ModeRestricted, Network: new(true)}, host, cwd)
		if err != nil {
			t.Fatal(err)
		}
		// Exercise the backend boundary with only the alternate managed-root
		// spelling. Resolve also supplies a plain spelling on this test host.
		policy.managedContentRootsResolved = nil
		policy.managedContentRootsOnDisk = nil
		for range 2 {
			_, params := SeatbeltPolicy(policy, SessionDirs{Scratch: "/evener-session-tmp"}, identityCanon)
			walked := false
			for _, param := range params {
				if param.Path == target {
					walked = true
				}
			}
			if walked == clean {
				t.Errorf("clean %v: backend traversed managed alias = %v", clean, walked)
			}
		}
	}
}

// TestSpawnPolicyWalkCount counts the roots actually passed to the .git walk by
// both backends, twice each, for a clean and an unverified managed store. The
// clean store must skip its managed root while still walking user skills; the
// unverified store must walk both.
func TestSpawnPolicyWalkCount(t *testing.T) {
	home := t.TempDir()
	cache := filepath.Join(home, ".config", "evener", "plugins", "cache")
	skills := filepath.Join(home, ".config", "evener", "skills")
	for _, dir := range []string{
		filepath.Join(cache, "mkt", "plugin", "abc", ".git"),
		filepath.Join(skills, "mine", ".git"),
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	original := gitReadDirChunk
	var mu sync.Mutex
	var walked []string
	gitReadDirChunk = func(f *os.File, n int) ([]os.DirEntry, error) {
		mu.Lock()
		walked = append(walked, f.Name())
		mu.Unlock()
		return original(f, n)
	}
	t.Cleanup(func() { gitReadDirChunk = original })

	// Compare identity, not raw spelling: a resolved root has its own name.
	normalize := func(p string) string {
		if resolved, err := filepath.EvalSymlinks(p); err == nil {
			return resolved
		}
		return filepath.Clean(p)
	}
	count := func(target string) int {
		mu.Lock()
		defer mu.Unlock()
		want := normalize(target)
		n := 0
		for _, root := range walked {
			if normalize(root) == want {
				n++
			}
		}
		return n
	}

	cwd := materializeWorkspace(t, MainCheckout)
	for _, clean := range []bool{true, false} {
		mu.Lock()
		walked = nil
		mu.Unlock()

		facts := bwrapFacts(home)
		facts.EvenerContentRoots = []string{cache, skills}
		facts.EvenerManagedContentRoots = []string{cache}
		facts.EvenerManagedContentClean = clean
		rp, err := Resolve(SandboxPolicy{Mode: ModeRestricted, Network: new(true)}, facts, cwd)
		if err != nil {
			t.Fatal(err)
		}
		sessionTmp := t.TempDir()
		for range 2 {
			buildBwrapArgv(rp, SessionDirs{Scratch: sessionTmp}, cwd)
		}

		host := seatbeltHost()
		host.Home = home
		host.EvenerContentRoots = []string{cache, skills}
		host.EvenerManagedContentRoots = []string{cache}
		host.EvenerManagedContentClean = clean
		rp2, err := Resolve(SandboxPolicy{Mode: ModeRestricted, Network: new(true)}, host, cwd)
		if err != nil {
			t.Fatal(err)
		}
		for range 2 {
			SeatbeltPolicy(rp2, SessionDirs{Scratch: "/evener-session-tmp"}, identityCanon)
		}

		cacheCount, skillsCount := count(cache), count(skills)
		if clean {
			if cacheCount != 0 {
				t.Errorf("clean managed root was walked %d times, want 0", cacheCount)
			}
			if skillsCount < 2 {
				t.Errorf("user skills root was walked %d times, want at least 2", skillsCount)
			}
		} else {
			if cacheCount < 2 {
				t.Errorf("unverified managed root was walked %d times, want at least 2", cacheCount)
			}
			if skillsCount < 2 {
				t.Errorf("user skills root was walked %d times, want at least 2", skillsCount)
			}
		}
		t.Logf("clean=%v: managed root walked %d times, skills root walked %d times", clean, cacheCount, skillsCount)
	}
}
