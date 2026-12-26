//go:build linux

package sandbox

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// These cover the cache overlay's lower in the argv alone: this host's
// bubblewrap cannot mount an unprivileged overlay, so no sandbox runs here.

func overlayPolicy(t *testing.T, home, goModCache string) ResolvedPolicy {
	t.Helper()
	cwd := materializeWorkspace(t, MainCheckout)
	facts := HostFacts{OS: "linux", Home: home, BwrapPath: "/usr/bin/bwrap", BwrapCapable: true, OverlaySupported: true, GoModCache: goModCache}
	rp, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite, Network: new(true)}, facts, cwd)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if rp.CacheStrategy != CacheOverlay {
		t.Fatalf("test premise: cache strategy = %v, want overlay", rp.CacheStrategy)
	}
	return rp
}

// A cache root reached through a link is overlaid from where it resolved when
// the policy was built, even once the link points elsewhere.
func TestBuildBwrapArgvOverlaysACacheRootFromItsRecordedLocation(t *testing.T) {
	home := varTmpDir(t)
	recorded, other := filepath.Join(varTmpDir(t), "modcache"), filepath.Join(varTmpDir(t), "elsewhere")
	for _, d := range []string{recorded, other} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	spelled := filepath.Join(home, "gomod")
	if err := os.Symlink(recorded, spelled); err != nil {
		t.Fatal(err)
	}
	rp := overlayPolicy(t, home, spelled)
	relink(t, other, spelled)
	args := buildBwrapArgv(rp, SessionDirs{Scratch: "/tmp/s"}, rp.Git.WorktreeRoot)
	if !hasSeq(args, "--overlay-src", recorded, "--tmp-overlay", spelled) {
		t.Fatalf("want the overlay of %s from its recorded location %s: %v", spelled, recorded, args)
	}
}

func relink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	symlink(t, target, link)
}

// A cache root is served by whether its recorded location can be an overlay
// lower, wherever its link points by now. One that is not served leaves the go
// cache in the session's own directory.
func TestACacheRootIsJudgedAtItsRecordedLocation(t *testing.T) {
	for name, tc := range map[string]struct {
		lowers func(recorded, other string) string // the only place an overlay works on, or anywhere
		change func(t *testing.T, recorded string)
		served bool
	}{
		"recorded works": {func(recorded, _ string) string { return recorded }, func(*testing.T, string) {}, true},
		"only new works": {func(_, other string) string { return other }, func(*testing.T, string) {}, false},
		"recorded gone": {nil, func(t *testing.T, recorded string) {
			if err := os.Remove(recorded); err != nil {
				t.Fatal(err)
			}
		}, false},
		"recorded is a link": {nil, func(t *testing.T, recorded string) {
			relink(t, varTmpDir(t), recorded)
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			home := varTmpDir(t)
			recorded, other := filepath.Join(varTmpDir(t), "modcache"), filepath.Join(varTmpDir(t), "elsewhere")
			for _, d := range []string{recorded, other} {
				if err := os.Mkdir(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			spelled := filepath.Join(home, "gomod")
			symlink(t, recorded, spelled)
			rp := overlayPolicy(t, home, spelled)
			relink(t, other, spelled)
			tc.change(t, recorded)
			rp.resolveHost.OverlayLowerOK = func(root string) bool {
				return tc.lowers == nil || resolveExistingPrefix(root) == tc.lowers(recorded, other)
			}
			if got := slices.Contains(liveCacheRoots(rp), spelled); got != tc.served {
				t.Errorf("overlaid = %v, want %v", got, tc.served)
			}
			dirs := SessionDirs{Scratch: "/session-scratch", Tmp: "/session-tmp"}
			env := ApplyEnvFloor([]string{"HOME=" + home, "GOMODCACHE=" + spelled}, rp, dirs, rp.Git.WorktreeRoot)
			cache, _ := envValue(env, "GOMODCACHE")
			if kept := cache == spelled; kept != tc.served {
				t.Errorf("GOMODCACHE = %q, want it kept: %v", cache, tc.served)
			}
			if !tc.served && !isUnder(cache, dirs.Tmp) {
				t.Errorf("GOMODCACHE = %q, want it in the session's %s", cache, dirs.Tmp)
			}
		})
	}
}

// A cache root that resolves inside a masked path is not overlaid.
func TestCacheRootResolvingIntoAMaskIsNotServed(t *testing.T) {
	home := varTmpDir(t)
	masked := filepath.Join(home, ".ssh", "modcache")
	if err := os.MkdirAll(masked, 0o755); err != nil {
		t.Fatal(err)
	}
	spelled := filepath.Join(home, "gomod")
	if err := os.Symlink(masked, spelled); err != nil {
		t.Fatal(err)
	}
	rp := overlayPolicy(t, home, spelled)
	if !slices.Contains(rp.CacheRoots, spelled) {
		t.Fatalf("test premise: %s is not a cache root: %v", spelled, rp.CacheRoots)
	}
	if live := liveCacheRoots(rp); slices.Contains(live, spelled) {
		t.Fatalf("a cache root resolving into ~/.ssh is overlaid: %v", live)
	}
}

// An overlay lower that is now a link refuses the command.
func TestOverlaySourceThatIsNowALinkRefuses(t *testing.T) {
	dir := t.TempDir()
	link := filepath.Join(dir, "cache")
	if err := os.Symlink(t.TempDir(), link); err != nil {
		t.Fatal(err)
	}
	_, err := openBindSources(ResolvedPolicy{}, []string{"--overlay-src", link, "--tmp-overlay", link})
	if _, refused := errors.AsType[*RefusalError](err); !refused {
		t.Fatalf("openBindSources = %v, want a refusal", err)
	}
}
